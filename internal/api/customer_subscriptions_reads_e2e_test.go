package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// A customer's active subscriptions are found behind 51 newer canceled ones,
// one more than a page of the subscription list: by the invoice preview, the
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
	r.exec(`WITH mode AS (SELECT set_config('app.livemode', 'off', true) AS m)
		INSERT INTO subscriptions (id, tenant_id, livemode, code, display_name, customer_id, plan_id, status, billing_time,
			started_at, canceled_at, current_billing_period_start, current_billing_period_end, created_at, updated_at)
		SELECT 'hc_sub_old' || g, tenant_id, livemode, 'old-' || g, display_name, customer_id, plan_id, 'canceled', billing_time,
			started_at, now(), current_billing_period_start, current_billing_period_end,
			created_at + g * interval '1 second', updated_at
		FROM subscriptions, mode, generate_series(1, 51) g WHERE id = $1 AND m = 'off'`, newest)

	t.Run("invoice preview", func(t *testing.T) {
		code, out, raw := r.do(time.Time{}, http.MethodPost, "/v1/invoices/create_preview", map[string]any{"customer_id": cust})
		if code != http.StatusOK || flowStr(out, "subscription_id") != newest {
			t.Errorf("preview: %d %s, want one of subscription %s", code, raw, newest)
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
