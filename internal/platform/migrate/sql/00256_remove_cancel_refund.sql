-- +goose Up
-- Removes credit_notes.issue_pending, the flag of a credit note Hardcount
-- issues by itself later. Only a cancel's refund of the unused part of a fee
-- billed in advance, and an item change of an earlier release, wrote one, and
-- nothing in this release issues such a note. The file is one transaction. In
-- the order it runs:
-- 1. The table forces row-level security, so the bypass is turned on: the
--    update must reach every account's rows.
-- 2. Every note still waiting to issue (a draft with the flag) is voided. A
--    migration cannot issue it: issuing grants credit and can call the tax
--    provider. A draft has moved no money: no credit ledger entry, no change
--    to its invoice's amounts, no tax reversal, and the hosted invoice page
--    and the invoice PDF show only issued notes. It keeps its number. No
--    event and no audit row is written. docs/upgrades.md says how to list
--    these notes before upgrading and how to grant their credit by hand.
-- 3. The column is dropped, and idx_credit_notes_issue_pending with it.
SET LOCAL app.bypass_rls = 'on';

UPDATE credit_notes
SET status = 'voided', voided_at = now(), updated_at = now(), issue_pending = false
WHERE status = 'draft' AND issue_pending;

ALTER TABLE credit_notes DROP COLUMN issue_pending;

-- +goose Down
-- Rollback runs only with APP_ENV=local. It puts back the column, false on
-- every row, with its index. Notes the Up voided stay voided: the Up kept no
-- record of which they were.
ALTER TABLE credit_notes ADD COLUMN issue_pending boolean DEFAULT false NOT NULL;
CREATE INDEX idx_credit_notes_issue_pending ON credit_notes (tenant_id, livemode) WHERE issue_pending AND status = 'draft';
