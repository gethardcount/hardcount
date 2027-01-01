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

// EndAttemptWithoutPayment ends a charge attempt whose PaymentIntent took no
// payment and never will: no confirm got an answer from a bank, and it is
// canceled at Stripe. payment.Reconciler calls it for an invoice left unknown
// on that PaymentIntent.
//
// It sets payment_status to 'failed' in two cases, and Collect payment is
// then the only charge an open invoice gets:
//   - a bank declined an earlier attempt (failure_notified_pi is set);
//   - the invoice is finalized and out of the automatic charge's queue
//     (auto_charge_pending false), as after Stripe refused a charge
//     outright.
//
// Either way the invoice is left out of that queue. The dashboard's Home page
// lists a failed open invoice; a pending one that nothing charges would sit
// unseen.
//
// It sets 'pending' in every other case:
//   - a finalized invoice still queued, which the automatic charge takes;
//   - an unpaid top-up, which the customer pays on its hosted page or an
//     operator charges with Collect payment;
//   - a voided invoice that no bank declined before. An operator may void
//     an unknown invoice once its charge hold has ended, and the void
//     cancels the PaymentIntent. This call then ends the attempt, so the
//     Reconciler stops reading the invoice.
//
// No payment-failed email: that is for a bank's answer. The charge hold and
// last_payment_error are cleared, and the counter moves, so a charger that
// stalled in its confirm cannot write its late failure over the next charge
// (domain/charge_hold.go).
//
// It applies only while the invoice is still unknown on this PaymentIntent.
// Without that check it would undo a payment or a decline recorded since; it
// then changes nothing and returns false. The attempt's row is recorded as
// failed with reason in the same transaction, so the timeline does not show
// it open.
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

// closeAttemptTx records an attempt Hardcount ended without a bank's answer
// (its PaymentIntent took no money) as failed, with reason. Only an open row
// (pending or unknown) moves: a row a report already settled keeps its
// outcome.
func closeAttemptTx(ctx context.Context, tx *sql.Tx, invoiceID, paymentIntentID, reason string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE invoice_charge_attempts SET outcome = 'failed', provider_reason = $3, updated_at = now()
		WHERE invoice_id = $1 AND stripe_payment_intent_id = $2 AND outcome IN ('pending', 'unknown')
	`, invoiceID, paymentIntentID, reason)
	return err
}

// RecordProviderSync stamps what the reconciler just observed at the provider:
// the verbatim PaymentIntent status and the moment we looked (migration 0167).
//
// It is deliberately the NARROWEST possible write. It does not touch
// payment_status, stripe_payment_intent_id, charge_attempt_seq or updated_at —
// which matters more than it looks:
//
//   - charge_attempt_seq seeds the Stripe idempotency key (ADR-105). Bumping it
//     from an OBSERVATION would rotate the key without an attempt having
//     happened, so the next retry could open a second PaymentIntent beside a
//     live one. That is the exact double charge ADR-107 exists to prevent.
//   - updated_at feeds the attention banner's "since" and this sweep's own
//     staleness gate. Touching it every 5 minutes would reset the operator's
//     age signal forever and make a stuck invoice look permanently fresh.
//
// So the poll records only what it learned, and the row's money state and age
// remain the settle path's to write.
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

// ListUnknownPayments returns invoices whose charge has no result yet and
// whose last update is older than olderThan, for the reconciler to read at
// Stripe. The wait lets the webhook settle most of them first. TxBypass
// crosses tenants; the livemode filter keeps test-mode rows out of a live run
// (see #13).
//
// It also lists an invoice paid out of band whose charge attempt is still
// open: an operator recorded a payment on it while its charge was unclear,
// and the paid write cleared its PaymentIntent. The row comes back with the
// attempt's PaymentIntent, so the sweep reads that charge until Stripe
// answers (Reconciler.reconcileAfterOfflinePayment).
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

// openAttemptInvCols is invCols read from invoices i, with the PaymentIntent of
// its charge attempt a in place of the invoice's own.
var openAttemptInvCols = func() string {
	cols := qualifiedInvCols("i")
	own := "COALESCE(i.stripe_payment_intent_id,'')"
	if strings.Count(cols, own) != 1 {
		panic("openAttemptInvCols: invCols no longer reads stripe_payment_intent_id as " + own)
	}
	return strings.Replace(cols, own, "a.stripe_payment_intent_id", 1)
}()

// EndAttemptAfterOfflinePayment marks as failed the open attempt on
// paymentIntentID of an invoice paid out of band, when Stripe's final answer
// is that it took no money: with reason, and the bank's decline code if any.
// The invoice is left as it is. It reports whether an open attempt was closed.
//
// It locks only the attempt row, not the invoice: it waits on nothing after
// that lock, so a settle holding the invoice and waiting for this row cannot
// deadlock with it.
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

// upsertChargeAttemptTx resolves an attempt's outcome INSIDE the caller's
// settle transaction (ADR-103). Atomic with the invoice's own state flip:
// the attempt fact and the invoice's truth about that same payment can
// never disagree, which is what lets the timeline render payments from
// ONE owner and drop the Stripe-webhook fallback tier.
//
// Insert-time identity (trigger_source, effective_at, the actor) is
// preserved by the ON CONFLICT — the chokepoint knows those; a settle does
// not. A settle for a PaymentIntent Hardcount never minted (hosted checkout)
// INSERTS here, and that row is the only record of the attempt. It records
// no actor: the report does not know who paid, and its ctx (a webhook, the
// reconciler) would name the system, which did not.
//
// That inserted row is dated at the settle's time, read from ctx: when
// Stripe's answer arrived (clock.AtArrival).
//
// declineCode and paymentMethodID are what the report knows about a decline
// (#966); an empty value keeps what an earlier writer recorded, so a source
// that did not say (a reconciler read, a success) never erases a hard
// decline another source put on record.
//
// Two functions upsert an attempt row, with different conflict rules:
//   - This one records Stripe's answer, succeeded or failed, from a settle
//     (a webhook, the Reconciler, or the charge's own answer) or for a
//     payment anomaly (RecordPaymentAnomaly). It never
//     replaces a recorded success, and replaces any other outcome. On an
//     existing row it leaves trigger, actor and date as they are.
//   - recordChargeAttemptTx records Hardcount's own charge request, which
//     may write 'pending' or 'unknown'. It never replaces a recorded
//     success, and never replaces a recorded failure with 'pending' or
//     'unknown'. On a row upsertChargeAttemptTx inserted (trigger
//     'external') it writes its own trigger, actor and date, since its
//     caller made the attempt.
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

// RecordChargeAttempt writes one charge attempt (ADR-102), upserting by
// PaymentIntent id: the create-time writer inserts the row and the
// settle paths (webhook, inline, reconciler) resolve its outcome in
// place — one attempt, one row. Monotonicity: 'succeeded' is terminal
// (a settle can never un-succeed an attempt); every other outcome may
// advance, including failed → succeeded (3DS second try on one PI).
// effective_at and trigger_source are kept on conflict, except over an
// 'external' row left by a report that arrived first: the charge call made
// the attempt, so its values win. effective_at is ctx's instant: the
// charge's action. Empty-PI attempts (the PI create itself failed)
// insert-only; there is no twin to dedup against.
//
// The actor (ADR-128 §4) is whoever's request led to the charge, resolved
// from ctx as the audit log resolves it. That is the operator or API key
// behind Charge now, and also behind POST /v1/invoices/{id}/finalize, whose
// charge is an auto_charge made on their request. Only charges no request
// started (cycle close, the auto-charge sweep) record the system,
// so (auto_charge, user) and (auto_charge, api_key) are valid pairs. The
// actor follows trigger_source: kept once written, and filled in on a row a
// report inserted first, which has none.
//
// It takes no lock on the invoice. With a PaymentIntent it is called only
// after the charge's stamp applied, as a charge confirms only a PaymentIntent
// it stamped (ADR-137), so it updates the row the stamp wrote. With none it
// inserts a row the PaymentIntent's unique index (invoice_charge_attempts_pi)
// leaves out, so no settle can wait for it.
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

// StampPendingConfirm is the charge's write between creating its PaymentIntent
// and confirming it (ADR-137). In one transaction it puts the PaymentIntent on
// the invoice, sets payment_status 'unknown' and records the attempt. The
// charge confirms only if it applied. So however the confirm ends (a crash, a
// timeout, a 500), the invoice names the payment that may be taking money: the
// reconciler reads that PaymentIntent, and no claim takes the invoice
// meanwhile.
//
// It applies only when all of these hold (domain/charge_hold.go):
//   - The hold is the one the caller wrote. Without it, a charge whose hold
//     another claim has taken would confirm beside the new owner.
//   - The hold has not ended, read with clock_timestamp() so that a charge
//     paused after BEGIN does not pass on an ended hold. Without it, a
//     charge that stalled past its hold would confirm after it became free.
//   - charge_attempt_seq is the one the idempotency key was built from.
//     Without it, the charge would confirm on a read that a later write has
//     changed: a failure report about an earlier PaymentIntent moves the
//     counter and leaves the hold.
//
// All three prevent the harm the stamp exists for: confirming a payment that
// is not this charge's own. The invoice's status, payment status and amount
// due need no check (ADR-137):
//   - A write that changes the status or payment status of an invoice a card
//     can pay clears the hold or moves the counter in the same transaction.
//   - Nothing changes the amount due of an invoice a card is charging but the
//     write that pays it. Lines are written with the invoice, and
//     finalize-time tax only on an operator's draft: Service.Finalize goes by the billing reason, which
//     only the insert writes. Credit is drawn only on a usage invoice, and no
//     card charge is started for one (PaidFromCreditOnly, in the engine's
//     collect and in Collect payment). A later writer of the amount due must
//     keep both.
//
// It returns the invoice as stamped; false when nothing was written.
func (s *PostgresStore) StampPendingConfirm(ctx context.Context, tenantID string, a domain.InvoiceChargeAttempt, hold domain.ChargeHold, attemptSeq int64) (domain.Invoice, bool, error) {
	if !hold.Held() || a.StripePaymentIntentID == "" {
		return domain.Invoice{}, false, nil
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.Invoice{}, false, err
	}
	defer postgres.Rollback(tx)

	// Lock the row before the UPDATE reads the clock. A hosted page's claim
	// (ClaimOpenAudited) holds a share lock while it reads whether the hold has
	// ended. Waiting here first means that claim has committed before
	// clock_timestamp() is read: if it saw the hold ended, the stamp sees it
	// ended too and refuses. The UPDATE alone would not do: it reads the
	// clock before it waits for the share lock, and a share lock changes
	// nothing on the row, so PostgreSQL does not check the WHERE again. The
	// lock is held to the commit, so the attempt row below is written after
	// the invoice row, the order a settle keeps: the other order deadlocks
	// against it (#989).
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

// recordChargeAttemptTx inserts or upserts the attempt row (RecordChargeAttempt's
// rules) inside tx.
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
				-- Kept when this write does not know them (#966): see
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

// RetryBlockingDecline returns the Stripe decline code that makes Retry the
// wrong offer for this card on this invoice, or "". Two codes do:
//   - a hard decline (domain.IsHardDecline, #966) on any attempt with the
//     card: the bank refused it for good, so it decides whatever came after;
//   - otherwise authentication_required (domain.IsAuthenticationRequired) on
//     the newest attempt with the card that names a decline code: the bank
//     wants the customer to confirm the payment, which an off-session retry
//     cannot do. A later ordinary decline (a Collect payment the bank
//     answered differently) is the newer answer and ends it.
//
// Collect asks it about the card it is about to charge, and refuses only a
// hard decline (Service.CardRefusedForGood); the attention notice asks it
// about the default card. The question is per invoice and per card, as
// Stripe Billing's is: another invoice, or another card, is charged as usual.
//
// Hard declines sort first, then the newest row; LIMIT 1 takes the deciding
// row, not because the set is singular.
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
// invoices, each asked about its customer's current default card: invoice id
// → Stripe's decline code, for the invoices where that card's latest answer
// needs the customer to act (domain.NeedsCustomerAction). The attention
// notice reads it, so it says "needs a different card" or "the customer must
// confirm" exactly while that holds. Other invoices are absent. One read for
// the page.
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

// ListChargeAttemptsByInvoice returns the invoice's charge attempts,
// oldest first — the timeline's billing-axis payment facts (ADR-102).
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
