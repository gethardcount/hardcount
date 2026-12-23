-- +goose Up
-- Every billing run tries a failing subscription again, so nothing reads how
-- many attempts failed or when the next one is allowed (ADR-119). A
-- subscription that was waiting or parked is due like any other, and the next
-- run bills it.
ALTER TABLE subscriptions
    DROP COLUMN billing_failure_count,
    DROP COLUMN billing_next_attempt_at;

COMMENT ON COLUMN subscriptions.billing_failed_for IS 'The due instant the billing_* failure record is about. The record is live only while this equals current_billing_period_end on an active row; otherwise the three billing_* columns are stale leftovers. Read them through domain.SubscriptionBillingFailingSQL, never bare.';

-- +goose Down
-- A saved failure comes back as one failed attempt whose next attempt is due
-- now: without a next attempt, the release before reads it as parked.
-- subscriptions forces row-level security, so the bypass is turned on to
-- reach every account's rows.
SET LOCAL app.bypass_rls = 'on';
ALTER TABLE subscriptions
    ADD COLUMN billing_failure_count integer DEFAULT 0 NOT NULL,
    ADD COLUMN billing_next_attempt_at timestamp with time zone;
UPDATE subscriptions
   SET billing_failure_count = 1, billing_next_attempt_at = now()
 WHERE billing_failed_for IS NOT NULL;
COMMENT ON COLUMN subscriptions.billing_failed_for IS 'The due instant the billing_* failure record is about. The record is live only while this equals current_billing_period_end on an active row; otherwise the five billing_* columns are stale leftovers. Read them through domain.SubscriptionBillingFailingSQL, never bare.';
COMMENT ON COLUMN subscriptions.billing_next_attempt_at IS 'Earliest next billing attempt for a live failure record (application clock). NULL on a live record means parked: nothing retries until POST /v1/subscriptions/{id}/retry-billing.';
