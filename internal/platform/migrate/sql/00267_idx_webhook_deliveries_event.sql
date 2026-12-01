-- An account's deliveries of an event, for the status of each event in the
-- events list, which the dashboard reads every 10 seconds. The table is never
-- pruned, and without this each read scans every account's deliveries.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_webhook_deliveries_event;
CREATE INDEX CONCURRENTLY idx_webhook_deliveries_event ON webhook_deliveries (tenant_id, webhook_event_id);
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_webhook_deliveries_event;
RESET lock_timeout;
