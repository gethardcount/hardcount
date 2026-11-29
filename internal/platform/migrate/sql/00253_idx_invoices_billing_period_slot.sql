-- +goose NO TRANSACTION
-- +goose Up
-- The period slot, one live invoice per subscription and billing period, as
-- idx_invoices_billing_period_dedup keeps it, with a plan-change invoice kept
-- out by its billing_reason in place of source_plan_changed_at, which 00254
-- drops. Every writer that set source_plan_changed_at set billing_reason
-- subscription_update, and no other writer set that reason, so this index
-- holds exactly the rows the old one holds and cannot meet a duplicate. 00254
-- drops the old index and gives this one its name.
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_invoices_billing_period_slot;
CREATE UNIQUE INDEX CONCURRENTLY idx_invoices_billing_period_slot ON public.invoices USING btree (tenant_id, subscription_id, billing_period_start, billing_period_end) WHERE ((status <> 'voided'::text) AND (billing_reason IS DISTINCT FROM 'subscription_update'::text) AND (billing_reason IS DISTINCT FROM 'manual'::text));
RESET lock_timeout;
-- +goose Down
SET lock_timeout = 0;
DROP INDEX CONCURRENTLY IF EXISTS idx_invoices_billing_period_slot;
RESET lock_timeout;
