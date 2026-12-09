-- +goose Up
-- credit.balance_low follows the live figure, checked once a minute by the
-- credit_warning job (gate.Warner). The column is the once-per-crossing mark:
-- when the customer was warned, and NULL while they can be warned again. Every
-- customer starts NULL, so one already under the account's level is warned
-- once, at the job's first read of them after the upgrade.
ALTER TABLE customers ADD COLUMN credit_low_warned_at timestamp with time zone;

-- The job's lease role joins the CHECK.
ALTER TABLE leader_leases DROP CONSTRAINT leader_leases_role_check;
-- hardcount:blocking-ddl-ok: leader_leases has one row per job, four in all
ALTER TABLE leader_leases ADD CONSTRAINT leader_leases_role_check CHECK (role = ANY (ARRAY['billing'::text, 'webhook_outbox'::text, 'email_outbox'::text, 'webhook_delivery'::text, 'credit_warning'::text]));

-- +goose Down
DELETE FROM leader_leases WHERE role = 'credit_warning';
ALTER TABLE leader_leases DROP CONSTRAINT leader_leases_role_check;
-- hardcount:blocking-ddl-ok: leader_leases has one row per job, and Down runs only while developing
ALTER TABLE leader_leases ADD CONSTRAINT leader_leases_role_check CHECK (role = ANY (ARRAY['billing'::text, 'webhook_outbox'::text, 'email_outbox'::text, 'webhook_delivery'::text]));
ALTER TABLE customers DROP COLUMN credit_low_warned_at;
