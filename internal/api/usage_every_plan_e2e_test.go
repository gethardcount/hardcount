package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// Customer usage and margin over a chosen window rate every plan of the
// customer that covered part of it, an ended one included. Day D is
// 2026-04-10 (dayAt); the tenant zone is UTC.

// qsRates are the quick start's (docs/quick-start.md) prices and provider
// costs per token, in cents: Sonnet $3, $15 and $0.30 per million input,
// output and cache-read tokens, Haiku $1 and $5 per million input and
// output tokens.
var qsRates = []struct{ model, tokenType, price, cost string }{
	{"claude-sonnet-4.5", "input", "0.0003", "0.00012"},
	{"claude-sonnet-4.5", "output", "0.0015", "0.00045"},
	{"claude-sonnet-4.5", "cache_read", "0.00003", "0.000005"},
	{"claude-haiku-4.5", "input", "0.0001", "0.00008"},
	{"claude-haiku-4.5", "output", "0.0005", "0.0004"},
}

// qsMeter is a tokens meter and the quick start's provider cost rates.
func (r *lagRig) qsMeter() string {
	r.t.Helper()
	for _, rt := range qsRates {
		r.exec(`INSERT INTO provider_cost_rates (tenant_id, provider, model, token_type, unit_cost_cents)
			VALUES ($1, 'anthropic', $2, $3, $4::numeric)`, r.tenantID, rt.model, rt.tokenType, rt.cost)
	}
	return r.newMeter("tokens")
}

// qsPlan is a plan in currency pricing meterID per model and token type at
// the quick start's prices.
func (r *lagRig) qsPlan(meterID, currency string) string {
	r.t.Helper()
	prices := []map[string]any{}
	for _, rt := range qsRates {
		prices = append(prices, map[string]any{
			"meter_id": meterID, "unit_amount_cents": rt.price,
			"dimension_match": map[string]any{"model": rt.model, "token_type": rt.tokenType},
		})
	}
	p := r.must(http.MethodPost, "/v1/plans", lagP0, map[string]any{
		"code": "ai_api_" + currency, "name": "AI API " + currency, "currency": currency, "prices": prices,
	}, http.StatusCreated)
	return p["id"].(string)
}

// tokens posts one event of the tokens meter at ts: n tokens of model and
// token type, from Anthropic when costed, so it carries a provider cost.
func (r *lagRig) tokens(ts time.Time, n int64, model, tokenType string, costed bool) {
	r.t.Helper()
	r.eventSeq++
	dims := map[string]any{"model": model, "token_type": tokenType}
	if costed {
		dims["provider"] = "anthropic"
	}
	r.postLabelled("tokens", fmt.Sprintf("tok-%d", r.eventSeq), ts, ts.Add(time.Minute), n, dims)
}

// marginReport is the part of GET /v1/customers/{id}/margin the tests read.
type marginReport struct {
	RevenueCents      int64    `json:"revenue_cents"`
	RevenueCurrency   string   `json:"revenue_currency"`
	RevenueCurrencies []string `json:"revenue_currencies"`
	CostCents         string   `json:"cost_cents"`
	MarginBps         *int64   `json:"margin_bps"`
	ByModel           []struct {
		Model        string `json:"model"`
		RevenueCents int64  `json:"revenue_cents"`
		CostCents    string `json:"cost_cents"`
		MarginBps    *int64 `json:"margin_bps"`
	} `json:"by_model"`
}

// bps prints a margin that may be absent.
func bps(p *int64) any {
	if p == nil {
		return "none"
	}
	return *p
}

// windowQuery is ?from=&to= for [from, to).
func windowQuery(from, to time.Time) string {
	return "?" + url.Values{"from": {from.Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)}}.Encode()
}

func (r *lagRig) margin(from, to, at time.Time) marginReport {
	r.t.Helper()
	code, raw := r.do(http.MethodGet, "/v1/customers/"+r.custID+"/margin"+windowQuery(from, to), at, nil)
	if code != http.StatusOK {
		r.t.Fatalf("margin: %d %s", code, raw)
	}
	var rep marginReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		r.t.Fatalf("decode margin: %v", err)
	}
	return rep
}

// ACME in the quick start: the plan ends at 14:13 after usage billed $5.73
// at a cost of $2.7575, and a new plan starts at 16:04 and bills one
// uncosted Sonnet output event, $1.50. The window over both counts both
// plans' usage: $7.23 against $2.7575, 6186 bps. Each event is rated once:
// the new plan's window starts at the old one's end. So does a window that
// ends there, the final invoice's (the Margin card's "Last invoiced period"):
// $5.73, 5188 bps.
//
// Mutation-verify: rate the active subscription only (the old Get) → $1.50
// and −8383 bps. Cut the new plan's windows at the window's end before its
// floor (the old RateWindow) → $11.46 over the final invoice's window.
func TestE2E_Margin_CountsAPlanThatEndedInTheWindow(t *testing.T) {
	r := newLagRigBare(t, 0)
	plan := r.qsPlan(r.qsMeter(), "USD")
	r.setPlan(dayAt(9, 0), plan)
	ended := r.subID
	for _, e := range []struct {
		model, tokenType string
		n                int64
	}{
		{"claude-sonnet-4.5", "input", 400_000},
		{"claude-sonnet-4.5", "output", 175_000},
		{"claude-sonnet-4.5", "cache_read", 200_000},
		{"claude-haiku-4.5", "input", 600_000},
		{"claude-haiku-4.5", "output", 250_000},
	} {
		r.tokens(dayAt(11, 0), e.n, e.model, e.tokenType, true)
	}
	r.cancelNow(dayAt(14, 13))
	if got := r.finalInvoice(ended).sum("usage"); got != 573 {
		t.Fatalf("the final invoice bills %dc of usage, want 573", got)
	}
	r.setPlan(dayAt(16, 4), plan)
	r.tokens(dayAt(16, 15), 100_000, "claude-sonnet-4.5", "output", false)

	rep := r.margin(uwDay, lagB, dayAt(17, 0))
	if rep.RevenueCents != 723 || rep.RevenueCurrency != "USD" || rep.CostCents != "275.75" {
		t.Errorf("revenue %d %s, cost %s; want 723 USD and 275.75", rep.RevenueCents, rep.RevenueCurrency, rep.CostCents)
	}
	if rep.MarginBps == nil || *rep.MarginBps != 6186 {
		t.Errorf("margin_bps = %v, want 6186", bps(rep.MarginBps))
	}
	want := map[string][2]int64{"claude-sonnet-4.5": {538, 7625}, "claude-haiku-4.5": {185, 2000}}
	for _, m := range rep.ByModel {
		w, ok := want[m.Model]
		if !ok || m.RevenueCents != w[0] || m.MarginBps == nil || *m.MarginBps != w[1] {
			t.Errorf("%s: revenue %d, margin %v; want %v", m.Model, m.RevenueCents, bps(m.MarginBps), w)
		}
		delete(want, m.Model)
	}
	if len(want) != 0 {
		t.Errorf("no row for %v", want)
	}

	rep = r.margin(uwDay, dayAt(14, 13), dayAt(17, 0))
	if rep.RevenueCents != 573 || rep.CostCents != "275.75" || rep.MarginBps == nil || *rep.MarginBps != 5188 {
		t.Errorf("over the final invoice's window: revenue %d, cost %s, margin %v; want 573, 275.75 and 5188", rep.RevenueCents, rep.CostCents, bps(rep.MarginBps))
	}
}

// A gap of several days between two plans: no plan bills its usage, so the
// window counts its cost and no revenue for it. The plan that ended bills
// 120c of Sonnet input at 48c of cost; the gap's Haiku input costs 48c.
func TestE2E_Margin_AGapBetweenPlansCountsCostNotRevenue(t *testing.T) {
	r := newLagRigBare(t, 0)
	plan := r.qsPlan(r.qsMeter(), "USD")
	r.setPlan(dayAt(9, 0), plan)
	r.tokens(dayAt(11, 0), 400_000, "claude-sonnet-4.5", "input", true)
	r.cancelNow(dayAt(14, 13))
	r.tokens(dayAt(11, 0).AddDate(0, 0, 2), 600_000, "claude-haiku-4.5", "input", true)
	r.setPlan(dayAt(9, 0).AddDate(0, 0, 4), plan)

	rep := r.margin(uwDay, lagB, dayAt(17, 0).AddDate(0, 0, 4))
	if rep.RevenueCents != 120 || rep.CostCents != "96" || rep.MarginBps == nil || *rep.MarginBps != 2000 {
		t.Errorf("revenue %d, cost %s, margin %v; want 120, 96 and 2000", rep.RevenueCents, rep.CostCents, bps(rep.MarginBps))
	}
	for _, m := range rep.ByModel {
		if m.Model == "claude-haiku-4.5" && (m.RevenueCents != 0 || m.CostCents != "48" || m.MarginBps != nil) {
			t.Errorf("haiku: revenue %d, cost %s, margin %v; want 0, 48 and none", m.RevenueCents, m.CostCents, bps(m.MarginBps))
		}
	}
}

// A customer with no billing profile can move from a USD plan to a EUR plan
// that prices the same meter. A window over both shows the meter once per
// currency and a total per currency. The margin gives no revenue figure and
// no margin, and names both currencies: amounts of two currencies are never
// added.
//
// Mutation-verify: key composeMeters by meter only → one USD meter of 270
// "cents", and a margin. Drop the margin's zeroing → revenue_cents 270.
func TestE2E_Usage_TwoCurrenciesInAWindowAreNeverAdded(t *testing.T) {
	r := newLagRigBare(t, 0)
	meter := r.qsMeter()
	r.setPlan(dayAt(9, 0), r.qsPlan(meter, "USD"))
	r.tokens(dayAt(11, 0), 400_000, "claude-sonnet-4.5", "input", true)
	r.cancelNow(dayAt(14, 13))
	r.setPlan(dayAt(16, 4), r.qsPlan(meter, "EUR"))
	r.tokens(dayAt(16, 15), 100_000, "claude-sonnet-4.5", "output", true)

	code, raw := r.do(http.MethodGet, "/v1/customers/"+r.custID+"/usage"+windowQuery(uwDay, lagB), dayAt(17, 0), nil)
	if code != http.StatusOK {
		t.Fatalf("usage: %d %s", code, raw)
	}
	var u struct {
		Meters []struct {
			Currency         string `json:"currency"`
			TotalAmountCents int64  `json:"total_amount_cents"`
		} `json:"meters"`
		Totals []struct {
			Currency    string `json:"currency"`
			AmountCents int64  `json:"amount_cents"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	got := map[string]int64{}
	for _, m := range u.Meters {
		got[m.Currency] += m.TotalAmountCents
	}
	if len(u.Totals) != 2 || got["USD"] != 120 || got["EUR"] != 150 {
		t.Errorf("meters by currency %v, totals %+v; want USD 120 and EUR 150 apart", got, u.Totals)
	}
	rep := r.margin(uwDay, lagB, dayAt(17, 0))
	if rep.RevenueCents != 0 || rep.RevenueCurrency != "" || fmt.Sprint(rep.RevenueCurrencies) != "[EUR USD]" || rep.MarginBps != nil {
		t.Errorf("margin: revenue %d %q in %v, margin %v; want 0, no currency, [EUR USD] and none",
			rep.RevenueCents, rep.RevenueCurrency, rep.RevenueCurrencies, bps(rep.MarginBps))
	}
}
