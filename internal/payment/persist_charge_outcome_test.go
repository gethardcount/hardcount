package payment

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// flakyUpdater embeds the full mock InvoiceUpdater and fails the first N
// StampChargeRefused calls, so the load-bearing-write retry can be exercised.
type flakyUpdater struct {
	*mockInvoiceUpdater
	failFirst int
	calls     int
}

func (f *flakyUpdater) StampChargeRefused(ctx context.Context, tenantID, id string, attemptSeq int64, reason string) (domain.Invoice, bool, error) {
	f.calls++
	if f.calls <= f.failFirst {
		return domain.Invoice{}, false, errors.New("transient db blip")
	}
	return f.mockInvoiceUpdater.StampChargeRefused(ctx, tenantID, id, attemptSeq, reason)
}

// TestStampRefusedWithRetry: a definite failure with no PaymentIntent
// is saved with a bounded retry, so a transient failure is retried, and a
// permanent failure surfaces (so the caller logs loud) rather than being
// silently dropped.
func TestStampRefusedWithRetry(t *testing.T) {
	inv := domain.Invoice{ID: "inv_1", TenantID: "t1"}

	t.Run("recovers after transient failures", func(t *testing.T) {
		base := newMockInvoiceUpdater()
		base.invoices["inv_1"] = inv
		f := &flakyUpdater{mockInvoiceUpdater: base, failFirst: 2}

		_, applied, err := stampRefusedWithRetry(context.Background(), f, "t1", inv, "stripe not configured")
		if err != nil || !applied {
			t.Fatalf("expected recovery after retries, got applied=%v err=%v", applied, err)
		}
		if f.calls != 3 {
			t.Fatalf("calls = %d, want 3 (2 fail + 1 success)", f.calls)
		}
		if base.invoices["inv_1"].PaymentStatus != domain.PaymentFailed {
			t.Fatalf("payment_status not persisted on recovery: %q", base.invoices["inv_1"].PaymentStatus)
		}
	})

	t.Run("fails loud after exhausting retries", func(t *testing.T) {
		base := newMockInvoiceUpdater()
		base.invoices["inv_1"] = inv
		f := &flakyUpdater{mockInvoiceUpdater: base, failFirst: 99}

		_, _, err := stampRefusedWithRetry(context.Background(), f, "t1", inv, "stripe not configured")
		if err == nil {
			t.Fatal("expected an error after exhausting retries so the caller fails loud, got nil")
		}
		if f.calls != 3 {
			t.Fatalf("calls = %d, want 3 attempts", f.calls)
		}
	})

	t.Run("a refused stamp is a result, not a failure to retry", func(t *testing.T) {
		base := newMockInvoiceUpdater()
		moved := inv
		moved.ChargeAttemptSeq = 1 // an outcome was recorded during the call
		moved.PaymentStatus = domain.PaymentFailed
		moved.StripePaymentIntentID = "pi_1"
		base.invoices["inv_1"] = moved
		f := &flakyUpdater{mockInvoiceUpdater: base}

		got, applied, err := stampRefusedWithRetry(context.Background(), f, "t1", inv, "stripe not configured")
		if err != nil || applied {
			t.Fatalf("applied=%v err=%v, want a refused stamp with no error", applied, err)
		}
		if f.calls != 1 {
			t.Fatalf("calls = %d, want 1 — a refusal must not be retried", f.calls)
		}
		if got.PaymentStatus != domain.PaymentFailed || got.StripePaymentIntentID != "pi_1" {
			t.Fatalf("returned %s/%q, want the recorded failed/pi_1", got.PaymentStatus, got.StripePaymentIntentID)
		}
	})
}

// ctxCheckingUpdater fails the stamp the way the real store does when the ctx
// it is handed is already done: BeginTx refuses before reaching the database.
type ctxCheckingUpdater struct {
	*mockInvoiceUpdater
}

func (f *ctxCheckingUpdater) StampChargeRefused(ctx context.Context, tenantID, id string, attemptSeq int64, reason string) (domain.Invoice, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Invoice{}, false, err
	}
	return f.mockInvoiceUpdater.StampChargeRefused(ctx, tenantID, id, attemptSeq, reason)
}

// TestStampRefused_CallerCancelledLeavesInvoiceReplayable: the save
// writes on the ctx it is handed, so on a cancelled caller ctx the stamp does
// not land and the invoice stays at the same charge_attempt_seq.
func TestStampRefused_CallerCancelledLeavesInvoiceReplayable(t *testing.T) {
	base := newMockInvoiceUpdater()
	inv := domain.Invoice{ID: "inv_1", TenantID: "t1", PaymentStatus: domain.PaymentPending}
	base.invoices["inv_1"] = inv
	f := &ctxCheckingUpdater{mockInvoiceUpdater: base}

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-ctx.Done()

	if _, _, err := stampRefusedWithRetry(ctx, f, "t1", inv, "stripe not configured"); err == nil {
		t.Fatal("stamp landed on a cancelled caller ctx; want it dropped so the invoice stays replayable")
	}
	if got := base.invoices["inv_1"]; got.PaymentStatus != domain.PaymentPending || got.ChargeAttemptSeq != 0 {
		t.Fatalf("row moved to %s/seq %d; want pending/seq 0 so the same idempotency key is rebuilt", got.PaymentStatus, got.ChargeAttemptSeq)
	}
}

// lostCommitReplyUpdater applies the first stamp and then reports an error,
// as when the server commits but the connection drops before the reply.
type lostCommitReplyUpdater struct {
	*mockInvoiceUpdater
	calls int
}

func (f *lostCommitReplyUpdater) StampChargeRefused(ctx context.Context, tenantID, id string, attemptSeq int64, reason string) (domain.Invoice, bool, error) {
	f.calls++
	got, applied, err := f.mockInvoiceUpdater.StampChargeRefused(ctx, tenantID, id, attemptSeq, reason)
	if f.calls == 1 {
		return domain.Invoice{}, false, errors.New("driver: bad connection")
	}
	return got, applied, err
}

// The retry after a lost commit reply is refused by the first attempt's own
// seq bump. That is this attempt's write, not another payment's: it must
// count as applied.
func TestStampRefused_LostCommitReplyCountsAsApplied(t *testing.T) {
	base := newMockInvoiceUpdater()
	inv := domain.Invoice{ID: "inv_1", TenantID: "t1", PaymentStatus: domain.PaymentPending, ChargeAttemptSeq: 2}
	base.invoices["inv_1"] = inv
	f := &lostCommitReplyUpdater{mockInvoiceUpdater: base}

	got, applied, err := stampRefusedWithRetry(context.Background(), f, "t1", inv, "stripe not configured")
	if err != nil || !applied {
		t.Fatalf("applied=%v err=%v, want applied — the row holds this attempt's own outcome", applied, err)
	}
	if f.calls != 2 || got.PaymentStatus != domain.PaymentFailed || got.ChargeAttemptSeq != 3 {
		t.Fatalf("calls=%d row=%s/seq %d, want 2 calls and failed/seq 3", f.calls, got.PaymentStatus, got.ChargeAttemptSeq)
	}
}

// A decline must be recorded even when the caller has gone away, so the first
// try runs on an ended context. settleFailed detaches from it.
func TestRetryWrite_FirstTryRunsOnAnEndedContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tries := 0
	err := retryWrite(ctx, func(int) error { tries++; return errors.New("db down") })
	if tries != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("tries = %d, err = %v; want one try, then stopped by the context", tries, err)
	}
}

// A create Stripe refused has no PaymentIntent, and the invoice may still name
// the one an earlier charge declined. The refusal gets its own attempt row and
// leaves the earlier one alone.
func TestChargeInvoice_CreateRefusedLeavesTheEarlierAttempt(t *testing.T) {
	inv := pendingSnapshot()
	inv.PaymentStatus, inv.StripePaymentIntentID = domain.PaymentFailed, "pi_old"
	invoices := newMockInvoiceUpdater()
	invoices.invoices[inv.ID] = inv
	old := domain.InvoiceChargeAttempt{InvoiceID: inv.ID, StripePaymentIntentID: "pi_old", Outcome: domain.ChargeAttemptFailed, ProviderReason: "declined before"}
	invoices.chargeAttempts = []domain.InvoiceChargeAttempt{old}
	withCannedStripe(t, http.StatusBadRequest, stripeBadParam)
	s := NewStripe(NewLiveStripeClient(NewStripeClients(fixedCreds{})), invoices, newMockWebhookStore(), nil)

	if _, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", inv, testHold, "cus_stripe", "pm_test"); err == nil {
		t.Fatal("charge succeeded, want the refusal")
	}
	rows := invoices.chargeAttempts
	if len(rows) != 2 || rows[0] != old || rows[1].StripePaymentIntentID != "" || rows[1].Outcome != domain.ChargeAttemptFailed {
		t.Errorf("attempt rows %+v, want the earlier one unchanged and a new failed one with no PaymentIntent", rows)
	}
}
