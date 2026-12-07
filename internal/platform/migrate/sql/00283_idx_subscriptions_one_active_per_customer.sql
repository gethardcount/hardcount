-- One active subscription per customer: a customer has one plan at a time.
-- The index makes a second active subscription fail in its own transaction,
-- whatever wrote it (subscription.createInTx answers 409 customer_has_plan).
-- 00282 refused any customer who already had two, so the build finds none
-- unless one is created while the upgrade runs; it then fails, naming the
-- customer, and running the upgrade again after the fix builds it.
-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_one_active_per_customer;
CREATE UNIQUE INDEX CONCURRENTLY idx_subscriptions_one_active_per_customer ON subscriptions (customer_id) WHERE status = 'active';
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_subscriptions_one_active_per_customer;
RESET lock_timeout;
