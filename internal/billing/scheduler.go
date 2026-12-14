package billing

import (
	"context"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/leader"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// CreditExpirer expires credit grants past their expiry date.
type CreditExpirer interface {
	ExpireCredits(ctx context.Context) (int, []error)
}

// TaxRetrier is the narrow hook the scheduler uses to drive the
// background tax-retry reconciler (ADR-017). Implemented by
// *invoice.Service. Returns (processed, per-row errors); the
// errors slice is non-fatal — one bad row doesn't abort the
// batch.
type TaxRetrier interface {
	RetryPendingTax(ctx context.Context, batch int) (int, []error)
	// RetryPendingTaxCommit commits the Stripe Tax calculation (turns it into
	// a Stripe tax transaction) of each issued stripe_tax invoice (finalized,
	// paid, voided or uncollectible) that has a calculation and no saved
	// transaction id, until the calculation expires (ListPendingTaxCommit):
	//   - the commit failed, or never reached Stripe;
	//   - Stripe made the transaction but its id was not saved, so a later
	//     void could not reverse it.
	// It never makes a second transaction: Stripe returns the original while
	// it keeps the idempotency key (24 hours), and after that the provider
	// adopts the transaction Stripe names as existing.
	RetryPendingTaxCommit(ctx context.Context, batch int) (int, []error)
	// RetryPendingTaxReversal reverses the Stripe tax transaction of each
	// voided stripe_tax invoice whose reversal failed when it was voided.
	// Until then Stripe reports the tax as collected on an invoice that was
	// cancelled. A written-off (uncollectible) invoice has no tax reversal
	// (ADR-111): its tax stays reported, so this sweep never lists it. A
	// repeat makes no second reversal: Stripe dedups on the reference
	// inv_taxrev_<invoice id>.
	RetryPendingTaxReversal(ctx context.Context, batch int) (int, []error)
}

// CreditNoteTaxReversalRetrier makes the upstream tax reversal for issued
// credit notes that still owe one (tax_reversal_pending, set when the note is
// issued). It is the credit-note counterpart to RetryPendingTaxReversal, which
// only scans voided invoices and so can't see a reversal owed by an issued
// credit note on a finalized or paid invoice. Implemented by
// *creditnote.Service.
type CreditNoteTaxReversalRetrier interface {
	RetryPendingCreditNoteTaxReversal(ctx context.Context, batch int) (int, []error)
}

// TopupWithdrawer withdraws the top-ups customers started from their cost
// link and left unpaid (domain.CustomerTopupAbandonAfter). Implemented by
// *invoice.Service.
type TopupWithdrawer interface {
	WithdrawAbandonedTopups(ctx context.Context, batch int) (int, []error)
}

// UnpricedReporter queues the hourly usage.unpriced webhook. Implemented by
// *usage.UnpricedReporter.
type UnpricedReporter interface {
	ReportUnpricedUsage(ctx context.Context) (int, []error)
}

// IdempotencyCleaner cleans up expired idempotency keys.
type IdempotencyCleaner interface {
	Cleanup(ctx context.Context) (int, error)
}

// LoginThrottleCleaner deletes sign-in throttle rows nothing reads any more
// (user.LoginThrottle).
type LoginThrottleCleaner interface {
	Cleanup(ctx context.Context) (int, error)
}

// PaymentReconciler resolves invoices in the PaymentUnknown state by querying
// Stripe for the authoritative PaymentIntent outcome. See payment.Reconciler.
type PaymentReconciler interface {
	Run(ctx context.Context, limit int) (int, []error)
}

// Scheduler runs the billing cycle engine on a periodic interval.
type Scheduler struct {
	engine            *Engine
	credits           CreditExpirer
	idempotencyClean  IdempotencyCleaner
	loginThrottle     LoginThrottleCleaner
	taxRetrier        TaxRetrier
	cnTaxReversals    CreditNoteTaxReversalRetrier
	paymentReconciler PaymentReconciler
	topupWithdrawer   TopupWithdrawer
	unpricedReporter  UnpricedReporter
	gate              leader.Gate
	interval          time.Duration
	batch             int
	onRun             func() // liveness stamp: every poll, and every page the billing run or auto-charge sweep reads (see SetOnRun)
	clock             clock.Clock
}

func NewScheduler(engine *Engine, interval time.Duration, batch int, clk clock.Clock, credits ...CreditExpirer) *Scheduler {
	if interval <= 0 {
		interval = 1 * time.Hour
	}
	if batch <= 0 {
		batch = 50
	}
	if clk == nil {
		clk = clock.Real()
	}
	s := &Scheduler{engine: engine, interval: interval, batch: batch, clock: clk}
	if len(credits) > 0 {
		s.credits = credits[0]
	}
	return s
}

// SetIdempotencyCleaner wires the idempotency-key cleanup task. Without a
// periodic purge the idempotency_keys table grows unbounded (one row per
// mutating API call per tenant), and every cache lookup walks a larger
// B-tree — a slow leak that only shows up in p99 latency weeks later.
func (s *Scheduler) SetIdempotencyCleaner(cleaner IdempotencyCleaner) {
	s.idempotencyClean = cleaner
}

// SetLoginThrottleCleaner wires the sign-in throttle's cleanup. The table
// gains a row for every email and address that tries to sign in, including
// emails with no account, so without a sweep it grows with every attempt.
func (s *Scheduler) SetLoginThrottleCleaner(cleaner LoginThrottleCleaner) {
	s.loginThrottle = cleaner
}

// SetTaxRetrier wires the background tax-retry reconciler. Each
// tick scans invoices stuck at tax_status pending with a
// retryable code (domain.TaxRetryableErrorCodes: provider_outage,
// unknown, provider_not_configured) past their backoff
// timestamp and recomputes tax; the invoice stays a draft for the
// operator to finalize. Without this hook, a tax-pending invoice
// waits for an operator's Retry tax. ADR-017.
func (s *Scheduler) SetTaxRetrier(r TaxRetrier) {
	s.taxRetrier = r
}

// SetCreditNoteTaxReversalRetrier wires the background reconciler that makes
// the Stripe tax reversal an issued credit note still owes. Without it, a
// reversal not made when the note was issued (it failed, or the process
// stopped) is never made, and the tenant pays tax on the credited amount.
func (s *Scheduler) SetCreditNoteTaxReversalRetrier(r CreditNoteTaxReversalRetrier) {
	s.cnTaxReversals = r
}

// SetPaymentReconciler wires a resolver for PaymentUnknown invoices. It runs
// first in each mode's tick, before the auto-charge retry and the billing
// cycle (s.reconcilers). So a charge whose result was lost is resolved before
// anything charges the invoice again or bills new work.
func (s *Scheduler) SetPaymentReconciler(r PaymentReconciler) {
	s.paymentReconciler = r
}

// SetTopupWithdrawer wires the withdrawal of unpaid top-ups customers
// started. Without it each one stays an unpaid draft for good.
func (s *Scheduler) SetTopupWithdrawer(w TopupWithdrawer) {
	s.topupWithdrawer = w
}

// SetUnpricedReporter wires the hourly usage.unpriced webhook. Without it
// the event is never sent.
func (s *Scheduler) SetUnpricedReporter(r UnpricedReporter) {
	s.unpricedReporter = r
}

// SetGate wires the leader gate (ADR-114). Start refuses to run without one:
// an ungated singleton loop at N>=2 is a double-billing machine.
func (s *Scheduler) SetGate(gate leader.Gate) {
	s.gate = gate
}

// SetOnRun registers this replica's liveness stamp (the API health check and
// hardcount_scheduler_last_run_timestamp_seconds). It fires on every poll of
// the billing loop, after each page of due subscriptions the billing run
// bills, and each time the auto-charge sweep reads a page of invoices, since
// one tick can run for hours.
func (s *Scheduler) SetOnRun(fn func()) {
	s.onRun = fn
}

// Start runs the billing role as a leader-gated loop (ADR-114), and blocks
// until ctx is cancelled. A Postgres failover or a frozen process never
// leaves the role running twice.
func (s *Scheduler) Start(ctx context.Context) {
	if s.gate == nil {
		slog.Error("billing scheduler: no leader gate wired — refusing to start ungated")
		return
	}
	slog.Info("billing scheduler started",
		"interval", s.interval.String(),
		"batch_size", s.batch,
	)
	// onRun fires on every poll, also on a replica that does not lead
	// billing: /health/ready and
	// hardcount_scheduler_last_run_timestamp_seconds mean "this replica's
	// loop is alive". When billing last ran in the cluster is in the
	// leader_leases row.
	scheduler.Run(ctx, leader.RoleBilling, s.interval, s.gate, s.runBillingTick, s.onRun)
}

// runBillingTick runs one tick of the billing role, the leader-gated loop
// that moves money: recovery reconcilers, auto-charge retries, billing due
// subscriptions and credit expiry.
//
// Mode fan-out: every mode-scoped step runs once per livemode (live, then
// test) under a ctx set to that mode, so its TxTenant transactions see that
// mode's rows under row-level security. A ctx with no mode gets no fallback:
// TxTenant refuses it (postgres.ErrLivemodeUnset). The cross-mode cleanup
// steps (the idempotency-key and sign-in throttle purges) run once, outside
// the fan-out.
//
// Each step runs under one Panics guard. A step that panics (a nil
// dereference on one unusual row) stops, every other step still runs in both
// modes, and the first panic is raised again at the end. One bad row does
// not stop billing for every tenant, and the tick still ends as panicked:
//   - the gate releases the lease as not completed;
//   - hardcount_leader_lease_lost_total{reason="panicked"} counts it, and its
//     alert pages.
func (s *Scheduler) runBillingTick(ctx context.Context) {
	start := time.Now() //nolint:forbidigo // wall-clock: measures how long the tick took
	var panics scheduler.Panics

	// Mode-scoped work: live first (the bulk of traffic), then test. One
	// mode's errors do not gate the other — they share nothing at the
	// DB level once the RLS predicate splits them.
	for _, live := range []bool{true, false} {
		s.runBillingCycleForMode(ctx, live, &panics)
	}

	duration := time.Since(start)
	recordBillingCycleDuration(duration.Seconds())

	// Cross-mode cleanup: TxBypass DELETEs that are mode-agnostic by design
	// (idempotency keys and sign-in throttle rows expire regardless of
	// mode). Running these once saves DB round-trips
	// per tick.
	s.runCrossModeCleanup(ctx, &panics)
	panics.Repanic()
}

// runBillingCycleForMode runs a single mode's half-cycle, in the step order
// below: reconcile → auto-charge retry → bill → expire credits → withdraw
// abandoned top-ups → report unpriced usage.
// Called twice per tick — once with ctx livemode=true, once with
// livemode=false. Logs are tagged with the mode so operators can distinguish
// partitions.
//
// There is NO scheduled "approaching-due"/reminder step here, and never has
// been: a payment reminder is the operator's (AttentionActionSendReminder).
//
// Each step runs under panics' guard (see runBillingTick). live is the only
// source of the mode: every step reads it off ctx, set here.
func (s *Scheduler) runBillingCycleForMode(ctx context.Context, live bool, panics *scheduler.Panics) {
	ctx = postgres.WithLivemode(ctx, live)

	mode := "live"
	if !live {
		mode = "test"
	}

	// Run the recovery reconcilers in their fixed order (s.reconcilers). Each
	// finds, from what the database holds, rows whose work after a commit is
	// missing or failed, and does that work again; doing it twice is safe.
	// payment_unknown runs before auto-charge below, so a charge whose result
	// was unknown and that in fact succeeded is marked paid before anything
	// charges the invoice again.
	// runReconcilers logs each and records its sweep metric.
	runReconcilers(ctx, mode, s.reconcilers(), s.batch, panics)

	// 0. Collect queued invoices: apply credit to a usage invoice, settle one
	// that owes nothing, charge an operator's invoice to the card, or email the
	// invoice once (a usage invoice credit leaves due, or no card). Visits every queued invoice, page by page, so the ones that stay
	// queued never hold back the rest. The engine logs the sweep summary; it
	// stamps liveness each time it reads a page of invoices, before working it.
	func() {
		defer panics.Guard("step", "auto_charge_retry", "mode", mode)
		chargeRetried, chargeErrs := s.engine.RetryPendingCharges(ctx, s.batch, s.onRun)
		for i := 0; i < chargeRetried; i++ {
			recordAutoChargeRetry("succeeded")
		}
		for _, e := range chargeErrs {
			slog.Error("auto-charge retry error", "mode", mode, "error", e)
			recordAutoChargeRetry("failed")
		}
	}()

	// 1. Billing cycle: bill every due sub before moving on. The run can
	// outlast the interval (thousands of subs due on the 1st, each collected
	// from credit inline), so it stamps this replica's liveness after every
	// page. The
	// stamp normally fires between ticks, and the scheduler-stalled alert
	// (hardcount_scheduler_last_run_timestamp_seconds) and the /health/ready
	// body report it stale once it is 2x the interval old.
	//
	// A subscription whose bill panics is saved as failed, the run bills the
	// rest, and RunCycle then raises the panic again (drainDue). This step's
	// metrics below are then not recorded for that mode.
	func() {
		defer panics.Guard("step", "billing_cycle", "mode", mode)
		generated, errs := s.engine.RunCycle(ctx, s.batch, s.onRun)
		// Record the cycle execution + its invoice count. Per-mode (live, then
		// test), so billing_cycles_total counts mode-passes and invoices_generated
		// accumulates the per-mode totals. Recorded unconditionally — a run with
		// errors still ran and may have generated some invoices; the error counter
		// (below) is the separate failure signal.
		recordBillingCycle(generated)
		if len(errs) > 0 {
			slog.Error("billing cycle completed with errors",
				"mode", mode,
				"generated", generated,
				"errors", len(errs),
			)
			for _, err := range errs {
				slog.Error("billing cycle error", "mode", mode, "error", err)
				recordBillingCycleError()
			}
		} else if generated > 0 {
			slog.Info("billing cycle completed", "mode", mode, "generated", generated)
		}
	}()

	// 2. Credit expiry sweep
	if s.credits != nil {
		func() {
			defer panics.Guard("step", "credit_expiry", "mode", mode)
			expired, cErrs := s.credits.ExpireCredits(ctx)
			for _, e := range cErrs {
				slog.Error("credit expiry error", "mode", mode, "error", e)
			}
			if expired > 0 {
				slog.Info("credits expired", "mode", mode, "count", expired)
			}
		}()
	}

	// 3. Withdraw the top-ups customers started and left unpaid.
	if s.topupWithdrawer != nil {
		func() {
			defer panics.Guard("step", "topup_withdrawal", "mode", mode)
			withdrawn, wErrs := s.topupWithdrawer.WithdrawAbandonedTopups(ctx, s.batch)
			for _, e := range wErrs {
				slog.Error("top-up withdrawal error", "mode", mode, "error", e)
			}
			if withdrawn > 0 {
				slog.Info("abandoned top-ups withdrawn", "mode", mode, "count", withdrawn)
			}
		}()
	}

	// 4. Report the usage no price bills that arrived in the hours since
	// each account's last report (usage.unpriced).
	if s.unpricedReporter != nil {
		func() {
			defer panics.Guard("step", "unpriced_usage_report", "mode", mode)
			queued, uErrs := s.unpricedReporter.ReportUnpricedUsage(ctx)
			for _, e := range uErrs {
				slog.Error("unpriced usage report error", "mode", mode, "error", e)
			}
			if queued > 0 {
				slog.Info("unpriced usage reported", "mode", mode, "events", queued)
			}
		}()
	}
}

// cleanupBudget bounds one cleanup step of a tick: the batches it deletes until
// nothing is left.
const cleanupBudget = 5 * time.Minute

// runCrossModeCleanup runs the mode-agnostic cleanup steps exactly once per
// tick. These operate via TxBypass DELETEs that intentionally ignore livemode
// (an expired idempotency key is expired regardless
// of which partition it belonged to), so fanning out would just double the
// DB round-trips for no additional work. Each step has cleanupBudget, and what
// it deleted by then stays deleted.
func (s *Scheduler) runCrossModeCleanup(ctx context.Context, panics *scheduler.Panics) {
	// Idempotency key cleanup (expires_at < now, default 24h retention).
	// Prevents unbounded growth of idempotency_keys, which would slow every
	// cache lookup as the B-tree deepens.
	if s.idempotencyClean != nil {
		func() {
			defer panics.Guard("step", "idempotency_cleanup")
			ctx, cancel := run.Limit(ctx, cleanupBudget)
			defer cancel()
			cleaned, err := s.idempotencyClean.Cleanup(ctx)
			if err != nil {
				slog.Error("idempotency cleanup error", "error", err)
			}
			if cleaned > 0 {
				slog.Info("expired idempotency keys cleaned up", "count", cleaned)
				recordScheduledCleanup("idempotency_keys", cleaned)
			}
		}()
	}

	// 5. Delete sign-in throttle rows nothing reads any more: no attempt for
	// a day, no sign-in block still in force, and no sign-in from that
	// browser for 180 days.
	if s.loginThrottle != nil {
		func() {
			defer panics.Guard("step", "login_throttle_cleanup")
			ctx, cancel := run.Limit(ctx, cleanupBudget)
			defer cancel()
			cleaned, err := s.loginThrottle.Cleanup(ctx)
			if err != nil {
				slog.Error("login throttle cleanup error", "error", err)
			}
			if cleaned > 0 {
				slog.Info("old sign-in throttle rows cleaned up", "count", cleaned)
				recordScheduledCleanup("login_throttle", cleaned)
			}
		}()
	}
}
