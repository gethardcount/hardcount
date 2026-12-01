package payment_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// A settle whose invoice row stays locked ends with its run and says so, so its
// source reports it again: the next report, after the lock is gone, settles the
// invoice.
func TestSettle_LockedInvoice_EndsAtItsDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		settle func(r *settleRaceRig, ctx context.Context, tenantID string, inv domain.Invoice) error
		want   domain.InvoicePaymentStatus
	}{
		{"succeeded", func(r *settleRaceRig, ctx context.Context, tenantID string, inv domain.Invoice) error {
			return r.stripe.SettleSucceeded(ctx, tenantID, inv, "pi_deadline_ok", inv.AmountDueCents, payment.SourceWebhook)
		}, domain.PaymentSucceeded},
		{"failed", func(r *settleRaceRig, ctx context.Context, tenantID string, inv domain.Invoice) error {
			return r.stripe.SettleFailed(ctx, tenantID, inv, payment.PaymentFailure{PaymentIntentID: "pi_deadline_no", Message: "declined"}, payment.SourceWebhook)
		}, domain.PaymentFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSettleRaceRig(t)
			tenantID, inv := r.seed(t, "settle-deadline-"+tc.name)
			release := testutil.HoldLock(t, testutil.AdminPool(t), `SELECT 1 FROM invoices WHERE id = $1 FOR UPDATE`, inv.ID)

			short, cancel := run.Detach(r.ctx, 300*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.settle(r, short, tenantID, inv) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("settle on a locked invoice: %v, want its deadline", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the settle still waits for the row after 10s, want it ended at its deadline")
			}

			release()
			if err := tc.settle(r, r.ctx, tenantID, inv); err != nil {
				t.Fatalf("settle after the lock is gone: %v", err)
			}
			if got, err := r.invStore.Get(r.ctx, tenantID, inv.ID); err != nil || got.PaymentStatus != tc.want {
				t.Errorf("payment status %s, err %v; want %s", got.PaymentStatus, err, tc.want)
			}
		})
	}
}
