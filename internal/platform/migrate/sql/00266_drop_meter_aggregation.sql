-- +goose Up
-- A meter sums the quantities of its events; its column that could say
-- count, max or last goes, with its CHECK.
ALTER TABLE meters DROP COLUMN aggregation;

-- +goose Down
ALTER TABLE meters ADD COLUMN aggregation text NOT NULL DEFAULT 'sum';
-- hardcount:blocking-ddl-ok: every row holds the default just added, and an account has few meters
ALTER TABLE meters ADD CONSTRAINT meters_aggregation_check CHECK (aggregation = ANY (ARRAY['sum'::text, 'count'::text, 'max'::text, 'last'::text]));
