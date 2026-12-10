-- +goose Up
-- usage_events keeps the billing_status ingest answered a row with
-- (usage/open_period.go), and, for no_price and not_on_plan, plan_id: the
-- plan whose time holds the row. Home lists the usage no price bills from
-- these two columns. A row written before this file keeps '' and no plan,
-- so that list starts empty on an upgraded install (docs/upgrades.md).
-- 00301 validates the CHECK.
ALTER TABLE usage_events ADD COLUMN billing_status TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_events ADD COLUMN plan_id TEXT;
ALTER TABLE usage_events ADD CONSTRAINT usage_events_billing_status_check CHECK (
    billing_status IN ('', 'after_close', 'no_price', 'not_on_plan', 'outside_subscription')
    AND (plan_id IS NULL OR billing_status IN ('no_price', 'not_on_plan'))
) NOT VALID;

-- +goose Down
ALTER TABLE usage_events DROP CONSTRAINT usage_events_billing_status_check;
ALTER TABLE usage_events DROP COLUMN plan_id;
ALTER TABLE usage_events DROP COLUMN billing_status;
