package creditnote_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Marking one failed refund as returned another way many times at once, when
// each has its transaction and the pool has no connection left: one marks it,
// and each of the others ends its transaction before it reads what the refund
// has become.
func TestPoolConnections_OneRefundMarkedManyTimesAtOnce(t *testing.T) {
	const marks = 4
	db := testutil.SetupTestDB(t)
	admin := testutil.AdminPool(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 20*time.Second)
	defer cancel()
	tenantID := testutil.CreateTestTenant(t, db, "Pool Marks")
	_, inv := seedInvoiceForCN(t, db, tenantID, "pool-marks", domain.InvoicePaid, domain.PaymentSucceeded, "pi_pool_marks")
	store := creditnote.NewPostgresStore(db)
	invStore := invoice.NewPostgresStore(db)
	svc := creditnote.NewService(store, invStore, &keyRecordingRefunder{err: outcomeRefundErr{}})
	svc.SetStripeRefundRecording(store, invStore, nil)
	svc.SetNumberGenerator(&seqNumbers{prefix: "POOLMARKS"})
	cn, err := svc.CreateRefund(ctx, tenantID, creditnote.RefundInput{InvoiceID: inv.ID, Reason: "requested_by_customer"})
	if err != nil || cn.RefundStatus != domain.RefundFailed {
		t.Fatalf("refund: %s, %v; want a failed one", cn.RefundStatus, err)
	}

	held, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Rollback() })
	if err := store.LockInvoiceTx(ctx, held, tenantID, inv.ID); err != nil {
		t.Fatal(err)
	}
	answers := make(chan error, marks)
	for range marks {
		go func() {
			_, err := svc.MarkRefundReturnedAnotherWay(ctx, tenantID, cn.ID)
			answers <- err
		}()
	}
	testutil.WaitForLockWaiters(t, ctx, admin, "pg_advisory_xact_lock", marks)
	db.Pool.SetMaxOpenConns(marks - 1)
	t.Cleanup(func() { db.Pool.SetMaxOpenConns(0) })
	_ = held.Rollback()
	marked := 0
	for i := range marks {
		select {
		case err := <-answers:
			if err == nil {
				marked++
			} else if !errors.Is(err, errs.ErrInvalidState) {
				t.Errorf("mark: %v, want the refusal of a marked refund", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%d of %d marks answered in 10 s", i, marks)
		}
	}
	if marked != 1 {
		t.Errorf("%d marks answered with the note, want 1", marked)
	}
}
