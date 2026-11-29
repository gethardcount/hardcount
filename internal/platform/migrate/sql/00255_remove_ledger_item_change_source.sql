-- +goose Up
-- A credit ledger row no longer names an item change. Items no longer change
-- in the middle of a period (00254), so nothing grants a proration credit for
-- one. The four source columns go, with their CHECK, their foreign key to the
-- item and the unique index that kept a retried change from granting twice.
-- A proration credit an earlier release granted stays a grant with its
-- amount, description and date; no row is deleted or rewritten.
DROP INDEX idx_credit_ledger_proration_dedup;
ALTER TABLE customer_credit_ledger DROP CONSTRAINT customer_credit_ledger_source_subscription_item_id_fkey;
ALTER TABLE customer_credit_ledger DROP CONSTRAINT credit_ledger_source_change_type_check;
ALTER TABLE customer_credit_ledger DROP COLUMN source_subscription_id;
ALTER TABLE customer_credit_ledger DROP COLUMN source_subscription_item_id;
ALTER TABLE customer_credit_ledger DROP COLUMN source_plan_changed_at;
ALTER TABLE customer_credit_ledger DROP COLUMN source_change_type;

-- +goose Down
-- Rollback runs only with APP_ENV=local. It puts back the four columns, their
-- CHECK and foreign key, and the index, with every column empty: the Up kept
-- no record of what it dropped.
ALTER TABLE customer_credit_ledger ADD COLUMN source_subscription_id text;
ALTER TABLE customer_credit_ledger ADD COLUMN source_plan_changed_at timestamp with time zone;
ALTER TABLE customer_credit_ledger ADD COLUMN source_subscription_item_id text;
ALTER TABLE customer_credit_ledger ADD COLUMN source_change_type text;
ALTER TABLE customer_credit_ledger ADD CONSTRAINT credit_ledger_source_change_type_check CHECK (((source_change_type IS NULL) OR (source_change_type = ANY (ARRAY['plan'::text, 'quantity'::text, 'add'::text, 'remove'::text]))));
ALTER TABLE customer_credit_ledger ADD CONSTRAINT customer_credit_ledger_source_subscription_item_id_fkey FOREIGN KEY (source_subscription_item_id) REFERENCES public.subscription_items(id) ON DELETE RESTRICT;
CREATE UNIQUE INDEX idx_credit_ledger_proration_dedup ON public.customer_credit_ledger USING btree (tenant_id, source_subscription_id, source_subscription_item_id, source_change_type, source_plan_changed_at) WHERE ((source_subscription_id IS NOT NULL) AND (source_plan_changed_at IS NOT NULL));
