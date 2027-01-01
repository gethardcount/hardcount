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

// StampChargeRefused records that Stripe refused a charge outright, so there
// is no PaymentIntent: payment_status becomes 'failed', with Stripe's reason.
// A decline has a PaymentIntent and goes to MarkPaymentFailed.
//
// It writes only while charge_attempt_seq is still attemptSeq, the value this
// attempt was made with. Otherwise it could overwrite a payment that was
// recorded during the call to Stripe (domain/charge_hold.go). The check is in
// the UPDATE itself, so it is made again after a wait for the row's lock.
//
// It clears the attempt's charge hold and takes the invoice out of the
// automatic charge's queue, because only Collect payment charges a failed
// invoice.
//
// When it writes nothing, it returns the invoice as it is now, and false.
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

// MarkPaymentFailed records a report that a PaymentIntent failed. Every such
// report comes here: from the charge call, the webhook and the reconciler. The
// result says whether the report changed the invoice, and whether it was the
// first for this PaymentIntent.
//
// A report changes the invoice only when it is about the attempt the invoice
// waits for (domain.PaymentFailureReport.MovesInvoice, checked under the row
// lock). A late decline of an older attempt would otherwise replace the
// PaymentIntent of a charge in progress, and the reconciler could not find
// that charge. A paid invoice is never changed.
//
// Each report is saved on its attempt's own row in the same transaction
// (ADR-102), so the timeline shows also the failures that did not change the
// invoice.
//
// Only the first report for a PaymentIntent queues payment.failed. It also
// calls the function then, which queues the email and may be nil. The same
// failure can be reported several times, and failure_notified_pi holds the last
// PaymentIntent that was notified.
//
// charge_attempt_seq moves only for a new failure. A repeated report must not
// move it, because the next charge may have read it already, and the result of
// that charge would then be refused.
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
		// This is not the attempt the invoice waits for, so write only the
		// attempt's own row, also when the invoice is paid.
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
		// Clear the charge hold only when the invoice was waiting for this
		// PaymentIntent, because the hold is then this attempt's. Otherwise it
		// may belong to a charge that has just begun (domain/charge_hold.go).
		//
		// A failed invoice leaves the automatic charge's queue, because only
		// Collect payment charges it.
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
	// Queue payment.failed in the same transaction as the failure, so a crash
	// cannot lose it (ADR-040). Only the first report of a PaymentIntent
	// queues it.
	if firstNotice && s.outbox != nil {
		// The invoice has the charge (stripe_payment_intent_id) and its
		// failure (last_payment_error).
		if _, err := s.outbox.Enqueue(ctx, tx, tenantID, domain.EventPaymentFailed, domain.InvoiceWebhookData(inv, nil)); err != nil {
			return domain.Invoice{}, domain.PaymentFailureResult{}, fmt.Errorf("enqueue payment.failed: %w", err)
		}
	}
	// Save the attempt's result in the same transaction, so the timeline and
	// the invoice agree (ADR-103).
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
// attempts that Hardcount made on the invoice (domain.AttemptStanding). The
// newest of them is the one the invoice waits for: a charge writes its row
// before it asks Stripe to take the money, and the charge hold lets only one
// charge run at a time.
//
// Attempts on the payment page do not count, because Hardcount did not make
// them. An attempt that Stripe refused outright has no PaymentIntent, but it
// counts: a late decline of an older attempt is out of date after it.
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

// payment is what payInvoice needs to record one payment.
type payment struct {
	kind   settleKind
	paidAt time.Time
	// paymentIntentID is the card charge's PaymentIntent, empty for the other
	// kinds.
	paymentIntentID string
	// capturedCents is what Stripe captured, 0 when the caller does not know.
	capturedCents int64

	// check may refuse the payment. It runs on the locked row before anything
	// is written. It may be nil.
	check func(tx *sql.Tx, locked domain.Invoice) error
	// record writes the audit row for the paid invoice. Its error rolls the
	// payment back (ADR-090). It may be nil.
	record func(tx *sql.Tx, paid domain.Invoice) error
	// receipt queues the customer's email. Its error is logged, and the
	// payment stands. It may be nil.
	receipt func(tx *sql.Tx, paid domain.Invoice) error
}

// settleKind is how the money arrived.
type settleKind int

const (
	// settleNothingDue: no money moved (SettleZeroDue).
	settleNothingDue settleKind = iota
	// settleCard: a card charge. Queues payment.succeeded.
	settleCard
	// settleOffline: a payment an operator recorded. It sets paid_out_of_band
	// and has no PaymentIntent.
	settleOffline
)

// MarkPaidOffline implements Store. An invoice that is already paid is refused
// before check runs. It queues invoice.payment_recorded beside invoice.paid.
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

// MarkPaidByCard records a card payment that Stripe took, and queues
// invoice.paid and payment.succeeded. It returns true when this call paid the
// invoice. Otherwise the invoice was already paid, and the row it returns
// names the payment that paid it.
//
// then queues the receipt email, and runs only when this call paid the
// invoice. There is no check to refuse the payment, because one that Stripe
// took must always be recorded.
//
// The invoice's amount_paid becomes its amount due. When capturedCents is
// known and differs from it, the same transaction marks the anomaly and queues
// payment.amount_mismatch (ADR-068).
func (s *PostgresStore) MarkPaidByCard(ctx context.Context, tenantID, id string, paymentIntentID string, paidAt time.Time, capturedCents int64, then func(tx *sql.Tx, fresh domain.Invoice) error) (domain.Invoice, bool, error) {
	return s.payInvoice(ctx, tenantID, id, payment{
		kind: settleCard, paidAt: paidAt,
		paymentIntentID: paymentIntentID, capturedCents: capturedCents, receipt: then,
	})
}

// payInvoice records one payment of an invoice in one transaction: the paid
// invoice, its events, the audit row and the receipt. A payment also issues an
// unpaid top-up and grants the credit it sells. It returns true when this call
// paid the invoice.
//
// It takes its locks in this order: the invoice, the customer's credit, the
// tenant's number row, the ledger rows. Every other writer keeps to that
// order, so two of them never wait for each other:
//
//   - a credit note locks its invoice, then the customer when it refunds a
//     top-up, then the number row;
//   - a cancel returns credit before it takes numbers;
//   - the credit store locks the invoice before the customer.
//
// Inserting a credit note also locks its invoice, FOR KEY SHARE, for the
// foreign key. That comes after the number row, against the order. So every
// credit note takes this lock before its number, and the insert waits for
// nothing. It cannot block issueTopupTx, which takes FOR UPDATE: that is for
// an unpaid top-up, and a refund of a top-up is for a paid one.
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
	// can both report one charge. Writing the payment again would copy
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

	// Write the anomaly before the paid row, so that every event below has it.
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
		// The paid invoice no longer says which status it was paid from.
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

// payRefusal says why an unpaid invoice may not be marked paid, or returns
// nil. Its amounts must be final, so it must be finalized or written off. An
// unpaid top-up is the one draft that may be paid: its amounts were set when
// it was made.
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

// issueTopupTx issues an unpaid top-up: it sets the number, issued_at = paidAt
// and the copy of both parties, and queues invoice.finalized. It sets no due
// date, because a top-up has none. The caller holds the row lock and records
// the payment next.
func (s *PostgresStore) issueTopupTx(ctx context.Context, tx *sql.Tx, tenantID string, topup domain.Invoice, paidAt time.Time) error {
	// Writing invoice_number needs the full row lock, because the column has a
	// unique index. Take it now, before the customer and number locks, so that
	// this transaction never waits for the invoice while it holds those.
	//
	// Raising the caller's lock to FOR UPDATE waits only for a transaction
	// that holds FOR KEY SHARE on the top-up. None does and then writes the
	// top-up: every writer of a table that references invoices locks or
	// updates the invoice first, and so waits for the caller's lock. A
	// top-up's tax calculation is linked in the transaction that creates it,
	// and email and audit rows do not reference invoices.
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

// grantTopupCreditTx grants the credit that a top-up sold. It expires
// credit_valid_days after paidAt, or never when that is NULL. A second grant
// for the same invoice fails on idx_credit_ledger_commit_fund_dedup. The
// customer's credit lock is already held (issueTopupTx).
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

// topupPayError keeps the text of an error from issuing a top-up or granting
// its credit, and drops its kind. By its kind, SettleSucceeded would take
// ErrInvalidState for a payment on a voided invoice, and the webhook would
// accept ErrNotFound as done. Either would keep the money and lose the credit.
// A plain error rolls the payment back, and it is tried again.
func topupPayError(invoiceID string, err error) error {
	return fmt.Errorf("pay top-up %s: %v", invoiceID, err)
}

// markPaidTx writes the paid invoice and what belongs with it: it closes the
// open checkout claims and queues invoice.paid, and a card payment also queues
// payment.succeeded and marks its attempt as succeeded. The caller holds the
// row lock and has decided that the invoice may be paid. Every payment comes
// through here, so this happens once for each paid invoice (ADR-068).
func (s *PostgresStore) markPaidTx(ctx context.Context, tx *sql.Tx, tenantID, id string, p payment) (domain.Invoice, error) {
	// amount_paid_cents is the amount due, not what Stripe captured. A charge
	// asks for the amount due, so the two are equal, except in the cases
	// SettleSucceeded lists. payInvoice reports those.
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
	// Close the open checkout claims, so that POST /checkout cannot return an
	// old page for an invoice that was just paid (ADR-068). The callers that
	// can find a page open expire it at Stripe after the commit:
	// SettleSucceeded and RecordOfflinePayment. SettleZeroDue never finds one.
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

// queueSettleEmailTx queues the customer's email about a payment, in the
// payment's transaction (ADR-040). send may be nil. It runs under a savepoint:
// when it fails, the error is logged and no email is queued, and the payment
// still commits.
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

// SetPaymentCard saves the brand and last four digits of the card that paid.
// SettleSucceeded calls it after the payment has committed. Without them the
// timeline shows no card (ADR-020).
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

// zeroDueRefusal says why SettleZeroDue does not pay inv, or returns nil when
// it may. inv must be read under its row lock. For an invoice that is paid,
// not payable or has a payment in progress it returns the same 409 as Collect.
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

// SettleZeroDue implements Store, and queues invoice.paid in the same
// transaction (ADR-066).
//
// It does not look at the charge hold, because no charge can take money for an
// invoice with nothing due (ADR-136):
//
//   - a card charge needs something due, and sets the payment to unknown
//     before it asks Stripe (ADR-137), which is refused here;
//   - a payment page needs something due too, and only credit lowers it, on a
//     usage invoice. Such an invoice gets no page since v0.13.0. Credit is
//     applied only under a charge hold, which is refused while an older page
//     may take money.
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

// PaymentsToRefund implements Store.
func (s *PostgresStore) PaymentsToRefund(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]bool, error) {
	out, err := s.invoicesMatching(ctx, tenantID, invoiceIDs, domain.PaymentToRefundSQL("invoices"))
	if err != nil {
		return nil, fmt.Errorf("payments to refund: %w", err)
	}
	return out, nil
}

// RecordPaymentAnomaly records a charge that does not fit its invoice, such as
// a second payment (ADR-068). In one transaction it marks the invoice, which
// the notice reads, sets the charge's attempt to succeeded, and queues the
// webhook event kind with data.
//
// The invoice has room for one anomaly, and the latest wins. The attempt row
// stays, so a later dispute or refund of the charge still finds the invoice.
//
// The event is sent once for each kind and charge. When the invoice already
// has both, because the same charge was reported twice, only the attempt is
// written, and it returns false.
//
// data is the event's data (docs/api/webhook-events.md): the invoice as the
// caller read it, and the charge's fields.
func (s *PostgresStore) RecordPaymentAnomaly(ctx context.Context, tenantID, invoiceID, kind, paymentIntentID string, capturedCents int64, data map[string]any) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	// Lock the invoice first and then the attempt, as payInvoice does.
	stamped, err := recordPaymentAnomalyTx(ctx, tx, invoiceID, kind, paymentIntentID, capturedCents)
	if err != nil {
		return false, err
	}
	// Stripe took the money, so an earlier decline of this PaymentIntent is
	// out of date. On Stripe's page a second card can pay after the first was
	// declined.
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

// recordPaymentAnomalyTx marks the invoice with kind, the PaymentIntent and
// the captured amount, unless it has this kind and PaymentIntent already. It
// returns whether it wrote. Of two callers with the same anomaly, the second
// waits for the row lock and then writes nothing.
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
