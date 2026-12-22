# A refund made in Stripe

A refund made in Stripe is one made outside Hardcount: in the Stripe dashboard,
or with Stripe's API called directly. This page is for checking what Hardcount
did with one, and for finishing the ones it left to you. Back to the
[runbook index](index.md).

## Symptom

One of these:

- An invoice shows the notice "A refund of … was made in Stripe and not
  recorded here". On a paid top-up the notice is critical whatever its
  reason, and the home page counts the invoice in "N top-ups have a refund or
  lost dispute not recorded yet": no credit note has taken back the credit
  the refund paid for.
- Your system receives the webhook event `payment.refunded_in_stripe`.
- You refunded a payment in the Stripe dashboard and want to know what
  Hardcount recorded.

## Why

- **A credit note is how Hardcount knows money went back.** A credit note is a
  document that records money given back on a paid invoice. The invoice page, the customer's invoice page,
  the PDF, the refund limit and the Stripe Tax reversal all read credit notes.
- **Hardcount writes the credit note itself when the refund is plain,** once
  Stripe says it succeeded (a pending refund waits). The refund becomes an
  issued credit note when all of these are true:
  - it refunds the payment that paid the invoice, and the invoice is paid;
  - it is in the invoice's currency;
  - it fits what the invoice has left;
  - Hardcount hears of it within a day.

  The note's card refund is that refund, so
  Hardcount calls nothing at Stripe for it, and it reverses its share of the
  tax ([how](../tax-calculation.md#a-refunds-tax-at-stripe-tax)). The note carries `recorded_from_stripe: true` and names the refund in
  `stripe_refund_id`; its row on the invoice's Activity list reads "Refunded
  in Stripe".
- **On a top-up, the note also takes back credit:** the unused credit the
  refund's amount paid for, at the price paid (`credit_taken_back_cents`).
  Each refund stands alone, at its own amount; two partial refunds take what
  one of their sum would. A refund for credit already used takes none, and its
  note is still written. A note that, with the earlier ones, returns the whole
  payment takes all the unused credit.
- **Anything else is flagged, never documented.** Hardcount does not guess:
  an issued credit note cannot be undone. A refund of another payment (a
  second charge), or one that failed, shows on the invoice's Activity list
  only. A refund of the invoice's own payment that does not fit shows the
  notice, with the reason.
- **Hardcount hears of refunds only if Stripe sends them.** The Stripe webhook
  endpoint needs `refund.created`, with the other refund events. The
  Hardcount settings page lists them under the webhook address. An endpoint
  set up before v0.9.2 lacks `refund.created`: in Stripe open
  **Developers → Webhooks**, open the endpoint, and add it. Without it,
  Hardcount sees most card refunds only through their later `refund.updated`,
  more than a day after they were made, and flags them instead of recording
  them. If none of a refund's events reached Hardcount, it shows nothing.
  Send its `refund.created` again from Stripe within 15 days of the event:
  **Resend** on the event in the Stripe dashboard, or `stripe events resend
  <event id> --webhook-endpoint=<endpoint id>`
  ([Stripe: manual retries](https://docs.stripe.com/webhooks#manual-retries)).
  Hardcount then handles it as any refund made in Stripe, and flags it
  `seen_late` if it was made more than a day before.
- **Hardcount sends the customer nothing.** Stripe emails a refund receipt
  if you turned on **Email customers for refunds** in Stripe. You can send
  the credit note yourself with **Send**.

## Check

List the refunds made in Stripe on the invoice:

```bash
curl -s "$API/v1/invoices/$INVOICE_ID/stripe-refunds" -H "Authorization: Bearer $KEY"
```

**You see:** one entry per refund, with `stripe_refund_id`, `amount_cents`,
`status` (Stripe's) and `outcome`:

| `outcome` | Meaning | To do |
|---|---|---|
| `awaiting` | Stripe has not said yet whether it went through | Nothing: Hardcount decides it on Stripe's next event |
| `credit_note` | Recorded as the credit note `credit_note_id` | Nothing |
| `other_payment` | A refund of a payment that did not pay this invoice | Nothing: that money was never on the invoice |
| `not_refunded` | It failed or was canceled before it succeeded | Nothing: no money moved |
| `needs_review` | Not recorded; `review_reason` says why | See Fix |
| `dismissed` | You marked it handled outside Hardcount | Nothing |

## Fix

**In the dashboard,** open the invoice. The "Refunded in Stripe" notice has
a button for each step below that applies to the refund, and each asks
before it acts:

- **Record as credit note** (step 1). Offered on a paid invoice when the
  reason is `seen_late`, `invoice_not_paid`, `credit_note_refund_failed` or
  `credit_note_not_written`.
- **Dismiss** (step 2), with a note saying how you handled it. Always
  offered.
- **Attach to** the credit note whose refund failed (step 3). Offered for
  `credit_note_refund_failed` when that note's refund amount is the
  refund's.

With several refunds flagged on one invoice, each gets its own row of
buttons. On an invoice whose payment Hardcount also flagged, the notice is
titled "Payment needs review" and carries the same buttons after its own.

A note recorded either way shows the tag "Recorded from Stripe". Under the
invoice the refund's id is shown with it; on the Credit notes page the id is
in the tag's tooltip.

The same steps through the API follow. Act on a `needs_review` refund by its
`review_reason`:

| `review_reason` | Do this |
|---|---|
| `credit_note_refund_failed` | A credit note on the invoice has a card refund that failed. If this refund replaces all of that refund, attach it to that note (step 3). If it replaces part of it, dismiss it (step 2), pay the customer the rest outside Stripe, then mark that note's refund as returned another way (`POST /v1/credit-notes/{id}/mark-returned-another-way`). Do not record it: the record is usually refused, since that note still counts in what the invoice has left, and if it went through, **Retry refund** on that note would pay that part again. If it is a separate refund, record it (step 1). **Retry refund** on that note is refused until one of these is done, so the customer is not refunded twice. |
| `seen_late` | If no credit note on the invoice records it yet, record it (step 1). If you already recorded it by hand, dismiss it (step 2). |
| `invoice_not_paid` | Check the invoice's payments in Stripe. Once the invoice is paid, record it (step 1); otherwise dismiss it. |
| `exceeds_card_refundable` | The refund is more than the card payment had left after the card refunds of the invoice's credit notes and the refunds made in Stripe that no credit note holds. Check the payment in Stripe, record the difference in your own books, and dismiss it. |
| `exceeds_creditable` | The refund is more than the invoice had left to credit after its credit notes and the other refunds made in Stripe that no credit note holds, dismissed ones and ones still in flight included. An earlier credit note already gave part of the invoice back another way: money returned outside Stripe or, before migration 00281, account credit. If an earlier refund made in Stripe has failed since this one was flagged, record this one (step 1). Otherwise, if what that note gave back was not meant as well, take it back from the customer, for account credit with `POST /v1/credits/adjust`. Then dismiss it. |
| `credit_note_not_written` | Hardcount has not written this refund's credit note yet; record it as a credit note (step 1). On a top-up it takes back what is left unused of the credit the refund paid for; no credit note has done so yet, so the notice is critical. It happens when Hardcount could not read the customer's usage not invoiced yet as the refund arrived (the log line `refund made in Stripe on a top-up recorded without its credit note`). A refund of a top-up is otherwise recorded by Hardcount itself. |
| `currency_mismatch` | Record it in your own books and dismiss it. |

1. **Record it with a credit note that names the refund.** Send the invoice
   and the refund's id:

   ```http
   POST /v1/credit-notes
   {
     "invoice_id": "inv_…",
     "stripe_refund_id": "re_…"
   }
   ```

   **You see:** `201` with the issued note, `recorded_from_stripe: true` and
   `refund_status` from Stripe. It is the note Hardcount's own recording
   writes: its amount is the refund's, read from Stripe, and its reason is
   `Refunded in Stripe`, with Stripe's reason, unless you send a `reason`.
   The refund must be of this invoice's payment, not made by Hardcount, and
   succeeded, and it must fit what the invoice and its card payment have
   left. Nothing goes to the credit balance on this note. On a top-up the
   note takes back the unused credit the refund paid for
   (`credit_taken_back_cents`), as Hardcount's own recording does. A refund
   made before the customer's bank won a dispute on the payment is
   recorded the same way: it moved its money before the dispute.

   On a top-up, a `503` `unbilled_usage_unavailable` means Hardcount could
   not read the customer's usage not invoiced yet, which the note counts as
   credit already used, and wrote nothing: send the same request again. The
   cause is in the server log, on the line `request refused as
   unavailable; the client may send it again` with `resource`
   `credit_note`.
2. **Or dismiss it,** with how you handled it:

   ```bash
   curl -s -X POST "$API/v1/invoices/$INVOICE_ID/stripe-refunds/$STRIPE_REFUND_ID/dismiss" \
     -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
     -d '{"note": "Recorded in our books on 2026-10-30"}'
   ```

   **You see:** `200` with `outcome: dismissed`. The note is kept on the
   refund and in the audit log.
3. **Or attach it to the credit note whose refund failed,** when you refunded
   in Stripe what that note's refund was for. The amounts must match:

   ```bash
   curl -s -X POST "$API/v1/credit-notes/$CREDIT_NOTE_ID/attach-stripe-refund" \
     -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
     -d '{"stripe_refund_id": "re_…"}'
   ```

   **You see:** `200` with the note, its `stripe_refund_id` the refund and
   `refund_status` `succeeded`. No new note, and no second tax reversal.

The API records a refund made in Stripe only as a credit note that names it
(`stripe_refund_id`): use step 1 or 3.

**If the refund of a recorded credit note fails later** (Stripe can fail a
card refund up to 30 days on, and you can cancel a card refund in the Stripe
dashboard for a short time), the note's `refund_status` becomes `failed` and
it shows in the refunds needing attention list. The customer was not
refunded. **Retry refund** on the note makes a new refund through Hardcount:
use it only if you still mean to refund. If you canceled it on purpose, the
note stays as a record of the attempt; issue a new invoice if the customer
owes the money again. A refund canceled before it succeeded never gets a
note (`not_refunded`).

## Verify

The invoice's notice is gone, and the list shows `credit_note` or
`dismissed`. For a recorded note on an invoice with Stripe Tax, the note's
`tax_transaction_id` names the reversal.

Three log lines matter:

- `refund webhook names a payment no Hardcount invoice holds — acknowledged`:
  the payment was not made through Hardcount, so nothing was recorded.
- `refund webhook names a Hardcount payment no invoice holds yet`: Hardcount
  made the payment and has not recorded it. The delivery fails, so Stripe
  sends the event again for up to three days. If it keeps failing, find the
  invoice `hardcount_invoice_id` names and its payment.
- `refund webhook carries a status Hardcount does not know`: Stripe added a
  refund status. The delivery fails, so Stripe sends it again for up to three
  days. Upgrade Hardcount to a release that knows the status.

Related: [how Hardcount handles card payments and refunds](../../payments.md),
the [webhook events](../../api/webhook-events.md#paymentrefunded_in_stripe), and
[ADR-134](../../adr/134-refunds-made-in-stripe-are-recorded.md).

## On a top-up: two cases to know

- **A refund for credit already used, then a void.** You refund in Stripe
  money for credit the customer already used, so the note takes little or
  no credit back. If you then void the usage invoice that used it, the
  credit comes back to the top-up, on a payment already refunded. Both are
  your own acts; no more money can go back by card than was paid, and a
  later refund of the unused credit is bounded by what the credit notes
  leave. If the customer should not keep that credit: while the credit
  notes leave part of the payment to return, refund it with
  `POST /v1/invoices/{id}/unused-credit/refund`.
  Once they return all of it, the refund answers `409` ("This payment has
  already been returned in full."), so remove the credit with
  `POST /v1/credits/adjust` and a negative `amount_cents`. A removal draws
  the customer's credit in the order invoices do, promotional credit first.
- **A partial refund meant as goodwill takes credit.** Hardcount cannot
  tell a goodwill refund from a refund of credit, so every refund of a
  top-up's payment takes back what is left unused of the credit it paid
  for. For goodwill, grant credit (`POST /v1/credits/grant`) or pay the
  customer another way; don't refund the top-up's payment. If you did,
  grant the credit again.
