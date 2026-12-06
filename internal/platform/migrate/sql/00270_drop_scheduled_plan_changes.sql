-- +goose Up
-- A subscription's plan no longer changes at a period's end: the two columns
-- that held a scheduled change go, with their foreign key and CHECK. Every
-- table here forces row-level security, so the bypass is turned on to reach
-- every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- The three events a scheduled change sent are no longer sent: each
-- endpoint's list loses them, so a later edit of the endpoint is not refused
-- for naming one. An endpoint that listed only those is switched off, not
-- left with an empty list, which an edit would read as every event.
UPDATE webhook_endpoints
   SET events = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(events) e
                           WHERE e #>> '{}' NOT IN ('subscription.pending_change.scheduled', 'subscription.pending_change.applied', 'subscription.pending_change.canceled')), '[]'::jsonb),
       active = active AND EXISTS (SELECT 1 FROM jsonb_array_elements(events) e
                                    WHERE e #>> '{}' NOT IN ('subscription.pending_change.scheduled', 'subscription.pending_change.applied', 'subscription.pending_change.canceled')),
       updated_at = now()
 WHERE events ?| ARRAY['subscription.pending_change.scheduled', 'subscription.pending_change.applied', 'subscription.pending_change.canceled'];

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
