package billing_test

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// meteredFixture is a tenant with one metered subscription in the middle of
// its period, billed by a real-store engine. The engine's stores sit behind
// failableSubAdapter and failableInvoiceAdapter, so a test can make a write
// fail or commit a competing writer between a closer's read and its write.
type meteredFixture struct {
	db         *postgres.DB
	tenantID   string
	subStore   *subscription.PostgresStore
	subSvc     *subscription.Service
	usageSvc   *usage.Service
	invStore   *invoice.PostgresStore
	settings   *tenant.SettingsStore
	pricingSvc *pricing.Service
	subAdapter *failableSubAdapter
	invAdapter *failableInvoiceAdapter
	engine     *billing.Engine

	// Seed-by-default test data
	customerID string
	planID     string
	subID      string
	itemID     string
	meterID    string
	priceID    string
	cycleStart time.Time
	cycleEnd   time.Time
}

// newMeteredFixture sets up a tenant with a single-meter plan priced by
// one catch-all price (1 cent / call, no base fee) and an active sub mid-cycle.
func newMeteredFixture(t *testing.T, name string) *meteredFixture {
	t.Helper()
	db := testutil.SetupTestDB(t)
	tenantID := testutil.CreateTestTenant(t, db, name)

	customerStore := customer.NewPostgresStore(db)
	customerSvc := customer.NewService(customerStore)
	pricingStore := pricing.NewPostgresStore(db)
	pricingSvc := pricing.NewService(pricingStore)
	subStore := subscription.NewPostgresStore(db)
	subSvc := subscription.NewService(subStore, nil)
	usageStore := usage.NewPostgresStore(db)
	usageSvc := usage.NewService(usageStore)
	invoiceStore := invoice.NewPostgresStore(db)
	settingsStore := tenant.NewSettingsStore(db)

	subAdapter := &failableSubAdapter{subStoreAdapter: &subStoreAdapter{subStore}}
	invAdapter := &failableInvoiceAdapter{invoiceStoreAdapter: &invoiceStoreAdapter{invoiceStore}}
	engine := billing.NewEngine(
		subAdapter,
		&usageStoreAdapter{usageStore},
		&pricingStoreAdapter{pricingStore},
		invAdapter,
		nil, settingsStore, testPaymentSetupsNoPM{}, testChargerSentinel{}, nil,
	)
	engine.SetIntervalReader(subStore)
	// Production wires a tax resolver; engine fails loudly without
	// one (no silent zero-tax fallback). NoneProvider is the
	// minimal wiring for tests that don't exercise tax behavior.
	engine.SetTaxProviderResolver(tax.NewResolver(nil))
	engine.SetNoPaymentMethodNotifier(&testNoPMNotifier{})
	engine.SetDunningStarter(testDunningStarter{})
	engine.SetStripeReadiness(testStripeConnected{})
	engine.SetInvoiceEmailer(&testInvoiceEmailer{})

	ctx := postgres.WithLivemode(context.Background(), false)

	cust, err := customerSvc.Create(ctx, tenantID, customer.CreateInput{
		ExternalID:  "cus_metered",
		DisplayName: "Metered Customer",
		Email:       "metered@example.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	meter, err := pricingSvc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{
		EventName: "calls", Name: "Calls", Unit: "calls", Aggregation: "sum",
	})
	if err != nil {
		t.Fatalf("create meter: %v", err)
	}

	// One catch-all price, 1c a call. The plan is new, so the price is in
	// force from the beginning of time (ADR-130 §5).
	plan, prices, err := pricingSvc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{
		Code: "pln_metered", Name: "Metered Plan",
		Currency: "USD", BillingInterval: domain.BillingMonthly,
		Prices: []pricing.PriceInput{{MeterID: meter.ID, PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(1)}}},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	cycleStart := time.Now().UTC().Truncate(time.Hour).Add(-72 * time.Hour)
	cycleEnd := cycleStart.Add(30 * 24 * time.Hour)

	f := &meteredFixture{
		db:         db,
		tenantID:   tenantID,
		subStore:   subStore,
		subSvc:     subSvc,
		usageSvc:   usageSvc,
		invStore:   invoiceStore,
		settings:   settingsStore,
		pricingSvc: pricingSvc,
		subAdapter: subAdapter,
		invAdapter: invAdapter,
		engine:     engine,
		customerID: cust.ID,
		planID:     plan.ID,
		meterID:    meter.ID,
		priceID:    prices[0].ID,
		cycleStart: cycleStart,
		cycleEnd:   cycleEnd,
	}
	f.subID, f.itemID = f.insertSubscription(t, ctx, cust.ID, "code-metered")
	return f
}

// insertSubscription inserts an active subscription on the fixture's plan for
// customerID, mid-cycle, and returns its id and its item's id.
func (f *meteredFixture) insertSubscription(t *testing.T, ctx context.Context, customerID, code string) (subID, itemID string) {
	t.Helper()
	subID, itemID = postgres.NewID("hc_sub"), postgres.NewID("hc_si")
	tx, err := f.db.BeginTx(ctx, postgres.TxTenant, f.tenantID)
	if err != nil {
		t.Fatalf("begin sub tx: %v", err)
	}
	defer postgres.Rollback(tx)

	now := time.Now().UTC()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO subscriptions (
			id, tenant_id, code, display_name, customer_id, status, billing_time,
			started_at, current_billing_period_start, current_billing_period_end, next_billing_at,
			created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, 'active', 'anniversary', $6, $6, $7, $7, $8, $8)
	`, subID, f.tenantID, code, "Metered Sub", customerID, f.cycleStart, f.cycleEnd, now)
	if err != nil {
		t.Fatalf("insert sub: %v", err)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO subscription_items (id, tenant_id, subscription_id, plan_id, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, $4, '{}'::jsonb, $5, $5)
	`, itemID, f.tenantID, subID, f.planID, now)
	if err != nil {
		t.Fatalf("insert sub item: %v", err)
	}
	// Raw-SQL fixture bypasses the ADR-101 interval writer — mirror it:
	// the item's billable lifetime opens at the cycle start.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO billing_intervals (tenant_id, subscription_id, subscription_item_id, plan_id, starts_at, source)
		VALUES ($1, $2, $3, $4, $5, 'create')
	`, f.tenantID, subID, itemID, f.planID, f.cycleStart)
	if err != nil {
		t.Fatalf("insert billing interval: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit sub: %v", err)
	}
	return subID, itemID
}

// ingestUsage seeds N events spread evenly over the first 60 minutes of the
// cycle. cycleStart is 72h ago so all events are in the past relative to
// wall-clock now. Each event has the supplied quantity, so
// ingestUsage(t, ctx, 100, 10) produces 100 events × qty 10 = 1000
// total quantity, billed at 1c/call = 1000c subtotal.
func (f *meteredFixture) ingestUsage(t *testing.T, ctx context.Context, count int, qty int64) {
	t.Helper()
	f.ingestUsageFor(t, ctx, f.customerID, count, qty)
}

// ingestUsageFor is ingestUsage for another customer of the tenant.
func (f *meteredFixture) ingestUsageFor(t *testing.T, ctx context.Context, customerID string, count int, qty int64) {
	t.Helper()
	for i := 0; i < count; i++ {
		ts := f.cycleStart.Add(time.Duration(i) * time.Minute)
		if _, err := f.usageSvc.Ingest(ctx, f.tenantID, usage.IngestInput{
			CustomerID: customerID,
			MeterID:    f.meterID,
			Quantity:   decimal.NewFromInt(qty),
			Timestamp:  &ts,
		}); err != nil {
			t.Fatalf("ingest %d: %v", i, err)
		}
	}
}

func (f *meteredFixture) listInvoices(t *testing.T, ctx context.Context) []domain.Invoice {
	t.Helper()
	invoices, _, err := f.invStore.List(ctx, invoice.ListFilter{TenantID: f.tenantID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	return invoices
}

// createPreview asks POST /v1/invoices/create_preview's service for the
// subscription's next invoice, the estimate the dashboard shows.
func (f *meteredFixture) createPreview(t *testing.T, ctx context.Context, customerID, subID string) billing.PreviewResult {
	t.Helper()
	svc := billing.NewPreviewService(f.engine, customer.NewPostgresStore(f.db), f.subStore)
	preview, err := svc.CreatePreview(ctx, f.tenantID, billing.CreatePreviewRequest{CustomerID: customerID, SubscriptionID: subID})
	if err != nil {
		t.Fatalf("create preview: %v", err)
	}
	return preview
}

// failableSubAdapter wraps subStoreAdapter with (a) an injectable
// ClosePeriodTx failure — the closer's CAS — and (b) a hook that runs INSIDE
// WithTenantTx before the engine's tx is opened: the concurrent-resolver seam
// (playbook test 3) the ADR-115 collision tests use to commit a competing
// period writer between the engine's read and its write.
type failableSubAdapter struct {
	*subStoreAdapter
	closePeriodTxErr error
	beforeTx         func()
	// afterTx runs as each transaction returns, committed or not: the seam
	// where a crash or a cancelled request lands right after the commit.
	afterTx func()
	// afterApply runs as ApplyDuePendingItemPlansAtomic returns: the same
	// seam for the scheduled plan changes a close applies in a transaction
	// of their own.
	afterApply func()
	// moved counts ClosePeriodTx calls that lost the ADR-115 CAS.
	moved atomic.Int32
}

func (a *failableSubAdapter) ApplyDuePendingItemPlansAtomic(ctx context.Context, tenantID, id string, now, appliedAt time.Time) (subscription.AppliedPlanChanges, error) {
	applied, err := a.subStoreAdapter.ApplyDuePendingItemPlansAtomic(ctx, tenantID, id, now, appliedAt)
	if a.afterApply != nil {
		a.afterApply()
	}
	return applied, err
}

func (a *failableSubAdapter) WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error {
	if a.beforeTx != nil {
		a.beforeTx()
	}
	err := a.subStoreAdapter.WithTenantTx(ctx, tenantID, fn)
	if a.afterTx != nil {
		a.afterTx()
	}
	return err
}

func (a *failableSubAdapter) ClosePeriodTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected subscription.PeriodSnapshot, start, end, next time.Time) error {
	if a.closePeriodTxErr != nil {
		return a.closePeriodTxErr
	}
	err := a.subStoreAdapter.ClosePeriodTx(ctx, tx, tenantID, id, expected, start, end, next)
	if errors.Is(err, subscription.ErrWatermarkMoved) {
		a.moved.Add(1)
	}
	return err
}

// failableInvoiceAdapter wraps invoiceStoreAdapter with an injectable
// CreateInvoiceWithLineItemsTx failure — the INSERT side of the closer tx,
// after the period CAS has already run (the crash window ADR-066 closed and
// ADR-115 keeps closed: the re-anchor must not survive a failed insert).
type failableInvoiceAdapter struct {
	*invoiceStoreAdapter
	createTxErr error
	// alreadyExists counts inserts that hit an invoice unique index (a sibling
	// threshold fire's slot; no racing closer reaches it: it misses its CAS).
	alreadyExists atomic.Int32
	// createTxCalls counts every insert attempt, failed or not.
	createTxCalls atomic.Int32
	// afterWatermark and afterWatermarkTx run after each threshold
	// watermark read (its own connection, or the caller's tx) returns: the
	// seam where a competing void commits between a closer's read and its
	// commit.
	afterWatermark   func()
	afterWatermarkTx func()
}

func (a *failableInvoiceAdapter) GetLatestThresholdInvoiceForCycle(ctx context.Context, tenantID, subscriptionID string, periodStart, periodEnd time.Time) (domain.Invoice, error) {
	inv, err := a.invoiceStoreAdapter.GetLatestThresholdInvoiceForCycle(ctx, tenantID, subscriptionID, periodStart, periodEnd)
	if a.afterWatermark != nil {
		a.afterWatermark()
	}
	return inv, err
}

func (a *failableInvoiceAdapter) GetLatestThresholdInvoiceForCycleTx(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID string, periodStart, periodEnd time.Time) (domain.Invoice, error) {
	inv, err := a.invoiceStoreAdapter.GetLatestThresholdInvoiceForCycleTx(ctx, tx, tenantID, subscriptionID, periodStart, periodEnd)
	if a.afterWatermarkTx != nil {
		a.afterWatermarkTx()
	}
	return inv, err
}

func (a *failableInvoiceAdapter) CreateInvoiceWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	a.createTxCalls.Add(1)
	if a.createTxErr != nil {
		return domain.Invoice{}, a.createTxErr
	}
	out, err := a.invoiceStoreAdapter.CreateInvoiceWithLineItemsTx(ctx, tx, tenantID, inv, items)
	if errors.Is(err, errs.ErrAlreadyExists) {
		a.alreadyExists.Add(1)
	}
	return out, err
}
