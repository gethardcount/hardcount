package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/gate"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// liveFixture is the metered fixture with the credit ledger wired into the
// engine (so a close really draws credit) and the public cost
// dashboard assembled over the same stores. Every test reads the live figure
// through estimated(), which asserts the public dashboard and the engine's
// own read return the same number.
type liveFixture struct {
	*meteredFixture
	ctx       context.Context
	creditSvc *credit.Service
	dashboard *usage.CostDashboardAssembler
	token     string
}

// noPurchases offers nothing: these tests read the dashboard's credit, not
// what the customer can buy.
type noPurchases struct{}

func (noPurchases) PurchaseOffer(context.Context, string, string) (*usage.CostDashboardPurchase, error) {
	return nil, nil
}

// liveTestCredits adapts the credit service to the dashboard's credit reader,
// as internal/api does in production.
type liveTestCredits struct{ svc *credit.Service }

func (a liveTestCredits) CreditSummary(ctx context.Context, tenantID, customerID string) ([]usage.CostDashboardCredits, error) {
	balances, err := a.svc.GetBalance(ctx, tenantID, customerID)
	if err != nil {
		return nil, err
	}
	out := make([]usage.CostDashboardCredits, 0, len(balances))
	for _, b := range balances {
		out = append(out, usage.CostDashboardCredits{Currency: b.Currency, BalanceCents: b.BalanceCents})
	}
	return out, nil
}

func newLiveFixture(t *testing.T, name string, grantCents int64) *liveFixture {
	t.Helper()
	f := newMeteredFixture(t, name)
	ctx := postgres.WithLivemode(context.Background(), false)
	lf := wireLive(t, f, ctx)
	if grantCents > 0 {
		lf.grant(t, grantCents)
	}
	return lf
}

// wireLive replaces the fixture's engine with one that applies credit.
func wireLive(t *testing.T, f *meteredFixture, ctx context.Context) *liveFixture {
	t.Helper()
	customerStore := customer.NewPostgresStore(f.db)
	creditSvc := credit.NewService(credit.NewPostgresStore(f.db))

	engine := billing.NewEngine(
		f.subAdapter,
		&usageStoreAdapter{usage.NewPostgresStore(f.db)},
		&pricingStoreAdapter{store: pricing.NewPostgresStore(f.db)},
		f.invAdapter,
		creditSvc, f.settings, testPaymentSetupsNoPM{}, testChargerSentinel{}, nil,
	)
	engine.SetIntervalReader(f.subStore)
	engine.SetTaxProviderResolver(tax.NewResolver(nil))
	engine.SetStripeReadiness(testStripeConnected{})
	engine.SetInvoiceEmailer(&testInvoiceEmailer{})
	engine.SetLiveBalanceReaders(creditSvc, f.subStore)
	f.engine = engine

	token := customer.NewCostDashboardToken()
	if err := customerStore.SetCostDashboardToken(ctx, f.tenantID, f.customerID, token); err != nil {
		t.Fatalf("set dashboard token: %v", err)
	}
	usageView := usage.NewCustomerUsageService(f.usageSvc, customerStore, f.subStore, f.pricingSvc)
	usageView.SetRater(engine)
	dashboard := usage.NewCostDashboardAssembler(customerStore, usageView, f.subStore, liveTestCredits{creditSvc})
	dashboard.SetLiveBalanceReader(engine)
	dashboard.SetPurchases(noPurchases{})

	return &liveFixture{meteredFixture: f, ctx: ctx, creditSvc: creditSvc, dashboard: dashboard, token: token}
}

func (lf *liveFixture) grant(t *testing.T, cents int64) {
	t.Helper()
	if _, err := lf.creditSvc.Grant(lf.ctx, lf.tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: lf.customerID, AmountCents: cents, Description: "prepaid",
	}); err != nil {
		t.Fatalf("grant credit: %v", err)
	}
}

// balance is the settled ledger balance.
func (lf *liveFixture) balance(t *testing.T) int64 {
	t.Helper()
	bal, err := testutil.BalanceUSD(lf.creditSvc.GetBalance(lf.ctx, lf.tenantID, lf.customerID))
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	return bal.BalanceCents
}

// liveAll is the engine's read, the one GET /v1/credits/balance/{id}/live
// serves: one entry per currency.
func (lf *liveFixture) liveAll(t *testing.T) domain.CreditLiveBalance {
	t.Helper()
	got, err := lf.engine.LiveCreditBalance(lf.ctx, lf.tenantID, lf.customerID)
	if err != nil {
		t.Fatalf("live credit balance: %v", err)
	}
	return got
}

// live is the USD entry of the engine's read, the fixture's currency (a zero
// entry when there is none).
func (lf *liveFixture) live(t *testing.T) domain.CreditLiveCurrency {
	t.Helper()
	all := lf.liveAll(t)
	if all.ComputedAt.IsZero() {
		t.Error("computed_at is not set")
	}
	for _, b := range all.Balances {
		if b.Currency == "USD" {
			return b
		}
	}
	return domain.CreditLiveCurrency{Currency: "USD"}
}

// dashboardUSD is the USD entry of the public dashboard's credits block.
func dashboardUSD(credits []usage.CostDashboardCredits) usage.CostDashboardCredits {
	for _, c := range credits {
		if c.Currency == "USD" {
			return c
		}
	}
	return usage.CostDashboardCredits{Currency: "USD"}
}

// estimated is the estimated remaining credit. It reads both surfaces and
// fails unless the public dashboard's credits block carries the engine read's
// five numbers and they add up: estimated - past zero = balance - waiting -
// unbilled.
func (lf *liveFixture) estimated(t *testing.T) int64 {
	t.Helper()
	got, err := lf.dashboard.GetByToken(lf.ctx, lf.token)
	if err != nil {
		t.Fatalf("dashboard: %v", err)
	}
	c := dashboardUSD(got.(usage.CostDashboardProjection).Credits)
	live := lf.live(t)
	page := domain.CreditLiveCurrency{Currency: "USD", BalanceCents: c.BalanceCents, WaitingForCreditCents: c.WaitingForCreditCents,
		UnbilledUsageCents: c.UnbilledUsageCents, EstimatedRemainingCents: c.EstimatedRemainingCents, PastZeroCents: c.PastZeroCents}
	if page != live {
		t.Errorf("the two surfaces disagree: dashboard %+v, live read %+v", page, live)
	}
	if live.EstimatedRemainingCents-live.PastZeroCents != live.BalanceCents-live.WaitingForCreditCents-live.UnbilledUsageCents || min(live.EstimatedRemainingCents, live.PastZeroCents) != 0 {
		t.Errorf("live read %+v does not add up", live)
	}
	return c.EstimatedRemainingCents
}

// insertUsage writes one event at an exact instant (ingest stamps and
// validates timestamps; these tests need events at chosen points of a cycle).
func (lf *liveFixture) insertUsage(t *testing.T, meterID string, qty int64, ts time.Time) {
	t.Helper()
	lf.exec(t, `
		INSERT INTO usage_events (id, tenant_id, customer_id, meter_id, quantity, timestamp, livemode)
		VALUES ($1, $2, $3, $4, $5, $6, false)
	`, postgres.NewID("hc_ue"), lf.tenantID, lf.customerID, meterID, qty, ts.UTC().Truncate(time.Microsecond))
}

func (lf *liveFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	tx, err := lf.db.BeginTx(lf.ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin bypass: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(`SET LOCAL app.livemode = 'off'`); err != nil {
		t.Fatalf("set local livemode: %v", err)
	}
	if _, err := tx.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// closeEveryPeriod ends every subscription's period just ahead of now, runs
// the real cycle close, and returns how many invoices it produced. The settled
// balance afterwards is what the engine actually drew, the ground truth the
// live figure is an estimate of.
func (lf *liveFixture) closeEveryPeriod(t *testing.T) int {
	t.Helper()
	lf.endEveryPeriod(t)
	return lf.runCycle(t)
}

func (lf *liveFixture) endEveryPeriod(t *testing.T) {
	t.Helper()
	newEnd := time.Now().UTC().Add(time.Second).Truncate(time.Microsecond)
	lf.exec(t, `UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE tenant_id = $2`, newEnd, lf.tenantID)
	if wait := time.Until(newEnd.Add(500 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
}

func (lf *liveFixture) runCycle(t *testing.T) int {
	t.Helper()
	generated, failures := lf.engine.RunCycleForTenant(lf.ctx, lf.tenantID, 50)
	if len(failures) > 0 {
		t.Fatalf("cycle close failed: %v", failures)
	}
	return generated
}

// Usage is priced with the price version in force when the PERIOD opened, as
// the close prices it, not a version saved after the period opened. A price
// edited mid-period applies from the next period.
func TestLiveBalance_PricesAtThePeriodOpen(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance Period Pin", 10000)
	// Saved now: after the period opened.
	editPrice(t, lf.db, lf.ctx, lf.tenantID, lf.planID, lf.priceID, perUnitShape("50"))
	lf.ingestUsage(t, lf.ctx, 60, 100) // 6,000 calls at the period-open 1c = $60.00

	if got := lf.estimated(t); got != 4000 {
		t.Errorf("estimated remaining = %d, want 4000; 0 prices the usage at the version saved mid-period (6,000 at 50c)", got)
	}
	if n := lf.closeEveryPeriod(t); n != 1 {
		t.Fatalf("cycle close produced %d invoices, want 1", n)
	}
	if got := lf.balance(t); got != 4000 {
		t.Errorf("settled balance after the close = %d, want 4000 (what the estimate said)", got)
	}
}

// A plan change an earlier release made in the middle of a period. The close
// bills each meter for the time its plan was on the subscription
// (billing_intervals), so usage on the outgoing plan's meter before the
// change is still owed after it.
func TestLiveBalance_PlanChangeMidPeriod_OutgoingMeterStillCounted(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance Plan Change", 10000)

	tok, err := lf.pricingSvc.CreateMeter(lf.ctx, lf.tenantID, pricing.CreateMeterInput{
		EventName: "tok", Name: "Tok", Unit: "tok",
	})
	if err != nil {
		t.Fatalf("create meter: %v", err)
	}
	planB, _, err := lf.pricingSvc.CreatePlan(lf.ctx, lf.tenantID, pricing.CreatePlanInput{
		Code: "pln_tok", Name: "Tok Plan", Currency: "USD",
		Prices: []pricing.PriceInput{{MeterID: tok.ID, PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(1)}}},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	lf.ingestUsage(t, lf.ctx, 20, 100) // $20.00 of calls on the first plan
	if got := lf.estimated(t); got != 8000 {
		t.Fatalf("estimated remaining before the change = %d, want 8000", got)
	}
	changedAt := time.Now().UTC()
	testutil.EarlierReleasePlanChange(t, lf.ctx, lf.db, lf.tenantID, lf.subID, changedAt, planB.ID)
	lf.insertUsage(t, tok.ID, 500, changedAt.Add(time.Millisecond))     // $5.00 of tok after the change
	lf.insertUsage(t, tok.ID, 900, lf.cycleStart.Add(time.Hour))        // $9.00 of tok BEFORE the plan carried the meter: not billed
	lf.insertUsage(t, lf.meterID, 700, changedAt.Add(time.Millisecond)) // $7.00 of calls AFTER the plan dropped the meter: not billed

	if got := lf.estimated(t); got != 7500 {
		t.Errorf("estimated remaining after the change = %d, want 7500 ($100 less $20 calls before and $5 tok after); 8600 prices only the new plan's meter over the whole period", got)
	}
	if n := lf.closeEveryPeriod(t); n != 1 {
		t.Fatalf("cycle close produced %d invoices, want 1", n)
	}
	if got := lf.balance(t); got != 7500 {
		t.Errorf("settled balance after the close = %d, want 7500 (what the estimate said)", got)
	}
}

// A grant past its expiry that the hourly sweep has not written off yet is
// still in the ledger sum, but the close will not draw on it. The live read
// leaves it out, so it reports what a draw at this instant could spend.
func TestLiveBalance_ExpiredGrantNotYetSwept_NotSpendable(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance Expired Grant", 5000) // $50.00 that never expires

	expires := time.Now().UTC().Add(2 * time.Second)
	if _, err := lf.creditSvc.Grant(lf.ctx, lf.tenantID, credit.GrantInput{
		Currency:   "USD",
		CustomerID: lf.customerID, AmountCents: 10000, Description: "promo", ExpiresAt: &expires,
	}); err != nil {
		t.Fatalf("grant expiring credit: %v", err)
	}
	lf.ingestUsage(t, lf.ctx, 20, 100) // $20.00 of usage
	if got := lf.estimated(t); got != 13000 {
		t.Fatalf("estimated remaining before the expiry = %d, want 13000", got)
	}
	time.Sleep(time.Until(expires.Add(500 * time.Millisecond)))

	if got := lf.balance(t); got != 15000 {
		t.Fatalf("ledger sum = %d, want 15000 (the sweep has not run)", got)
	}
	if got := lf.estimated(t); got != 3000 {
		t.Errorf("estimated remaining = %d, want 3000; 13000 counts a grant the close will not draw on", got)
	}
	if got := lf.live(t).BalanceCents; got != 5000 {
		t.Errorf("live balance_cents = %d, want 5000 (the credit that can still be spent)", got)
	}

	// The close draws the $20.00 from the unexpired grant only.
	if n := lf.closeEveryPeriod(t); n != 1 {
		t.Fatalf("cycle close produced %d invoices, want 1", n)
	}
	if got := lf.live(t).BalanceCents; got != 3000 {
		t.Errorf("live balance_cents after the close = %d, want 3000 (what the estimate said)", got)
	}
	// The sweep then writes the expiry; the figure does not move.
	if _, errs := lf.creditSvc.ExpireCredits(lf.ctx); len(errs) > 0 {
		t.Fatalf("expire credits: %v", errs)
	}
	if got := lf.balance(t); got != 3000 {
		t.Errorf("ledger sum after the sweep = %d, want 3000", got)
	}
	if got := lf.estimated(t); got != 3000 {
		t.Errorf("estimated remaining after the sweep = %d, want 3000", got)
	}
}

// The estimate never goes below zero; past zero says how far beyond it the
// customer is.
func TestLiveBalance_FlooredAtZero_PastZeroShowsTheOverage(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance Floor", 1000)
	lf.ingestUsage(t, lf.ctx, 25, 100) // $25.00 of usage against $10.00 of credit

	if live := lf.live(t); live.EstimatedRemainingCents != 0 || live.PastZeroCents != 1500 || live.BalanceCents != 1000 || live.UnbilledUsageCents != 2500 {
		t.Errorf("live = %+v; want 0 left, 1500 past zero, from 1000 of balance and 2500 of usage", live)
	}
}

// A top-up shows on the very next read: nothing is cached or stored.
func TestLiveBalance_TopUpShowsOnNextRead(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance Top Up", 1000)
	lf.ingestUsage(t, lf.ctx, 25, 100)
	if got := lf.estimated(t); got != 0 {
		t.Fatalf("estimated remaining before the top-up = %d, want 0", got)
	}
	lf.grant(t, 5000)
	if got := lf.estimated(t); got != 3500 {
		t.Errorf("estimated remaining after a $50 top-up = %d, want 3500", got)
	}
}

// A customer with no active subscription has no unbilled usage: usage sent
// outside a subscription is recorded but nothing will bill it.
func TestLiveBalance_NoActiveSubscription_EqualsSettled(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance No Sub", 10000)
	lf.ingestUsage(t, lf.ctx, 25, 100)
	lf.exec(t, `UPDATE subscriptions SET status = 'canceled', canceled_at = now() WHERE id = $1`, lf.subID)

	if got := lf.estimated(t); got != 10000 {
		t.Errorf("estimated remaining = %d, want 10000 (the settled balance)", got)
	}
}

// The gate's figure is in the currency the customer is invoiced in, whatever
// other credit they hold and even with no current period (old data), and
// there is none without an active subscription.
func TestInvoicedCredit(t *testing.T) {
	lf := newLiveFixture(t, "Invoiced Credit", 10000)
	expect := func(when, currency string, cents int64, want bool) {
		t.Helper()
		got, ok, err := lf.engine.InvoicedCredit(lf.ctx, lf.tenantID, lf.customerID)
		if err != nil || ok != want || got.Currency != currency || got.EstimatedRemainingCents != cents {
			t.Errorf("%s: %+v, %v, %v; want %s %d, %v", when, got, ok, err, currency, cents, want)
		}
	}
	if _, err := lf.creditSvc.Grant(lf.ctx, lf.tenantID, credit.GrantInput{Currency: "EUR", CustomerID: lf.customerID, AmountCents: 1, Description: "EUR"}); err != nil {
		t.Fatal(err)
	}
	expect("invoiced in USD, with less EUR", "USD", 10000, true)

	lf.exec(t, `UPDATE subscriptions SET current_billing_period_start = NULL, current_billing_period_end = NULL, next_billing_at = NULL WHERE id = $1`, lf.subID)
	expect("no current period", "USD", 10000, true)

	lf.exec(t, `UPDATE subscriptions SET status = 'canceled', canceled_at = now() WHERE customer_id = $1`, lf.customerID)
	expect("no active subscription", "", 0, false)
}

// duringRead runs fn once, after the figure's balance read and before its usage
// read.
type duringRead struct {
	*credit.Service
	fn func()
}

func (d *duringRead) SpendableCredit(ctx context.Context, tenantID, customerID string) (map[string]domain.SpendableCredit, error) {
	balances, err := d.Service.SpendableCredit(ctx, tenantID, customerID)
	if fn := d.fn; fn != nil {
		d.fn = nil
		fn()
	}
	return balances, err
}

// A period that closes in the middle of the gate's read makes it read again. The
// torn figure would be the whole balance: read before the close drew it, with no
// usage left after it.
func TestGate_PeriodClosesDuringTheRead(t *testing.T) {
	lf := newLiveFixture(t, "Gate Close During Read", 10000)
	lf.ingestUsage(t, lf.ctx, 60, 100) // 6,000 calls at 1c = 60.00
	// The fixture's store writes a customer with the switch off, as one from
	// before it.
	lf.exec(t, `UPDATE customers SET stop_when_credit_runs_out = TRUE WHERE id = $1`, lf.customerID)
	cust, err := customer.NewPostgresStore(lf.db).Get(lf.ctx, lf.tenantID, lf.customerID)
	if err != nil {
		t.Fatal(err)
	}
	lf.endEveryPeriod(t)
	closed := 0
	lf.engine.SetLiveBalanceReaders(&duringRead{lf.creditSvc, func() { closed = lf.runCycle(t) }}, lf.subStore)
	svc := gate.NewService(gate.NewPostgresStore(lf.db), lf.engine)
	d, err := svc.Ask(lf.ctx, lf.tenantID, cust.ExternalID)
	for until := time.Now().Add(10 * time.Second); err != nil && time.Now().Before(until); {
		d, err = svc.Ask(lf.ctx, lf.tenantID, cust.ExternalID)
	}
	if err != nil || closed != 1 {
		t.Fatalf("%v, %d closed", err, closed)
	}
	if want := lf.balance(t); *d.EstimatedRemainingCents != want || want >= 10000 {
		t.Errorf("%d left, want %d, what the close left", *d.EstimatedRemainingCents, want)
	}
}

// The public dashboard shows this period's usage and the live figure, and
// both need the same aggregation of the same meter over the same period. One
// request must scan the usage once, not once per reader.
func TestLiveBalance_DashboardAggregatesOncePerMeter(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance One Scan", 10000)
	lf.ingestUsage(t, lf.ctx, 25, 100)

	ctx, memo := usage.WithAggregationMemo(lf.ctx)
	got, err := lf.dashboard.GetByToken(ctx, lf.token)
	if err != nil {
		t.Fatalf("dashboard: %v", err)
	}
	proj := got.(usage.CostDashboardProjection)
	if proj.ProjectedTotalCents != 2500 || dashboardUSD(proj.Credits).EstimatedRemainingCents != 7500 {
		t.Fatalf("projected = %d, estimated = %d; want 2500 and 7500", proj.ProjectedTotalCents, dashboardUSD(proj.Credits).EstimatedRemainingCents)
	}
	if memo.Queries() != 1 || memo.Hits() != 1 {
		t.Errorf("usage aggregations: %d reached the database and %d were reused; want 1 and 1 (one meter, two readers)", memo.Queries(), memo.Hits())
	}
}

// A customer billed in EUR who also holds USD credit: the subscription's
// unbilled usage is set against the EUR credit, the credit its next invoice
// draws, and the USD credit is left whole. This is the stop-serving gate
// (docs/stop-usage-when-credit-runs-out.md): reading the usage against USD
// would show EUR credit left that the close will not find. The close then
// draws exactly what the estimate said, in each currency.
func TestLiveBalance_UsageCountsAgainstTheInvoiceCurrency(t *testing.T) {
	lf := newLiveFixture(t, "Live Balance Invoice Currency", 10000) // USD 100.00
	if _, err := lf.creditSvc.Grant(lf.ctx, lf.tenantID, credit.GrantInput{
		Currency: "EUR", CustomerID: lf.customerID, AmountCents: 1000, Description: "prepaid EUR",
	}); err != nil {
		t.Fatalf("grant EUR credit: %v", err)
	}
	// The fixture's plan is moved to EUR, and its prices with it (a price
	// takes its plan's currency, ADR-130 §11): the subscription bills in EUR.
	lf.exec(t, `UPDATE plans SET currency = 'EUR' WHERE id = $1`, lf.planID)
	lf.ingestUsage(t, lf.ctx, 60, 100) // 6,000 calls at 1c = 60.00 EUR

	got, err := lf.dashboard.GetByToken(lf.ctx, lf.token)
	if err != nil {
		t.Fatalf("dashboard: %v", err)
	}
	dash := map[string]usage.CostDashboardCredits{}
	for _, c := range got.(usage.CostDashboardProjection).Credits {
		dash[c.Currency] = c
	}
	live := map[string]domain.CreditLiveCurrency{}
	for _, b := range lf.liveAll(t).Balances {
		live[b.Currency] = b
	}
	want := map[string][3]int64{ // balance, unbilled, estimated remaining
		"EUR": {1000, 6000, 0},
		"USD": {10000, 0, 10000},
	}
	if len(live) != len(want) || len(dash) != len(want) {
		t.Fatalf("live entries %v, dashboard entries %v; want exactly EUR and USD", live, dash)
	}
	for ccy, w := range want {
		l, d := live[ccy], dash[ccy]
		if gotL := [3]int64{l.BalanceCents, l.UnbilledUsageCents, l.EstimatedRemainingCents}; gotL != w {
			t.Errorf("live %s balance/unbilled/estimated = %v, want %v (the EUR subscription's usage counts against EUR credit only)", ccy, gotL, w)
		}
		if gotD := [3]int64{d.BalanceCents, d.UnbilledUsageCents, d.EstimatedRemainingCents}; gotD != w {
			t.Errorf("dashboard %s balance/unbilled/estimated = %v, want %v", ccy, gotD, w)
		}
	}

	// The gate refuses on the EUR figure alone.
	gate, ok, err := lf.engine.InvoicedCredit(lf.ctx, lf.tenantID, lf.customerID)
	if err != nil || !ok || gate != live["EUR"] {
		t.Errorf("the gate's figure %+v, %v, %v; want %+v", gate, ok, err, live["EUR"])
	}

	if n := lf.closeEveryPeriod(t); n != 1 {
		t.Fatalf("cycle close produced %d invoices, want 1", n)
	}
	settled, err := lf.creditSvc.GetBalance(lf.ctx, lf.tenantID, lf.customerID)
	if err != nil {
		t.Fatalf("read balance: %v", err)
	}
	after := map[string]int64{}
	for _, b := range settled {
		after[b.Currency] = b.BalanceCents
	}
	for ccy, w := range want {
		if after[ccy] != w[2] {
			t.Errorf("settled %s balance after the close = %d, want %d (what the estimate said)", ccy, after[ccy], w[2])
		}
	}
}
