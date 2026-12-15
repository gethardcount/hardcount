-- +goose Up
-- Sets invoice_id on each tax_calculations row that has none, to the invoice
-- of the same account whose tax_calculation_id is the row's provider_ref.
-- The tax commit's expiry check finds a row only by its invoice. This release
-- writes invoice_id with the row; earlier ones set it at the tax commit. So
-- an invoice finalized before the upgrade whose commit has not succeeded yet
-- needs the link. These rows are left with no invoice:
--   - no provider_ref (the manual and none providers): never looked up;
--   - a provider_ref no invoice of the account holds, such as a top-up's
--     whose create failed;
--   - a provider_ref two invoices hold: which one it belongs to is unknown.
-- An unlinked row's commit goes to Stripe without the check, and Stripe
-- refuses an expired calculation itself. Both tables force row-level
-- security, so the bypass is turned on to reach every account's rows.
SET LOCAL app.bypass_rls = 'on';
UPDATE tax_calculations c
   SET invoice_id = i.id
  FROM invoices i
 WHERE c.invoice_id IS NULL
   AND c.provider_ref <> ''
   AND i.tenant_id = c.tenant_id
   AND i.tax_calculation_id = c.provider_ref
   AND NOT EXISTS (SELECT 1 FROM invoices o
                    WHERE o.tenant_id = i.tenant_id
                      AND o.tax_calculation_id = i.tax_calculation_id
                      AND o.id <> i.id);

-- +goose Down
-- Nothing to undo: an earlier release sets invoice_id only on rows with none,
-- and reads these links as its own.
SELECT 1;
