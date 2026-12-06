-- +goose Up
-- A plan has no base fee, and a cancel takes effect at once: the plan's fee
-- and its bill timing go, with the timing's CHECK, and so does the column
-- that scheduled a cancel for the period's end. Every table here forces
-- row-level security, so the bypass is turned on to reach every account's
-- rows.
SET LOCAL app.bypass_rls = 'on';

-- The DO block stops the migration, which then changes nothing, while an
-- active subscription is on a plan with a fee or billed in advance, has time
-- not billed yet on an earlier plan with a fee (billing_intervals), or has a
-- cancel scheduled for its period's end. It names each one. Without it:
--   - the fee would no longer be billed, on the subscription's plan or on an
--     earlier plan for time not billed yet;
--   - a plan billed in advance has invoiced its period in progress already,
--     under that period's dates, so that period's close would fail on every
--     try;
--   - the scheduled cancel would never take effect, and the customer would
--     go on being billed.
-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(line, '' ORDER BY tenant_id, livemode DESC, code, id, line)
      INTO found
      FROM (SELECT s.tenant_id, s.livemode, s.code, s.id,
                   format(E'\n  account %s, %s mode: subscription %s (%s) is on plan %s (%s), with a base fee of %s cents %s billed %s',
                          s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END, s.code, s.id, p.code, p.id,
                          p.base_amount_cents, p.currency, replace(p.base_bill_timing, '_', ' ')) AS line
              FROM subscriptions s JOIN plans p ON p.id = s.plan_id
             WHERE s.status = 'active' AND (p.base_amount_cents <> 0 OR p.base_bill_timing = 'in_advance')
            UNION ALL
            SELECT DISTINCT s.tenant_id, s.livemode, s.code, s.id,
                   format(E'\n  account %s, %s mode: subscription %s (%s) has time not billed yet on plan %s (%s), with a base fee of %s cents %s',
                          s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END, s.code, s.id, p.code, p.id,
                          p.base_amount_cents, p.currency)
              FROM subscriptions s
              JOIN billing_intervals b ON b.subscription_id = s.id
              JOIN plans p ON p.id = b.plan_id
             WHERE s.status = 'active' AND p.id <> s.plan_id AND p.base_amount_cents <> 0
               AND (b.ends_at IS NULL OR b.ends_at > s.current_billing_period_start)
            UNION ALL
            SELECT tenant_id, livemode, code, id,
                   format(E'\n  account %s, %s mode: subscription %s (%s) cancels at its period''s end, %s',
                          tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END, code, id,
                          to_char(current_billing_period_end AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI "UTC"'))
              FROM subscriptions
             WHERE status = 'active' AND cancel_at_period_end) named;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00271 removes base fees and scheduled cancels, and these subscriptions have one:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. The statement that lets the upgrade go on: docs/upgrades.md#migration-00271-base-fees-and-scheduled-cancels-are-removed';
    END IF;
END
$$;
-- +goose StatementEnd

-- The two events a scheduled cancel sent are no longer sent: each endpoint's
-- list loses them, so a later edit of the endpoint is not refused for naming
-- one. No prefix entry matches only these two, so none is stripped. An
-- endpoint that listed only them is switched off, not left with an empty
-- list, which an edit would read as every event.
UPDATE webhook_endpoints
   SET events = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(events) e
                           WHERE e #>> '{}' NOT IN ('subscription.cancel_scheduled', 'subscription.cancel_cleared')), '[]'::jsonb),
       active = active AND EXISTS (SELECT 1 FROM jsonb_array_elements(events) e
                                    WHERE e #>> '{}' NOT IN ('subscription.cancel_scheduled', 'subscription.cancel_cleared')),
       updated_at = now()
 WHERE events ?| ARRAY['subscription.cancel_scheduled', 'subscription.cancel_cleared'];

ALTER TABLE subscriptions DROP COLUMN cancel_at_period_end;
ALTER TABLE plans DROP CONSTRAINT plans_base_bill_timing_check;
ALTER TABLE plans DROP COLUMN base_bill_timing;
ALTER TABLE plans DROP COLUMN base_amount_cents;

-- +goose Down
-- The columns come back as no fee, billed in arrears, and no cancel
-- scheduled: what they held is not kept. The stripped event names are not
-- put back, and an endpoint switched off stays off.
ALTER TABLE subscriptions ADD COLUMN cancel_at_period_end boolean DEFAULT false NOT NULL;
ALTER TABLE plans ADD COLUMN base_amount_cents bigint DEFAULT 0 NOT NULL;
ALTER TABLE plans ADD COLUMN base_bill_timing text DEFAULT 'in_arrears' NOT NULL;
-- hardcount:blocking-ddl-ok: every row holds the default just added, and an account has few plans
ALTER TABLE plans ADD CONSTRAINT plans_base_bill_timing_check CHECK (base_bill_timing = ANY (ARRAY['in_advance'::text, 'in_arrears'::text]));
