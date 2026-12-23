package billing_test

import (
	"context"
	"errors"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/usage"
)

// newRealEngine is the engine most integration tests use: the real Postgres
// stores for subscriptions, usage, pricing, invoices and tenant settings, no
// payment method on file, a charger that fails if reached, and stand-ins for
// the rest (WireTestDefaults).
//
// A test adds what its flow needs with the engine's setters. One that wraps a
// store or wants other fakes calls billing.NewEngine itself. A nil clk means
// the real clock.
func newRealEngine(db *postgres.DB, clk clock.Clock) *billing.Engine {
	subs := subscription.NewPostgresStore(db)
	e := billing.NewEngine(
		&subStoreAdapter{subs}, &usageStoreAdapter{usage.NewPostgresStore(db)},
		&pricingStoreAdapter{store: pricing.NewPostgresStore(db)}, &invoiceStoreAdapter{invoice.NewPostgresStore(db)},
		nil, tenant.NewSettingsStore(db), testPaymentSetupsNoPM{}, testChargerSentinel{}, clk,
	)
	e.SetCoverageReader(subs)
	e.WireTestDefaults()
	return e
}

// newSubService is the subscription service over store as wire.go builds it:
// e bills its cancels, and the other readers and the audit log are on db.
func newSubService(db *postgres.DB, store *subscription.PostgresStore, clk clock.Clock, e *billing.Engine) *subscription.Service {
	customers := customer.NewPostgresStore(db)
	svc := subscription.NewService(store, clk)
	svc.SetBiller(e)
	svc.SetDueBiller(e)
	svc.SetSettingsReader(tenant.NewSettingsStore(db))
	svc.SetCustomerReader(customers)
	svc.SetProfileReader(customers)
	svc.SetPlanReader(pricing.NewPostgresStore(db))
	svc.SetAuditLogger(audit.NewLogger(db))
	return svc
}

// Collect-pipeline collaborators for integration engines. REQUIRED post-#442
// (the charger/paymentSetups nil guards are deleted): every engine whose
// flow can reach the collector (CollectInvoice) wires these. The defaults
// steer flows into the no-PM arm — queue for the sweep + the invoice email —
// which only writes auto_charge_pending on the test's own tenant.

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

// testInvoiceEmailer records the invoice emails the collector sends when no
// card can pay.
type testInvoiceEmailer struct{ got []string }

func (m *testInvoiceEmailer) EmailInvoice(_ context.Context, _, invoiceID string) (domain.NotifyOutcome, error) {
	m.got = append(m.got, invoiceID)
	return domain.NotifySent, nil
}
