package subscription

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Every active subscription of a customer is listed up to 1000. One more is an
// error, not a list that leaves one out.
func TestListLiveByCustomer_RefusesMoreThan1000(t *testing.T) {
	r := newOnePlanRig(t, "list live cap")
	ctx := r.ctx
	plan := r.plan("cap")
	first := r.mustCreate(r.custID, "cap-0", plan)
	// Raw SQL: a customer has one active subscription per plan, so this many
	// through the service need as many plans.
	seed := func(from, to int) {
		t.Helper()
		tx, err := r.db.BeginTx(ctx, postgres.TxTenant, r.tenantID)
		if err != nil {
			t.Fatal(err)
		}
		defer postgres.Rollback(tx)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, plan_id, status, billing_time)
			SELECT 'hc_sub_cap' || g, tenant_id, 'cap-' || g, display_name, customer_id, plan_id, status, billing_time
			FROM subscriptions, generate_series($2::int, $3::int) g WHERE id = $1`, first.ID, from, to); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	seed(1, 999)
	if subs, err := r.store.ListLiveByCustomer(ctx, r.tenantID, r.custID); err != nil || len(subs) != 1000 {
		t.Fatalf("%d subscriptions, err %v; want 1000", len(subs), err)
	}
	seed(1000, 1000)
	if subs, err := r.store.ListLiveByCustomer(ctx, r.tenantID, r.custID); err == nil {
		t.Errorf("%d subscriptions, want an error", len(subs))
	}
}
