-- +goose Up
-- A subscription holds one plan. The plan and its scheduled change move from
-- subscription_items to the subscription, and billing_intervals, the record of
-- which plan covered which stretch of time, is kept per subscription. In the
-- order the file runs:
-- 1. subscriptions gains plan_id, pending_plan_id and
--    pending_plan_effective_at.
-- 2. Each live item but a subscription's oldest (by created_at, then id)
--    becomes a subscription of its own, so it bills what it billed: the
--    original's customer, status, billing time, anchor, period, next billing
--    instant and scheduled cancel, with the item's plan and billing_intervals
--    rows. Its display_name is its plan's name, and its start is the item's
--    creation when that is later than the original's start (the instant its
--    prices are read at in its first period). Its code is the original's with
--    "-2", "-3", ... (the item's place by created_at), or with the item's id
--    when another subscription already has that code. Its billing failure
--    record starts empty. No event and no audit row is written.
-- 3. Every other subscription takes the plan of its oldest live item. A
--    canceled one with no live item (00254 left some) takes the plan of the
--    item removed last; one with no item row at all keeps no plan.
-- 4. Only an active subscription, split or not, keeps its item's scheduled
--    plan change.
-- 5. A row of a removed item is deleted when it overlaps a row of the item
--    the subscription took its plan from, or of another removed item that
--    ends later. Rows that never overlap stay: a period an earlier release
--    changed in the middle keeps its parts.
-- 6. billing_intervals loses subscription_item_id, and its two exclusion
--    constraints (no overlap, one open row) hold per subscription.
-- 7. subscription_items goes, with its trigger and the trigger's function.
-- 8. The new columns get their foreign keys and CHECKs NOT VALID; 00261
--    validates them.
--
-- Every table here forces row-level security, so the bypass is turned on to
-- reach every account's rows. The subscriptions insert runs once per mode,
-- because the set_livemode trigger stamps each new row's mode from
-- app.livemode.
--
-- hardcount:blocking-ddl-ok: the file holds an ACCESS EXCLUSIVE lock until it commits, on subscriptions from its first ALTER and on billing_intervals from its first ALTER of that table, so reads and writes of both wait for it; the upgrade runs with every copy of v0.11.0 stopped
SET LOCAL app.bypass_rls = 'on';

ALTER TABLE subscriptions ADD COLUMN plan_id text;
ALTER TABLE subscriptions ADD COLUMN pending_plan_id text;
ALTER TABLE subscriptions ADD COLUMN pending_plan_effective_at timestamp with time zone;

-- The live items that become subscriptions, each with its new id and code.
-- No two codes built here are equal: each is a unique original code, then
-- "-" and digits, or "-" and an item id.
CREATE TEMP TABLE subscription_splits ON COMMIT DROP AS
SELECT i.id AS item_id, i.subscription_id AS from_id,
       'hc_sub_' || encode(gen_random_bytes(12), 'hex') AS id,
       CASE WHEN EXISTS (SELECT 1 FROM subscriptions o
                         WHERE o.tenant_id = s.tenant_id AND o.livemode = s.livemode
                           AND o.code = s.code || '-' || i.n)
            THEN s.code || '-' || i.id
            ELSE s.code || '-' || i.n
       END AS code
FROM (SELECT id, subscription_id,
             row_number() OVER (PARTITION BY subscription_id ORDER BY created_at, id) AS n
      FROM subscription_items
      WHERE deleted_at IS NULL) i
JOIN subscriptions s ON s.id = i.subscription_id
WHERE i.n > 1;

SET LOCAL app.livemode = 'on';
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, billing_time,
    started_at, canceled_at, cancel_at_period_end,
    current_billing_period_start, current_billing_period_end, next_billing_at, billing_anchor_day,
    plan_id, pending_plan_id, pending_plan_effective_at, created_at, updated_at)
SELECT sp.id, s.tenant_id, sp.code, pl.name, s.customer_id, s.status, s.billing_time,
    CASE WHEN s.started_at IS NOT NULL THEN GREATEST(s.started_at, i.created_at) END,
    s.canceled_at, s.cancel_at_period_end,
    s.current_billing_period_start, s.current_billing_period_end, s.next_billing_at, s.billing_anchor_day,
    i.plan_id,
    CASE WHEN s.status = 'active' THEN i.pending_plan_id END,
    CASE WHEN s.status = 'active' THEN i.pending_plan_effective_at END,
    i.created_at, now()
FROM subscription_splits sp
JOIN subscriptions s ON s.id = sp.from_id
JOIN subscription_items i ON i.id = sp.item_id
JOIN plans pl ON pl.id = i.plan_id
WHERE s.livemode;

SET LOCAL app.livemode = 'off';
INSERT INTO subscriptions (id, tenant_id, code, display_name, customer_id, status, billing_time,
    started_at, canceled_at, cancel_at_period_end,
    current_billing_period_start, current_billing_period_end, next_billing_at, billing_anchor_day,
    plan_id, pending_plan_id, pending_plan_effective_at, created_at, updated_at)
SELECT sp.id, s.tenant_id, sp.code, pl.name, s.customer_id, s.status, s.billing_time,
    CASE WHEN s.started_at IS NOT NULL THEN GREATEST(s.started_at, i.created_at) END,
    s.canceled_at, s.cancel_at_period_end,
    s.current_billing_period_start, s.current_billing_period_end, s.next_billing_at, s.billing_anchor_day,
    i.plan_id,
    CASE WHEN s.status = 'active' THEN i.pending_plan_id END,
    CASE WHEN s.status = 'active' THEN i.pending_plan_effective_at END,
    i.created_at, now()
FROM subscription_splits sp
JOIN subscriptions s ON s.id = sp.from_id
JOIN subscription_items i ON i.id = sp.item_id
JOIN plans pl ON pl.id = i.plan_id
WHERE NOT s.livemode;

UPDATE billing_intervals bi
SET subscription_id = sp.id
FROM subscription_splits sp
WHERE bi.subscription_item_id = sp.item_id;

-- The item whose plan each remaining subscription takes: its oldest live
-- item, else the item removed last.
CREATE TEMP TABLE subscription_plan_items ON COMMIT DROP AS
SELECT DISTINCT ON (subscription_id) subscription_id, id AS item_id, deleted_at IS NULL AS live,
       plan_id, pending_plan_id, pending_plan_effective_at
FROM subscription_items
ORDER BY subscription_id, deleted_at IS NOT NULL,
         CASE WHEN deleted_at IS NULL THEN created_at END, CASE WHEN deleted_at IS NULL THEN id END,
         deleted_at DESC, created_at DESC, id DESC;

UPDATE subscriptions s
SET plan_id = p.plan_id,
    pending_plan_id = CASE WHEN s.status = 'active' THEN p.pending_plan_id END,
    pending_plan_effective_at = CASE WHEN s.status = 'active' THEN p.pending_plan_effective_at END
FROM subscription_plan_items p
WHERE s.id = p.subscription_id
  AND (p.live OR s.status = 'canceled');

-- Delete a removed item's row that overlaps, on its subscription:
--   - a row of p.item_id, the item the subscription took its plan from; or
--   - a row of another removed item that ends later (an open row ends last,
--     and equal ends go by row id).
-- So p.item_id's rows stay, and of two overlapping removed rows the one that
-- reaches further forward stays. Rows of the split items have moved to their
-- own subscriptions and take no part. The statement sees every row as it was
-- before it ran, so of three removed rows that each overlap only the next, it
-- deletes the first two.
DELETE FROM billing_intervals bi
USING subscription_items i, subscription_plan_items p
WHERE i.id = bi.subscription_item_id
  AND p.subscription_id = bi.subscription_id
  AND i.deleted_at IS NOT NULL
  AND i.id <> p.item_id
  AND EXISTS (
      SELECT 1
      FROM billing_intervals k
      JOIN subscription_items ki ON ki.id = k.subscription_item_id
      WHERE k.subscription_id = bi.subscription_id
        AND ki.id <> i.id
        AND tstzrange(k.starts_at, COALESCE(k.ends_at, 'infinity'))
            && tstzrange(bi.starts_at, COALESCE(bi.ends_at, 'infinity'))
        AND (ki.id = p.item_id
             OR (ki.deleted_at IS NOT NULL
                 AND (COALESCE(k.ends_at, 'infinity'), k.id) > (COALESCE(bi.ends_at, 'infinity'), bi.id))));

ALTER TABLE billing_intervals DROP CONSTRAINT billing_intervals_no_overlap;
ALTER TABLE billing_intervals DROP CONSTRAINT billing_intervals_one_open;
ALTER TABLE billing_intervals DROP COLUMN subscription_item_id;
ALTER TABLE billing_intervals ADD CONSTRAINT billing_intervals_no_overlap EXCLUDE USING gist (subscription_id WITH =, tstzrange(starts_at, COALESCE(ends_at, 'infinity'::timestamp with time zone)) WITH &&);
ALTER TABLE billing_intervals ADD CONSTRAINT billing_intervals_one_open EXCLUDE USING btree (subscription_id WITH =) WHERE (ends_at IS NULL);

DROP TRIGGER keep_subscription_item_rows ON subscription_items;
DROP FUNCTION keep_subscription_item_rows();
DROP TABLE subscription_items;

ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_plan_id_fkey FOREIGN KEY (plan_id) REFERENCES plans(id) ON DELETE RESTRICT NOT VALID;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_pending_plan_id_fkey FOREIGN KEY (pending_plan_id) REFERENCES plans(id) ON DELETE RESTRICT NOT VALID;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_plan_check CHECK (plan_id IS NOT NULL OR status = 'canceled') NOT VALID;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_pending_both_or_neither CHECK ((pending_plan_id IS NULL) = (pending_plan_effective_at IS NULL)) NOT VALID;

-- +goose Down
-- Rollback runs only with APP_ENV=local. It puts subscription_items back,
-- with its trigger and function, and billing_intervals.subscription_item_id
-- with the two exclusion constraints per item. Each subscription with a plan
-- gets one live item on that plan, created when the subscription was, with
-- its scheduled change and no plan_changed_at, and each billing_intervals row
-- names its subscription's item. So the Up runs again on what this leaves.
-- What the Up deleted or split stays as it left it: removed items and their
-- deleted rows do not come back, and a subscription split off from an item
-- stays a subscription.
SET LOCAL app.bypass_rls = 'on';

CREATE TABLE public.subscription_items (
    id text DEFAULT ('hc_si_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    subscription_id text NOT NULL,
    plan_id text NOT NULL,
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    pending_plan_id text,
    pending_plan_effective_at timestamp with time zone,
    plan_changed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT subscription_items_pkey PRIMARY KEY (id),
    CONSTRAINT subscription_items_pending_both_or_neither CHECK ((((pending_plan_id IS NULL) AND (pending_plan_effective_at IS NULL)) OR ((pending_plan_id IS NOT NULL) AND (pending_plan_effective_at IS NOT NULL)))),
    CONSTRAINT subscription_items_pending_plan_id_fkey FOREIGN KEY (pending_plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_plan_id_fkey FOREIGN KEY (plan_id) REFERENCES public.plans(id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_subscription_id_fkey FOREIGN KEY (subscription_id) REFERENCES public.subscriptions(id) ON DELETE CASCADE,
    CONSTRAINT subscription_items_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT
);
ALTER TABLE ONLY public.subscription_items FORCE ROW LEVEL SECURITY;
ALTER TABLE public.subscription_items ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.subscription_items USING (((current_setting('app.bypass_rls', true) = 'on') OR ((tenant_id = current_setting('app.tenant_id', true)) AND (livemode = CASE current_setting('app.livemode', true) WHEN 'on' THEN true WHEN 'off' THEN false END))));
GRANT ALL ON TABLE public.subscription_items TO hardcount_app;
CREATE INDEX idx_subscription_items_live ON public.subscription_items USING btree (subscription_id) WHERE (deleted_at IS NULL);
CREATE INDEX idx_subscription_items_pending_due ON public.subscription_items USING btree (pending_plan_effective_at) WHERE (pending_plan_id IS NOT NULL);
CREATE INDEX idx_subscription_items_plan ON public.subscription_items USING btree (tenant_id, livemode, plan_id);
CREATE INDEX idx_subscription_items_subscription ON public.subscription_items USING btree (subscription_id);
CREATE UNIQUE INDEX subscription_items_subscription_id_plan_id_key ON public.subscription_items USING btree (subscription_id, plan_id) WHERE (deleted_at IS NULL);
CREATE TRIGGER set_livemode BEFORE INSERT ON public.subscription_items FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();

SET LOCAL app.livemode = 'on';
INSERT INTO subscription_items (tenant_id, subscription_id, plan_id, pending_plan_id, pending_plan_effective_at, created_at, updated_at)
SELECT tenant_id, id, plan_id, pending_plan_id, pending_plan_effective_at, created_at, updated_at
FROM subscriptions
WHERE plan_id IS NOT NULL AND livemode;
SET LOCAL app.livemode = 'off';
INSERT INTO subscription_items (tenant_id, subscription_id, plan_id, pending_plan_id, pending_plan_effective_at, created_at, updated_at)
SELECT tenant_id, id, plan_id, pending_plan_id, pending_plan_effective_at, created_at, updated_at
FROM subscriptions
WHERE plan_id IS NOT NULL AND NOT livemode;

ALTER TABLE billing_intervals DROP CONSTRAINT billing_intervals_no_overlap;
ALTER TABLE billing_intervals DROP CONSTRAINT billing_intervals_one_open;
ALTER TABLE billing_intervals ADD COLUMN subscription_item_id text;
UPDATE billing_intervals bi
SET subscription_item_id = i.id
FROM subscription_items i
WHERE i.subscription_id = bi.subscription_id;
ALTER TABLE billing_intervals ALTER COLUMN subscription_item_id SET NOT NULL;
ALTER TABLE billing_intervals ADD CONSTRAINT billing_intervals_no_overlap EXCLUDE USING gist (subscription_item_id WITH =, tstzrange(starts_at, COALESCE(ends_at, 'infinity'::timestamp with time zone)) WITH &&);
ALTER TABLE billing_intervals ADD CONSTRAINT billing_intervals_one_open EXCLUDE USING btree (subscription_item_id WITH =) WHERE (ends_at IS NULL);

-- +goose StatementBegin
CREATE FUNCTION public.keep_subscription_item_rows() RETURNS trigger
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

CREATE TRIGGER keep_subscription_item_rows AFTER DELETE OR UPDATE OF deleted_at ON public.subscription_items FOR EACH ROW EXECUTE FUNCTION public.keep_subscription_item_rows();

ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_pending_both_or_neither;
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_plan_check;
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_pending_plan_id_fkey;
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_plan_id_fkey;
ALTER TABLE subscriptions DROP COLUMN pending_plan_effective_at;
ALTER TABLE subscriptions DROP COLUMN pending_plan_id;
ALTER TABLE subscriptions DROP COLUMN plan_id;
