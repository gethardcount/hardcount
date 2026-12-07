-- +goose Up
-- A credit note is now always issued when it is made: no release after this
-- one can issue or void a draft. The DO block stops the migration, which then
-- changes nothing, while any draft credit note exists, and names each one. A
-- draft is an operator's unfinished decision to credit a customer, so the
-- upgrade does not settle it for them: they issue or void each one on
-- v0.12.0 first. The table forces row-level security, so the bypass is
-- turned on to read every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    found text;
BEGIN
    SELECT string_agg(format(E'\n  account %s, %s mode: credit note %s (%s) on invoice %s, %s cents %s%s',
                             cn.tenant_id, CASE WHEN cn.livemode THEN 'live' ELSE 'test' END,
                             cn.credit_note_number, cn.id, COALESCE(i.invoice_number, cn.invoice_id),
                             cn.total_cents, cn.currency,
                             CASE WHEN COALESCE(cn.stripe_refund_id, '') <> '' OR cn.refund_status = 'succeeded'
                                  THEN ', its card refund already went out: issue it' ELSE '' END),
                      '' ORDER BY cn.tenant_id, cn.livemode DESC, cn.credit_note_number, cn.id)
      INTO found
      FROM credit_notes cn
      LEFT JOIN invoices i ON i.id = cn.invoice_id
     WHERE cn.status = 'draft';
    IF found IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00281 ends draft credit notes, and these are drafts:%', found
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. What to do: docs/upgrades.md#migration-00281-credit-notes-only-record-refunds';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: the Up changes no row.
SELECT 1;
