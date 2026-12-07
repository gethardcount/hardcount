-- +goose Up
-- Every price bills quantity × unit_amount_cents: a price version loses its
-- mode, tiers and package columns. The table forces row-level security, so
-- the bypass is turned on to reach every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- The DO block stops the migration, which then changes nothing, while a
-- graduated or package version can still price usage, and names each one.
-- A version is in force from its valid_from to the next version's. It can
-- still price usage when it is a price's latest version, on any plan,
-- since a plan no one is on can be subscribed to; or when it ends after
-- the start of an active subscription's period not billed yet, on the
-- subscription's plan or on an earlier plan with time not billed yet
-- (billing_intervals). Without the block, the delete below would take that
-- usage's price away, for the period in progress too: it would bill at an
-- earlier version's rate, at another price of the plan, or not at all.
-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    WITH billed AS (
        SELECT plan_id, current_billing_period_start AS at FROM subscriptions WHERE status = 'active'
        UNION
        SELECT b.plan_id, s.current_billing_period_start
          FROM billing_intervals b JOIN subscriptions s ON s.id = b.subscription_id
         WHERE s.status = 'active' AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)
    ), versions AS (
        SELECT v.*, lead(v.valid_from) OVER (PARTITION BY v.price_id ORDER BY v.valid_from) AS ends_at
          FROM plan_price_versions v
    )
    SELECT string_agg(format(E'\n  account %s, %s mode: price %s of plan %s (%s), on meter %s, is %s in version %s%s',
                             v.tenant_id, CASE WHEN v.livemode THEN 'live' ELSE 'test' END, v.price_id, p.code, p.id,
                             m.event_name, v.mode, v.id,
                             CASE WHEN v.ends_at IS NULL THEN ''
                                  ELSE ', until ' || to_char(v.ends_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI "UTC"') END), ''
                      ORDER BY v.tenant_id, v.livemode DESC, p.code, v.price_id, v.valid_from)
      INTO found
      FROM versions v
      JOIN plan_prices pp ON pp.id = v.price_id
      JOIN plans p ON p.id = pp.plan_id
      JOIN meters m ON m.id = pp.meter_id
     WHERE v.mode IN ('graduated', 'package')
       AND (v.ends_at IS NULL OR EXISTS (SELECT 1 FROM billed WHERE billed.plan_id = p.id AND billed.at < v.ends_at));
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00277 removes graduated and package prices, and these can still price usage:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. The statement that lets the upgrade go on: docs/upgrades.md#migration-00277-graduated-and-package-prices-are-removed';
    END IF;
END
$$;
-- +goose StatementEnd

-- The graduated and package versions left price nothing: no period not
-- billed yet reads them. They go, as a price write on a plan no one has
-- used deletes earlier versions.
DELETE FROM plan_price_versions WHERE mode IN ('graduated', 'package');
ALTER TABLE plan_price_versions
    DROP CONSTRAINT plan_price_versions_shape,
    DROP CONSTRAINT plan_price_versions_mode_check,
    DROP CONSTRAINT plan_price_versions_package_size_check,
    DROP CONSTRAINT plan_price_versions_package_amount_cents_check,
    DROP COLUMN mode,
    DROP COLUMN tiers,
    DROP COLUMN package_size,
    DROP COLUMN package_amount_cents;
-- hardcount:blocking-ddl-ok: plan_price_versions is small: an account has few prices, each with few versions
ALTER TABLE plan_price_versions ADD CONSTRAINT plan_price_versions_shape
    CHECK ((removed AND unit_amount_cents IS NULL) OR (NOT removed AND unit_amount_cents IS NOT NULL));

-- +goose Down
-- Every version that is not a removal comes back per_unit, which it is.
ALTER TABLE plan_price_versions
    DROP CONSTRAINT plan_price_versions_shape,
    ADD COLUMN mode text,
    ADD COLUMN tiers jsonb,
    ADD COLUMN package_size bigint,
    ADD COLUMN package_amount_cents numeric;
UPDATE plan_price_versions SET mode = 'per_unit' WHERE NOT removed;
-- hardcount:blocking-ddl-ok: plan_price_versions is small: an account has few prices, each with few versions
ALTER TABLE plan_price_versions
    ADD CONSTRAINT plan_price_versions_mode_check CHECK ((mode = ANY (ARRAY['per_unit'::text, 'graduated'::text, 'package'::text]))),
    ADD CONSTRAINT plan_price_versions_package_amount_cents_check CHECK ((package_amount_cents >= (0)::numeric)),
    ADD CONSTRAINT plan_price_versions_package_size_check CHECK ((package_size > 0)),
    ADD CONSTRAINT plan_price_versions_shape CHECK (((removed AND (mode IS NULL) AND (unit_amount_cents IS NULL) AND (tiers IS NULL) AND (package_size IS NULL) AND (package_amount_cents IS NULL)) OR ((NOT removed) AND (mode = 'per_unit'::text) AND (unit_amount_cents IS NOT NULL) AND (tiers IS NULL) AND (package_size IS NULL) AND (package_amount_cents IS NULL)) OR ((NOT removed) AND (mode = 'graduated'::text) AND (unit_amount_cents IS NULL) AND (jsonb_typeof(tiers) = 'array'::text) AND (package_size IS NULL) AND (package_amount_cents IS NULL)) OR ((NOT removed) AND (mode = 'package'::text) AND (unit_amount_cents IS NULL) AND (tiers IS NULL) AND (package_size IS NOT NULL) AND (package_amount_cents IS NOT NULL))));
