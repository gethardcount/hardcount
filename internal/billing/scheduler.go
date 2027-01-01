package billing

import (
	"context"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/leader"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// CreditExpirer writes off what is left of expired grants. *credit.Service
// implements it.
type CreditExpirer interface {
	ExpireCredits(ctx context.Context) (int, []error)
}

// TaxTransactionRetrier does tax work at Stripe again that failed or never
// ran. Each method returns how many invoices it finished, and an error for
// each that failed; one failure does not stop the others. *invoice.Service
// implements it.
type TaxTransactionRetrier interface {
	// RetryPendingTaxCommit records the tax of issued invoices at Stripe:
	// those with a tax calculation and no saved transaction. Either the commit
	// failed, or Stripe made the transaction and its ID was not saved, which a
	// later void needs.
	//
	// It cannot record the tax twice. Stripe answers a repeat with the first
	// transaction, or refuses it, and then the provider looks that transaction
	// up and uses it. It stops when the calculation has expired.
	RetryPendingTaxCommit(ctx context.Context, batch int) (int, []error)
	// RetryPendingTaxReversal reverses the tax of voided invoices whose
	// reversal failed. Until then Stripe reports tax as collected on an
	// invoice that was voided.
	//
	// It cannot reverse twice. Stripe refuses a second reversal with the same
	// reference, and then the provider looks the first one up and uses it.
	//
	// An invoice written off as uncollectible keeps its tax, so it is not
	// listed (ADR-111).
	RetryPendingTaxReversal(ctx context.Context, batch int) (int, []error)
}

// CreditNoteTaxReversalRetrier reverses, at Stripe, the tax of issued credit
// notes that still owe it (tax_reversal_pending). *creditnote.Service
// implements it.
type CreditNoteTaxReversalRetrier interface {
	RetryPendingCreditNoteTaxReversal(ctx context.Context, batch int) (int, []error)
}

// TopupWithdrawer withdraws top-ups that customers started from their cost
// page and did not pay (domain.CustomerTopupAbandonAfter). *invoice.Service
// implements it.
type TopupWithdrawer interface {
	WithdrawAbandonedTopups(ctx context.Context, batch int) (int, []error)
}

// UnpricedReporter queues the hourly usage.unpriced event.
// *usage.UnpricedReporter implements it.
type UnpricedReporter interface {
	ReportUnpricedUsage(ctx context.Context) (int, []error)
}

// IdempotencyCleaner deletes expired idempotency keys.
type IdempotencyCleaner interface {
	Cleanup(ctx context.Context) (int, error)
}

// LoginThrottleCleaner deletes sign-in throttle rows that nothing reads any
// more (user.LoginThrottle).
type LoginThrottleCleaner interface {
	Cleanup(ctx context.Context) (int, error)
}

// PaymentReconciler asks Stripe what became of each charge whose result is
// unknown, and saves the answer. *payment.Reconciler implements it.
type PaymentReconciler interface {
	Run(ctx context.Context, limit int) (int, []error)
}

// Scheduler runs the billing job at an interval.
type Scheduler struct {
	engine            *Engine
	credits           CreditExpirer
	idempotencyClean  IdempotencyCleaner
	loginThrottle     LoginThrottleCleaner
	taxTransactions   TaxTransactionRetrier
	cnTaxReversals    CreditNoteTaxReversalRetrier
	paymentReconciler PaymentReconciler
	topupWithdrawer   TopupWithdrawer
	unpricedReporter  UnpricedReporter
	gate              leader.Gate
	interval          time.Duration
	batch             int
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

// SetIdempotencyCleaner sets the cleanup of idempotency keys. Every API call
// that changes something adds a row, so without it the table grows without end
// and lookups get slower.
func (s *Scheduler) SetIdempotencyCleaner(cleaner IdempotencyCleaner) {
	s.idempotencyClean = cleaner
}

// SetLoginThrottleCleaner sets the cleanup of the sign-in throttle. Every
// email and address that tries to sign in adds a row, with or without an
// account.
func (s *Scheduler) SetLoginThrottleCleaner(cleaner LoginThrottleCleaner) {
	s.loginThrottle = cleaner
}

// SetTaxTransactionRetrier sets the tax_commit and tax_reversal jobs. Without
// it, one that failed is never made.
func (s *Scheduler) SetTaxTransactionRetrier(r TaxTransactionRetrier) {
	s.taxTransactions = r
}

// SetCreditNoteTaxReversalRetrier sets the job that makes the tax reversals
// credit notes still owe. Without it, one that failed is never made, and the
// tenant pays tax on money it gave back.
func (s *Scheduler) SetCreditNoteTaxReversalRetrier(r CreditNoteTaxReversalRetrier) {
	s.cnTaxReversals = r
}

// SetPaymentReconciler sets the job that finds out what became of charges with
// an unknown result.
func (s *Scheduler) SetPaymentReconciler(r PaymentReconciler) {
	s.paymentReconciler = r
}

// SetTopupWithdrawer sets the withdrawal of unpaid top-ups. Without it each
// stays an unpaid draft for good.
func (s *Scheduler) SetTopupWithdrawer(w TopupWithdrawer) {
	s.topupWithdrawer = w
}

// SetUnpricedReporter sets what sends usage.unpriced. Without it the event is
// never sent.
func (s *Scheduler) SetUnpricedReporter(r UnpricedReporter) {
	s.unpricedReporter = r
}

// SetGate sets the gate that lets only one server run the billing job
// (ADR-114). Start refuses to run without one, because two at once could bill
// twice.
func (s *Scheduler) SetGate(gate leader.Gate) {
	s.gate = gate
}

// Start runs the billing job until ctx is canceled, on one server at a time
// (ADR-114).
func (s *Scheduler) Start(ctx context.Context) {
	if s.gate == nil {
		slog.ErrorContext(ctx, "billing scheduler: no leader gate wired — refusing to start ungated")
		return
	}
	slog.InfoContext(ctx, "billing scheduler started",
		"interval", s.interval.String(),
		"batch_size", s.batch,
	)
	scheduler.Run(ctx, leader.RoleBilling, s.interval, s.gate, s.runBillingTick)
}

// runBillingTick runs the billing job once: for live mode, then for test mode,
// then the cleanups that have no mode. Each mode's work runs with that mode on
// ctx, because row-level security shows a transaction only the rows of its
// mode.
//
// A step that panics does not stop the other steps, so one bad row cannot stop
// the billing of every tenant. The first panic is raised again at the end. The
// run then counts as panicked (hardcount_leader_lease_lost_total), which
// alerts the operator.
func (s *Scheduler) runBillingTick(ctx context.Context) {
	start := time.Now() //nolint:forbidigo // wall-clock: measures how long the tick took
	var panics scheduler.Panics

	// Live mode first. An error in one mode does not stop the other.
	for _, livemode := range []bool{true, false} {
		s.runBillingCycleForMode(ctx, livemode, &panics)
	}

	duration := time.Since(start)
	recordBillingCycleDuration(duration.Seconds())

	// Clean up once for both modes: an expired key or throttle row is expired
	// in either.
	s.runCrossModeCleanup(ctx, &panics)
	panics.Repanic()
}

// runBillingCycleForMode does one mode's work, in this order: finish what
// failed earlier, collect queued invoices, bill what is due, expire credit,
// withdraw unpaid top-ups, report unpriced usage.
//
// Every step reads the mode from ctx, which is set here. None sends a payment
// reminder: the operator does that.
func (s *Scheduler) runBillingCycleForMode(ctx context.Context, livemode bool, panics *scheduler.Panics) {
	ctx = postgres.WithLivemode(ctx, livemode)

	mode := domain.ModeName(livemode)

	// Do again what failed earlier. This comes before the charges below, so an
	// invoice whose charge had an unknown result and did succeed is marked
	// paid first.
	runReconcilers(ctx, mode, s.reconcilers(), s.batch, panics)

	// Collect the queued invoices. s.batch is only the page size: all of them
	// are tried, so those that stay queued do not hold up the rest. The engine
	// logs the summary.
	func() {
		defer panics.Guard("step", "auto_charge_retry", "mode", mode)
		collected, collectErrs := s.engine.CollectQueuedInvoices(ctx, s.batch)
		for i := 0; i < collected; i++ {
			recordAutoChargeRetry("succeeded")
		}
		for _, e := range collectErrs {
			slog.ErrorContext(ctx, "auto-charge retry error", "mode", mode, "error", e)
			recordAutoChargeRetry("failed")
		}
	}()

	// Bill every subscription that is due. This can take longer than the job's
	// interval, as on the 1st of a month.
	//
	// If billing one subscription panics, its failure is saved, the rest are
	// billed, and RunCycle then panics. The metrics below are not recorded in
	// that case.
	func() {
		defer panics.Guard("step", "billing_cycle", "mode", mode)
		generated, errs := s.engine.RunCycle(ctx, s.batch)
		// Count the run also when it had errors: it may still have written
		// invoices. Errors have their own counter.
		recordBillingCycle(generated)
		if len(errs) > 0 {
			slog.ErrorContext(ctx, "billing cycle completed with errors",
				"mode", mode,
				"generated", generated,
				"errors", len(errs),
			)
			for _, err := range errs {
				slog.ErrorContext(ctx, "billing cycle error", "mode", mode, "error", err)
				recordBillingCycleError()
			}
		} else if generated > 0 {
			slog.InfoContext(ctx, "billing cycle completed", "mode", mode, "generated", generated)
		}
	}()

	// Write off what is left of expired grants.
	if s.credits != nil {
		func() {
			defer panics.Guard("step", "credit_expiry", "mode", mode)
			expired, cErrs := s.credits.ExpireCredits(ctx)
			for _, e := range cErrs {
				slog.ErrorContext(ctx, "credit expiry error", "mode", mode, "error", e)
			}
			if expired > 0 {
				slog.InfoContext(ctx, "credits expired", "mode", mode, "count", expired)
			}
		}()
	}

	// Withdraw the top-ups customers started and did not pay.
	if s.topupWithdrawer != nil {
		func() {
			defer panics.Guard("step", "topup_withdrawal", "mode", mode)
			withdrawn, wErrs := s.topupWithdrawer.WithdrawAbandonedTopups(ctx, s.batch)
			for _, e := range wErrs {
				slog.ErrorContext(ctx, "top-up withdrawal error", "mode", mode, "error", e)
			}
			if withdrawn > 0 {
				slog.InfoContext(ctx, "abandoned top-ups withdrawn", "mode", mode, "count", withdrawn)
			}
		}()
	}

	// Report usage that no price bills and that arrived since each account's
	// last report.
	if s.unpricedReporter != nil {
		func() {
			defer panics.Guard("step", "unpriced_usage_report", "mode", mode)
			queued, uErrs := s.unpricedReporter.ReportUnpricedUsage(ctx)
			for _, e := range uErrs {
				slog.ErrorContext(ctx, "unpriced usage report error", "mode", mode, "error", e)
			}
			if queued > 0 {
				slog.InfoContext(ctx, "unpriced usage reported", "mode", mode, "events", queued)
			}
		}()
	}
}

// cleanupBudget is the time one cleanup may take. What it deleted by then
// stays deleted.
const cleanupBudget = 5 * time.Minute

// runCrossModeCleanup runs the cleanups that are the same for both modes,
// once.
func (s *Scheduler) runCrossModeCleanup(ctx context.Context, panics *scheduler.Panics) {
	// Delete expired idempotency keys (SetIdempotencyCleaner).
	if s.idempotencyClean != nil {
		func() {
			defer panics.Guard("step", "idempotency_cleanup")
			ctx, cancel := run.Limit(ctx, cleanupBudget)
			defer cancel()
			cleaned, err := s.idempotencyClean.Cleanup(ctx)
			if err != nil {
				slog.ErrorContext(ctx, "idempotency cleanup error", "error", err)
			}
			if cleaned > 0 {
				slog.InfoContext(ctx, "expired idempotency keys cleaned up", "count", cleaned)
				recordScheduledCleanup("idempotency_keys", cleaned)
			}
		}()
	}

	// Delete sign-in throttle rows nothing reads any more: no attempt for a
	// day, no block in force, and no sign-in from that browser for 180 days.
	if s.loginThrottle != nil {
		func() {
			defer panics.Guard("step", "login_throttle_cleanup")
			ctx, cancel := run.Limit(ctx, cleanupBudget)
			defer cancel()
			cleaned, err := s.loginThrottle.Cleanup(ctx)
			if err != nil {
				slog.ErrorContext(ctx, "login throttle cleanup error", "error", err)
			}
			if cleaned > 0 {
				slog.InfoContext(ctx, "old sign-in throttle rows cleaned up", "count", cleaned)
				recordScheduledCleanup("login_throttle", cleaned)
			}
		}()
	}
}
