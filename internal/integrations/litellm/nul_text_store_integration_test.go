package litellm

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// TestSpend_NULInATextFieldIsTheRowsError_RealStore: a call whose user, id or
// model holds a NUL character is refused as that row's error, and nothing is
// written or held. A Postgres text or jsonb value cannot hold the character:
// the user goes to the customer lookup, the id into every event key, and the
// model into the stored dimensions, so the write would fail on every resend,
// and a 503 would have LiteLLM resend the call until its retries ran out.
func TestSpend_NULInATextFieldIsTheRowsError_RealStore(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "LiteLLM NUL Text")
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO customers (id, tenant_id, external_id, display_name, email) VALUES ($1, $2, 'cus_nul', 'NUL', 'nul@example.com')`, postgres.NewID("hc_cus"), tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meters (id, tenant_id, name, event_name, unit, aggregation) VALUES ($1, $2, 'Tokens', 'tokens', 'tokens', 'sum')`, postgres.NewID("hc_mtr"), tenantID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	svc := usage.NewService(usage.NewPostgresStore(db))
	h := New(customer.NewPostgresStore(db), pricing.NewService(pricing.NewPostgresStore(db)), svc, svc)

	for name, change := range map[string]func(p *StandardLoggingPayload){
		"user":                 func(p *StandardLoggingPayload) { p.User = "cus\x00nul" },
		"id":                   func(p *StandardLoggingPayload) { p.ID = "nul-id\x00" },
		"model":                func(p *StandardLoggingPayload) { p.Model = "claude\x00" },
		"model, customer held": func(p *StandardLoggingPayload) { p.User, p.Model = "cus_not_yet", "claude\x00" },
	} {
		t.Run(name, func(t *testing.T) {
			p := spendPayload("nul-" + name)
			p.User = "cus_nul"
			change(&p)
			code, body := postSpendWithCtx(t, h, ctx, tenantID, p)
			var r SpendResponse
			_ = json.Unmarshal([]byte(body), &r)
			if code != http.StatusOK || len(r.Errors) != 1 || r.Accepted != 0 || r.Held != 0 {
				t.Errorf("%d %s, want 200 with the call refused as its row's error", code, body)
			}
		})
	}
}
