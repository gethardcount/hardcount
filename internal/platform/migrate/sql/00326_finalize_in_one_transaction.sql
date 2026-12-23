-- +goose Up
-- Finalize works an invoice's tax out and writes it in the transaction that
-- issues the invoice, so no invoice waits for its tax: tax_status,
-- tax_deferred_at, tax_pending_reason and tax_error_code go, with their
-- checks and indexes. An operator's draft whose tax had failed becomes an
-- ordinary draft: its tax is 0, its lines hold the prices entered, and
-- Finalize works its tax out.
--
-- Stops the upgrade, changing nothing, and names:
--   - each usage draft: only a release before v0.13.0 made one, and Finalize
--     now issues only an invoice an operator made;
--   - each issued invoice whose tax is pending: its total lacks the tax, and
--     nothing would show that after the column is gone. No release issues or
--     pays one, so only a row changed by hand is one.
-- A voided invoice is in neither list. The table forces row-level security, so
-- the bypass is turned on to read every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    drafts text;
    untaxed text;
BEGIN
    SELECT string_agg(format(E'\n  account %s (%s mode): draft %s (%s), customer %s, %s cents %s',
                             i.tenant_id, CASE WHEN i.livemode THEN 'live' ELSE 'test' END,
                             i.invoice_number, i.id, c.external_id, i.amount_due_cents, i.currency),
                      '' ORDER BY i.tenant_id, i.invoice_number, i.id)
      INTO drafts
      FROM invoices i
      JOIN customers c ON c.id = i.customer_id
     WHERE i.status = 'draft'
       AND COALESCE(i.billing_reason, '') NOT IN ('', 'manual', 'topup');

    SELECT string_agg(format(E'\n  account %s (%s mode): %s invoice %s (%s), customer %s, %s cents %s',
                             i.tenant_id, CASE WHEN i.livemode THEN 'live' ELSE 'test' END,
                             i.status, i.invoice_number, i.id, c.external_id, i.total_amount_cents, i.currency),
                      '' ORDER BY i.tenant_id, i.invoice_number, i.id)
      INTO untaxed
      FROM invoices i
      JOIN customers c ON c.id = i.customer_id
     WHERE i.status IN ('finalized', 'paid', 'uncollectible')
       AND i.tax_status = 'pending';

    IF drafts IS NOT NULL OR untaxed IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00326 stops on these invoices:%',
            COALESCE(E'\nUsage invoices still a draft:' || drafts ||
                E'\nRestore the backup you took before this upgrade and start the release you came from. There, finalize or void each draft, then upgrade again.', '') ||
            COALESCE(E'\nIssued invoices whose tax was never worked out:' || untaxed ||
                E'\nCheck the total of each and accept it with the statement in the upgrade notes, then start this release again.', '')
            USING HINT = 'This migration changed nothing; the ones before it are applied. What to do: docs/upgrades.md#migration-00326-usage-drafts-and-invoices-without-their-tax';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE invoices
    DROP COLUMN tax_status,
    DROP COLUMN tax_deferred_at,
    DROP COLUMN tax_pending_reason,
    DROP COLUMN tax_error_code;

-- +goose Down
-- Every invoice comes back with its tax ok. That is what the release before
-- gives a draft it has not finalized yet.
ALTER TABLE invoices
    ADD COLUMN tax_status text DEFAULT 'ok' NOT NULL,
    ADD COLUMN tax_deferred_at timestamp with time zone,
    ADD COLUMN tax_pending_reason text DEFAULT '' NOT NULL,
    ADD COLUMN tax_error_code text;
ALTER TABLE invoices
    ADD CONSTRAINT invoices_tax_status_check CHECK (tax_status IN ('ok', 'pending')) NOT VALID,
    ADD CONSTRAINT invoices_tax_error_code_check CHECK (tax_error_code IS NULL OR tax_error_code IN ('customer_data_invalid', 'jurisdiction_unsupported', 'provider_outage', 'provider_auth', 'provider_not_configured', 'unknown')) NOT VALID,
    ADD CONSTRAINT invoices_topup_tax_ok CHECK (billing_reason <> 'topup' OR tax_status = 'ok') NOT VALID;
CREATE INDEX idx_invoices_tax_pending ON invoices USING btree (tenant_id, tax_status, tax_error_code) WHERE tax_status IN ('pending', 'failed');
CREATE INDEX idx_invoices_tax_status_pending ON invoices USING btree (tenant_id, tax_deferred_at) WHERE tax_status IN ('pending', 'failed');
