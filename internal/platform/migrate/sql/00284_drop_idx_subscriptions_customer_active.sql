-- Drops 00263's plain index on the same rows: 00283's unique index serves
-- its reads.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_customer_active;
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_customer_active;
CREATE INDEX CONCURRENTLY idx_subscriptions_customer_active ON subscriptions (customer_id) WHERE status = 'active';
RESET lock_timeout;
