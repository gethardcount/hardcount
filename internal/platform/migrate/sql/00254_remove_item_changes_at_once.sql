-- +goose Up
-- A subscription's items no longer change in the middle of a period: they
-- are set when it is created, and a plan changes at the period's end. The
-- file is one transaction. In the order it runs:
-- 1. The item-change log goes: its trigger, the trigger's function and the
--    table. Billing reads billing_intervals; the log's one reader, the
--    upcoming invoice's "changed mid-period" warning, is gone. The two
--    refusals that trigger also carried stay, in a function of their own
--    (ADR-101): a removed item is not brought back, and an item is not
--    deleted while its subscription exists, because its billing_intervals
--    rows would still bill.
-- 2. The period slot takes its index from 00253, which keeps a plan-change
--    invoice out by billing_reason, under the slot's name.
-- 3. A plan-change invoice (billing_reason subscription_update) keeps its
--    reason, period, lines and amounts. The item change it came from goes:
--    the three source_* columns, the index that let a retried change write
--    one invoice, and the foreign key to the item.
-- 4. subscription.item.added, subscription.item.removed and
--    subscription.item.updated are no longer sent. An endpoint that listed
--    only those events is deleted; every other list loses the names. The
--    table forces row-level security, so the bypass is turned on: the
--    updates must reach every account's rows.
-- 5. An active subscription with no item left is canceled. Releases up to
--    v0.9.3 let a trialing subscription lose its last item; it then turned
--    active with nothing to bill, and adding an item, the one way to mend
--    it, is gone. Nothing was owed for it, so no invoice, event or audit
--    row is written.
SET LOCAL app.bypass_rls = 'on';

DROP TRIGGER record_subscription_item_changes ON subscription_items;
DROP FUNCTION record_subscription_item_change();
DROP TABLE subscription_item_changes;

-- +goose StatementBegin
CREATE FUNCTION keep_subscription_item_rows() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.deleted_at IS NULL AND OLD.deleted_at IS NOT NULL THEN
            RAISE EXCEPTION 'un-deleting subscription_items is not supported: no flow maintains billing_intervals for resurrection (ADR-101)';
        END IF;
        RETURN NEW;
    END IF;
    -- A delete that cascades from the subscription's own delete passes: the
    -- subscription's billing_intervals rows go with it.
    IF NOT EXISTS (SELECT 1 FROM subscriptions WHERE id = OLD.subscription_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'hard-deleting subscription_items is not supported: no flow maintains billing_intervals for a vanished row (ADR-101)';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER keep_subscription_item_rows AFTER DELETE OR UPDATE OF deleted_at ON subscription_items FOR EACH ROW EXECUTE FUNCTION keep_subscription_item_rows();

DROP INDEX idx_invoices_billing_period_dedup;
ALTER INDEX idx_invoices_billing_period_slot RENAME TO idx_invoices_billing_period_dedup;

DROP INDEX idx_invoices_proration_dedup;
ALTER TABLE invoices DROP CONSTRAINT invoices_source_subscription_item_id_fkey;
ALTER TABLE invoices DROP CONSTRAINT invoices_source_change_type_check;
ALTER TABLE invoices DROP COLUMN source_plan_changed_at;
ALTER TABLE invoices DROP COLUMN source_subscription_item_id;
ALTER TABLE invoices DROP COLUMN source_change_type;

-- The list stays as it was: emptied, the API and the dashboard would read it
-- as "all events".
UPDATE webhook_endpoints
SET deleted_at = now(), active = false, updated_at = now()
WHERE deleted_at IS NULL
  AND (events @> '["subscription.item.added"]' OR events @> '["subscription.item.removed"]' OR events @> '["subscription.item.updated"]')
  AND events <@ '["subscription.item.added", "subscription.item.removed", "subscription.item.updated"]';

UPDATE webhook_endpoints
SET events = events - 'subscription.item.added' - 'subscription.item.removed' - 'subscription.item.updated', updated_at = now()
WHERE (events @> '["subscription.item.added"]' OR events @> '["subscription.item.removed"]' OR events @> '["subscription.item.updated"]')
  AND NOT events <@ '["subscription.item.added", "subscription.item.removed", "subscription.item.updated"]';

UPDATE subscriptions s
SET status = 'canceled', canceled_at = now(), updated_at = now(), cancel_at_period_end = false
WHERE s.status = 'active'
  AND NOT EXISTS (SELECT 1 FROM subscription_items i WHERE i.subscription_id = s.id AND i.deleted_at IS NULL);

-- +goose Down
-- Rollback runs only with APP_ENV=local. It puts back the invoice columns,
-- their index and foreign key, the old period slot (and 00253's index under
-- its own name), and the log with its trigger and function, all with no
-- rows: the Up kept no record of what it dropped. Endpoints stay as the Up
-- left them, and a subscription it canceled stays canceled. With the columns empty, the old slot counts every plan-change
-- invoice, so its build fails while one shares its period with another live
-- invoice of its subscription (a change made at the period's first instant);
-- void one of them first.
DROP TRIGGER keep_subscription_item_rows ON subscription_items;
DROP FUNCTION keep_subscription_item_rows();

ALTER TABLE invoices ADD COLUMN source_plan_changed_at timestamp with time zone;
ALTER TABLE invoices ADD COLUMN source_subscription_item_id text;
ALTER TABLE invoices ADD COLUMN source_change_type text;
ALTER TABLE invoices ADD CONSTRAINT invoices_source_change_type_check CHECK (((source_change_type IS NULL) OR (source_change_type = ANY (ARRAY['plan'::text, 'quantity'::text, 'add'::text, 'remove'::text]))));
ALTER TABLE invoices ADD CONSTRAINT invoices_source_subscription_item_id_fkey FOREIGN KEY (source_subscription_item_id) REFERENCES public.subscription_items(id) ON DELETE RESTRICT;
CREATE UNIQUE INDEX idx_invoices_proration_dedup ON public.invoices USING btree (tenant_id, subscription_id, source_subscription_item_id, source_change_type, source_plan_changed_at) WHERE (source_plan_changed_at IS NOT NULL);

ALTER INDEX idx_invoices_billing_period_dedup RENAME TO idx_invoices_billing_period_slot;
CREATE UNIQUE INDEX idx_invoices_billing_period_dedup ON public.invoices USING btree (tenant_id, subscription_id, billing_period_start, billing_period_end) WHERE ((status <> 'voided'::text) AND (source_plan_changed_at IS NULL) AND (billing_reason IS DISTINCT FROM 'manual'::text));

CREATE TABLE public.subscription_item_changes (
    id text DEFAULT ('hc_sic_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    subscription_id text NOT NULL,
    subscription_item_id text,
    change_type text NOT NULL,
    from_plan_id text,
    to_plan_id text,
    from_quantity bigint,
    to_quantity bigint,
    changed_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT subscription_item_changes_pkey PRIMARY KEY (id),
    CONSTRAINT subscription_item_changes_change_type_check CHECK ((change_type = ANY (ARRAY['add'::text, 'remove'::text, 'plan'::text, 'quantity'::text]))),
    CONSTRAINT subscription_item_changes_from_plan_id_fkey FOREIGN KEY (from_plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT,
    CONSTRAINT subscription_item_changes_subscription_id_fkey FOREIGN KEY (subscription_id) REFERENCES public.subscriptions(id) ON DELETE CASCADE,
    CONSTRAINT subscription_item_changes_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT,
    CONSTRAINT subscription_item_changes_to_plan_id_fkey FOREIGN KEY (to_plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT
);
CREATE INDEX idx_sic_item ON public.subscription_item_changes USING btree (subscription_item_id, changed_at);
CREATE INDEX idx_sic_subscription ON public.subscription_item_changes USING btree (subscription_id, changed_at);
CREATE INDEX idx_sic_tenant_changed ON public.subscription_item_changes USING btree (tenant_id, livemode, changed_at);
ALTER TABLE public.subscription_item_changes ENABLE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.subscription_item_changes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.subscription_item_changes USING (((current_setting('app.bypass_rls', true) = 'on') OR ((tenant_id = current_setting('app.tenant_id', true)) AND (livemode = CASE current_setting('app.livemode', true) WHEN 'on' THEN true WHEN 'off' THEN false END))));
GRANT ALL ON TABLE public.subscription_item_changes TO hardcount_app;

-- +goose StatementBegin
CREATE FUNCTION public.record_subscription_item_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO subscription_item_changes
            (tenant_id, livemode, subscription_id, subscription_item_id,
             change_type, to_plan_id, to_quantity, changed_at)
        VALUES
            (NEW.tenant_id, NEW.livemode, NEW.subscription_id, NEW.id,
             'add', NEW.plan_id, NEW.quantity, NEW.created_at);
        RETURN NEW;

    ELSIF TG_OP = 'UPDATE' THEN
        -- Soft delete IS the remove event post-0102.
        IF NEW.deleted_at IS NOT NULL AND OLD.deleted_at IS NULL THEN
            INSERT INTO subscription_item_changes
                (tenant_id, livemode, subscription_id, subscription_item_id,
                 change_type, from_plan_id, from_quantity, changed_at)
            VALUES
                (OLD.tenant_id, OLD.livemode, OLD.subscription_id, OLD.id,
                 'remove', OLD.plan_id, OLD.quantity, NEW.deleted_at);
            RETURN NEW;
        END IF;
        -- Un-delete: REFUSED (0159, ADR-101).
        IF NEW.deleted_at IS NULL AND OLD.deleted_at IS NOT NULL THEN
            RAISE EXCEPTION 'un-deleting subscription_items is not supported: no flow maintains billing_intervals for resurrection (ADR-101)';
        END IF;
        -- Updates to rows that are (and stay) soft-deleted don't move MRR.
        IF NEW.deleted_at IS NOT NULL THEN
            RETURN NEW;
        END IF;
        -- Plan change dominates: if plan_id changed (with or without a quantity
        -- change), emit 'plan' and capture both before/after for a full delta.
        -- A pure quantity change (plan_id unchanged) emits 'quantity'.
        IF NEW.plan_id IS DISTINCT FROM OLD.plan_id THEN
            INSERT INTO subscription_item_changes
                (tenant_id, livemode, subscription_id, subscription_item_id,
                 change_type, from_plan_id, to_plan_id,
                 from_quantity, to_quantity, changed_at)
            VALUES
                (NEW.tenant_id, NEW.livemode, NEW.subscription_id, NEW.id,
                 'plan', OLD.plan_id, NEW.plan_id,
                 OLD.quantity, NEW.quantity,
                 COALESCE(NEW.plan_changed_at, NEW.updated_at));
        ELSIF NEW.quantity IS DISTINCT FROM OLD.quantity THEN
            INSERT INTO subscription_item_changes
                (tenant_id, livemode, subscription_id, subscription_item_id,
                 change_type, from_plan_id, to_plan_id,
                 from_quantity, to_quantity, changed_at)
            VALUES
                (NEW.tenant_id, NEW.livemode, NEW.subscription_id, NEW.id,
                 'quantity', NEW.plan_id, NEW.plan_id,
                 OLD.quantity, NEW.quantity, NEW.updated_at);
        END IF;
        -- Pending-plan scheduling, metadata-only updates: no audit row.
        RETURN NEW;

    ELSIF TG_OP = 'DELETE' THEN
        -- Cascade from DELETE FROM subscriptions: parent is already gone
        -- in this statement; billing_intervals cascades away too. Silent.
        IF NOT EXISTS (SELECT 1 FROM subscriptions WHERE id = OLD.subscription_id) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'hard-deleting subscription_items is not supported: use soft delete (RemoveItem) — no flow maintains billing_intervals for a vanished row (ADR-101)';
    END IF;

    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER record_subscription_item_changes AFTER INSERT OR DELETE OR UPDATE ON public.subscription_items FOR EACH ROW EXECUTE FUNCTION public.record_subscription_item_change();
