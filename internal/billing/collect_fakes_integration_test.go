package billing_test

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/usage"
)

// newRealEngine is the engine most integration tests use: the real Postgres
// stores for subscriptions, usage, pricing, invoices and tenant settings, no
// credit applier, and the defaults every such engine needs:
//   - the subscription store as interval reader (the only segment source);
//   - the no-tax resolver (the engine fails without one, as production always
//     wires one);
//   - the collect fakes below: no payment method on file, a charger that
//     fails if reached, a recording no-PM notifier, a no-op dunning starter.
//
// A test adds what its flow needs with the engine's setters. One that wraps a
// store or wants other fakes calls billing.NewEngine itself. A nil clk means
// the real clock.
func newRealEngine(db *postgres.DB, clk clock.Clock) *billing.Engine {
	subs := subscription.NewPostgresStore(db)
	e := billing.NewEngine(
		&subStoreAdapter{subs}, &usageStoreAdapter{usage.NewPostgresStore(db)},
		&pricingStoreAdapter{pricing.NewPostgresStore(db)}, &invoiceStoreAdapter{invoice.NewPostgresStore(db)},
		nil, tenant.NewSettingsStore(db), testPaymentSetupsNoPM{}, testChargerSentinel{}, clk,
	)
	e.SetIntervalReader(subs)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetNoPaymentMethodNotifier(&testNoPMNotifier{})
	e.SetDunningStarter(testDunningStarter{})
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	return e
}

// Collect-pipeline collaborators for integration engines. REQUIRED post-#442
// (the charger/paymentSetups/noPMNotifier nil guards are deleted): every
// engine whose flow can reach the collector (CollectInvoice) wires these. The defaults
// steer flows into the no-PM arm — queue for the sweep + notify — which only
// writes auto_charge_pending on the test's own tenant.

// testPaymentSetupsNoPM reports "no payment method on file" for everyone.
type testPaymentSetupsNoPM struct{}

func (testPaymentSetupsNoPM) ResolveForCharge(_ context.Context, _, _ string) (string, string, error) {
	return "", "", nil
}

// testChargerSentinel errors loudly if a flow somehow reaches a charge —
// integration fixtures that want charging wire their own charger.
type testChargerSentinel struct{}

func (testChargerSentinel) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	return inv, errors.New("testChargerSentinel: flow reached ChargeInvoice without a real charger fake")
}

// testDunningResolver satisfies the required DunningResolver for engines
// whose flows can settle an invoice (credit-cover settles resolve dunning).
type testDunningResolver struct{ resolved []string }

func (d *testDunningResolver) ResolveByInvoice(_ context.Context, _, invoiceID string, _ domain.DunningResolution) error {
	d.resolved = append(d.resolved, invoiceID)
	return nil
}

// testNoPMNotifier records sends (queue+notify arm).
type testNoPMNotifier struct{ got []domain.Invoice }

func (n *testNoPMNotifier) NotifyNoPaymentMethod(_ context.Context, _ string, inv domain.Invoice, trigger string) (domain.NotifyOutcome, error) {
	n.got = append(n.got, inv)
	return domain.NotifySent, nil
}

// testStripeConnected reports Stripe connected, so a card-less invoice takes
// the setup-link arm as it did before ADR-060's 2026-10-30 amendment.
type testStripeConnected struct{}

func (testStripeConnected) HasFor(context.Context, string, bool) (bool, error) { return true, nil }

// testInvoiceEmailer records the invoice emails the collector sends when
// Stripe is not connected.
type testInvoiceEmailer struct{ got []string }

func (m *testInvoiceEmailer) EmailInvoice(_ context.Context, _, invoiceID string) (domain.NotifyOutcome, error) {
	m.got = append(m.got, invoiceID)
	return domain.NotifySent, nil
}

// testDunningStarter is a no-op starter for integration engines whose flow can
// reach the collector's no-card arm (it starts no-payment dunning there).
// Tests that assert on dunning wire their own.
type testDunningStarter struct{}

func (testDunningStarter) StartDunning(context.Context, string, string, string, domain.DunningStartCause) error {
	return nil
}

// cnGrantAdapter bridges credit.Service → creditnote.CreditGranter so a
// credit note's Issue() grants to the customer's balance (mirrors the
// production creditGrantAdapter in internal/api/adapters.go).
type cnGrantAdapter struct{ svc *credit.Service }

func (a *cnGrantAdapter) GrantForCreditNoteTx(ctx context.Context, tx *sql.Tx, tenantID, creditNoteID string, in creditnote.CreditGrantInput) error {
	_, err := a.svc.GrantForCreditNoteTx(ctx, tx, tenantID, creditNoteID, credit.CreditNoteReturnInput{
		Currency:   in.Currency,
		CustomerID: in.CustomerID, AmountCents: in.AmountCents, Description: in.Description, InvoiceID: in.InvoiceID,
		InvoicePaid: in.InvoicePaid, InvoiceTotalCents: in.InvoiceTotalCents,
	})
	return err
}

func (a *cnGrantAdapter) LockTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (creditnote.TopupGrant, int64, bool, error) {
	g, spendable, found, err := a.svc.LockTopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	return creditnote.TopupGrant(g), spendable, found, err
}

func (a *cnGrantAdapter) TopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (creditnote.TopupGrant, int64, bool, error) {
	g, spendable, found, err := a.svc.TopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	return creditnote.TopupGrant(g), spendable, found, err
}
func (a *cnGrantAdapter) RetireForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID, cnID, cnNumber string, slice, refundedGross, grossPaid int64, lostDispute bool) (int64, error) {
	res, err := a.svc.RetireForTopupNoteTx(ctx, tx, tenantID, invoiceID, cnID, cnNumber, slice, refundedGross, grossPaid, lostDispute)
	if err != nil {
		return 0, err
	}
	return res.RemainingAfterCents, nil
}
