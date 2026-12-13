-- Index every subscription by customer, canceled ones included. Recording
-- usage, starting or moving a plan, each period close and the usage view
-- read all of a customer's subscriptions. Before this, the only index on
-- customer_id held active subscriptions alone, so those reads scanned the
-- table.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_customer;
CREATE INDEX CONCURRENTLY idx_subscriptions_customer ON subscriptions (customer_id);
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_customer;
RESET lock_timeout;
