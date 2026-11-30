-- +goose Up
-- Every row passes the four constraints 00260 added NOT VALID. 00260 gave
-- every subscription that is not canceled the plan of a live item: 00254
-- canceled each active subscription with no live item, and no release since
-- removes an item. The plans and scheduled changes came from items whose own
-- foreign keys and CHECK held the same rules.
ALTER TABLE subscriptions VALIDATE CONSTRAINT subscriptions_plan_id_fkey;
ALTER TABLE subscriptions VALIDATE CONSTRAINT subscriptions_pending_plan_id_fkey;
ALTER TABLE subscriptions VALIDATE CONSTRAINT subscriptions_plan_check;
ALTER TABLE subscriptions VALIDATE CONSTRAINT subscriptions_pending_both_or_neither;

-- +goose Down
-- Nothing to undo: validating changes no row.
SELECT 1;
