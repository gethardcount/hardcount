# A credit note's tax reversal keeps failing

Back to the [runbook index](index.md).

## Symptom

- `min_over_time(hardcount_creditnote_pending_tax_reversals[24h])` is above
  zero ([Health checks, alerts and logs](monitoring.md)).
- On the invoice page, under a credit note: "Tax $4.07, not yet recorded in
  Stripe Tax. The last try failed: …". In the API the note has
  `tax_reversal_pending: true` and a `tax_reversal_error`.

## Why

A credit note on an invoice taxed by Stripe Tax gives back its tax at Stripe
with a reversal
([A refund's tax at Stripe Tax](../tax-calculation.md#a-refunds-tax-at-stripe-tax)).
When a try fails, the note keeps Stripe's message. Hardcount tries again
after a wait: an eighth of the time since the note was last written, at
least 1 hour and at most 12 hours. Most failures clear on their own. The
ones in the table below do not.

## Check

The notes still owed, oldest first (in `psql`, see
[Before you start](index.md#before-you-start)):

```sql
SET app.bypass_rls = 'on';
SELECT cn.tenant_id, cn.id, cn.livemode, cn.issued_at, cn.tax_reversal_error,
       cn.tax_reversal_next_try_at, cn.tax_lines IS NOT NULL AS line_by_line,
       i.id AS invoice_id, i.tax_transaction_id AS invoice_transaction
FROM credit_notes cn
JOIN invoices i ON i.id = cn.invoice_id AND i.tenant_id = cn.tenant_id
WHERE cn.tax_reversal_pending AND cn.status = 'issued'
  AND COALESCE(i.tax_transaction_id, '') <> ''
ORDER BY cn.issued_at LIMIT 20;
```

## Fix

Find the note's `tax_reversal_error` in this table:

| The message | What to do |
|---|---|
| A timeout, a `5xx` or Stripe's rate limit | Nothing. A later try goes through, within about a day: for 24 hours Stripe can answer a retry with its first answer. |
| An invalid or expired API key, or `no Stripe credentials connected` | Connect Stripe again in **Settings → Payments**, in the note's mode. The reversal goes to Stripe Tax even after the account moved to another tax provider. |
| `… is greater than the remaining unrefunded amount …` | Stripe has less left on a line than the note gives back. Make the reversal by hand (below). |
| `… 30 partial reversals of transaction …` | Stripe takes no more partial reversals of that sale. Handle as SEV-2 ([Escalation](escalation.md)). |
| Anything else | Handle as SEV-2. |

Stripe has less left than the note when an earlier note on the invoice was
reversed flat by a copy of v0.13.0 or earlier, still running while the new
one started ([upgrade notes](../../upgrades.md#migration-00306-a-refunds-tax-goes-to-stripe-tax-line-by-line)).
Stripe split that refund itself, so its figures can be a cent off
Hardcount's on a line.

### Make the reversal by hand

You need the secret key of the Stripe account connected in the note's mode,
as `$STRIPE_SECRET_KEY`. The reversal carries the note's ID as its
reference, so Stripe makes it once. These steps write no audit log entry:
keep your own record ([Manual fixes](manual-interventions.md)).

1. **Read what Stripe has left on each line** of the invoice's transaction:
   each line's `amount` and `amount_tax`, less what earlier reversals gave
   back on it. The invoice's lines:

   ```bash
   curl -sS -G https://api.stripe.com/v1/tax/transactions/<invoice_transaction>/line_items \
     -u "$STRIPE_SECRET_KEY:" -d limit=100 | jq '{has_more, lines: [.data[] | {id, reference, amount, amount_tax, tax_behavior}]}'
   ```

   When `has_more` is true, run it again with
   `-d starting_after=<the last line's id>` for the next lines. The same
   goes for the reversals' lines below.

   The earlier reversals are the invoice's other notes' `tax_transaction_id`:

   ```sql
   SET app.bypass_rls = 'on';
   SELECT credit_note_number, tax_transaction_id FROM credit_notes
   WHERE invoice_id = '<invoice_id>' AND COALESCE(tax_transaction_id, '') <> '';
   ```

   For each one, its lines name the invoice line they give back on, with
   negative amounts:

   ```bash
   curl -sS -G https://api.stripe.com/v1/tax/transactions/<reversal>/line_items \
     -u "$STRIPE_SECRET_KEY:" -d limit=100 | jq '.data[] | {line: .reversal.original_line_item, amount, amount_tax}'
   ```

2. **The note that returns the rest of the invoice** (its total is all that
   was left to credit): send one flat reversal of exactly what is left. On a
   tax-exclusive line that is its `amount` plus its `amount_tax`; on a
   tax-inclusive line, its `amount`. A flat reversal of exactly what is left
   closes every line at Stripe, whatever came before (seen in Stripe test
   mode). Stripe splits it itself, so its figures can differ from the
   note's split by a few cents on a line, and the note's
   `tax_reversal_mode` still reads `lines`.

   ```bash
   curl -sS https://api.stripe.com/v1/tax/transactions/create_reversal -u "$STRIPE_SECRET_KEY:" \
     -d mode=partial -d original_transaction=<invoice_transaction> \
     -d reference=<credit note id> -d flat_amount=-<cents left, all lines>
   ```

3. **Any other note that went line by line** (`line_by_line` is true): send
   its split, line by line. Where the split asks more on a line than Stripe
   has left, send what is left on that line. The note then shows more tax
   than Stripe records for it, by what you left out. The split:

   ```sql
   SET app.bypass_rls = 'on';
   SELECT l->>'line_id' AS line, l->>'line_ref' AS ref,
          (l->>'amount_cents')::bigint AS amount, (l->>'tax_cents')::bigint AS tax
   FROM credit_notes, jsonb_array_elements(tax_lines) l WHERE id = '<credit note id>';
   ```

   One group of four fields for each line, numbered from 0, amounts
   negative:

   ```bash
   curl -sS https://api.stripe.com/v1/tax/transactions/create_reversal -u "$STRIPE_SECRET_KEY:" \
     -d mode=partial -d original_transaction=<invoice_transaction> -d reference=<credit note id> \
     -d "line_items[0][original_line_item]=<line>" -d "line_items[0][reference]=<ref>" \
     -d "line_items[0][amount]=-<amount>" -d "line_items[0][amount_tax]=-<tax>"
   ```

4. **Store the reversal on the note.** Stripe answers with its `id`
   (`tax_…`):

   ```sql
   SET app.bypass_rls = 'on';
   UPDATE credit_notes SET tax_transaction_id = '<reversal id>', tax_reversal_pending = false,
          tax_reversal_error = NULL, tax_reversal_next_try_at = NULL, updated_at = now()
   WHERE id = '<credit note id>' AND tax_reversal_pending AND COALESCE(tax_transaction_id, '') = '';
   ```

   `UPDATE 0` means the note already holds a reversal, or the ID is wrong:
   run the query in **Check** again.

## Verify

The query in **Check** no longer lists the note, and its line on the invoice
page reads "recorded in Stripe Tax". The gauge returns to zero once no note
is owed.
