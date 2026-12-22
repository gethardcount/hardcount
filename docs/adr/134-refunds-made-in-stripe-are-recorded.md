# ADR-134: Refunds made in Stripe are recorded as credit notes, or flagged

**Date:** 2026-10-30
**Status:** Accepted (amended 2026-12-07: the operator's create only links a refund, see the [amendment](#amendment-2026-12-07-the-operators-create-only-links-a-refund); amended 2026-12-17: the refund's row is read, not locked, see the [amendment](#amendment-2026-12-17-the-refunds-row-is-read-not-locked); amended 2026-12-22: one writer for the note, and a foreign refund is acknowledged at once, see the [amendment](#amendment-2026-12-22-one-writer-for-the-note); amended 2026-12-23: a refund is not compared with what the card has left, see the [amendment](#amendment-2026-12-23-the-card-cap-is-gone))

## Summary

A refund made outside Hardcount on a Hardcount payment (in the Stripe dashboard, or with Stripe's API called directly) is now recorded. When it is plainly a refund of the invoice's own payment and fits what the invoice has left, Hardcount records it as an issued credit note. The note's card refund is that refund, so Hardcount calls nothing at Stripe for it, and the note reverses its share of the tax. Every other such refund is recorded and flagged on the invoice, never documented. The operator records it with a credit note or dismisses it. One new table, `invoice_stripe_refunds`, holds every such refund. One new outbound event, `payment.refunded_in_stripe`, is sent once per refund. This amends [ADR-063](063-refund-status-webhook-reconciliation.md) ("Deferred: ingesting external refunds") and [ADR-049](049-payment-settlement-primitive.md) ("Deferred: inbound `charge.refunded`"), and corrects ADR-049's note on why a `charge.refunded` was skipped.

## Context

An operator who refunds a Hardcount payment in the Stripe dashboard left Hardcount unaware of it. The invoice page, the hosted invoice page, the invoice PDF and the customer page still said the invoice was paid in full with nothing refunded. The customer's card statement and Stripe receipt showed the refund. Stripe Tax still held the full sale. Hardcount uses the Stripe Tax API directly, and for that integration Stripe says "When you issue a Refund, you must create a reversal Tax Transaction" (docs.stripe.com/tax/payment-intent/custom). The credit-note refund cap still counted the money as refundable, so a later Hardcount refund was accepted and then refused by Stripe (`amount_too_large`). Nothing told the operator.

In Hardcount the tax reversal and the refund cap both belong to credit notes (ADR-038, ADR-063). A credit note is also what every document reads "refunded" from. So recording a refund means writing a credit note.

What peers do (read 2026-10-30; the full table and sources are in the design, `velox-ops/research/row12-dashboard-refunds-design-2026-10-30.md`):

- **Stripe Billing** learns of a dashboard refund, caps later credit notes by it, and with Stripe Invoicing "Stripe Tax adjusts your tax liability in proportion to the refunded amount". The invoice stays `paid`.
- **Chargebee:** "Chargebee does not automatically detect or sync such externally initiated refunds." The operator uses **Record Refund**, which makes a credit note.
- **Orb:** "it's best practice to create a refund credit note in Orb … to reflect that the cash refund already occurred outside Orb."
- **Lago** ignores a refund it did not make ("Refund was not initiated by lago").

The common practice is that the invoice stays paid and a credit note carries the refund. Hardcount goes one step past the peers that leave it to the operator: it writes the note itself, for the one case where the note's content is fully known.

## Decision

1. **Hardcount listens to `refund.created`,** with the refund events it already handled (`refund.updated`, `refund.failed`, `charge.refund.updated`). Each carries the whole Refund. `charge.refunded` is not used: it names no refund, only a running total.

2. **Hardcount's own refunds are told apart by their metadata.** Every refund Hardcount creates carries `hardcount_cn_id` (the ADR-063 amendment of 2026-08-04). Such a refund is never recorded as one made in Stripe. Its status goes to the credit note holding its id. Its webhook can arrive before that id is saved: then a young refund asks Stripe to deliver it again, and an old one is acknowledged, for Retry refund to adopt. The check reads the refund itself, not the database, so no race between a read and a write can turn a Hardcount refund into an external one.

3. **A refund without that metadata is recorded by one writer,** `creditnote.Service.RecordStripeRefund`, reached from the payment webhook handler through a consumer-defined interface (`payment.ExternalRefundRecorder`). It finds the invoice from the refund's row, else from the credit note that holds the refund id, else by the refund's PaymentIntent (the dispute lookup). It locks the invoice row, then the credit-note lock, then the refund's row, and decides under them. A credit note that already holds the refund id gets the status, monotonically, as from any refund webhook.

4. **A refund is recorded only once it succeeded.** One first seen pending or requiring action gets an `awaiting` row and nothing else: no note, no notice, no event. The first later event that says how it ended decides it. Failed or canceled (an operator can cancel a card refund in the dashboard for a short time), it becomes `not_refunded` with no document. Succeeded, it is decided by the rules below, and the 24-hour rule still counts from the refund's creation to Hardcount's first sighting.

   **A refund becomes a credit note only when all of these hold:**
   - it succeeded;
   - its PaymentIntent is the invoice's own payment;
   - the invoice is paid, with payment status succeeded;
   - the currency matches;
   - the invoice bought no prepaid credit (ordinary credit notes are refused there, ADR-078 D4);
   - Hardcount first saw it within 24 hours of its creation;
   - no credit note on the invoice has a card refund that failed: the refund may replace it, and only the operator can say (`credit_note_refund_failed`);
   - it fits both caps: what the card payment has left to refund after the refunds of notes not voided that did not fail, and what the invoice has left to credit.

5. **The recorded note** is issued in the transaction that creates it, with no draft ever visible, like commit relief. It has one gross line, "Refund made in Stripe (re_…)", with the proportional tax and last-note true-up every note has. All of it goes to the card refund. `stripe_refund_id` names the refund, `refund_status` is mapped from Stripe's, and `recorded_from_stripe` is true. The reason is "Refunded in Stripe", with Stripe's reason when given. After the commit the shared external legs run: the refund leg skips because the note holds a refund id, and the tax reversal runs, recovered by its sweep if it fails.

6. **Every other refund is recorded and flagged, never documented.** The row's outcome says what happened:

   | Outcome | When | What the operator sees |
   |---|---|---|
   | `other_payment` | A refund of a payment that did not pay the invoice: a second charge, or money on a voided invoice | A timeline row. No credit note: that money was never on the invoice |
   | `needs_review` | A refund of the invoice's own payment that failed a check (the review reason says which) | The `refunded_in_stripe` notice, until recorded with a credit note or dismissed |
   | `not_refunded` | Failed or canceled before it succeeded | A timeline row. No money moved |
   | `awaiting` | Seen so far only in flight | A timeline row. Decided by a later event |

   A young refund of a payment on an invoice not paid yet asks Stripe to deliver it again, because the payment's own record may be on its way. An old one is flagged `invoice_not_paid`. A refund of a payment no invoice holds is acknowledged only when Stripe says that PaymentIntent is not Hardcount's: one carrying `hardcount_invoice_id` keeps failing the delivery, so Stripe sends it again for up to three days, and each try logs a warning.

7. **A refund larger than what is left to credit is flagged only.** Example: $100 paid by card, a $50 note to the credit balance, then $100 refunded in Stripe. Hardcount never writes a partial note, and never takes the credit back by itself: that would be a new money rule. The operator decides and dismisses it.

8. **One table, `invoice_stripe_refunds`** (migration 00222), one row per refund, owned by the credit-note domain. It keeps the newest snapshot by Stripe's event time. Its unique `(tenant_id, stripe_refund_id)` index is the backstop for two deliveries at once; the invoice row lock is what serializes them. It forces row-level security by tenant and mode, and cascades with its invoice for test-clock teardown, which deletes it before the clock's credit notes. *Amended 2026-12-17: test clocks and their teardown were removed in v0.11.0, and no code deletes an invoice now, so the cascade does not run.*

9. **One event, `payment.refunded_in_stripe`,** queued in the transaction that decides the refund's outcome, with the invoice and the refund. A later change to the refund sends nothing more. A recorded note's refund status follows it as for any refund, and a later failure follows the existing refund-failure path (the refunds needing attention list).

10. **The operator's three actions.**
    - **Record:** `POST /v1/credit-notes` takes an optional `stripe_refund_id`, and Hardcount reads the refund from Stripe before the create. The refund must be of this invoice's payment, not made by Hardcount, and succeeded. The note sends exactly its amount to the card and nothing to the credit balance. It is created and issued in one transaction, with the flagged row marked recorded in the same one, so a failed issue leaves no hidden draft holding the refund and the notice stays. No Stripe call.
    - **Attach:** `POST /v1/credit-notes/{id}/attach-stripe-refund` makes a refund made in Stripe the card refund of an issued note whose Hardcount refund failed, when the operator refunded by hand what that note was for. Same checks, and the amounts must match. The note holds the refund, the row is marked recorded, and nothing else happens: no new note, no second tax reversal. Hardcount never matches a refund to a note by amount on its own.
    - **Dismiss:** `POST /v1/invoices/{id}/stripe-refunds/{stripe_refund_id}/dismiss` records "handled outside Hardcount" with the operator's note and an audit row.

    A refund made in Stripe is never recorded by hand with an ordinary credit note: one with a card refund would refund the customer again, and one without would leave the refund unlinked.

11. **No path refunds a customer twice.** Retry refund on a note is refused while its invoice has a refund made in Stripe that is not settled (flagged, or still in flight), with code `stripe_refund_unresolved`: that refund may be the operator's own redo of this one. The operator records, attaches or dismisses it first.

12. **Nothing else moves.** The invoice keeps its status and payment status. Dunning is never started or ended, the credit ledger is never written, and Hardcount sends the customer no email (Stripe sends its own refund receipt when the operator turned that on).

## Consequences

- The invoice page, the hosted invoice page, the invoice PDF, the customer page and the credit-note totals show a refund made in Stripe, because each reads credit notes.
- Stripe Tax is reversed for a recorded refund without anyone acting.
- A Hardcount refund after a recorded one is refused up front by the existing cap.
- An issued credit note cannot be voided, so a wrong recorded note cannot be taken back. That is why only a refund that passes every check is recorded.
- Existing Stripe webhook endpoints lack `refund.created`. Without it many card refunds are still seen through their later `refund.updated`, but then more than 24 hours late, so they are flagged rather than recorded. The release notes tell operators to add the event.
- Retry refund on a recorded note whose refund later failed (a card refund can fail days later) reads the refund, sees it failed, and makes a new Hardcount refund. That is right when the operator asks for it, and it is refused while another refund made in Stripe on the invoice is unsettled.
- A payment-anomaly notice and a flagged refund made in Stripe on one invoice show as one notice: the anomaly's, which names the refund first.

## Rejected

- **Flag every refund and let the operator record it** (the Stripe dashboard's own flow). The documents and Stripe Tax would stay wrong until someone acts, and a forgotten flag costs real tax money.
- **A freestanding refunds model.** ADR-063 keeps a refund a leg of its credit note. The new table is an inbound log of facts from Stripe, like `invoice_disputes`, not a second refund model.
- **A `refunded` invoice payment status.** No peer has one, and credit notes already carry the fact.
- **Recording it as money returned outside Hardcount.** False: the money went back to the card through Stripe, and the card refund cap would stay wrong.
- **A partial note for the part that fits.** A document for an amount nobody refunded is wrong the other way.

## Deferred (named triggers)

- **A refund poll** for webhooks that never arrive. Trigger: an observed missed refund (ADR-063's trigger).
- **Linking a refund into commit relief.** Trigger: a tenant with prepaid credit refunds one in Stripe.
- **Clearing the anomaly notice when the extra payment is refunded in full.** Trigger: operators ask.

## Related

- [ADR-063](063-refund-status-webhook-reconciliation.md): refund status from webhooks; this ADR adds refunds Hardcount did not make.
- [ADR-049](049-payment-settlement-primitive.md): the disputes amendment is the precedent (`invoice_disputes`, one writer, any delivery order). *Amended 2026-12-17: `invoice_disputes` has two writers since 2026-12-16, as ADR-049 now says.*
- [A refund made in Stripe](../ops/runbook/refund-made-in-stripe.md) and [Card disputes](../ops/runbook/card-disputes.md) for operators.

## Amendment 2026-11-25

A refund made in Stripe on a top-up is recorded like any other: the check
"the invoice bought no prepaid credit" of decision 4 is gone, and the note
also takes back the unused credit the refund paid for
([ADR-080](080-paid-commit-cn-relief.md), amendment of 2026-11-25 (2)). Its
deferred "linking a refund into commit relief" is done that way. The review
reason `prepaid_commit` is replaced by `credit_note_not_written`. The card cap
of decision 4 is the one card-refundable figure, which also counts refunds
made in Stripe that no note holds. A lost dispute does not change it: a
refund made in Stripe before the loss moved its money already and is still
recorded; only the paths that send a refund refuse after a loss.

Decision 12 changes for a top-up: its note takes back credit, so the credit
ledger is written, in the note's transaction (an adjustment entry naming the
note, and `credit.commit_retired`). On every other invoice decision 12
holds: the credit ledger is never written.

## Amendment 2026-12-07: the operator's create only links a refund

Migration 00281 ends the hand-made credit note. `POST /v1/credit-notes` makes
two kinds of note: a top-up's relief (`commit_relief`) and the link to a
refund made in Stripe (`stripe_refund_id`), which this ADR added. A linked
note is issued in the transaction that makes it, with `auto_issue` true;
its card part is the Stripe refund, and the rest of its total may go out of
band. A body with neither answers `422`, naming what to do instead: grant
credit, void and remake an unpaid invoice, or refund in Stripe. A linked
create that loses a deadlock answers `500`.

## Amendment 2026-12-16: a top-up's note takes back only unused credit

The amendment of 2026-11-25 says a top-up's note "takes back the unused credit
the refund paid for". What it takes back is the smaller of two amounts: the
credit the refund's amount buys at the price paid, and what is left unused of
the top-up's credit at the note's instant. A note that returns all that the
payment's documents still allow takes all the unused credit, so none outlives
a payment returned in full. Once the customer has spent that credit, the note
takes back none: it records the refund, and no credit ledger entry is written.
The behaviour is unchanged; only this sentence is.

## Amendment 2026-12-17: the refund's row is read, not locked

The writer of decision 3 no longer locks the refund's row `FOR UPDATE`, and
neither do the operator's link at create, attach and dismiss. Every write to
`invoice_stripe_refunds` but dismiss runs after the refund's invoice row is
locked `FOR NO KEY UPDATE`, on the same transaction, and every value it
compares or sets from the refund's row comes from a read made after that
lock (the rule at the top of `internal/creditnote/service_stripe_refund.go`).
The lookup before the lock only finds the invoice. These writers still take
the credit-note lock next, as every writer of the invoice's notes does; the
double-refund guard reads refund rows under it.

Dismiss takes no invoice lock. It writes only the operator's decision on a
flagged refund, as one conditional update from `needs_review`, and no other
writer's decision tells `needs_review` from `dismissed`. Its update changes
no key column, so it never waits for an invoice row. One answer changes: a
dismiss sent while the writer is deciding an `awaiting` row answers `409` at
once, where before it waited for the decision and answered `200`. A dismiss
sent a moment earlier gets the same `409`, a retry succeeds, and the
dashboard offers dismiss only on a flagged refund.

The decision keeps its `outcome = 'awaiting'` condition. Without it, a second
decision of one refund would issue a second note for it, and no unique index
on `credit_notes` stops that.

## Amendment 2026-12-22: one writer for the note

The operator's create (decision 10, "Record") and Hardcount's own recording
write the same credit note, by the same function
(`creditnote.recordRefundCreditNoteTx`). `POST /v1/credit-notes` takes
`invoice_id`, `stripe_refund_id` and an optional `reason`. The note is for the
refund's whole amount, read from Stripe, in one line; `lines`,
`refund_amount_cents` and `out_of_band_amount_cents` are unknown fields. This
replaces the sentence of the 2026-12-07 amendment that lets the rest of a
linked note's total go out of band: money returned another way is no part of a
refund made in Stripe.

What still differs is what Hardcount does when the refund does not fit. Its
own recording flags the refund; the operator's create answers `422` with
`param` `stripe_refund_id`, and says what is left. The audit rows tell the two
apart: `origin` is `stripe_refund` for Hardcount's own recording and
`stripe_refund_linked` for the operator's.

A refund of a payment no invoice holds is now looked up at Stripe at once
(decision 6). Before, one under 15 minutes old was sent back for redelivery
without asking, so every refund of a charge made outside Hardcount failed its
first delivery. The PaymentIntent already says whose payment it is, whatever
the refund's age. A refund of the invoice's own payment before the invoice is
marked paid still waits those 15 minutes.

A refund with no PaymentIntent and no `hardcount_cn_id` is acknowledged at once
too, when no credit note holds its id. Hardcount charges only through
PaymentIntents, so it is not a refund of a Hardcount payment.

## Amendment 2026-12-23: the card cap is gone

A refund made in Stripe is checked against one amount: what the invoice's
credit notes, and the other refunds made in Stripe that no note holds, leave to
credit. The card cap of decision 4 is gone, with its review reason
`exceeds_card_refundable`. Migration 00321 turns that reason into
`exceeds_creditable`.

On an invoice today's releases create, the card cap could not refuse anything
the other cap allowed. One payment by card pays the whole total, and a note's
card refund is within the note's total, so the card always has at least as much
left.

An invoice that a release before v0.13.0 paid partly with credit and the rest by
card is the exception. On it, a refund made in Stripe can fit the invoice and
still be more than Hardcount's records leave on the card. Hardcount no longer
flags that refund. It writes a credit note for it in two cases:

- **Stripe took more than Hardcount booked.** The customer paid on a hosted
  page opened before credit lowered the amount due. Example: a total of 100, 40
  of it paid with credit, 60 booked and 100 captured. A refund of 100 gets a
  credit note of 100, which reverses all the tax.
- **The refund replaces a credit note's own card refund that is not settled**
  (`unknown`, `none` or `pending`). It gets a second credit note. **Retry
  refund** on the first note can still send that note's refund, if the card has
  room.

Hardcount has no guard for these, since no invoice made from v0.13.0 on can
reach them. [Upgrade notes](../upgrades.md#refunds-on-invoices-paid-partly-with-credit)
say what to check.
