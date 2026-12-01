-- +goose Up
-- A meter sums the quantities of its events; its column that could say
-- count, max or last goes, with its CHECK.
--
-- It stops, and changes nothing, while a meter that does not sum has a price
-- that can still make a bill, which would then be of the sum:
--   - a price whose latest version is not a removal, on any plan: a plan no
--     one is on can be subscribed to; or
--   - a removed price an active subscription's period in progress still bills:
--     the removal came after that period began, on the subscription's plan or
--     on one the period holds a stretch on.
-- Every table here forces row-level security, so the bypass is turned on to
-- reach every account's rows.
SET LOCAL app.bypass_rls = 'on';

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
    ), bills AS (
        SELECT DISTINCT m.tenant_id, CASE WHEN m.livemode THEN 'live' ELSE 'test' END AS mode,
               m.event_name, m.id AS meter_id, m.aggregation, p.code AS plan_code, p.id AS plan_id
          FROM meters m
          JOIN plan_prices pp ON pp.meter_id = m.id
          JOIN plans p ON p.id = pp.plan_id
          JOIN LATERAL (SELECT v.removed, v.valid_from FROM plan_price_versions v
                         WHERE v.price_id = pp.id ORDER BY v.valid_from DESC LIMIT 1) latest ON true
         WHERE m.aggregation <> 'sum'
           AND (NOT latest.removed
                OR EXISTS (SELECT 1 FROM billed WHERE billed.plan_id = p.id AND billed.at < latest.valid_from))
    )
    SELECT string_agg(format(E'\n  account %s, %s mode: meter %s (%s, %s) on plan %s (%s)', tenant_id, mode, event_name, meter_id, aggregation, plan_code, plan_id), ''
                      ORDER BY tenant_id, mode, event_name, meter_id, plan_code, plan_id)
      INTO found FROM bills;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00266 makes every meter sum its events, and these meters do not sum and have a price that can still make a bill:%', found
            USING HINT = 'Nothing was changed. What to do, and the query that lists them: docs/upgrades.md#migration-00266-a-meter-sums-its-events';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE meters DROP COLUMN aggregation;

-- +goose Down
-- Every meter comes back as sum: what it was is not kept.
ALTER TABLE meters ADD COLUMN aggregation text NOT NULL DEFAULT 'sum';
-- hardcount:blocking-ddl-ok: every row holds the default just added, and an account has few meters
ALTER TABLE meters ADD CONSTRAINT meters_aggregation_check CHECK (aggregation = ANY (ARRAY['sum'::text, 'count'::text, 'max'::text, 'last'::text]));
