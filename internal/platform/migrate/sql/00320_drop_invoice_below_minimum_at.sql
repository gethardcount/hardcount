-- +goose Up
-- below_minimum_at marked an invoice Stripe refused as below its minimum
-- charge. Nothing writes or reads it: such an invoice is failed, as for any
-- charge Stripe refuses. docs/upgrades.md has a query to run before the
-- upgrade that lists the invoices it marks.
ALTER TABLE invoices DROP COLUMN below_minimum_at;

-- +goose Down
-- The column comes back empty: which invoices it marked is not kept.
ALTER TABLE invoices ADD COLUMN below_minimum_at TIMESTAMPTZ;
