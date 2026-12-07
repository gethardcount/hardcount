-- +goose Up
-- A customer pays its plan's prices: the table of customer price overrides
-- goes. It forces row-level security, so the bypass is turned on to reach
-- every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- The DO block stops the migration, which then changes nothing, while an
-- override can still price usage not billed yet. It names each override with
-- each active subscription it could price. An override prices a period's
-- usage when the period's start, or the time the subscription joined the
-- plan in the period, falls in [created_at, deactivated_at). A period not
-- billed yet starts at current_billing_period_start or later. So an override
-- counts when it has no end, or ends after both that instant and its own
-- start, and its price is on the subscription's plan or on an earlier plan
-- with time not billed yet (billing_intervals). Without the block, that
-- usage would bill at the plan's price, for the period in progress too, and
-- GET /v1/gate would count it at that price.
-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(line, '' ORDER BY tenant_id, livemode DESC, external_id, id, code)
      INTO found
      FROM (SELECT DISTINCT o.tenant_id, o.livemode, c.external_id, o.id, s.code,
                   format(E'\n  account %s, %s mode: override %s gives customer %s (%s) its own rate for price %s of plan %s (%s), which subscription %s (%s) bills%s',
                          o.tenant_id, CASE WHEN o.livemode THEN 'live' ELSE 'test' END, o.id, c.external_id, c.id,
                          o.price_id, p.code, p.id, s.code, s.id,
                          CASE WHEN o.deactivated_at IS NULL THEN ''
                               ELSE ', until ' || to_char(o.deactivated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI "UTC"') END) AS line
              FROM customer_price_overrides o
              JOIN customers c ON c.id = o.customer_id
              JOIN plan_prices pp ON pp.id = o.price_id
              JOIN plans p ON p.id = pp.plan_id
              JOIN subscriptions s ON s.customer_id = o.customer_id AND s.status = 'active'
             WHERE (o.deactivated_at IS NULL OR o.deactivated_at > greatest(o.created_at, s.current_billing_period_start))
               AND (p.id = s.plan_id OR p.id IN (
                     SELECT b.plan_id FROM billing_intervals b
                      WHERE b.subscription_id = s.id
                        AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)))) named;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00276 removes customer price overrides, and these can still price usage not billed yet:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. The statement that lets the upgrade go on: docs/upgrades.md#migration-00276-customer-price-overrides-are-removed';
    END IF;
END
$$;
-- +goose StatementEnd

DROP TABLE customer_price_overrides;

-- +goose Down
-- The table comes back empty: what it held is not kept.
CREATE TABLE public.customer_price_overrides (
    id text DEFAULT ('hc_cpo_'::text || encode(public.gen_random_bytes(12), 'hex'::text)) NOT NULL,
    tenant_id text NOT NULL,
    livemode boolean DEFAULT true NOT NULL,
    customer_id text NOT NULL,
    price_id text NOT NULL,
    mode text NOT NULL,
    unit_amount_cents numeric DEFAULT 0 NOT NULL,
    tiers jsonb DEFAULT '[]'::jsonb NOT NULL,
    package_size bigint DEFAULT 0 NOT NULL,
    package_amount_cents numeric DEFAULT 0 NOT NULL,
    reason text,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    deactivated_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT customer_price_overrides_mode_check CHECK ((mode = ANY (ARRAY['per_unit'::text, 'graduated'::text, 'package'::text])))
);
ALTER TABLE ONLY public.customer_price_overrides FORCE ROW LEVEL SECURITY;
ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_pkey PRIMARY KEY (id);
CREATE UNIQUE INDEX customer_price_overrides_active ON public.customer_price_overrides USING btree (tenant_id, customer_id, price_id) WHERE active;
CREATE INDEX customer_price_overrides_price ON public.customer_price_overrides USING btree (tenant_id, price_id);
CREATE TRIGGER set_livemode BEFORE INSERT ON public.customer_price_overrides FOR EACH ROW EXECUTE FUNCTION public.set_livemode_from_session();
ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_price_id_fkey FOREIGN KEY (price_id) REFERENCES public.plan_prices(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.customer_price_overrides
    ADD CONSTRAINT customer_price_overrides_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;
ALTER TABLE public.customer_price_overrides ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.customer_price_overrides USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.customer_price_overrides TO hardcount_app;
