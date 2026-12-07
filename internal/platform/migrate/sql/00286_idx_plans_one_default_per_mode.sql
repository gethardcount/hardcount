-- Builds the unique index that gives each account one default plan per mode
-- (00285). Setting the role on a plan clears it from the other in the same
-- transaction (pricing.PostgresStore.UpdatePlan and MakeDefaultTx); two at
-- once, and the index refuses the second.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_plans_one_default_per_mode;
CREATE UNIQUE INDEX CONCURRENTLY idx_plans_one_default_per_mode ON plans (tenant_id, livemode) WHERE default_for_new_customers;
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_plans_one_default_per_mode;
RESET lock_timeout;
