package api

import (
	"net/http"
	"testing"
	"time"
)

// A subscriber pays a plan as it stands when they join it (ADR-130 §4 step 3,
// amended 2026-10-26). A subscription's plan is priced at one pin per
// billing period: the later of the period start and the subscription's
// start. A subscriber on the plan from before a price change keeps the
// prices it had until its next period.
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
func (j *joinRig) soon() time.Time { return j.now().Add(time.Minute) }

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
// changes keeps the old prices for that period.
//
// Mutation: pin every plan at the period start, and the late subscriber's
// first period bills the old prices.
func TestE2E_PlanPrices_SubscribeAfterAChange(t *testing.T) {
	j := newJoinRig(t, "subscribe after a change")
	calls, extra, tokens := j.meter("calls"), j.meter("extra"), j.meter("tokens")
	plan, ids := j.plan("pro", perUnit(calls, "1", nil), perUnit(extra, "7", nil))
	callsPrice, extraPrice := ids[0], ids[1]
	early := j.customer("pp-join-early")
	earlySub, p0, p1 := j.subscribe(time.Time{}, early, plan) // the plan is used from here

	j.editTo(plan, callsPrice, "5", "next_period")
	if w := j.must(time.Time{}, http.MethodDelete, "/v1/plans/"+plan+"/prices/"+extraPrice, nil, http.StatusOK); flowStr(w, "effective") != "next_period" {
		t.Fatalf("removal on a used plan: effective %q, want next_period", flowStr(w, "effective"))
	}
	tokensPrice := flowStr(j.must(time.Time{}, http.MethodPost, "/v1/plans/"+plan+"/prices", perUnit(tokens, "2", nil), http.StatusCreated), "id")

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

// TestE2E_PlanPrices_SubscribeAgainIsANewJoin: the pin belongs to the
// subscription, not the customer. A customer cancels its subscription to a
// plan, the plan's price is edited, and the customer subscribes to the plan
// again the same day. The new subscription pays the plan as it stands at
// its start: a start before the edit's valid_from pays the old price, a
// start at it or after pays the edited price. The canceled subscription
// billed the old price.
//
// valid_from is stamped on the database's clock and a start on the
// server's, two clocks. Each case starts the new subscription at a fixed
// offset from valid_from (validFrom); a microsecond is the smallest step a
// timestamptz stores.
//
// Mutations: pin every plan at the period start, where the customer's
// earlier subscription joined it, and the cases at and after valid_from
// bill the old price; take only a version from before the pin
// (valid_from < pin), and the case at valid_from bills the old price.
func TestE2E_PlanPrices_SubscribeAgainIsANewJoin(t *testing.T) {
	for _, c := range []struct {
		name   string
		offset time.Duration // the new subscription's start minus the edit's valid_from
		want   int64
	}{
		{"a microsecond before valid_from", -time.Microsecond, 100},
		{"at valid_from", 0, 200},
		{"a microsecond after valid_from", time.Microsecond, 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			j := newJoinRig(t, "subscribe again "+c.name)
			calls := j.meter("calls")
			plan, ids := j.plan("pro", perUnit(calls, "10", nil))
			cust := j.customer("pp-again-edit")
			first, p0, _ := j.subscribe(time.Time{}, cust, plan)
			j.ingest(time.Time{}, "pp-again-edit", "calls", 10, j.recent(j.started(first)), nil)
			j.must(time.Time{}, http.MethodDelete, "/v1/customers/"+cust+"/plan", nil, http.StatusOK)
			if got := j.usageOn(first, "subscription_cancel"); got != 100 {
				t.Errorf("canceled subscription: cancel usage %dc, want 100c (the old price) [%+v]", got, j.invoices(first))
			}

			j.editTo(plan, ids[0], "20", "next_period")
			again, q0, q1 := j.subscribe(j.validFrom(ids[0]).Add(c.offset), cust, plan)
			if !q0.Equal(p0) {
				t.Fatalf("the new subscription's first period starts %v, want %v (the same day)", q0, p0)
			}
			j.ingest(time.Time{}, "pp-again-edit", "calls", 10, j.soon(), nil)

			j.agreeOpen("subscribed again", cust, again, c.want)
			j.run(q1.Add(time.Hour))
			wantUsage(t, "subscribed again", j.cycle(again, q0), map[string]int64{ids[0]: c.want})
		})
	}
}

// lateJoiner is the shared start of the stories below: a subscriber on the
// plan from before a price edit (early), and one that subscribes after it the
// same day (late), each with usage after the late one started.
type lateJoiner struct {
	j                 *joinRig
	plan, price       string
	early, late       string // customers
	earlySub, lateSub string
	p0, p1            time.Time
}

func newLateJoiner(t *testing.T, name string) *lateJoiner {
	j := newJoinRig(t, name)
	calls := j.meter("calls")
	body := map[string]any{"code": "pro", "name": "pro", "currency": "USD", "prices": []map[string]any{perUnit(calls, "1", nil)}}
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
	first := j.recent(j.started(l.lateSub))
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
	for _, cust := range []string{l.early, l.late} {
		j.must(time.Time{}, http.MethodDelete, "/v1/customers/"+cust+"/plan", nil, http.StatusOK)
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
// Mutation: make readEstimate pin every plan at the period start, and the
// late subscriber is estimated at the old price.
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
