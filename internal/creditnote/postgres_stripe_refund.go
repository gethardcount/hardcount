package creditnote

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

const stripeRefundCols = `id, invoice_id, stripe_refund_id, stripe_payment_intent_id, stripe_charge_id,
	amount_cents, currency, status, reason, failure_reason, outcome, review_reason,
	COALESCE(credit_note_id, ''), dismissed_note, dismissed_at, refund_created_at,
	first_event_at, last_event_at, last_stripe_event_id, livemode, created_at, updated_at`

func scanStripeRefundDest(r *domain.InvoiceStripeRefund) []any {
	return []any{
		&r.ID, &r.InvoiceID, &r.StripeRefundID, &r.StripePaymentIntentID, &r.StripeChargeID,
		&r.AmountCents, &r.Currency, (*string)(&r.Status), &r.Reason, &r.FailureReason,
		(*string)(&r.Outcome), (*string)(&r.ReviewReason),
		&r.CreditNoteID, &r.DismissedNote, &r.DismissedAt, &r.RefundCreatedAt,
		&r.FirstEventAt, &r.LastEventAt, &r.LastStripeEventID, &r.Livemode, &r.CreatedAt, &r.UpdatedAt,
	}
}

func (s *PostgresStore) InvoiceForStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx,
		`SELECT invoice_id FROM invoice_stripe_refunds WHERE stripe_refund_id = $1`, stripeRefundID,
	).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read refund %s: %w", stripeRefundID, err)
	}
	err = tx.QueryRowContext(ctx,
		`SELECT invoice_id FROM credit_notes WHERE stripe_refund_id = $1 ORDER BY created_at, id LIMIT 1`, stripeRefundID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errs.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("find the credit note holding refund %s: %w", stripeRefundID, err)
	}
	return id, nil
}

func (s *PostgresStore) StripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (domain.InvoiceStripeRefund, bool, error) {
	var r domain.InvoiceStripeRefund
	err := tx.QueryRowContext(ctx,
		`SELECT `+stripeRefundCols+` FROM invoice_stripe_refunds WHERE stripe_refund_id = $1`, stripeRefundID,
	).Scan(scanStripeRefundDest(&r)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.InvoiceStripeRefund{}, false, nil
	}
	if err != nil {
		return domain.InvoiceStripeRefund{}, false, fmt.Errorf("read refund %s: %w", stripeRefundID, err)
	}
	return r, true, nil
}

func (s *PostgresStore) CreditNoteByStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (domain.CreditNote, bool, error) {
	var cn domain.CreditNote
	err := tx.QueryRowContext(ctx, `SELECT `+cnReadCols+`
		FROM credit_notes WHERE stripe_refund_id = $1 ORDER BY created_at, id LIMIT 1`, stripeRefundID,
	).Scan(s.cnScanDest(&cn)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CreditNote{}, false, nil
	}
	if err != nil {
		return domain.CreditNote{}, false, fmt.Errorf("find the credit note holding refund %s: %w", stripeRefundID, err)
	}
	return cn, true, nil
}

func (s *PostgresStore) ListByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.CreditNote, error) {
	return s.listByInvoiceTx(ctx, tx, invoiceID)
}

func (s *PostgresStore) InsertStripeRefundTx(ctx context.Context, tx *sql.Tx, tenantID string, r domain.InvoiceStripeRefund) (domain.InvoiceStripeRefund, error) {
	var out domain.InvoiceStripeRefund
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO invoice_stripe_refunds
			(tenant_id, invoice_id, stripe_refund_id, stripe_payment_intent_id, stripe_charge_id,
			 amount_cents, currency, status, reason, failure_reason, outcome, review_reason,
			 credit_note_id, refund_created_at, first_event_at, last_event_at, last_stripe_event_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NULLIF($13, ''), $14, $15, $16, $17)
		RETURNING `+stripeRefundCols,
		tenantID, r.InvoiceID, r.StripeRefundID, r.StripePaymentIntentID, r.StripeChargeID,
		r.AmountCents, strings.ToUpper(strings.TrimSpace(r.Currency)), string(r.Status), r.Reason, r.FailureReason,
		string(r.Outcome), string(r.ReviewReason), r.CreditNoteID, r.RefundCreatedAt, r.FirstEventAt, r.LastEventAt, r.LastStripeEventID,
	).Scan(scanStripeRefundDest(&out)...); err != nil {
		return domain.InvoiceStripeRefund{}, fmt.Errorf("insert refund %s: %w", r.StripeRefundID, err)
	}
	return out, nil
}

func (s *PostgresStore) UpdateStripeRefundSnapshotTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot) (domain.InvoiceStripeRefund, error) {
	var out domain.InvoiceStripeRefund
	if err := tx.QueryRowContext(ctx, `
		UPDATE invoice_stripe_refunds SET
			status = $2, reason = $3, failure_reason = $4,
			stripe_charge_id = COALESCE(NULLIF($5, ''), stripe_charge_id),
			last_event_at = $6, last_stripe_event_id = $7, updated_at = now()
		WHERE id = $1
		RETURNING `+stripeRefundCols,
		id, string(snap.Status), snap.Reason, snap.FailureReason, snap.StripeChargeID, snap.EventAt, snap.StripeEventID,
	).Scan(scanStripeRefundDest(&out)...); err != nil {
		return domain.InvoiceStripeRefund{}, fmt.Errorf("update refund %s: %w", snap.StripeRefundID, err)
	}
	return out, nil
}

func (s *PostgresStore) DecideStripeRefundTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot, outcome domain.StripeRefundOutcome, reason domain.StripeRefundReviewReason, creditNoteID string) (domain.InvoiceStripeRefund, error) {
	var out domain.InvoiceStripeRefund
	// Decide only a refund that still awaits its outcome. Deciding one twice
	// would issue a second note for it, and no unique index stops that.
	err := tx.QueryRowContext(ctx, `
		UPDATE invoice_stripe_refunds SET
			status = $2, reason = $3, failure_reason = $4,
			stripe_charge_id = COALESCE(NULLIF($5, ''), stripe_charge_id),
			last_event_at = $6, last_stripe_event_id = $7,
			outcome = $8, review_reason = $9, credit_note_id = NULLIF($10, ''), updated_at = now()
		WHERE id = $1 AND outcome = 'awaiting'
		RETURNING `+stripeRefundCols,
		id, string(snap.Status), snap.Reason, snap.FailureReason, snap.StripeChargeID, snap.EventAt, snap.StripeEventID,
		string(outcome), string(reason), creditNoteID,
	).Scan(scanStripeRefundDest(&out)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.InvoiceStripeRefund{}, fmt.Errorf("refund row %s is no longer awaiting (decided under the lock: impossible; investigate)", id)
	}
	if err != nil {
		return domain.InvoiceStripeRefund{}, fmt.Errorf("decide refund %s: %w", snap.StripeRefundID, err)
	}
	return out, nil
}

func (s *PostgresStore) AttachStripeRefundTx(ctx context.Context, tx *sql.Tx, creditNoteID, priorRefundID, stripeRefundID string, status domain.RefundStatus) (bool, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE credit_notes SET stripe_refund_id = $3, refund_status = $4, recorded_from_stripe = true,
			refund_unknown_key = NULL, updated_at = $5
		WHERE id = $1 AND status = 'issued' AND refund_status = ANY($6) AND COALESCE(stripe_refund_id, '') = $2`,
		creditNoteID, priorRefundID, stripeRefundID, status, clock.Now(ctx), domain.RefundMovesInto(status, domain.MoveByAttach))
	if err != nil {
		return false, fmt.Errorf("attach refund %s to credit note %s: %w", stripeRefundID, creditNoteID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (s *PostgresStore) StripeRefundsWithNoNoteTx(ctx context.Context, tx *sql.Tx, invoiceID, exceptRefundID string) (int64, error) {
	var cents int64
	if err := tx.QueryRowContext(ctx,
		`SELECT c.stripe_cents FROM invoices i CROSS JOIN LATERAL (SELECT `+domain.CardRefundsSQL("i", "NULLIF($2, '')")+`) c WHERE i.id = $1`,
		invoiceID, exceptRefundID).Scan(&cents); err != nil {
		return 0, fmt.Errorf("read the refunds made in Stripe of invoice %s: %w", invoiceID, err)
	}
	return cents, nil
}

// ReturnRefundAnotherWayTx implements Store. The refund ID stays on the note,
// as the record of the refund that failed. The counter moves, so a Retry
// refund that read the note before this cannot save a refund on it afterwards.
func (s *PostgresStore) ReturnRefundAnotherWayTx(ctx context.Context, tx *sql.Tx, creditNoteID string, refundCents int64) (bool, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE credit_notes SET out_of_band_amount_cents = out_of_band_amount_cents + refund_amount_cents,
			refund_amount_cents = 0, refund_status = 'none', refund_unknown_key = NULL,
			refund_attempt_seq = refund_attempt_seq + 1, returned_another_way_at = $3, updated_at = $3
		WHERE id = $1 AND status = 'issued' AND refund_status = ANY($4) AND refund_amount_cents = $2 AND refund_amount_cents > 0`,
		creditNoteID, refundCents, clock.Now(ctx), domain.RefundMovesInto(domain.RefundNone, domain.MoveByMark))
	if err != nil {
		return false, fmt.Errorf("move the refund of credit note %s to out_of_band: %w", creditNoteID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ClaimRefundForRetry implements Store. Each value it compares stops one way
// to refund twice or to lose an answer:
//
//   - status: a webhook, "returned another way", an Attach or another press
//     has moved the refund since the read;
//   - refundID: a newer refund was saved since;
//   - seq: another press's answer was saved since, so this press must not send
//     a key from before it.
//
// The refund ID and the counter stay as they are: only saving Stripe's answer
// moves the counter.
func (s *PostgresStore) ClaimRefundForRetry(ctx context.Context, tenantID, creditNoteID, refundID string, status domain.RefundStatus, seq int64, key string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, `
		UPDATE credit_notes SET refund_status = 'unknown', refund_unknown_key = $6, updated_at = $2
		WHERE id = $1 AND status = 'issued' AND refund_status = $5 AND refund_amount_cents > 0
			AND COALESCE(stripe_refund_id, '') = $3 AND refund_attempt_seq = $4`,
		creditNoteID, clock.Now(ctx), refundID, seq, status, key)
	if err != nil {
		return false, fmt.Errorf("claim the refund retry of credit note %s: %w", creditNoteID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, tx.Commit()
}

func (s *PostgresStore) LinkStripeRefundTx(ctx context.Context, tx *sql.Tx, id, creditNoteID string) (domain.InvoiceStripeRefund, error) {
	var out domain.InvoiceStripeRefund
	err := tx.QueryRowContext(ctx, `
		UPDATE invoice_stripe_refunds SET
			outcome = 'credit_note', credit_note_id = $2, dismissed_at = NULL, updated_at = now()
		WHERE id = $1 AND outcome IN ('needs_review', 'dismissed')
		RETURNING `+stripeRefundCols, id, creditNoteID,
	).Scan(scanStripeRefundDest(&out)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.InvoiceStripeRefund{}, errs.InvalidState("this refund can no longer be recorded as a credit note")
	}
	if err != nil {
		return domain.InvoiceStripeRefund{}, fmt.Errorf("link refund row %s to credit note %s: %w", id, creditNoteID, err)
	}
	return out, nil
}

func (s *PostgresStore) DismissStripeRefundTx(ctx context.Context, tx *sql.Tx, id, note string, at time.Time) (domain.InvoiceStripeRefund, error) {
	var out domain.InvoiceStripeRefund
	err := tx.QueryRowContext(ctx, `
		UPDATE invoice_stripe_refunds SET
			outcome = 'dismissed', dismissed_note = $2, dismissed_at = $3, updated_at = now()
		WHERE id = $1 AND outcome = 'needs_review'
		RETURNING `+stripeRefundCols, id, note, at,
	).Scan(scanStripeRefundDest(&out)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.InvoiceStripeRefund{}, errs.InvalidState("only a refund that needs review can be dismissed")
	}
	if err != nil {
		return domain.InvoiceStripeRefund{}, fmt.Errorf("dismiss refund row %s: %w", id, err)
	}
	return out, nil
}

// ApplyRefundWebhookStatusTx implements Store. An event never moves an unknown
// status. The refund ID such a note holds is of a refund Stripe already
// reported failed, so its events say nothing new, and Retry refund settles it.
func (s *PostgresStore) ApplyRefundWebhookStatusTx(ctx context.Context, tx *sql.Tx, stripeRefundID string, status domain.RefundStatus) (domain.CreditNote, bool, bool, error) {
	// A note whose failed refund was returned another way still has the
	// refund's ID, but no card refund. Leave it as it is
	// (ReturnRefundAnotherWayTx).
	var cn domain.CreditNote
	err := tx.QueryRowContext(ctx, `
		UPDATE credit_notes SET refund_status=$1, updated_at=$2
		WHERE stripe_refund_id=$3
		  AND refund_amount_cents > 0
		  AND refund_status = ANY($4)
		RETURNING id, credit_note_number, customer_id, invoice_id`,
		status, clock.Now(ctx), stripeRefundID, domain.RefundMovesInto(status, domain.MoveByEvent)).Scan(&cn.ID, &cn.CreditNoteNumber, &cn.CustomerID, &cn.InvoiceID)
	if err == nil {
		return cn, true, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.CreditNote{}, false, false, err
	}
	// Nothing moved: no note holds the ID, or the event may not make this
	// move.
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM credit_notes WHERE stripe_refund_id=$1)`, stripeRefundID).Scan(&exists); err != nil {
		return domain.CreditNote{}, false, false, err
	}
	return domain.CreditNote{}, false, exists, nil
}

// StripeRefundRecorded says whether the database knows this Stripe refund: on
// a credit note, or as a refund made in Stripe. After a restore, the catch-up
// lists a refund it does not know instead of applying it (ADR-135).
func (s *PostgresStore) StripeRefundRecorded(ctx context.Context, tenantID, stripeRefundID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	_, err = s.InvoiceForStripeRefundTx(ctx, tx, stripeRefundID)
	switch {
	case errors.Is(err, errs.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

func (s *PostgresStore) ListStripeRefundsByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)
	out, err := s.ListStripeRefundsByInvoiceTx(ctx, tx, invoiceID)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// ListStripeRefundsByInvoiceTx is ListStripeRefundsByInvoice on the caller's
// tx. A caller that holds the credit-note lock uses it, because it must not
// take a second connection.
func (s *PostgresStore) ListStripeRefundsByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.InvoiceStripeRefund, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+stripeRefundCols+` FROM invoice_stripe_refunds WHERE invoice_id = $1 ORDER BY refund_created_at, id`, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("list refunds made in Stripe: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []domain.InvoiceStripeRefund{}
	for rows.Next() {
		var r domain.InvoiceStripeRefund
		if err := rows.Scan(scanStripeRefundDest(&r)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PostgresStore) StripeRefundsNeedingReviewByInvoices(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error) {
	out := make(map[string]domain.FlaggedStripeRefunds)
	if len(invoiceIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (invoice_id) `+stripeRefundCols+`, count(*) OVER (PARTITION BY invoice_id)
		FROM invoice_stripe_refunds
		WHERE invoice_id = ANY($1::text[]) AND outcome = $2
		ORDER BY invoice_id, (review_reason = $3) DESC, refund_created_at DESC, id DESC`,
		invoiceIDs, string(domain.StripeRefundNeedsReview), string(domain.StripeRefundReviewCreditNoteNotWritten))
	if err != nil {
		return nil, fmt.Errorf("read refunds needing review: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f domain.FlaggedStripeRefunds
		if err := rows.Scan(append(scanStripeRefundDest(&f.Shown), &f.Count)...); err != nil {
			return nil, err
		}
		out[f.Shown.InvoiceID] = f
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}
