-- +goose Up
-- Adds the counter that seeds Retry refund's Stripe idempotency key, so the
-- press after a refusal sends a new key, and every press until Stripe's next
-- answer is recorded sends the same one. Every existing note starts at 0;
-- no release has sent a key built from it. A constant default adds the
-- column without rewriting the table.
ALTER TABLE credit_notes ADD COLUMN refund_attempt_seq bigint NOT NULL DEFAULT 0;
COMMENT ON COLUMN credit_notes.refund_attempt_seq IS 'Seeds Retry refund''s Stripe idempotency key (hardcount_cn_<id>_r<seq>). Moves by one in the write that records Stripe''s answer to a refund request: a refund Stripe returned, a refusal Stripe ran, or a refund found in Stripe by the note''s metadata and adopted; and when the refund is marked returned another way, which ends it. A refund-status write of Retry refund, or of the refund request sent when the note is issued, is skipped when the counter moved since its read.';

-- +goose Down
ALTER TABLE credit_notes DROP COLUMN refund_attempt_seq;
