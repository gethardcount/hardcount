-- +goose Up
-- payment_status loses 'processing': 'unknown' covers every charge whose
-- result is not known yet. An invoice left processing becomes unknown and
-- keeps its updated_at, so the reconciler reads it at Stripe on its next run.
--
-- A failed invoice leaves the automatic charge's queue (auto_charge_pending).
-- This release does that in the write that fails it; earlier ones could leave
-- it queued. A Collect payment that got no answer could then put it back to
-- pending, and the automatic charge would take the card unasked. A usage
-- invoice keeps the flag: only credit pays it, and it stays queued for that.
--
-- 00319 validates the CHECK. invoices forces row-level security, so the bypass
-- is turned on to reach every account's rows.
SET LOCAL app.bypass_rls = 'on';
UPDATE invoices SET payment_status = 'unknown' WHERE payment_status = 'processing';
UPDATE invoices SET auto_charge_pending = false
 WHERE payment_status = 'failed' AND auto_charge_pending
   AND COALESCE(billing_reason, '') IN ('', 'manual', 'topup');
ALTER TABLE invoices DROP CONSTRAINT invoices_payment_status_check;
ALTER TABLE invoices ADD CONSTRAINT invoices_payment_status_check
    CHECK (payment_status IN ('pending', 'succeeded', 'failed', 'unknown')) NOT VALID;

-- +goose Down
-- The rows stay as they are: the release before reads unknown too, and the
-- flag does nothing on a failed invoice.
ALTER TABLE invoices DROP CONSTRAINT invoices_payment_status_check;
ALTER TABLE invoices ADD CONSTRAINT invoices_payment_status_check
    CHECK (payment_status IN ('pending', 'processing', 'succeeded', 'failed', 'unknown')) NOT VALID;
