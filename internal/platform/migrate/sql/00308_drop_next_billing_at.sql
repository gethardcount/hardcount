-- +goose Up
-- A subscription is due at its period end: next_billing_at goes. On an
-- active row it always held the period end, since every writer from
-- v0.10.0 on sets the two in one statement.
--
-- It stops, and changes nothing, while an active subscription's
-- next_billing_at differs from its period end: after the upgrade that row
-- would be billed at another time, and one with no next_billing_at, which
-- no billing run picks up today, would start billing. Only a row changed by
-- hand, or one an earlier release left, can stop it. An active row with no
-- period end is billed neither before nor after, and does not stop it.
-- subscriptions forces row-level security, so the bypass is turned on to
-- reach every account's rows. 00309 builds the due scans' index on the
-- period end.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: subscription %s, period end %s, next_billing_at %s',
                             tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END, id,
                             current_billing_period_end, COALESCE(next_billing_at::text, 'none')), ''
                      ORDER BY tenant_id, livemode, id)
      INTO found
      FROM subscriptions
     WHERE status = 'active'
       AND current_billing_period_end IS NOT NULL
       AND next_billing_at IS DISTINCT FROM current_billing_period_end;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00308 bills a subscription at its period end, and these active subscriptions are due at another time:%', found
            USING HINT = 'Nothing was changed. What to do, and the query that lists them: docs/upgrades.md#migration-00308-a-subscription-is-due-at-its-period-end';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE subscriptions DROP COLUMN next_billing_at;

COMMENT ON COLUMN subscriptions.billing_failed_for IS 'The due instant the billing_* failure record is about. The record is live ONLY while this equals current_billing_period_end on an active row; otherwise the five billing_* columns are stale leftovers. Read them through domain.SubscriptionBillingFailingSQL, never bare.';

-- +goose Down
-- next_billing_at comes back as each row's period end, which every active
-- row the Up let through held.
SET LOCAL app.bypass_rls = 'on';
ALTER TABLE subscriptions ADD COLUMN next_billing_at timestamp with time zone;
UPDATE subscriptions SET next_billing_at = current_billing_period_end;
CREATE INDEX idx_subscriptions_next_billing ON subscriptions USING btree (next_billing_at, status) WHERE (status = 'active'::text);
COMMENT ON COLUMN subscriptions.billing_failed_for IS 'The due instant the billing_* failure record is about. The record is live ONLY while this equals next_billing_at on an active row; otherwise the five billing_* columns are stale leftovers. Read them through domain.SubscriptionBillingFailingSQL, never bare.';
