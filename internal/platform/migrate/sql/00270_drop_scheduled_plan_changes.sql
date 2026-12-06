-- +goose Up
-- A subscription's plan no longer changes at a period's end: the two columns
-- that held a scheduled change go, with their foreign key and CHECK. Every
-- table here forces row-level security, so the bypass is turned on to reach
-- every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- It stops, and changes nothing, while a subscription has a plan change
-- scheduled: dropped, the change would never apply, and the customer would go
-- on being billed on the old plan.
-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: subscription %s (%s), moving to plan %s at %s',
                             tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END, code, id,
                             pending_plan_id, to_char(pending_plan_effective_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI "UTC"')), ''
                      ORDER BY tenant_id, livemode DESC, code, id)
      INTO found FROM subscriptions WHERE pending_plan_id IS NOT NULL;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00270 removes scheduled plan changes, and these subscriptions have one:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. The statement that lets the upgrade go on: docs/upgrades.md#migration-00270-scheduled-plan-changes-are-removed';
    END IF;
END
$$;
-- +goose StatementEnd

-- The three events a scheduled change sent are no longer sent: each
-- endpoint's list loses them, and the prefix entry that matched only them,
-- so a later edit of the endpoint is not refused for naming one. An endpoint that listed only those is switched off, not
-- left with an empty list, which an edit would read as every event.
UPDATE webhook_endpoints
   SET events = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(events) e
                           WHERE e #>> '{}' NOT IN ('subscription.pending_change.scheduled', 'subscription.pending_change.applied', 'subscription.pending_change.canceled', 'subscription.pending_change.*')), '[]'::jsonb),
       active = active AND EXISTS (SELECT 1 FROM jsonb_array_elements(events) e
                                    WHERE e #>> '{}' NOT IN ('subscription.pending_change.scheduled', 'subscription.pending_change.applied', 'subscription.pending_change.canceled', 'subscription.pending_change.*')),
       updated_at = now()
 WHERE events ?| ARRAY['subscription.pending_change.scheduled', 'subscription.pending_change.applied', 'subscription.pending_change.canceled', 'subscription.pending_change.*'];

ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_pending_both_or_neither;
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_pending_plan_id_fkey;
ALTER TABLE subscriptions DROP COLUMN pending_plan_effective_at;
ALTER TABLE subscriptions DROP COLUMN pending_plan_id;

-- +goose Down
-- The columns come back empty: no change is scheduled. The stripped event
-- names are not put back.
ALTER TABLE subscriptions ADD COLUMN pending_plan_id text;
ALTER TABLE subscriptions ADD COLUMN pending_plan_effective_at timestamp with time zone;
-- hardcount:blocking-ddl-ok: the column was just added and holds no value
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_pending_plan_id_fkey FOREIGN KEY (pending_plan_id) REFERENCES plans(id) ON DELETE RESTRICT;
-- hardcount:blocking-ddl-ok: both columns were just added and hold no value
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_pending_both_or_neither CHECK ((pending_plan_id IS NULL) = (pending_plan_effective_at IS NULL));
