-- +goose Up
-- Writes each usage draft whose tax is pending as a usage invoice is made
-- now: tax ok, no tax facts, and each line's reason that credit pays it, or
-- no reason on an account whose tax provider is none
-- (billing.Engine.untaxedUsage; an account with no settings row uses the
-- manual provider). It changes no amount. Such a draft is left from before
-- the tax moved to the credit purchase (ADR-078's 2026-12-09 amendment):
-- migration 00294 stops only on live accounts that charge tax, so test mode
-- and an account that has stopped charging tax can still hold one. A tax
-- retry used to tax and finalize it; from this release no retry finalizes a
-- draft, and the operator's Finalize issues it.
--
-- Stops the upgrade, changing nothing, and names each usage draft that
-- holds a tax this release would mishandle:
--   - its tax is pending and it holds a tax amount or a tax calculation:
--     writing it as untaxed would drop a tax that was worked out;
--   - in live mode, it holds a Stripe Tax calculation not recorded at
--     Stripe: Finalize no longer checks the calculation's expiry, so it
--     could issue a tax that Stripe never records. Test mode files no tax,
--     so a test-mode draft is let through.
-- A usage invoice is one a subscription's billing made
-- (domain.PaidFromCreditOnlySQL). The tables force row-level security, so
-- the bypass is turned on to read every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    held text;
BEGIN
    SELECT string_agg(format(E'\n  account %s (%s mode): draft %s (%s), customer %s, %s cents %s tax%s, %s',
                             i.tenant_id, CASE WHEN i.livemode THEN 'live' ELSE 'test' END,
                             i.invoice_number, i.id, c.external_id, i.tax_amount_cents, i.currency,
                             CASE WHEN i.tax_calculation_id <> '' THEN format(', calculation %s', i.tax_calculation_id) ELSE '' END,
                             CASE WHEN i.tax_status = 'pending' THEN 'tax pending' ELSE 'calculation not recorded at Stripe' END),
                      '' ORDER BY i.tenant_id, i.invoice_number, i.id)
      INTO held
      FROM invoices i
      JOIN customers c ON c.id = i.customer_id
     WHERE i.status = 'draft'
       AND COALESCE(i.billing_reason, '') NOT IN ('', 'manual', 'topup')
       AND ((i.tax_status = 'pending'
             AND (i.tax_amount_cents <> 0 OR i.tax_calculation_id <> ''
                  OR EXISTS (SELECT 1 FROM invoice_line_items li
                              WHERE li.invoice_id = i.id AND li.tax_amount_cents <> 0)))
            OR (i.tax_status <> 'pending' AND i.livemode
                AND i.tax_calculation_id <> '' AND COALESCE(i.tax_transaction_id, '') = ''));

    IF held IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00299 stops on these usage drafts, which hold a tax:%',
            held ||
            E'\nRestore the backup you took before this upgrade and start v0.12.0. There, finalize or void each draft (click Retry tax first if its tax is pending or Finalize asks for it), then upgrade again.'
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. What to do: docs/upgrades.md#migration-00299-usage-drafts-waiting-for-tax';
    END IF;

    UPDATE invoice_line_items li
       SET tax_rate = 0, tax_jurisdiction = '',
           tax_reason = CASE WHEN COALESCE(ts.tax_provider, 'manual') IN ('', 'none') THEN '' ELSE 'paid_from_prepaid_credit' END
      FROM invoices i
      LEFT JOIN tenant_settings ts ON ts.tenant_id = i.tenant_id
     WHERE li.invoice_id = i.id
       AND i.status = 'draft'
       AND i.tax_status = 'pending'
       AND COALESCE(i.billing_reason, '') NOT IN ('', 'manual', 'topup');

    UPDATE invoices
       SET tax_status = 'ok', tax_rate = 0, tax_name = '', tax_country = '', tax_id = '',
           tax_provider = '', tax_reverse_charge = false, tax_exempt_reason = '',
           tax_deferred_at = NULL, tax_pending_reason = '', tax_error_code = NULL,
           tax_next_retry_at = NULL, updated_at = now()
     WHERE status = 'draft'
       AND tax_status = 'pending'
       AND COALESCE(billing_reason, '') NOT IN ('', 'manual', 'topup');
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: the drafts' pending tax is not kept, and a usage invoice
-- carries none.
SELECT 1;
