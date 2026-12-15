-- +goose Up
-- Rewrites the column comment on invoices.charge_attempt_seq, which psql's
-- \d+ shows. Ending an attempt whose PaymentIntent took no payment
-- (EndAttemptWithoutPayment) moves the counter now too, so that attempt's
-- late write of its outcome is refused.
COMMENT ON COLUMN invoices.charge_attempt_seq IS 'Seeds the Stripe charge idempotency key (hardcount_inv_<id>_<seq>). Three kinds of write move it: every write of stripe_payment_intent_id, which records a charge attempt''s outcome; ending an attempt that took no payment (EndUnstampedAttempt, EndAttemptWithoutPayment); and a claim that takes an ended charge hold. Nothing else moves it.';

-- +goose Down
COMMENT ON COLUMN invoices.charge_attempt_seq IS 'Seeds the Stripe charge idempotency key (hardcount_inv_<id>_<seq>). Three kinds of write move it: every write of stripe_payment_intent_id, which records a charge attempt''s outcome; ending an attempt that confirmed nothing (EndUnstampedAttempt); and a claim that takes an ended charge hold. Nothing else moves it.';
