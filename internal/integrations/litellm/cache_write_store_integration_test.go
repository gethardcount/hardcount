package litellm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// writeFixture is the LiteLLM door on real Postgres, for calls with cache
// tokens.
type writeFixture struct {
	t        *testing.T
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	h        *Handler
}

func newWriteFixture(t *testing.T, name string) *writeFixture {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	svc := usage.NewService(usage.NewPostgresStore(db))
	return &writeFixture{t: t, db: db, ctx: ctx, tenantID: tenantID,
		h: New(customer.NewPostgresStore(db), pricing.NewService(pricing.NewPostgresStore(db)), svc)}
}

// probeCall is the split fixture for one customer under a chosen id.
func (f *writeFixture) probeCall(id, user string) StandardLoggingPayload {
	p := mockAnthropicRecord(f.t, "cache-write-5m-1h")
	p.ID, p.EndUser = id, user
	return p
}

func (f *writeFixture) spend(p StandardLoggingPayload) (int, SpendResponse) {
	f.t.Helper()
	code, body := postSpendWithCtx(f.t, f.h, f.ctx, f.tenantID, p)
	var r SpendResponse
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			f.t.Fatalf("decode %s: %v", body, err)
		}
	}
	return code, r
}

func (f *writeFixture) mustSpend(p StandardLoggingPayload) SpendResponse {
	f.t.Helper()
	code, r := f.spend(p)
	if code != http.StatusOK {
		f.t.Fatalf("spend %s: status %d", p.ID, code)
	}
	return r
}

// customerAndMeter creates the customer with this external id and the
// tokens meter.
func (f *writeFixture) customerAndMeter(externalID string) {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		f.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	customerID := postgres.NewID("hc_cus")
	if _, err := tx.ExecContext(f.ctx, `INSERT INTO customers (id, tenant_id, external_id, display_name, email) VALUES ($1, $2, $3, 'Writes', 'writes@example.com')`, customerID, f.tenantID, externalID); err != nil {
		f.t.Fatalf("customer: %v", err)
	}
	var meterID string
	if err := tx.QueryRowContext(f.ctx, `SELECT id FROM meters WHERE event_name = 'tokens'`).Scan(&meterID); err != nil {
		meterID = postgres.NewID("hc_mtr")
		if _, err := tx.ExecContext(f.ctx, `INSERT INTO meters (id, tenant_id, name, event_name, unit) VALUES ($1, $2, 'Tokens', 'tokens', 'tokens')`, meterID, f.tenantID); err != nil {
			f.t.Fatalf("meter: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatalf("commit: %v", err)
	}
}

// rows returns the quantity stored per token type for one call id.
func (f *writeFixture) rows(id string) map[string]int64 {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		f.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	rs, err := tx.QueryContext(f.ctx, `SELECT idempotency_key, quantity FROM usage_events WHERE idempotency_key LIKE $1 || ':%'`, id)
	if err != nil {
		f.t.Fatalf("query: %v", err)
	}
	defer func() { _ = rs.Close() }()
	out := map[string]int64{}
	for rs.Next() {
		var key string
		var qty decimal.Decimal
		if err := rs.Scan(&key, &qty); err != nil {
			f.t.Fatalf("scan: %v", err)
		}
		out[key[len(id)+1:]] = qty.IntPart()
	}
	if err := rs.Err(); err != nil {
		f.t.Fatalf("rows: %v", err)
	}
	return out
}

var splitRows = map[string]int64{TokenTypeInput: 1000, TokenTypeCacheWrite5m: 40000, TokenTypeCacheWrite1h: 60000, TokenTypeOutput: 500}

func (f *writeFixture) expectRows(what, id string, want map[string]int64) {
	f.t.Helper()
	if got := f.rows(id); !sameQuantities(got, want) {
		f.t.Errorf("%s: rows for %s = %v, want %v", what, id, got, want)
	}
}

// One call can reach Hardcount as records that split its prompt differently:
// with its cache reads and writes apart, with the reads alone apart, or with
// everything inside the input. Whichever is stored first stays, and any other
// one adds nothing, so no token of the call bills twice. The all-cached call
// is the one whose input would be empty: its records meet on an input row of 0.
// Mutation-verify: write a call's missing rows beside its stored ones → the
// later shapes add their cache rows; skip an input row of 0 → the all-cached
// call bills twice.
func TestSpend_FirstRecordOfACallStays_RealStore(t *testing.T) {
	f := newWriteFixture(t, "LiteLLM call shapes")
	f.customerAndMeter("cus_shape")
	five := int64(3000)
	record := func(id string, u Usage) StandardLoggingPayload {
		return StandardLoggingPayload{ID: id, CallType: "acompletion", EndUser: "cus_shape",
			Model: "claude-sonnet-4-5", CustomLLMProvider: "anthropic", EndTime: 1700000003, Usage: &u}
	}
	type shape struct {
		name  string
		usage Usage
		rows  map[string]int64
	}
	calls := map[string][]shape{
		"a prompt partly cached": {
			{"full", Usage{PromptTokens: 10000, CompletionTokens: 500, CacheReadInputTokens: 4000, CacheCreationInputTokens: 3000,
				PromptTokensDetails: &PromptTokensDetails{CacheCreationTokenDetails: &CacheCreationTokenDetails{Ephemeral5mInputTokens: &five}}},
				map[string]int64{TokenTypeInput: 3000, TokenTypeCacheRead: 4000, TokenTypeCacheWrite5m: 3000, TokenTypeOutput: 500}},
			{"reads", Usage{PromptTokens: 10000, CompletionTokens: 500, CacheReadInputTokens: 4000},
				map[string]int64{TokenTypeInput: 6000, TokenTypeCacheRead: 4000, TokenTypeOutput: 500}},
			{"plain", Usage{PromptTokens: 10000, CompletionTokens: 500},
				map[string]int64{TokenTypeInput: 10000, TokenTypeOutput: 500}},
		},
		"a prompt all cached, no output": {
			{"reads", Usage{PromptTokens: 10000, CacheReadInputTokens: 10000},
				map[string]int64{TokenTypeInput: 0, TokenTypeCacheRead: 10000}},
			{"plain", Usage{PromptTokens: 10000}, map[string]int64{TokenTypeInput: 10000}},
		},
	}
	n := 0
	for name, shapes := range calls {
		for _, first := range shapes {
			for _, second := range shapes {
				n++
				id := fmt.Sprintf("shape-%d", n)
				if r := f.mustSpend(record(id, first.usage)); r.Accepted != len(first.rows) || r.Deduplicated != 0 {
					t.Errorf("%s, %s first: %+v, want %d accepted", name, first.name, r, len(first.rows))
				}
				if r := f.mustSpend(record(id, second.usage)); r.Accepted != 0 || r.Deduplicated != len(second.rows) {
					t.Errorf("%s, %s then %s: %+v, want %d deduplicated", name, first.name, second.name, r, len(second.rows))
				}
				f.expectRows(name+", "+first.name+" then "+second.name, id, first.rows)
			}
		}

		// Every shape twice, at once: one is stored whole, and no send waits
		// for another in a circle (a 503).
		id := fmt.Sprintf("shape-race-%d", n)
		var wg sync.WaitGroup
		for _, s := range append(shapes, shapes...) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if code, body := postSpendWithCtx(t, f.h, f.ctx, f.tenantID, record(id, s.usage)); code != http.StatusOK {
					t.Errorf("%s, %s in the race: %d %s", name, s.name, code, body)
				}
			}()
		}
		wg.Wait()
		got := f.rows(id)
		if !slices.ContainsFunc(shapes, func(s shape) bool { return sameQuantities(got, s.rows) }) {
			t.Errorf("%s, all at once: stored %v, want exactly one record's rows", name, got)
		}
	}
}

// A call is one transaction. A failure on its last insert (here a trigger
// that refuses the 1-hour write row) leaves nothing of it: the batch is
// refused with 503, LiteLLM resends it, and the resend stores all of it.
// With one transaction per event the input and 5-minute rows would commit
// first, and the resend would find the call already stored and add nothing.
// Mutation-verify: one transaction per event → input and cache_write_5m
// rows survive the failure.
func TestSpend_CallIsOneTransaction_RealStore(t *testing.T) {
	f := newWriteFixture(t, "LiteLLM writes fault")
	f.customerAndMeter("cus_fault")
	admin := testutil.AdminPool(t)
	if _, err := admin.ExecContext(f.ctx, `
		CREATE OR REPLACE FUNCTION test_refuse_fault_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected fault on %', NEW.idempotency_key; END $$;
		CREATE TRIGGER test_refuse_fault_write BEFORE INSERT ON usage_events
		FOR EACH ROW WHEN (NEW.idempotency_key = 'fault-1:cache_write_1h')
		EXECUTE FUNCTION test_refuse_fault_write();
	`); err != nil {
		t.Fatalf("install fault: %v", err)
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		if _, err := admin.ExecContext(context.Background(), `
			DROP TRIGGER IF EXISTS test_refuse_fault_write ON usage_events;
			DROP FUNCTION IF EXISTS test_refuse_fault_write();`); err != nil {
			t.Errorf("drop fault: %v", err)
		}
	}
	t.Cleanup(drop)

	if code, r := f.spend(f.probeCall("fault-1", "cus_fault")); code != http.StatusServiceUnavailable {
		t.Fatalf("faulted call: status %d (%+v), want 503", code, r)
	}
	f.expectRows("after the fault", "fault-1", map[string]int64{})

	drop()
	if r := f.mustSpend(f.probeCall("fault-1", "cus_fault")); r.Accepted != 4 {
		t.Errorf("retry = %+v, want 4 accepted", r)
	}
	f.expectRows("after the retry", "fault-1", splitRows)
}

// A LiteLLM response-cache hit stores nothing.
func TestSpend_CacheHitStoresNothing_RealStore(t *testing.T) {
	f := newWriteFixture(t, "LiteLLM cache hit")
	f.customerAndMeter("cus_hit")
	p := mockAnthropicRecord(t, "cache-hit")
	p.EndUser = "cus_hit"
	if r := f.mustSpend(p); r.Skipped != 1 || r.CacheHits != 1 || r.Accepted != 0 {
		t.Errorf("cache hit = %+v, want skipped 1 and cache_hits 1", r)
	}
	f.expectRows("cache hit", p.ID, map[string]int64{})
}
