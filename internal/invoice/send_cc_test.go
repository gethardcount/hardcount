package invoice

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// ccCapturingSender records the cc list and the flags handed to SendInvoice.
type ccCapturingSender struct {
	called         bool
	to             string
	cc             []string
	writtenOff     bool
	paidFromCredit bool
	belowMinimum   bool
}

func (c *ccCapturingSender) SendTopupOffer(context.Context, string, string, string, []string, string, domain.TopupPay, domain.TopupCredit, string, string) error {
	c.called = true
	return nil
}

func (c *ccCapturingSender) SendInvoice(_ context.Context, _, to string, cc []string, _, _ string, _ int64, _ string, _ []byte, _ string, writtenOff, paidFromCredit, belowMinimum bool) error {
	c.called = true
	c.to = to
	c.cc = cc
	c.writtenOff = writtenOff
	c.paidFromCredit = paidFromCredit
	c.belowMinimum = belowMinimum
	return nil
}

// stripeConnection answers whether Stripe is connected, for every mode.
type stripeConnection bool

func (c stripeConnection) KeyStateFor(context.Context, string, bool) (domain.StripeKeyState, error) {
	return stripeIs(c).state(), nil
}

// staticCustomerGetter serves one customer with a stored CC list.
type staticCustomerGetter struct{ cust domain.Customer }

func (s staticCustomerGetter) Get(context.Context, string, string) (domain.Customer, error) {
	return s.cust, nil
}
func (s staticCustomerGetter) GetBillingProfile(context.Context, string, string) (domain.CustomerBillingProfile, error) {
	return domain.CustomerBillingProfile{}, nil
}

func sendReq(t *testing.T, h *Handler, invoiceID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/invoices/"+invoiceID+"/send", bytes.NewBufferString(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", invoiceID)
	reqCtx := postgres.WithLivemode(auth.WithTenantID(req.Context(), "t1"), false)
	reqCtx = context.WithValue(reqCtx, chi.RouteCtxKey, rctx)
	req = req.WithContext(reqCtx)
	rr := httptest.NewRecorder()
	h.sendEmail(rr, req)
	return rr
}

// TestSendEmail_CCTriState pins the ADR-082 override contract on
// POST /v1/invoices/{id}/send:
//   - absent additional_emails → the customer's STORED list is CC'd
//     (legacy {email} bodies now CC by default — the Orb-parity change),
//   - explicit [] → primary only,
//   - explicit list → validated exact override (bad entry → 422).
func TestSendEmail_CCTriState(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	inv, err := store.Create(ctx, "t1", domain.Invoice{
		InvoiceNumber: "INV-CC-1", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentPending, CustomerID: "cus_cc", Currency: "USD",
		TotalAmountCents: 10000, AmountDueCents: 10000,
	})
	if err != nil {
		t.Fatalf("seed invoice: %v", err)
	}

	newHandler := func() (*Handler, *ccCapturingSender) {
		sender := &ccCapturingSender{}
		h := &Handler{svc: NewService(store, nil, newMemNumberer())}
		h.customers = staticCustomerGetter{cust: domain.Customer{
			ID: "cus_cc", DisplayName: "CC Co", Email: "ap@acme.test",
			AdditionalEmails: []string{"finance@acme.test", "eng@acme.test"},
		}}
		h.emailSender = sender
		h.emailConfigured = true
		return h, sender
	}

	// Legacy body → stored list CC'd.
	h, sender := newHandler()
	if rr := sendReq(t, h, inv.ID, `{"email":"ap@acme.test"}`); rr.Code != http.StatusOK {
		t.Fatalf("legacy body: status %d body=%s", rr.Code, rr.Body.String())
	}
	if !reflect.DeepEqual(sender.cc, []string{"finance@acme.test", "eng@acme.test"}) {
		t.Errorf("legacy body must CC the stored list, got %v", sender.cc)
	}

	// To address equal to a stored CC entry → that entry dropped from cc.
	h, sender = newHandler()
	if rr := sendReq(t, h, inv.ID, `{"email":"finance@acme.test"}`); rr.Code != http.StatusOK {
		t.Fatalf("to==stored-cc: status %d", rr.Code)
	}
	if !reflect.DeepEqual(sender.cc, []string{"eng@acme.test"}) {
		t.Errorf("stored entry equal to To must be dropped, got %v", sender.cc)
	}

	// Explicit [] → primary only.
	h, sender = newHandler()
	if rr := sendReq(t, h, inv.ID, `{"email":"ap@acme.test","additional_emails":[]}`); rr.Code != http.StatusOK {
		t.Fatalf("explicit []: status %d", rr.Code)
	}
	if len(sender.cc) != 0 {
		t.Errorf("explicit [] must send primary-only, got cc=%v", sender.cc)
	}

	// Explicit override → exact validated list (normalized). A display-name
	// entry is refused (send_recipient_test.go).
	h, sender = newHandler()
	if rr := sendReq(t, h, inv.ID, `{"email":"ap@acme.test","additional_emails":[" Boss@Acme.Test "]}`); rr.Code != http.StatusOK {
		t.Fatalf("override: status %d", rr.Code)
	}
	if !reflect.DeepEqual(sender.cc, []string{"boss@acme.test"}) {
		t.Errorf("override must be the normalized exact list, got %v", sender.cc)
	}

	// Override entry equal to the To address → 422, nothing sent.
	h, sender = newHandler()
	if rr := sendReq(t, h, inv.ID, `{"email":"ap@acme.test","additional_emails":["ap@acme.test"]}`); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("override==to: status %d, want 422", rr.Code)
	}
	if sender.called {
		t.Error("nothing may be sent on a validation failure")
	}
}

// TestSendEmail_SaysWhyThePageHasNoPay: the email must not offer "View & pay"
// when the invoice's hosted page has no Pay button: a written-off invoice
// (ADR-110), a usage invoice, which is paid from credit (ADR-088), and one
// Stripe refused to charge as below its minimum. The
// handler tells the sender which applies, for the operator's send and the
// collector's email alike (both go through emailInvoice).
func TestSendEmail_SaysWhyThePageHasNoPay(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		status                    domain.InvoiceStatus
		reason                    domain.InvoiceBillingReason
		writtenOff, credit, below bool
	}{
		{"written off", domain.InvoiceUncollectible, domain.BillingReasonManual, true, false, false},
		{"made by hand", domain.InvoiceFinalized, domain.BillingReasonManual, false, false, false},
		{"usage", domain.InvoiceFinalized, domain.BillingReasonSubscriptionCycle, false, true, false},
		{"below Stripe's minimum", domain.InvoiceFinalized, domain.BillingReasonManual, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			var belowAt *time.Time
			if tc.below {
				at := time.Now()
				belowAt = &at
			}
			inv, err := store.Create(context.Background(), "t1", domain.Invoice{
				InvoiceNumber: "INV-WO-" + tc.name, Status: tc.status, BillingReason: tc.reason,
				PaymentStatus: domain.PaymentPending, CustomerID: "cus_cc", Currency: "USD",
				TotalAmountCents: 10000, AmountDueCents: 10000, BelowMinimumAt: belowAt,
			})
			if err != nil {
				t.Fatalf("seed invoice: %v", err)
			}
			sender := &ccCapturingSender{}
			h := &Handler{svc: NewService(store, nil, newMemNumberer()), emailSender: sender, emailConfigured: true}
			h.customers = staticCustomerGetter{cust: domain.Customer{ID: "cus_cc", DisplayName: "CC Co", Email: "ap@acme.test"}}
			if rr := sendReq(t, h, inv.ID, `{"email":"ap@acme.test"}`); rr.Code != http.StatusOK {
				t.Fatalf("status %d; body=%s", rr.Code, rr.Body.String())
			}
			if !sender.called || sender.writtenOff != tc.writtenOff || sender.paidFromCredit != tc.credit || sender.belowMinimum != tc.below {
				t.Errorf("sent %v, writtenOff %v, paidFromCredit %v, belowMinimum %v; want %v, %v, %v",
					sender.called, sender.writtenOff, sender.paidFromCredit, sender.belowMinimum, tc.writtenOff, tc.credit, tc.below)
			}
		})
	}
}

// TestSendEmail_RefusesWhenEmailNotConfigured: the send is queued, so on a
// server with no SMTP it used to answer 200 {"status":"sent"} — the dashboard
// toasted "Invoice sent" while the queued row failed with "SMTP not
// configured". The handler now refuses with a stable code and queues nothing.
func TestSendEmail_RefusesWhenEmailNotConfigured(t *testing.T) {
	store := newMemStore()
	inv, err := store.Create(context.Background(), "t1", domain.Invoice{
		InvoiceNumber: "INV-NOSMTP", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentPending, CustomerID: "cus_cc", Currency: "USD",
		TotalAmountCents: 10000, AmountDueCents: 10000,
	})
	if err != nil {
		t.Fatalf("seed invoice: %v", err)
	}
	sender := &ccCapturingSender{}
	h := &Handler{svc: NewService(store, nil, newMemNumberer()), emailSender: sender} // emailConfigured: false

	rr := sendReq(t, h, inv.ID, `{"email":"ap@acme.test"}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"code":"email_not_configured"`)) {
		t.Errorf("want code email_not_configured, got %s", rr.Body.String())
	}
	if !bytes.Contains(rr.Body.Bytes(), []byte("Email isn't set up on this server, so nothing was sent.")) {
		t.Errorf("want the operator message, got %s", rr.Body.String())
	}
	if sender.called {
		t.Error("an email was queued on a server that cannot send it")
	}
}

// TestSendEmail_RefusesDraftAndVoided: the email reads "Your invoice is
// ready" over the amount due and a pay button. A draft is not issued yet and a
// voided invoice is cancelled, so sending either asks the customer for money
// they do not owe. Both are refused and nothing is queued; every issued status
// still sends (a paid or written-off invoice's document is the customer's
// record). An unpaid top-up's email is only its pay link, so it is refused
// where the link can't be built or Stripe can't take the payment.
func TestSendEmail_RefusesDraftAndVoided(t *testing.T) {
	cases := []struct {
		status domain.InvoiceStatus
		// topupWithout is "" for an ordinary invoice, else an unpaid top-up
		// on a server without its pay link ("link"), without Stripe in the
		// mode ("stripe"), or with a key Stripe refused ("key").
		topupWithout string
		wantCode     int
		wantText     string
	}{
		{domain.InvoiceDraft, "", http.StatusConflict, `"code":"invoice_not_sendable"`},
		{domain.InvoiceDraft, "link", http.StatusConflict, "HOSTED_INVOICE_BASE_URL"},
		{domain.InvoiceDraft, "stripe", http.StatusConflict, "Stripe isn't connected in this mode"},
		{domain.InvoiceDraft, "key", http.StatusConflict, "Stripe refused this mode's API key"},
		{domain.InvoiceVoided, "", http.StatusConflict, `"code":"invoice_not_sendable"`},
		{domain.InvoiceFinalized, "", http.StatusOK, ""},
		{domain.InvoicePaid, "", http.StatusOK, ""},
		{domain.InvoiceUncollectible, "", http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s topup without %q", tc.status, tc.topupWithout), func(t *testing.T) {
			store := newMemStore()
			seed := domain.Invoice{
				InvoiceNumber: "INV-ST-" + string(tc.status), Status: tc.status,
				PaymentStatus: domain.PaymentPending, CustomerID: "cus_cc", Currency: "USD",
				TotalAmountCents: 10000, AmountDueCents: 10000,
			}
			if tc.topupWithout != "" {
				seed.InvoiceNumber, seed.BillingReason, seed.PublicToken = "", domain.BillingReasonTopup, "tok_topup"
			}
			inv, err := store.Create(context.Background(), "t1", seed)
			if err != nil {
				t.Fatalf("seed invoice: %v", err)
			}
			sender := &ccCapturingSender{}
			h := &Handler{svc: NewService(store, nil, newMemNumberer()), emailSender: sender, emailConfigured: true}
			h.svc.SetHostedPayConfigured(tc.topupWithout != "link")
			var checker StripeChecker = stripeConnection(tc.topupWithout != "stripe")
			if tc.topupWithout == "key" {
				checker = &countingStripe{state: domain.StripeKeyRefused}
			}
			h.svc.SetStripeChecker(checker)
			h.customers = staticCustomerGetter{cust: domain.Customer{ID: "cus_cc", DisplayName: "CC Co", Email: "ap@acme.test"}}

			rr := sendReq(t, h, inv.ID, `{"email":"ap@acme.test"}`)
			if rr.Code != tc.wantCode {
				t.Fatalf("status %d, want %d; body=%s", rr.Code, tc.wantCode, rr.Body.String())
			}
			if tc.wantCode == http.StatusOK {
				if !sender.called {
					t.Error("an issued invoice must still be emailed")
				}
				return
			}
			if tc.topupWithout != "" && !bytes.Contains(rr.Body.Bytes(), []byte(`"code":"invalid_state"`)) {
				t.Errorf("want code invalid_state, got %s", rr.Body.String())
			}
			if !bytes.Contains(rr.Body.Bytes(), []byte(tc.wantText)) {
				t.Errorf("want %s, got %s", tc.wantText, rr.Body.String())
			}
			if sender.called {
				t.Errorf("a %s invoice was emailed to the customer", tc.status)
			}
		})
	}
}
