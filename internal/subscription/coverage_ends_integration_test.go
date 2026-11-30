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
// is written by a real writer (create, cancel, the close's fire of a
// scheduled cancel), or is a row an earlier release's plan change in the
// middle of a period left; the query has to tell the endings that count from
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
			Code: code, Name: code, Currency: "USD", BillingInterval: domain.BillingMonthly,
			BaseBillTiming: domain.BillInArrears, Status: domain.PlanActive,
		}, meters...).ID
	}
	planM := plan("cov-m", "mtr_m")
	planN := plan("cov-n", "mtr_n")
	planO := plan("cov-o", "mtr_o")
	planNone := plan("cov-none")
	store := NewPostgresStore(db)
	day := func(n int) time.Time { return ivPS.Add(time.Duration(n) * 24 * time.Hour) }
	at := func(n int) context.Context { return clock.WithEffectiveNow(ctx, day(n)) }
	fire := func(subID string, n int) {
		t.Helper()
		fresh, err := store.Get(ctx, tenantID, subID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if err := store.WithTenantTx(ctx, tenantID, func(tx *sql.Tx) error {
			_, err := store.FireScheduledCancellationTx(ctx, tx, tenantID, subID, SnapshotOf(fresh), day(n))
			return err
		}); err != nil {
			t.Fatalf("fire the cancel of %s: %v", subID, err)
		}
	}
	cancel := func(subID string, n int) {
		t.Helper()
		if _, err := cancelNow(at(n), store, tenantID, subID); err != nil {
			t.Fatalf("cancel %s: %v", subID, err)
		}
	}

	// The subscription asking: its own ends never count.
	self := ivActiveSub(t, store, ctx, tenantID, cust, "cov-self", planM)
	cancel(self.ID, 5)

	// Counted: a scheduled cancel the close fires (day 3), an immediate
	// cancel (day 7), an earlier release's plan change away from the meter
	// (day 9).
	fired := ivActiveSub(t, store, ctx, tenantID, cust, "cov-fired", planM)
	fire(fired.ID, 3)
	cxl := ivActiveSub(t, store, ctx, tenantID, cust, "cov-cxl", planM)
	cancel(cxl.ID, 7)
	moved := ivActiveSub(t, store, ctx, tenantID, cust, "cov-moved", planM)
	testutil.EarlierReleasePlanChange(t, ctx, db, tenantID, moved.ID, day(9), planN)

	// Not counted: a still-open interval; a subscription canceled before it
	// ever started (it covered nothing); another customer's cancel; a cancel past
	// the period end (sealed AT the period end, the window's bound); a
	// zero-width row (an earlier release's plan change onto the meter on day
	// 10, under a cancel backdated to day 8).
	ivActiveSub(t, store, ctx, tenantID, cust, "cov-open", planO)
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
	fire(zw.ID, 8)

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
