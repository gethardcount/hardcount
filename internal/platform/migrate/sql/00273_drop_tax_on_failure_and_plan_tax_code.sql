-- +goose Up
-- Two columns nothing reads: an account's tax_on_failure, whose CHECK
-- allowed only 'block', which is what a failed tax calculation does, and a
-- plan's tax_code, which no invoice line has taken since base fees went
-- (00271). Stripe Tax uses the account's default product tax code.
ALTER TABLE tenant_settings DROP CONSTRAINT tenant_settings_tax_on_failure_check;
ALTER TABLE tenant_settings DROP COLUMN tax_on_failure;
ALTER TABLE plans DROP COLUMN tax_code;

-- +goose Down
-- The columns come back at their defaults: a plan's code is not kept.
ALTER TABLE plans ADD COLUMN tax_code text DEFAULT '' NOT NULL;
ALTER TABLE tenant_settings ADD COLUMN tax_on_failure text DEFAULT 'block' NOT NULL;
-- hardcount:blocking-ddl-ok: every row holds the default just added, and Down runs only while developing
ALTER TABLE tenant_settings ADD CONSTRAINT tenant_settings_tax_on_failure_check CHECK (tax_on_failure = 'block');
