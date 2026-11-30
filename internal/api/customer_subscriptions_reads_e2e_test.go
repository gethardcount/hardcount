package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// A customer's active subscriptions are found behind 50 newer canceled ones,
// a page of the subscription list: by the invoice preview, the
// usage summary and the public cost dashboard. Both periods start together, so
// the preview picks the newest subscription, and the lists start with it.
func TestE2E_CustomerReads_FindTheActiveSubscriptionsBehindNewerCanceledOnes(t *testing.T) {
	r := newPPRig(t, "customer reads")
	calls := r.meter("calls", "sum")
	plan, _ := r.plan("pro", perUnit(calls, "10", nil))
	other, _ := r.plan("other")
	cust := r.customer("cr-cus")
	oldest, p0, _ := r.subscribe(time.Time{}, cust, plan)
	newest, _, _ := r.subscribe(time.Time{}, cust, other)
	r.ingest(time.Time{}, "cr-cus", "calls", 10, recent(p0), nil)
	left, _ := r.plan("left")
	for range 50 {
		sub, _, _ := r.subscribe(time.Time{}, cust, left)
		r.must(time.Time{}, http.MethodPost, "/v1/subscriptions/"+sub+"/cancel", map[string]any{}, http.StatusOK)
	}

	t.Run("invoice preview", func(t *testing.T) {
		code, out, raw := r.do(time.Time{}, http.MethodPost, "/v1/invoices/create_preview", map[string]any{"customer_id": cust})
		if code != http.StatusOK || flowStr(out, "subscription_id") != newest {
			t.Errorf("preview: %d %s, want a preview of subscription %s", code, raw, newest)
		}
	})
	wantBoth := func(t *testing.T, code int, out map[string]any, raw []byte) {
		t.Helper()
		var ids []string
		for _, sub := range flowList(out, "subscriptions") {
			ids = append(ids, flowStr(sub, "id"))
		}
		var total float64
		for _, tot := range flowList(out, "totals") {
			total += tot["amount_cents"].(float64)
		}
		if code != http.StatusOK || !slices.Equal(ids, []string{newest, oldest}) || total != 100 {
			t.Errorf("%d, subscriptions %v, total %v; want %s then %s, and 100: %s", code, ids, total, newest, oldest, raw)
		}
	}
	t.Run("usage summary", func(t *testing.T) {
		code, out, raw := r.do(time.Time{}, http.MethodGet, "/v1/customers/"+cust+"/usage", nil)
		wantBoth(t, code, out, raw)
	})
	t.Run("public cost dashboard", func(t *testing.T) {
		url := flowStr(r.must(time.Time{}, http.MethodPost, "/v1/customers/"+cust+"/rotate-cost-dashboard-token", nil, http.StatusOK), "public_url")
		code, out, raw := r.do(time.Time{}, http.MethodGet, url[strings.Index(url, "/v1/"):], nil)
		wantBoth(t, code, out, raw)
	})
}

// TestE2E_CustomerArchive_NamesTheSubscriptionsThatStillBill: archiving is
// refused while active subscriptions bill, and the answer names them newest
// first, as the customer page lists them. A canceled one does not count.
func TestE2E_CustomerArchive_NamesTheSubscriptionsThatStillBill(t *testing.T) {
	r := newPPRig(t, "customer archive")
	cust := r.customer("ca-cus")
	create := func(code, name string) string {
		plan, _ := r.plan(code)
		return flowStr(r.must(time.Time{}, http.MethodPost, "/v1/subscriptions", map[string]any{
			"code": code, "display_name": name, "customer_id": cust, "plan_id": plan, "billing_time": "calendar",
		}, http.StatusCreated), "id")
	}
	first, second, third := create("a", "First"), create("b", "Second"), create("c", "Third")
	cancel := func(id string) {
		r.must(time.Time{}, http.MethodPost, "/v1/subscriptions/"+id+"/cancel", map[string]any{}, http.StatusOK)
	}
	cancel(second)
	msg := r.refused(http.MethodPatch, "/v1/customers/"+cust, map[string]any{"status": "archived"}, http.StatusConflict, "invalid_state")
	if want := "2 subscriptions that still bill (Third, First)"; !strings.Contains(msg, want) {
		t.Errorf("refusal %q, want it to say %q", msg, want)
	}
	cancel(first)
	cancel(third)
	r.must(time.Time{}, http.MethodPatch, "/v1/customers/"+cust, map[string]any{"status": "archived"}, http.StatusOK)
}
