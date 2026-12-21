package invoice_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// Every writer of a dispute's row waits for the dispute's invoice row, and
// reads every value it compares or sets after that lock (the rule at
// invoice.PostgresStore.RecordStripeDispute). The test holds the invoice row
// FOR SHARE on a transaction of its own, and starts one writer. The
// writer must be found waiting for that transaction, holding no write lock on
// any table and no row lock on invoice_disputes. The test's transaction then
// changes the dispute row and commits. The writer must act on the changed
// row: a writer that read the row before the lock acts on the old one.
//
// The test holds FOR SHARE, the weakest lock that FOR NO KEY UPDATE must wait
// for. A writer weakened to FOR SHARE does not wait for it, so it fails here;
// two such writers of one dispute would run together. The writers' later
// locks on the invoice are FOR KEY SHARE, which FOR SHARE lets through, so a
// writer waits only at its own invoice lock.
//
// Mutation-verify: in RecordStripeDispute or RecordDisputeLoss, delete the
// invoice lock's FOR NO KEY UPDATE, weaken it to FOR SHARE, or move the
// dispute row's read above the lock → that writer's cases fail.
func TestDisputeWriters_WaitForTheInvoiceRowFirst(t *testing.T) {
	r := newLockRig(t)
	store := invoice.NewPostgresStore(r.h.db)
	store.SetOutboxEnqueuer(webhook.NewOutboxStore(r.h.db))
	store.SetDisputeLossRecorder(r.cnSvc)
	at := time.Now().UTC().Truncate(time.Second)
	record := func(du, pi string, status domain.DisputeStatus, eventAt time.Time) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := store.RecordStripeDispute(ctx, r.h.tenantID, domain.DisputeSnapshot{
				StripeEventID: fmt.Sprintf("evt_%s_%s", du, status), EventAt: eventAt, StripeDisputeID: du,
				StripePaymentIntentID: pi, Status: status, AmountCents: 1000, Currency: "usd", OpenedAt: at,
			})
			return err
		}
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, inv domain.Invoice, pi string) heldWrite
	}{
		{"the recorder on a new dispute", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			du := "du_first_" + inv.ID
			return heldWrite{
				write: record(du, pi, domain.DisputeUnderReview, at),
				held: func(tx *sql.Tx) error {
					_, err := tx.ExecContext(r.ctx, `
						INSERT INTO invoice_disputes (tenant_id, invoice_id, stripe_dispute_id, stripe_payment_intent_id,
							status, amount_cents, currency, opened_at, last_event_at, last_stripe_event_id)
						VALUES ($1, $2, $3, $4, 'needs_response', 1000, 'USD', $5, $5, 'evt_held')`,
						r.h.tenantID, inv.ID, du, pi, at.Add(-time.Minute))
					return err
				},
				check: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("record: %v, want it to update the row the test inserted", err)
					}
					if d := r.disputeRow(t, du); d.Status != domain.DisputeUnderReview {
						t.Errorf("row %s, want under_review", d.Status)
					}
					if n := r.outboxEvents(t, domain.EventPaymentDisputeOpened, du); n != 0 {
						t.Errorf("%d payment.dispute_opened events, want none: the test created the row", n)
					}
				},
			}
		}},
		{"the recorder on a newer snapshot", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			du := "du_newer_" + inv.ID
			if err := record(du, pi, domain.DisputeNeedsResponse, at)(r.ctx); err != nil {
				t.Fatalf("first event: %v", err)
			}
			return heldWrite{
				write: record(du, pi, domain.DisputeWon, at.Add(time.Minute)),
				held: func(tx *sql.Tx) error {
					_, err := tx.ExecContext(r.ctx, `
						UPDATE invoice_disputes SET last_event_at = $2, last_stripe_event_id = 'evt_held'
						WHERE stripe_dispute_id = $1`, du, at.Add(2*time.Minute))
					return err
				},
				check: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("record: %v", err)
					}
					if d := r.disputeRow(t, du); d.Status != domain.DisputeNeedsResponse || d.LastStripeEventID != "evt_held" {
						t.Errorf("row %s from %s, want needs_response from evt_held: the snapshot is older than the row", d.Status, d.LastStripeEventID)
					}
					if n := r.outboxEvents(t, domain.EventPaymentDisputeClosed, du); n != 0 {
						t.Errorf("%d payment.dispute_closed events, want none", n)
					}
				},
			}
		}},
		{"record-loss", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			id := r.unrecordedLoss(t, inv, pi)
			return heldWrite{
				write: func(ctx context.Context) error {
					_, err := store.RecordDisputeLoss(ctx, r.h.tenantID, inv.ID, id)
					return err
				},
				held: func(tx *sql.Tx) error {
					_, err := tx.ExecContext(r.ctx, `UPDATE invoice_disputes SET status = 'won' WHERE id = $1`, id)
					return err
				},
				check: func(t *testing.T, err error) {
					if !errors.Is(err, errs.ErrInvalidState) || !strings.Contains(err.Error(), "This dispute is not lost") {
						t.Errorf("record-loss: %v, want 409: This dispute is not lost", err)
					}
					if n := len(unusedCreditRefundNotes(t, r.ctx, r.cnSvc, r.h.tenantID, inv.ID)); n != 0 {
						t.Errorf("%d credit notes, want none", n)
					}
				},
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv, pi := r.paidTopup(t)
			r.runHeld(t, inv.ID, "invoice_disputes", tc.setup(t, inv, pi))
		})
	}
}

// heldWrite is one writer of a row that belongs to an invoice, as a case sets
// it up.
type heldWrite struct {
	write func(context.Context) error
	// held changes the row on the transaction that holds the invoice row,
	// after the writer is seen waiting.
	held  func(tx *sql.Tx) error
	check func(t *testing.T, err error)
}

// runHeld holds the invoice row FOR SHARE and starts w's writer. The writer
// must be found waiting for the hold, holding no write lock on any table and
// no row lock on table, the writer's table. The hold then changes the row and
// commits, and check reads what the writer did.
func (r *lockRig) runHeld(t *testing.T, invoiceID, table string, w heldWrite) {
	t.Helper()
	holder, holderPID := r.holdInvoiceRow(t, invoiceID, "FOR SHARE")
	run := start(r.ctx, w.write)
	if pid := r.blockedBy(t, holderPID, run.done); pid == 0 {
		t.Errorf("the writer finished while the invoice row was held: %v", run.err)
	} else {
		for _, l := range r.tableLocks(t, pid) {
			if l.mode == "RowExclusiveLock" || (l.table == table && l.mode == "RowShareLock") {
				t.Errorf("the writer holds %s on %s while it waits for the invoice row", l.mode, l.table)
			}
		}
	}
	if err := w.held(holder); err != nil {
		t.Fatalf("change the %s row while holding the invoice row: %v", table, err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatalf("commit the holder: %v", err)
	}
	if !run.finishedWithin(30 * time.Second) {
		t.Fatalf("the writer never ended")
	}
	w.check(t, run.err)
}

// holdInvoiceRow locks the invoice row with lock (FOR SHARE, FOR KEY SHARE)
// on a tenant transaction and returns it with its backend's process id.
func (r *lockRig) holdInvoiceRow(t *testing.T, invoiceID, lock string) (*sql.Tx, int) {
	t.Helper()
	tx, err := r.h.db.BeginTx(r.ctx, postgres.TxTenant, r.h.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { postgres.Rollback(tx) })
	var pid int
	if err := tx.QueryRowContext(r.ctx,
		`SELECT pg_backend_pid() FROM invoices WHERE id = $1 `+lock, invoiceID).Scan(&pid); err != nil {
		t.Fatalf("hold the invoice row: %v", err)
	}
	return tx, pid
}

// blockedBy returns the process id of the backend waiting for backend
// holder, or 0 as soon as done is closed: the writer ended without waiting.
// The test starts one writer per hold, so there is at most one.
func (r *lockRig) blockedBy(t *testing.T, holder int, done <-chan struct{}) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case <-done:
			return 0
		default:
		}
		var pid int
		err := r.admin.QueryRowContext(r.ctx,
			`SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holder).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read pg_blocking_pids: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backend waited for the invoice row within 15s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type tableLock struct{ table, mode string }

// tableLocks returns the table and index locks backend pid holds.
func (r *lockRig) tableLocks(t *testing.T, pid int) []tableLock {
	t.Helper()
	rows, err := r.admin.QueryContext(r.ctx, `
		SELECT c.relname, l.mode FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
		WHERE l.pid = $1 AND l.locktype = 'relation' AND l.granted`, pid)
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []tableLock
	for rows.Next() {
		var l tableLock
		if err := rows.Scan(&l.table, &l.mode); err != nil {
			t.Fatalf("scan pg_locks: %v", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return out
}

// disputeRow reads the dispute's row.
func (r *lockRig) disputeRow(t *testing.T, stripeDisputeID string) domain.InvoiceDispute {
	t.Helper()
	tx, err := r.h.db.BeginTx(r.ctx, postgres.TxTenant, r.h.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var d domain.InvoiceDispute
	if err := tx.QueryRowContext(r.ctx,
		`SELECT status, last_stripe_event_id FROM invoice_disputes WHERE stripe_dispute_id = $1`, stripeDisputeID,
	).Scan((*string)(&d.Status), &d.LastStripeEventID); err != nil {
		t.Fatalf("read dispute %s: %v", stripeDisputeID, err)
	}
	return d
}

// outboxEvents counts the outbox rows of one event type for one dispute.
func (r *lockRig) outboxEvents(t *testing.T, eventType, stripeDisputeID string) int {
	t.Helper()
	tx, err := r.h.db.BeginTx(r.ctx, postgres.TxTenant, r.h.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(r.ctx, `
		SELECT COUNT(*) FROM webhook_outbox
		WHERE event_type = $1 AND payload->'dispute'->>'stripe_dispute_id' = $2`, eventType, stripeDisputeID).Scan(&n); err != nil {
		t.Fatalf("count %s events: %v", eventType, err)
	}
	return n
}
