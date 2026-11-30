-- +goose Up
-- Removes billing thresholds: a period bills its usage once, at its close or
-- at an immediate cancel. The file is one transaction, never refuses to run
-- and changes no invoice. In the order it runs:
-- 1. Every table it changes forces row-level security, so the bypass is
--    turned on: the updates must reach every account's rows.
-- 2. subscription.threshold_crossed is no longer sent. An endpoint that
--    listed only that event is deleted; every other list loses the name.
-- 3. The subscription's spend threshold goes: its column, with its CHECK and
--    partial index. The per-item thresholds go with their table.
-- 4. The index that allowed one threshold invoice per subscription and
--    period start goes. An invoice with billing_reason threshold keeps it,
--    and the billing_reason CHECK still allows it.
SET LOCAL app.bypass_rls = 'on';

-- The list stays as it was: emptied, the API and the dashboard would read it
-- as "all events".
UPDATE webhook_endpoints
SET deleted_at = now(), active = false, updated_at = now()
WHERE deleted_at IS NULL
  AND events @> '["subscription.threshold_crossed"]'
  AND events <@ '["subscription.threshold_crossed"]';

UPDATE webhook_endpoints
SET events = events - 'subscription.threshold_crossed', updated_at = now()
WHERE events @> '["subscription.threshold_crossed"]'
  AND NOT events <@ '["subscription.threshold_crossed"]';

DROP INDEX idx_subscriptions_billing_thresholds_amount;
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_billing_threshold_amount_gte_check;
ALTER TABLE subscriptions DROP COLUMN billing_threshold_amount_gte;

DROP TABLE subscription_item_thresholds;

DROP INDEX idx_invoices_threshold_unique_per_cycle;

-- +goose Down
-- Rollback runs only with APP_ENV=local. It puts back the column with its
-- CHECK and partial index, the table with its keys, indexes, row-level
-- security and grant, and the invoice index, all empty: the Up kept no record
-- of the thresholds it dropped. Endpoints stay as the Up left them.
ALTER TABLE subscriptions ADD COLUMN billing_threshold_amount_gte bigint;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_billing_threshold_amount_gte_check CHECK (((billing_threshold_amount_gte IS NULL) OR (billing_threshold_amount_gte > 0)));
CREATE INDEX idx_subscriptions_billing_thresholds_amount ON public.subscriptions USING btree (id) WHERE (billing_threshold_amount_gte IS NOT NULL);

CREATE TABLE public.subscription_item_thresholds (
    subscription_id text NOT NULL,
    subscription_item_id text NOT NULL,
    tenant_id text NOT NULL,
    usage_gte numeric(38,12) NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT subscription_item_thresholds_pkey PRIMARY KEY (subscription_item_id),
    CONSTRAINT subscription_item_thresholds_usage_gte_check CHECK ((usage_gte > (0)::numeric)),
    CONSTRAINT subscription_item_thresholds_subscription_id_fkey FOREIGN KEY (subscription_id) REFERENCES public.subscriptions(id) ON DELETE CASCADE,
    CONSTRAINT subscription_item_thresholds_subscription_item_id_fkey FOREIGN KEY (subscription_item_id) REFERENCES public.subscription_items(id) ON DELETE CASCADE
);
CREATE INDEX idx_subscription_item_thresholds_subscription ON public.subscription_item_thresholds USING btree (subscription_id);
CREATE INDEX idx_subscription_item_thresholds_tenant ON public.subscription_item_thresholds USING btree (tenant_id);
ALTER TABLE public.subscription_item_thresholds ENABLE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.subscription_item_thresholds FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.subscription_item_thresholds USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR (tenant_id = current_setting('app.tenant_id'::text, true))));
GRANT ALL ON TABLE public.subscription_item_thresholds TO hardcount_app;

CREATE UNIQUE INDEX idx_invoices_threshold_unique_per_cycle ON public.invoices USING btree (tenant_id, subscription_id, billing_period_start) WHERE (billing_reason = 'threshold'::text);
