package invoice_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/api/middleware"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

var errLostAnswer = errors.New("connection reset by peer")

// failOnce returns errLostAnswer the first time, and nil after.
type failOnce struct{ failed bool }

func (f *failOnce) err() error {
	if f.failed {
		return nil
	}
	f.failed = true
	return errLostAnswer
}

// setupFailsOnce fails its first read of the customer's card.
type setupFailsOnce struct {
	readyPaymentSetup
	once failOnce
}

func (s *setupFailsOnce) GetPaymentSetup(ctx context.Context, tenantID, customerID string) (domain.CustomerPaymentSetup, error) {
	if err := s.once.err(); err != nil {
		return domain.CustomerPaymentSetup{}, err
	}
	return s.readyPaymentSetup.GetPaymentSetup(ctx, tenantID, customerID)
}

// creditLosesItsAnswer applies the credit, then reports an error the first
// time, as a connection lost during COMMIT does.
type creditLosesItsAnswer struct {
	*credit.Service
	once failOnce
}

func (c *creditLosesItsAnswer) ApplyToInvoiceAt(ctx context.Context, tenantID, customerID, invoiceID string, amount int64, at time.Time, number ...string) (int64, error) {
	n, err := c.Service.ApplyToInvoiceAt(ctx, tenantID, customerID, invoiceID, amount, at, number...)
	if err != nil {
		return n, err
	}
	return n, c.once.err()
}

// claimLosesItsAnswer takes the charge hold, then reports an error the first
// time.
type claimLosesItsAnswer struct {
	*invoice.PostgresStore
	once failOnce
}

func (s *claimLosesItsAnswer) ClaimChargeForManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	hold, err := s.PostgresStore.ClaimChargeForManualCollect(ctx, tenantID, id)
	if err != nil {
		return hold, err
	}
	if err := s.once.err(); err != nil {
		return domain.ChargeHold{}, err
	}
	return hold, nil
}

// chargedCents is a charger that keeps the amount of each charge.
type chargedCents struct{ amounts []int64 }

func (c *chargedCents) ChargeInvoiceNow(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.amounts = append(c.amounts, inv.AmountDueCents)
	return inv, nil
}

// After Collect's 503 the same Idempotency-Key runs again, and the second run
// does nothing twice. The invoice is 5000c and the customer has 2000c of
// credit, so a whole run applies 2000c and charges 3000c.
//
//   - The card read fails after the credit was applied: the resend applies no
//     more credit and charges 3000c once.
//   - The credit is applied but its answer is lost: the same.
//   - The claim is taken but its answer is lost: the hold it left refuses the
//     resend with 409 payment_in_flight, and no card is charged.
func TestCollect_Unavailable_TheSameKeyRunsAgainAndDoesNothingTwice(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, tc := range []struct {
		name       string
		store      func(*invoice.PostgresStore) invoice.Store
		setups     invoice.PaymentSetupGetter
		loseCredit bool
		wantResend int
		wantCents  []int64
		wantUsage  int
	}{
		{name: "card read fails", setups: &setupFailsOnce{}, wantResend: 200, wantCents: []int64{3000}, wantUsage: 1},
		{name: "credit loses its answer", setups: readyPaymentSetup{}, loseCredit: true, wantResend: 200, wantCents: []int64{3000}, wantUsage: 1},
		{name: "claim loses its answer", setups: readyPaymentSetup{}, wantResend: 409,
			store: func(pg *invoice.PostgresStore) invoice.Store { return &claimLosesItsAnswer{PostgresStore: pg} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeadlockInvoiceRig(t, db, "Collect Unavailable "+tc.name)
			credits := credit.NewService(credit.NewPostgresStore(db))
			if _, err := credits.Grant(r.ctx, r.tenantID, credit.GrantInput{
				CustomerID: r.inv.CustomerID, Currency: "USD", AmountCents: 2000, Description: "covers part of the invoice",
			}); err != nil {
				t.Fatalf("grant credit: %v", err)
			}
			var store invoice.Store = r.store
			if tc.store != nil {
				store = tc.store(r.store.PostgresStore)
			}
			svc := invoice.NewService(store, nil, tenant.NewSettingsStore(db))
			svc.SetCreditApplier(credits)
			if tc.loseCredit {
				svc.SetCreditApplier(&creditLosesItsAnswer{Service: credits})
			}
			charger := &chargedCents{}
			h := invoice.NewHandler(svc, nil, nil, invoice.HandlerDeps{Charger: charger, PaymentSetups: tc.setups})
			r.srv = requesttest.Root(middleware.Idempotency(db, nil)(h.Routes()))

			first := r.post("collect", "idem-unavailable", "")
			if first.Code != http.StatusServiceUnavailable || !strings.Contains(first.Body.String(), "collect_unavailable") {
				t.Fatalf("first: %d %s, want 503 collect_unavailable", first.Code, first.Body.String())
			}
			if len(charger.amounts) != 0 {
				t.Fatalf("the first run charged %v", charger.amounts)
			}

			resend := r.post("collect", "idem-unavailable", "")
			if resend.Code != tc.wantResend || resend.Header().Get("Idempotent-Replayed") != "" {
				t.Fatalf("resend: %d (replayed %q) %s, want %d from the handler", resend.Code, resend.Header().Get("Idempotent-Replayed"), resend.Body.String(), tc.wantResend)
			}
			if tc.wantResend == http.StatusConflict && !strings.Contains(resend.Body.String(), "payment_in_flight") {
				t.Errorf("resend: %s, want payment_in_flight", resend.Body.String())
			}
			if len(charger.amounts) != len(tc.wantCents) || (len(tc.wantCents) == 1 && charger.amounts[0] != tc.wantCents[0]) {
				t.Errorf("charged %v, want %v", charger.amounts, tc.wantCents)
			}
			if n := r.usageEntries(); n != tc.wantUsage {
				t.Errorf("%d credit usage entries, want %d", n, tc.wantUsage)
			}
		})
	}
}
