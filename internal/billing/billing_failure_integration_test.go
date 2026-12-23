package billing_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// faultyPricing fails GetPlan for one plan with a plain error, and counts how
// often that plan was asked for. The rows in the database stay well-formed;
// only the read is refused. An unchanged count across a run proves the
// subscription on that plan was not attempted.
type faultyPricing struct {
	*pricingStoreAdapter
	badPlanID string
	failing   atomic.Bool
	calls     atomic.Int64
	// onBad, if set, runs on each refused read before the error is returned.
	onBad func()
	// fail, if set, replaces the refused read's error (or panics).
	fail func() error
}

func (p *faultyPricing) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	if id == p.badPlanID {
		p.calls.Add(1)
		if p.failing.Load() {
			if p.onBad != nil {
				p.onBad()
			}
			if p.fail != nil {
				return domain.Plan{}, p.fail()
			}
			return domain.Plan{}, errors.New("plan lookup refused (test)")
		}
	}
	return p.pricingStoreAdapter.GetPlan(ctx, tenantID, id)
}

// billFailureEnv is the shared fixture of the billing-failure tests: one
// tenant, a plan whose reads can be refused, a healthy plan, and a real engine
// on a fake clock. Each subscription gets its own customer, since a customer
// has one active subscription.
type billFailureEnv struct {
	db       *postgres.DB
	admin    *sql.DB
	ctx      context.Context
	tenantID string
	planBad  domain.Plan
	planOK   domain.Plan
	meterOf  map[string]string // plan ID → the meter it prices
	subs     *subscription.PostgresStore
	invoices *invoice.PostgresStore
	pricing  *faultyPricing
	invs     *hookedInvoices
	clock    *clock.Fake
	engine   *billing.Engine

	periodStart, periodEnd time.Time
}

func newBillFailureEnv(t *testing.T, name string) *billFailureEnv {
	t.Helper()
	db := testutil.SetupTestDB(t) // skips under -short
	// One owner-role pool per test: AdminPool opens a new pool on every call.
	admin := testutil.AdminPool(t)
	ctx := leadertest.Token(t, admin, postgres.WithLivemode(context.Background(), false), leader.RoleBilling)
	env := &billFailureEnv{
		db: db, ctx: ctx, admin: admin,
		subs:        subscription.NewPostgresStore(db),
		invoices:    invoice.NewPostgresStore(db),
		periodStart: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		periodEnd:   time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	env.tenantID = testutil.CreateTestTenant(t, db, name)
	pricingStore := pricing.NewPostgresStore(db)
	env.meterOf = map[string]string{}
	for code, dst := range map[string]*domain.Plan{"plan-bad": &env.planBad, "plan-ok": &env.planOK} {
		p, m := billedPlan(t, ctx, db, env.tenantID, code)
		*dst = p
		env.meterOf[p.ID] = m.ID
	}
	env.pricing = &faultyPricing{pricingStoreAdapter: &pricingStoreAdapter{store: pricingStore}, badPlanID: env.planBad.ID}
	env.pricing.failing.Store(true)
	env.invs = &hookedInvoices{invoiceStoreAdapter: &invoiceStoreAdapter{env.invoices}}
	// T0: two seconds past the period end, so a subscription due at the end
	// and one due a second later are both due.
	env.clock = clock.NewFake(env.periodEnd.Add(2 * time.Second))
	env.engine = env.newEngine(&subStoreAdapter{env.subs}, env.pricing)
	return env
}

// newEngine builds an engine over the same stores and clock; tests use a
// second one for a concurrent or a later run, with its own subscription reader
// (to observe or fail the failure write) and pricing reader (to fail or not).
func (env *billFailureEnv) newEngine(subs billing.SubscriptionReader, pr billing.PricingReader) *billing.Engine {
	e := billing.NewEngine(
		subs, &usageStoreAdapter{usage.NewPostgresStore(env.db)},
		pr, env.invs,
		nil, tenant.NewSettingsStore(env.db), testPaymentSetupsNoPM{}, testChargerSentinel{}, env.clock,
	)
	e.SetCoverageReader(env.subs)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	return e
}

// dueSub creates an active subscription on plan whose period runs from
// March 1 to end.
func (env *billFailureEnv) dueSub(t *testing.T, code string, plan domain.Plan, end time.Time) domain.Subscription {
	t.Helper()
	return env.subWith(t, domain.Subscription{Code: code, Status: domain.SubscriptionActive}, plan, env.periodStart, end)
}

// envPeriodCents is what each period of an env subscription bills: 4900
// calls at 1c.
const envPeriodCents = 4900

// subWith creates a subscription from tmpl on plan, with the period
// [start, end), and usage in every month from start, so each of its periods
// makes an invoice of envPeriodCents.
func (env *billFailureEnv) subWith(t *testing.T, tmpl domain.Subscription, plan domain.Plan, start, end time.Time) domain.Subscription {
	t.Helper()
	cust, err := customer.NewPostgresStore(env.db).Create(env.ctx, env.tenantID, domain.Customer{ExternalID: "cus-" + tmpl.Code, DisplayName: tmpl.Code})
	if err != nil {
		t.Fatalf("customer of %s: %v", tmpl.Code, err)
	}
	tmpl.DisplayName, tmpl.CustomerID = tmpl.Code, cust.ID
	tmpl.PlanID = plan.ID
	tmpl.StartedAt = &start
	tmpl.CurrentBillingPeriodStart, tmpl.CurrentBillingPeriodEnd = &start, bivPE(start)
	sub, err := env.subs.Create(env.ctx, env.tenantID, tmpl)
	if err != nil {
		t.Fatalf("subscription %s: %v", tmpl.Code, err)
	}
	subscriptiontest.SetBillingCycle(t, env.ctx, env.db, env.tenantID, sub.ID, start, end)
	useEveryMonth(t, env.ctx, env.db, env.tenantID, cust.ID, env.meterOf[plan.ID], start, envPeriodCents)
	return sub
}

// hookedInvoices fails the invoice insert inside the closer transaction when
// onCreateTx returns an error. That is the write after the period CAS, so a
// failure here proves the CAS (and with it the void of a failure record)
// rolled back.
type hookedInvoices struct {
	*invoiceStoreAdapter
	onCreateTx func(inv domain.Invoice) error
}

func (a *hookedInvoices) CreateInvoiceWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	if a.onCreateTx != nil {
		if err := a.onCreateTx(inv); err != nil {
			return domain.Invoice{}, err
		}
	}
	return a.invoiceStoreAdapter.CreateInvoiceWithLineItemsTx(ctx, tx, tenantID, inv, items)
}

// observedSubs wraps the real store adapter to watch or fail the engine's
// failure writes.
type observedSubs struct {
	*subStoreAdapter
	// recordErr, if set, fails RecordBillingFailure without touching the row.
	recordErr error

	mu      sync.Mutex
	results []bool // what each RecordBillingFailure call reported
	// writes counts every RecordBillingFailure call, including failed ones.
	writes atomic.Int32
}

func (a *observedSubs) RecordBillingFailure(ctx context.Context, tenantID, id string, f subscription.BillingFailureWrite) (bool, error) {
	a.writes.Add(1)
	if a.recordErr != nil {
		return false, a.recordErr
	}
	ok, err := a.subStoreAdapter.RecordBillingFailure(ctx, tenantID, id, f)
	a.mu.Lock()
	a.results = append(a.results, ok)
	a.mu.Unlock()
	return ok, err
}

func (a *observedSubs) recorded() (landed, refused int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, ok := range a.results {
		if ok {
			landed++
		} else {
			refused++
		}
	}
	return landed, refused
}

const blankBillingColumns = "-|-|-"

// captureLogs points the default logger at a buffer for the rest of the test
// and restores it afterwards. Restoring takes three steps, not one: installing
// a non-default slog handler also redirects the log package, and setting the
// previous (default) logger back does not undo that. Without the last two
// lines every later test in the binary would log into this test's buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &logs
}

// mustFail runs the scheduler's billing run and asserts that subID failed.
func (env *billFailureEnv) mustFail(t *testing.T, subID string) {
	t.Helper()
	_, errs := env.engine.RunCycle(env.ctx, 50, nil)
	onlyFailure(t, errs, subID)
}

func (env *billFailureEnv) get(t *testing.T, id string) domain.Subscription {
	t.Helper()
	sub, err := env.subs.Get(env.ctx, env.tenantID, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return sub
}

func (env *billFailureEnv) invoiceCount(t *testing.T, subID string) int {
	t.Helper()
	_, total, err := env.invoices.List(env.ctx, invoice.ListFilter{TenantID: env.tenantID, SubscriptionID: subID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	return total
}

// billingColumns reads the three saved columns as text, straight from the row,
// so a test can prove a run left them byte-identical. The timestamps are
// rendered in UTC with no offset, whatever the session's TimeZone is.
func (env *billFailureEnv) billingColumns(t *testing.T, subID string) string {
	t.Helper()
	var out string
	err := env.admin.QueryRowContext(env.ctx, `
		SELECT concat_ws('|', COALESCE((billing_failed_for AT TIME ZONE 'UTC')::text,'-'),
		       COALESCE((billing_failed_at AT TIME ZONE 'UTC')::text,'-'), COALESCE(billing_last_error,'-'))
		  FROM subscriptions WHERE id = $1`, subID).Scan(&out)
	if err != nil {
		t.Fatalf("read billing columns of %s: %v", subID, err)
	}
	return out
}

// onlyFailure asserts errs is exactly one error naming subID.
func onlyFailure(t *testing.T, errs []error, subID string) {
	t.Helper()
	if len(errs) != 1 {
		t.Fatalf("run returned %d errors, want exactly 1 (for %s): %v", len(errs), subID, errs)
	}
	var sbe billing.SubBillError
	if !errors.As(errs[0], &sbe) || sbe.SubscriptionID != subID {
		t.Fatalf("run error does not name %s: %v", subID, errs[0])
	}
}

// TestBillingFailure_EveryRunTriesAgain: subscription A fails to bill and sits
// at the head of the oldest-first due queue; B is healthy and due just after
// it. The first run saves why A failed and still bills B. The next run tries A
// again, whichever run it is: the scheduler's or the operator's. Once the
// cause is fixed, the run after bills A, and the record is gone in the same
// read.
func TestBillingFailure_EveryRunTriesAgain(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Every Run")
	a := env.dueSub(t, "sub-a-failing", env.planBad, env.periodEnd)
	b := env.dueSub(t, "sub-b-healthy", env.planOK, env.periodEnd.Add(time.Second))

	saved := func(run string) {
		t.Helper()
		bf := env.get(t, a.ID).BillingFailure
		if bf == nil || !bf.FailedAt.Equal(env.clock.Now(env.ctx)) {
			t.Fatalf("%s: billing failure = %+v, want one saved at the run's instant", run, bf)
		}
		if !strings.Contains(bf.LastError, a.ID) || strings.Contains(bf.LastError, "plan lookup refused") {
			t.Fatalf("%s: last_error = %q, want the generic reference naming %s and no raw error text", run, bf.LastError, a.ID)
		}
	}
	env.mustFail(t, a.ID)
	saved("first run")
	if n := env.invoiceCount(t, b.ID); n != 1 {
		t.Fatalf("the healthy subscription behind the failing one has %d invoices, want 1", n)
	}

	env.clock.Advance(time.Second)
	env.mustFail(t, a.ID)
	saved("next scheduled run")
	env.clock.Advance(time.Second)
	if _, failures := env.engine.RunCycleForTenant(env.ctx, env.tenantID, 50); len(failures) != 1 || failures[0].SubscriptionID != a.ID {
		t.Fatalf("operator's run: failures = %v, want the one for %s", failures, a.ID)
	}
	saved("operator's run")

	env.pricing.failing.Store(false)
	if gen, errs := env.engine.RunCycle(env.ctx, 50, nil); gen != 1 || len(errs) != 0 {
		t.Fatalf("run after the fix: generated=%d errors=%v, want 1 and none", gen, errs)
	}
	if n, bf := env.invoiceCount(t, a.ID), env.get(t, a.ID).BillingFailure; n != 1 || bf != nil {
		t.Fatalf("after the fix: %d invoices and failure %+v, want 1 and none", n, bf)
	}
}

// TestBillingFailure_CleanBillVoidsWithTheClose proves the record needs no
// clear: the period advance that commits the invoice is what voids it, and a
// close that rolls back leaves it standing.
func TestBillingFailure_CleanBillVoidsWithTheClose(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Voids")
	a := env.dueSub(t, "sub-a-failing", env.planBad, env.periodEnd)
	env.mustFail(t, a.ID)

	// Shared fate: the plan read is fixed, but the invoice insert fails inside
	// the closer transaction, after the period CAS. The advance rolls back, so
	// the due instant did not move and the record is still live.
	env.pricing.failing.Store(false)
	env.invs.onCreateTx = func(domain.Invoice) error { return errors.New("injected: invoice insert failed inside the closer tx") }
	env.mustFail(t, a.ID)
	sub := env.get(t, a.ID)
	if sub.CurrentBillingPeriodEnd == nil || !sub.CurrentBillingPeriodEnd.Equal(env.periodEnd) {
		t.Fatalf("the period moved on a rolled-back close: period end %v", sub.CurrentBillingPeriodEnd)
	}
	if sub.BillingFailure == nil {
		t.Fatal("after a rolled-back close: no billing failure, want the record live")
	}
	if n := env.invoiceCount(t, a.ID); n != 0 {
		t.Fatalf("%d invoices survived the rolled-back close", n)
	}

	// The clean bill: one invoice, and the record is gone in the same read.
	env.invs.onCreateTx = nil
	if _, errs := env.engine.RunCycle(env.ctx, 50, nil); len(errs) != 0 {
		t.Fatalf("clean run: %v", errs)
	}
	sub = env.get(t, a.ID)
	if n := env.invoiceCount(t, a.ID); n != 1 || sub.BillingFailure != nil {
		t.Fatalf("after the clean bill: invoices=%d failure=%+v, want 1 and nil", n, sub.BillingFailure)
	}
	// Nothing cleared the columns; they are stale and read as nothing.
	if cols := env.billingColumns(t, a.ID); cols == blankBillingColumns {
		t.Fatal("the columns were cleared: the design voids by the due instant, not by a clear")
	}
}

// TestBillingFailure_MultiPeriodCatchupRecordsTheFailingPeriod: three periods
// are overdue and the second fails. The first invoice stays, and the record is
// keyed to the second period's due instant, not to the one the page showed.
func TestBillingFailure_MultiPeriodCatchupRecordsTheFailingPeriod(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Catchup")
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb, mar := jan.AddDate(0, 1, 0), jan.AddDate(0, 2, 0)
	a := env.subWith(t, domain.Subscription{Code: "sub-three-periods", Status: domain.SubscriptionActive}, env.planOK, jan, feb)

	inserts := 0
	env.invs.onCreateTx = func(domain.Invoice) error {
		inserts++
		if inserts == 2 {
			return errors.New("injected: second period's invoice insert failed")
		}
		return nil
	}
	env.mustFail(t, a.ID)
	if n := env.invoiceCount(t, a.ID); n != 1 {
		t.Fatalf("%d invoices, want the first period's 1", n)
	}
	sub := env.get(t, a.ID)
	if sub.CurrentBillingPeriodEnd == nil || !sub.CurrentBillingPeriodEnd.Equal(mar) {
		t.Fatalf("period end = %v, want the second period's close %s", sub.CurrentBillingPeriodEnd, mar)
	}
	if cols := env.billingColumns(t, a.ID); !strings.HasPrefix(cols, "2026-03-01 00:00:00|") {
		t.Fatalf("record = %s, want it keyed to the second period's due instant 2026-03-01", cols)
	}

	// Fixed: the next attempt bills the two periods still owed.
	if _, errs := env.engine.RunCycle(env.ctx, 50, nil); len(errs) != 0 {
		t.Fatalf("catch-up run: %v", errs)
	}
	if n := env.invoiceCount(t, a.ID); n != 3 {
		t.Fatalf("%d invoices after the catch-up, want 3 (one per period)", n)
	}
}

// TestBillingFailure_UncountedFailuresSaveNothing: an interrupted run and a
// database error that took the connection or the transaction away say nothing
// about the subscription. Nothing is saved, and the next run attempts it. A statement timeout on a live run does count.
//
// "Saves nothing" is asserted as "the failure write is not even attempted". A
// write on a cancelled ctx would fail anyway, so the row alone cannot tell a
// classifier that skipped the write from one that tried it and logged an
// error on every shutdown.
//
// Mutation seams: make classifyBillFailure ignore ctx.Err() → the two
// "interrupted" legs fail; make postgres.IsTransient return false → the two
// database legs fail.
func TestBillingFailure_UncountedFailuresSaveNothing(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Uncounted")
	a := env.dueSub(t, "sub-a", env.planBad, env.periodEnd)
	watched := &observedSubs{subStoreAdapter: &subStoreAdapter{env.subs}}
	env.engine = env.newEngine(watched, env.pricing)

	attempted := func(t *testing.T, run func()) {
		t.Helper()
		before := env.pricing.calls.Load()
		run()
		if got := env.pricing.calls.Load(); got != before+1 {
			t.Fatalf("plan reads went %d → %d, want exactly one attempt", before, got)
		}
	}
	saveNothing := func(t *testing.T) {
		t.Helper()
		if cols := env.billingColumns(t, a.ID); cols != blankBillingColumns {
			t.Fatalf("an uncounted failure was saved: %s", cols)
		}
		if bf := env.get(t, a.ID).BillingFailure; bf != nil {
			t.Fatalf("an uncounted failure reads as a record: %+v", bf)
		}
		if n := watched.writes.Load(); n != 0 {
			t.Fatalf("the failure write was attempted %d times for an uncounted failure", n)
		}
	}

	t.Run("interrupted: run ctx cancelled mid-bill", func(t *testing.T) {
		ctx, cancel := context.WithCancel(env.ctx)
		defer cancel()
		env.pricing.onBad = cancel
		attempted(t, func() {
			if _, errs := env.engine.RunCycle(ctx, 50, nil); len(errs) == 0 {
				t.Fatal("an interrupted run returned no error")
			}
		})
		saveNothing(t)
	})
	t.Run("interrupted: lease lost mid-bill", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(env.ctx)
		defer cancel(nil)
		env.pricing.onBad = func() { cancel(leader.ErrLeaseLost) }
		attempted(t, func() {
			if _, errs := env.engine.RunCycle(ctx, 50, nil); len(errs) == 0 {
				t.Fatal("a run that lost its lease returned no error")
			}
		})
		saveNothing(t)
	})
	env.pricing.onBad = nil
	for _, code := range []string{"08006", "40P01"} {
		t.Run("transient: SQLSTATE "+code, func(t *testing.T) {
			env.pricing.fail = func() error { return fmt.Errorf("get plan: %w", &pgconn.PgError{Code: code, Message: "injected"}) }
			attempted(t, func() { env.mustFail(t, a.ID) })
			saveNothing(t)
		})
	}
	t.Run("counted: statement timeout on a live run", func(t *testing.T) {
		env.pricing.fail = func() error {
			return fmt.Errorf("get plan: %w", &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"})
		}
		attempted(t, func() { env.mustFail(t, a.ID) })
		if bf := env.get(t, a.ID).BillingFailure; bf == nil {
			t.Fatal("a statement timeout was not saved")
		}
		if n := watched.writes.Load(); n != 1 {
			t.Fatalf("%d failure writes for one counted failure, want 1", n)
		}
	})
}

// TestBillingFailure_LateFailureCannotLandOnABilledPeriod is the
// concurrent-resolver test for the due-instant guard. While engine 1 is inside
// its failing attempt, engine 2 bills the same period. Engine 1 then returns
// its error. The failure must not be saved: the work it failed on is done, and
// a record written now would sit on the NEXT period, which never failed.
//
// Mutation seam: drop `<due> = $2` from RecordBillingFailure
// → the write lands and the subscription reads as failing.
func TestBillingFailure_LateFailureCannotLandOnABilledPeriod(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Late")
	a := env.dueSub(t, "sub-a", env.planBad, env.periodEnd)

	watched := &observedSubs{subStoreAdapter: &subStoreAdapter{env.subs}}
	loser := env.newEngine(watched, env.pricing)
	winner := env.newEngine(&subStoreAdapter{env.subs}, &pricingStoreAdapter{store: pricing.NewPostgresStore(env.db)})
	var once sync.Once
	env.pricing.onBad = func() {
		once.Do(func() {
			if gen, failures := winner.RunCycleForTenant(env.ctx, env.tenantID, 50); gen != 1 || len(failures) != 0 {
				t.Errorf("the winning run: generated=%d failures=%v, want 1 and none", gen, failures)
			}
		})
	}
	_, errs := loser.RunCycle(env.ctx, 50, nil)
	onlyFailure(t, errs, a.ID)

	if n := env.invoiceCount(t, a.ID); n != 1 {
		t.Fatalf("%d invoices, want exactly 1", n)
	}
	if landed, refused := watched.recorded(); landed != 0 || refused != 1 {
		t.Fatalf("failure writes: %d landed, %d refused; want the one late write refused", landed, refused)
	}
	if cols := env.billingColumns(t, a.ID); cols != blankBillingColumns {
		t.Fatalf("a failure landed on a period that was already billed: %s", cols)
	}
	if bf := env.get(t, a.ID).BillingFailure; bf != nil {
		t.Fatalf("the next period reads as failing though it never failed: %+v", bf)
	}
}

// TestBillingFailure_PanicAfterAnInvoiceLogsTheRealCount: three periods are
// overdue and the second panics. One invoice was committed in that call, and
// the failure line must say so; the named result of the attempt is never
// assigned when billSubscription panics. The record is keyed to the period
// that panicked.
func TestBillingFailure_PanicAfterAnInvoiceLogsTheRealCount(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Panic Count")
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb := jan.AddDate(0, 1, 0)
	a := env.subWith(t, domain.Subscription{Code: "sub-three-periods", Status: domain.SubscriptionActive}, env.planOK, jan, feb)
	inserts := 0
	env.invs.onCreateTx = func(domain.Invoice) error {
		if inserts++; inserts == 2 {
			panic("boom in the second period")
		}
		return nil
	}
	logs := captureLogs(t)
	recovered := func() (r any) {
		defer func() { r = recover() }()
		env.engine.RunCycle(env.ctx, 50, nil)
		return nil
	}()
	if recovered == nil {
		t.Fatal("the panic was swallowed")
	}
	if n := env.invoiceCount(t, a.ID); n != 1 {
		t.Fatalf("%d invoices, want the first period's 1", n)
	}
	if !strings.Contains(logs.String(), "invoices_before_error=1") {
		t.Fatalf("the failure line does not report the invoice committed before the panic:\n%s", logs.String())
	}
	if cols := env.billingColumns(t, a.ID); !strings.HasPrefix(cols, "2026-03-01 00:00:00|") {
		t.Fatalf("record = %s, want it keyed to the second period's due instant", cols)
	}
}

// TestBillingFailure_StillDueAfterACleanAttemptIsCounted: a subscription whose
// attempt returns cleanly but leaves it due is saved as a failure with its own
// sentence, so an operator sees it. The billing run finds it on a later page,
// and BillDueNow, the attempt before a plan's end or move, by reading the row
// again. Here every close loses the period CAS, which billSubscription absorbs
// and returns cleanly from.
func TestBillingFailure_StillDueAfterACleanAttemptIsCounted(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure No Progress")
	a := env.dueSub(t, "sub-a", env.planOK, env.periodEnd)
	stuck := &failableSubAdapter{subStoreAdapter: &subStoreAdapter{env.subs}, closePeriodTxErr: subscription.ErrPeriodMoved}
	engine := env.newEngine(stuck, env.pricing)
	saved := func(by string) {
		t.Helper()
		bf := env.get(t, a.ID).BillingFailure
		if bf == nil || !bf.FailedAt.Equal(env.clock.Now(env.ctx)) || !strings.HasPrefix(bf.LastError, "Billing didn't finish") {
			t.Fatalf("%s: failure = %+v, want the no-progress text, saved now", by, bf)
		}
	}
	_, errs := engine.RunCycle(env.ctx, 50, nil)
	onlyFailure(t, errs, a.ID)
	saved("the billing run")
	env.clock.Advance(time.Minute)
	if n, err := engine.BillDueNow(env.ctx, env.tenantID, a.ID); n != 0 || err == nil {
		t.Fatalf("BillDueNow: generated=%d err=%v, want 0 and an error", n, err)
	}
	saved("BillDueNow")
}

// TestBillDueNow_RacesTheBillingRun_OneInvoice: a plan's end or move bills the
// ended period while a billing run closes it. The run here goes from inside
// BillDueNow's own attempt, before its close. One invoice is made.
func TestBillDueNow_RacesTheBillingRun_OneInvoice(t *testing.T) {
	env := newBillFailureEnv(t, "Bill Due Now Races Run")
	a := env.dueSub(t, "sub-a", env.planOK, env.periodEnd)
	other := env.newEngine(&subStoreAdapter{env.subs}, env.pricing)
	racing := &pausedPricing{faultyPricing: env.pricing, before: func() {
		if n, failures := other.RunCycleForTenant(env.ctx, env.tenantID, 50); n != 1 || len(failures) != 0 {
			t.Errorf("the run: generated=%d failures=%v, want 1 and none", n, failures)
		}
	}}
	if n, err := env.newEngine(&subStoreAdapter{env.subs}, racing).BillDueNow(env.ctx, env.tenantID, a.ID); n != 0 || err != nil {
		t.Fatalf("BillDueNow: generated=%d err=%v, want 0 and none: the run closed the period", n, err)
	}
	if n, bf := env.invoiceCount(t, a.ID), env.get(t, a.ID).BillingFailure; n != 1 || bf != nil {
		t.Fatalf("%d invoices and failure %+v, want 1 and none", n, bf)
	}
}

// pausedPricing runs before, once, at the first plan read.
type pausedPricing struct {
	*faultyPricing
	once   sync.Once
	before func()
}

func (p *pausedPricing) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	p.once.Do(p.before)
	return p.faultyPricing.GetPlan(ctx, tenantID, id)
}

// TestBillingFailure_PanicIsRecordedThenRepanics: a panic while billing one
// subscription (a nil dereference on one unusual row) is saved as a counted
// failure, the run bills the healthy subscription behind it, and the panic is
// then raised again, so the tick still ends as panicked and pages. The healthy
// subscription used to wait for the next tick, and on a billing day every
// subscription after the panicking one waited with it.
func TestBillingFailure_PanicIsRecordedThenRepanics(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Panic")
	a := env.dueSub(t, "sub-a-panics", env.planBad, env.periodEnd)
	b := env.dueSub(t, "sub-b-healthy", env.planOK, env.periodEnd.Add(time.Second))
	env.pricing.fail = func() error { panic("boom: secret panic value idx_secret") }

	recovered := func() (r any) {
		defer func() { r = recover() }()
		env.engine.RunCycle(env.ctx, 50, nil)
		return nil
	}()
	if recovered != "boom: secret panic value idx_secret" {
		t.Fatalf("recovered %v, want the original panic raised again so the scheduler reports it", recovered)
	}
	bf := env.get(t, a.ID).BillingFailure
	if bf == nil {
		t.Fatal("the panic was not saved")
	}
	if !strings.Contains(bf.LastError, a.ID) || strings.Contains(bf.LastError, "boom") || strings.Contains(bf.LastError, "idx_secret") {
		t.Fatalf("last_error = %q, want the generic reference and no panic text", bf.LastError)
	}
	if n := env.invoiceCount(t, b.ID); n != 1 {
		t.Fatalf("the healthy subscription has %d invoices after the panicking run, want 1", n)
	}
}

// TestBillingFailure_RecordWriteFails_RunEnds_NextLeaderRecords: when the
// failure write itself fails, the run must not loop or lose the real error.
// The in-memory exclude list ends the run, healthy subscriptions bill, the
// row is unchanged, and the next run (a new leader) attempts and records.
func TestBillingFailure_RecordWriteFails_RunEnds_NextLeaderRecords(t *testing.T) {
	env := newBillFailureEnv(t, "Billing Failure Write Fails")
	a := env.dueSub(t, "sub-a-failing", env.planBad, env.periodEnd)
	b := env.dueSub(t, "sub-b-healthy", env.planOK, env.periodEnd.Add(time.Second))

	broken := &observedSubs{subStoreAdapter: &subStoreAdapter{env.subs}, recordErr: errors.New("injected: failure write failed")}
	_, errs := env.newEngine(broken, env.pricing).RunCycle(env.ctx, 50, nil)
	onlyFailure(t, errs, a.ID)
	if !strings.Contains(errs[0].Error(), "plan lookup refused") {
		t.Fatalf("the run returned %v, want the original billing error", errs[0])
	}
	if n := env.invoiceCount(t, b.ID); n != 1 {
		t.Fatalf("the healthy subscription has %d invoices, want 1", n)
	}
	if cols := env.billingColumns(t, a.ID); cols != blankBillingColumns {
		t.Fatalf("columns after a failed write: %s", cols)
	}

	// A successor: a fresh engine under a new lease token.
	next := leadertest.Token(t, env.admin, postgres.WithLivemode(context.Background(), false), leader.RoleBilling)
	_, errs = env.newEngine(&subStoreAdapter{env.subs}, env.pricing).RunCycle(next, 50, nil)
	onlyFailure(t, errs, a.ID)
	if bf := env.get(t, a.ID).BillingFailure; bf == nil {
		t.Fatal("the successor did not record")
	}
}

// nastySafeErr is a curated error whose message is hostile to a TEXT column.
type nastySafeErr struct{}

func (nastySafeErr) Error() string { return "raw: must not be saved" }
func (nastySafeErr) OperatorSafeMessage() string {
	return "Curated \xff\x00 " + strings.Repeat("é", 2000)
}

// TestBillingFailure_SavedTextIsCuratedOrGeneric: the saved error is returned
// on every subscription read, so it is an allowlist. Raw error text never
// reaches it; a curated sentence is saved as written; and whatever is saved is
// valid UTF-8 with no NUL and at most 500 characters, so the write cannot fail
// on its own payload.
func TestBillingFailure_SavedTextIsCuratedOrGeneric(t *testing.T) {
	t.Run("raw database text becomes the generic reference", func(t *testing.T) {
		env := newBillFailureEnv(t, "Billing Failure Text Raw")
		a := env.dueSub(t, "sub-a", env.planBad, env.periodEnd)
		// The string run_cycle_for_tenant_test.go pins as never reaching a response.
		env.pricing.fail = func() error {
			return errors.New("pq: duplicate key value violates unique constraint idx_secret")
		}
		env.mustFail(t, a.ID)
		if got, want := env.get(t, a.ID).BillingFailure.LastError, "An internal error occurred. Reference: "+a.ID; got != want {
			t.Fatalf("last_error = %q, want %q", got, want)
		}
	})
	t.Run("a deterministic refusal is saved as its sentence", func(t *testing.T) {
		env := newBillFailureEnv(t, "Billing Failure Text Refusal")
		a := env.dueSub(t, "sub-a", env.planOK, env.periodEnd)
		// A time zone this host cannot load: the close refuses. Written by SQL
		// on the row the settings store makes, since the store checks the name.
		if _, err := tenant.NewSettingsStore(env.db).Update(env.ctx, env.tenantID, func(*domain.TenantSettings) error { return nil }); err != nil {
			t.Fatalf("settings row: %v", err)
		}
		if _, err := env.admin.ExecContext(env.ctx, `UPDATE tenant_settings SET timezone = 'Mars/Olympus_Mons' WHERE tenant_id = $1`, env.tenantID); err != nil {
			t.Fatalf("settings update: %v", err)
		}
		env.mustFail(t, a.ID)
		want := "The billing timezone in settings cannot be loaded. Set a valid timezone."
		if got := env.get(t, a.ID).BillingFailure.LastError; got != want {
			t.Fatalf("last_error = %q, want %q", got, want)
		}
	})
	t.Run("a curated message is stored valid and at most 500 characters", func(t *testing.T) {
		env := newBillFailureEnv(t, "Billing Failure Text Hostile")
		a := env.dueSub(t, "sub-a", env.planBad, env.periodEnd)
		env.pricing.fail = func() error { return nastySafeErr{} }
		env.mustFail(t, a.ID)
		got := env.get(t, a.ID).BillingFailure.LastError
		if !utf8.ValidString(got) || strings.ContainsRune(got, 0) || utf8.RuneCountInString(got) != 500 || !strings.HasPrefix(got, "Curated ") {
			t.Fatalf("last_error: valid=%v runes=%d prefix=%q", utf8.ValidString(got), utf8.RuneCountInString(got), got[:min(len(got), 16)])
		}
	})
}
