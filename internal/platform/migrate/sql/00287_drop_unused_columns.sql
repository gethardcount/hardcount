-- +goose Up
-- Four columns nothing reads. dashboard_sessions.user_agent held a
-- browser's user agent, personal data kept for no reader, and this release
-- stops writing it. The other three have had no writer since v0.10.0 or
-- before: dashboard_sessions.last_seen_at, invoice_line_items.proration_factor
-- and invoices.pdf_object_key. Their values are not kept.
ALTER TABLE dashboard_sessions DROP COLUMN user_agent, DROP COLUMN last_seen_at;
ALTER TABLE invoice_line_items DROP COLUMN proration_factor;
ALTER TABLE invoices DROP COLUMN pdf_object_key;

-- +goose Down
ALTER TABLE dashboard_sessions
    ADD COLUMN user_agent text,
    ADD COLUMN last_seen_at timestamp with time zone DEFAULT now() NOT NULL;
ALTER TABLE invoice_line_items ADD COLUMN proration_factor numeric(10,6);
ALTER TABLE invoices ADD COLUMN pdf_object_key text;
