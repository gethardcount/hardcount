-- A customer's active subscriptions, for the reads that run per usage event
-- and the checks a subscription or price write makes on the customer's other
-- subscriptions. The row-level-security policy's OR keeps the tenant from
-- being an index condition, so without this they scan the table.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_customer_active;
CREATE INDEX CONCURRENTLY idx_subscriptions_customer_active ON subscriptions (customer_id) WHERE status = 'active';
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_customer_active;
RESET lock_timeout;
