package creditnote_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// TestRefundMove_TheStoreFollowsTheTable runs every move of a credit note's
// refund status through the guarded write for its mover (for an event, the
// service's webhook write), on the real store, and checks that the write lands exactly when domain.RefundMove allows
// it. The claim's row is not here: Retry refund's lane for failed and pending
// is the claim row, and the claim's SQL compares the exact status the press
// read.
func TestRefundMove_TheStoreFollowsTheTable(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "CN Refund Moves")
	store := creditnote.NewPostgresStore(db)
	events := testparts.Fill(creditnote.NewService(store, invoice.NewPostgresStore(db), nil, nil))
	statuses := []domain.RefundStatus{domain.RefundNone, domain.RefundPending, domain.RefundSucceeded, domain.RefundFailed, domain.RefundUnknown}
	keyFor := func(s domain.RefundStatus) string {
		if s == domain.RefundUnknown {
			return "hardcount_cn_move_key"
		}
		return ""
	}
	inTx := func(write func(tx *sql.Tx) error) error {
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			return err
		}
		defer postgres.Rollback(tx)
		if err := write(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	storeWrite := func(by domain.RefundMover) func(domain.CreditNote, domain.RefundStatus) error {
		return func(cn domain.CreditNote, to domain.RefundStatus) error {
			return store.UpdateRefundStatusAudited(ctx, tenantID, cn.ID, creditnote.RefundStatusWrite{
				Status: to, ExpectedPriorRefundID: cn.StripeRefundID, ExpectedSeq: cn.RefundAttemptSeq, UnknownKey: keyFor(to), By: by,
			}, nil)
		}
	}
	writers := []struct {
		name  string
		by    domain.RefundMover
		to    []domain.RefundStatus // what the writer can be asked to write
		write func(cn domain.CreditNote, to domain.RefundStatus) error
	}{
		{"issue", domain.MoveByIssue, statuses, storeWrite(domain.MoveByIssue)},
		{"retry", domain.MoveByRetry, statuses, storeWrite(domain.MoveByRetry)},
		{"event", domain.MoveByEvent, statuses, func(cn domain.CreditNote, to domain.RefundStatus) error {
			return events.ApplyRefundWebhook(ctx, tenantID, cn.StripeRefundID, to, "")
		}},
		{"mark", domain.MoveByMark, []domain.RefundStatus{domain.RefundNone}, func(cn domain.CreditNote, _ domain.RefundStatus) error {
			return inTx(func(tx *sql.Tx) error {
				_, err := store.ReturnRefundAnotherWayTx(ctx, tx, cn.ID, cn.RefundAmountCents)
				return err
			})
		}},
		{"attach", domain.MoveByAttach, statuses, func(cn domain.CreditNote, to domain.RefundStatus) error {
			return inTx(func(tx *sql.Tx) error {
				_, err := store.AttachStripeRefundTx(ctx, tx, cn.ID, cn.StripeRefundID, cn.StripeRefundID+"_new", to)
				return err
			})
		}},
	}
	n := 0
	for _, w := range writers {
		for _, from := range statuses {
			for _, to := range w.to {
				if from == to {
					continue
				}
				n++
				seeded := seedRefundableCN(t, db, tenantID, fmt.Sprintf("move%d", n), fmt.Sprintf("re_move_%d", n), domain.RefundNone)
				if err := inTx(func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE credit_notes SET refund_status = $1, refund_unknown_key = NULLIF($2, '') WHERE id = $3`,
						from, keyFor(from), seeded.ID)
					return err
				}); err != nil {
					t.Fatalf("set the refund status to %s: %v", from, err)
				}
				cn, err := store.Get(ctx, tenantID, seeded.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := w.write(cn, to); err != nil {
					t.Fatalf("%s, %s to %s: %v", w.name, from, to, err)
				}
				got, err := store.Get(ctx, tenantID, cn.ID)
				if err != nil {
					t.Fatal(err)
				}
				if moved, want := got.RefundStatus == to, domain.RefundMove(from, to, w.by); moved != want {
					t.Errorf("%s, %s to %s: moved %v, the table says %v", w.name, from, to, moved, want)
				}
			}
		}
	}
}
