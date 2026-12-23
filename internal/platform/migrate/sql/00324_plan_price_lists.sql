-- +goose Up
-- Drops recipe_instances, the install records, which nothing reads any more.
-- Renames recipe_plans to plan_price_lists: it holds the price list each
-- plan follows.
--
-- The lists anthropic_style and openai_style became ai_models in v0.13.0.
-- A record made under either name takes the new one here, so the code does
-- not look the old names up. Its version stays the old list's until the
-- plan is updated. Neither old list had a version 2.1.0, which ai_models has
-- in this release, so such a plan still shows that it has an update.
SET LOCAL app.bypass_rls = 'on';

UPDATE recipe_plans SET recipe_key = 'ai_models'
WHERE recipe_key IN ('anthropic_style', 'openai_style');

DROP TABLE recipe_instances;

ALTER TABLE recipe_plans RENAME TO plan_price_lists;
ALTER TABLE plan_price_lists RENAME COLUMN recipe_key TO list_key;
ALTER TABLE plan_price_lists RENAME COLUMN recipe_version TO list_version;
ALTER INDEX idx_recipe_plans_tenant RENAME TO idx_plan_price_lists_tenant;

-- +goose Down
-- recipe_instances comes back empty, and a record renamed to ai_models
-- keeps that name: the old values are not kept. The previous release runs on
-- both.
ALTER INDEX idx_plan_price_lists_tenant RENAME TO idx_recipe_plans_tenant;
ALTER TABLE plan_price_lists RENAME COLUMN list_version TO recipe_version;
ALTER TABLE plan_price_lists RENAME COLUMN list_key TO recipe_key;
ALTER TABLE plan_price_lists RENAME TO recipe_plans;

CREATE TABLE recipe_instances (
    id text DEFAULT ('hc_rec_'::text || encode(gen_random_bytes(12), 'hex'::text)) PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    recipe_key text NOT NULL,
    recipe_version text NOT NULL,
    overrides jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_object_ids jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text,
    livemode boolean DEFAULT true NOT NULL,
    CONSTRAINT recipe_instances_tenant_livemode_key_key UNIQUE (tenant_id, livemode, recipe_key)
);
CREATE INDEX idx_recipe_instances_tenant ON recipe_instances (tenant_id, created_at DESC);
ALTER TABLE recipe_instances ENABLE ROW LEVEL SECURITY;
ALTER TABLE recipe_instances FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON recipe_instances USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
CREATE TRIGGER set_livemode BEFORE INSERT ON recipe_instances FOR EACH ROW EXECUTE FUNCTION set_livemode_from_session();
GRANT ALL ON TABLE recipe_instances TO hardcount_app;
