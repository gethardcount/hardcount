package subscription

import (
	"context"
	"database/sql"
	"sort"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// ListCustomerEndedCoverage is what the usage window's floor is built from
// (ADR-012 amendment 2026-10-22): the customer's OTHER subscriptions with an
// interval that ended inside a window, each with all its intervals. Every row
// below is written by a real writer (create, cancel), or is a row an earlier
// release's plan change in the middle of a period left; the query has to tell
// the endings that count from those that do not. Which meters an end counts
// is the billing engine's (billing.CoverageEnds).
//
// Mutation: return only the rows that ended in the window → moved comes back
// with 1 of its 2 rows.
func TestListCustomerEndedCoverage(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Coverage Ends")
	cust := ivCustomer(t, db, ctx, tenantID, "cus_cov")
	otherCust := ivCustomer(t, db, ctx, tenantID, "cus_cov_other")
	plan := func(code string, meters ...string) string {
		t.Helper()
		return createPlanPricing(t, db, ctx, tenantID, domain.Plan{
			Code: code, Name: code, Currency: "USD",
			Status: domain.PlanActive,
		}, meters...).ID
	}
	planM := plan("cov-m", "mtr_m")
	planN := plan("cov-n", "mtr_n")
	planNone := plan("cov-none")
	store := NewPostgresStore(db)
	day := func(n int) time.Time { return ivPS.Add(time.Duration(n) * 24 * time.Hour) }
	at := func(n int) context.Context { return clock.WithEffectiveNow(ctx, day(n)) }
	cancel := func(subID string, n int) {
		t.Helper()
		if _, err := cancelNow(at(n), store, tenantID, subID); err != nil {
			t.Fatalf("cancel %s: %v", subID, err)
		}
	}

	// The subscription asking: its own ends never count.
	self := ivActiveSub(t, store, ctx, tenantID, cust, "cov-self", planM)
	cancel(self.ID, 5)

	// Counted: a cancel (days 3 and 7); the plan change below that ends its
	// planNone row on day 10; and, last below, an earlier release's plan
	// change away from planM (day 9).
	fired := ivActiveSub(t, store, ctx, tenantID, cust, "cov-fired", planM)
	cancel(fired.ID, 3)
	cxl := ivActiveSub(t, store, ctx, tenantID, cust, "cov-cxl", planM)
	cancel(cxl.ID, 7)

	// Not counted: a subscription canceled before it ever started (it
	// covered nothing); another customer's cancel; and a cancel past the
	// period end (sealed AT the period end, the window's bound). zw's
	// zero-width row (an earlier release's plan change onto planM on day 10,
	// under a cancel backdated to day 8) and moved's still-open row on planN
	// come back with their subscriptions, which count through another row;
	// billing.CoverageEnds skips them.
	//
	// A subscription canceled before it ever started (a draft in earlier
	// releases, or canceled by migration 00235) has no start, no period and
	// no billing interval. No writer makes one, so it is set by hand.
	draft := ivActiveSub(t, store, ctx, tenantID, cust, "cov-draft", planM)
	if err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM billing_intervals WHERE subscription_id = $1`, draft.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE subscriptions
			SET status = 'canceled', canceled_at = $1, started_at = NULL,
			    current_billing_period_start = NULL, current_billing_period_end = NULL, next_billing_at = NULL
			WHERE id = $2`, day(12), draft.ID)
		return err
	}); err != nil {
		t.Fatalf("cancel it before it started: %v", err)
	}
	other := ivActiveSub(t, store, ctx, tenantID, otherCust, "cov-other", planM)
	cancel(other.ID, 6)
	late := ivActiveSub(t, store, ctx, tenantID, cust, "cov-late", planM)
	cancel(late.ID, 40)
	zw := ivActiveSub(t, store, ctx, tenantID, cust, "cov-zw", planNone)
	testutil.EarlierReleasePlanChange(t, ctx, db, tenantID, zw.ID, day(10), planM)
	cancel(zw.ID, 8)
	// Last, as a customer has one active subscription: it stays active.
	moved := ivActiveSub(t, store, ctx, tenantID, cust, "cov-moved", planM)
	testutil.EarlierReleasePlanChange(t, ctx, db, tenantID, moved.ID, day(9), planN)

	names := map[string]string{fired.ID: "fired", cxl.ID: "cxl", zw.ID: "zw", moved.ID: "moved", late.ID: "late", draft.ID: "draft", other.ID: "other"}
	read := func(from, to time.Time) []string {
		t.Helper()
		got, err := store.ListCustomerEndedCoverage(ctx, tenantID, cust, self.ID, from, to)
		if err != nil {
			t.Fatalf("list ended coverage: %v", err)
		}
		var out []string
		for _, r := range got {
			all, err := store.ListPlanIntervals(ctx, tenantID, r.Subscription.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Intervals) != len(all) {
				t.Errorf("%s: %d intervals, want all %d: its pins need every row", names[r.Subscription.ID], len(r.Intervals), len(all))
			}
			out = append(out, names[r.Subscription.ID])
		}
		sort.Strings(out)
		return out
	}
	if got, want := read(ivPS, ivPE), []string{"cxl", "fired", "moved", "zw"}; !equalStrings(got, want) {
		t.Errorf("ended coverage in [%v, %v) = %v, want %v", ivPS, ivPE, got, want)
	}
	// The window is open at both ends: an end exactly at `from` is not in it.
	if got, want := read(day(7), ivPE), []string{"moved", "zw"}; !equalStrings(got, want) {
		t.Errorf("ended coverage from the day-7 cancel's own instant = %v, want %v", got, want)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
