package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The writes that record a payment's outcome on an invoice: paid, failed, or money that needs review.

// StampChargeRefused records that Stripe refused a charge outright, with no
// PaymentIntent to follow: payment_status 'failed' with Stripe's reason. A
// decline names its PaymentIntent and goes through
// MarkPaymentFailed, which its webhook and the reconciler
// also report through.
//
// It applies only while charge_attempt_seq is still attemptSeq, the value the
// attempt's idempotency key was built from. Without that check it could
// overwrite an outcome recorded during the call to Stripe: an offline
// payment, a hosted Checkout payment, an earlier charge's webhook
// (domain/charge_hold.go). The check is in the UPDATE's own WHERE, so it runs
// again after waiting on a concurrent settle's lock.
//
// It clears the charge hold, which is the attempt's own, and takes the
// invoice out of the automatic charge's queue (auto_charge_pending), as every
// write of 'failed' does: only the operator's Collect payment charges a
// failed invoice.
//
// A refused write returns the invoice as it now stands, applied=false and a
// nil error.
func (s *PostgresStore) StampChargeRefused(ctx context.Context, tenantID, id string, attemptSeq int64, reason string) (domain.Invoice, bool, error) {
	return s.updateOrReread(ctx, tenantID, id, `
		UPDATE invoices SET payment_status = 'failed', stripe_payment_intent_id = NULL,
			last_payment_error = $1, updated_at = $2,
			charge_attempt_seq = charge_attempt_seq + 1,
			auto_charge_claimed_until = NULL,
			auto_charge_pending = FALSE
		WHERE id = $3 AND charge_attempt_seq = $4
		RETURNING `+invCols,
		postgres.NullableString(reason), clock.Now(ctx), id, attemptSeq)
}

// MarkPaymentFailed records one report that a
// PaymentIntent failed, and says whether it moved the invoice and whether it
// was the first notice for that PaymentIntent. It is the one writer of a
// failure that carries a PaymentIntent: the charge call's own decline, the
// payment_intent.payment_failed webhook and the reconciler all report here.
// (A decline with no PaymentIntent is stamped by StampChargeRefused — there
// is nothing to notify about and nothing for a webhook to match.)
//
// The invoice records one attempt at a time: the one it is waiting on. A
// report moves the invoice's payment fields only when it is about that
// attempt — domain.PaymentFailureReport.MovesInvoice, evaluated here under
// the row lock. Otherwise a late decline for an older attempt would replace
// the PaymentIntent of a charge in flight, hide it from the reconciler, and
// move the counter that charge compares.
//
// Every report lands on its own attempt row (ADR-102), in this transaction,
// so a failure that does not move the invoice still shows on the timeline.
//
// Notification is keyed on the PaymentIntent, not the status: failure is
// not terminal (each Collect is a new PaymentIntent and a real event),
// and redeliveries plus the charge response report the same PaymentIntent
// more than once. failure_notified_pi holds the last one notified;
// FirstNotice is true for the first report that records a PaymentIntent the
// marker does not hold. payment.failed is enqueued in this transaction on
// FirstNotice; then (nil = none) runs on FirstNotice too, under a SAVEPOINT
// (queueSettleEmailTx).
//
// The seq moves only when a new outcome is recorded. Re-recording the
// PaymentIntent the invoice already holds as failed touches only the marker:
// a charge already in flight for the next attempt reads the seq as its CAS,
// and a bump here would refuse that charge's outcome.
//
// A paid invoice is never touched: a failure arriving after a success would
// otherwise null paid_at, relink a stale PaymentIntent and dun a paid invoice.
func (s *PostgresStore) MarkPaymentFailed(ctx context.Context, tenantID, id string, report domain.PaymentFailureReport, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, domain.PaymentFailureResult, error) {
	if report.PaymentIntentID == "" {
		return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("mark payment failed: a failure report needs a PaymentIntent id")
	}
	paymentIntentID := report.PaymentIntentID

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, domain.PaymentFailureResult{}, err
	}
	defer postgres.Rollback(tx)

	var status, paymentStatus string
	var notifiedPI, rowPI, reason sql.NullString
	var seq, amountDue int64
	if err := tx.QueryRowContext(ctx,
		`SELECT status, payment_status, failure_notified_pi, stripe_payment_intent_id, charge_attempt_seq, amount_due_cents, billing_reason
		 FROM invoices WHERE id = $1 FOR UPDATE`, id,
	).Scan(&status, &paymentStatus, &notifiedPI, &rowPI, &seq, &amountDue, &reason); err != nil {
		if err == sql.ErrNoRows {
			return domain.Invoice{}, domain.PaymentFailureResult{}, errs.ErrNotFound
		}
		return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("load invoice for mark-failed: %w", err)
	}

	holdsThisPI := rowPI.Valid && rowPI.String == paymentIntentID
	standing := domain.AttemptNotHardcount
	if !holdsThisPI && report.ChargedAtSeq == nil && !report.External {
		if standing, err = hardcountAttemptStandingTx(ctx, tx, id, paymentIntentID); err != nil {
			return domain.Invoice{}, domain.PaymentFailureResult{}, err
		}
	}
	paidFromCredit := domain.Invoice{BillingReason: domain.InvoiceBillingReason(reason.String)}.PaidFromCreditOnly()
	if !report.MovesInvoice(domain.InvoiceStatus(status), domain.InvoicePaymentStatus(paymentStatus), paidFromCredit, rowPI.String, seq, standing) {
		// Not the attempt the invoice waits on: its own attempt row is the
		// only write. A paid invoice's attempt row still records the failure —
		// the attempt did fail.
		if err := upsertChargeAttemptTx(ctx, tx, tenantID, id, paymentIntentID,
			domain.ChargeAttemptFailed, report.Message, amountDue, report.DeclineCode, report.StripePaymentMethodID); err != nil {
			return domain.Invoice{}, domain.PaymentFailureResult{}, err
		}
		var inv domain.Invoice
		if err := tx.QueryRowContext(ctx,
			`SELECT `+invCols+` FROM invoices WHERE id = $1`, id,
		).Scan(s.scanInvDest(&inv)...); err != nil {
			return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("reload invoice after unrecorded failure: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return domain.Invoice{}, domain.PaymentFailureResult{}, err
		}
		return inv, domain.PaymentFailureResult{}, nil
	}

	firstNotice := !notifiedPI.Valid || notifiedPI.String != paymentIntentID
	alreadyFailed := holdsThisPI && domain.InvoicePaymentStatus(paymentStatus) == domain.PaymentFailed

	now := clock.Now(ctx)
	var inv domain.Invoice
	if alreadyFailed {
		err = tx.QueryRowContext(ctx, `
			UPDATE invoices SET
				last_payment_error = $1,
				failure_notified_pi = $2,
				updated_at = $3
			WHERE id = $4
			RETURNING `+invCols,
			postgres.NullableString(report.Message), paymentIntentID, now, id,
		).Scan(s.scanInvDest(&inv)...)
	} else {
		// Clear the hold only when the invoice was in flight on this
		// PaymentIntent: the hold is then this attempt's own. In any other
		// state it may belong to a charge that has claimed and not yet
		// stamped, so it stays (domain/charge_hold.go).
		//
		// A failed invoice leaves the automatic charge's queue: only the
		// operator's Collect payment charges it.
		endsInFlightAttempt := holdsThisPI && domain.InvoicePaymentStatus(paymentStatus) == domain.PaymentUnknown
		err = tx.QueryRowContext(ctx, `
			UPDATE invoices SET
				payment_status = 'failed',
				stripe_payment_intent_id = $1,
				last_payment_error = $2,
				failure_notified_pi = $1,
				charge_attempt_seq = charge_attempt_seq + 1,
				auto_charge_claimed_until = CASE
					WHEN $5 THEN NULL
					ELSE auto_charge_claimed_until END,
				auto_charge_pending = FALSE,
				updated_at = $3
			WHERE id = $4
			RETURNING `+invCols,
			paymentIntentID, postgres.NullableString(report.Message), now, id, endsInFlightAttempt,
		).Scan(s.scanInvDest(&inv)...)
	}
	if err != nil {
		if err == sql.ErrNoRows {
			return domain.Invoice{}, domain.PaymentFailureResult{}, errs.ErrNotFound
		}
		return domain.Invoice{}, domain.PaymentFailureResult{}, err
	}
	// Queue payment.failed in the same transaction as the failed stamp, so a
	// crash cannot lose the event (ADR-040), as markPaidTx does for
	// payment.succeeded. Only the first report of a PaymentIntent queues it; a
	// later charge has its own PaymentIntent, and its failure is reported too.
	if firstNotice && s.outbox != nil {
		// The invoice row this transaction wrote holds the charge
		// (stripe_payment_intent_id) and its failure (last_payment_error).
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventPaymentFailed, domain.InvoiceWebhookData(inv, nil)); err != nil {
			return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("enqueue payment.failed: %w", err)
		}
	}
	// Record the attempt's outcome in the same transaction, so the timeline
	// cannot disagree with the invoice (ADR-103).
	if err := upsertChargeAttemptTx(ctx, tx, tenantID, inv.ID, paymentIntentID,
		domain.ChargeAttemptFailed, report.Message, inv.AmountDueCents, report.DeclineCode, report.StripePaymentMethodID); err != nil {
		return domain.Invoice{}, domain.PaymentFailureResult{}, err
	}
	if firstNotice {
		if err := queueSettleEmailTx(ctx, tx, tenantID, inv, then); err != nil {
			return domain.Invoice{}, domain.PaymentFailureResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, domain.PaymentFailureResult{}, err
	}
	return inv, domain.PaymentFailureResult{Recorded: true, FirstNotice: firstNotice}, nil
}

// hardcountAttemptStandingTx says where a PaymentIntent stands among the
// attempts Hardcount itself made on the invoice (domain.AttemptStanding). Hardcount's
// charge writes its attempt row when it puts the PaymentIntent on the invoice,
// before the confirm (a create Stripe refused writes one when Stripe answers),
// and its charges are serialized by the charge hold, so the
// newest Hardcount-made row is the attempt the invoice is waiting on. Rows for
// attempts Hardcount did not make (hosted Checkout, inserted 'external' by a
// report) do not count. Empty-PI rows (a create Stripe refused) do: an older
// attempt's late decline is superseded by them.
func hardcountAttemptStandingTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID string) (domain.AttemptStanding, error) {
	var mine bool
	var newest sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM invoice_charge_attempts
				WHERE invoice_id = $1 AND stripe_payment_intent_id = $2
				  AND trigger_source IN ('auto_charge', 'charge_now', 'dunning_retry')),
			(SELECT stripe_payment_intent_id FROM invoice_charge_attempts
				WHERE invoice_id = $1 AND trigger_source IN ('auto_charge', 'charge_now', 'dunning_retry')
				ORDER BY created_at DESC, id DESC LIMIT 1)`,
		invoiceID, paymentIntentID,
	).Scan(&mine, &newest)
	if err != nil {
		return domain.AttemptNotHardcount, fmt.Errorf("read attempt standing: %w", err)
	}
	switch {
	case !mine:
		return domain.AttemptNotHardcount, nil
	case newest.String == paymentIntentID:
		return domain.AttemptNewest, nil
	default:
		return domain.AttemptSuperseded, nil
	}
}

// payment is one payment payInvoice records.
type payment struct {
	kind   settleKind
	paidAt time.Time
	// paymentIntentID is the card charge's PaymentIntent, "" for the others.
	paymentIntentID string
	// capturedCents is what Stripe captured, 0 when the caller does not know.
	capturedCents int64

	// check may refuse the payment. It runs on the locked row before
	// anything is written. nil for none.
	check func(tx *sql.Tx, locked domain.Invoice) error
	// record writes the audit row on the paid row. Its error rolls the
	// payment back (ADR-090). nil for none.
	record func(tx *sql.Tx, paid domain.Invoice) error
	// receipt queues the customer's email on the paid row. Its error is
	// logged and the payment stands. nil for none.
	receipt func(tx *sql.Tx, paid domain.Invoice) error
}

// settleKind is how the money arrived.
type settleKind int

const (
	// settleNothingDue: no money moved (SettleZeroDue).
	settleNothingDue settleKind = iota
	// settleCard: a card charge. Queues payment.succeeded.
	settleCard
	// settleOffline: a payment an operator recorded. Sets paid_out_of_band
	// and names no PaymentIntent.
	settleOffline
)

// MarkPaidOffline records a payment an operator took outside Stripe (cheque,
// wire). The invoice is marked paid_out_of_band with no PaymentIntent, and
// invoice.payment_recorded is queued beside invoice.paid.
//
// check refuses the payment from the row as locked. The service's own read
// comes before the lock and can miss a charge that started after it (#975).
// An invoice already paid is refused before check runs. record writes the
// audit row.
func (s *PostgresStore) MarkPaidOffline(ctx context.Context, tenantID, id string, paidAt time.Time, check func(tx *sql.Tx, locked domain.Invoice) error, record func(tx *sql.Tx, paid domain.Invoice) error) (domain.Invoice, error) {
	inv, paidNow, err := s.payInvoice(ctx, tenantID, id, payment{kind: settleOffline, paidAt: paidAt, check: check, record: record})
	if err != nil {
		return domain.Invoice{}, err
	}
	if !paidNow {
		return domain.Invoice{}, errs.InvalidState("invoice is already paid")
	}
	return inv, nil
}

// MarkPaidByCard records a card payment Stripe took
// (payment.SettleSucceeded) and queues invoice.paid and payment.succeeded.
//
// The bool is true when this call moved the invoice to paid. When it is
// false the invoice was already paid, and the row returned is the one read
// under the lock: it names the payment that paid it.
//
// then queues the receipt email, only when this call paid the invoice.
//
// There is no check argument: a payment Stripe took must always be recorded.
//
// The invoice books amount_paid = amount_due. When capturedCents is known
// and differs, the same transaction records the anomaly and queues
// payment.amount_mismatch (ADR-068).
func (s *PostgresStore) MarkPaidByCard(ctx context.Context, tenantID, id string, paymentIntentID string, paidAt time.Time, capturedCents int64, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, bool, error) {
	return s.payInvoice(ctx, tenantID, id, payment{
		kind: settleCard, paidAt: paidAt,
		paymentIntentID: paymentIntentID, capturedCents: capturedCents, receipt: then,
	})
}

// payInvoice records one payment of an invoice, in one transaction: the paid
// row, its events, the audit row and the receipt commit together or not at
// all. An unpaid top-up is also issued by its payment, and the credit it
// sells is granted. The bool is true when this call paid the invoice.
//
// Locks are taken in this order: the invoice row, the customer's credit, the
// tenant's number row, the ledger rows. No other writer takes them in another
// order, so two writers never wait for each other:
//   - a credit note locks its invoice, then the customer (a commit refund),
//     then the number row;
//   - a cancel returns credit before it takes numbers;
//   - the credit store takes the invoice row before the customer.
//
// Invoice and credit-note numbers share the tenant's number row, and a credit
// note's insert takes FOR KEY SHARE on its invoice (its foreign-key check)
// after that row. Every credit-note create therefore takes that FOR KEY SHARE
// before it numbers the note, so the insert re-takes a lock it already holds.
// A commit refund holds it only on a paid top-up, and issueTopupTx takes FOR
// UPDATE only on an unpaid one.
func (s *PostgresStore) payInvoice(ctx context.Context, tenantID, id string, p payment) (domain.Invoice, bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	defer postgres.Rollback(tx)

	locked, err := s.LockInvoiceRowTx(ctx, tx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	// Already paid: return the row unchanged. The webhook and the reconciler
	// can both report one charge, and running the paid write again would copy
	// amount_due, now 0, into amount_paid.
	if locked.Status == domain.InvoicePaid || locked.PaymentStatus == domain.PaymentSucceeded {
		return locked, false, nil
	}
	if p.check != nil {
		if err := p.check(tx, locked); err != nil {
			return domain.Invoice{}, false, err
		}
	}
	if err := payRefusal(locked); err != nil {
		return domain.Invoice{}, false, err
	}

	// The marker is written before the paid row, so every event below
	// carries it.
	mismatch := false
	if p.kind == settleCard && p.capturedCents > 0 && p.capturedCents != locked.AmountDueCents {
		if mismatch, err = recordPaymentAnomalyTx(ctx, tx, id, domain.EventPaymentAmountMismatch, p.paymentIntentID, p.capturedCents); err != nil {
			return domain.Invoice{}, false, err
		}
	}

	topup := locked.UnpaidTopup()
	if topup {
		if err := s.issueTopupTx(ctx, tx, tenantID, locked, p.paidAt); err != nil {
			return domain.Invoice{}, false, topupPayError(id, err)
		}
	}
	inv, err := s.markPaidTx(ctx, tx, tenantID, id, p)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	if topup {
		if err := s.grantTopupCreditTx(ctx, tx, tenantID, inv, p.paidAt); err != nil {
			return domain.Invoice{}, false, topupPayError(id, err)
		}
	}

	if mismatch {
		if err := s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventPaymentAmountMismatch, inv, map[string]any{
			"incoming_payment_intent_id": p.paymentIntentID,
			"captured_cents":             p.capturedCents,
		}); err != nil {
			return domain.Invoice{}, false, err
		}
	}
	if p.kind == settleOffline {
		// The paid row no longer says which status it was paid from.
		if err := s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventInvoicePaymentRecorded, inv,
			map[string]any{"recovered_from": string(locked.Status)}); err != nil {
			return domain.Invoice{}, false, err
		}
	}
	if p.record != nil {
		if err := p.record(tx, inv); err != nil {
			return domain.Invoice{}, false, err
		}
	}
	if err := queueSettleEmailTx(ctx, tx, tenantID, inv, p.receipt); err != nil {
		return domain.Invoice{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, false, err
	}
	return inv, true, nil
}

// payRefusal says why an unpaid invoice may not be marked paid, or nil. It must
// be finalized or uncollectible, so its amounts are final. An unpaid top-up is
// the one draft that may be paid: its amounts were decided when it was created,
// and its payment issues it. A voided invoice never may.
func payRefusal(inv domain.Invoice) error {
	issued := inv.Status == domain.InvoiceFinalized || inv.Status == domain.InvoiceUncollectible
	if !issued && !inv.UnpaidTopup() {
		return errs.InvalidState(fmt.Sprintf(
			"cannot mark invoice paid from status %q — finalize the invoice first (voided invoices are terminal)",
			inv.Status,
		))
	}
	return nil
}

// issueTopupTx issues an unpaid top-up: its number, issued_at = paidAt, the
// issued parties and invoice.finalized. due_at stays NULL: a top-up has no
// due date. The caller holds the row lock and pays the top-up next.
func (s *PostgresStore) issueTopupTx(ctx context.Context, tx *sql.Tx, tenantID string, topup domain.Invoice, paidAt time.Time) error {
	// Writing invoice_number, a unique-key column, needs the full row lock.
	// Take it now, before the customer and number locks, so this transaction
	// never waits on the invoice row while it holds either. The upgrade from
	// the caller's FOR NO KEY UPDATE waits only for a KEY SHARE holder, and
	// none holds one on an unpaid top-up and then writes it: every writer of
	// a table that references invoices (charge attempts, checkout sessions,
	// credit notes, line items, Stripe refunds, disputes) locks or updates the
	// invoice row first, which waits for the caller's lock, and a top-up's
	// tax calculation is linked in the transaction that creates it. Email and
	// audit rows reference no invoice.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM invoices WHERE id = $1 FOR UPDATE`, topup.ID); err != nil {
		return fmt.Errorf("lock the invoice: %w", err)
	}
	if err := s.commitFunder.LockCustomerCreditTx(ctx, tx, tenantID, topup.CustomerID); err != nil {
		return fmt.Errorf("lock the customer's credit: %w", err)
	}
	number, err := s.numberer.NextInvoiceNumberTx(ctx, tx, tenantID)
	if err != nil {
		return fmt.Errorf("number it: %w", err)
	}
	var inv domain.Invoice
	if err := tx.QueryRowContext(ctx, `
		UPDATE invoices SET status = 'finalized', invoice_number = $1, issued_at = $2, updated_at = $3
		WHERE id = $4
		RETURNING `+invCols,
		number, paidAt, clock.Now(ctx), topup.ID,
	).Scan(s.scanInvDest(&inv)...); err != nil {
		return fmt.Errorf("issue it: %w", err)
	}
	if err := s.stampIssuedPartiesTx(ctx, tx, &inv, nil); err != nil {
		return err
	}
	_, err = s.finalizedTx(ctx, tx, tenantID, inv)
	return err
}

// grantTopupCreditTx grants the credit a top-up sold, expiring
// credit_valid_days after paidAt, or never when that is NULL. A second grant
// for the invoice aborts on idx_credit_ledger_commit_fund_dedup. The grant
// takes the customer's credit lock again, which issueTopupTx already holds.
func (s *PostgresStore) grantTopupCreditTx(ctx context.Context, tx *sql.Tx, tenantID string, paid domain.Invoice, paidAt time.Time) error {
	var granted int64
	var validDays sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT commit_granted_cents, credit_valid_days FROM invoice_line_items
		WHERE invoice_id = $1 AND commit_granted_cents IS NOT NULL
	`, paid.ID).Scan(&granted, &validDays); err != nil {
		return fmt.Errorf("read its commit line: %w", err)
	}
	var expiresAt *time.Time
	if validDays.Valid {
		t := domain.AddDaysIn(paidAt, int(validDays.Int64), domain.LoadLocationOrUTC(paid.BillingTimezone))
		expiresAt = &t
	}
	if _, err := s.commitFunder.GrantCommitForInvoiceTx(ctx, tx, tenantID, paid.CustomerID, paid.ID,
		paid.InvoiceNumber, paid.Currency, granted, expiresAt); err != nil {
		return fmt.Errorf("grant its credit: %w", err)
	}
	return nil
}

// topupPayError keeps the text of a failed top-up issue or grant and drops
// what it matches. The settle reads ErrInvalidState as a payment on a voided
// invoice, and the webhook acknowledges ErrNotFound: either would keep the
// money and drop the credit. A plain error rolls the payment back, and it is
// retried.
func topupPayError(invoiceID string, err error) error {
	return fmt.Errorf("pay top-up %s: %v", invoiceID, err)
}

// markPaidTx writes the paid row and what must commit with it: the open
// checkout claims close, invoice.paid is queued, a card payment queues
// payment.succeeded and its attempt row says succeeded. The caller holds the
// row lock and has decided the invoice may be paid. Every payment goes
// through here (ADR-068), so these effects run once for each paid invoice.
func (s *PostgresStore) markPaidTx(ctx context.Context, tx *sql.Tx, tenantID, id string, p payment) (domain.Invoice, error) {
	// amount_paid_cents is the amount due, not what Stripe captured. A charge
	// asks for the amount due and is captured in full, so the two are equal,
	// except in the cases payment.SettleSucceeded lists. payInvoice reports
	// those.
	var inv domain.Invoice
	err := tx.QueryRowContext(ctx, `
		UPDATE invoices SET
			status = 'paid',
			payment_status = 'succeeded',
			stripe_payment_intent_id = $1,
			paid_out_of_band = $5,
			charge_attempt_seq = charge_attempt_seq + 1,
			paid_at = $2,
			amount_paid_cents = amount_due_cents,
			amount_due_cents = 0,
			auto_charge_pending = FALSE,
			-- Paid: an earlier charge's failure no longer describes it.
			last_payment_error = NULL,
			-- A paid invoice admits no charge, so no hold has a use on it:
			-- the write that pays it frees the hold (a charger between its
			-- claim and its stamp is refused by the stamp's compare-and-set).
			auto_charge_claimed_until = NULL,
			updated_at = $3
		WHERE id = $4
		RETURNING `+invCols,
		postgres.NullableString(p.paymentIntentID), p.paidAt, clock.Now(ctx), id, p.kind == settleOffline,
	).Scan(s.scanInvDest(&inv)...)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("mark invoice paid: %w", err)
	}
	// Close the open checkout claims here, so POST /checkout cannot return a
	// stored page for an invoice that was just paid (ADR-068). The callers
	// that can find a page open, SettleSucceeded and RecordOfflinePayment,
	// expire it at Stripe after the commit. The zero-due settle never finds
	// one (see SettleZeroDue).
	if _, err := tx.ExecContext(ctx, `
		UPDATE checkout_sessions SET status = 'invoice_settled', updated_at = now()
		WHERE invoice_id = $1 AND status = 'open'
	`, id); err != nil {
		return domain.Invoice{}, fmt.Errorf("close checkout claims on settle: %w", err)
	}
	if err := s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventInvoicePaid, inv, nil); err != nil {
		return domain.Invoice{}, err
	}
	if p.kind == settleCard {
		if err := s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventPaymentSucceeded, inv, nil); err != nil {
			return domain.Invoice{}, err
		}
	}
	if err := upsertChargeAttemptTx(ctx, tx, tenantID, inv.ID, p.paymentIntentID,
		domain.ChargeAttemptSucceeded, "", inv.AmountPaidCents, "", ""); err != nil {
		return domain.Invoice{}, err
	}
	return inv, nil
}

// queueSettleEmailTx queues the customer's email about a payment (send, nil
// for none) on the payment's transaction, so the two commit together
// (ADR-040). send runs under a savepoint: when it fails, the email is logged
// and skipped, and the payment still commits.
func queueSettleEmailTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, send func(tx *sql.Tx, inv domain.Invoice) error) error {
	if send == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT settle_email"); err != nil {
		return err
	}
	if serr := send(tx, inv); serr != nil {
		slog.ErrorContext(ctx, "settlement email enqueue failed inside the settle transaction — settlement committed, email skipped",
			"invoice_id", inv.ID, "tenant_id", tenantID, "error", serr)
		_, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT settle_email")
		return err
	}
	_, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT settle_email")
	return err
}

// SetPaymentCard stamps the card brand + last4 used to settle an
// invoice. SettleSucceeded calls it after MarkPaidByCard
// commits.
// Best-effort: card resolution failure leaves the columns empty, which
// renders no sub-line in the timeline.
// Migration 0077 / ADR-020.
func (s *PostgresStore) SetPaymentCard(ctx context.Context, tenantID, id, brand, last4 string) error {
	if brand == "" && last4 == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	res, err := tx.ExecContext(ctx, `
		UPDATE invoices SET
			payment_card_brand = $1,
			payment_card_last4 = $2,
			updated_at = now()
		WHERE id = $3
	`, postgres.NullableString(brand), postgres.NullableString(last4), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errs.ErrNotFound
	}
	return tx.Commit()
}

// zeroDueRefusal says why the zero-due settle does not pay inv, which must be
// read under its row lock; nil when it may. The paid, not-payable and
// in-flight cases return Collect's own 409s.
func zeroDueRefusal(inv domain.Invoice) error {
	switch {
	case inv.Status == domain.InvoicePaid || inv.PaymentStatus == domain.PaymentSucceeded:
		return errAlreadyPaid
	case inv.Status != domain.InvoiceFinalized:
		return errNotPayable
	case inv.PaymentInFlight():
		return paymentInFlightRefusal(inv)
	case inv.AmountDueCents != 0:
		return errs.InvalidState("the invoice has " + domain.FormatMoneyMinor(inv.AmountDueCents, inv.Currency) + " due")
	}
	return nil
}

// SettleZeroDue marks an open invoice with nothing left due as paid (ADR-066)
// and queues invoice.paid in the same transaction.
//
// It settles only a finalized invoice whose payment is pending or failed,
// with exactly nothing due. Otherwise it writes nothing and
// returns zeroDueRefusal's error, which says why.
//
// It reads no charge hold: no charge can take money for an invoice with
// nothing due (ADR-136, amended 2026-12-15). A card charge needs something
// due and sets the payment status to unknown before it asks Stripe (ADR-137).
// A hosted page needs something due, and only credit lowers it, on a usage
// invoice. No page is opened for one since v0.13.0, and credit is applied
// only under a charge claim, which refuses while an older page may take
// payment.
func (s *PostgresStore) SettleZeroDue(ctx context.Context, tenantID, id string, paidAt time.Time) (domain.Invoice, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	defer postgres.Rollback(tx)

	inv, err := s.LockInvoiceRowTx(ctx, tx, tenantID, id)
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := zeroDueRefusal(inv); err != nil {
		return domain.Invoice{}, err
	}
	paid, err := s.markPaidTx(ctx, tx, tenantID, id, payment{kind: settleNothingDue, paidAt: paidAt})
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, err
	}
	return paid, nil
}

// PaymentsToRefund reports which of the invoices have a payment to refund in
// Stripe (domain.PaymentToRefundSQL); the others are absent. One read for a
// list page.
func (s *PostgresStore) PaymentsToRefund(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error) {
	out, err := s.invoicesMatching(ctx, tenantID, invoiceIDs, domain.PaymentToRefundSQL("invoices"))
	if err != nil {
		return nil, fmt.Errorf("payments to refund: %w", err)
	}
	return out, nil
}

// RecordPaymentAnomaly records a charge that does not fit its invoice, such as
// a second payment (ADR-068). One transaction stamps the invoice's anomaly
// marker, which the attention notice reads, sets the charge's attempt row to
// succeeded, and queues the anomaly's webhook event, kind, with data.
//
// The marker is one slot: the latest anomaly wins. The attempt row stays, so
// a later dispute or refund of the charge finds the invoice by it.
//
// The event is sent once per kind and charge. When the marker already names
// both, as on a Stripe redelivery or when the webhook and the reconciler
// report one charge, only the attempt row is written and it returns false.
//
// data is the event's data as the caller builds it: the invoice as the
// caller read it, which the event documents (docs/api/webhook-events.md),
// and the charge's fields. A failed write fails the call and undoes the rest.
func (s *PostgresStore) RecordPaymentAnomaly(ctx context.Context, tenantID, invoiceID, kind, paymentIntentID string, capturedCents int64, data map[string]any) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	// The invoice row first, then the attempt row, as a settle locks them.
	stamped, err := recordPaymentAnomalyTx(ctx, tx, invoiceID, kind, paymentIntentID, capturedCents)
	if err != nil {
		return false, err
	}
	// Stripe took the money, so a decline recorded earlier on this
	// PaymentIntent no longer describes it: on Stripe's page a second card can
	// pay after the first was declined.
	if err := upsertChargeAttemptTx(ctx, tx, tenantID, invoiceID, paymentIntentID,
		domain.ChargeAttemptSucceeded, "", capturedCents, "", ""); err != nil {
		return false, err
	}
	if stamped && s.outbox != nil {
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, kind, data); err != nil {
			return false, fmt.Errorf("enqueue %s: %w", kind, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return stamped, nil
}

// recordPaymentAnomalyTx is the marker write, a compare-and-set on tx: it
// stamps kind, the PaymentIntent and the captured amount unless the marker
// already holds this kind and this PaymentIntent, and reports whether it
// wrote. Two callers stamping the same anomaly at once serialize on the row
// lock, and the second finds the marker set and writes nothing.
func recordPaymentAnomalyTx(ctx context.Context, tx *sql.Tx, invoiceID, kind, paymentIntentID string, capturedCents int64) (bool, error) {
	var id string
	err := tx.QueryRowContext(ctx, `
		UPDATE invoices SET
			payment_anomaly_kind = $1,
			payment_anomaly_payment_intent_id = $2,
			payment_anomaly_captured_cents = $3,
			updated_at = now()
		WHERE id = $4
		  AND NOT (payment_anomaly_kind IS NOT DISTINCT FROM $1
		       AND payment_anomaly_payment_intent_id IS NOT DISTINCT FROM $2)
		RETURNING id
	`, kind, paymentIntentID, capturedCents, invoiceID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("record payment anomaly %s: %w", kind, err)
	}
	return true, nil
}
