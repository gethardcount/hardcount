-- +goose Up
-- A cancel takes effect at once: the column that scheduled one for the
-- period's end goes. Every table here forces row-level security, so the
-- bypass is turned on to reach every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- The two events a scheduled cancel sent are no longer sent: each endpoint's
-- list loses them, so a later edit of the endpoint is not refused for naming
-- one. No prefix entry matches only these two, so none is stripped. An
-- endpoint that listed only them is switched off, not left with an empty
-- list.
UPDATE webhook_endpoints
   SET events = COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(events) e
                           WHERE e #>> '{}' NOT IN ('subscription.cancel_scheduled', 'subscription.cancel_cleared')), '[]'::jsonb),
       active = active AND EXISTS (SELECT 1 FROM jsonb_array_elements(events) e
                                    WHERE e #>> '{}' NOT IN ('subscription.cancel_scheduled', 'subscription.cancel_cleared')),
       updated_at = now()
 WHERE events ?| ARRAY['subscription.cancel_scheduled', 'subscription.cancel_cleared'];

ALTER TABLE subscriptions DROP COLUMN cancel_at_period_end;

-- +goose Down
-- The column comes back false: no cancel is scheduled. The stripped event
-- names are not put back.
ALTER TABLE subscriptions ADD COLUMN cancel_at_period_end boolean DEFAULT false NOT NULL;
