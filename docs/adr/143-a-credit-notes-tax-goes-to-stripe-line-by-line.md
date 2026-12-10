# ADR-143: A credit note's tax goes to Stripe Tax line by line

**Date:** 2026-12-10
**Status:** Accepted. Amended 2026-12-11: a failed reversal waits for its next try ([amendment](#amendment-2026-12-11-a-failed-reversal-waits-for-its-next-try)).

## Summary

When Hardcount records an invoice's tax at Stripe Tax, it keeps the lines
Stripe recorded. A credit note on that invoice splits its tax over those
lines when it is built, stores the split, and sends it as its reversal, so
Stripe records the note's own tax. A note whose invoice has no stored lines,
or has an earlier note without a split, is reversed as a flat amount as
before. Stripe then splits it itself, and its figure can differ by a few
cents. The mode is not stored: it is derived from what is.

## Context

A credit note's tax was the invoice's tax rate of the note's total, rounded
down, and the note that returned the rest took what was left. Its reversal
sent only the note's total (`flat_amount`). Stripe split that total over the
transaction's lines itself: shares by running total over what is left on
each line, then each line's tax rounded to nearest. Measured on a Stripe test
account, the two figures differed by up to a few cents a note on invoices of
several lines, and by a cent on later notes of a one-line invoice. So the
note, its PDF and the operator's books said one tax, and Stripe's tax report
another.

Measured on the test account too:

- A reversal can name each original line with `amount` and `amount_tax`
  (`line_items`). Stripe checks each line against what is left on it and
  checks nothing about proportion.
- Stripe refuses a line of 0 with tax 0, a line past what is left, a
  request with both `flat_amount` and lines, and the 31st partial reversal
  of one transaction.
- `amount` is the line's net when the line is tax-exclusive and its gross
  when it is tax-inclusive.

## Decision

- **The commit keeps Stripe's lines.** `tax.Provider.Commit` returns the
  transaction's id and its lines (`tax.CommitResult`), read after the commit
  with `GET /v1/tax/transactions/{id}/line_items`, every page. The engine
  stores them with the id in one write, in `invoices.tax_transaction_lines`
  (migration 00306). If the read fails, the id is stored without lines.
- **A note's split is fixed when it is built,** under the invoice's
  credit-note lock, in `creditnote.splitNote`. The invoice's tax record is
  read again on that transaction. The split is stored in
  `credit_notes.tax_lines` by the note's insert.
- **The split.** Work on what is left of each line after the earlier notes'
  stored splits. The note that returns the rest takes exactly what is left.
  Any other note shares its total over the lines in proportion to what is
  left of each, by largest remainder. Each line's exact tax is
  x × (tax left) / (gross left). The note's tax is the floor of their sum,
  and each line gets the floor of its own plus one cent on the lines with
  the largest remainders. Ties go to the earlier line, lines that get
  nothing are not sent, and the arithmetic is exact (`math/big`).
- **Line by line only when it is safe.** The invoice was reported to Stripe
  Tax, its stored lines add up to its total and its tax, and every earlier
  note that reverses tax has a split. A lost dispute's note reverses no tax,
  so it needs none. Otherwise the note keeps the earlier split
  (`splitNoteTax`), and its reversal is the earlier request, field for field.
- **The reversal sends the stored split.** The first try and the sweep build
  one request (`creditnote.reversalFor`) under the same key,
  `hardcount_tax_rev_<note id>`.
- **The mode is derived** (`domain.CreditNote.TaxReversalMode`): `lines`
  when the note has a split, `flat` when it owes or made a reversal without
  one, `none` otherwise. The API sends it as `tax_reversal_mode`. The split
  itself is not in the API.
- **What the documents say.** The dashboard's line under a note says its tax
  and whether Stripe Tax has recorded it. For a flat refund it says once
  that Stripe works out its own split. The invoice PDF prints "Tax" and the
  amount, and nothing about a tax provider.

## Why this design

The figure Stripe records should be the one the note shows. Only Hardcount
can make them agree, by saying the split, because Stripe's flat split
follows rules Hardcount does not control.

The split is stored, not worked out again at each try. Note k's split
depends on notes 1 to k−1, and Stripe refuses the same idempotency key with
other parameters. Worked out again by a later version, even a fixed one, a
pending note's request could change and be refused.

The split is proportional to what is left on each line, as Stripe's own flat
split is. Stripe's warning about refunds that are not proportional does not
apply to it.

## Alternatives considered

- **A. Model Stripe's flat split in Hardcount** and give the note the figure
  Stripe would record. Rejected: it copies rounding rules Stripe does not
  document, so a change on Stripe's side would make the figures differ
  again without notice.
- **B. Read Stripe's lines when the note is built.** Rejected: it puts a call
  to Stripe in front of every note, including those recorded from a webhook,
  for the set of invoices committed before this change, which ends.
- **C. A stored mode column.** Rejected: a note an older version wrote has
  no split and is flat, which a column set by the new version would get
  wrong. Deriving the mode from the split covers it.
- **D. A one-time job reading Stripe's lines for older invoices.** Not done:
  those invoices keep the earlier figures, which differ by a cent or a few,
  and the upgrade notes say so.

## Consequences

### Positive

- A note in line mode, its PDF and Stripe's report show the same tax.
- The first note on a one-line invoice, the common refund of a top-up, has
  the same tax as before.

### Risks / open items

- **Figures move.** Later partial notes on a one-line invoice can carry a
  few cents more than before, which the earlier rule handed back only on the
  last note. On invoices of several lines a note can differ by −1 to +3
  cents from before. The note that returns the rest still takes what is
  left, so an invoice's notes give back exactly its tax. The loss notice's
  "tax not reversed" figure moves with them.
- **Invoices committed before the upgrade stay flat for good,** as do
  invoices with an earlier flat note. The upgrade notes and each note's line
  on the invoice page say so.
- **A failed reversal behaves as before.** It stays pending and the sweep
  tries it again. Recording the failure, spacing the retries and taking over
  a reversal whose answer was lost are a separate change.
- **The 31st partial reversal** of one transaction is refused by Stripe in
  both modes, as before.

## References

- [ADR-038](038-credit-note-three-channel-allocation.md): what a credit note records.
- [ADR-080](080-paid-commit-cn-relief.md): its amendment of 2026-12-09, no rest after a lost dispute.
- Migration 00306.
- [Stripe API: create a reversal](https://docs.stripe.com/api/tax/transactions/create_reversal)

## Amendment 2026-12-11: a failed reversal waits for its next try

The risk item "A failed reversal behaves as before" is done (migration
00307).

- **A failed try is recorded.** The note keeps Stripe's message
  (`tax_reversal_error`) and its next try, at the invoice sweep's spacing
  (`tax.NextTry`). The write only lands while the note is pending and has
  no reversal, so it never undoes a reversal stored meanwhile, and it does
  not move `updated_at`, which other rules read as the note's age.
- **The sweep lists due notes only,** never-tried notes first. Notes that
  keep failing no longer fill its fixed batch.
- **A refused reference names the reversal to take up.** Stripe refuses a
  second transaction with a used reference and names the one that holds
  it (seen in Stripe test mode). Hardcount reads that transaction and
  stores it if it is a reversal of the same invoice transaction under
  that reference. This covers a reversal whose answer was lost, retried
  after Stripe dropped the idempotency key.
- **What an operator does** when a reversal keeps failing:
  [the runbook](../ops/runbook/credit-note-tax-reversal-failing.md).
