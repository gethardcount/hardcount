package invoice_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/api/middleware"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request/requesttest"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// noCardSetup answers that the customer has saved no card.
type noCardSetup struct{}

func (noCardSetup) GetPaymentSetup(_ context.Context, _, customerID string) (domain.CustomerPaymentSetup, error) {
	return domain.CustomerPaymentSetup{CustomerID: customerID}, nil
}

// Collect on an invoice the operator makes, for a customer whose credit would
// cover it. Credit pays only a usage invoice (ADR-088's 2026-12-09
// amendment), so the card is charged the whole amount, or, with no card, the
// answer is 409 no_payment_method. Either way the credit is left alone.
//
// Mutation: in Collect, send every invoice to collectFromCredit.
func TestCollect_AnInvoiceYouMakeIsPaidInMoney(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, tc := range []struct {
		name      string
		setups    invoice.PaymentSetupGetter
		wantCode  int
		wantCents []int64
	}{
		{"a card on file", readyPaymentSetup{}, http.StatusOK, []int64{5000}},
		{"no card", noCardSetup{}, http.StatusConflict, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeadlockInvoiceRig(t, db, "Paid In Money "+tc.name)
			credits := credit.NewService(credit.NewPostgresStore(db))
			if _, err := credits.Grant(r.ctx, r.tenantID, credit.GrantInput{
				CustomerID: r.inv.CustomerID, Currency: "USD", AmountCents: 5000, Description: "would cover the invoice",
			}); err != nil {
				t.Fatalf("grant credit: %v", err)
			}
			svc := testparts.Fill(invoice.NewService(r.store, nil, tenant.NewSettingsStore(db)))
			svc.SetStripeReadiness(stripeConnected{})
			svc.SetCreditApplier(credits)
			charger := &chargedCents{}
			h := testparts.Fill(invoice.NewHandler(svc, nil, nil, invoice.HandlerDeps{Charger: charger, PaymentSetups: tc.setups}))
			r.srv = requesttest.Root(middleware.Idempotency(db, nil)(h.Routes()))

			res := r.post("collect", "idem-paid-in-money", "")
			if res.Code != tc.wantCode || (tc.wantCode == http.StatusConflict && !strings.Contains(res.Body.String(), "no_payment_method")) {
				t.Fatalf("collect: %d %s, want %d", res.Code, res.Body.String(), tc.wantCode)
			}
			if !slices.Equal(charger.amounts, tc.wantCents) {
				t.Errorf("charged %v, want %v", charger.amounts, tc.wantCents)
			}
			if n := r.usageEntries(); n != 0 {
				t.Errorf("%d credit usage entries, want 0: the credit is left alone", n)
			}
		})
	}
}

// amountFallsAtTheClaim lowers the invoice's amount due to 4000c just before
// Collect's claim, as a writer that commits between Collect's first read and
// its claim would.
type amountFallsAtTheClaim struct {
	*invoice.PostgresStore
	db *postgres.DB
}

func (s *amountFallsAtTheClaim) ClaimManualCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.ChargeHold{}, err
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `UPDATE invoices SET amount_due_cents = 4000 WHERE id = $1`, id); err != nil {
		return domain.ChargeHold{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ChargeHold{}, err
	}
	return s.PostgresStore.ClaimManualCollect(ctx, tenantID, id)
}

// Collect charges the card the amount due as it is once the charge hold is
// taken, not as its read before the claim saw it: the charger takes the
// amount from the invoice it is given.
//
// Mutation: drop the read after the claim in Collect.
func TestCollect_ChargesTheAmountDueAfterTheClaim(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newDeadlockInvoiceRig(t, db, "Amount After Claim")
	svc := testparts.Fill(invoice.NewService(&amountFallsAtTheClaim{PostgresStore: r.store.PostgresStore, db: db}, nil, tenant.NewSettingsStore(db)))
	charger := &chargedCents{}
	h := testparts.Fill(invoice.NewHandler(svc, nil, nil, invoice.HandlerDeps{Charger: charger, PaymentSetups: readyPaymentSetup{}}))
	r.srv = requesttest.Root(middleware.Idempotency(db, nil)(h.Routes()))

	if res := r.post("collect", "idem-amount-after-claim", ""); res.Code != http.StatusOK {
		t.Fatalf("collect: %d %s, want 200", res.Code, res.Body.String())
	}
	if !slices.Equal(charger.amounts, []int64{4000}) {
		t.Errorf("charged %v, want [4000]: the amount due after the claim", charger.amounts)
	}
}
