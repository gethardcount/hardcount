package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/platform/migrate"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// pauseCollectionRemovedVersion is migration 00257_remove_pause_collection.
const pauseCollectionRemovedVersion = 257

// paidStripe answers every charge as paid and records the invoice each
// PaymentIntent was created for. Every other call goes to the rig's
// stand-in.
type paidStripe struct {
	mu      sync.Mutex
	charged []string
}

func installPaidStripe(t *testing.T, rig *inFlightStripe) *paidStripe {
	t.Helper()
	s := &paidStripe{}
	charge := twoStepStripe(func(req *http.Request) *http.Response {
		if req.Method != "POST" || req.URL.Path != "/v1/payment_intents" {
			return rig.answer(req)
		}
		b, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(b))
		amount, _ := strconv.Atoi(form.Get("amount"))
		s.mu.Lock()
		s.charged = append(s.charged, form.Get("metadata[hardcount_invoice_id]"))
		n := len(s.charged)
		s.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(confirmPaid, n, amount))),
			Request:    req,
		}
	})
	prev := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.stripe.com" {
			return prev.RoundTrip(req)
		}
		return charge(req), nil
	})
	t.Cleanup(func() { http.DefaultTransport = prev })
	return s
}

func (s *paidStripe) invoicesCharged() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.charged...)
}

// TestUpgrade_RemovePauseCollection_HeldInvoiceWaitsForChargeNow: after
// migration 00257, an invoice that a pause held is not charged by the
// automatic charge, which charges the queued invoice of a subscription that
// was never paused in the same run. It reads as awaiting payment, and Charge
// now collects it. The real router, database, charge path and automatic
// charge run on the migrated database; only api.stripe.com is stood in for.
func TestUpgrade_RemovePauseCollection_HeldInvoiceWaitsForChargeNow(t *testing.T) {
	r := newInFlightRig(t, "Upgrade held invoice", []int{3, 4, 7}, nil)
	stripe := installPaidStripe(t, r.stripe)
	// No payment retries: an invoice finalized with no card starts no run,
	// so only the automatic charge and Charge now can charge it.
	r.call("PUT", "/v1/dunning/policy", map[string]any{
		"enabled": false, "retry_days": []int{3, 4, 7},
		"final_subscription_action": "none", "final_invoice_action": "none",
	}).want(t, 200, "turn payment retries off")

	customerID := flowStr(r.call("POST", "/v1/customers", map[string]any{
		"external_id": "upgrade-held", "display_name": "Upgrade Held", "email": "held@upgrade.test",
	}).want(t, 201, "create customer").body, "id")
	planID := flowStr(r.call("POST", "/v1/plans", map[string]any{
		"code": "upgrade-held", "name": "Upgrade held", "currency": "USD", "billing_interval": "monthly",
		"base_amount_cents": 1000, "base_bill_timing": "in_arrears",
	}).want(t, 201, "create plan").body, "id")
	subscribe := func(code string) string {
		return flowStr(r.call("POST", "/v1/subscriptions", map[string]any{
			"code": code, "display_name": code, "customer_id": customerID,
			"items": []map[string]any{{"plan_id": planID, "quantity": 1}}, "billing_time": "anniversary",
		}).want(t, 201, "create subscription "+code).body, "id")
	}
	pausedSub, runningSub := subscribe("was-paused"), subscribe("never-paused")
	// An invoice of each subscription, finalized while the customer has no
	// card: it is queued for the automatic charge and nothing is charged.
	finalized := func(subscriptionID string) string {
		id := flowStr(r.call("POST", "/v1/invoices", map[string]any{
			"customer_id": customerID, "subscription_id": subscriptionID,
			"line_items": []map[string]any{{"description": "Seats", "quantity": 1, "unit_amount_cents": 4200}},
		}).want(t, 201, "create invoice").body, "id")
		r.call("POST", "/v1/invoices/"+id+"/finalize", nil).want(t, 200, "finalize")
		return id
	}
	held, queued := finalized(pausedSub), finalized(runningSub)
	addCard(t, r, customerID, "pm_upgrade_held")
	if got := stripe.invoicesCharged(); len(got) != 0 {
		t.Fatalf("setup: charges before the upgrade: %v, want none", got)
	}

	// The database as the previous release left it: 00257 rolled back, and
	// collection paused on one subscription. No release can pause
	// collection any more, so the pause is written by hand. Then 00257 runs.
	adminURL := os.Getenv("TEST_ADMIN_DATABASE_URL")
	if adminURL == "" {
		adminURL = "postgres://hardcount:hardcount@localhost:5432/hardcount_test?sslmode=disable"
	}
	t.Cleanup(func() {
		if err := migrate.Up(adminURL); err != nil {
			t.Errorf("migrate the test database back up: %v", err)
		}
	})
	if v, err := migrate.Down(adminURL); err != nil || v != pauseCollectionRemovedVersion-1 {
		t.Fatalf("roll back 00257: version %d, %v; want %d", v, err, pauseCollectionRemovedVersion-1)
	}
	admin := testutil.AdminPool(t)
	if _, err := admin.Exec(`UPDATE subscriptions SET pause_collection_behavior = 'keep_as_draft' WHERE id = $1`, pausedSub); err != nil {
		t.Fatalf("pause collection by hand: %v", err)
	}
	if err := migrate.Up(adminURL); err != nil {
		t.Fatalf("run 00257: %v", err)
	}

	heldInv := r.invoice(held)
	if flowStr(heldInv, "status") != "finalized" || flowStr(heldInv, "payment_status") != "pending" {
		t.Fatalf("held invoice after the upgrade: %v/%v, want finalized/pending", heldInv["status"], heldInv["payment_status"])
	}
	if att := flowObj(heldInv, "attention"); flowStr(att, "reason") != "awaiting_payment" {
		t.Errorf("held invoice's attention after the upgrade: %v, want awaiting_payment", att)
	}

	// The billing job's automatic charge, as its leader runs it: the
	// never-paused invoice is charged, the held one is not.
	ctx := clock.WithoutInstant(postgres.WithLivemode(context.Background(), false))
	if _, errs := r.srv.BillingEngine.RetryPendingCharges(leadertest.Token(t, admin, ctx, leader.RoleBilling), 50, nil); len(errs) != 0 {
		t.Fatalf("automatic charge: %v", errs)
	}
	if got := stripe.invoicesCharged(); len(got) != 1 || got[0] != queued {
		t.Fatalf("invoices the automatic charge charged: %v, want only %s, the never-paused subscription's", got, queued)
	}
	if got := r.invoice(queued); flowStr(got, "status") != "paid" {
		t.Errorf("never-paused invoice after the automatic charge: %v, want paid", got["status"])
	}
	if got := r.invoice(held); flowStr(got, "payment_status") != "pending" {
		t.Fatalf("held invoice after the automatic charge: payment_status %v, want pending: nothing may charge it but the operator", got["payment_status"])
	}

	// Charge now.
	r.call("POST", "/v1/invoices/"+held+"/collect", nil).want(t, 200, "Charge now")
	if got := stripe.invoicesCharged(); len(got) != 2 || got[1] != held {
		t.Fatalf("invoices charged after Charge now: %v, want %s second", got, held)
	}
	if got := r.invoice(held); flowStr(got, "status") != "paid" {
		t.Errorf("held invoice after Charge now: %v, want paid", got["status"])
	}
}

// addCard saves pm as the customer's card, as Stripe's setup_intent.succeeded
// does.
func addCard(t *testing.T, r *inFlightRig, customerID, pm string) {
	t.Helper()
	r.call("POST", "/v1/customers/"+customerID+"/payment-methods/setup-session", map[string]any{}).want(t, 201, "setup session")
	r.webhook(map[string]any{
		"id": "evt_setup_" + pm, "object": "event", "type": "setup_intent.succeeded",
		"created": time.Now().Unix(), "livemode": false,
		"data": map[string]any{"object": map[string]any{
			"id": "seti_" + pm, "object": "setup_intent", "status": "succeeded", "payment_method": pm,
			"metadata": map[string]any{"hardcount_customer_id": customerID},
		}},
	}).want(t, 200, "setup_intent.succeeded")
}
