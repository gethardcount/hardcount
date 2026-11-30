package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A subscriber pays a plan as it stands when they join it (ADR-130 §4 step 3,
// amended 2026-10-26). Each plan of a billing period is priced at one pin:
// the later of the period start and the first instant in the period the
// subscription was on the plan. A new subscription joins at its start. A
// subscriber on the plan from before a price change keeps the prices it had
// until its next period, and one that leaves the plan and joins it again in
// the period keeps its first pin.
//
// A release before migration 00254 also changed a subscription's plan in the
// middle of a period, and its periods are still billed: an immediate plan
// swap joined at the swap. The plan changes below are the rows it left
// (earlierChange).
//
// The readers of the open period (the preview, customer usage, the live
// balance) must say what the close then bills. Each request is later than
// the one before.

type joinRig struct {
	*ppRig
}

func newJoinRig(t *testing.T, name string) *joinRig {
	t.Helper()
	return &joinRig{ppRig: newPPRig(t, name)}
}

// soon is an instant after every write so far, inside the open period.
func (j *joinRig) soon() time.Time { return time.Now().UTC().Add(time.Minute) }

// before is an instant in the open period p0 before every write so far.
func (j *joinRig) before(p0 time.Time) time.Time { return p0.Add(time.Second) }

// earlierChange moves the subscription to newPlanID now, as an earlier
// release's change at once did. On the same plan it only splits the
// subscription's billing interval.
func (j *joinRig) earlierChange(subID, newPlanID string) {
	j.t.Helper()
	testutil.EarlierReleasePlanChange(j.t, postgres.WithLivemode(context.Background(), false), j.db, j.tenantID,
		subID, time.Now().UTC(), newPlanID)
}

// agreeOpen checks that the open period's readers price the customer's usage
// at want cents: the preview of the next invoice, customer usage and the live
// balance's unbilled usage.
func (j *joinRig) agreeOpen(what, custID, subID string, want int64) {
	j.t.Helper()
	preview := j.must(time.Time{}, http.MethodPost, "/v1/invoices/create_preview", map[string]any{"customer_id": custID, "subscription_id": subID}, http.StatusOK)
	var previewCents int64
	for _, l := range flowList(preview, "lines") {
		if flowStr(l, "line_type") == "usage" {
			previewCents += flowInt(l, "amount_cents")
		}
	}
	var usageCents int64
	for _, tot := range flowList(j.must(time.Time{}, http.MethodGet, "/v1/customers/"+custID+"/usage", nil, http.StatusOK), "totals") {
		if flowStr(tot, "currency") == "USD" {
			usageCents += flowInt(tot, "amount_cents")
		}
	}
	var liveCents int64
	for _, b := range flowList(j.must(time.Time{}, http.MethodGet, "/v1/credits/balance/"+custID+"/live", nil, http.StatusOK), "balances") {
		if flowStr(b, "currency") == "USD" {
			liveCents += flowInt(b, "unbilled_usage_cents")
		}
	}
	if previewCents != want || usageCents != want || liveCents != want {
		j.t.Errorf("%s: preview %dc, customer usage %dc, live balance unbilled %dc, want %dc each", what, previewCents, usageCents, liveCents, want)
	}
}

// TestE2E_PlanPrices_SubscribeAfterAChange: a subscription that starts on a
// used plan after a price edit, add and removal earlier the same day pays the
// plan as it stands then, from its first period: the edited rate, the added
// price, and not the removed one. A subscriber on the plan from before the
// changes keeps the old prices for that period, also after an earlier
// release split its billing interval on the same plan, which is not a join.
//
// Mutation: pin every plan at the period start, and the late subscriber's
// first period bills the old prices.
func TestE2E_PlanPrices_SubscribeAfterAChange(t *testing.T) {
	j := newJoinRig(t, "subscribe after a change")
	calls, extra, tokens := j.meter("calls", "sum"), j.meter("extra", "sum"), j.meter("tokens", "sum")
	plan, ids := j.plan("pro", perUnit(calls, "1", nil), perUnit(extra, "7", nil))
	callsPrice, extraPrice := ids[0], ids[1]
	early := j.customer("pp-join-early")
	earlySub, p0, p1 := j.subscribe(time.Time{}, early, plan) // the plan is used from here

	j.editTo(plan, callsPrice, "5", "next_period")
	if w := j.must(time.Time{}, http.MethodDelete, "/v1/plans/"+plan+"/prices/"+extraPrice, nil, http.StatusOK); flowStr(w, "effective") != "next_period" {
		t.Fatalf("removal on a used plan: effective %q, want next_period", flowStr(w, "effective"))
	}
	tokensPrice := flowStr(j.must(time.Time{}, http.MethodPost, "/v1/plans/"+plan+"/prices", perUnit(tokens, "2", nil), http.StatusCreated), "id")
	j.earlierChange(earlySub, plan)

	late := j.customer("pp-join-late")
	lateSub, lateP0, _ := j.subscribe(time.Time{}, late, plan)
	if !lateP0.Equal(p0) {
		t.Fatalf("late subscriber's first period starts %v, want %v (the same day)", lateP0, p0)
	}
	at := j.soon()
	for _, ext := range []string{"pp-join-early", "pp-join-late"} {
		for _, ev := range []string{"calls", "extra", "tokens"} {
			j.ingest(time.Time{}, ext, ev, 10, at, nil)
		}
	}

	j.agreeOpen("early subscriber", early, earlySub, 80)
	j.agreeOpen("late subscriber", late, lateSub, 70)
	j.run(p1.Add(time.Hour))
	wantUsage(t, "early subscriber: the prices its window started with", j.cycle(earlySub, p0), map[string]int64{callsPrice: 10, extraPrice: 70})
	wantUsage(t, "late subscriber: the plan as it stood when it started", j.cycle(lateSub, p0), map[string]int64{callsPrice: 50, tokensPrice: 20})
}

// TestE2E_PlanPrices_OverrideBeforeTheStart: an override created before a
// subscription starts, on the same day, applies to its first period. One
// created after the subscription started applies from its next period.
//
// Mutation: resolve overrides at the period start, and the first period of
// the customer whose override came first bills the list price.
func TestE2E_PlanPrices_OverrideBeforeTheStart(t *testing.T) {
	j := newJoinRig(t, "override before the start")
	calls := j.meter("calls", "sum")
	plan, ids := j.plan("pro", perUnit(calls, "10", nil))
	override := func(cust string) {
		j.must(time.Time{}, http.MethodPost, "/v1/price-overrides", map[string]any{
			"customer_id": cust, "price_id": ids[0], "mode": "per_unit", "unit_amount_cents": "4",
		}, http.StatusCreated)
	}
	first := j.customer("pp-ovr-first")
	override(first)
	firstSub, p0, p1 := j.subscribe(time.Time{}, first, plan)
	then := j.customer("pp-ovr-then")
	thenSub, _, _ := j.subscribe(time.Time{}, then, plan)
	override(then)
	at := j.soon()
	j.ingest(time.Time{}, "pp-ovr-first", "calls", 10, at, nil)
	j.ingest(time.Time{}, "pp-ovr-then", "calls", 10, at, nil)

	j.agreeOpen("override before the start", first, firstSub, 40)
	j.agreeOpen("override after the start", then, thenSub, 100)
	j.run(p1.Add(time.Hour))
	wantUsage(t, "override before the start: its first period", j.cycle(firstSub, p0), map[string]int64{ids[0]: 40})
	wantUsage(t, "override after the start: list price this period", j.cycle(thenSub, p0), map[string]int64{ids[0]: 100})
}

// TestE2E_PlanPrices_SubscribeAgainIsANewJoin: the pin belongs to the
// subscription, not the customer. A customer cancels its subscription to a
// plan, the plan's price is edited (and, for a second customer, an override
// created), and the customer subscribes to the plan again the same day. The
// new subscription pays the plan as it stands then from its start; the
// canceled one billed the old price.
//
// Mutation: pin every plan at the period start, where the customer's
// earlier subscription joined it, and the new subscription bills the old
// price and no override.
func TestE2E_PlanPrices_SubscribeAgainIsANewJoin(t *testing.T) {
	j := newJoinRig(t, "subscribe again")
	calls := j.meter("calls", "sum")
	plan, ids := j.plan("pro", perUnit(calls, "10", nil))
	edited, overridden := j.customer("pp-again-edit"), j.customer("pp-again-ovr")
	var p0 time.Time
	var first []string
	for _, c := range []struct{ id, ext string }{{edited, "pp-again-edit"}, {overridden, "pp-again-ovr"}} {
		sub, start, _ := j.subscribe(time.Time{}, c.id, plan)
		p0 = start
		first = append(first, sub)
		j.ingest(time.Time{}, c.ext, "calls", 10, j.before(p0), nil)
	}
	for _, sub := range first {
		j.must(time.Time{}, http.MethodPost, "/v1/subscriptions/"+sub+"/cancel", nil, http.StatusOK)
		if got := j.usageOn(sub, "subscription_cancel"); got != 100 {
			t.Errorf("canceled subscription: cancel usage %dc, want 100c (the old price) [%+v]", got, j.invoices(sub))
		}
	}

	j.editTo(plan, ids[0], "20", "next_period")
	j.must(time.Time{}, http.MethodPost, "/v1/price-overrides", map[string]any{
		"customer_id": overridden, "price_id": ids[0], "mode": "per_unit", "unit_amount_cents": "4",
	}, http.StatusCreated)
	editedSub, q0, q1 := j.subscribe(time.Time{}, edited, plan)
	overriddenSub, _, _ := j.subscribe(time.Time{}, overridden, plan)
	if !q0.Equal(p0) {
		t.Fatalf("the new subscription's first period starts %v, want %v (the same day)", q0, p0)
	}
	at := j.soon()
	j.ingest(time.Time{}, "pp-again-edit", "calls", 10, at, nil)
	j.ingest(time.Time{}, "pp-again-ovr", "calls", 10, at, nil)

	j.agreeOpen("subscribed again after an edit", edited, editedSub, 200)
	j.agreeOpen("subscribed again after an override", overridden, overriddenSub, 40)
	j.run(q1.Add(time.Hour))
	wantUsage(t, "subscribed again after an edit: the edited price", j.cycle(editedSub, q0), map[string]int64{ids[0]: 200})
	wantUsage(t, "subscribed again after an override: the override", j.cycle(overriddenSub, q0), map[string]int64{ids[0]: 40})
}

// TestE2E_PlanPrices_SwapOntoAPlanAfterAChange: an earlier release's
// immediate swap onto a used plan with the same billing interval, after the
// plan's price was edited and a price added earlier in the period, prices the
// plan from the swap at the plan as it stands then. The window before the
// swap keeps its own plan's prices. A subscriber already on the plan keeps
// the old prices for this period.
//
// Mutation: pin every plan at the period start, and the swapped-in window
// bills the old rate and not the added price.
func TestE2E_PlanPrices_SwapOntoAPlanAfterAChange(t *testing.T) {
	j := newJoinRig(t, "swap after a change")
	calls, tokens := j.meter("calls", "sum"), j.meter("tokens", "sum")
	planA, aIDs := j.plan("plan_a", perUnit(calls, "1", nil))
	planB, bIDs := j.plan("plan_b", perUnit(calls, "3", nil))
	callsA, callsB := aIDs[0], bIDs[0]
	on := j.customer("pp-swap-on")
	onSub, p0, p1 := j.subscribe(time.Time{}, on, planB) // plan B is used
	mover := j.customer("pp-swap-mover")
	moverSub, _, _ := j.subscribe(time.Time{}, mover, planA)
	j.ingest(time.Time{}, "pp-swap-mover", "calls", 10, j.before(p0), nil)

	j.editTo(planB, callsB, "5", "next_period")
	tokensB := flowStr(j.must(time.Time{}, http.MethodPost, "/v1/plans/"+planB+"/prices", perUnit(tokens, "2", nil), http.StatusCreated), "id")

	j.earlierChange(moverSub, planB)
	at := j.soon()
	for _, ext := range []string{"pp-swap-on", "pp-swap-mover"} {
		j.ingest(time.Time{}, ext, "calls", 10, at, nil)
		j.ingest(time.Time{}, ext, "tokens", 10, at, nil)
	}

	j.agreeOpen("already on the plan", on, onSub, 30)
	j.agreeOpen("moved onto the plan", mover, moverSub, 80)
	j.run(p1.Add(time.Hour))
	wantUsage(t, "already on the plan: the prices its window started with", j.cycle(onSub, p0), map[string]int64{callsB: 30})
	wantUsage(t, "moved onto the plan: plan A before the swap, plan B as it stood at the swap", j.cycle(moverSub, p0), map[string]int64{callsA: 10, callsB: 50, tokensB: 20})
}

// TestE2E_PlanPrices_PlanOffAndBackKeepsTheFirstPin: an earlier release
// moved a subscription off plan A to plan B and back to A in one period, and
// A's calls price was edited while it was on B. The subscription was on A
// first at the period start, so both of A's windows are priced there: every
// call at 1c, the edit applies from the next period.
//
// Mutation: pin the plan where the subscription last joined it, and the
// calls after the move back bill at 5c.
func TestE2E_PlanPrices_PlanOffAndBackKeepsTheFirstPin(t *testing.T) {
	j := newJoinRig(t, "plan off and back")
	calls, tokens := j.meter("calls", "sum"), j.meter("tokens", "sum")
	planA, aIDs := j.plan("plan_a", perUnit(calls, "1", nil))
	planB, _ := j.plan("plan_b", perUnit(tokens, "2", nil))
	callsA := aIDs[0]
	cust := j.customer("pp-off-back")
	subID, p0, p1 := j.subscribe(time.Time{}, cust, planA)
	j.ingest(time.Time{}, "pp-off-back", "calls", 10, j.before(p0), nil)

	j.earlierChange(subID, planB)
	j.editTo(planA, callsA, "5", "next_period")
	j.earlierChange(subID, planA)
	j.ingest(time.Time{}, "pp-off-back", "calls", 10, j.soon(), nil)

	j.agreeOpen("plan off and back", cust, subID, 20)
	j.run(p1.Add(time.Hour))
	wantUsage(t, "both of plan A's windows at its prices of the period start: 20 calls at 1c", j.cycle(subID, p0), map[string]int64{callsA: 20})
}

// graduated is a graduated price body: the first free units at freeCents
// each, every unit above at aboveCents.
func graduated(meterID string, free int64, freeCents, aboveCents string) map[string]any {
	return map[string]any{"meter_id": meterID, "dimension_match": map[string]any{}, "mode": "graduated", "tiers": []map[string]any{
		{"up_to": free, "unit_amount_cents": freeCents}, {"up_to": nil, "unit_amount_cents": aboveCents},
	}}
}

// TestE2E_PlanPrices_SplitOnOnePlanIsOneWindow: an earlier release split a
// subscription's billing interval in the middle of a period without changing
// its plan. The two rows on one plan touch, so the plan's peak (max) and
// calls (graduated) meters each bill one window over the period: the peak
// once, and the calls' free tier once. A price edit of another meter of the
// plan in between does not split them.
//
// Mutation: rate each billing interval row as a window of its own, and the
// peak bills twice and the free tier is granted twice.
func TestE2E_PlanPrices_SplitOnOnePlanIsOneWindow(t *testing.T) {
	j := newJoinRig(t, "split on one plan")
	peak, calls, other := j.meter("peak", "max"), j.meter("calls", "sum"), j.meter("other", "sum")
	planA, aIDs := j.plan("plan_a", perUnit(peak, "1", nil), graduated(calls, 10, "0", "2"), perUnit(other, "1", nil))
	peakA, callsA, otherA := aIDs[0], aIDs[1], aIDs[2]
	cust := j.customer("pp-one-window")
	subID, p0, p1 := j.subscribe(time.Time{}, cust, planA)
	first := j.before(p0)
	j.ingest(time.Time{}, "pp-one-window", "peak", 10, first, nil)
	j.ingest(time.Time{}, "pp-one-window", "calls", 10, first, nil)

	j.earlierChange(subID, planA)
	j.editTo(planA, otherA, "5", "next_period")
	at := j.soon()
	j.ingest(time.Time{}, "pp-one-window", "peak", 10, at, nil)
	j.ingest(time.Time{}, "pp-one-window", "calls", 10, at, nil)

	j.agreeOpen("split on one plan, one window", cust, subID, 30)
	j.run(p1.Add(time.Hour))
	inv := j.cycle(subID, p0)
	wantUsage(t, "one window per meter: a peak of 10 at 1c, 20 calls with 10 free at 2c", inv, map[string]int64{peakA: 10, callsA: 20})
	if n := len(inv.usage()); n != 2 {
		t.Errorf("%d usage lines, want 2 (one per meter): %+v", n, inv.usage())
	}
}

// lateJoiner is the shared start of the stories below: a subscriber on the
// plan from before a price edit (early), and one that subscribes after it the
// same day (late), each with usage at the start of their first period.
type lateJoiner struct {
	j                 *joinRig
	plan, price       string
	early, late       string // customers
	earlySub, lateSub string
	p0, p1            time.Time
}

func newLateJoiner(t *testing.T, name string) *lateJoiner {
	j := newJoinRig(t, name)
	calls := j.meter("calls", "sum")
	body := map[string]any{"code": "pro", "name": "pro", "currency": "USD", "billing_interval": "monthly", "prices": []map[string]any{perUnit(calls, "1", nil)}}
	out := j.must(time.Time{}, http.MethodPost, "/v1/plans", body, http.StatusCreated)
	plan, ids := flowStr(out, "id"), []string{flowStr(flowList(out, "prices")[0], "id")}
	l := &lateJoiner{j: j, plan: plan, price: ids[0]}
	l.early = j.customer("pp-late-early")
	l.earlySub, l.p0, l.p1 = j.subscribe(time.Time{}, l.early, plan) // the plan is used from here
	j.editTo(plan, ids[0], "5", "next_period")
	l.late = j.customer("pp-late-late")
	var lateP0 time.Time
	l.lateSub, lateP0, _ = j.subscribe(time.Time{}, l.late, plan)
	if !lateP0.Equal(l.p0) {
		t.Fatalf("late subscriber's first period starts %v, want %v (the same day)", lateP0, l.p0)
	}
	first := j.before(l.p0)
	j.ingest(time.Time{}, "pp-late-early", "calls", 10, first, nil)
	j.ingest(time.Time{}, "pp-late-late", "calls", 10, first, nil)
	return l
}

// usageOn sums the usage lines of the subscription's live invoices with
// the billing reason.
func (j *joinRig) usageOn(subID, reason string) int64 {
	j.t.Helper()
	var n int64
	for _, i := range j.invoices(subID) {
		if i.reason == reason {
			n += i.usageCents()
		}
	}
	return n
}

// TestE2E_PlanPrices_LateJoinerLeavesMidPeriod: a subscriber that joined
// after a price edit is billed at the edited price when an immediate cancel
// ends its period early. A subscriber on the plan from before the edit is
// billed the old price.
//
// Mutation: pin the windows of the cancel at the cancel instant, or at the
// period start, and one of the two bills the other's price.
func TestE2E_PlanPrices_LateJoinerLeavesMidPeriod(t *testing.T) {
	l := newLateJoiner(t, "late joiner leaves")
	j := l.j
	for _, subID := range []string{l.earlySub, l.lateSub} {
		j.must(time.Time{}, http.MethodPost, "/v1/subscriptions/"+subID+"/cancel", nil, http.StatusOK)
	}
	if got := j.usageOn(l.earlySub, "subscription_cancel"); got != 10 {
		t.Errorf("on the plan before the edit: final invoice usage %dc, want 10c (the old price) [%+v]", got, j.invoices(l.earlySub))
	}
	if got := j.usageOn(l.lateSub, "subscription_cancel"); got != 50 {
		t.Errorf("joined after the edit: final invoice usage %dc, want 50c (the edited price) [%+v]", got, j.invoices(l.lateSub))
	}
}

// TestE2E_PlanPrices_LateJoinerClose: a subscriber that joined after a
// price edit is billed at the edited price when its period closes; a
// subscriber on the plan from before the edit is billed the old price.
//
// Mutation: pin the close's windows at the period start, and the late
// subscriber bills the old price.
func TestE2E_PlanPrices_LateJoinerClose(t *testing.T) {
	l := newLateJoiner(t, "late joiner close")
	j := l.j
	at := j.soon()
	j.ingest(time.Time{}, "pp-late-early", "calls", 3, at, nil)
	j.ingest(time.Time{}, "pp-late-late", "calls", 3, at, nil)
	j.run(l.p1.Add(time.Hour))

	for _, c := range []struct {
		what  string
		subID string
		cycle int64
	}{{"on the plan before the edit", l.earlySub, 13}, {"joined after the edit", l.lateSub, 65}} {
		if got := j.cycle(c.subID, l.p0).usageCents(); got != c.cycle {
			t.Errorf("%s: cycle usage %dc, want %dc [%+v]", c.what, got, c.cycle, j.invoices(c.subID))
		}
	}
}

// TestE2E_PlanPrices_LateJoinerExplicitWindow: an estimate over a window the
// caller picks (customer usage with from and to, a preview with a period)
// prices each plan at its pin of the current period, as the close does. A
// subscriber that joined after a price edit is estimated at the edited
// price; one on the plan from before the edit at the old price.
//
// Mutation: pin the estimate (estimateSegments, or customer usage's own
// read) at the period start, and the late subscriber is estimated at the
// old price.
func TestE2E_PlanPrices_LateJoinerExplicitWindow(t *testing.T) {
	l := newLateJoiner(t, "late joiner explicit window")
	j := l.j
	from, to := l.p0.Format(time.RFC3339), l.p1.Format(time.RFC3339)
	for _, c := range []struct {
		what, cust, subID string
		want              int64
	}{{"on the plan before the edit", l.early, l.earlySub, 10}, {"joined after the edit", l.late, l.lateSub, 50}} {
		var usageCents int64
		for _, tot := range flowList(j.must(time.Time{}, http.MethodGet, "/v1/customers/"+c.cust+"/usage?from="+from+"&to="+to, nil, http.StatusOK), "totals") {
			if flowStr(tot, "currency") == "USD" {
				usageCents += flowInt(tot, "amount_cents")
			}
		}
		preview := j.must(time.Time{}, http.MethodPost, "/v1/invoices/create_preview", map[string]any{
			"customer_id": c.cust, "subscription_id": c.subID, "period": map[string]any{"from": from, "to": to},
		}, http.StatusOK)
		var previewCents int64
		for _, line := range flowList(preview, "lines") {
			if flowStr(line, "line_type") == "usage" {
				previewCents += flowInt(line, "amount_cents")
			}
		}
		if usageCents != c.want || previewCents != c.want {
			t.Errorf("%s: customer usage %dc, preview %dc over [%s, %s), want %dc each", c.what, usageCents, previewCents, from, to, c.want)
		}
	}
}
