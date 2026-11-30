package billing

import (
	"context"
	"log/slog"

	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// Reconciler is one recovery sweep. Every tick it finds the rows whose work
// after a commit (a tax commit, a reversal, a charge result, a dunning run)
// is missing or failed, and does that work again; doing it twice is safe.
// Reconcile returns (advanced, errs): advanced counts rows whose work was
// done. A per-row error is collected and never stops the batch, and the same
// row may come back next tick.
//
// The condition a sweep finds its rows by must survive the crash it recovers
// from. Two shapes do, and a third does not:
//
//  1. Structural: the missing work is itself the condition; nothing marks
//     the row. tax_commit (has tax_calculation_id, no tax_transaction_id),
//     tax_reversal (voided, tax_transaction_id set, tax_reversed_at IS
//     NULL), dunning_backfill (finalized and failed, with
//     NOT EXISTS a dunning run). Strongest: nothing had to be written for
//     the row to be found.
//
//  2. Marker in the same transaction: a flag written in the same transaction
//     as the work it records, so it cannot be missing while the work is
//     owed. tax_retry's tax_status and tax_error_code are set on the invoice
//     struct before its INSERT; cn_tax_reversal's tax_reversal_pending is set
//     by the statement that issues the credit note. Equally safe: no partial
//     state can exist, so there is nothing for a backstop to catch.
//
//  3. Marker written later: a separate write after the work's transaction
//     committed, so it can fail on its own and leave the row unfound. Not
//     enough alone: pair it with a structural condition. No sweep has this
//     shape.
//
// A new sweep says which shape it is. If it is shape 3, the structural
// condition is required.
//
// Known limits, on purpose:
//   - tax_commit's condition ends when the Stripe Tax calculation expires (90
//     days after it is made; nothing can commit it later).
//   - tax_reversal and cn_tax_reversal have none: an owed reversal stays
//     listed until it is made.
//   - payment_unknown also finds a charge whose result was lost, by a marker
//     of shape 2: the charge saves its PaymentIntent on the invoice as an
//     unknown outcome, in its own commit, before the confirm that moves money
//     (ADR-137). That outlives a crash or a dead context, and the sweep reads
//     every such PaymentIntent by id. The auto-charge retry's idempotency
//     key cannot find a lost charge: another charge kind, a changed card or
//     a pruned key goes around it (#976).
//
// The interface has one work method (Reconcile), not separate find and do
// steps, so that the obligation queue planned in ADR-062 (the sweeps' work
// moved onto the generalised webhook_outbox and done by one worker) is one
// more Reconciler in s.reconcilers(). It reuses the driver below, the leader
// gate (only the replica leading billing runs it), the per-mode run (live,
// then test), the logging and the metric. Separate find and do steps would be
// thrown away when that queue replaces the per-sweep scans.
type Reconciler interface {
	Name() string
	Reconcile(ctx context.Context, batch int) (int, []error)
}

// reconcilerFunc wraps an existing RetryPendingX or Run method as a named
// Reconciler. It adds a name and nothing else: the work and the query that
// finds its rows stay in their own service or store, with their comments.
type reconcilerFunc struct {
	name string
	fn   func(ctx context.Context, batch int) (int, []error)
}

func (r reconcilerFunc) Name() string { return r.name }
func (r reconcilerFunc) Reconcile(ctx context.Context, batch int) (int, []error) {
	return r.fn(ctx, batch)
}

// reconcilers returns the wired (non-nil) recovery sweeps in the order a tick
// runs them. The order matters, and a test asserts it:
//   - payment_unknown runs first, so a charge whose result was unknown and
//     that in fact succeeded is marked paid before the auto-charge retry
//     considers charging again;
//   - the tax sweeps run before auto-charge, so an invoice they finalize is
//     charged in the same tick, not the next.
func (s *Scheduler) reconcilers() []Reconciler {
	var rs []Reconciler
	if s.paymentReconciler != nil {
		// payment_unknown reads charge results from Stripe (succeeded, failed
		// or still in flight); it does not redo local work that failed. It
		// first releases stale charge holds, the claims of chargers that are
		// gone (ADR-127), so an invoice it releases is charged by the
		// auto-charge retry later in the same tick. It runs through this
		// driver only for the shared log line and metric. It never moves to
		// the obligation queue (ADR-062, the planned single worker for owed
		// local work): the result it needs is at Stripe.
		rs = append(rs, reconcilerFunc{"payment_unknown", s.paymentReconciler.Run})
	}
	if s.taxRetrier != nil {
		rs = append(rs,
			reconcilerFunc{"tax_retry", s.taxRetrier.RetryPendingTax},
			reconcilerFunc{"tax_commit", s.taxRetrier.RetryPendingTaxCommit},
			reconcilerFunc{"tax_reversal", s.taxRetrier.RetryPendingTaxReversal},
		)
	}
	if s.cnTaxReversals != nil {
		rs = append(rs, reconcilerFunc{"cn_tax_reversal", s.cnTaxReversals.RetryPendingCreditNoteTaxReversal})
	}
	if s.engine != nil {
		// dunning_backfill starts dunning (the idempotent StartDunning) for
		// invoices SettleFailed left failed with no dunning run: a crash after
		// its commit, or StartDunning's retries used up. It runs last, though
		// its place does not matter: the invoice has already failed, so no
		// earlier sweep touches it. StartDunning stays out of SettleFailed's
		// transaction on purpose: there it would hold the invoice row FOR
		// UPDATE through StartDunning's ~600ms retry sleep and a read of the
		// dunning policy from another domain.
		rs = append(rs, reconcilerFunc{"dunning_backfill", s.engine.EnrollFailedWithoutDunning})
	}
	return rs
}

// runReconcilers runs each sweep in order on the caller's ctx: the tick of
// the replica that leads billing, set to one livemode (live or test).
// Each sweep records its sweep metric every tick, logs one summary line when
// it advanced a row or had errors, and logs each per-row error. A per-row
// error never stops the batch or the next sweep.
//
// A sweep that panics stops, and its metric is not recorded. The next sweep
// still runs, and panics keeps the panic for the caller, which raises it
// again after the rest of the tick has run.
func runReconcilers(ctx context.Context, mode string, rs []Reconciler, batch int, panics *scheduler.Panics) {
	for _, r := range rs {
		if r == nil {
			continue
		}
		func() {
			defer panics.Guard("step", r.Name(), "mode", mode)
			n, errs := r.Reconcile(ctx, batch)
			if n > 0 || len(errs) > 0 {
				slog.Info("reconciler swept", "reconciler", r.Name(), "mode", mode, "advanced", n, "errors", len(errs))
			}
			for _, e := range errs {
				slog.Error("reconciler error", "reconciler", r.Name(), "mode", mode, "error", e)
			}
			recordReconcilerSweep(r.Name(), mode, n, len(errs))
		}()
	}
}
