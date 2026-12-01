-- +goose Up
-- A meter sums the quantities of its events; its column that could say
-- count, max or last goes, with its CHECK.
--
-- It stops, and changes nothing, while the sum would bill a customer something
-- else: while a meter that does not sum has a price on a plan an active
-- subscription bills, now or at its scheduled plan change. A price removed
-- before the subscription's period in progress began is billed no more. Every
-- table here forces row-level security, so the bypass is turned on to reach
-- every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  meter %s (%s, %s) on plan %s (%s)', event_name, meter_id, aggregation, plan_code, plan_id), '' ORDER BY event_name, meter_id, plan_code, plan_id)
      INTO found
      FROM (SELECT DISTINCT m.event_name, m.id AS meter_id, m.aggregation, p.code AS plan_code, p.id AS plan_id
              FROM (SELECT plan_id, current_billing_period_start AS at FROM subscriptions WHERE status = 'active'
                    UNION
                    SELECT pending_plan_id, now() FROM subscriptions WHERE status = 'active'
                    UNION
                    SELECT b.plan_id, s.current_billing_period_start
                      FROM billing_intervals b JOIN subscriptions s ON s.id = b.subscription_id
                     WHERE s.status = 'active' AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)
                   ) billed
              JOIN plans p ON p.id = billed.plan_id
              JOIN plan_prices pp ON pp.plan_id = p.id
              JOIN meters m ON m.id = pp.meter_id
             WHERE m.aggregation <> 'sum'
               AND NOT EXISTS (SELECT 1 FROM plan_price_versions v
                                WHERE v.price_id = pp.id AND v.removed AND v.valid_from <= COALESCE(billed.at, now()))
           ) x;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00266 makes every meter sum its events, and these meters do not sum and are billed by active subscriptions:%', found
            USING HINT = 'Nothing was changed. What to do, and the query that lists them: docs/upgrades.md#migration-00266-a-meter-sums-its-events';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE meters DROP COLUMN aggregation;

-- +goose Down
ALTER TABLE meters ADD COLUMN aggregation text NOT NULL DEFAULT 'sum';
-- hardcount:blocking-ddl-ok: every row holds the default just added, and an account has few meters
ALTER TABLE meters ADD CONSTRAINT meters_aggregation_check CHECK (aggregation = ANY (ARRAY['sum'::text, 'count'::text, 'max'::text, 'last'::text]));
