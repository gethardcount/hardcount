package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/usage"
)

// unpricedLines reads GET /v1/usage/unpriced at the instant at, keyed by
// plan, meter and labels, and checks since.
func (r *lagRig) unpricedLines(at time.Time) map[string]map[string]any {
	r.t.Helper()
	out := r.must(http.MethodGet, "/v1/usage/unpriced", at, nil, http.StatusOK)
	if since, _ := time.Parse(time.RFC3339Nano, out["since"].(string)); !since.Equal(at.Add(-usage.UnpricedWindow)) {
		r.t.Errorf("since = %v, want 30 days before %v", out["since"], at)
	}
	lines := map[string]map[string]any{}
	data, _ := out["data"].([]any)
	for _, d := range data {
		wantWireShape(r.t, "UnpricedUsageLine", d)
		l := d.(map[string]any)
		labels, _ := json.Marshal(l["labels"])
		lines[l["plan_id"].(string)+" "+l["meter_id"].(string)+" "+string(labels)] = l
	}
	return lines
}

// TestUnpricedUsage_List: Home's list of usage no price bills.
//   - A line is one plan, meter and the labels the meter's prices name: the
//     team_id label does not split it, input and output are two lines. The
//     plan with no price on the meter is keyed by another plan's labels; a
//     meter whose prices name no label is one line.
//   - Each line sums quantity, events, customers and the provider cost, and
//     counts the events with none.
//   - A line leaves once a price of its plan takes it, from now or from the
//     next period.
//   - The window is the last 30 days by the events' time.
//
// Mutation: group by every label → three input lines on plan AI. Leave out
// next-period prices (read the prices in force now) → the output line stays.
func TestUnpricedUsage_List(t *testing.T) {
	r := newLagRigBare(t, 0, WithInvoiceGrace(e2eGrace))
	tokens := r.newMeter("tokens")
	m1 := func(tt string) map[string]any {
		return map[string]any{"meter_id": tokens, "dimension_match": map[string]any{"model": "m1", "token_type": tt}}
	}
	ai := r.planPricing("plan_ai", m1("input"), m1("output"))
	calls := r.planPricing("plan_calls", map[string]any{"meter_id": r.meterID})
	r.newSub(ai, lagP0)
	onPlan := func(ext, planID string) {
		c := r.must(http.MethodPost, "/v1/customers", lagP0, map[string]any{"external_id": ext, "display_name": ext, "email": ext + "@example.test"}, http.StatusCreated)
		r.must(http.MethodPost, "/v1/customers/"+c["id"].(string)+"/plan", lagP0, map[string]any{"plan_id": planID}, http.StatusOK)
	}
	onPlan("c2", ai)
	onPlan("c3", calls)
	r.must(http.MethodPut, "/v1/provider-costs", lagP0, map[string]any{
		"provider": "openai", "model": "m2", "token_type": "input", "unit_cost_cents": "0.5",
	}, http.StatusOK)

	d2 := lagP0.AddDate(0, 0, 1)
	send := func(ext, meter, key string, ts time.Time, qty int64, dims map[string]any) {
		ev := r.labelled(meter, key, ts, qty, dims)
		ev["external_customer_id"] = ext
		if code, out, _ := r.doH(http.MethodPost, "/v1/usage-events", ts, ev); code != http.StatusCreated {
			t.Fatalf("POST %s: %d %v", key, code, out)
		}
	}
	input := func(team string) map[string]any {
		d := map[string]any{"provider": "openai", "model": "m2", "token_type": "input"}
		if team != "" {
			d["team_id"] = team
		}
		return d
	}
	send(r.custExt, "tokens", "in-t1", d2, 100, input("t1"))
	send(r.custExt, "tokens", "in-t2", d2.AddDate(0, 0, 1), 50, input("t2"))
	send("c2", "tokens", "in-c2", d2.AddDate(0, 0, 2), 10, input(""))
	send("c2", "tokens", "out-c2", d2.AddDate(0, 0, 2), 7, map[string]any{"model": "m2", "token_type": "output"})
	send("c3", "tokens", "in-c3", d2.AddDate(0, 0, 2), 3, map[string]any{"model": "m2", "token_type": "input"})
	send(r.custExt, "calls", "calls-ai", d2, 2, nil)
	send(r.custExt, "tokens", "priced", d2, 1, map[string]any{"model": "m1", "token_type": "input"})

	now := d2.AddDate(0, 0, 3)
	type want struct {
		reason                         string
		quantity, cost                 string
		events, customers, withoutCost float64
		first                          time.Time
	}
	inKey := ai + " " + tokens + ` {"model":"m2","token_type":"input"}`
	outKey := ai + " " + tokens + ` {"model":"m2","token_type":"output"}`
	notOnKey := calls + " " + tokens + ` {"model":"m2","token_type":"input"}`
	callsKey := ai + " " + r.meterID + " {}"
	wants := map[string]want{
		inKey:    {"no_price", "160", "80", 3, 2, 0, d2},
		outKey:   {"no_price", "7", "0", 1, 1, 1, d2.AddDate(0, 0, 2)},
		notOnKey: {"not_on_plan", "3", "0", 1, 1, 1, d2.AddDate(0, 0, 2)},
		callsKey: {"not_on_plan", "2", "0", 1, 1, 1, d2},
	}
	lines := r.unpricedLines(now)
	if len(lines) != len(wants) {
		t.Fatalf("lines = %v, want %d", lines, len(wants))
	}
	for key, w := range wants {
		l := lines[key]
		first, _ := time.Parse(time.RFC3339Nano, flowStr(l, "first_at"))
		if l == nil || l["reason"] != w.reason || flowStr(l, "quantity") != w.quantity || flowStr(l, "provider_cost_cents") != w.cost ||
			l["events"] != w.events || l["customers"] != w.customers || l["events_without_cost"] != w.withoutCost || !first.Equal(w.first) {
			t.Errorf("line %s = %v, want %+v", key, l, w)
		}
	}

	// A price from now takes the input line; one from the next period, the
	// output line; one on plan calls, its not_on_plan line.
	price := func(planID string, match map[string]any, effective string) {
		body := map[string]any{"meter_id": tokens, "dimension_match": match, "unit_amount_cents": "1"}
		if effective != "" {
			body["effective"] = effective
		}
		r.must(http.MethodPost, "/v1/plans/"+planID+"/prices", now, body, http.StatusCreated)
	}
	price(ai, map[string]any{"model": "m2", "token_type": "input"}, "from_now")
	price(ai, map[string]any{"model": "m2", "token_type": "output"}, "")
	price(calls, map[string]any{}, "")
	lines = r.unpricedLines(now.Add(time.Minute))
	if len(lines) != 1 || lines[callsKey] == nil {
		t.Errorf("lines after the prices = %v, want only %s", lines, callsKey)
	}

	// The window: the calls event at d2 is in it for 30 days.
	if lines := r.unpricedLines(d2.Add(usage.UnpricedWindow)); lines[callsKey] == nil {
		t.Errorf("30 days after the event: lines = %v, want %s", lines, callsKey)
	}
	if lines := r.unpricedLines(d2.Add(usage.UnpricedWindow + time.Second)); len(lines) != 0 {
		t.Errorf("past 30 days: lines = %v, want none", lines)
	}
}
