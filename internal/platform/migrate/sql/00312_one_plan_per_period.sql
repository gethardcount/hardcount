-- +goose Up
-- A subscription bills its usage on one plan, its plan_id, over all of its
-- billing intervals, read as one span (ADR-101, amended 2026-12-14). Releases
-- before v0.13.0 could write a second row in a subscription's time: a plan
-- or item change in the middle of a period, or a plan change at its end.
--
-- It stops, and changes nothing, while
--   1. an active subscription's time not invoiced yet holds a row the
--      one-plan reading would bill another way: a row on another plan, or
--      one that starts after the later of current_billing_period_start and
--      started_at, where an earlier release split the subscription; or
--   2. a canceled subscription's row is still open. Every cancel ends it,
--      and the code reads a canceled subscription's usage up to that end.
-- subscriptions and billing_intervals force row-level security, so the
-- bypass is turned on to reach every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: customer %s (%s): subscription %s (%s), billing interval on plan %s from %s to %s: %s',
                             r.tenant_id, CASE WHEN r.livemode THEN 'live' ELSE 'test' END, c.external_id, r.customer_id,
                             r.code, r.id, r.plan_id, r.starts_at, COALESCE(r.ends_at::text, 'open'), r.why), ''
                      ORDER BY r.tenant_id, r.livemode, c.external_id, r.id, r.starts_at)
      INTO found
      FROM (SELECT s.tenant_id, s.livemode, s.customer_id, s.code, s.id, bi.plan_id, bi.starts_at, bi.ends_at,
                   CASE WHEN bi.plan_id <> s.plan_id
                        THEN 'the time not invoiced yet has a row on another plan: an earlier release changed the plan'
                        ELSE 'a row starts inside the time not invoiced yet: an earlier release split the subscription there'
                   END AS why
              FROM subscriptions s
              JOIN billing_intervals bi ON bi.subscription_id = s.id
             WHERE s.status = 'active'
               AND (bi.ends_at IS NULL OR bi.ends_at > s.current_billing_period_start)
               AND (bi.plan_id <> s.plan_id OR bi.starts_at > GREATEST(s.current_billing_period_start, s.started_at))
            UNION ALL
            SELECT s.tenant_id, s.livemode, s.customer_id, s.code, s.id, bi.plan_id, bi.starts_at, bi.ends_at,
                   'the subscription is canceled and this row is still open'
              FROM subscriptions s
              JOIN billing_intervals bi ON bi.subscription_id = s.id
             WHERE s.status = 'canceled' AND bi.ends_at IS NULL) r
      JOIN customers c ON c.id = r.customer_id;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00312 bills each subscription on its one plan, and these billing intervals would be billed another way:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied. What to do: docs/upgrades.md#migration-00312-a-subscription-is-billed-on-its-one-plan';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- The Up changes nothing.
SELECT 1;
