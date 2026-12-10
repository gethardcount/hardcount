-- +goose Up
-- usage_unpriced_reports holds, per account and mode, how far the hourly
-- usage.unpriced webhook has reported: the next report starts at
-- reported_to. A report moves it in the transaction that queues its event,
-- and only from the value it read (usage/unpriced_report.go), so each hour
-- is reported once across restarts and servers.
CREATE TABLE usage_unpriced_reports (
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    livemode boolean DEFAULT true NOT NULL,
    reported_to timestamp with time zone NOT NULL,
    PRIMARY KEY (tenant_id, livemode)
);
ALTER TABLE usage_unpriced_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE usage_unpriced_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON usage_unpriced_reports USING (((current_setting('app.bypass_rls'::text, true) = 'on'::text) OR ((tenant_id = current_setting('app.tenant_id'::text, true)) AND (livemode =
CASE current_setting('app.livemode'::text, true)
    WHEN 'on'::text THEN true
    WHEN 'off'::text THEN false
    ELSE NULL::boolean
END))));
CREATE TRIGGER set_livemode BEFORE INSERT ON usage_unpriced_reports FOR EACH ROW EXECUTE FUNCTION set_livemode_from_session();
GRANT ALL ON TABLE usage_unpriced_reports TO hardcount_app;

-- +goose Down
DROP TABLE usage_unpriced_reports;
