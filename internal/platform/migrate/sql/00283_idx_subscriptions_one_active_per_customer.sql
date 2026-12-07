-- Builds the unique index that gives a customer one active subscription, so
-- a second fails in its own transaction, whatever wrote it
-- (subscription.createInTx answers 409 customer_has_plan). 00282 refused any
-- customer who already had two. If a copy of v0.12.0 left running makes one
-- during the upgrade, the build fails naming the customer, and the next run,
-- after a cancel, builds it.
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
