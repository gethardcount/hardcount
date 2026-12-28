# Refund unused credit

This page gives a customer their money back for prepaid credit they have not
used, and shows what a refund made in Stripe does to the credit.

## Before you start

- Hardcount running, with its address in `HARDCOUNT` and a test secret key
  in `HARDCOUNT_KEY` ([first invoice](../first-invoice.md#before-you-start)).
- A paid top-up, with its ID in `TOPUP_ID`
  ([Sell prepaid credit](sell-prepaid-credit.md)).

## Refund it

`POST /v1/invoices/{id}/unused-credit/refund` revokes the credit a
customer has not used on a paid top-up, and refunds what they paid for it,
at the price they paid, with a credit note. $60.00 of credit from a $90
top-up of $100 refunds $54.00.

Send an `Idempotency-Key`. A retry with the same key answers what the first
call answered and never refunds twice. Without one, a retried partial refund
(`credit_cents`) revokes more credit and refunds it again
([idempotency](../api/idempotency.md)).

```bash
curl -s -X POST "$HARDCOUNT/v1/invoices/$TOPUP_ID/unused-credit/refund" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"all_unused_credit": true}' \
  | jq -c '{status, total_cents, revoked_credit_cents, refund_amount_cents, out_of_band_amount_cents}'
```

**You see** (a $90 top-up of $100 paid by bank transfer, with no credit used and
no usage reported):
`{"status":"issued","total_cents":9000,"revoked_credit_cents":10000,"refund_amount_cents":0,"out_of_band_amount_cents":9000}`

- **Unused credit** is what is left of the top-up's credit now, but no more
  than the customer's balance less the usage not invoiced yet, which has
  already used credit. Credit is usable up to its expiry instant, and expired
  after it, even before Hardcount writes the expiry off. Tax and what unpaid
  invoices owe are not taken off: an invoice bills them.
- **Usage your gateway has not reported yet** is not known to Hardcount.
  Pause the customer's key and let reporting catch up before you refund.
- **While an invoice is waiting to use the credit,** such as the invoice of
  a period that has just closed, the refund answers `409` and names it. Try
  again after the next collection pass.
- **How much:** the refund is what the credit cost, but no more than the
  payment has left once money went back another way: a refund made in Stripe,
  or a dispute the customer's bank won. `all_unused_credit` takes all the
  unused credit. `credit_cents` takes part of it; more than is unused answers
  `422` with the figure. A part that costs what the payment has left, or more,
  answers `422` asking for `all_unused_credit`, so no credit outlives the
  money.
  With nothing left, it answers `409` "This payment has already been returned
  in full."
- **Where the money goes:** all of it to the card that paid. To pay all of it
  back outside Stripe instead, send `"paid_out_of_band": true`: you pay the
  customer, and Hardcount records it. A top-up not paid by card always goes
  that way.
- **Refused** with `409` `payment_disputed` while the customer's bank
  disputes the payment (a chargeback, or your appeal of one). An inquiry,
  before any chargeback, does not stop a refund. Also refused with `409`
  `stripe_refund_unresolved` while a refund made in Stripe on the top-up is
  in flight or flagged: it may be the same money. Record it or dismiss it
  first. Refused with `409` `stripe_not_connected` while Stripe is not
  connected for the mode and the refund goes to the card; connect Stripe
  under Settings, or pay it back yourself with `paid_out_of_band`.
- **After the bank won a dispute,** Hardcount has already recorded the loss
  and revoked the credit that money paid for
  ([Card disputes](../ops/runbook/card-disputes.md)). A refund of what is
  left cannot go to the card: it answers `422` and says to send
  `paid_out_of_band` if you pay it back another way. Hardcount does not
  choose that for you.
- **A card refund that fails** leaves the credit note's `refund_status`
  `failed`. Use **Retry refund** first
  (`POST /v1/credit-notes/{id}/retry-refund`): it looks in Stripe for the
  refund before it sends one, so it never refunds twice. When the refund
  failed because a chargeback opened during it, don't pay the customer back
  while the dispute is open. If you win it, retry the refund. If you lose
  it, the bank has already returned the money: mark the refund as returned
  another way without paying
  (`POST /v1/credit-notes/{id}/mark-returned-another-way`). Pay the customer
  back outside Stripe, then mark it, only when Stripe refused the card, such
  as a closed card. Returned another way means outside Stripe: a refund you
  make later in the Stripe dashboard is recorded as a refund made in Stripe,
  apart from this credit note.

## Money returned in Stripe revokes the credit

A refund of a top-up's payment made in the Stripe dashboard is recorded as a
credit note for its amount, as on any invoice, and the note revokes the
unused credit that amount paid for, at the price paid. $45.00 refunded on a
$90 top-up of $100 revokes $50.00 of credit, or less if less is unused.
Each refund stands alone; a refund for credit already used takes none. A
dispute the customer's bank wins on the payment does the same, with the
money recorded as returned by the bank.

- **For goodwill, grant credit or pay another way.** Hardcount cannot tell a
  goodwill refund from a refund of credit. Don't refund the top-up's payment
  in Stripe unless the credit should go: grant credit with
  `POST /v1/credits/grant`, or pay the customer outside Stripe.
- **A refund for credit already used, then a void** of the usage invoice
  that used it, gives the credit back on a payment already refunded. Both
  are your own acts, and no more money can follow by card. If the customer
  should not keep that credit, refund the top-up's unused credit while the
  payment's credit notes leave part of it to return. Once they return all
  of it, the refund answers `409`, so remove the credit with
  `POST /v1/credits/adjust` and a negative `amount_cents`; a removal draws
  the customer's credit in the order invoices do, promotional credit
  first.
- **Never top up automatically when the balance falls by `refund`**
  ([the handler](automatic-top-up.md) does not): that credit went back because its money went back.

**Next:** how credit is granted, used and expired: [Credits](../concepts/credits.md).
