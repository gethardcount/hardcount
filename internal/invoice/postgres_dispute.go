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

// RecordStripeDispute records one charge.dispute.* snapshot against the
// invoice whose payment was disputed (#979), in one transaction:
//
//   - the invoice is found from the dispute's own row when Hardcount already
//     recorded it, otherwise from the disputed PaymentIntent (the invoice's
//     charge attempts, then the invoice's own payment and anomaly columns).
//     No invoice holds it: errs.ErrNotFound, the charge was not Hardcount's;
//   - the invoice row is locked FOR NO KEY UPDATE first, so two events for
//     one dispute run one after the other. This is the rule for every write
//     to invoice_disputes: every value the write compares or sets comes from
//     a read made after the dispute's invoice row is locked, on the same
//     transaction. The lookup before the lock only finds the invoice. A
//     recorded dispute names its invoice, and invoice_id is never rewritten.
//     A new one is matched by its PaymentIntent, which Hardcount ties to one
//     invoice: the charge attempt's unique index, and every writer of the
//     invoice's payment columns. FOR NO KEY UPDATE never waits for the FOR
//     KEY SHARE an unused credit refund holds on the invoice
//     (creditnote.RefundUnusedCredit); this transaction writes no
//     invoice column;
//   - the snapshot is written only when it is newer than the row
//     (InvoiceDispute.SupersededBy), so a redelivery or an older event that
//     arrives late changes nothing and queues nothing;
//   - on the move into lost of a dispute on a top-up's own payment, the
//     loss's credit note is written in this transaction (recordLossTx): money
//     returned by the bank, taking back the unused credit it paid for. When
//     the note cannot be written, nothing is: the call fails, and Stripe
//     sends the event again;
//   - payment.dispute_opened is queued when this call creates the row, and
//     payment.dispute_closed when it moves the dispute to a closed status it
//     did not have, both in this transaction (ADR-040 outbox): the events
//     commit with the record or not at all.
//
// The invoice row itself is never written: its status, payment status and
// amounts stay as they are.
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
	// The whole row: the events below carry the invoice (ADR-131).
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
		// A redelivery, or an event older than the one the row holds.
		res.Dispute = cur
		return res, tx.Commit()

	default:
		// The close time is the first event that carried this closed status.
		// A later snapshot with the same status keeps it; a new closed status
		// (a late win after a loss) restarts it; an open status clears it.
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
			// %v, not %w: a cause that is itself a not-found would read as
			// "no invoice holds this payment", and the event would be
			// acknowledged and lost.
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

// lossUsage reads, before RecordStripeDispute's transaction, the customer's
// usage not invoiced yet, which the credit note of a lost dispute on a
// top-up's own payment needs. unread says why there is no figure: the read
// failed, or the invoice was not a paid top-up at that moment. Whether the
// loss needs a note is decided under the locks (recordLossTx), and only then
// does unread fail the event.
func (s *PostgresStore) lossUsage(ctx context.Context, tenantID string, snap domain.DisputeSnapshot) (cents int64, unread error) {
	if snap.Status != domain.DisputeLost || s.disputeLoss == nil {
		return 0, nil // no note, or recordLossTx refuses the event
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

// disputedInvoice reads the invoice a dispute snapshot is on, on a
// transaction of its own.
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

// recordLossTx writes, on tx, the credit note of lost dispute d while it has
// none, and returns d naming it. Only a loss on a top-up's own payment in its
// currency writes one (domain.InvoiceDispute.LossTakesCredit), and none when
// the payment's documents already return all of it.
//
// It fails, so that nothing is recorded and Stripe sends the event again,
// when the note cannot be written yet: the top-up's payment is not recorded
// (LossWaitsForPayment), or the usage not invoiced yet was not read (unread).
// Zero is no default for that usage: it would take back credit the usage has
// used. The caller holds the dispute's invoice row and read d after that lock
// (the rule at RecordStripeDispute).
func (s *PostgresStore) recordLossTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, d domain.InvoiceDispute, unbilledCents int64, unread error) (domain.InvoiceDispute, error) {
	if d.LossWaitsForPayment(inv) {
		return d, errors.New("the top-up's payment is not recorded yet")
	}
	if d.CreditNoteID != "" || !d.LossTakesCredit(inv) {
		return d, nil
	}
	if s.disputeLoss == nil {
		return d, errors.New("no loss recorder is wired (call SetDisputeLossRecorder)")
	}
	if unread != nil {
		return d, fmt.Errorf("the usage not invoiced yet was not read: %w", unread)
	}
	noteID, err := s.disputeLoss.TakeBackForLostDisputeTx(ctx, tx, tenantID, inv, d, unbilledCents)
	if err != nil || noteID == "" {
		return d, err
	}
	// credit_note_id IS NULL: a second note fails here instead of replacing the first one's link.
	if err := tx.QueryRowContext(ctx, `
		UPDATE invoice_disputes SET credit_note_id = $2, updated_at = now()
		WHERE id = $1 AND credit_note_id IS NULL
		RETURNING `+disputeCols, d.ID, noteID).Scan(scanDisputeDest(&d)...); err != nil {
		return domain.InvoiceDispute{}, fmt.Errorf("name the credit note %s: %w", noteID, err)
	}
	return d, nil
}

// disputedInvoiceTx finds the invoice a dispute belongs to. A recorded
// dispute keeps the invoice it was first recorded against. A new one is
// matched by its PaymentIntent (invoiceForPaymentIntentTx).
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

// InvoiceForPaymentIntentTx finds, on the caller's tx, the invoice a Stripe
// PaymentIntent paid or was charged for: the invoice's charge attempts first,
// then its own payment and anomaly columns, as for a dispute. errs.ErrNotFound
// when no invoice holds it. The credit-note domain records a refund made in
// Stripe against this invoice (ADR-134).
func (s *PostgresStore) InvoiceForPaymentIntentTx(ctx context.Context, tx *sql.Tx, paymentIntentID string) (string, error) {
	return invoiceForPaymentIntentTx(ctx, tx, paymentIntentID)
}

// invoiceForPaymentIntentTx matches an invoice by PaymentIntent. Every
// charge Stripe took for an invoice has a charge attempt row: a settle writes
// it in its transaction, and a charge that paid nothing gets one when it is
// reported as a payment anomaly (RecordPaymentAnomaly). The invoice's own
// payment and anomaly columns cover charges from before those rows were
// written.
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

// DisputesTx returns every dispute recorded on the invoice's payment
// paymentIntentID, on the caller's tx, with no lock: a plain read, since a
// FOR SHARE under the credit-note lock would cycle with the dispute recorder,
// which writes its row before that lock. An unused credit refund, the card's
// figure and "returned another way" read it under the credit-note lock.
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

// ListDisputesByInvoice returns the invoice's disputes, oldest first.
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

// openChargebackStatuses is domain.OpenChargebackStatuses as a query
// argument.
func openChargebackStatuses() []string {
	var out []string
	for _, st := range domain.OpenChargebackStatuses() {
		out = append(out, string(st))
	}
	return out
}

// NoticeDisputesByInvoices returns, for a page of invoices, the dispute each
// one's notice reads: its newest dispute closed as lost, else its newest
// chargeback still open (an appeal included, an inquiry not), else its newest
// loss with a credit note that Stripe later recorded as won. Invoices with
// none are absent. One read for the page.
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
		  AND (status = 'lost' OR status = ANY($2::text[])
		       OR (status = 'won' AND credit_note_id IS NOT NULL))
		ORDER BY invoice_id, CASE status WHEN 'lost' THEN 0 WHEN 'won' THEN 2 ELSE 1 END, COALESCE(closed_at, opened_at) DESC, id DESC`,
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
