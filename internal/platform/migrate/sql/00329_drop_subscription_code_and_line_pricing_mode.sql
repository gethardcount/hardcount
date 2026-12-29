-- +goose Up
-- Drops two columns that say nothing. A subscription's code repeats its id,
-- and nobody can set it. A usage line's pricing_mode is always per_unit,
-- since 00277 removed graduated and package prices. Dropping code drops its
-- unique constraint too.
ALTER TABLE subscriptions DROP COLUMN code;
ALTER TABLE invoice_line_items DROP COLUMN pricing_mode;

-- +goose Down
-- Each subscription gets its id as its code, as the release before writes it.
-- pricing_mode comes back empty: the release before reads that as no mode.
-- subscriptions forces row-level security, so the bypass is turned on to
-- reach every account's rows.
SET LOCAL app.bypass_rls = 'on';
ALTER TABLE invoice_line_items ADD COLUMN pricing_mode text;
ALTER TABLE subscriptions ADD COLUMN code text;
UPDATE subscriptions SET code = id;
ALTER TABLE subscriptions
    ALTER COLUMN code SET NOT NULL,
    ADD CONSTRAINT subscriptions_tenant_id_livemode_code_key UNIQUE (tenant_id, livemode, code);
