package invoice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
)

var readyCard = domain.CustomerPaymentSetup{
	SetupStatus: domain.PaymentSetupReady, StripeCustomerID: "cus_stripe_1", StripePaymentMethodID: "pm_1",
}

// answersStore is memStore with one step of Collect made to fail, and the
// invoice as it stands after a refused claim.
type answersStore struct {
	*memStore
	getErr, claimErr error
	settleErr        error // fails both zero-due settles
	refuseClaim      bool
	afterClaim       *domain.Invoice
	released         int
}

func (s *answersStore) Get(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	if s.getErr != nil {
		return domain.Invoice{}, s.getErr
	}
	return s.memStore.Get(ctx, tenantID, id)
}

func (s *answersStore) ClaimChargeForManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	if s.claimErr != nil {
		return domain.ChargeHold{}, s.claimErr
	}
	if s.afterClaim != nil {
		now := *s.afterClaim
		now.ID, now.TenantID = id, tenantID
		s.invoices[id] = now
	}
	if s.refuseClaim {
		return domain.ChargeHold{}, nil
	}
	return s.memStore.ClaimChargeForManualCollect(ctx, tenantID, id)
}

func (s *answersStore) MarkPaid(ctx context.Context, tenantID, id, pi string, at time.Time) (domain.Invoice, error) {
	if s.settleErr != nil {
		return domain.Invoice{}, s.settleErr
	}
	return s.memStore.MarkPaid(ctx, tenantID, id, pi, at)
}

func (s *answersStore) SettleZeroDue(ctx context.Context, tenantID, id string, at time.Time) (domain.Invoice, bool, error) {
	if s.settleErr != nil {
		return domain.Invoice{}, false, s.settleErr
	}
	return s.memStore.SettleZeroDue(ctx, tenantID, id, at)
}

func (s *answersStore) ReleaseChargeHold(context.Context, string, string, domain.ChargeHold) error {
	s.released++
	return nil
}

type failingRefusals struct {
	refusedCards
	err error
}

func (f failingRefusals) RetryBlockingDecline(context.Context, string, string, string) (string, error) {
	return "", f.err
}

// failingCredit is a credit step that fails with err, or applies nothing.
type failingCredit struct{ err error }

func (f failingCredit) ApplyToInvoiceAt(context.Context, string, string, string, int64, time.Time, ...string) (int64, error) {
	return 0, f.err
}

// coveringCredit is a credit step that covers the whole invoice.
type coveringCredit struct{ store *memStore }

func (c coveringCredit) ApplyToInvoiceAt(_ context.Context, _, _, invoiceID string, amount int64, _ time.Time, _ ...string) (int64, error) {
	inv := c.store.invoices[invoiceID]
	inv.AmountDueCents = 0
	c.store.invoices[invoiceID] = inv
	return amount, nil
}

func collectOnce(t *testing.T, h *Handler, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/invoices/"+id+"/collect", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	rr := httptest.NewRecorder()
	h.collectPayment(rr, req.WithContext(context.WithValue(auth.WithTenantID(req.Context(), "t1"), chi.RouteCtxKey, rctx)))
	return rr
}

func openInvoice() domain.Invoice {
	return domain.Invoice{
		InvoiceNumber: "INV-001", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		AmountDueCents: 5000, CustomerID: "cus_1", Currency: "USD",
	}
}

// Each refusal of Collect has its own code, so a client can tell them apart.
func TestCollect_EachRefusalHasItsOwnCode(t *testing.T) {
	with := func(change func(*domain.Invoice)) domain.Invoice {
		inv := openInvoice()
		change(&inv)
		return inv
	}
	paid := with(func(i *domain.Invoice) { i.Status, i.PaymentStatus = domain.InvoicePaid, domain.PaymentSucceeded })
	voided := with(func(i *domain.Invoice) { i.Status = domain.InvoiceVoided })
	settled := with(func(i *domain.Invoice) { i.AmountDueCents = 0 })
	for _, tc := range []struct {
		name       string
		inv        domain.Invoice
		afterClaim *domain.Invoice // set: the claim is refused and the invoice now reads so
		refuse     bool
		noStripe   bool
		setup      domain.CustomerPaymentSetup
		wantCode   string
	}{
		{name: "voided", inv: voided, setup: readyCard, wantCode: "not_payable"},
		{name: "written off", inv: with(func(i *domain.Invoice) { i.Status = domain.InvoiceUncollectible }), setup: readyCard, wantCode: "not_payable"},
		{name: "paid", inv: paid, setup: readyCard, wantCode: "invoice_already_paid"},
		{name: "no Stripe", inv: openInvoice(), noStripe: true, wantCode: "stripe_not_connected"},
		{name: "a payment page is open", inv: openInvoice(), refuse: true, setup: readyCard, wantCode: "payment_in_progress"},
		{name: "paid before the claim", inv: openInvoice(), refuse: true, afterClaim: &paid, setup: readyCard, wantCode: "invoice_already_paid"},
		{name: "voided before the claim", inv: openInvoice(), refuse: true, afterClaim: &voided, setup: readyCard, wantCode: "not_payable"},
		{name: "nothing due before the claim", inv: openInvoice(), refuse: true, afterClaim: &settled, setup: readyCard, wantCode: "no_amount_due"},
		{name: "no card", inv: openInvoice(), setup: domain.CustomerPaymentSetup{SetupStatus: domain.PaymentSetupMissing}, wantCode: "no_payment_method"},
		{name: "nothing due, tax not worked out", inv: with(func(i *domain.Invoice) { i.AmountDueCents, i.TaxStatus = 0, domain.InvoiceTaxPending }), setup: readyCard, wantCode: "no_amount_due"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := newMemStore()
			inv, err := mem.Create(context.Background(), "t1", tc.inv)
			if err != nil {
				t.Fatal(err)
			}
			store := &answersStore{memStore: mem, refuseClaim: tc.refuse, afterClaim: tc.afterClaim}
			charger := &fakeCharger{}
			h := &Handler{svc: NewService(store, nil, newMemNumberer()), charger: charger, paymentSetups: &fakePaymentSetups{setup: tc.setup}}
			if tc.noStripe {
				h.charger = nil
			}
			rr := collectOnce(t, h, inv.ID)
			if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), `"code":"`+tc.wantCode+`"`) {
				t.Errorf("%d %s, want 422 %s", rr.Code, rr.Body.String(), tc.wantCode)
			}
			if charger.called {
				t.Error("the card was charged")
			}
		})
	}
}

// A server fault before the first request to Stripe answers 503
// collect_unavailable, which frees the Idempotency-Key, and leaves no charge
// hold behind. From that request on, a fault keeps its 500.
func TestCollect_FaultBeforeStripeIs503(t *testing.T) {
	fault := errors.New("connection reset")
	for _, tc := range []struct {
		name         string
		store        answersStore
		setupErr     error
		refusalErr   error
		creditErr    error
		chargeErr    error
		nothingDue   bool
		covered      bool // credit covers the whole invoice
		wantStatus   int
		wantReleased int // the holds Collect itself releases
	}{
		{name: "the invoice read", store: answersStore{getErr: fault}, wantStatus: 503},
		{name: "the claim", store: answersStore{claimErr: fault}, wantStatus: 503},
		{name: "the credit step", creditErr: fault, wantStatus: 503, wantReleased: 1},
		{name: "the payment setup read", setupErr: fault, wantStatus: 503, wantReleased: 1},
		{name: "the refused-card read", refusalErr: fault, wantStatus: 503, wantReleased: 1},
		{name: "the settle with nothing due", nothingDue: true, store: answersStore{settleErr: fault}, wantStatus: 503},
		{name: "the settle of an invoice credit covered", covered: true, store: answersStore{settleErr: fault}, wantStatus: 503, wantReleased: 1},
		{name: "a charge not sent", chargeErr: domain.ErrChargeNotSent, wantStatus: 503},
		{name: "a charge that reached Stripe", chargeErr: fault, wantStatus: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := newMemStore()
			seed := openInvoice()
			if tc.nothingDue {
				seed.AmountDueCents = 0
			}
			inv, err := mem.Create(context.Background(), "t1", seed)
			if err != nil {
				t.Fatal(err)
			}
			store := tc.store
			store.memStore = mem
			svc := NewService(&store, nil, newMemNumberer())
			svc.SetCreditApplier(failingCredit{tc.creditErr})
			if tc.covered {
				svc.SetCreditApplier(coveringCredit{mem})
			}
			svc.SetCardRefusalReader(failingRefusals{err: tc.refusalErr})
			h := &Handler{svc: svc, charger: &fakeCharger{err: tc.chargeErr}, paymentSetups: &fakePaymentSetups{setup: readyCard, err: tc.setupErr}}

			rr := collectOnce(t, h, inv.ID)
			if rr.Code != tc.wantStatus {
				t.Fatalf("%d %s, want %d", rr.Code, rr.Body.String(), tc.wantStatus)
			}
			if tc.wantStatus == 503 && (!strings.Contains(rr.Body.String(), `"code":"collect_unavailable"`) || rr.Header().Get("Retry-After") != "1") {
				t.Errorf("Retry-After %q %s, want collect_unavailable and 1", rr.Header().Get("Retry-After"), rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), "connection reset") {
				t.Errorf("the answer names the fault: %s", rr.Body.String())
			}
			if store.released != tc.wantReleased {
				t.Errorf("%d holds released, want %d", store.released, tc.wantReleased)
			}
		})
	}
}
