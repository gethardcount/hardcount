-- An index build: goose runs it without a transaction, and the file keeps
-- exactly this shape (docs/dev/migrations.md). It serves the credit_warning
-- job's search for customers whose ledger moved in the last minutes
-- (gate.PostgresStore.Candidates).
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_credit_ledger_tenant_created;
CREATE INDEX CONCURRENTLY idx_credit_ledger_tenant_created ON customer_credit_ledger (tenant_id, created_at);
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_credit_ledger_tenant_created;
RESET lock_timeout;
