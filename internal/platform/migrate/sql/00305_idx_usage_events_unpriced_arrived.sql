-- An index build: goose runs it without a transaction, and the file keeps
-- exactly this shape (docs/dev/migrations.md). It serves the hourly
-- usage.unpriced report: an account's rows flagged no_price or not_on_plan
-- that arrived in the span it reports (usage.PostgresStore.UnpricedLines).
-- It leaves out livemode: the row-level-security policy's OR keeps the mode
-- from being an index condition, and a column between tenant and time would
-- stop the time from bounding the scan.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_usage_events_unpriced_arrived;
CREATE INDEX CONCURRENTLY idx_usage_events_unpriced_arrived ON usage_events (tenant_id, ingested_at) WHERE billing_status IN ('no_price', 'not_on_plan');
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_usage_events_unpriced_arrived;
RESET lock_timeout;
