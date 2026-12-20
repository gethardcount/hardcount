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

// StripeRefundStore is the store behind refunds made in Stripe outside
// Hardcount (ADR-134): the invoice_stripe_refunds rows, and the credit-note
// reads and writes RecordStripeRefund makes on the caller's transaction.
// *PostgresStore implements it. It is its own interface beside Store, wired
// by SetStripeRefundRecording.
type StripeRefundStore interface {
	// InvoiceForStripeRefundTx returns the invoice a refund already belongs
	// to: the one its row names, else the one whose credit note holds it.
	// errs.ErrNotFound when neither exists.
	InvoiceForStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (string, error)
	// StripeRefundTx reads the refund's row on tx; found is false when there
	// is none. It takes no lock: every writer of the row but Dismiss reads it
	// after locking the refund's invoice row (the rule in
	// service_stripe_refund.go).
	StripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (row domain.InvoiceStripeRefund, found bool, err error)
	// CreditNoteByStripeRefundTx returns the credit note holding the refund
	// id, if any.
	CreditNoteByStripeRefundTx(ctx context.Context, tx *sql.Tx, stripeRefundID string) (cn domain.CreditNote, found bool, err error)
	// ListByInvoiceTx lists every credit note on the invoice on tx. A caller
	// that checks what the invoice has left holds its credit-note lock.
	ListByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.CreditNote, error)
	InsertStripeRefundTx(ctx context.Context, tx *sql.Tx, tenantID string, row domain.InvoiceStripeRefund) (domain.InvoiceStripeRefund, error)
	// UpdateStripeRefundSnapshotTx writes a newer snapshot's status, reason,
	// failure reason and event onto the row. The outcome never changes here.
	UpdateStripeRefundSnapshotTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot) (domain.InvoiceStripeRefund, error)
	// DecideStripeRefundTx writes the outcome of an awaiting row, decided on
	// a later event, with that event's snapshot.
	DecideStripeRefundTx(ctx context.Context, tx *sql.Tx, id string, snap domain.StripeRefundSnapshot, outcome domain.StripeRefundOutcome, reason domain.StripeRefundReviewReason, creditNoteID string) (domain.InvoiceStripeRefund, error)
	// AttachStripeRefundTx makes a refund made in Stripe the card refund of
	// an issued credit note whose own refund failed. attached is false when
	// the note's refund id or status moved since the caller read it.
	AttachStripeRefundTx(ctx context.Context, tx *sql.Tx, creditNoteID, priorRefundID, stripeRefundID string, status domain.RefundStatus) (attached bool, err error)
	// LinkStripeRefundTx marks a needs_review or dismissed row as recorded by
	// the credit note.
	LinkStripeRefundTx(ctx context.Context, tx *sql.Tx, id, creditNoteID string) (domain.InvoiceStripeRefund, error)
	// DismissStripeRefundTx marks a needs_review row as handled outside
	// Hardcount.
	DismissStripeRefundTx(ctx context.Context, tx *sql.Tx, id, note string, at time.Time) (domain.InvoiceStripeRefund, error)
	// ApplyRefundWebhookStatusTx moves the refund status of the note holding
	// the refund id as an event may (domain.RefundMove), on the caller's tx.
	// found is false when no credit note holds the refund id; flipped says
	// whether the status moved.
	ApplyRefundWebhookStatusTx(ctx context.Context, tx *sql.Tx, stripeRefundID string, status domain.RefundStatus) (cn domain.CreditNote, flipped, found bool, err error)
	ListStripeRefundsByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	ListStripeRefundsByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.InvoiceStripeRefund, error)
	// StripeRefundsNeedingReviewByInvoices returns, for a page of invoices,
	// the needs_review refund a refunded_in_stripe notice would show on each
	// (another notice can win) and how many are flagged: invoice id → both.
	StripeRefundsNeedingReviewByInvoices(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.FlaggedStripeRefunds, error)
}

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
	// The update decides only an awaiting row. A second decision of one refund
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

// CardRefunds is what has gone or may still go back to the card that paid
// an invoice, by the one definition (domain.CardRefundsSQL).
type CardRefunds struct {
	// NotesCents is the card refunds of the invoice's notes not voided,
	// failed ones too.
	NotesCents int64
	// StripeCents is the refunds made in Stripe of the payment that no note
	// holds and that moved or may move money.
	StripeCents int64
}

// CardRefundsTx reads the invoice's CardRefunds on the caller's tx, leaving
// out the refund made in Stripe exceptRefundID ("" leaves out none).
func (s *PostgresStore) CardRefundsTx(ctx context.Context, tx *sql.Tx, invoiceID, exceptRefundID string) (CardRefunds, error) {
	var out CardRefunds
	if err := tx.QueryRowContext(ctx,
		`SELECT `+domain.CardRefundsSQL("i", "NULLIF($2, '')")+` FROM invoices i WHERE i.id = $1`,
		invoiceID, exceptRefundID).Scan(&out.NotesCents, &out.StripeCents); err != nil {
		return CardRefunds{}, fmt.Errorf("read the card refunds of invoice %s: %w", invoiceID, err)
	}
	return out, nil
}

// ReturnRefundAnotherWayTx moves an issued note's failed card refund to
// out_of_band on tx, as a CAS on the refund amount the caller read: false when
// the note moved since. refund_status moves from failed to none (the mark row
// of domain.RefundMove), the request key is cleared, and
// returned_another_way_at is stamped. The refund id stays on the note, as the
// record of the refund that failed. It moves refund_attempt_seq, so a Retry
// refund that read the note before the mark cannot then record a refund on
// it.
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

// ClaimRefundForRetry moves an issued note's card refund to unknown and
// stores key as refund_unknown_key, in its own transaction: the claim row of
// domain.RefundMove, from failed or pending. Retry refund calls it just
// before it asks Stripe for the refund. It reports false, and writes nothing,
// unless all of these still hold:
//   - the note is issued and has a card refund to send;
//   - refund_status is status, the exact status the press read, not any
//     the claim row allows: a webhook, a mark or an Attach since the read
//     makes the claim lose;
//   - stripe_refund_id is refundID: a refund recorded since the read makes
//     it lose;
//   - refund_attempt_seq is seq: a press that read the note before another
//     press's answer was recorded loses, so it sends no key past that
//     answer.
//
// The refund id and the counter stay as they are: only the write of
// Stripe's answer moves the counter.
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

// ApplyRefundWebhookStatusTx moves the refund status of the note that holds
// stripeRefundID as the event row of domain.RefundMove allows (failed >
// succeeded > pending), on the caller's tx. An event never moves an unknown
// status: the refund id an unknown note still holds is one Stripe already
// reported failed, so its events are old news, and Retry refund settles it.
func (s *PostgresStore) ApplyRefundWebhookStatusTx(ctx context.Context, tx *sql.Tx, stripeRefundID string, status domain.RefundStatus) (domain.CreditNote, bool, bool, error) {
	// A note with no card refund has no refund status to move: its failed
	// refund was returned another way (ReturnRefundAnotherWayTx).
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
	// Zero rows: no note holds the id, or the guard skipped a stale or
	// same-value write.
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM credit_notes WHERE stripe_refund_id=$1)`, stripeRefundID).Scan(&exists); err != nil {
		return domain.CreditNote{}, false, false, err
	}
	return domain.CreditNote{}, false, exists, nil
}

// StripeRefundRecorded reports whether the database holds the Stripe refund:
// a credit note carries its id, or it is recorded as a refund made in
// Stripe. The restore catch-up (ADR-135) lists a refund the restored
// database does not hold, instead of applying it.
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
// tx, for a caller that holds the credit-note lock and must not take a
// second connection while it does.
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
