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
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

var readyCard = domain.CustomerPaymentSetup{
	SetupStatus: domain.PaymentSetupReady, StripeCustomerID: "cus_stripe_1", StripePaymentMethodID: "pm_1",
}

// answersStore is memStore with one step of Collect made to fail, or with the
// invoice changed by another writer at Collect's claim or settle.
type answersStore struct {
	*memStore
	getErr, claimErr error
	settleErr        error // fails the zero-due settle
	holdErr          error // fails the hold read after a refused claim
	reGet            error // fails every invoice read after the claim
	refuseClaim      bool
	changedTo        *domain.Invoice // what another writer made of the invoice
	claimed          bool
	released         int
}

func (s *answersStore) Get(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	if s.getErr != nil {
		return domain.Invoice{}, s.getErr
	}
	if s.claimed && s.reGet != nil {
		return domain.Invoice{}, s.reGet
	}
	return s.memStore.Get(ctx, tenantID, id)
}

func (s *answersStore) ChargeHoldStateOf(ctx context.Context, tenantID, id string) (domain.ChargeHoldState, error) {
	if s.holdErr != nil {
		return domain.ChargeHoldNone, s.holdErr
	}
	return s.memStore.ChargeHoldStateOf(ctx, tenantID, id)
}

func (s *answersStore) anotherWriter(tenantID, id string) {
	if s.changedTo != nil {
		changed := *s.changedTo
		changed.ID, changed.TenantID = id, tenantID
		s.invoices[id] = changed
	}
}

func (s *answersStore) ClaimManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	if s.claimErr != nil {
		return domain.ChargeHold{}, s.claimErr
	}
	s.claimed = true
	s.anotherWriter(tenantID, id)
	if s.refuseClaim {
		return domain.ChargeHold{}, nil
	}
	return s.memStore.ClaimManualCollect(ctx, tenantID, id)
}

func (s *answersStore) SettleZeroDue(ctx context.Context, tenantID, id string, at time.Time) (domain.Invoice, error) {
	if s.settleErr != nil {
		return domain.Invoice{}, s.settleErr
	}
	s.anotherWriter(tenantID, id)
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
	ctx := postgres.WithLivemode(auth.WithTenantID(req.Context(), "t1"), false)
	h.collectPayment(rr, req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx)))
	return rr
}

func openInvoice() domain.Invoice {
	return domain.Invoice{
		InvoiceNumber: "INV-001", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending,
		AmountDueCents: 5000, CustomerID: "cus_1", Currency: "USD",
	}
}

// Each state Collect refuses answers 409 with its own code, and charges
// nothing. A usage invoice is refused after its credit is applied (no credit
// step here), with a card on file.
func TestCollect_EachRefusalHasItsOwnCode(t *testing.T) {
	with := func(change func(*domain.Invoice)) domain.Invoice {
		inv := openInvoice()
		change(&inv)
		return inv
	}
	paid := with(func(i *domain.Invoice) { i.Status, i.PaymentStatus = domain.InvoicePaid, domain.PaymentSucceeded })
	voided := with(func(i *domain.Invoice) { i.Status = domain.InvoiceVoided })
	unknown := with(func(i *domain.Invoice) { i.PaymentStatus, i.StripePaymentIntentID = domain.PaymentUnknown, "pi_1" })
	nothingDue := with(func(i *domain.Invoice) { i.AmountDueCents = 0 })
	tooOld := with(func(i *domain.Invoice) {
		i.Status, i.BillingReason, i.InvoiceNumber = domain.InvoiceDraft, domain.BillingReasonTopup, ""
		i.CreatedAt = time.Now().Add(-61 * 24 * time.Hour)
	})
	for _, tc := range []struct {
		name      string
		inv       domain.Invoice
		changedTo *domain.Invoice
		refuse    bool // the claim is refused
		noCard    bool
		key       domain.StripeKeyState // the stored Stripe key; "" wires no check
		pageLive  bool                  // the customer may be paying on the hosted page
		wantCode  string
	}{
		{name: "voided", inv: voided, wantCode: "not_payable"},
		{name: "written off", inv: with(func(i *domain.Invoice) { i.Status = domain.InvoiceUncollectible }), wantCode: "not_payable"},
		{name: "paid", inv: paid, wantCode: "invoice_already_paid"},
		{name: "no card", inv: openInvoice(), noCard: true, wantCode: "no_payment_method"},
		// No card can be added without a key, so that blocker is named first.
		{name: "no card, no Stripe key", inv: openInvoice(), noCard: true, key: domain.StripeKeyNone, wantCode: errs.CodeStripeNotConnected},
		{name: "no card, a key Stripe refused", inv: openInvoice(), noCard: true, key: domain.StripeKeyRefused, wantCode: "no_payment_method"},
		{name: "a usage invoice, card on file", inv: with(func(i *domain.Invoice) { i.BillingReason = domain.BillingReasonSubscriptionCycle }), wantCode: domain.PaidFromCreditCode},
		{name: "claim refused, invoice unchanged", inv: openInvoice(), refuse: true, wantCode: "payment_in_progress"},
		{name: "claim refused, now paid", inv: openInvoice(), refuse: true, changedTo: &paid, wantCode: "invoice_already_paid"},
		{name: "claim refused, now voided", inv: openInvoice(), refuse: true, changedTo: &voided, wantCode: "not_payable"},
		{name: "claim refused, now unknown", inv: openInvoice(), refuse: true, changedTo: &unknown, wantCode: "payment_in_flight"},
		{name: "claim refused, now nothing due", inv: openInvoice(), refuse: true, changedTo: &nothingDue, wantCode: "no_amount_due"},
		{name: "nothing due, voided before the settle", inv: nothingDue, changedTo: &voided, wantCode: "not_payable"},
		{name: "nothing due, payment in flight", inv: with(func(i *domain.Invoice) { i.AmountDueCents, i.PaymentStatus = 0, domain.PaymentUnknown }), wantCode: "payment_in_flight"},
		{name: "a top-up past its pay window, which the claim refuses", inv: tooOld, refuse: true, wantCode: domain.TopupTooOldCode},
		{name: "a top-up past its pay window, paid on its page meanwhile", inv: tooOld, refuse: true, pageLive: true, wantCode: "payment_in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := newMemStore()
			inv, err := mem.Create(context.Background(), "t1", tc.inv)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.inv.CreatedAt.IsZero() { // a top-up's age; Create stamps now
				inv.CreatedAt = tc.inv.CreatedAt
				mem.invoices[inv.ID] = inv
			}
			setup := readyCard
			if tc.noCard {
				setup = domain.CustomerPaymentSetup{SetupStatus: domain.PaymentSetupMissing}
			}
			store := &answersStore{memStore: mem, refuseClaim: tc.refuse, changedTo: tc.changedTo}
			charger := &fakeCharger{}
			svc := testparts.Fill(NewService(store, nil, newMemNumberer()))
			if tc.pageLive {
				svc.SetPaymentPageReader(&countingPages{live: map[string]bool{inv.ID: true}})
			}
			svc.SetStripeChecker(&countingStripe{state: tc.key}) // "" answers connected
			h := testparts.Fill(&Handler{svc: svc, charger: charger, paymentSetups: &fakePaymentSetups{setup: setup}})
			rr := collectOnce(t, h, inv.ID)
			if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), `"code":"`+tc.wantCode+`"`) {
				t.Errorf("%d %s, want 409 %s", rr.Code, rr.Body.String(), tc.wantCode)
			}
			if charger.called {
				t.Error("the card was charged")
			}
		})
	}
}

// A server fault before the first request to Stripe answers 503
// collect_unavailable, and Collect releases the hold it had taken. A charge
// that stopped before its confirm (domain.ErrChargeNotConfirmed) answers 503
// too. A not-found, a wrong state, and any other charge error keep their own
// answers.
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
		inFlight     bool
		covered      bool // credit covers the whole invoice
		usage        bool // a usage invoice, the one kind credit pays
		wantStatus   int
		wantReleased int // how many times Collect released its hold
	}{
		{name: "the invoice read", store: answersStore{getErr: fault}, wantStatus: 503},
		{name: "the claim", store: answersStore{claimErr: fault}, wantStatus: 503},
		{name: "the hold read after a refused claim", store: answersStore{refuseClaim: true, holdErr: fault}, wantStatus: 503},
		{name: "the invoice read after a refused claim", store: answersStore{refuseClaim: true, reGet: fault}, wantStatus: 503},
		{name: "the credit step", usage: true, creditErr: fault, wantStatus: 503, wantReleased: 1},
		{name: "the invoice read after the claim", store: answersStore{reGet: fault}, wantStatus: 503, wantReleased: 1},
		{name: "the payment setup read", setupErr: fault, wantStatus: 503, wantReleased: 1},
		{name: "the refused-card read", refusalErr: fault, wantStatus: 503, wantReleased: 1},
		{name: "the settle with nothing due", nothingDue: true, store: answersStore{settleErr: fault}, wantStatus: 503},
		{name: "the settle of an invoice credit covered", usage: true, covered: true, store: answersStore{settleErr: fault}, wantStatus: 503, wantReleased: 1},
		{name: "a charge stopped before its confirm", chargeErr: domain.ErrChargeNotConfirmed, wantStatus: 503},
		{name: "a missing invoice", store: answersStore{getErr: errs.ErrNotFound}, wantStatus: 404},
		{name: "a wrong state at the settle", usage: true, covered: true, store: answersStore{settleErr: errs.InvalidState("voided meanwhile")}, wantStatus: 409, wantReleased: 1},
		{name: "the charger refuses the state", chargeErr: errs.InvalidState("voided meanwhile").WithCode("not_payable"), wantStatus: 409},
		{name: "a charge that reached Stripe", chargeErr: fault, wantStatus: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := newMemStore()
			seed := openInvoice()
			if tc.nothingDue {
				seed.AmountDueCents = 0
			}
			if tc.inFlight {
				seed.PaymentStatus = domain.PaymentUnknown
			}
			if tc.usage {
				seed.BillingReason = domain.BillingReasonSubscriptionCycle
			}
			inv, err := mem.Create(context.Background(), "t1", seed)
			if err != nil {
				t.Fatal(err)
			}
			store := tc.store
			store.memStore = mem
			svc := testparts.Fill(NewService(&store, nil, newMemNumberer()))
			svc.SetCreditApplier(failingCredit{tc.creditErr})
			if tc.covered {
				svc.SetCreditApplier(coveringCredit{mem})
			}
			svc.SetCardRefusalReader(failingRefusals{err: tc.refusalErr})
			h := testparts.Fill(&Handler{svc: svc, charger: &fakeCharger{err: tc.chargeErr}, paymentSetups: &fakePaymentSetups{setup: readyCard, err: tc.setupErr}})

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

// CollectFromCredit marks a failed credit apply domain.ErrCreditNotApplied,
// and a failed settle not: the collector leaves the first for its next run
// and counts the second.
func TestCollectFromCredit_MarksOnlyTheApplyError(t *testing.T) {
	fault := errors.New("db blip")
	collect := func(t *testing.T, settleErr error, credit func(*memStore) CreditApplier) error {
		t.Helper()
		mem := newMemStore()
		seed := openInvoice()
		seed.BillingReason = domain.BillingReasonSubscriptionCycle
		inv, err := mem.Create(context.Background(), "t1", seed)
		if err != nil {
			t.Fatal(err)
		}
		svc := testparts.Fill(NewService(&answersStore{memStore: mem, settleErr: settleErr}, nil, newMemNumberer()))
		svc.SetCreditApplier(credit(mem))
		_, err = svc.CollectFromCredit(context.Background(), "t1", inv.ID, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
		return err
	}
	if err := collect(t, nil, func(*memStore) CreditApplier { return failingCredit{fault} }); !errors.Is(err, domain.ErrCreditNotApplied) || !errors.Is(err, fault) {
		t.Errorf("the apply failed: %v; want it marked ErrCreditNotApplied, with its cause", err)
	}
	if err := collect(t, fault, func(m *memStore) CreditApplier { return coveringCredit{m} }); !errors.Is(err, fault) || errors.Is(err, domain.ErrCreditNotApplied) {
		t.Errorf("the settle failed: %v; want its error, not marked ErrCreditNotApplied", err)
	}
}
