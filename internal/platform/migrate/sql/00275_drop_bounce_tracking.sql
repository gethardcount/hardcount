-- +goose Up
-- Bounce tracking is gone: Hardcount no longer records that a customer's
-- address bounced or marked an email as spam, and no longer skips such an
-- address. The customer columns that held it, the blind index that found a
-- customer by address, and the outbox's delivery state go. Each table here
-- forces row-level security, so the bypass is turned on to reach every
-- account's rows.
SET LOCAL app.bypass_rls = 'on';

-- The two events bounce tracking sent are no longer sent: each endpoint's
-- list loses them, and customer.*, which matched only them, so a later edit
-- of the endpoint is not refused for naming one. An endpoint that listed only
-- those is switched off, not left with an empty list, which an edit would
-- read as every event.
UPDATE webhook_endpoints
   SET events = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(events) e
                           WHERE e #>> '{}' NOT IN ('customer.email_bounced', 'customer.email_complained', 'customer.*')), '[]'::jsonb),
       active = active AND EXISTS (SELECT 1 FROM jsonb_array_elements(events) e
                                    WHERE e #>> '{}' NOT IN ('customer.email_bounced', 'customer.email_complained', 'customer.*')),
       updated_at = now()
 WHERE events ?| ARRAY['customer.email_bounced', 'customer.email_complained', 'customer.*'];

-- Each column takes its CHECK and its index with it.
ALTER TABLE customers DROP COLUMN email_bidx;
ALTER TABLE customers DROP COLUMN email_status;
ALTER TABLE customers DROP COLUMN email_last_bounced_at;
ALTER TABLE customers DROP COLUMN email_bounce_reason;
ALTER TABLE email_outbox DROP COLUMN delivery_state;

-- +goose Down
-- The columns come back empty: no address is bounced, no email has a
-- delivery report, and no customer has a blind index. The stripped event
-- names are not put back.
ALTER TABLE email_outbox ADD COLUMN delivery_state text DEFAULT 'unknown' NOT NULL;
-- hardcount:blocking-ddl-ok: every row holds the default just added, and Down runs only while developing
ALTER TABLE email_outbox ADD CONSTRAINT email_outbox_delivery_state_check CHECK (delivery_state = ANY (ARRAY['unknown', 'delivered', 'bounced', 'complained']));
ALTER TABLE customers ADD COLUMN email_bounce_reason text;
ALTER TABLE customers ADD COLUMN email_last_bounced_at timestamp with time zone;
ALTER TABLE customers ADD COLUMN email_status text DEFAULT 'unknown' NOT NULL;
-- hardcount:blocking-ddl-ok: every row holds the default just added, and Down runs only while developing
ALTER TABLE customers ADD CONSTRAINT customers_email_status_check CHECK (email_status = ANY (ARRAY['unknown', 'ok', 'bounced', 'complained']));
ALTER TABLE customers ADD COLUMN email_bidx text;
-- hardcount:blocking-ddl-ok: the column was just added and holds no value
CREATE INDEX idx_customers_email_bidx ON customers USING btree (email_bidx) WHERE (email_bidx IS NOT NULL);
