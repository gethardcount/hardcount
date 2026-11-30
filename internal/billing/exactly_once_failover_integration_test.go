package billing_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// Exactly-once under leader failure.
//
// The guarantee under test is not application logic. It is a partial unique
// index (migrations 00253 and 00254):
//
//	CREATE UNIQUE INDEX idx_invoices_billing_period_dedup
//	  ON invoices (tenant_id, subscription_id, billing_period_start, billing_period_end)
//	  WHERE status <> 'voided' AND billing_reason IS DISTINCT FROM 'subscription_update'
//	    AND billing_reason IS DISTINCT FROM 'manual';
//
// So "we bill each period once" is enforced by Postgres, and the interesting
// question is whether a leader dying mid-run leaves the system in a state its
// successor can finish — not whether the successor can create a duplicate,
// which the database forbids outright.
//
// Two shapes are covered, because they fail differently:
//
//   - Sequential takeover (a real process SIGKILLed mid-run, successor
//     completes). Catches "the dead leader left a half-written period the
//     successor now refuses/duplicates".
//   - Concurrent leaders (N racing at once). Catches the same window with both
//     transactions genuinely in flight, which sequential takeover cannot
//     produce. A crash is one interleaving; a race is all of them.

const (
	exactlyOnceHelperEnv = "HARDCOUNT_TEST_BILLING_LEADER"
	// billedCents is the flat in-arrears base fee each seeded subscription
	// bills per period. Value is arbitrary; what matters is that it is
	// non-zero, so a duplicate would be visible as money and not just as a row.
	billedCents = 2500
)

// exactlyOnceSeed is everything both the parent and a helper subprocess need
// to bill the same tenant at the same fixed instant.
type exactlyOnceSeed struct {
	tenantID    string
	customerID  string
	subIDs      []string
	periodStart time.Time
	periodEnd   time.Time
	// runAt is the fake clock's time both sides use. Passed to the subprocess
	// as RFC3339Nano so leader and successor agree on "now" exactly — a
	// difference here would change which periods are due and make any
	// duplicate/missing count meaningless.
	runAt time.Time
}

// seedDueSubscriptions creates one tenant, one customer, and n subscriptions,
// each on its own in-arrears plan, whose period has already closed — so a billing run has
// exactly n invoices to generate and the expected end state is unambiguous.
func seedDueSubscriptions(t *testing.T, db *postgres.DB, n int) exactlyOnceSeed {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)

	subStore := subscription.NewPostgresStore(db)
	customerStore := customer.NewPostgresStore(db)

	tenantID := testutil.CreateTestTenant(t, db, "Failover Corp")

	periodStart := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2027, 7, 1, 0, 0, 0, 0, time.UTC)

	cust, err := customerStore.Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_failover", DisplayName: "Failover",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	subIDs := make([]string, 0, n)
	for i := 0; i < n; i++ {
		plan := failoverPlan(t, db, tenantID, fmt.Sprintf("failover-flat-%03d", i))
		sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
			Code:                      fmt.Sprintf("sub-failover-%03d", i),
			DisplayName:               fmt.Sprintf("Failover %03d", i),
			CustomerID:                cust.ID,
			PlanID:                    plan,
			Status:                    domain.SubscriptionActive,
			BillingTime:               domain.BillingTimeCalendar,
			StartedAt:                 &periodStart,
			CurrentBillingPeriodStart: &periodStart,
			CurrentBillingPeriodEnd:   &periodEnd,
		})
		if err != nil {
			t.Fatalf("create sub %d: %v", i, err)
		}
		// next_billing_at = periodEnd makes the sub due the moment the clock
		// passes the period close.
		subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd, periodEnd, 1)
		subIDs = append(subIDs, sub.ID)
	}

	return exactlyOnceSeed{
		tenantID:    tenantID,
		customerID:  cust.ID,
		subIDs:      subIDs,
		periodStart: periodStart,
		periodEnd:   periodEnd,
		// One hour past close: every seeded sub is due for exactly one period.
		// Deliberately NOT far past — a larger gap would make subs due for
		// several periods and turn "one invoice per sub" into a moving target.
		runAt: periodEnd.Add(time.Hour),
	}
}

// failoverPlan makes a plan and returns its id. Each subscription has its own:
// a customer has at most one active subscription on a plan.
func failoverPlan(t *testing.T, db *postgres.DB, tenantID, code string) string {
	t.Helper()
	plan, err := pricing.NewPostgresStore(db).CreatePlan(postgres.WithLivemode(context.Background(), false), tenantID, domain.Plan{
		Code: code, Name: code, Currency: "USD",
		BillingInterval: domain.BillingMonthly, Status: domain.PlanActive,
		BaseAmountCents: billedCents, BaseBillTiming: domain.BillInArrears,
	})
	if err != nil {
		t.Fatalf("create plan %s: %v", code, err)
	}
	return plan.ID
}

// newFailoverEngine builds an engine wired to real Postgres stores on a fake
// clock fixed at now. Used identically by the parent and by the helper
// subprocess, so both leaders are the same code driving the same path.
func newFailoverEngine(db *postgres.DB, now time.Time) *billing.Engine {
	pricingStore := pricing.NewPostgresStore(db)
	subStore := subscription.NewPostgresStore(db)
	invoiceStore := invoice.NewPostgresStore(db)
	usageStore := usage.NewPostgresStore(db)
	creditStore := credit.NewPostgresStore(db)
	settingsStore := tenant.NewSettingsStore(db)

	e := billing.NewEngine(
		&subStoreAdapter{subStore}, &usageStoreAdapter{usageStore},
		&pricingStoreAdapter{pricingStore}, &invoiceStoreAdapter{invoiceStore},
		credit.NewService(creditStore), settingsStore,
		testPaymentSetupsNoPM{}, testChargerSentinel{},
		clock.NewFake(now),
	)
	e.SetIntervalReader(subStore)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetNoPaymentMethodNotifier(&testNoPMNotifier{})
	e.SetDunningStarter(testDunningStarter{})
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	e.SetDunningResolver(&testDunningResolver{})
	return e
}

// cycleInvoiceCounts reports, for the seeded tenant, how many non-voided cycle
// invoices exist in total and how many distinct (subscription, period) tuples
// they cover. Exactly-once means these two numbers are equal AND equal to the
// number of subscriptions.
func cycleInvoiceCounts(t *testing.T, db *postgres.DB, tenantID string) (total, distinct int, totalCents int64) {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin read tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COUNT(DISTINCT (subscription_id, billing_period_start, billing_period_end)),
		       COALESCE(SUM(total_amount_cents), 0)
		FROM invoices
		WHERE tenant_id = $1
		  AND status <> 'voided'
		  AND billing_reason IS DISTINCT FROM 'subscription_update'
		  AND subscription_id IS NOT NULL`, tenantID,
	).Scan(&total, &distinct, &totalCents); err != nil {
		t.Fatalf("count invoices: %v", err)
	}
	return total, distinct, totalCents
}

// TestExactlyOnce_LeaderKilledMidRun is the literal Track A scenario applied to
// money: a real billing leader is SIGKILLed partway through generating
// invoices, a successor finishes the run, and every subscription must end with
// exactly one invoice for the closed period — no duplicate, none lost.
//
// The kill point is set by locks the parent holds, not by timing, so every
// trial kills the leader inside its run. The parent holds the subscriptions it
// wants left: the due claim skips a locked row, so the leader bills exactly
// killAfter and then finds nothing due. Then the parent holds the customer row
// and lets those subscriptions go: the leader's next close blocks at its
// invoice insert, inside its transaction, and the parent kills it there.
func TestExactlyOnce_LeaderKilledMidRun(t *testing.T) {
	// Sweep the kill point rather than picking one. A single kill position can
	// pass by luck — the boundaries are where recovery breaks, so 1 (killed
	// immediately after the very first commit) and subCount-1 (killed with one
	// subscription left) are included deliberately, not just a comfortable
	// middle.
	for _, killAfter := range []int{1, 5, 12, 25, 39} {
		t.Run(fmt.Sprintf("killed_after_%d_invoices", killAfter), func(t *testing.T) {
			runKilledLeaderTrial(t, killAfter)
		})
	}
}

// runKilledLeaderTrial kills a billing leader inside the close of its
// (killAfter+1)th subscription, then has a successor finish the run.
func runKilledLeaderTrial(t *testing.T, killAfter int) {
	db := testutil.SetupTestDB(t)
	const subCount = 40
	ctx := postgres.WithLivemode(context.Background(), false)

	seed := seedDueSubscriptions(t, db, subCount)
	failingID := seedFailingHeadSubscription(t, db, seed)

	// Hold every subscription but killAfter of them, so the leader bills
	// exactly killAfter.
	held := beginHolding(t, db, seed.tenantID, `SELECT id FROM subscriptions WHERE id = ANY($1) FOR UPDATE`, seed.subIDs[killAfter:])

	leader := exec.Command(os.Args[0], "-test.run=TestBillingLeaderHelperProcess")
	leader.Env = append(os.Environ(),
		exactlyOnceHelperEnv+"=1",
		"HARDCOUNT_TEST_TENANT_ID="+seed.tenantID,
		"HARDCOUNT_TEST_RUN_AT="+seed.runAt.Format(time.RFC3339Nano),
	)
	leader.Stderr = os.Stderr
	if err := leader.Start(); err != nil {
		t.Fatalf("start billing leader: %v", err)
	}
	defer func() { _ = leader.Process.Kill(); _, _ = leader.Process.Wait() }()

	waitFor(t, fmt.Sprintf("the leader to bill %d invoices", killAfter), func() bool {
		total, _, _ := cycleInvoiceCounts(t, db, seed.tenantID)
		return total >= killAfter
	})

	// Hold the customer, then let the held subscriptions go: the leader's
	// next close takes its subscription row and its invoice number, then
	// waits at the invoice insert's customer key.
	customerHold := beginHolding(t, db, seed.tenantID, `SELECT id FROM customers WHERE id = $1 FOR UPDATE`, seed.customerID)
	var holder int
	if err := customerHold.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatalf("read the holder's backend: %v", err)
	}
	_ = held.Rollback()
	var leaderBackend int
	waitFor(t, "the leader to wait on the held customer", func() bool {
		err := db.Pool.QueryRowContext(ctx, `SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holder).Scan(&leaderBackend)
		return err == nil
	})
	if total, _, _ := cycleInvoiceCounts(t, db, seed.tenantID); total != killAfter {
		t.Fatalf("%d invoices when the leader was killed; want %d", total, killAfter)
	}

	if err := leader.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL billing leader: %v", err)
	}
	state, err := leader.Process.Wait()
	if err != nil {
		t.Fatalf("wait for killed leader: %v", err)
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("leader did not die of SIGKILL (state=%v) — the test would be measuring "+
			"a clean shutdown, which proves nothing about crash recovery", state)
	}
	// Its backend still waits; once the customer is free it finishes the
	// statement, finds no client, and rolls the close back.
	_ = customerHold.Rollback()
	waitFor(t, "the dead leader's backend to end", func() bool {
		var n int
		return db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, leaderBackend).Scan(&n) == nil && n == 0
	})

	midTotal, midDistinct, _ := cycleInvoiceCounts(t, db, seed.tenantID)
	if midTotal != midDistinct {
		t.Fatalf("the dead leader alone left %d invoices over %d distinct periods — it duplicated "+
			"before anyone took over", midTotal, midDistinct)
	}
	t.Logf("leader SIGKILLed inside a close after committing %d/%d invoices", midTotal, subCount)

	// Successor picks up.
	generated, failures := newFailoverEngine(db, seed.runAt).RunCycleForTenant(ctx, seed.tenantID, 50)
	for _, f := range failures {
		t.Errorf("successor run failure sub=%s: %v", f.SubscriptionID, f.Err)
	}

	total, distinct, totalCents := cycleInvoiceCounts(t, db, seed.tenantID)
	t.Logf("successor generated %d; final: %d invoices over %d distinct (sub,period) tuples, %d cents",
		generated, total, distinct, totalCents)

	if total != distinct {
		t.Fatalf("DUPLICATE BILLING: %d invoices covering only %d distinct (sub,period) tuples",
			total, distinct)
	}
	if total != subCount {
		t.Fatalf("expected exactly %d invoices (one per subscription), got %d — %d subscriptions "+
			"were never billed after the leader died", subCount, total, subCount-total)
	}
	if want := int64(subCount) * billedCents; totalCents != want {
		t.Fatalf("billed %d cents, expected %d", totalCents, want)
	}

	// The failing subscription at the head of the queue (ADR-119). The dead
	// leader attempted it first and saved the failure. The wait is in the row,
	// so the successor skipped it: no failure above, and still one attempt.
	// Before the record existed every new leader re-attempted it at once.
	failing, err := subscription.NewPostgresStore(db).Get(ctx, seed.tenantID, failingID)
	if err != nil {
		t.Fatalf("read failing subscription: %v", err)
	}
	if bf := failing.BillingFailure; bf == nil || bf.Attempts != 1 || bf.Parked {
		t.Fatalf("failing subscription after the failover: %+v, want one saved attempt that is waiting", bf)
	}

	assertDoctorClean(t)
}

// beginHolding opens a transaction that locks the rows query selects, for the
// caller to release with Rollback.
func beginHolding(t *testing.T, db *postgres.DB, tenantID, query string, arg any) *sql.Tx {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin holding tx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(ctx, query, arg); err != nil {
		t.Fatalf("hold rows: %v", err)
	}
	return tx
}

// waitFor polls cond until it holds, failing after a minute.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// seedFailingHeadSubscription adds one subscription that can never bill (its
// billing interval is deleted in the database, so the close refuses with
// "no interval rows") and is due a month before the others, which puts it
// first in the oldest-first queue. The rest of its rows are well-formed.
func seedFailingHeadSubscription(t *testing.T, db *postgres.DB, seed exactlyOnceSeed) string {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	subStore := subscription.NewPostgresStore(db)
	healthy, err := subStore.Get(ctx, seed.tenantID, seed.subIDs[0])
	if err != nil {
		t.Fatalf("read a seeded subscription: %v", err)
	}
	start, end := seed.periodStart.AddDate(0, -1, 0), seed.periodStart
	sub, err := subStore.Create(ctx, seed.tenantID, domain.Subscription{
		Code: "sub-failover-failing", DisplayName: "Failover failing",
		CustomerID:                healthy.CustomerID,
		PlanID:                    failoverPlan(t, db, seed.tenantID, "failover-failing"),
		Status:                    domain.SubscriptionActive,
		BillingTime:               domain.BillingTimeCalendar,
		StartedAt:                 &start,
		CurrentBillingPeriodStart: &start, CurrentBillingPeriodEnd: &end,
	})
	if err != nil {
		t.Fatalf("create failing sub: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, seed.tenantID, sub.ID, start, end, end, 1)
	// Raw SQL: no writer leaves an active subscription with no billing
	// interval, which is why the close refuses one.
	tx, err := db.BeginTx(ctx, postgres.TxTenant, seed.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(ctx, `DELETE FROM billing_intervals WHERE subscription_id = $1`, sub.ID); err != nil {
		t.Fatalf("delete the billing interval: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return sub.ID
}

// assertDoctorClean runs every money-invariant check after a failover.
//
// The invoice counts above prove nothing was double-billed or lost. They say
// nothing about whether the crash left some OTHER invariant broken — a line
// item orphaned from its invoice, a ledger entry without its counterpart, a
// subscription whose period bounds no longer agree with its invoices. That is
// what the doctor is for, and a crash is exactly the event most likely to
// produce one.
//
// The sweep runs on the admin pool here. The doctor reads every tenant's rows
// under any role that can read the tables (see beginRead in
// internal/doctor/doctor.go). When tenants exist but it reads no customers
// and no invoices, it returns an error instead of a pass, and this helper
// fails on any error.
func assertDoctorClean(t *testing.T) {
	t.Helper()
	res := doctor.Run(context.Background(), testutil.AdminPool(t), doctor.Checks)
	for _, err := range res.Errors {
		t.Errorf("doctor check failed to RUN (a check that cannot run is itself a finding): %v", err)
	}
	for _, v := range res.Violations {
		t.Errorf("doctor violation after failover [%s/%s] row=%s %s — %s",
			v.Check.Domain, v.Check.Name, v.RowID, v.Detail, v.Check.Why)
	}
	t.Logf("doctor: %d checks, %d violations, %d errors, %v",
		res.Checks, len(res.Violations), len(res.Errors), res.Duration.Round(time.Millisecond))
}

// TestExactlyOnce_ConcurrentLeaders is the stronger sibling: instead of one
// leader dying and another taking over, N leaders bill the same due set at the
// same time.
//
// This exists because sequential takeover only ever exercises one interleaving
// — whatever the dead leader happened to finish. Racing leaders put two
// transactions inside the same (sub, period) window simultaneously, which is
// the state a crash can produce but a sequential test cannot construct on
// purpose. If the unique index is the real guarantee, this passes; if
// exactly-once actually rested on read-then-write application logic, this is
// where it breaks.
func TestExactlyOnce_ConcurrentLeaders(t *testing.T) {
	db := testutil.SetupTestDB(t)
	const (
		subCount    = 40
		leaderCount = 4
	)

	seed := seedDueSubscriptions(t, db, subCount)
	ctx := postgres.WithLivemode(context.Background(), false)

	var wg sync.WaitGroup
	generated := make([]int, leaderCount)
	failed := make([]int, leaderCount)
	firstErr := make([]error, leaderCount)
	start := make(chan struct{})
	for i := 0; i < leaderCount; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			eng := newFailoverEngine(db, seed.runAt)
			<-start // release all leaders together
			// batchSize 1 is what actually creates the race. With a large
			// batch the first leader to arrive claims and bills every due
			// subscription before the others finish starting, so they find
			// nothing due and the test passes without ever colliding. One
			// subscription per fetch makes all leaders contend on the same
			// row, which is the state a crashed-and-restarted leader produces.
			n, errs := eng.RunCycleForTenant(ctx, seed.tenantID, 1)
			generated[idx], failed[idx] = n, len(errs)
			if len(errs) > 0 {
				firstErr[idx] = errs[0].Err
			}
		}(i)
	}
	close(start)
	wg.Wait()

	total, distinct, totalCents := cycleInvoiceCounts(t, db, seed.tenantID)
	t.Logf("%d concurrent leaders: generated=%v failures=%v; final: %d invoices over %d "+
		"distinct (sub,period) tuples, %d cents", leaderCount, generated, failed, total, distinct, totalCents)

	// Prove the race actually happened. If only one leader did any work, the
	// others simply arrived late and this run tested nothing about collision —
	// a green result would be meaningless.
	workers := 0
	for _, n := range generated {
		if n > 0 {
			workers++
		}
	}
	if workers < 2 {
		t.Fatalf("only %d leader(s) generated anything (%v) — no collision occurred, so this "+
			"run does not exercise concurrent billing at all", workers, generated)
	}
	for i, e := range firstErr {
		if e != nil {
			t.Errorf("leader %d reported a run failure during contention: %v", i, e)
		}
	}

	if total != distinct {
		t.Fatalf("DUPLICATE BILLING under %d concurrent leaders: %d invoices covering only %d "+
			"distinct (sub,period) tuples", leaderCount, total, distinct)
	}
	if total != subCount {
		t.Fatalf("expected exactly %d invoices, got %d", subCount, total)
	}
	if want := int64(subCount) * billedCents; totalCents != want {
		t.Fatalf("billed %d cents, expected %d", totalCents, want)
	}

	assertDoctorClean(t)
}

// TestBillingLeaderHelperProcess is not a test. It is the billing leader that
// TestExactlyOnce_LeaderKilledMidRun kills mid-run: with the guard env var set
// it opens its own pool (never testutil.SetupTestDB, which truncates), builds
// the same engine the parent builds, and bills the seeded tenant on every tick
// until it is killed. Without the env var it returns immediately, so a normal run skips it.
func TestBillingLeaderHelperProcess(t *testing.T) {
	if os.Getenv(exactlyOnceHelperEnv) != "1" {
		return
	}
	tenantID := os.Getenv("HARDCOUNT_TEST_TENANT_ID")
	runAt, err := time.Parse(time.RFC3339Nano, os.Getenv("HARDCOUNT_TEST_RUN_AT"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper: parse run-at: %v\n", err)
		return
	}

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://hardcount_test_app:hardcount_test_app@localhost:5432/hardcount_test?sslmode=disable"
	}
	pool, err := sql.Open("pgx", dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper: open pool: %v\n", err)
		return
	}
	pool.SetMaxOpenConns(4)
	db := postgres.NewDB(pool, 30*time.Second)

	ctx := postgres.WithLivemode(context.Background(), false)
	// A leader bills on every tick until it is killed; the rows the parent
	// holds decide what each tick finds due. The pause only paces the ticks.
	engine := newFailoverEngine(db, runAt)
	for {
		engine.RunCycleForTenant(ctx, tenantID, 1)
		time.Sleep(10 * time.Millisecond)
	}
}
