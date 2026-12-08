package api

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"
)

// TestFromNow_EveryReaderBillsEachPartAtItsVersion: a from_now version
// counts inside the running period from its valid_from (ADR-130 §4,
// amendment 2026-12-08). Plan A's calls go from 1¢ to 3¢ on the 10th, and
// a meter the plan did not price, images, is priced at 5¢ from then. The
// preview, the estimate over a window, customer usage, the live balance,
// the gate and the invoice all bill calls in two lines, 20 × 1¢ and 30 × 3¢,
// and images from the 10th only, 4 × 5¢. A write dates its version by the
// database's clock, so the versions are written with SQL on the test's 10th.
//
// Mutations: split no window, and calls bill 50¢ in one line and images
// nothing; count a from_now version from the window start, and calls bill
// 150¢ in one line and the 7 images before the 10th are billed.
func TestFromNow_EveryReaderBillsEachPartAtItsVersion(t *testing.T) {
	r := newLagRigGranted(t, 10000)
	change := lagP0.AddDate(0, 0, 9) // Apr 10
	images := flowStr(r.must(http.MethodPost, "/v1/meters", lagP0, map[string]any{
		"event_name": "images", "name": "Images", "unit": "images",
	}, http.StatusCreated), "id")
	r.exec(`INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, unit_amount_cents, from_now)
		SELECT tenant_id, id, $2, 3, true FROM plan_prices WHERE plan_id = $1`, r.planA, change)
	r.exec(`INSERT INTO plan_prices (id, tenant_id, plan_id, meter_id, dimension_match) VALUES ('hc_prc_fromnow_images', $1, $2, $3, '{}')`, r.tenantID, r.planA, images)
	r.exec(`INSERT INTO plan_price_versions (tenant_id, price_id, valid_from, unit_amount_cents, from_now) VALUES ($1, 'hc_prc_fromnow_images', $2, 5, true)`, r.tenantID, change)

	r.ingest(lagP0.AddDate(0, 0, 4), 20)
	r.ingest(lagP0.AddDate(0, 0, 19), 30)
	ingestImages := func(ts time.Time, qty int64) {
		t.Helper()
		r.eventSeq++
		r.must(http.MethodPost, "/v1/usage-events", ts.Add(time.Minute), map[string]any{
			"external_customer_id": r.custExt, "event_name": "images", "quantity": qty,
			"timestamp": ts.Format(time.RFC3339), "idempotency_key": fmt.Sprintf("images-%d", r.eventSeq),
		}, http.StatusCreated)
	}
	ingestImages(lagP0.AddDate(0, 0, 4), 7)
	ingestImages(lagP0.AddDate(0, 0, 19), 4)

	// Each invoice line as "amount from": the parts and their versions.
	want := []string{"20 Apr 1", "20 Apr 10", "90 Apr 10"}
	at := lagP0.AddDate(0, 0, 24)
	amounts := func(raw []map[string]any) []string {
		var out []string
		for _, l := range raw {
			if flowStr(l, "line_type") == "usage" {
				out = append(out, fmt.Sprint(flowInt(l, "amount_cents")))
			}
		}
		slices.Sort(out)
		return out
	}
	wantAmounts := []string{"20", "20", "90"}
	preview := r.must(http.MethodPost, "/v1/invoices/create_preview", at, map[string]any{"customer_id": r.custID, "subscription_id": r.subID}, http.StatusOK)
	if got := amounts(flowList(preview, "lines")); !slices.Equal(got, wantAmounts) {
		t.Errorf("preview usage lines = %v, want %v", got, wantAmounts)
	}
	estimate := r.must(http.MethodPost, "/v1/invoices/create_preview", at, map[string]any{
		"customer_id": r.custID, "subscription_id": r.subID,
		"period": map[string]any{"from": lagP0.Format(time.RFC3339), "to": at.Format(time.RFC3339)},
	}, http.StatusOK)
	if got := amounts(flowList(estimate, "lines")); !slices.Equal(got, wantAmounts) {
		t.Errorf("estimate usage lines = %v, want %v", got, wantAmounts)
	}
	var usageCents int64
	for _, tot := range flowList(r.must(http.MethodGet, "/v1/customers/"+r.custID+"/usage", at, nil, http.StatusOK), "totals") {
		if flowStr(tot, "currency") == "USD" {
			usageCents += flowInt(tot, "amount_cents")
		}
	}
	if live := r.liveUnbilled(at); usageCents != 130 || live != 130 {
		t.Errorf("customer usage %d¢, live balance unbilled %d¢, want 130¢ each", usageCents, live)
	}
	gateOnTwoServers(r)("in the period", at, 10000-130)

	var got []string
	for _, l := range r.closePeriod(lagP0).lines {
		if l.typ == "usage" && l.start != nil {
			got = append(got, fmt.Sprintf("%d %s", l.amount, l.start.UTC().Format("Jan 2")))
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("invoice usage lines = %v, want %v", got, want)
	}
}
