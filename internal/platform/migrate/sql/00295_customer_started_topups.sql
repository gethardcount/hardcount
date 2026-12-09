-- +goose Up
-- A customer can buy credit from their cost link (POST
-- /v1/public/cost-dashboard/{token}/topups).
--   - invoices.customer_started marks the top-ups they started, so the
--     scheduler can withdraw one left unpaid. Every existing invoice was made
--     by the account or the engine, so false is right for each.
--   - tenant_settings.customer_topup_min_cents is the smallest purchase.
--     NULL, the value of every existing account, means purchases are off.
ALTER TABLE invoices ADD COLUMN customer_started boolean NOT NULL DEFAULT false;
ALTER TABLE tenant_settings ADD COLUMN customer_topup_min_cents bigint;

-- +goose Down
ALTER TABLE tenant_settings DROP COLUMN customer_topup_min_cents;
ALTER TABLE invoices DROP COLUMN customer_started;
