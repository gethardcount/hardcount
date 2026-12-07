-- +goose Up
-- A plan can be the one each new customer of its mode starts on
-- (POST /v1/customers with no plan_id). Every plan starts without the role,
-- so an upgraded account has no default plan until an operator sets one.
-- 00286 builds the unique index that keeps one per account and mode.
-- An archived plan takes no new customers, so it cannot hold the role.
-- hardcount:blocking-ddl-ok: plans is small, and the CHECK reads a column added just above, false on every row
ALTER TABLE plans ADD COLUMN default_for_new_customers boolean NOT NULL DEFAULT false;
ALTER TABLE plans ADD CONSTRAINT plans_default_is_active CHECK (NOT default_for_new_customers OR status = 'active');

-- +goose Down
ALTER TABLE plans DROP CONSTRAINT plans_default_is_active;
ALTER TABLE plans DROP COLUMN default_for_new_customers;
