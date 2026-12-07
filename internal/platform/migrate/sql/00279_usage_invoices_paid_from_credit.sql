-- +goose Up
-- A usage invoice, one a subscription's billing made, is paid from the
-- customer's prepaid credit only: no card is charged for it
-- (domain.Invoice.PaidFromCreditOnly). It stays queued for collection until
-- credit settles it, a payment is recorded or it is voided. Each billing run
-- applies the customer's credit to a queued invoice, and the gate and the
-- live balance count it against that credit. This migration puts back in the
-- queue each open usage invoice an earlier release left out of it. The
-- invoices table forces row-level security, so the bypass is turned on to
-- reach every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- The DO block stops the migration, which then changes nothing, while a card
-- payment on an open usage invoice waits for Stripe's answer (processing or
-- unknown). It names each one. Without it, a decline after the upgrade would
-- leave the invoice failed, where no credit settles it. A charge hold on a
-- pending or failed invoice does not stop it: that charge never confirmed a
-- payment (ADR-137), nothing charges a card for the invoice after this
-- release, and the stale-hold sweep clears the hold.
-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: invoice %s (%s), %s cents %s due, payment %s',
                             tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END, invoice_number, id,
                             amount_due_cents, currency, payment_status),
                      '' ORDER BY tenant_id, livemode DESC, invoice_number, id)
      INTO found
      FROM invoices
     WHERE status = 'finalized'
       AND COALESCE(billing_reason, '') NOT IN ('', 'manual', 'topup')
       AND payment_status IN ('processing', 'unknown');
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00279 stops charging cards for usage invoices, and these wait for a card payment''s answer:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. What to do: docs/upgrades.md#migration-00279-usage-invoices-are-paid-from-credit-only';
    END IF;
END
$$;
-- +goose StatementEnd

-- Each open usage invoice goes back in the queue as pending: one a bank
-- declined (failed), and one taken out of the queue. A decline's reason
-- stays in the invoice's charge attempts, which its timeline shows.
UPDATE invoices
   SET payment_status = 'pending',
       auto_charge_pending = TRUE,
       last_payment_error = NULL,
       updated_at = now()
 WHERE status = 'finalized'
   AND COALESCE(billing_reason, '') NOT IN ('', 'manual', 'topup')
   AND (payment_status = 'failed' OR (payment_status = 'pending' AND NOT auto_charge_pending));

-- +goose Down
-- Nothing to undo: a re-queued invoice is pending and queued, a state the
-- earlier release also collects.
SELECT 1;
