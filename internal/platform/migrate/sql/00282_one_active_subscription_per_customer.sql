-- +goose Up
-- Stops the upgrade, changing nothing, while any customer has two or more
-- active subscriptions, and names each customer and subscription: a customer
-- now has one at a time, and 00283 builds the unique index that holds it.
-- Which one to keep is the operator's choice, so the upgrade does not pick:
-- on v0.12.0 they cancel the others (each cancel bills its usage so far), or
-- put the customer on a new plan that holds every price (docs/upgrades.md).
-- The table forces row-level security, so the bypass is turned on to read
-- every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: customer %s (%s): %s',
                             tenant_id, CASE WHEN livemode THEN 'live' ELSE 'test' END,
                             external_id, customer_id, subs),
                      '' ORDER BY tenant_id, livemode DESC, external_id, customer_id)
      INTO found
      FROM (SELECT s.tenant_id, s.livemode, s.customer_id, c.external_id,
                   string_agg(format('subscription %s (%s) on plan %s', s.code, s.id, p.code),
                              ', ' ORDER BY s.code) AS subs
              FROM subscriptions s
              JOIN customers c ON c.id = s.customer_id
              LEFT JOIN plans p ON p.id = s.plan_id
             WHERE s.status = 'active'
             GROUP BY s.tenant_id, s.livemode, s.customer_id, c.external_id
            HAVING count(*) > 1) many;
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00282 gives each customer one active subscription, and these customers have more:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. What to do: docs/upgrades.md#migration-00282-a-customer-has-one-plan';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: the Up changes no row.
SELECT 1;
