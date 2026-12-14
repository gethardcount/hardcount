package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// One usage window for every closer (ADR-012, amendments 2026-10-22 and
// 2026-12-14). Usage is aggregated per customer and meter, with no
// subscription key. A subscription's period starts at midnight of the day it
// started, but it bills usage only from the instant it started: its billing
// interval starts there. So that day's usage before then is the earlier
// subscription's, up to its end, or no one's. The tests below fail when a
// closer bills from the period start: the cycle close, the immediate
// cancel, or the preview.
//
// Day D is 2026-04-10 (the tenant zone is UTC). The meter prices 1c per call.

var uwDay = time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)

// dayAt is h:m on day D.
func dayAt(h, m int) time.Time {
	return uwDay.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
}

// newSub puts the rig's customer on planID at `at` and points the rig at the
// new record. A customer on a plan has it ended first, as a move does.
func (r *lagRig) newSub(planID string, at time.Time) string {
	r.t.Helper()
	r.setPlan(at, planID)
	return r.subID
}

// invoicesOf is invoices() for another subscription of the rig's customer.
func (r *lagRig) invoicesOf(subID string) []lagInvoice {
	r.t.Helper()
	keep := r.subID
	r.subID = subID
	defer func() { r.subID = keep }()
	return r.invoices()
}

// usageOf sums the usage lines of invs.
func usageOf(invs []lagInvoice) int64 {
	var n int64
	for _, i := range invs {
		n += i.sum("usage")
	}
	return n
}

// wantUsageStarts checks that every usage line on inv starts at want.
func wantUsageStarts(t *testing.T, what string, inv lagInvoice, want time.Time) {
	t.Helper()
	seen := false
	for _, l := range inv.lines {
		if l.typ != "usage" {
			continue
		}
		seen = true
		if l.start == nil || !l.start.Equal(want) {
			t.Errorf("%s: usage line (%dc) starts %v, want %v", what, l.amount, l.start, want)
		}
	}
	if !seen {
		t.Errorf("%s: no usage line", what)
	}
}

// uwCtx is a scheduler ctx at the instant at, in live mode (the rig's key is
// a live key).
func uwCtx(at time.Time) context.Context {
	return postgres.WithLivemode(clock.WithEffectiveNow(context.Background(), at), true)
}

// previewUsage is the usage total of the subscription's preview at `at`.
func (r *lagRig) previewUsage(at time.Time) int64 {
	r.t.Helper()
	return r.previewSum(at, "usage")
}

// previewSum sums the amounts of the default-window preview's lines of one
// line type.
func (r *lagRig) previewSum(at time.Time, lineType string) int64 {
	r.t.Helper()
	out := r.must(http.MethodPost, "/v1/invoices/create_preview", at,
		map[string]any{"customer_id": r.custID, "subscription_id": r.subID}, http.StatusOK)
	lines, _ := out["lines"].([]any)
	var n int64
	for _, raw := range lines {
		l, _ := raw.(map[string]any)
		if l["line_type"] == lineType {
			c, _ := l["amount_cents"].(float64)
			n += int64(c)
		}
	}
	return n
}

// closePeriod runs billing one hour after the subscription's current period
// ends and returns its cycle invoice for the period that started at start.
func (r *lagRig) closePeriod(start time.Time) lagInvoice {
	r.t.Helper()
	pe := r.sub().CurrentBillingPeriodEnd
	if pe == nil {
		r.t.Fatalf("subscription has no period end")
	}
	r.run(pe.Add(time.Hour))
	return r.cycleInvoice(r.invoices(), start)
}

const usageOnceCheck = "usage_billed_once_per_customer_meter_window"

// wantUsageBilledOnce runs the doctor and wants no usage instant of a
// customer's meter on two live invoices.
func wantUsageBilledOnce(t *testing.T) {
	t.Helper()
	found := false
	for _, c := range doctor.Checks {
		if c.Name == usageOnceCheck {
			found = true
		}
	}
	if !found {
		t.Fatalf("the doctor has no %s check", usageOnceCheck)
	}
	res := doctor.Run(context.Background(), testutil.AdminPool(t), doctor.Checks)
	for _, e := range res.Errors {
		t.Errorf("doctor check failed to run: %v", e)
	}
	for _, v := range res.Violations {
		if v.Check.Name == usageOnceCheck {
			t.Errorf("doctor: usage billed twice: %s %s", v.RowID, v.Detail)
		}
	}
}

// --- B4: a same-day cancel and recreate bills the day's usage once ----------

// TestUsageWindow_CancelRecreateSameDay_BillsUsageOnce: subscription A starts
// at 08:00 on day D and is canceled at 10:00; its final invoice bills the
// usage to 10:00. Subscription B starts on the same meter at 11:00, so its
// period starts at midnight (ADR-012), but it bills usage only from 11:00.
// The 50 calls between A's cancel and B's start are on no invoice.
func TestUsageWindow_CancelRecreateSameDay_BillsUsageOnce(t *testing.T) {
	r := newLagRigBare(t, 0)
	subA := r.newSub(r.planA, dayAt(8, 0))
	r.ingest(dayAt(9, 0), 100)
	r.cancelNow(dayAt(10, 0))
	if got := usageOf(r.invoicesOf(subA)); got != 100 {
		t.Errorf("A's usage = %dc, want 100c (to its cancel)", got)
	}
	r.ingest(dayAt(10, 30), 50)
	subB := r.newSub(r.planB, dayAt(11, 0))
	r.ingest(dayAt(12, 0), 20)

	cyc := r.closePeriod(uwDay)
	if got := cyc.sum("usage"); got != 20 {
		t.Errorf("B's usage = %dc, want 20c: from its start", got)
	}
	wantUsageStarts(t, "B's cycle invoice", cyc, dayAt(11, 0))
	if got := usageOf(r.invoicesOf(subA)) + usageOf(r.invoicesOf(subB)); got != 120 {
		t.Errorf("usage over the customer's live invoices = %dc, want 120c: the 50c between A's cancel and B's start is no one's", got)
	}
	wantUsageBilledOnce(t)
}

// TestUsageWindow_PreviewAndCloseAfterSameDayCancel_BillUsageFromTheStartOnce:
// A runs from 08:00 on day D and is canceled at 10:00; its final
// invoice bills the 40 calls of 09:00. B starts on the same meter at 11:00,
// so its period starts at midnight. B's preview bills its usage from 11:00,
// and so does its close. B's plan is priced at B's start (ADR-130 §4 step 3,
// amended 2026-10-26), so a price edit at 18:30 applies from the next
// period.
//
// Mutation: pin the plan at the edit, and the close bills 20c.
func TestUsageWindow_PreviewAndCloseAfterSameDayCancel_BillUsageFromTheStartOnce(t *testing.T) {
	r := newLagRigBare(t, 0)
	subA := r.newSub(r.planA, dayAt(8, 0))
	r.ingest(dayAt(9, 0), 40)
	r.cancelNow(dayAt(10, 0))
	r.newSub(r.planB, dayAt(11, 0))
	plan := r.must(http.MethodGet, "/v1/plans/"+r.planB, dayAt(18, 30), nil, http.StatusOK)
	priceID := flowStr(flowList(plan, "prices")[0], "id")
	edit := r.must(http.MethodPatch, "/v1/plans/"+r.planB+"/prices/"+priceID, dayAt(18, 30), map[string]any{
		"unit_amount_cents": "2",
	}, http.StatusOK)
	if flowStr(edit, "effective") != "next_period" {
		t.Fatalf("edit of B's plan: effective %q, want next_period (the plan is used)", flowStr(edit, "effective"))
	}
	// The database stamps the edit with its own clock; put it at 18:30 of
	// day D, after B joined the plan.
	r.exec(`UPDATE plan_price_versions SET valid_from = $1 WHERE price_id = $2 AND valid_from = (SELECT max(valid_from) FROM plan_price_versions WHERE price_id = $2)`, dayAt(18, 30), priceID)
	r.ingest(dayAt(19, 0), 7)

	if got := r.previewUsage(dayAt(19, 30)); got != 7 {
		t.Errorf("B's preview usage = %dc, want 7c: the 40c before A's cancel is on A's final invoice", got)
	}
	r.ingest(uwDay.AddDate(0, 0, 1).Add(9*time.Hour), 3)

	cyc := r.closePeriod(uwDay)
	if got := cyc.sum("usage"); got != 10 {
		t.Errorf("cycle close usage = %dc, want 10c (10 calls after B's start, at the price of B's start)", got)
	}
	wantUsageStarts(t, "B's cycle invoice", cyc, dayAt(11, 0))
	if got := usageOf(r.invoicesOf(subA)) + usageOf(r.invoices()); got != 50 {
		t.Errorf("usage over the customer's live invoices = %dc, want the 50c sent", got)
	}
	wantUsageBilledOnce(t)
}

// TestUsageWindow_PlanSwappedOffThenMeterOnNewSub_EachBillsItsOwnPart: A
// (live since Apr 1) is moved by an earlier release from its metered plan to
// plan C, which prices no meter, at 10:00 on day D, and is canceled at 10:45.
// B takes the meter at 11:00 and is canceled at 12:00. A keeps everything to
// 10:00, where its plan stopped pricing the meter, and B bills from its start
// to its cancel. The 40 calls at 10:30 are no one's.
func TestUsageWindow_PlanSwappedOffThenMeterOnNewSub_EachBillsItsOwnPart(t *testing.T) {
	r := newLagRig(t)
	subA := r.subID
	r.ingest(time.Date(2026, 4, 5, 9, 0, 0, 0, time.UTC), 100)
	r.ingest(dayAt(9, 0), 30)
	testutil.EarlierReleasePlanChange(t, uwCtx(dayAt(10, 0)), r.db, r.tenantID, subA, dayAt(10, 0), r.planC)
	r.ingest(dayAt(10, 30), 40)
	r.cancelNow(dayAt(10, 45))
	subB := r.newSub(r.planB, dayAt(11, 0))
	r.ingest(dayAt(11, 30), 5)
	r.cancelNow(dayAt(12, 0))
	r.ingest(dayAt(13, 0), 7) // nobody's

	finalB := r.invoicesOf(subB)
	if got := usageOf(finalB); got != 5 {
		t.Errorf("B's final usage = %dc, want 5c: from B's start at 11:00 to its cancel", got)
	}
	if len(finalB) == 1 {
		wantUsageStarts(t, "B's final invoice", finalB[0], dayAt(11, 0))
	}
	if got := usageOf(r.invoicesOf(subA)); got != 130 {
		t.Errorf("A's usage = %dc, want 130c: everything to the plan change at 10:00", got)
	}
	wantUsageBilledOnce(t)
}
