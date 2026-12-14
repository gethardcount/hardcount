-- +goose Up
-- A plan bills usage from the instant it started, not from 00:00 that day
-- (ADR-012, amended 2026-12-14). A new subscription's billing interval now
-- opens at its started_at, and the code no longer starts a usage window at
-- another subscription's end inside it (the floor).
--
-- This moves the rows the floor kept apart: each row of a subscription that
-- starts before its started_at, when another subscription of the customer
-- stopped billing after that subscription's first row started and no later
-- than its started_at (a move, or an end and a new plan the same day). The
-- row starts at started_at instead; a row that ended before then is left
-- empty, at its end. The old start is kept in starts_at_before_00311 for the
-- Down. What the move changes: an open first period no longer bills its
-- usage from before the plan started. Every other row keeps its start, so an
-- open first period with no such end still bills from 00:00.
--
-- It stops, changing nothing, while an active subscription has time not
-- invoiced yet that another subscription of the customer billed: that
-- subscription's billing ended after this one's started_at (an overlap), or
-- after its period start when it has no started_at. Without the floor, that
-- time would be billed twice. subscriptions and billing_intervals force
-- row-level security, so the bypass is turned on to reach every account's
-- rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: customer %s (%s): subscription %s (%s), started %s, and subscription %s (%s), billed to %s',
                             tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END, external_id, customer_id,
                             code, id, COALESCE(started_at::text, 'unknown'), other_code, other_id, other_end), ''
                      ORDER BY tenant_id, livemode, external_id, id, other_id)
      INTO found
      FROM (SELECT s.tenant_id, s.livemode, c.external_id, s.customer_id, s.code, s.id, s.started_at,
                   o.code AS other_code, o.id AS other_id, max(b.ends_at) AS other_end
              FROM subscriptions s
              JOIN customers c ON c.id = s.customer_id
              JOIN subscriptions o ON o.customer_id = s.customer_id AND o.id <> s.id
              JOIN billing_intervals b ON b.subscription_id = o.id
             WHERE s.status = 'active'
               AND s.current_billing_period_start IS NOT NULL
               AND o.current_billing_period_start IS NOT NULL
               AND o.current_billing_period_end IS NOT NULL
               AND b.ends_at > b.starts_at
               AND b.ends_at > GREATEST(s.current_billing_period_start, s.started_at)
             GROUP BY s.tenant_id, s.livemode, c.external_id, s.customer_id, s.code, s.id, s.started_at, o.code, o.id) billed_twice;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00311 bills a plan''s usage from the instant it started, and these active subscriptions have time not invoiced yet that another subscription billed:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.14.0 does not run on this database. What to do: docs/upgrades.md#migration-00311-usage-counts-from-the-plans-start';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE billing_intervals ADD COLUMN starts_at_before_00311 timestamp with time zone;

COMMENT ON COLUMN billing_intervals.starts_at_before_00311 IS 'Where migration 00311 moved the row from: its start before it was moved to its subscription''s started_at. Only that migration''s Down reads it.';

UPDATE billing_intervals bi
   SET starts_at_before_00311 = bi.starts_at,
       starts_at = LEAST(s.started_at, COALESCE(bi.ends_at, s.started_at))
  FROM subscriptions s
 WHERE s.id = bi.subscription_id
   AND bi.starts_at < s.started_at
   AND EXISTS (
       SELECT 1
         FROM subscriptions o
         JOIN billing_intervals b ON b.subscription_id = o.id
        WHERE o.customer_id = s.customer_id
          AND o.id <> s.id
          AND o.current_billing_period_start IS NOT NULL
          AND o.current_billing_period_end IS NOT NULL
          AND b.ends_at > b.starts_at
          AND b.ends_at > (SELECT min(f.starts_at) FROM billing_intervals f WHERE f.subscription_id = s.id)
          AND b.ends_at <= s.started_at);

-- +goose Down
-- The moved rows go back to their old starts, which the floor kept apart on
-- the code before this migration.
SET LOCAL app.bypass_rls = 'on';
UPDATE billing_intervals SET starts_at = starts_at_before_00311 WHERE starts_at_before_00311 IS NOT NULL;
ALTER TABLE billing_intervals DROP COLUMN starts_at_before_00311;
