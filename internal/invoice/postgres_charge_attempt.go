package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// An invoice's charge attempts: their rows, and what Stripe said about each.

// EndAttemptWithoutPayment ends a charge whose PaymentIntent took no money and
// never will: no bank answered, and it is canceled at Stripe.
// payment.Reconciler calls it for an invoice whose payment is unknown on that
// PaymentIntent.
//
// payment_status becomes 'failed', and the invoice leaves the automatic
// charge's queue, when:
//
//   - a bank declined an earlier attempt (failure_notified_pi is set);
//   - or the invoice is finalized and already out of that queue
//     (auto_charge_pending is false), as after Stripe refused a charge
//     outright.
//
// Then only Collect payment charges it. The dashboard's Home page lists failed
// invoices, but not a pending one that nothing will charge.
//
// Otherwise it becomes 'pending', for:
//
//   - a finalized invoice in the queue, which the automatic charge takes;
//   - an unpaid top-up, which the customer or the operator can pay;
//   - a voided invoice, so that the Reconciler stops asking about it.
//
// It sends no email, because no bank declined anything. It clears the charge
// hold and moves the counter, so a charge that stalled cannot write its late
// failure over the next one (domain/charge_hold.go). The attempt is recorded
// as failed with reason in the same transaction.
//
// It writes only while the invoice is still unknown on this PaymentIntent.
// Otherwise it would undo a payment or a decline recorded since. It then
// returns false.
func (s *PostgresStore) EndAttemptWithoutPayment(ctx context.Context, tenantID, id, paymentIntentID, reason string) (domain.InvoicePaymentStatus, bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return "", false, err
	}
	defer postgres.Rollback(tx)

	var status domain.InvoicePaymentStatus
	err = tx.QueryRowContext(ctx, `
		UPDATE invoices SET
			auto_charge_claimed_until = NULL,
			charge_attempt_seq = charge_attempt_seq + 1,
			last_payment_error = NULL,
			updated_at = now(),
			payment_status = CASE
				WHEN failure_notified_pi IS NOT NULL
				  OR (status = 'finalized' AND NOT auto_charge_pending)
				THEN 'failed' ELSE 'pending' END,
			auto_charge_pending = auto_charge_pending AND failure_notified_pi IS NULL
		WHERE id = $1 AND payment_status = 'unknown' AND stripe_payment_intent_id = $2
		RETURNING payment_status
	`, id, paymentIntentID).Scan(&status)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if err := closeAttemptTx(ctx, tx, id, paymentIntentID, reason); err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return status, true, nil
}

// closeAttemptTx records an attempt that took no money as failed, with reason.
// It changes only an attempt without a result (pending or unknown).
func closeAttemptTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID, reason string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE invoice_charge_attempts SET outcome = 'failed', provider_reason = $3, updated_at = now()
		WHERE invoice_id = $1 AND stripe_payment_intent_id = $2 AND outcome IN ('pending', 'unknown')
	`, invoiceID, paymentIntentID, reason)
	return err
}

// RecordProviderSync saves the PaymentIntent status that the reconciler just
// read at Stripe, and when.
//
// It changes nothing else, and two columns must stay as they are:
//
//   - charge_attempt_seq is part of the Stripe idempotency key (ADR-105).
//     Moving it without a new attempt would let the next charge make a second
//     PaymentIntent beside a live one, and the customer could pay twice
//     (ADR-107).
//   - updated_at says since when the invoice has been stuck. It is shown in
//     the notice, and the reconciler goes by it.
func (s *PostgresStore) RecordProviderSync(ctx context.Context, tenantID, id, providerStatus string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	if _, err := tx.ExecContext(ctx, `
		UPDATE invoices
		SET provider_payment_status = $1, provider_synced_at = now()
		WHERE id = $2
	`, providerStatus, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ListUnknownPayments returns the invoices whose charge has no result yet and
// that were last updated before olderThan, for the reconciler. Newer ones are
// left out, because the webhook records the result of most. It reads across
// tenants, in ctx's mode.
//
// It also returns an invoice that an operator recorded as paid while its
// charge had no result. Recording the payment cleared the invoice's
// PaymentIntent, so it is returned with the attempt's. The reconciler then
// asks until Stripe answers (Reconciler.reconcileAfterOfflinePayment).
func (s *PostgresStore) ListUnknownPayments(ctx context.Context, olderThan time.Time, limit int) ([]domain.Invoice, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	if limit <= 0 {
		limit = 50
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT `+invCols+` FROM invoices
		WHERE payment_status = 'unknown'
		  AND updated_at < $1
		  AND livemode = $2
		  -- This sweep resolves by reading the PaymentIntent by id. A charge
		  -- saves its PaymentIntent before confirming, so an unclear outcome
		  -- always names one; a row without one has nothing to read.
		  AND COALESCE(stripe_payment_intent_id, '') <> ''
		  -- Not while a charge still holds the invoice: its charger stamped
		  -- the invoice unknown before confirming (ADR-137) and may be waiting
		  -- for Stripe's answer, and a check now would cancel a payment that
		  -- is about to succeed. The hold ends within minutes.
		  AND `+domain.ChargeHoldFreeSQL("invoices")+`
		  -- Not a voided invoice whose charge has been flagged as a payment to
		  -- refund (payment.received_on_voided_invoice): its outcome is known,
		  -- and it stays unknown because a voided invoice is never paid.
		  AND NOT (status = 'voided'
		       AND payment_anomaly_payment_intent_id IS NOT DISTINCT FROM stripe_payment_intent_id)
		UNION ALL
		SELECT `+openAttemptInvCols+`
		FROM invoices i
		JOIN invoice_charge_attempts a ON a.tenant_id = i.tenant_id AND a.invoice_id = i.id
		WHERE i.status = 'paid' AND i.paid_out_of_band
		  AND a.outcome IN ('pending', 'unknown') AND a.stripe_payment_intent_id <> ''
		  AND i.updated_at < $1
		  AND i.livemode = $2
		-- Least-recently-observed first, never-observed ahead of everything
		-- (migration 0167): every poll stamps provider_synced_at, so a row that
		-- cannot be resolved rotates to the back and never keeps this LIMITed
		-- queue from a newly unclear charge. Such rows are ordered last, not
		-- left out: the sweep is what notices when their payment finishes.
		ORDER BY provider_synced_at ASC NULLS FIRST, updated_at ASC
		LIMIT $3
	`, olderThan, livemode, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var invoices []domain.Invoice
	for rows.Next() {
		var inv domain.Invoice
		if err := rows.Scan(s.scanInvDest(&inv)...); err != nil {
			return nil, err
		}
		invoices = append(invoices, inv)
	}
	return invoices, rows.Err()
}

// openAttemptInvCols is invCols of invoices i, with the PaymentIntent of the
// charge attempt a in place of the invoice's.
var openAttemptInvCols = func() string {
	cols := qualifiedInvCols("i")
	own := "COALESCE(i.stripe_payment_intent_id,'')"
	if strings.Count(cols, own) != 1 {
		panic("openAttemptInvCols: invCols no longer reads stripe_payment_intent_id as " + own)
	}
	return strings.Replace(cols, own, "a.stripe_payment_intent_id", 1)
}()

// EndAttemptAfterOfflinePayment records an attempt as failed when Stripe says
// that it took no money and the invoice has been paid offline. declineCode is
// the bank's, if any. The invoice does not change. It returns whether there
// was such an attempt without a result.
//
// It locks the attempt and not the invoice. After that it waits for nothing,
// so it cannot block a payment that holds the invoice and waits for the
// attempt.
func (s *PostgresStore) EndAttemptAfterOfflinePayment(ctx context.Context, tenantID, invoiceID, paymentIntentID, reason, declineCode string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return false, err
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(ctx, `
		UPDATE invoice_charge_attempts a SET outcome = 'failed', provider_reason = $3,
			decline_code = CASE WHEN $4 <> '' THEN $4 ELSE a.decline_code END, updated_at = now()
		FROM invoices i
		WHERE a.invoice_id = $1 AND a.stripe_payment_intent_id = $2 AND a.outcome IN ('pending', 'unknown')
		  AND i.id = a.invoice_id AND i.status = 'paid' AND i.paid_out_of_band`,
		invoiceID, paymentIntentID, reason, declineCode)
	if err != nil {
		return false, fmt.Errorf("end attempt %s after an offline payment: %w", paymentIntentID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// upsertChargeAttemptTx records Stripe's answer about an attempt, in the
// transaction that changes the invoice, so that the two always agree
// (ADR-103). It is for a payment, a failure or an anomaly. It never replaces a
// success, and replaces any other result.
//
// On an attempt that exists, it keeps the trigger, the actor and the time.
// When there is none, because the customer paid on the hosted page, it adds
// one with the trigger 'external'. That one has no actor, because Stripe does
// not say who paid, and the time at which the answer arrived
// (clock.AtArrival).
//
// declineCode and paymentMethodID are empty when the answer does not have
// them. What was recorded before is then kept, so a hard decline is not lost.
//
// recordChargeAttemptTx is the other writer. It records Hardcount's own
// charge: before the confirm, when Stripe refuses it, and when the confirm
// gets no clear answer. It replaces neither a success, nor a failure with
// 'pending' or 'unknown'. On an 'external' attempt it sets its own trigger,
// actor and time, because Hardcount did make it.
func upsertChargeAttemptTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID, paymentIntentID string, outcome domain.ChargeAttemptOutcome, reason string, amountCents int64, declineCode, stripePaymentMethodID string) error {
	if paymentIntentID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO invoice_charge_attempts
			(tenant_id, invoice_id, stripe_payment_intent_id, trigger_source,
			 outcome, provider_reason, amount_cents, occurred_at,
			 decline_code, stripe_payment_method_id, effective_at)
		VALUES ($1, $2, $3, 'external', $4, $5, $6, now(), $7, $8, $9)
		ON CONFLICT (tenant_id, stripe_payment_intent_id)
			WHERE stripe_payment_intent_id <> ''
		DO UPDATE SET
			outcome = CASE WHEN invoice_charge_attempts.outcome = 'succeeded'
				THEN invoice_charge_attempts.outcome ELSE EXCLUDED.outcome END,
			provider_reason = CASE WHEN EXCLUDED.provider_reason <> ''
				THEN EXCLUDED.provider_reason ELSE invoice_charge_attempts.provider_reason END,
			amount_cents = CASE WHEN EXCLUDED.amount_cents > 0
				THEN EXCLUDED.amount_cents ELSE invoice_charge_attempts.amount_cents END,
			decline_code = CASE WHEN EXCLUDED.decline_code <> ''
				THEN EXCLUDED.decline_code ELSE invoice_charge_attempts.decline_code END,
			stripe_payment_method_id = CASE WHEN EXCLUDED.stripe_payment_method_id <> ''
				THEN EXCLUDED.stripe_payment_method_id ELSE invoice_charge_attempts.stripe_payment_method_id END,
			updated_at = now()`,
		tenantID, invoiceID, paymentIntentID, outcome, reason, amountCents, declineCode, stripePaymentMethodID, clock.Now(ctx).UTC())
	if err != nil {
		return fmt.Errorf("upsert charge attempt in settle tx: %w", err)
	}
	return nil
}

// RecordChargeAttempt records a charge that Hardcount made (ADR-102), with the
// rules at upsertChargeAttemptTx. One PaymentIntent has one row. An attempt
// without a PaymentIntent, because Stripe refused it outright, always gets a
// new row. The attempt's time is ctx's.
//
// The actor is whoever asked for the charge (ADR-128): the operator or API key
// behind Collect payment, and also behind a finalize, whose charge is an
// auto_charge. The actor is the system when nobody asked, as at a period's
// end.
//
// It does not lock the invoice, and no payment waits for it. With a
// PaymentIntent it is called only after StampPendingConfirm has written the
// row. Without one it adds a new row, which no other write touches.
func (s *PostgresStore) RecordChargeAttempt(ctx context.Context, tenantID string, a domain.InvoiceChargeAttempt) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)
	if err := recordChargeAttemptTx(ctx, tx, tenantID, a); err != nil {
		return err
	}
	return tx.Commit()
}

// StampPendingConfirm is what a charge writes between creating its
// PaymentIntent and confirming it (ADR-137). In one transaction it puts the
// PaymentIntent on the invoice, sets payment_status to 'unknown' and records
// the attempt. The charge confirms only when this returns true. However the
// confirm ends, the invoice then names the payment that may be taking money.
// The reconciler asks Stripe about it, and no other charge starts meanwhile.
//
// It writes only when all of these are true, so that a charge never confirms
// in place of another (domain/charge_hold.go):
//
//   - The hold is the caller's. Otherwise another charge has taken the
//     invoice.
//   - The hold has not ended, by clock_timestamp(). now() is the time at which
//     the transaction began, and would let through a charge that stalled after
//     that.
//   - charge_attempt_seq is the one in the idempotency key. Otherwise the
//     invoice changed after the charge read it: a late failure report moves
//     the counter and leaves the hold.
//
// The status, the payment status and the amount due are not checked:
//
//   - Whatever changes a status also clears the hold or moves the counter.
//   - While a card is charged, only the payment itself changes the amount due.
//     Lines never change, tax is added only to a draft, and credit pays only
//     usage invoices, which no card is charged for.
//
// Anything new that changes the amount due must keep to this.
func (s *PostgresStore) StampPendingConfirm(ctx context.Context, tenantID string, a domain.InvoiceChargeAttempt, hold domain.ChargeHold, attemptSeq int64) (domain.Invoice, bool, error) {
	if !hold.Held() || a.StripePaymentIntentID == "" {
		return domain.Invoice{}, false, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	defer postgres.Rollback(tx)

	// Lock the row before the UPDATE reads the clock. The hosted page's claim
	// (ClaimOpenAudited) holds a share lock while it checks whether the hold
	// has ended. After waiting for it here, the UPDATE reads a later time, so
	// if the page found the hold ended, the UPDATE does too. The UPDATE alone
	// would read the clock first and then wait, and Postgres would not check
	// again.
	//
	// The lock also puts the invoice before the attempt, the order that a
	// payment uses. The other order could deadlock.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM invoices WHERE id = $1 FOR NO KEY UPDATE`, a.InvoiceID); err != nil {
		return domain.Invoice{}, false, fmt.Errorf("stamp pending confirm: lock the invoice: %w", err)
	}
	var inv domain.Invoice
	err = tx.QueryRowContext(ctx, `
		UPDATE invoices SET payment_status = 'unknown', stripe_payment_intent_id = $2,
			last_payment_error = NULL, updated_at = $3,
			charge_attempt_seq = charge_attempt_seq + 1
		WHERE id = $1 AND charge_attempt_seq = $4
		  AND auto_charge_claimed_until = $5 AND auto_charge_claimed_until > clock_timestamp()
		RETURNING `+invCols,
		a.InvoiceID, a.StripePaymentIntentID, clock.Now(ctx), attemptSeq, hold.Until,
	).Scan(s.scanInvDest(&inv)...)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Invoice{}, false, nil
	}
	if err != nil {
		return domain.Invoice{}, false, fmt.Errorf("stamp pending confirm: %w", err)
	}
	if err := recordChargeAttemptTx(ctx, tx, tenantID, a); err != nil {
		return domain.Invoice{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Invoice{}, false, err
	}
	return inv, true, nil
}

// recordChargeAttemptTx writes the attempt of RecordChargeAttempt in tx.
func recordChargeAttemptTx(ctx context.Context, tx *sql.Tx, tenantID string, a domain.InvoiceChargeAttempt) error {
	actorType, actorID := audit.ResolveActor(ctx)
	effectiveAt := clock.Now(ctx).UTC()
	var err error

	if a.StripePaymentIntentID == "" {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO invoice_charge_attempts
				(tenant_id, invoice_id, stripe_payment_intent_id, trigger_source,
				 outcome, provider_reason, amount_cents, occurred_at, effective_at,
				 decline_code, stripe_payment_method_id, actor_type, actor_id)
			VALUES ($1, $2, '', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			tenantID, a.InvoiceID, a.Trigger, a.Outcome, a.ProviderReason,
			a.AmountCents, a.OccurredAt, effectiveAt,
			a.DeclineCode, a.StripePaymentMethodID, actorType, actorID,
		)
	} else {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO invoice_charge_attempts
				(tenant_id, invoice_id, stripe_payment_intent_id, trigger_source,
				 outcome, provider_reason, amount_cents, occurred_at, effective_at,
				 decline_code, stripe_payment_method_id, actor_type, actor_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT (tenant_id, stripe_payment_intent_id)
				WHERE stripe_payment_intent_id <> ''
			DO UPDATE SET
				-- A row that recorded success keeps it. A row a sweep closed
				-- as failed keeps that too against a late "pending" or
				-- "unknown" note from a charger that stalled past its hold:
				-- the sweep's 'failed' knows more than that note.
				outcome = CASE WHEN invoice_charge_attempts.outcome = 'succeeded'
						OR (invoice_charge_attempts.outcome = 'failed' AND EXCLUDED.outcome IN ('pending', 'unknown'))
					THEN invoice_charge_attempts.outcome ELSE EXCLUDED.outcome END,
				provider_reason = CASE WHEN EXCLUDED.provider_reason <> ''
						AND NOT (invoice_charge_attempts.outcome = 'failed' AND EXCLUDED.outcome IN ('pending', 'unknown'))
					THEN EXCLUDED.provider_reason ELSE invoice_charge_attempts.provider_reason END,
				amount_cents = CASE WHEN EXCLUDED.amount_cents > 0
					THEN EXCLUDED.amount_cents ELSE invoice_charge_attempts.amount_cents END,
				-- Kept when this write does not know them: see
				-- upsertChargeAttemptTx.
				decline_code = CASE WHEN EXCLUDED.decline_code <> ''
					THEN EXCLUDED.decline_code ELSE invoice_charge_attempts.decline_code END,
				stripe_payment_method_id = CASE WHEN EXCLUDED.stripe_payment_method_id <> ''
					THEN EXCLUDED.stripe_payment_method_id ELSE invoice_charge_attempts.stripe_payment_method_id END,
				-- The writer that made the attempt owns its date, by the same
				-- trigger_source rule as below: an early report's settle stamps
				-- the settle's time, this writer stamps the charge's own
				-- instant.
				effective_at = CASE WHEN invoice_charge_attempts.trigger_source = 'external'
					THEN EXCLUDED.effective_at ELSE invoice_charge_attempts.effective_at END,
				-- A report that beat this writer (its webhook arrived first)
				-- inserted the row as 'external'. This writer made the attempt,
				-- so its trigger is the truth: the timeline label and the
				-- attempt order (hardcountAttemptStandingTx) both read it.
				trigger_source = CASE WHEN invoice_charge_attempts.trigger_source = 'external'
					THEN EXCLUDED.trigger_source ELSE invoice_charge_attempts.trigger_source END,
				-- The actor goes with the trigger: a report's row has none.
				-- Every SET reads the row as it was, so the two CASEs agree.
				actor_type = CASE WHEN invoice_charge_attempts.trigger_source = 'external'
					THEN EXCLUDED.actor_type ELSE invoice_charge_attempts.actor_type END,
				actor_id = CASE WHEN invoice_charge_attempts.trigger_source = 'external'
					THEN EXCLUDED.actor_id ELSE invoice_charge_attempts.actor_id END,
				updated_at = now()`,
			tenantID, a.InvoiceID, a.StripePaymentIntentID, a.Trigger, a.Outcome,
			a.ProviderReason, a.AmountCents, a.OccurredAt, effectiveAt,
			a.DeclineCode, a.StripePaymentMethodID, actorType, actorID,
		)
	}
	if err != nil {
		return fmt.Errorf("record charge attempt: %w", err)
	}
	return nil
}

// RetryBlockingDecline returns Stripe's decline code when charging this card
// for this invoice again would not help, or "". That is so for two kinds of
// decline:
//
//   - a hard decline (domain.IsHardDecline), on any attempt with the card. The
//     bank refused it for good, whatever came later;
//   - authentication_required (domain.IsAuthenticationRequired), on the newest
//     attempt with a decline code. The customer must confirm the payment,
//     which they cannot do when Hardcount charges. A later ordinary decline
//     replaces it.
//
// It is about one card on one invoice. Another card, or another invoice, can
// still be charged.
//
// The query puts hard declines first and then the newest, and takes one.
func (s *PostgresStore) RetryBlockingDecline(ctx context.Context, tenantID, invoiceID, stripePaymentMethodID string) (string, error) {
	if stripePaymentMethodID == "" {
		return "", nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return "", err
	}
	defer postgres.Rollback(tx)

	var code string
	err = tx.QueryRowContext(ctx, `
		SELECT decline_code FROM invoice_charge_attempts
		WHERE invoice_id = $1 AND stripe_payment_method_id = $2
		  AND decline_code <> ''
		ORDER BY decline_code = ANY($3::text[]) DESC, created_at DESC, id DESC
		LIMIT 1`,
		invoiceID, stripePaymentMethodID, domain.HardDeclineCodes(),
	).Scan(&code)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read retry-blocking decline on card: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if !domain.NeedsCustomerAction(code) {
		return "", nil
	}
	return code, nil
}

// RetryBlockingDeclinesOnDefaultCards is RetryBlockingDecline for a page of
// invoices, each with its customer's current default card. Invoices without
// such a decline are absent.
func (s *PostgresStore) RetryBlockingDeclinesOnDefaultCards(ctx context.Context, tenantID string, invoiceIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(invoiceIDs))
	if len(invoiceIDs) == 0 {
		return out, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT ON (a.invoice_id) a.invoice_id, a.decline_code
		FROM invoice_charge_attempts a
		JOIN invoices i ON i.id = a.invoice_id
		JOIN payment_methods pm ON pm.customer_id = i.customer_id
			AND pm.is_default AND pm.detached_at IS NULL
			AND pm.stripe_payment_method_id = a.stripe_payment_method_id
		WHERE a.invoice_id = ANY($1::text[])
		  AND a.stripe_payment_method_id <> ''
		  AND a.decline_code <> ''
		ORDER BY a.invoice_id, a.decline_code = ANY($2::text[]) DESC, a.created_at DESC, a.id DESC`,
		invoiceIDs, domain.HardDeclineCodes())
	if err != nil {
		return nil, fmt.Errorf("read retry-blocking declines on default cards: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, code string
		if err := rows.Scan(&id, &code); err != nil {
			return nil, err
		}
		if domain.NeedsCustomerAction(code) {
			out[id] = code
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// ListChargeAttemptsByInvoice implements Store.
func (s *PostgresStore) ListChargeAttemptsByInvoice(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceChargeAttempt, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, invoice_id, stripe_payment_intent_id, trigger_source,
		       outcome, provider_reason, amount_cents, occurred_at, effective_at,
		       livemode, created_at, updated_at, decline_code, stripe_payment_method_id
		FROM invoice_charge_attempts
		WHERE invoice_id = $1
		ORDER BY occurred_at, created_at`,
		invoiceID,
	)
	if err != nil {
		return nil, fmt.Errorf("list charge attempts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.InvoiceChargeAttempt
	for rows.Next() {
		var a domain.InvoiceChargeAttempt
		if err := rows.Scan(&a.ID, &a.TenantID, &a.InvoiceID, &a.StripePaymentIntentID,
			&a.Trigger, &a.Outcome, &a.ProviderReason, &a.AmountCents, &a.OccurredAt,
			&a.EffectiveAt, &a.Livemode, &a.CreatedAt, &a.UpdatedAt, &a.DeclineCode, &a.StripePaymentMethodID); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
