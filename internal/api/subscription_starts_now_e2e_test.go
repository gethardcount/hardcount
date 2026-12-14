package api

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// A subscription starts when a customer is given a plan: it is active from
// that instant, and no field of the request chooses another start.
//
// The record of a customer's first plan must produce the bytes of the golden
// files under testdata/starts_now exactly: the subscription, and no invoice.
//
// The rig is the close-lag rig: the real server over HTTP, every collaborator
// wired as in production, each request served at a chosen instant. The plan
// is plan_a (a 1c/call meter). The tenant zone is UTC.

var startsNowAt = time.Date(2026, 4, 10, 14, 30, 0, 0, time.UTC)

var updateStartsNowGolden = flag.Bool("update-starts-now-golden", false, "rewrite testdata/starts_now from the plan set under test")

// doKey is r.do with an Idempotency-Key header.
func (r *lagRig) doKey(method, path, key string, at time.Time, body any) *httptest.ResponseRecorder {
	r.t.Helper()
	r.clk.Set(at)
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req = req.WithContext(clock.WithEffectiveNow(context.Background(), at))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", r.auth)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	return rec
}

// customerCounts returns how many subscriptions and how many invoices the
// rig's customer has, read from the database.
func (r *lagRig) customerCounts() (subs, invoices int) {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM subscriptions WHERE customer_id = $1`, r.custID).Scan(&subs); err != nil {
		r.t.Fatalf("count subscriptions: %v", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invoices WHERE customer_id = $1`, r.custID).Scan(&invoices); err != nil {
		r.t.Fatalf("count invoices: %v", err)
	}
	return subs, invoices
}

var hcIDPattern = regexp.MustCompile(`^hc_[a-z]+_[0-9A-Za-z]+$`)

// normalizeIDs replaces every Hardcount object id in v with a placeholder
// numbered by first appearance, so two runs (or two tenants) compare equal
// when only their ids differ. Map keys are walked in sorted order.
func normalizeIDs(v any, seen map[string]string) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			x[k] = normalizeIDs(x[k], seen)
		}
		return x
	case []any:
		for i := range x {
			x[i] = normalizeIDs(x[i], seen)
		}
		return x
	case string:
		if !hcIDPattern.MatchString(x) {
			return x
		}
		if p, ok := seen[x]; ok {
			return p
		}
		p := fmt.Sprintf("<id %d>", len(seen)+1)
		seen[x] = p
		return p
	default:
		return v
	}
}

// startsNowSnapshot is the subscription and its invoices as the API returns
// them, ids normalized, as indented JSON.
func (r *lagRig) startsNowSnapshot(subID string) []byte {
	r.t.Helper()
	at := r.clk.Now(context.Background())
	code, raw := r.do(http.MethodGet, "/v1/subscriptions/"+subID, at, nil)
	if code != http.StatusOK {
		r.t.Fatalf("get subscription: %d %s", code, raw)
	}
	var sub any
	if err := json.Unmarshal(raw, &sub); err != nil {
		r.t.Fatalf("decode subscription: %v", err)
	}
	invs := []any{}
	for _, inv := range r.invoicesOf(subID) {
		code, raw := r.do(http.MethodGet, "/v1/invoices/"+inv.id, at, nil)
		if code != http.StatusOK {
			r.t.Fatalf("get invoice: %d %s", code, raw)
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			r.t.Fatalf("decode invoice: %v", err)
		}
		invs = append(invs, doc)
	}
	// Lines written in one transaction share a created_at, so the API may
	// list them in either order. Sort them by what tells them apart before
	// ids are numbered.
	for _, doc := range invs {
		if m, ok := doc.(map[string]any); ok {
			sortBy(m["line_items"], func(li map[string]any) string { return fmt.Sprint(li["description"]) })
		}
	}
	seen := map[string]string{}
	snap := map[string]any{
		"subscription": normalizeIDs(sub, seen),
		"invoices":     normalizeIDs(invs, seen),
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		r.t.Fatalf("encode snapshot: %v", err)
	}
	return out.Bytes()
}

// sortBy sorts a JSON array of objects by the key each one gives.
func sortBy(v any, key func(map[string]any) string) {
	arr, ok := v.([]any)
	if !ok {
		return
	}
	sort.SliceStable(arr, func(i, j int) bool {
		a, _ := arr[i].(map[string]any)
		b, _ := arr[j].(map[string]any)
		return key(a) < key(b)
	})
}

func startsNowGoldenPath(name string) string {
	return filepath.Join("testdata", "starts_now", name+".json")
}

// checkStartsNowGolden compares got with the golden file, or rewrites the file
// when -update-starts-now-golden is set.
func checkStartsNowGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := startsNowGoldenPath(name)
	if *updateStartsNowGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: the plan set does not match the golden file.\n--- got\n%s\n--- want (%s)\n%s", name, got, path, want)
	}
}

// TestSetPlan_StartsNowByDefault: a plan given to a customer with none is
// active at once. Its request opens one billing interval on the
// subscription's plan from the instant it started and bills nothing; the
// subscription is byte-equal to the golden file. Set on Apr 10, its first
// period is a short one from 00:00 to May 1.
func TestSetPlan_StartsNowByDefault(t *testing.T) {
	r := newLagRigBare(t, 0)
	r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", startsNowAt, map[string]any{"plan_id": r.planA}, http.StatusOK)
	subID := r.activeSubID()
	out := r.must(http.MethodGet, "/v1/subscriptions/"+subID, startsNowAt, nil, http.StatusOK)
	if got := flowStr(out, "status"); got != string(domain.SubscriptionActive) {
		t.Fatalf("status = %q, want active", got)
	}
	if subs, invs := r.customerCounts(); subs != 1 || invs != 0 {
		t.Fatalf("after one plan set: %d subscriptions and %d invoices, want 1 and 0", subs, invs)
	}
	startedAt := flowStr(out, "started_at")
	all := flowCount(t, r.db, `SELECT count(*) FROM billing_intervals WHERE subscription_id = $1`, subID)
	open := flowCount(t, r.db, `SELECT count(*) FROM billing_intervals bi
		JOIN subscriptions s ON s.id = bi.subscription_id
		WHERE bi.subscription_id = $1 AND bi.starts_at = $2 AND bi.ends_at IS NULL
		AND bi.plan_id = s.plan_id`, subID, startedAt)
	if all != 1 || open != 1 || startedAt == flowStr(out, "current_billing_period_start") {
		t.Fatalf("billing intervals: %d, of which %d open from %s on the subscription's plan; want 1, open from its start, after 00:00", all, open, startedAt)
	}
	checkStartsNowGolden(t, "calendar", r.startsNowSnapshot(subID))
}
