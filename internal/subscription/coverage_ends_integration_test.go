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

// ListCustomerMeterCoverageEnds is the fact the usage window's floor is built
// from (ADR-012 amendment 2026-10-22): where the customer's OTHER
// subscriptions stopped covering each meter inside a window. Every row below
// is written by a real writer (create, cancel), or is a row an earlier
// release's plan change in the middle of a period left; the query has to tell the endings that count from
// those that do not.
func TestListCustomerMeterCoverageEnds(t *testing.T) {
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

	// Counted: a cancel (days 3 and 7), and, last below, an earlier release's
	// plan change away from the meter (day 9).
	fired := ivActiveSub(t, store, ctx, tenantID, cust, "cov-fired", planM)
	cancel(fired.ID, 3)
	cxl := ivActiveSub(t, store, ctx, tenantID, cust, "cov-cxl", planM)
	cancel(cxl.ID, 7)

	// Not counted: a subscription canceled before it ever started (it
	// covered nothing); another customer's cancel; a cancel past the period
	// end (sealed AT the period end, the window's bound); a zero-width row
	// (an earlier release's plan change onto the meter on day 10, under a
	// cancel backdated to day 8); and the still-open interval the plan change
	// below leaves on planN.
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

	read := func(from, to time.Time) []string {
		t.Helper()
		got, err := store.ListCustomerMeterCoverageEnds(ctx, tenantID, cust, self.ID, from, to)
		if err != nil {
			t.Fatalf("list coverage ends: %v", err)
		}
		var out []string
		for _, e := range got {
			out = append(out, e.MeterID+"@"+e.EndsAt.UTC().Format("Jan 2"))
		}
		sort.Strings(out)
		return out
	}
	want := []string{"mtr_m@May 10", "mtr_m@May 4", "mtr_m@May 8"}
	if got := read(ivPS, ivPE); !equalStrings(got, want) {
		t.Errorf("coverage ends in [%v, %v) = %v, want %v", ivPS, ivPE, got, want)
	}
	// The window is open at both ends: an end exactly at `from` is not in it.
	if got := read(day(7), ivPE); !equalStrings(got, []string{"mtr_m@May 10"}) {
		t.Errorf("coverage ends from the day-7 cancel's own instant = %v, want the day-9 end only", got)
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
