package litellm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	promtest "github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/usage"
)

// --- fakes for the three narrow interfaces ---

type fakeCustomers struct{ err error }

func (f fakeCustomers) GetByExternalID(_ context.Context, _, ext string) (domain.Customer, error) {
	if f.err != nil {
		return domain.Customer{}, f.err
	}
	return domain.Customer{ID: "cus_int_" + ext}, nil
}

type fakeMeters struct{ err error }

func (f fakeMeters) GetMeterByEventName(_ context.Context, _, key string) (domain.Meter, error) {
	if f.err != nil {
		return domain.Meter{}, f.err
	}
	return domain.Meter{ID: "met_" + key}, nil
}

// fakeIngester answers IngestCall from errs (consumed one per call; nil is
// success). A success counts every event as inserted, or as deduplicated
// when dup is set.
type fakeIngester struct {
	errs  []error
	dup   bool
	calls int
	got   []usage.CallInput
}

func (f *fakeIngester) IngestCall(_ context.Context, _ string, in usage.CallInput) (usage.CallResult, error) {
	i := f.calls
	f.calls++
	f.got = append(f.got, in)
	if i < len(f.errs) && f.errs[i] != nil {
		return usage.CallResult{}, f.errs[i]
	}
	if f.dup {
		return usage.CallResult{Deduplicated: len(in.Events)}, nil
	}
	return usage.CallResult{Inserted: len(in.Events)}, nil
}

func spendPayload(id string) StandardLoggingPayload {
	return StandardLoggingPayload{
		ID: id, CallType: "completion", Model: "claude-3-5-sonnet-20241022",
		CustomLLMProvider: "anthropic", User: "cus_acme",
		Usage:     &Usage{PromptTokens: 1200, CompletionTokens: 350, TotalTokens: 1550},
		StartTime: 1700000000.1, EndTime: 1700000003.456,
	}
}

func postSpend(t *testing.T, h *Handler, payloads ...StandardLoggingPayload) (int, string) {
	t.Helper()
	return postSpendWithCtx(t, h, context.Background(), "hc_ten_test", payloads...)
}

func postSpendWithCtx(t *testing.T, h *Handler, ctx context.Context, tenantID string, payloads ...StandardLoggingPayload) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"events": payloads})
	req := httptest.NewRequest(http.MethodPost, "/spend", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(auth.WithTenantID(ctx, tenantID))
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

var errInfra = errors.New("dial tcp 127.0.0.1:5432: connect: connection refused")

// TestSpend_StoreUnavailableIs503 pins HA-10 (2026-08-30): a usage store
// that cannot be reached is a NON-verdict — the batch is refused with 503
// so LiteLLM's retry re-sends it. Before, this was a 200 with the failure
// filed as a per-row error, which LiteLLM read as delivered and discarded.
// Fail-fast: the second payload of the batch is never attempted. The raw
// driver error never reaches the body (ADR-026).
// Mutation-verify: drop the errs.ErrUnavailable arm in spend → 200.
func TestSpend_StoreUnavailableIs503(t *testing.T) {
	ing := &fakeIngester{errs: []error{errInfra, nil}}
	h := New(fakeCustomers{}, fakeMeters{}, ing)
	payload, _ := json.Marshal(map[string]any{"events": []StandardLoggingPayload{spendPayload("a"), spendPayload("b")}})
	req := httptest.NewRequest(http.MethodPost, "/spend", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req.WithContext(auth.WithTenantID(context.Background(), "hc_ten_test")))
	code, body := rec.Code, rec.Body.String()
	if code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("status %d, Retry-After %q, want 503 with Retry-After 1; body %s", code, rec.Header().Get("Retry-After"), body)
	}
	const msg = "usage store temporarily unavailable — retry the whole batch; rows already recorded replay as deduplicated"
	if !strings.Contains(body, `"code":"ingest_unavailable"`) || !strings.Contains(body, msg) {
		t.Fatalf("body should carry code ingest_unavailable and its message: %s", body)
	}
	if strings.Contains(body, "5432") || strings.Contains(body, "connection refused") {
		t.Fatalf("driver error leaked to the caller: %s", body)
	}
	if ing.calls != 1 {
		t.Fatalf("fail-fast: ingester called %d times for a 2-payload batch, want 1", ing.calls)
	}
}

// The lookup stores return errs.ErrNotFound only on sql.ErrNoRows; any
// other error is infrastructure and must not masquerade as "not found".
func TestSpend_LookupInfraErrorsAre503NotMisconfig(t *testing.T) {
	for name, h := range map[string]*Handler{
		"customer": New(fakeCustomers{err: errInfra}, fakeMeters{}, &fakeIngester{}),
		"meter":    New(fakeCustomers{}, fakeMeters{err: errInfra}, &fakeIngester{}),
	} {
		code, body := postSpend(t, h, spendPayload("a"))
		if code != http.StatusServiceUnavailable {
			t.Errorf("%s infra error: status %d, want 503; body %s", name, code, body)
		}
		if strings.Contains(body, "not found") {
			t.Errorf("%s infra error masqueraded as misconfiguration: %s", name, body)
		}
	}
}

// A verdict on one call stays 200, so LiteLLM does not send the batch again
// and again: a call already stored counts as deduplicated, and a refused one
// is its row's error. The refused call adds one to its reason's counter and
// logs one WARN with what it takes to send it again by hand; the batch's other
// call is stored.
// Mutation-verify: drop the logRefused call on either path in spend → its
// cases log nothing and their counters stay.
func TestSpend_VerdictsStay200(t *testing.T) {
	cases := map[string]struct {
		h      *Handler
		change func(p *StandardLoggingPayload)
		reason string // "" for a call that is not refused
		want   string // in the row's error
	}{
		"customer not found": {h: New(missingCustomer("cus_gone"), fakeMeters{}, &fakeIngester{}),
			change: func(p *StandardLoggingPayload) { p.User = "cus_gone" }, reason: refusedCustomerNotFound, want: `customer "cus_gone" not found`},
		"no customer on the record": {h: New(fakeCustomers{}, fakeMeters{}, &fakeIngester{}),
			change: func(p *StandardLoggingPayload) { p.User = "" }, reason: refusedNoCustomer, want: "user"},
		"no id": {h: New(fakeCustomers{}, fakeMeters{}, &fakeIngester{}),
			change: func(p *StandardLoggingPayload) { p.ID = "" }, reason: refusedInvalid, want: "payload.id is required"},
		"validation": {h: New(fakeCustomers{}, fakeMeters{}, &fakeIngester{errs: []error{errs.Invalid("quantity", "too large")}}),
			change: func(*StandardLoggingPayload) {}, reason: refusedInvalid, want: "too large"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureWarnings(t)
			five := int64(300)
			bad := spendPayload("bad-1")
			bad.Usage = &Usage{PromptTokens: 1200, CompletionTokens: 350, CacheReadInputTokens: 200, CacheCreationInputTokens: 300,
				PromptTokensDetails: &PromptTokensDetails{CacheCreationTokenDetails: &CacheCreationTokenDetails{Ephemeral5mInputTokens: &five}}}
			tc.change(&bad)
			before := promtest.ToFloat64(refusedCalls.WithLabelValues(tc.reason))

			code, body := postSpend(t, tc.h, bad, spendPayload("good-1"))
			var resp SpendResponse
			_ = json.Unmarshal([]byte(body), &resp)
			if code != http.StatusOK || resp.Accepted != 2 || len(resp.Errors) != 1 ||
				resp.Errors[0].ID != bad.ID || !strings.Contains(resp.Errors[0].Error, tc.want) {
				t.Fatalf("%d %s, want 200, the good call's 2 rows accepted and one error with %q", code, body, tc.want)
			}
			if d := promtest.ToFloat64(refusedCalls.WithLabelValues(tc.reason)) - before; d != 1 {
				t.Errorf("hardcount_litellm_refused_calls_total{%s} moved by %v, want 1", tc.reason, d)
			}
			out := logs.String()
			if n := strings.Count(out, "level=WARN"); n != 1 {
				t.Errorf("%d WARN lines, want 1:\n%s", n, out)
			}
			for _, w := range []string{"reason=" + tc.reason, "litellm_id=" + bad.ID, "external_customer_id=" + bad.User,
				"model=claude-3-5-sonnet-20241022", "custom_llm_provider=anthropic", "call_type=completion",
				"prompt_tokens=1200", "completion_tokens=350", "cache_read_tokens=200", "cache_write_tokens=300", "cache_write_5m_tokens=300",
				"ended_at=2023-11-14T22:13:23.456"} {
				if !strings.Contains(out, w) {
					t.Errorf("the WARN lacks %s:\n%s", w, out)
				}
			}
		})
	}

	t.Run("already stored", func(t *testing.T) {
		code, body := postSpend(t, New(fakeCustomers{}, fakeMeters{}, &fakeIngester{dup: true}), spendPayload("a"))
		if code != http.StatusOK || !strings.Contains(body, `"deduplicated":2`) || strings.Contains(body, `"errors"`) {
			t.Errorf("%d %s, want 200 with 2 deduplicated and no error", code, body)
		}
	})
	t.Run("meter not found", func(t *testing.T) {
		before := promtest.ToFloat64(refusedCalls.WithLabelValues(refusedMeterNotFound))
		code, body := postSpend(t, New(fakeCustomers{}, fakeMeters{err: errs.ErrNotFound}, &fakeIngester{}), spendPayload("a"))
		if code != http.StatusOK || !strings.Contains(body, `meter \"tokens\" not found`) {
			t.Errorf("%d %s, want 200 with the missing meter as the row's error", code, body)
		}
		if d := promtest.ToFloat64(refusedCalls.WithLabelValues(refusedMeterNotFound)) - before; d != 1 {
			t.Errorf("hardcount_litellm_refused_calls_total{meter_not_found} moved by %v, want 1", d)
		}
	})
}

// missingCustomer finds every customer but the one it names.
type missingCustomer string

func (m missingCustomer) GetByExternalID(ctx context.Context, tenantID, ext string) (domain.Customer, error) {
	if ext == string(m) {
		return domain.Customer{}, errs.ErrNotFound
	}
	return fakeCustomers{}.GetByExternalID(ctx, tenantID, ext)
}

// captureWarnings collects the test's WARN and ERROR log lines.
func captureWarnings(t *testing.T) *strings.Builder {
	t.Helper()
	logs := &strings.Builder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

// A batch whose first call commits and whose second hits the store failure
// is still refused whole: the committed call replays as deduplicated.
func TestSpend_MixedBatchIsRefusedWhole(t *testing.T) {
	ing := &fakeIngester{errs: []error{nil, errInfra}}
	h := New(fakeCustomers{}, fakeMeters{}, ing)
	code, _ := postSpend(t, h, spendPayload("a"), spendPayload("b"))
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 for a batch that could not be fully recorded", code)
	}
}

// A LiteLLM response-cache hit and a failed call bill nothing, whatever
// tokens they carry. Both are skipped calls, never errors, and the hit is
// also counted in cache_hits so an operator can reconcile against LiteLLM's
// own spend. A failed call with no user is skipped too: the failure check
// runs before the user check.
// Mutation-verify: drop the cache_hits count in spend → cache_hits 0; move
// the failure check after the user check in MapPayload → an error row.
func TestSpend_CacheHitAndFailureAreSkipped(t *testing.T) {
	ing := &fakeIngester{}
	h := New(fakeCustomers{}, fakeMeters{}, ing)
	yes := true
	hit := spendPayload("hit-1")
	hit.CacheHit = &yes
	failed := spendPayload("fail-1")
	failed.Status = "failure"
	anonFailed := spendPayload("fail-2")
	anonFailed.Status = "failure"
	anonFailed.User = ""
	anonFailed.Usage = &Usage{}

	code, body := postSpend(t, h, hit, failed, anonFailed, spendPayload("ok-1"))
	if code != http.StatusOK {
		t.Fatalf("status %d body %s", code, body)
	}
	var resp SpendResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Skipped != 3 || resp.CacheHits != 1 || resp.Accepted != 2 || len(resp.Errors) != 0 {
		t.Fatalf("response = %+v, want skipped 3, cache_hits 1, accepted 2 (the one real call), no errors", resp)
	}
	if ing.calls != 1 {
		t.Fatalf("ingester calls %d, want 1", ing.calls)
	}
	if !strings.Contains(body, `"cache_hits":1`) {
		t.Fatalf("body lacks cache_hits: %s", body)
	}
}
