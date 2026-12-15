-- +goose Up
-- Rewrites the column comment on invoices.charge_attempt_seq, which psql's
-- \d+ shows. It said only a write of stripe_payment_intent_id moves the
-- counter, and never a claim. Two more writes move it now: ending an attempt
-- that confirmed nothing, and a claim that takes an ended charge hold.
COMMENT ON COLUMN invoices.charge_attempt_seq IS 'Seeds the Stripe charge idempotency key (hardcount_inv_<id>_<seq>). Three kinds of write move it: every write of stripe_payment_intent_id, which records a charge attempt''s outcome; ending an attempt that confirmed nothing (EndUnstampedAttempt); and a claim that takes an ended charge hold. Nothing else moves it.';

-- +goose Down
COMMENT ON COLUMN invoices.charge_attempt_seq IS 'Seeds the Stripe charge idempotency key (hardcount_inv_<id>_<seq>). Bumped ONLY by writes that record a charge attempt outcome — i.e. every UPDATE that stamps stripe_payment_intent_id. Never bumped by the auto-charge lease, and never by unrelated writers.';
