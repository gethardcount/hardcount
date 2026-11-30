-- The subscriptions on a plan: the plan filter of the subscription list,
-- the count of live subscriptions on a plan, and the check a plan delete
-- runs for the foreign key 00260 added. It replaces subscription_items'
-- index on the same columns, which went with that table.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_plan;
CREATE INDEX CONCURRENTLY idx_subscriptions_plan ON subscriptions (tenant_id, livemode, plan_id);
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_plan;
RESET lock_timeout;
