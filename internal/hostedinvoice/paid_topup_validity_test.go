package hostedinvoice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

type fixedGrant struct{ expiresAt *time.Time }

func (g fixedGrant) TopupGrant(context.Context, string, string) (int64, *time.Time, bool, error) {
	return 10000, g.expiresAt, true, nil
}

// A paid top-up's page states how long its credit lasts from the grant it
// funded, not its line's offer: a top-up from v0.10.0, made a top-up on
// upgrade, has no validity on its line and a grant that expires.
func TestViewInvoice_PaidTopupStatesItsGrantsExpiry(t *testing.T) {
	fi, fc, fs := newFakeInvoices(), newFakeCustomers(), newFakeSettings()
	const token = "hc_pinv_paid_topup"
	inv := seedFinalized(t, fi, fc, fs, token)
	inv.BillingReason, inv.Status, inv.PaymentStatus = domain.BillingReasonTopup, domain.InvoicePaid, domain.PaymentSucceeded
	fi.byToken[token] = inv
	granted := int64(10000)
	fi.lineItems[inv.ID] = []domain.InvoiceLineItem{{InvoiceID: inv.ID, LineType: domain.LineTypeAddOn, Description: "Prepaid credit",
		Quantity: 1, UnitAmountCents: 9000, AmountCents: 9000, TotalAmountCents: 9000, CommitGrantedCents: &granted}}
	expires := time.Now().UTC().AddDate(1, 0, 0)
	h := New(Deps{Invoices: fi, Customers: fc, Settings: fs, CreditNotes: fakeCreditNotes{}, TopupGrants: fixedGrant{&expires},
		Stripe: &fakeCheckout{}, StripeReady: &fakeReady{ready: true}, BaseURL: "https://app.hardcount.dev"})
	w := httptest.NewRecorder()
	mountRouter(h).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+token, nil))
	var resp struct {
		Topup *struct {
			Validity string `json:"validity"`
		} `json:"topup"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Topup == nil {
		t.Fatalf("%d: %s", w.Code, w.Body.String())
	}
	if want := "It expires on " + expires.In(domain.LoadLocationOrUTC(inv.BillingTimezone)).Format("Jan 2, 2006") + "."; resp.Topup.Validity != want {
		t.Errorf("validity %q, want %q", resp.Topup.Validity, want)
	}
}

// A missing required part stops start-up with a sentence, instead of failing
// the first customer page that needs it.
func TestNew_RefusesWithoutARequiredPart(t *testing.T) {
	full := func() Deps {
		return Deps{Invoices: &fakeInvoices{}, Customers: &fakeCustomers{}, Settings: &fakeSettings{}, CreditNotes: fakeCreditNotes{},
			TopupGrants: fixedGrant{}, Stripe: &fakeCheckout{}, StripeReady: &fakeReady{}}
	}
	for part, drop := range map[string]func(*Deps){
		"TopupGrants": func(d *Deps) { d.TopupGrants = nil },
		"Stripe":      func(d *Deps) { d.Stripe = nil },
		"StripeReady": func(d *Deps) { d.StripeReady = nil },
	} {
		t.Run(part, func(t *testing.T) {
			defer func() {
				got, _ := recover().(string)
				if !strings.Contains(got, part+" is required") {
					t.Fatalf("New without %s: recovered %q, want the required-part sentence", part, got)
				}
			}()
			deps := full()
			drop(&deps)
			New(deps)
		})
	}
}
