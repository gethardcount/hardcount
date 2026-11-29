-- +goose Up
-- Removes pausing collection on a subscription: every invoice the engine
-- makes is finalized and collected, unless its tax is pending, and a retry
-- policy that runs out cancels the subscription or does nothing to it. The
-- file is one transaction. In the order it runs:
-- 1. Every table it changes forces row-level security, so the bypass is
--    turned on: the updates must reach every account's rows.
-- 2. An invoice a pause in force holds (finalized, owed, queued for the
--    automatic charge, on a subscription whose pause has no resumes_at or
--    one still to come) leaves the queue. It then waits for the operator,
--    as an invoice that is not queued does: the automatic charge, its claim
--    and the charge when a card is added all require the queue flag, so the
--    upgrade charges none of them. Its updated_at stays, because nothing
--    about the bill changed. A dunning run already open on one keeps its
--    schedule, as it did under the pause.
-- 3. A policy whose final action is pause does nothing to the subscription
--    from now on, and the column's DEFAULT and CHECK lose pause.
-- 4. subscription.collection_paused and subscription.collection_resumed are
--    no longer sent. An endpoint that listed only those events is deleted;
--    every other list loses the names.
-- 5. The pause columns go, with their CHECKs and index. A draft made under
--    a pause stays a draft until it is finalized or voided, except one whose
--    tax is pending: the tax retry finalizes and queues it once its tax is
--    worked out, as it does any draft.
-- hardcount:blocking-ddl-ok: dunning_policies holds at most one row per account and mode, so checking every row takes no time
SET LOCAL app.bypass_rls = 'on';

UPDATE invoices i
SET auto_charge_pending = false
FROM subscriptions s
WHERE s.id = i.subscription_id
  AND i.status = 'finalized'
  AND i.payment_status = 'pending'
  AND i.auto_charge_pending
  AND s.pause_collection_behavior IS NOT NULL
  AND (s.pause_collection_resumes_at IS NULL OR s.pause_collection_resumes_at > now());

UPDATE dunning_policies
SET final_subscription_action = 'none', updated_at = now()
WHERE final_subscription_action = 'pause';

ALTER TABLE dunning_policies ALTER COLUMN final_subscription_action SET DEFAULT 'none';
ALTER TABLE dunning_policies DROP CONSTRAINT dunning_policies_final_subscription_action_check;
ALTER TABLE dunning_policies ADD CONSTRAINT dunning_policies_final_subscription_action_check
    CHECK (final_subscription_action IN ('none', 'cancel'));

-- The list stays as it was: emptied, the API and the dashboard would read it
-- as "all events".
UPDATE webhook_endpoints
SET deleted_at = now(), active = false, updated_at = now()
WHERE deleted_at IS NULL
  AND (events @> '["subscription.collection_paused"]' OR events @> '["subscription.collection_resumed"]')
  AND events <@ '["subscription.collection_paused", "subscription.collection_resumed"]';

UPDATE webhook_endpoints
SET events = events - 'subscription.collection_paused' - 'subscription.collection_resumed', updated_at = now()
WHERE (events @> '["subscription.collection_paused"]' OR events @> '["subscription.collection_resumed"]')
  AND NOT events <@ '["subscription.collection_paused", "subscription.collection_resumed"]';

DROP INDEX idx_subscriptions_pause_collection_resumes_at;
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_pause_collection_invoice_id_check;
ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_pause_collection_behavior_check;
ALTER TABLE subscriptions DROP COLUMN pause_collection_invoice_id;
ALTER TABLE subscriptions DROP COLUMN pause_collection_resumes_at;
ALTER TABLE subscriptions DROP COLUMN pause_collection_behavior;

-- +goose Down
-- Rollback runs only with APP_ENV=local. It puts back the columns, empty,
-- their CHECKs and index, and the policy column's DEFAULT and CHECK. No
-- pause, queue flag, policy or endpoint comes back: the Up kept no record of
-- what it changed.
ALTER TABLE subscriptions ADD COLUMN pause_collection_behavior text;
ALTER TABLE subscriptions ADD COLUMN pause_collection_resumes_at timestamp with time zone;
ALTER TABLE subscriptions ADD COLUMN pause_collection_invoice_id text;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_pause_collection_behavior_check
    CHECK (pause_collection_behavior IS NULL OR pause_collection_behavior = 'keep_as_draft');
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_pause_collection_invoice_id_check
    CHECK (pause_collection_invoice_id IS NULL OR pause_collection_behavior IS NOT NULL);
CREATE INDEX idx_subscriptions_pause_collection_resumes_at ON subscriptions (pause_collection_resumes_at)
    WHERE pause_collection_resumes_at IS NOT NULL;
ALTER TABLE dunning_policies DROP CONSTRAINT dunning_policies_final_subscription_action_check;
ALTER TABLE dunning_policies ADD CONSTRAINT dunning_policies_final_subscription_action_check
    CHECK (final_subscription_action IN ('none', 'pause', 'cancel'));
ALTER TABLE dunning_policies ALTER COLUMN final_subscription_action SET DEFAULT 'pause';
