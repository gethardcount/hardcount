package api

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestE2E_CreditWarning runs the credit_warning job on two servers over one
// database, against the live figure usage moves. credit.balance_low is sent
// once per crossing of the level: not again while the figure stays under it,
// on either server, nor after a top-up too small to reach the level; again
// after a top-up lifts the figure back and usage takes it under once more. A
// customer who never held credit is never warned, a run whose lease was taken
// writes nothing, and an expiry is found with no usage and no entry.
func TestE2E_CreditWarning(t *testing.T) {
	db := testutil.SetupTestDB(t)
	srv := NewServer(db, clock.Real(), nil)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	replica := NewServer(db, clock.Real(), nil)
	tenantID := testutil.CreateTestTenant(t, db, "Credit Warning Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	do := func(status int, method, path string, body any) map[string]any {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body}).want(t, status, method+" "+path).body
	}
	meter := flowStr(do(201, "POST", "/v1/meters", map[string]any{"event_name": "cw_calls", "name": "Calls", "unit": "calls"}), "id")
	plan := flowStr(do(201, "POST", "/v1/plans", map[string]any{
		"code": "cw", "name": "CW", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meter, "unit_amount_cents": "1"}},
	}), "id")
	flowDo(t, ts, "PUT", "/v1/settings", flowReq{
		cookie: flowSignIn(t, db, ts, tenantID),
		body:   map[string]any{"credit_balance_low_threshold_cents": 1000},
	}).want(t, 200, "set the level")
	customer := func(ext string) string {
		t.Helper()
		return flowStr(do(201, "POST", "/v1/customers", map[string]any{"external_id": ext, "display_name": ext, "plan_id": plan}), "id")
	}
	acme, card := customer("cw-acme"), customer("cw-card")
	grantTo := func(cust string, cents int) {
		t.Helper()
		do(201, "POST", "/v1/credits/grant", map[string]any{"customer_id": cust, "currency": "USD", "amount_cents": cents, "description": "credit"})
	}
	grant := func(cents int) { t.Helper(); grantTo(acme, cents) }
	uses := 0
	use := func(ext string, calls int) {
		t.Helper()
		uses++
		do(201, "POST", "/v1/usage-events", map[string]any{
			"external_customer_id": ext, "event_name": "cw_calls", "quantity": calls, "idempotency_key": fmt.Sprintf("cw-%d", uses),
		})
	}
	admin := testutil.AdminPool(t)
	lease := leadertest.Token(t, admin, testutil.AtRealTime(), leader.RoleCreditWarning)
	lows := func(cust string) []outboxEvent {
		t.Helper()
		var out []outboxEvent
		for _, ev := range outboxEvents(t, db, tenantID) {
			if ev.Type == domain.EventCreditBalanceLow && domain.WebhookEventCustomerID(ev.Type, ev.Data) == cust {
				out = append(out, ev)
			}
		}
		return out
	}
	warnings := func(when string, want int) {
		t.Helper()
		if n := len(lows(acme)); n != want {
			t.Errorf("%s: %d warnings, want %d", when, n, want)
		}
	}
	warned := func() bool {
		t.Helper()
		tx, err := db.BeginTx(postgres.WithLivemode(context.Background(), false), postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer postgres.Rollback(tx)
		var at *string
		if err := tx.QueryRow(`SELECT credit_low_warned_at::text FROM customers WHERE id = $1`, acme).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at != nil
	}

	grant(5000)
	use("cw-card", 2000) // no credit: 2000 past zero, and never warned
	srv.CreditWarner.Run(lease)
	warnings("5000 left", 0)

	use("cw-acme", 4200)
	srv.CreditWarner.Run(lease)
	warnings("800 left", 1)
	use("cw-acme", 100)
	srv.CreditWarner.Run(lease)
	replica.CreditWarner.Run(lease)
	warnings("700 left, on both servers", 1)

	grant(200)
	srv.CreditWarner.Run(lease)
	warnings("a top-up to 900", 1)
	if !warned() {
		t.Error("a top-up short of the level re-armed the warning")
	}
	grant(2000)
	srv.CreditWarner.Run(lease)
	if warned() {
		t.Error("a top-up to 2900 left the warning set")
	}
	use("cw-acme", 2000)
	srv.CreditWarner.Run(lease)
	warnings("900 left after the top-up", 2)

	// Another holder takes the lease: the old one's runs write nothing.
	grant(2000)
	taken := leadertest.Token(t, admin, testutil.AtRealTime(), leader.RoleCreditWarning)
	srv.CreditWarner.Run(lease)
	if !warned() {
		t.Error("a run on a lost lease re-armed the warning")
	}
	srv.CreditWarner.Run(taken)
	use("cw-acme", 2000)
	srv.CreditWarner.Run(lease)
	warnings("a run on a lost lease", 2)
	replica.CreditWarner.Run(taken)
	warnings("the new holder's run", 3)
	if n := len(lows(card)); n != 0 {
		t.Errorf("%d warnings for a customer who never held credit", n)
	}

	// Credit that expires lowers the figure before the sweep writes an entry.
	// The customer's rows are older than any run's window: only the expiry
	// finds them.
	quiet := customer("cw-quiet")
	grantTo(quiet, 500)
	grantTo(quiet, 1500)
	if _, err := admin.Exec(`UPDATE customer_credit_ledger SET created_at = now() - interval '2 hours',
		expires_at = CASE WHEN amount_cents = 1500 THEN now() - interval '1 minute' END WHERE customer_id = $1`, quiet); err != nil {
		t.Fatal(err)
	}
	replica.CreditWarner.Run(taken)
	if got := lows(quiet); len(got) != 1 || got[0].Data["reason"] != "expiry" {
		t.Errorf("after an expiry: %v, want one warning with reason expiry", got)
	}
}
