package billing

import (
	"context"
	"log/slog"

	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// Reconciler is a job that finds rows whose work after a commit is missing or
// failed, such as a tax commit, a tax reversal or the result of a charge, and
// does it again. Doing it twice must be safe.
//
// Reconcile returns how many rows it finished, and an error for each that
// failed. A failed row does not stop the others, and may come back on the next
// run.
//
// How a job finds its rows must survive the crash it repairs. Two ways do:
//
//   - The missing work is the condition itself. tax_commit finds invoices with
//     a tax_calculation_id and no tax_transaction_id. tax_reversal finds
//     voided invoices with a tax_transaction_id and no tax_reversed_at.
//   - A mark is written in the same transaction as the change that needs the
//     work. A credit note that owes a reversal is issued with
//     tax_reversal_pending set. A charge saves its payment on the invoice, as
//     unknown, before the step that moves money (ADR-137), and payment_unknown
//     asks Stripe about each of those.
//
// A mark written in a later transaction is not enough: a crash in between
// leaves a row that nothing finds.
//
// tax_commit stops trying when Stripe's tax calculation expires, 90 days after
// it was made, because nothing can commit it then. The reversals are tried
// until they are made.
type Reconciler interface {
	Name() string
	Reconcile(ctx context.Context, batch int) (int, []error)
}

// reconcilerFunc is a method of a service, with the name it runs under as a
// Reconciler.
type reconcilerFunc struct {
	name string
	fn   func(ctx context.Context, batch int) (int, []error)
}

func (r reconcilerFunc) Name() string { return r.name }
func (r reconcilerFunc) Reconcile(ctx context.Context, batch int) (int, []error) {
	return r.fn(ctx, batch)
}

// reconcilers returns the jobs that are set, in the order they run.
// payment_unknown must be first. It marks an invoice paid when a charge with
// an unknown result did succeed, before the auto-charge sweep could charge it
// again.
func (s *Scheduler) reconcilers() []Reconciler {
	var rs []Reconciler
	if s.paymentReconciler != nil {
		// payment_unknown does not do failed work again; it asks Stripe what
		// became of a charge. It is a Reconciler to share the log line and the
		// metric.
		rs = append(rs, reconcilerFunc{"payment_unknown", s.paymentReconciler.Run})
	}
	if s.taxTransactions != nil {
		rs = append(rs,
			reconcilerFunc{"tax_commit", s.taxTransactions.RetryPendingTaxCommit},
			reconcilerFunc{"tax_reversal", s.taxTransactions.RetryPendingTaxReversal},
		)
	}
	if s.cnTaxReversals != nil {
		rs = append(rs, reconcilerFunc{"cn_tax_reversal", s.cnTaxReversals.RetryPendingCreditNoteTaxReversal})
	}
	return rs
}

// runReconcilers runs each job in order, in ctx's mode. It counts every run,
// logs a summary when a row was finished or failed, and logs each error. An
// error does not stop the next job.
//
// A job that panics is not counted, and the next ones still run. The caller
// raises the panic again at the end of the billing run.
func runReconcilers(ctx context.Context, mode string, rs []Reconciler, batch int, panics *scheduler.Panics) {
	for _, r := range rs {
		if r == nil {
			continue
		}
		func() {
			defer panics.Guard("step", r.Name(), "mode", mode)
			n, errs := r.Reconcile(ctx, batch)
			if n > 0 || len(errs) > 0 {
				slog.InfoContext(ctx, "reconciler swept", "reconciler", r.Name(), "mode", mode, "advanced", n, "errors", len(errs))
			}
			for _, e := range errs {
				slog.ErrorContext(ctx, "reconciler error", "reconciler", r.Name(), "mode", mode, "error", e)
			}
			recordReconcilerSweep(r.Name(), mode, n, len(errs))
		}()
	}
}
