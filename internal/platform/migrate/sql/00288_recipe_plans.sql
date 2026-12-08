-- +goose Up
-- recipe_plans is a plan's record of the price list it follows, one row per
-- plan: the list and version it last took, the markup, the providers it
-- takes, and the rate the list last wrote for each of its prices (price id
-- to unit_amount_cents, as a decimal string). A plan price whose rate
-- differs from the written one, or that has no entry, was set by a person,
-- and updating the plan from the list leaves it alone.
--
-- Each plan an install of anthropic_style or openai_style made gets its
-- record, with:
-- - the install's list and version, as the list the plan last took;
-- - the provider that list priced, anthropic or openai: ai_models, which
--   replaces both lists, has a block of each name;
-- - the markup the install chose, or 0 when it chose none (no release
--   before this one had a markup);
-- - for each price the install made, the rate it wrote. That is the rate
--   before the price's first edit or removal, read from that write's audit
--   row; or, for a price never edited or removed, its rate now. Every
--   release from v0.9.0 writes each edit or removal of a price and its
--   audit row in one transaction, and the audit log refuses update and
--   delete.
-- A price gets no entry, and so counts as a person's, when its first edit
-- row holds no per-unit rate (only graduated and package prices, which no
-- list ever wrote, had another shape), or when that rate is the rate after
-- another of its edits. The rows are ordered by the API server's clock, so
-- the second case means the order cannot be trusted. An install whose
-- markup is not a number from 0 to 1000, or of a list that no longer exists
-- (replicate_style), gets no record. Nothing is guessed, and no row stops
-- the upgrade.
--
-- Every table read here forces row-level security, so the bypass is turned
-- on to reach every account's rows. The insert runs once per mode, because
-- the set_livemode trigger stamps each new row's mode from app.livemode.
SET LOCAL app.bypass_rls = 'on';

CREATE TABLE recipe_plans (
    plan_id text PRIMARY KEY REFERENCES plans(id) ON DELETE RESTRICT,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    livemode boolean DEFAULT true NOT NULL,
    recipe_key text NOT NULL,
    recipe_version text NOT NULL,
    markup_percent numeric NOT NULL CHECK (markup_percent >= 0 AND markup_percent <= 1000),
    providers text[] NOT NULL CHECK (cardinality(providers) > 0),
    written_rates jsonb DEFAULT '{}'::jsonb NOT NULL CHECK (jsonb_typeof(written_rates) = 'object'),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE INDEX idx_recipe_plans_tenant ON recipe_plans (tenant_id);
ALTER TABLE recipe_plans ENABLE ROW LEVEL SECURITY;
ALTER TABLE recipe_plans FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recipe_plans USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
CREATE TRIGGER set_livemode BEFORE INSERT ON recipe_plans FOR EACH ROW EXECUTE FUNCTION set_livemode_from_session();
GRANT ALL ON TABLE recipe_plans TO hardcount_app;

CREATE TEMP TABLE recipe_plan_records ON COMMIT DROP AS
SELECT pl.id AS plan_id, i.tenant_id, i.livemode, i.recipe_key, i.recipe_version,
       COALESCE((i.overrides->>'markup_percent')::numeric, 0) AS markup_percent,
       ARRAY[CASE i.recipe_key WHEN 'anthropic_style' THEN 'anthropic' ELSE 'openai' END] AS providers,
       COALESCE((
           SELECT jsonb_object_agg(w.price_id, w.rate)
           FROM (
               SELECT pp.id AS price_id,
                      CASE
                          WHEN e.id IS NULL THEN cur.rate
                          WHEN NOT EXISTS (
                              SELECT 1 FROM audit_log b
                              WHERE b.tenant_id = i.tenant_id AND b.livemode = i.livemode
                                AND b.resource_type = 'plan_price' AND b.resource_id = pp.id AND b.id <> e.id
                                AND CASE WHEN b.metadata->'after'->>'unit_amount_cents' ~ '^[0-9]+(\.[0-9]+)?$'
                                         THEN (b.metadata->'after'->>'unit_amount_cents')::numeric
                                    END = eb.rate
                          ) THEN eb.rate::text
                      END AS rate
               FROM jsonb_array_elements_text(
                        CASE jsonb_typeof(i.created_object_ids->'price_ids')
                            WHEN 'array' THEN i.created_object_ids->'price_ids'
                            ELSE '[]'::jsonb
                        END) AS ids(price_id)
               JOIN plan_prices pp ON pp.id = ids.price_id AND pp.plan_id = pl.id
               -- The price's first edit or removal. Its audit row has the
               -- price's mode, so the lookup is one seek on
               -- idx_audit_log_resource_v2.
               LEFT JOIN LATERAL (
                   SELECT a.id, a.metadata->'before' AS before
                   FROM audit_log a
                   WHERE a.tenant_id = i.tenant_id AND a.livemode = i.livemode
                     AND a.resource_type = 'plan_price' AND a.resource_id = pp.id
                     AND a.action IN ('update', 'delete')
                   ORDER BY a.created_at, a.id
                   LIMIT 1
               ) e ON true
               -- Its rate before, when that is a per-unit rate.
               LEFT JOIN LATERAL (
                   SELECT CASE
                              WHEN COALESCE(e.before->>'mode', 'per_unit') = 'per_unit'
                                   AND jsonb_typeof(e.before->'unit_amount_cents') IN ('string', 'number')
                                   AND e.before->>'unit_amount_cents' ~ '^[0-9]+(\.[0-9]+)?$'
                                  THEN trim_scale((e.before->>'unit_amount_cents')::numeric)
                          END AS rate
               ) eb ON true
               LEFT JOIN LATERAL (
                   SELECT trim_scale(v.unit_amount_cents)::text AS rate
                   FROM plan_price_versions v
                   WHERE v.price_id = pp.id AND NOT v.removed
                   ORDER BY v.valid_from DESC
                   LIMIT 1
               ) cur ON true
           ) w
           WHERE w.rate IS NOT NULL
       ), '{}'::jsonb) AS written_rates,
       i.created_at
FROM recipe_instances i
JOIN plans pl ON pl.id = i.created_object_ids->'plan_ids'->>0 AND pl.tenant_id = i.tenant_id
WHERE i.recipe_key IN ('anthropic_style', 'openai_style')
  AND (i.overrides->>'markup_percent' IS NULL
       OR (i.overrides->>'markup_percent' ~ '^[0-9]+(\.[0-9]+)?$'
           AND (i.overrides->>'markup_percent')::numeric <= 1000));

SET LOCAL app.livemode = 'on';
INSERT INTO recipe_plans (plan_id, tenant_id, recipe_key, recipe_version, markup_percent, providers, written_rates, created_at, updated_at)
SELECT plan_id, tenant_id, recipe_key, recipe_version, markup_percent, providers, written_rates, created_at, created_at
FROM recipe_plan_records WHERE livemode;
SET LOCAL app.livemode = 'off';
INSERT INTO recipe_plans (plan_id, tenant_id, recipe_key, recipe_version, markup_percent, providers, written_rates, created_at, updated_at)
SELECT plan_id, tenant_id, recipe_key, recipe_version, markup_percent, providers, written_rates, created_at, created_at
FROM recipe_plan_records WHERE NOT livemode;

-- +goose Down
-- This drops the records installs since this migration wrote too; Up again
-- rebuilds only those of anthropic_style and openai_style installs.
DROP TABLE recipe_plans;
