package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

const disputeCols = `id, invoice_id, stripe_dispute_id, stripe_charge_id, stripe_payment_intent_id,
	status, reason, amount_cents, currency, evidence_due_by, opened_at, closed_at,
	COALESCE(credit_note_id, ''), last_event_at, last_stripe_event_id, livemode, created_at, updated_at`

func scanDisputeDest(d *domain.InvoiceDispute) []any {
	return []any{
		&d.ID, &d.InvoiceID, &d.StripeDisputeID, &d.StripeChargeID, &d.StripePaymentIntentID,
		(*string)(&d.Status), &d.Reason, &d.AmountCents, &d.Currency, &d.EvidenceDueBy, &d.OpenedAt, &d.ClosedAt,
		&d.CreditNoteID, &d.LastEventAt, &d.LastStripeEventID, &d.Livemode, &d.CreatedAt, &d.UpdatedAt,
	}
}

// RecordStripeDispute records what a charge.dispute.* event says about a
// dispute, in one transaction. The invoice's status, payment status and
// amounts do not change. Its steps:
//
//   - Find the invoice, from the dispute's own row or else from the disputed
//     PaymentIntent. When there is none it returns errs.ErrNotFound, because
//     the charge was not Hardcount's.
//   - Lock the invoice, so that two events of one dispute run one after the
//     other. Every write to invoice_disputes must go by what it read after
//     this lock. The first step only finds the invoice, which never changes
//     for a dispute.
//   - Write only when the event is newer than the row
//     (InvoiceDispute.SupersededBy). A repeated or late event changes and
//     queues nothing.
//   - When a dispute on a top-up's own payment is lost, write the credit note
//     of the loss (recordLossTx). If that fails, nothing is recorded, and
//     Stripe sends the event again.
//   - Queue payment.dispute_opened for a new dispute, and
//     payment.dispute_closed when it closes or closes with another result
//     (ADR-040).
//
// The lock is FOR NO KEY UPDATE, which does not wait for the FOR KEY SHARE
// lock of a refund of unused credit (creditnote.RefundUnusedCredit).
func (s *PostgresStore) RecordStripeDispute(ctx context.Context, tenantID string, snap domain.DisputeSnapshot) (domain.DisputeRecordResult, error) {
	if snap.StripeDisputeID == "" || snap.StripePaymentIntentID == "" {
		return domain.DisputeRecordResult{}, fmt.Errorf("dispute snapshot needs a dispute id and a payment intent id")
	}
	if !snap.Status.Valid() {
		return domain.DisputeRecordResult{}, fmt.Errorf("dispute %s: unknown status %q", snap.StripeDisputeID, snap.Status)
	}
	currency := strings.ToUpper(strings.TrimSpace(snap.Currency))
	unbilled, unread := s.lossUsage(ctx, tenantID, snap)

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.DisputeRecordResult{}, err
	}
	defer postgres.Rollback(tx)

	invoiceID, err := disputedInvoiceTx(ctx, tx, snap.StripeDisputeID, snap.StripePaymentIntentID)
	if err != nil {
		return domain.DisputeRecordResult{}, err
	}
	// Read the whole invoice, because the events below carry it (ADR-131).
	var inv domain.Invoice
	if err := tx.QueryRowContext(ctx,
		`SELECT `+invCols+` FROM invoices WHERE id = $1 FOR NO KEY UPDATE`, invoiceID,
	).Scan(s.scanInvDest(&inv)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.DisputeRecordResult{}, errs.ErrNotFound
		}
		return domain.DisputeRecordResult{}, fmt.Errorf("lock disputed invoice: %w", err)
	}

	var cur domain.InvoiceDispute
	err = tx.QueryRowContext(ctx,
		`SELECT `+disputeCols+` FROM invoice_disputes WHERE stripe_dispute_id = $1`,
		snap.StripeDisputeID,
	).Scan(scanDisputeDest(&cur)...)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.DisputeRecordResult{}, fmt.Errorf("read dispute %s: %w", snap.StripeDisputeID, err)
	}

	var res domain.DisputeRecordResult
	switch {
	case !found:
		var closedAt *time.Time
		if snap.Status.Closed() {
			closedAt = &snap.EventAt
		}
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO invoice_disputes
				(tenant_id, invoice_id, stripe_dispute_id, stripe_charge_id, stripe_payment_intent_id,
				 status, reason, amount_cents, currency, evidence_due_by, opened_at, closed_at,
				 last_event_at, last_stripe_event_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			RETURNING `+disputeCols,
			tenantID, invoiceID, snap.StripeDisputeID, snap.StripeChargeID, snap.StripePaymentIntentID,
			string(snap.Status), snap.Reason, snap.AmountCents, currency, snap.EvidenceDueBy,
			snap.OpenedAt, closedAt, snap.EventAt, snap.StripeEventID,
		).Scan(scanDisputeDest(&res.Dispute)...); err != nil {
			return domain.DisputeRecordResult{}, fmt.Errorf("insert dispute %s: %w", snap.StripeDisputeID, err)
		}
		res.Applied, res.Opened, res.Closed = true, true, snap.Status.Closed()

	case !cur.SupersededBy(snap):
		// A repeated event, or one older than the row.
		res.Dispute = cur
		return res, tx.Commit()

	default:
		// The close time is that of the first event with this closed status.
		// Another closed status, such as a late win after a loss, sets it
		// again. An open one clears it.
		var closedAt *time.Time
		if snap.Status.Closed() {
			closedAt = &snap.EventAt
			if cur.Status == snap.Status && cur.ClosedAt != nil {
				closedAt = cur.ClosedAt
			}
		}
		chargeID := snap.StripeChargeID
		if chargeID == "" {
			chargeID = cur.StripeChargeID
		}
		if err := tx.QueryRowContext(ctx, `
			UPDATE invoice_disputes SET
				stripe_charge_id = $2, status = $3, reason = $4, amount_cents = $5, currency = $6,
				evidence_due_by = $7, closed_at = $8, last_event_at = $9, last_stripe_event_id = $10,
				updated_at = now()
			WHERE id = $1
			RETURNING `+disputeCols,
			cur.ID, chargeID, string(snap.Status), snap.Reason, snap.AmountCents, currency,
			snap.EvidenceDueBy, closedAt, snap.EventAt, snap.StripeEventID,
		).Scan(scanDisputeDest(&res.Dispute)...); err != nil {
			return domain.DisputeRecordResult{}, fmt.Errorf("update dispute %s: %w", snap.StripeDisputeID, err)
		}
		res.Applied = true
		res.Closed = snap.Status.Closed() && snap.Status != cur.Status
	}

	if res.Dispute.Status == domain.DisputeLost && (!found || cur.Status != domain.DisputeLost) {
		if res.Dispute, err = s.recordLossTx(ctx, tx, tenantID, inv, res.Dispute, unbilled, unread); err != nil {
			// Use %v and not %w. A not-found error from below would mean "no
			// invoice has this payment", and the event would be accepted and
			// lost.
			return domain.DisputeRecordResult{}, fmt.Errorf("record the loss of dispute %s on top-up %s with its credit note: %v", snap.StripeDisputeID, inv.ID, err)
		}
	}

	if s.outbox != nil {
		payload := domain.InvoiceWebhookData(inv, map[string]any{"dispute": res.Dispute})
		if res.Opened {
			if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventPaymentDisputeOpened, payload); err != nil {
				return domain.DisputeRecordResult{}, fmt.Errorf("enqueue %s: %w", domain.EventPaymentDisputeOpened, err)
			}
		}
		if res.Closed {
			if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventPaymentDisputeClosed, payload); err != nil {
				return domain.DisputeRecordResult{}, fmt.Errorf("enqueue %s: %w", domain.EventPaymentDisputeClosed, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.DisputeRecordResult{}, err
	}
	return res, nil
}

// lossUsage reads the customer's usage that is not invoiced yet, which the
// credit note of a lost top-up payment needs. It runs before the transaction.
// unread says why there is no figure: the read failed, or the invoice was not
// a paid top-up. recordLossTx decides later, under the locks, whether the
// figure is needed, and only then is unread an error.
func (s *PostgresStore) lossUsage(ctx context.Context, tenantID string, snap domain.DisputeSnapshot) (cents int64, unread error) {
	if snap.Status != domain.DisputeLost {
		return 0, nil // no note
	}
	inv, err := s.disputedInvoice(ctx, tenantID, snap)
	if err != nil {
		return 0, err
	}
	if !(domain.InvoiceDispute{StripePaymentIntentID: snap.StripePaymentIntentID, Currency: snap.Currency}).LossTakesCredit(inv) {
		return 0, errors.New("the top-up became paid while the loss was being recorded")
	}
	return s.disputeLoss.UnbilledUsageCents(ctx, tenantID, inv)
}

// disputedInvoice reads the invoice of a dispute, in a transaction of its own.
func (s *PostgresStore) disputedInvoice(ctx context.Context, tenantID string, snap domain.DisputeSnapshot) (domain.Invoice, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	defer postgres.Rollback(tx)
	invoiceID, err := disputedInvoiceTx(ctx, tx, snap.StripeDisputeID, snap.StripePaymentIntentID)
	if err != nil {
		return domain.Invoice{}, err
	}
	var inv domain.Invoice
	if err := tx.QueryRowContext(ctx, `SELECT `+invCols+` FROM invoices WHERE id = $1`, invoiceID).Scan(s.scanInvDest(&inv)...); err != nil {
		return domain.Invoice{}, fmt.Errorf("read disputed invoice %s: %w", invoiceID, err)
	}
	return inv, nil
}

// recordLossTx writes the credit note of the lost dispute d, if it has none,
// and returns d with the note's ID. Only a loss on a top-up's own payment, in
// its currency, gets one (domain.InvoiceDispute.LossTakesCredit). There is
// none when the payment's credit notes already return all of it.
//
// It fails when the note cannot be written yet, and Stripe then sends the
// event again:
//
//   - the top-up's payment is not recorded yet (LossWaitsForPayment);
//   - the usage that is not invoiced yet could not be read (unread). Taking it
//     as 0 would take back credit that the usage needs.
//
// The caller has locked the invoice, and read d after that.
func (s *PostgresStore) recordLossTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, d domain.InvoiceDispute, unbilledCents int64, unread error) (domain.InvoiceDispute, error) {
	if d.LossWaitsForPayment(inv) {
		return d, errors.New("the top-up's payment is not recorded yet")
	}
	if d.CreditNoteID != "" || !d.LossTakesCredit(inv) {
		return d, nil
	}
	if unread != nil {
		return d, fmt.Errorf("the usage not invoiced yet was not read: %w", unread)
	}
	creditNoteID, err := s.disputeLoss.RevokeForLostDisputeTx(ctx, tx, tenantID, inv, d, unbilledCents)
	if err != nil || creditNoteID == "" {
		return d, err
	}
	// With credit_note_id IS NULL, a second note fails here and does not
	// replace the first.
	if err := tx.QueryRowContext(ctx, `
		UPDATE invoice_disputes SET credit_note_id = $2, updated_at = now()
		WHERE id = $1 AND credit_note_id IS NULL
		RETURNING `+disputeCols, d.ID, creditNoteID).Scan(scanDisputeDest(&d)...); err != nil {
		return domain.InvoiceDispute{}, fmt.Errorf("name the credit note %s: %w", creditNoteID, err)
	}
	return d, nil
}

// disputedInvoiceTx returns the invoice of a dispute: the one it was first
// recorded on, or else the one with its PaymentIntent.
func disputedInvoiceTx(ctx context.Context, tx *sql.Tx, stripeDisputeID, paymentIntentID string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx,
		`SELECT invoice_id FROM invoice_disputes WHERE stripe_dispute_id = $1`, stripeDisputeID,
	).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read dispute %s: %w", stripeDisputeID, err)
	}
	return invoiceForPaymentIntentTx(ctx, tx, paymentIntentID)
}

// InvoiceForPaymentIntentTx returns the invoice that a PaymentIntent paid or
// was made for, or errs.ErrNotFound. Package creditnote uses it to record a
// refund made in Stripe (ADR-134).
func (s *PostgresStore) InvoiceForPaymentIntentTx(ctx context.Context, tx *sql.Tx, paymentIntentID string) (string, error) {
	return invoiceForPaymentIntentTx(ctx, tx, paymentIntentID)
}

// invoiceForPaymentIntentTx looks in the charge attempts first, where every
// charge that took money has a row. The invoice's own payment and anomaly
// columns cover charges from before those rows existed.
func invoiceForPaymentIntentTx(ctx context.Context, tx *sql.Tx, paymentIntentID string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx,
		`SELECT invoice_id FROM invoice_charge_attempts WHERE stripe_payment_intent_id = $1`, paymentIntentID,
	).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("find attempt for payment intent %s: %w", paymentIntentID, err)
	}
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM invoices
		WHERE stripe_payment_intent_id = $1 OR payment_anomaly_payment_intent_id = $1
		ORDER BY (stripe_payment_intent_id = $1) DESC NULLS LAST, created_at
		LIMIT 1`, paymentIntentID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errs.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("find invoice for payment intent %s: %w", paymentIntentID, err)
	}
	return id, nil
}

// DisputesTx returns the disputes on one payment of the invoice, in the
// caller's transaction. Do not make it lock the rows. Its callers hold the
// credit-note lock, and RecordStripeDispute writes its row before it takes
// that lock, so the two could deadlock.
func (s *PostgresStore) DisputesTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID string) ([]domain.InvoiceDispute, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+disputeCols+` FROM invoice_disputes WHERE invoice_id = $1 AND stripe_payment_intent_id = $2`, invoiceID, paymentIntentID)
	if err != nil {
		return nil, fmt.Errorf("read disputes of invoice %s: %w", invoiceID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []domain.InvoiceDispute
	for rows.Next() {
		var d domain.InvoiceDispute
		if err := rows.Scan(scanDisputeDest(&d)...); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListDisputesByInvoice returns the invoice's disputes, the oldest first.
func (s *PostgresStore) ListDisputesByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceDispute, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx,
		`SELECT `+disputeCols+` FROM invoice_disputes WHERE invoice_id = $1 ORDER BY opened_at, id`, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("list disputes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []domain.InvoiceDispute{}
	for rows.Next() {
		var d domain.InvoiceDispute
		if err := rows.Scan(scanDisputeDest(&d)...); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// openChargebackStatuses is domain.OpenChargebackStatuses for a query.
func openChargebackStatuses() []string {
	var out []string
	for _, st := range domain.OpenChargebackStatuses() {
		out = append(out, string(st))
	}
	return out
}

// NoticeDisputesByInvoices returns the dispute that each invoice's notice is
// about: the newest lost one, or else the newest still open. An appeal counts
// as open, an inquiry does not. Invoices without one are absent.
func (s *PostgresStore) NoticeDisputesByInvoices(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]domain.InvoiceDispute, error) {
	out := make(map[string]domain.InvoiceDispute)
	if len(invoiceIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (invoice_id) `+disputeCols+`
		FROM invoice_disputes
		WHERE invoice_id = ANY($1::text[])
		  AND (status = 'lost' OR status = ANY($2::text[]))
		ORDER BY invoice_id, status = 'lost' DESC, COALESCE(closed_at, opened_at) DESC, id DESC`,
		invoiceIDs, openChargebackStatuses())
	if err != nil {
		return nil, fmt.Errorf("read the disputes the notices show: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var d domain.InvoiceDispute
		if err := rows.Scan(scanDisputeDest(&d)...); err != nil {
			return nil, err
		}
		out[d.InvoiceID] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}
