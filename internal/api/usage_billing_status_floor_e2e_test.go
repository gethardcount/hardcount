package api

import (
	"net/http"
	"testing"
	"time"
)

// Review round 3 on #1390. A subscription's first period starts at midnight
// of its first day (ADR-012), but the close bills its usage from the instant
// it started (amended 2026-12-14). And an event after the current period's
// end is billed by the prices of its own period, which ingest does not know
// yet when the close is behind. Each test checks the answers against the
// invoices the close builds.

// TestBillingStatus_FirstDayBeforeTheStartInTheInvoicedFirstPeriod: the
// subscription starts at 11:00 on day D. A 09:00 event sent at 12:00 is
// outside_subscription, and the first invoice bills only the 12:00 event. Sent
// after that invoice, a 09:30 event is still outside_subscription: no plan
// billed that time. A 12:30 event sent then is after_close, as any late event
// of an invoiced period is.
//
// Mutation check: take BilledFrom from the period start, not the first billed
// instant → the late 09:30 event is after_close.
func TestBillingStatus_FirstDayBeforeTheStartInTheInvoicedFirstPeriod(t *testing.T) {
	r := newLagRigBare(t, 0)
	r.newSub(r.planA, dayAt(11, 0))
	out := r.postLabelled("calls", "early-0900", dayAt(9, 0), dayAt(12, 0), 5, nil)
	wantStatus(t, "event before the start instant, in the open first period", out, "outside_subscription")
	r.ingest(dayAt(12, 0), 2)
	if got := r.closePeriod(uwDay).sum("usage"); got != 2 {
		t.Fatalf("first invoice usage = %dc, want 2c: from the start instant", got)
	}

	n0 := unbilledCount(t, "after_close", "api")
	arrive := r.sub().CurrentBillingPeriodStart.Add(3 * time.Hour)
	out = r.postLabelled("calls", "late-0930", dayAt(9, 30), arrive, 4, nil)
	wantStatus(t, "late event before the start instant, first period invoiced", out, "outside_subscription")
	out = r.postLabelled("calls", "late-1230", dayAt(12, 30), arrive, 4, nil)
	wantStatus(t, "late event after the start instant, first period invoiced", out, "after_close")
	if got := unbilledCount(t, "after_close", "api") - n0; got != 1 {
		t.Errorf("%s{reason=after_close,origin=api} moved by %v, want 1", unbilledMetric, got)
	}
}

// TestBillingStatus_LaterPeriodWhileTheCloseIsBehind: no billing run has
// closed April, so on June 10 the current period is still April. A price
// for model b is added on May 20 and the model c price is removed then. The
// close bills June at June's prices: the June model b event is billed, and
// the model c event is not. Ingest does not know June's prices while the
// close is behind, so it answers neither with a status. It must not answer
// no_price for the model b event, which is billed.
//
// Mutation check: classify an event after the period end by the current
// period's plans → the model b event is no_price, and then billed.
func TestBillingStatus_LaterPeriodWhileTheCloseIsBehind(t *testing.T) {
	r := newLagRigBare(t, 0)
	tokens := r.newMeter("tokens")
	plan := r.planPricing("plan_behind",
		map[string]any{"meter_id": tokens, "dimension_match": map[string]any{"model": "a"}},
		map[string]any{"meter_id": tokens, "dimension_match": map[string]any{"model": "c"}})
	r.newSub(plan, lagP0)

	// A used plan's price write is in force from the instant it is saved,
	// on the database clock (ADR-130 §4). The rig serves May 20 on a fake
	// clock, so the versions are moved to May 20, where that write would
	// have put them.
	priceAt := lagB.AddDate(0, 0, 19)
	added := r.must(http.MethodPost, "/v1/plans/"+plan+"/prices", priceAt, map[string]any{
		"meter_id": tokens, "dimension_match": map[string]any{"model": "b"}, "unit_amount_cents": "1",
	}, http.StatusCreated)
	if added["effective"] != "next_period" {
		t.Fatalf("price add on a used plan: effective = %v, want next_period", added["effective"])
	}
	var priceC string
	for _, p := range r.must(http.MethodGet, "/v1/plans/"+plan+"/prices", priceAt, nil, http.StatusOK)["data"].([]any) {
		pm := p.(map[string]any)
		if dm, _ := pm["dimension_match"].(map[string]any); dm["model"] == "c" {
			priceC = pm["id"].(string)
		}
	}
	if priceC == "" {
		t.Fatal("no model c price")
	}
	r.must(http.MethodDelete, "/v1/plans/"+plan+"/prices/"+priceC, priceAt, nil, http.StatusOK)
	r.exec(`UPDATE plan_price_versions SET valid_from = $1 WHERE id IN (
		SELECT DISTINCT ON (price_id) id FROM plan_price_versions WHERE price_id IN ($2, $3) ORDER BY price_id, valid_from DESC)`,
		priceAt, added["id"], priceC)

	arrive := lagP2.AddDate(0, 0, 9)
	if s := r.sub(); !s.CurrentBillingPeriodStart.Equal(lagP0) {
		t.Fatalf("period start = %v, want April's %v: no run has closed it", s.CurrentBillingPeriodStart, lagP0)
	}
	out := r.postLabelled("tokens", "june-b", lagP2.AddDate(0, 0, 8), arrive, 10, map[string]any{"model": "b"})
	wantStatus(t, "June model b event, close behind", out, "")
	out = r.postLabelled("tokens", "june-c", lagP2.AddDate(0, 0, 8), arrive, 100, map[string]any{"model": "c"})
	wantStatus(t, "June model c event, close behind", out, "")

	r.run(lagP2.AddDate(0, 1, 0).Add(2 * time.Hour))
	invs := r.invoices()
	if got := r.cycleInvoice(invs, lagP2).sum("usage"); got != 10 {
		r.logInvoices(invs)
		t.Errorf("June usage = %dc, want 10c: the model b price is in force in June, the model c price is not", got)
	}
	if got := usageBilled(invs); got != 10 {
		r.logInvoices(invs)
		t.Errorf("usage on all invoices = %dc, want 10c", got)
	}
}
