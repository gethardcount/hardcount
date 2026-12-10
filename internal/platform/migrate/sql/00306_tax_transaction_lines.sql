-- +goose Up
-- An invoice keeps its Stripe Tax transaction's lines, written with the
-- transaction id at commit, and a credit note keeps its split of tax over
-- them, written when it is built. The note's reversal sends that split, so
-- Stripe records the tax the note shows (ADR-143). Both stay NULL on rows
-- from before this release: those invoices' notes are reversed as flat
-- amounts, as they were.
ALTER TABLE invoices ADD COLUMN tax_transaction_lines JSONB;
ALTER TABLE credit_notes ADD COLUMN tax_lines JSONB;

-- +goose Down
ALTER TABLE credit_notes DROP COLUMN tax_lines;
ALTER TABLE invoices DROP COLUMN tax_transaction_lines;
