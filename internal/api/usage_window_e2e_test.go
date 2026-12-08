package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// One usage window for every closer (ADR-012 amendment 2026-10-22). Usage is
// aggregated per customer and meter, with no subscription key, and a
// subscription's period starts at midnight of the day it started. So the
// window a subscription bills for a meter starts at the later of its period
// start and the instant another subscription of the customer stopped
// covering that meter that day. The tests below fail when one of those terms
// is missing from a closer: the cycle close, the immediate cancel, or the
// preview.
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
// period starts at midnight (ADR-012), but it bills usage only from 10:00,
// where A's ended.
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
	if got := cyc.sum("usage"); got != 70 {
		t.Errorf("B's usage = %dc, want 70c: the 100c before A's cancel is already on A's final invoice", got)
	}
	wantUsageStarts(t, "B's cycle invoice", cyc, dayAt(10, 0))
	if got := usageOf(r.invoicesOf(subA)) + usageOf(r.invoicesOf(subB)); got != 170 {
		t.Errorf("usage over the customer's live invoices = %dc, want the 170c sent", got)
	}
	wantUsageBilledOnce(t)
}

// TestUsageWindow_PreviewAndCloseAfterSameDayCancel_BillUsageFromCoverageEndOnce:
// A runs from 08:00 on day D and is canceled at 10:00; its final
// invoice bills the 40 calls of 09:00. B starts on the same meter at 11:00,
// so its period starts at midnight. B's preview bills its usage from 10:00,
// where A's ended, and so does its close. B's plan is priced at B's start
// (ADR-130 §4 step 3, amended 2026-10-26), so a price edit at 18:30 applies
// from the next period.
//
// Mutation: build the preview's windows without the coverage ends, and it
// bills 47c; pin the plan at the edit, and the close bills 20c.
func TestUsageWindow_PreviewAndCloseAfterSameDayCancel_BillUsageFromCoverageEndOnce(t *testing.T) {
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
		t.Errorf("cycle close usage = %dc, want 10c (10 calls after A's cancel, at the price of B's start)", got)
	}
	wantUsageStarts(t, "B's cycle invoice", cyc, dayAt(10, 0))
	if got := usageOf(r.invoicesOf(subA)) + usageOf(r.invoices()); got != 50 {
		t.Errorf("usage over the customer's live invoices = %dc, want the 50c sent", got)
	}
	wantUsageBilledOnce(t)
}

// TestUsageWindow_NoPredecessor_StartDayUsageBilled is a control: with no
// other subscription on the meter, B started at 11:00 bills the usage of its
// whole first day, including 09:00 (ADR-012: the start day counts whole).
func TestUsageWindow_NoPredecessor_StartDayUsageBilled(t *testing.T) {
	r := newLagRigBare(t, 0)
	r.ingest(dayAt(9, 0), 30)
	r.newSub(r.planB, dayAt(11, 0))
	r.ingest(dayAt(12, 0), 20)

	cyc := r.closePeriod(uwDay)
	if got := cyc.sum("usage"); got != 50 {
		t.Errorf("B's usage = %dc, want 50c: the start day's usage before the start is B's", got)
	}
	wantUsageStarts(t, "B's cycle invoice", cyc, uwDay)
}

// TestUsageWindow_PredecessorCanceledDayBefore_StartDayUsageBilled is a
// control: A was canceled the day before, so nothing of day D is A's.
func TestUsageWindow_PredecessorCanceledDayBefore_StartDayUsageBilled(t *testing.T) {
	r := newLagRigBare(t, 0)
	dayBefore := uwDay.AddDate(0, 0, -1)
	subA := r.newSub(r.planA, dayBefore.Add(8*time.Hour))
	r.ingest(dayBefore.Add(9*time.Hour), 100)
	r.cancelNow(dayBefore.Add(10 * time.Hour))
	r.ingest(dayAt(9, 0), 30)
	subB := r.newSub(r.planB, dayAt(11, 0))
	r.ingest(dayAt(12, 0), 20)

	cyc := r.closePeriod(uwDay)
	if got := cyc.sum("usage"); got != 50 {
		t.Errorf("B's usage = %dc, want 50c", got)
	}
	wantUsageStarts(t, "B's cycle invoice", cyc, uwDay)
	if got := usageOf(r.invoicesOf(subA)) + usageOf(r.invoicesOf(subB)); got != 150 {
		t.Errorf("usage over the customer's live invoices = %dc, want 150c", got)
	}
	wantUsageBilledOnce(t)
}

// TestUsageWindow_PlanSwappedOffThenMeterOnNewSub_EachBillsItsOwnPart: A
// (live since Apr 1) is moved by an earlier release from its metered plan to
// plan C, which prices no meter, at 10:00 on day D, and is canceled at 10:45.
// B takes the meter at 11:00 and is canceled at 12:00. A keeps everything to
// 10:00, where its plan stopped pricing the meter, and B bills from 10:00 to
// its cancel.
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
	if got := usageOf(finalB); got != 45 {
		t.Errorf("B's final usage = %dc, want 45c: from A's plan change at 10:00 to B's cancel", got)
	}
	if len(finalB) == 1 {
		wantUsageStarts(t, "B's final invoice", finalB[0], dayAt(10, 0))
	}
	if got := usageOf(r.invoicesOf(subA)); got != 130 {
		t.Errorf("A's usage = %dc, want 130c: everything to the plan change at 10:00", got)
	}
	wantUsageBilledOnce(t)
}

// TestUsageWindow_MoveFloor_CountsOnlyTheMetersTheOldPlanBilled: on the
// morning of a move to B at 10:00, B's window for a meter opens where A's
// final bill stopped billing it (billing.CoverageEnd.MeterEnds): at the move
// if the old plan priced the meter then, else at a from_now removal of its
// last price. A meter the old plan did not bill is billed by B from
// midnight. Five shapes:
//   - plan C prices no meter for A, and gets a calls price after the move;
//   - plan D had a calls price and removed it before A joined it;
//   - plan A prices calls at A's pin and removes the price at 09:30, between
//     A's pin and the move;
//   - plan C prices calls from now at 08:00 (ADR-130 §4, amendment
//     2026-12-08), so A bills calls from 08:00 to the move;
//   - plan A removes its calls price from now at 08:00, so A bills calls to
//     08:00 and B from then.
//
// Mutation: floor every meter the old plan has a price row for (the old read)
// → B bills 5c in the first two shapes, from 10:00, and the morning is on no
// invoice. Read the ended plan at the move instead of at A's pin (engine.go
// loadUsageFloors, or adapters.go OpenPeriod for the 09:45 event's status) →
// in the third shape B bills the morning A already billed, or the event is
// answered with no billing_status. Floor only the meters priced at A's pin
// (the read before parts) → in the fourth shape B bills the 30 calls A
// billed, and in the fifth no one bills them.
func TestUsageWindow_MoveFloor_CountsOnlyTheMetersTheOldPlanBilled(t *testing.T) {
	// post sends one event stamped ts, arriving at arrival, and returns the answer.
	post := func(r *lagRig, ts, arrival time.Time, qty int64) map[string]any {
		r.t.Helper()
		r.eventSeq++
		return r.must(http.MethodPost, "/v1/usage-events", arrival, map[string]any{
			"external_customer_id": r.custExt, "event_name": "calls", "quantity": qty,
			"timestamp": ts.Format(time.RFC3339), "idempotency_key": fmt.Sprintf("floor-%d", r.eventSeq),
		}, http.StatusCreated)
	}

	t.Run("a price added to the old plan after the move", func(t *testing.T) {
		r := newLagRigBare(t, 0)
		subA := r.newSub(r.planC, uwDay.AddDate(0, 0, -3).Add(8*time.Hour))
		r.ingest(dayAt(9, 0), 30)
		r.newSub(r.planB, dayAt(10, 0))
		r.ingest(dayAt(11, 0), 5)
		if got := r.previewUsage(dayAt(12, 0)); got != 35 {
			t.Errorf("B's preview before the add = %dc, want 35c", got)
		}
		add := r.must(http.MethodPost, "/v1/plans/"+r.planC+"/prices", dayAt(13, 0), map[string]any{"meter_id": r.meterID, "unit_amount_cents": "1"}, http.StatusCreated)
		if flowStr(add, "effective") != "next_period" {
			t.Fatalf("add to plan C: effective %q, want next_period (A used the plan)", flowStr(add, "effective"))
		}
		if got := r.previewUsage(dayAt(14, 0)); got != 35 {
			t.Errorf("B's preview after the add = %dc, want 35c: A's plan did not price calls when A billed", got)
		}
		wantStatus(t, "an event at 09:30, arriving after the add", post(r, dayAt(9, 30), dayAt(14, 30), 2), "")
		cyc := r.closePeriod(uwDay)
		if got := cyc.sum("usage"); got != 37 {
			t.Errorf("B's cycle invoice usage = %dc, want 37c", got)
		}
		wantUsageStarts(t, "B's cycle invoice", cyc, uwDay)
		if got := usageOf(r.invoicesOf(subA)); got != 0 {
			t.Errorf("A's usage = %dc, want 0c: plan C prices no meter for A", got)
		}
		wantUsageBilledOnce(t)
	})

	t.Run("a price the old plan removed before A joined it", func(t *testing.T) {
		r := newLagRigBare(t, 0)
		plan := r.must(http.MethodPost, "/v1/plans", lagP0, map[string]any{
			"code": "plan_d", "name": "plan_d", "currency": "USD", "prices": centPrices([]string{r.meterID}),
		}, http.StatusCreated)
		planD := flowStr(plan, "id")
		priceID := flowStr(flowList(plan, "prices")[0], "id")
		if rm := r.must(http.MethodDelete, "/v1/plans/"+planD+"/prices/"+priceID, lagP0, nil, http.StatusOK); flowStr(rm, "effective") != "now" {
			t.Fatalf("removal from plan D: effective %q, want now (no one has used it)", flowStr(rm, "effective"))
		}
		r.newSub(planD, uwDay.AddDate(0, 0, -3).Add(8*time.Hour))
		r.ingest(dayAt(9, 0), 30)
		r.newSub(r.planB, dayAt(10, 0))
		r.ingest(dayAt(11, 0), 5)
		if got := r.previewUsage(dayAt(12, 0)); got != 35 {
			t.Errorf("B's preview = %dc, want 35c", got)
		}
		cyc := r.closePeriod(uwDay)
		if got := cyc.sum("usage"); got != 35 {
			t.Errorf("B's cycle invoice usage = %dc, want 35c: plan D priced nothing for A", got)
		}
		wantUsageStarts(t, "B's cycle invoice", cyc, uwDay)
		wantUsageBilledOnce(t)
	})

	t.Run("a price the old plan removed between A's pin and the move", func(t *testing.T) {
		r := newLagRigBare(t, 0)
		subA := r.newSub(r.planA, uwDay.AddDate(0, 0, -3).Add(8*time.Hour))
		r.ingest(dayAt(9, 0), 30)
		plan := r.must(http.MethodGet, "/v1/plans/"+r.planA, dayAt(9, 30), nil, http.StatusOK)
		priceID := flowStr(flowList(plan, "prices")[0], "id")
		if rm := r.must(http.MethodDelete, "/v1/plans/"+r.planA+"/prices/"+priceID, dayAt(9, 30), nil, http.StatusOK); flowStr(rm, "effective") != "next_period" {
			t.Fatalf("removal from plan A: effective %q, want next_period (A uses the plan)", flowStr(rm, "effective"))
		}
		// The database stamps the removal with its own clock; put it at 09:30
		// of day D, after A's pin and before the move.
		r.exec(`UPDATE plan_price_versions SET valid_from = $1 WHERE price_id = $2 AND removed`, dayAt(9, 30), priceID)
		r.newSub(r.planB, dayAt(10, 0))
		r.ingest(dayAt(11, 0), 5)
		wantStatus(t, "an event at 09:45, A's time, arriving after the move", post(r, dayAt(9, 45), dayAt(10, 30), 7), "outside_subscription")
		cyc := r.closePeriod(uwDay)
		if got := cyc.sum("usage"); got != 5 {
			t.Errorf("B's cycle invoice usage = %dc, want 5c: A's final bill priced calls, so B bills from the move", got)
		}
		wantUsageStarts(t, "B's cycle invoice", cyc, dayAt(10, 0))
		if got := usageOf(r.invoicesOf(subA)); got != 30 {
			t.Errorf("A's usage = %dc, want 30c, at the price in force at A's pin", got)
		}
		wantUsageBilledOnce(t)
	})

	// A write dates its version by the database's clock, so the versions
	// below are written with SQL at the test's instants.
	t.Run("a meter the old plan first priced from now", func(t *testing.T) {
		r := newLagRigBare(t, 0)
		subA := r.newSub(r.planC, uwDay.AddDate(0, 0, -3).Add(8*time.Hour))
		r.exec(`INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match) VALUES ('hc_prc_floor_c', $1, $2, $3, '{}')`, r.tenantID, r.planC, r.meterID)
		r.exec(`INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, unit_amount_cents, from_now) VALUES ($1, 'hc_prc_floor_c', $2, 1, true)`, r.tenantID, dayAt(8, 0))
		r.ingest(dayAt(7, 0), 10)
		r.ingest(dayAt(9, 0), 30)
		r.newSub(r.planB, dayAt(10, 0))
		r.ingest(dayAt(11, 0), 5)
		wantStatus(t, "an event at 09:45, A's time, arriving after the move", post(r, dayAt(9, 45), dayAt(10, 30), 7), "outside_subscription")
		cyc := r.closePeriod(uwDay)
		if got := cyc.sum("usage"); got != 5 {
			t.Errorf("B's cycle invoice usage = %dc, want 5c: A billed calls to the move", got)
		}
		wantUsageStarts(t, "B's cycle invoice", cyc, dayAt(10, 0))
		if got := usageOf(r.invoicesOf(subA)); got != 30 {
			t.Errorf("A's usage = %dc, want 30c: the calls from 08:00 to the move, not the 10 before", got)
		}
		wantUsageBilledOnce(t)
	})

	t.Run("a price the old plan removed from now", func(t *testing.T) {
		r := newLagRigBare(t, 0)
		subA := r.newSub(r.planA, uwDay.AddDate(0, 0, -3).Add(8*time.Hour))
		plan := r.must(http.MethodGet, "/v1/plans/"+r.planA, dayAt(7, 30), nil, http.StatusOK)
		priceID := flowStr(flowList(plan, "prices")[0], "id")
		r.exec(`INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, removed, from_now) VALUES ($1, $2, $3, true, true)`, r.tenantID, priceID, dayAt(8, 0))
		r.ingest(dayAt(7, 0), 10)
		r.ingest(dayAt(9, 0), 30)
		r.newSub(r.planB, dayAt(10, 0))
		r.ingest(dayAt(11, 0), 5)
		wantStatus(t, "an event at 09:45, arriving after the move", post(r, dayAt(9, 45), dayAt(10, 30), 7), "")
		cyc := r.closePeriod(uwDay)
		if got := cyc.sum("usage"); got != 42 {
			t.Errorf("B's cycle invoice usage = %dc, want 42c: A stopped billing calls at 08:00", got)
		}
		wantUsageStarts(t, "B's cycle invoice", cyc, dayAt(8, 0))
		if got := usageOf(r.invoicesOf(subA)); got != 10 {
			t.Errorf("A's usage = %dc, want 10c: the calls before 08:00", got)
		}
		wantUsageBilledOnce(t)
	})
}
