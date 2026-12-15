package billing

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// RunBillingTick runs one billing tick body, as the leader gate does, for the
// external real-Postgres tests (package billing_test).
var RunBillingTick = (*Scheduler).runBillingTick

// NewStripeTaxFake starts a Stripe Tax API double for the external
// real-Postgres tests. See stripeTaxFake.
var NewStripeTaxFake = newStripeTaxFake

// StripeTaxFakeRequest is one calculation request the fake recorded.
type StripeTaxFakeRequest = stripeTaxFakeRequest

// BillFinalOnCancel bills the final invoice of a canceled subscription, for
// the tests that check what that invoice bills. It prices with no transaction
// open, then writes on one, the steps PriceCancelBill and its writer run.
// After the commit it counts the usage the invoice left unpriced, then runs
// CollectFinalInvoice. The invoice is empty when there is nothing to bill.
// Production code has no such method: a cancel bills through PriceCancelBill's
// writer, on the transaction that cancels the subscription (ADR-056, ADR-139).
func (e *Engine) BillFinalOnCancel(ctx context.Context, sub domain.Subscription) (domain.Invoice, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return domain.Invoice{}, err
	}
	unpriced := unpricedUsage{}
	p, err := e.priceFinalOnCancel(ctx, sub, unpriced)
	if err != nil {
		return domain.Invoice{}, err
	}
	var inv domain.Invoice
	if err := e.subs.WithTenantTx(ctx, sub.TenantID, func(tx *sql.Tx) error {
		inv, err = e.writeFinalOnCancel(ctx, tx, sub, p)
		return err
	}); err != nil {
		return domain.Invoice{}, err
	}
	unpriced.record(live)
	if inv.ID != "" {
		e.CollectFinalInvoice(ctx, sub, inv)
	}
	return inv, nil
}

// BillCancelOnTx prices a cancel's bill (PriceCancelBill, at
// canceled.CanceledAt) and runs its writer on tx with canceled as the locked
// row. It is for the tests that drive a cancel's bill on a transaction they
// hold open themselves. The pricing reads run while tx is open, which
// production never does: a cancel prices before its transaction
// (subscription.Service.prepareEnd).
func (e *Engine) BillCancelOnTx(ctx context.Context, tx *sql.Tx, canceled domain.Subscription) (domain.Invoice, func(), error) {
	if canceled.CanceledAt == nil {
		return domain.Invoice{}, nil, errors.New("BillCancelOnTx: the subscription has no canceled_at")
	}
	write, err := e.PriceCancelBill(ctx, canceled, *canceled.CanceledAt)
	if err != nil {
		return domain.Invoice{}, nil, err
	}
	return write(ctx, tx, canceled)
}

// finalizeAuditEmit adapts emitFinalizeAuditTx to the store's audited-create
// callback shape, for the shared-fate test: the store hands back the persisted
// invoice as `out` (with its real ID), and the finalize row audits that.
func (e *Engine) finalizeAuditEmit(ctx context.Context) func(tx *sql.Tx, out domain.Invoice) error {
	return func(tx *sql.Tx, out domain.Invoice) error {
		return e.emitFinalizeAuditTx(ctx, tx, out)
	}
}

// RunCycleWithin is RunCycle with each period's close limited to limit.
func RunCycleWithin(e *Engine, ctx context.Context, limit time.Duration) (int, []error) {
	return e.runCycle(ctx, 50, nil, limit)
}

// CollectQueuedInvoicesWithin is CollectQueuedInvoices with each invoice limited to
// limit.
func CollectQueuedInvoicesWithin(e *Engine, ctx context.Context, limit time.Duration) (int, []error) {
	return e.collectQueuedInvoices(ctx, 50, nil, limit)
}
