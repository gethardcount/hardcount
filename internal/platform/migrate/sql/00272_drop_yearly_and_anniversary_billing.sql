-- +goose Up
-- Every period ends on the first of a month: a plan's billing interval goes,
-- with its CHECK, and so do a subscription's billing time, with its CHECK,
-- and its anchor day. Every table here forces row-level security, so the
-- bypass is turned on to reach every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- The DO block stops the migration, which then changes nothing, while an
-- active subscription is on a yearly plan. It names each one. Without it,
-- the year in progress would still be billed at its end, but each period
-- after it would be a month: a monthly invoice where the customer agreed to
-- a yearly one, with prices sized for a year applied to each month.
-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: subscription %s (%s) is on yearly plan %s (%s), its year ending %s',
                             s.tenant_id, CASE WHEN s.livemode THEN 'live' ELSE 'test' END, s.code, s.id, p.code, p.id,
                             to_char(s.current_billing_period_end AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI "UTC"')),
                      '' ORDER BY s.tenant_id, s.livemode DESC, s.code, s.id)
      INTO found
      FROM subscriptions s JOIN plans p ON p.id = s.plan_id
     WHERE s.status = 'active' AND p.billing_interval = 'yearly';
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00272 removes yearly plans, and these subscriptions are on one:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. The statement that lets the upgrade go on: docs/upgrades.md#migration-00272-yearly-plans-and-anniversary-billing-are-removed';
    END IF;
END
$$;
-- +goose StatementEnd

-- A subscription billed on the day it started keeps its period in progress.
-- That period's close opens a short one to the next first, and calendar
-- months follow. Nothing is prorated: a plan has no base fee (00271).
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_billing_time_check;
ALTER TABLE subscriptions DROP COLUMN billing_time;
ALTER TABLE subscriptions DROP COLUMN billing_anchor_day;
ALTER TABLE plans DROP CONSTRAINT plans_billing_interval_check;
ALTER TABLE plans DROP COLUMN billing_interval;

-- +goose Down
-- The columns come back as monthly plans and calendar subscriptions with no
-- anchor day: what they held is not kept.
ALTER TABLE plans ADD COLUMN billing_interval text DEFAULT 'monthly' NOT NULL;
ALTER TABLE subscriptions ADD COLUMN billing_time text DEFAULT 'calendar' NOT NULL;
ALTER TABLE subscriptions ADD COLUMN billing_anchor_day smallint DEFAULT 0 NOT NULL;
-- hardcount:blocking-ddl-ok: every row holds the default just added, and Down runs only while developing
ALTER TABLE plans ADD CONSTRAINT plans_billing_interval_check CHECK (billing_interval = ANY (ARRAY['monthly'::text, 'yearly'::text]));
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_billing_time_check CHECK (billing_time = ANY (ARRAY['calendar'::text, 'anniversary'::text]));
