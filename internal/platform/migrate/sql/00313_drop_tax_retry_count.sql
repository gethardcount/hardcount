-- +goose Up
-- Nothing retries a draft's tax by itself any more: the operator finalizes
-- the draft, and Finalize works the tax out again. So a draft's
-- tax_next_retry_at schedules nothing and is cleared. On an invoice past
-- draft it schedules the next try of a tax commit or reversal, and stays.
-- idx_invoices_tax_retry_due served only the removed retry's list, and
-- tax_retry_count counted its tries; neither is kept. The tables force
-- row-level security, so the bypass is turned on to clear every account's
-- drafts.
SET LOCAL app.bypass_rls = 'on';
UPDATE invoices SET tax_next_retry_at = NULL
 WHERE status = 'draft' AND tax_next_retry_at IS NOT NULL;
DROP INDEX idx_invoices_tax_retry_due;
ALTER TABLE invoices DROP COLUMN tax_retry_count;

-- +goose Down
-- The column comes back as 0 on every row, and the drafts' cleared times are
-- not restored.
ALTER TABLE invoices ADD COLUMN tax_retry_count integer DEFAULT 0 NOT NULL;
CREATE INDEX idx_invoices_tax_retry_due ON invoices USING btree (tenant_id, tax_next_retry_at NULLS FIRST) WHERE ((status = 'draft'::text) AND (tax_status = ANY (ARRAY['pending'::text, 'failed'::text])));
