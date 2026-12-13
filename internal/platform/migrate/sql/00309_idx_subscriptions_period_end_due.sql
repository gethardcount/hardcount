-- Index active subscriptions by period end, which the due scans read
-- oldest first. It replaces the index on next_billing_at, which went with
-- that column in 00308.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_period_end_due;
CREATE INDEX CONCURRENTLY idx_subscriptions_period_end_due ON subscriptions (current_billing_period_end) WHERE status = 'active';
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_period_end_due;
RESET lock_timeout;
