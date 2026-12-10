-- +goose Up
-- Every row passes the CHECK 00300 added NOT VALID: a row written before
-- 00300 holds billing_status '' and no plan_id.
ALTER TABLE usage_events VALIDATE CONSTRAINT usage_events_billing_status_check;

-- +goose Down
-- Nothing to undo: validating changes no row.
SELECT 1;
