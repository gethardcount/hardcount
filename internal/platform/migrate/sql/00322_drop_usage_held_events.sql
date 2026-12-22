-- +goose Up
-- usage_held_events kept LiteLLM calls whose customer or meter did not exist,
-- until someone released or discarded them. Such a call is now refused, and
-- sent again by hand once the customer exists. Rows still held go with the
-- table: docs/upgrades.md says how to release them before the upgrade.
DROP TABLE usage_held_events;

-- +goose Down
-- The table comes back empty: the rows it held are not kept.
CREATE TABLE usage_held_events (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE RESTRICT,
    livemode boolean DEFAULT true NOT NULL,
    source text NOT NULL,
    external_customer_id text NOT NULL,
    event_name text NOT NULL,
    quantity numeric(38,12) NOT NULL,
    properties jsonb DEFAULT '{}'::jsonb NOT NULL,
    idempotency_key text NOT NULL,
    event_at timestamp with time zone NOT NULL,
    observed_cost_micros bigint,
    reason text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    status text DEFAULT 'held'::text NOT NULL,
    released_event_id text,
    released_customer_id text,
    resolved_at timestamp with time zone,
    CONSTRAINT usage_held_events_reason_check CHECK (reason = ANY (ARRAY['customer_not_found'::text, 'meter_not_found'::text])),
    CONSTRAINT usage_held_events_source_check CHECK (source = 'litellm'::text),
    CONSTRAINT usage_held_events_status_check CHECK (status = ANY (ARRAY['held'::text, 'released'::text, 'discarded'::text])),
    CONSTRAINT usage_held_events_tenant_id_livemode_idempotency_key_key UNIQUE (tenant_id, livemode, idempotency_key)
);
CREATE INDEX usage_held_events_open ON usage_held_events (tenant_id, livemode, status, external_customer_id);
ALTER TABLE usage_held_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE usage_held_events FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON usage_held_events USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
CREATE TRIGGER set_livemode BEFORE INSERT ON usage_held_events FOR EACH ROW EXECUTE FUNCTION set_livemode_from_session();
GRANT ALL ON TABLE usage_held_events TO hardcount_app;
