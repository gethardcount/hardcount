package litellm

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"testing"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// rowErrorRig is the LiteLLM door on real Postgres, with the customer cus_known
// and the tokens meter.
type rowErrorRig struct {
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	h        *Handler
}

func newRowErrorRig(t *testing.T, name string) *rowErrorRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO customers (id, tenant_id, external_id, display_name, email) VALUES ($1, $2, 'cus_known', 'Known', 'known@example.com')`, postgres.NewID("hc_cus"), tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meters (id, tenant_id, name, event_name, unit, aggregation) VALUES ($1, $2, 'Tokens', 'tokens', 'tokens', 'sum')`, postgres.NewID("hc_mtr"), tenantID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	svc := usage.NewService(usage.NewPostgresStore(db))
	return &rowErrorRig{db: db, ctx: ctx, tenantID: tenantID,
		h: New(customer.NewPostgresStore(db), pricing.NewService(pricing.NewPostgresStore(db)), svc, svc)}
}

// refusedAsRowError posts p and checks the call is refused as its row's
// error in a 200, with nothing written or held.
func (r *rowErrorRig) refusedAsRowError(t *testing.T, p StandardLoggingPayload) {
	t.Helper()
	code, body := postSpendWithCtx(t, r.h, r.ctx, r.tenantID, p)
	var resp SpendResponse
	_ = json.Unmarshal([]byte(body), &resp)
	if code != http.StatusOK || len(resp.Errors) != 1 || resp.Accepted != 0 || resp.Held != 0 {
		t.Errorf("%d %s, want 200 with the call refused as its row's error", code, body)
	}
}

// TestSpend_NULInATextFieldIsTheRowsError_RealStore: a call whose user, id or
// model holds a NUL character is refused as that row's error, and nothing is
// written or held. A Postgres text or jsonb value cannot hold the character:
// the user goes to the customer lookup, the id into every event key, and the
// model into the stored dimensions, so the write would fail on every resend,
// and a 503 would have LiteLLM resend the call until its retries ran out.
func TestSpend_NULInATextFieldIsTheRowsError_RealStore(t *testing.T) {
	r := newRowErrorRig(t, "LiteLLM NUL Text")
	for name, change := range map[string]func(p *StandardLoggingPayload){
		"user":                 func(p *StandardLoggingPayload) { p.User = "cus\x00known" },
		"id":                   func(p *StandardLoggingPayload) { p.ID = "nul-id\x00" },
		"id, customer held":    func(p *StandardLoggingPayload) { p.User, p.ID = "cus_not_yet", "nul-held-id\x00" },
		"model":                func(p *StandardLoggingPayload) { p.Model = "claude\x00" },
		"model, customer held": func(p *StandardLoggingPayload) { p.User, p.Model = "cus_not_yet", "claude\x00" },
	} {
		t.Run(name, func(t *testing.T) {
			p := spendPayload("nul-" + name)
			p.User = "cus_known"
			change(&p)
			r.refusedAsRowError(t, p)
		})
	}
}

// TestSpend_KeyOverTheCapIsTheRowsError_RealStore: a call type billed by its
// whole id keeps the id in its keys whatever its length, so a call whose id
// is past the key cap is refused as its row's error. Past the index's row
// limit, its INSERT failed on every resend and answered 503 for the whole
// LiteLLM batch.
func TestSpend_KeyOverTheCapIsTheRowsError_RealStore(t *testing.T) {
	r := newRowErrorRig(t, "LiteLLM Key Over The Cap")
	// Characters that do not compress, so the index entry stays over its limit.
	const symbols = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	rng, id := rand.New(rand.NewPCG(1, 2)), make([]byte, 6000)
	for i := range id {
		id[i] = symbols[rng.IntN(len(symbols))]
	}
	p := spendPayload(string(id))
	p.User = "cus_known"
	if _, wholeID := billedByIDBefore[p.CallType]; !wholeID {
		t.Fatalf("call type %q is not billed by its whole id", p.CallType)
	}
	r.refusedAsRowError(t, p)
}
