-- An index build: goose runs it without a transaction, and the file keeps
-- exactly this shape (docs/dev/migrations.md). It serves Home's list of
-- usage no price bills: the rows of one account and mode flagged no_price
-- or not_on_plan in the last 30 days (usage.PostgresStore.UnpricedLines).
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_usage_events_unpriced;
CREATE INDEX CONCURRENTLY idx_usage_events_unpriced ON usage_events (tenant_id, livemode, timestamp) WHERE billing_status IN ('no_price', 'not_on_plan');
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_usage_events_unpriced;
RESET lock_timeout;
