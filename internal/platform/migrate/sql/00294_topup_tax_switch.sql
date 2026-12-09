-- +goose Up
-- Stops the upgrade, changing nothing, while an account that charges tax
-- holds, in live mode, something the new tax rule would tax twice or not at
-- all, and names each. From this release a top-up carries the tax when it is
-- bought and a usage invoice carries none (ADR-078's 2026-12-09 amendment).
-- An account charges tax when it uses Stripe Tax, or the manual provider at a
-- rate above 0. Four things stop it:
--   1. Credit with no tax that can still pay usage, which would then carry
--      no tax at all: credit sold untaxed, and credit a credit note or a void
--      gave back (their tax was reversed). Expired credit counts while a
--      period close still owes it (domain.CreditDrawOwedSQL). Credit nobody
--      bought (promotional, goodwill, a positive adjustment) is left out: it
--      pays usage untaxed, as new promotional credit does.
--   2. An unpaid top-up with no tax: paid after the upgrade, it sells credit
--      untaxed.
--   3. A usage invoice that carries tax and that credit can still pay: one
--      finalized with an amount due, or one written off with credit applied
--      (voiding it after the upgrade hands back credit bought untaxed).
--   4. A usage draft whose tax is pending or charged: retried or finalized,
--      it charges tax on usage.
-- 1 and 2 leave out a customer marked exempt or reverse charge: their
-- credit is untaxed under both rules. Test mode is left out: its money is
-- not real. The tables force row-level security, so the bypass is turned on
-- to read every account's rows.
SET LOCAL app.bypass_rls = 'on';

-- +goose StatementBegin
DO $$
DECLARE
    credit text;
    topups text;
    taxed text;
    drafts text;
BEGIN
    -- 1. A commit grant counts as untaxed unless a commit line of the
    -- invoice that bought it carried tax.
    SELECT string_agg(format(E'\n  account %s: customer %s (%s), %s cents %s unspent',
                             tenant_id, external_id, customer_id, unspent, currency),
                      '' ORDER BY tenant_id, external_id, currency)
      INTO credit
      FROM (SELECT g.tenant_id, c.external_id, g.customer_id, g.currency,
                   sum(g.amount_cents - g.consumed_cents) AS unspent
              FROM customer_credit_ledger g
              JOIN customers c ON c.id = g.customer_id
              JOIN tenant_settings ts ON ts.tenant_id = g.tenant_id
              LEFT JOIN customer_billing_profiles bp ON bp.customer_id = g.customer_id
             WHERE g.livemode
               AND g.amount_cents > g.consumed_cents
               AND (ts.tax_provider = 'stripe_tax' OR (ts.tax_provider = 'manual' AND ts.tax_rate > 0))
               AND COALESCE(bp.tax_status, 'standard') NOT IN ('exempt', 'reverse_charge')
               AND ((g.grant_kind = 'commit'
                     AND NOT EXISTS (SELECT 1 FROM invoice_line_items li
                                      WHERE li.invoice_id = g.source_invoice_id
                                        AND li.commit_granted_cents IS NOT NULL
                                        AND li.tax_amount_cents > 0))
                    OR g.source_credit_note_id IS NOT NULL
                    OR g.source_invoice_reversal_id IS NOT NULL)
               AND (g.expires_at IS NULL OR g.expires_at >= now()
                    OR EXISTS (SELECT 1 FROM subscriptions s
                                WHERE s.tenant_id = g.tenant_id AND s.customer_id = g.customer_id
                                  AND s.status = 'active' AND s.next_billing_at <= g.expires_at)
                    OR EXISTS (SELECT 1 FROM invoices d
                                WHERE d.tenant_id = g.tenant_id AND d.customer_id = g.customer_id
                                  AND d.billing_reason = 'subscription_cycle'
                                  AND d.issued_at <= g.expires_at
                                  AND (d.status = 'draft' OR d.auto_charge_pending)))
             GROUP BY g.tenant_id, c.external_id, g.customer_id, g.currency) unspent_credit;

    -- 2. A top-up is unpaid while it is a draft, and has no number then.
    SELECT string_agg(format(E'\n  account %s: top-up %s, customer %s, %s cents %s',
                             i.tenant_id, i.id, c.external_id, i.total_amount_cents, i.currency),
                      '' ORDER BY i.tenant_id, c.external_id, i.id)
      INTO topups
      FROM invoices i
      JOIN customers c ON c.id = i.customer_id
      JOIN tenant_settings ts ON ts.tenant_id = i.tenant_id
      LEFT JOIN customer_billing_profiles bp ON bp.customer_id = i.customer_id
     WHERE i.livemode
       AND i.billing_reason = 'topup'
       AND i.status = 'draft'
       AND i.tax_amount_cents = 0
       AND (ts.tax_provider = 'stripe_tax' OR (ts.tax_provider = 'manual' AND ts.tax_rate > 0))
       AND COALESCE(bp.tax_status, 'standard') NOT IN ('exempt', 'reverse_charge');

    -- 3 and 4. A usage invoice is one a subscription's billing made
    -- (domain.PaidFromCreditOnlySQL).
    SELECT string_agg(format(E'\n  account %s: invoice %s (%s), customer %s, %s cents %s tax, %s',
                             i.tenant_id, i.invoice_number, i.id, c.external_id, i.tax_amount_cents, i.currency,
                             CASE WHEN i.status = 'finalized' THEN format('%s cents due', i.amount_due_cents)
                                  ELSE format('written off with %s cents of credit applied', i.credits_applied_cents) END),
                      '' ORDER BY i.tenant_id, i.invoice_number, i.id)
           FILTER (WHERE i.status IN ('finalized', 'uncollectible')),
           string_agg(format(E'\n  account %s: draft %s (%s), customer %s, tax %s', i.tenant_id, i.invoice_number, i.id, c.external_id,
                             CASE WHEN i.tax_status = 'pending' THEN 'pending'
                                  ELSE format('%s cents %s', i.tax_amount_cents, i.currency) END),
                      '' ORDER BY i.tenant_id, i.invoice_number, i.id)
           FILTER (WHERE i.status = 'draft')
      INTO taxed, drafts
      FROM invoices i
      JOIN customers c ON c.id = i.customer_id
      JOIN tenant_settings ts ON ts.tenant_id = i.tenant_id
     WHERE i.livemode
       AND COALESCE(i.billing_reason, '') NOT IN ('', 'manual', 'topup')
       AND (ts.tax_provider = 'stripe_tax' OR (ts.tax_provider = 'manual' AND ts.tax_rate > 0))
       AND ((i.status = 'finalized' AND i.tax_amount_cents > 0 AND i.amount_due_cents > 0)
         OR (i.status = 'uncollectible' AND i.tax_amount_cents > 0 AND i.credits_applied_cents > 0)
         OR (i.status = 'draft' AND (i.tax_status = 'pending' OR i.tax_amount_cents > 0)));

    IF credit IS NOT NULL OR topups IS NOT NULL OR taxed IS NOT NULL OR drafts IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00294 moves tax from usage invoices to credit purchases, and these accounts charge tax and hold:%',
            COALESCE(E'\nCredit with no tax that can still pay usage:' || credit, '') ||
            COALESCE(E'\nUnpaid top-ups with no tax:' || topups, '') ||
            COALESCE(E'\nUsage invoices with tax that credit can still pay:' || taxed, '') ||
            COALESCE(E'\nUsage drafts whose tax is pending or charged:' || drafts, '') ||
            E'\nRestore the backup you took before this upgrade and start v0.12.0. There, sell no credit and withdraw each unpaid top-up, retry the tax on or finalize each draft, void each written-off invoice, collect payment on each invoice with an amount due, then refund or deduct the credit each listed customer has left. Run the query in the upgrade notes, and upgrade again once it lists nothing.'
            USING HINT = 'This migration changed nothing; the ones before it are applied, and v0.12.0 does not run on this database. What to do: docs/upgrades.md#migration-00294-the-tax-moves-to-the-credit-purchase';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: the Up changes no row.
SELECT 1;
