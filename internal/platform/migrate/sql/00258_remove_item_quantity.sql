-- +goose Up
-- A subscription item has no quantity: each item is charged its plan's base
-- fee once. Both copies of the quantity go, the item's with its CHECK and
-- each billing interval's. Nothing else is rewritten: an issued invoice keeps
-- its lines, and the next invoice bills an item stored with a quantity above
-- 1 at one base fee. Dropping a column reads no row, so this runs whatever
-- the data.
ALTER TABLE subscription_items DROP CONSTRAINT subscription_items_quantity_check;
ALTER TABLE subscription_items DROP COLUMN quantity;
ALTER TABLE billing_intervals DROP COLUMN quantity;

-- +goose Down
-- Rollback runs only with APP_ENV=local. It puts both columns back with
-- DEFAULT 1 NOT NULL, and the item's CHECK. Every row reads 1: the Up kept no
-- record of the quantities it dropped.
ALTER TABLE billing_intervals ADD COLUMN quantity bigint DEFAULT 1 NOT NULL;
ALTER TABLE subscription_items ADD COLUMN quantity bigint DEFAULT 1 NOT NULL;
ALTER TABLE subscription_items ADD CONSTRAINT subscription_items_quantity_check CHECK (quantity >= 1);
