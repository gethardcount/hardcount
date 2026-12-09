-- An index build: goose runs it without a transaction, and the file keeps
-- exactly this shape (docs/dev/migrations.md). It serves the scheduler's
-- withdrawal of unpaid top-ups customers started
-- (invoice.PostgresStore.ListAbandonedCustomerTopups), which reads them by
-- (created_at, id) in one mode.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_invoices_customer_topups_unpaid;
CREATE INDEX CONCURRENTLY idx_invoices_customer_topups_unpaid ON invoices (livemode, created_at, id) WHERE customer_started AND status = 'draft';
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_invoices_customer_topups_unpaid;
RESET lock_timeout;
