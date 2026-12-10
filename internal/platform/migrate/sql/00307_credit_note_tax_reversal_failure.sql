-- +goose Up
-- A credit note whose tax reversal at Stripe Tax failed keeps the failure's
-- message and the time of its next try. The dashboard shows the message
-- under the note, and the reversal sweep takes only notes whose next try
-- has come, so notes that keep failing no longer hold the front of its list.
-- Both stay NULL on rows from before this release: such a note is tried on
-- the next sweep, as it was.
ALTER TABLE credit_notes ADD COLUMN tax_reversal_error TEXT;
ALTER TABLE credit_notes ADD COLUMN tax_reversal_next_try_at TIMESTAMPTZ;

-- +goose Down
ALTER TABLE credit_notes DROP COLUMN tax_reversal_next_try_at;
ALTER TABLE credit_notes DROP COLUMN tax_reversal_error;
