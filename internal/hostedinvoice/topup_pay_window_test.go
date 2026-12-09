package hostedinvoice

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// An unpaid top-up can be paid on its page for 60 days after it was made.
// After that the page has no Pay button and says why, and a Pay sent from a
// page opened earlier answers 409 topup_too_old without a checkout session.
func TestHostedTopup_PastItsPayWindow_HasNoPay(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name    string
		age     time.Duration
		payable bool
	}{
		{name: "day 59", age: 59 * day, payable: true},
		{name: "day 61", age: 61 * day},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fi, fc, fs := newFakeInvoices(), newFakeCustomers(), newFakeSettings()
			inv := seedFinalized(t, fi, fc, fs, "hc_pinv_topup")
			inv.Status, inv.BillingReason, inv.InvoiceNumber = domain.InvoiceDraft, domain.BillingReasonTopup, ""
			inv.TaxStatus, inv.CreatedAt = domain.InvoiceTaxOK, time.Now().Add(-tc.age)
			fi.byToken["hc_pinv_topup"] = inv
			stripe := &fakeCheckout{url: "https://checkout.stripe.com/c/cs_test_topup"}
			r := mountRouter(newTestHandler(fi, fc, fs, stripe))

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/hc_pinv_topup", nil))
			var view HostedInvoicePayload
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != http.StatusOK {
				t.Fatalf("view: %d %v, body=%s", w.Code, err, w.Body.String())
			}
			wantReason := ""
			if !tc.payable {
				wantReason = PayUnavailableTopupTooOld
			}
			if view.PayEnabled != tc.payable || view.PayUnavailableReason != wantReason {
				t.Errorf("pay_enabled/reason = %v/%q, want %v/%q", view.PayEnabled, view.PayUnavailableReason, tc.payable, wantReason)
			}

			w = httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/hc_pinv_topup/checkout", nil))
			if tc.payable {
				if w.Code != http.StatusOK {
					t.Errorf("pay: %d, want 200, body=%s", w.Code, w.Body.String())
				}
				return
			}
			var body struct {
				Error struct{ Code string } `json:"error"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if w.Code != http.StatusConflict || body.Error.Code != domain.TopupTooOldCode || stripe.lastTenant != "" {
				t.Errorf("pay: %d %q, session for %q; want 409 topup_too_old and no session", w.Code, body.Error.Code, stripe.lastTenant)
			}
		})
	}
}
