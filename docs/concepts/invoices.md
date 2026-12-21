# Invoices

An invoice is the bill for one customer: what they used and what they owe.
This page covers when Hardcount makes one, how it works out the total, how
an invoice moves from draft to paid, and what it sends your app at each
step.

## When Hardcount makes an invoice

Hardcount makes a subscription's invoice when a billing period ends:

1. The period ends, for example at 00:00 on July 1.
2. Hardcount waits the invoice grace period, `INVOICE_GRACE_PERIOD`, so
   usage that arrives a little late is still billed. It is 1 hour by
   default.
3. The next billing run makes the invoice. The run is hourly, or every 5
   minutes when `APP_ENV` is `local` or not set.

So by default the invoice appears 1 to 2 hours after the period ends. A
period with nothing to bill makes no invoice.

Hardcount also makes an invoice for the part of a period before a cancel.

A period's usage is billed once: on the invoice at the period's end, or on
the invoice of a cancel. To limit what a customer can owe before then, sell
prepaid credit and
[stop usage when credit runs out](../stop-usage-when-credit-runs-out.md).

You make one-off invoices yourself, for a customer who pays in money:
`POST /v1/invoices`, then add lines and finalize it. Late usage of a
prepaid customer can instead come off their credit
([late usage](usage-events.md#late-usage)). A top-up, the invoice
that sells prepaid credit, is made with the same call and one credit line.
Its payment issues it, so you never finalize it
([Sell prepaid credit](../guides/sell-prepaid-credit.md)).

## Statuses

| Status | What it means |
|---|---|
| `draft` | Not issued. Nothing is charged or emailed. You can add lines to a one-off draft. |
| `finalized` | Issued and owed. The dashboard shows it as **Open** while money is due. |
| `paid` | Settled, by card, by credit, or by a payment you recorded. Before migration 00281, also by a credit note that left nothing due. |
| `voided` | Canceled, as if it never existed. |
| `uncollectible` | Written off on v0.12.0 or earlier: Hardcount stops collecting it, but keeps it in your records. Nothing moves an invoice here now. |

A period's invoice is made already `finalized`. A usage draft left from a
release before v0.13.0 stays a `draft` until you finalize it. A one-off
invoice starts as a `draft`. A top-up stays a `draft`, with no number, until it is paid.

Beside its status, an invoice has a `payment_status`: where its card
payment stands. See [Payments](payments.md#payment-statuses).

## How an invoice changes

Each route is under `/v1/invoices/{id}`.

| From | Route | To | Webhook |
|---|---|---|---|
| `draft` | `POST …/finalize` | `finalized` | `invoice.finalized` |
| `draft`, a top-up | Its payment: `POST …/collect`, the customer paying on its page, or `POST …/record-payment` | `paid` | `invoice.paid` when the payment settles |
| `finalized` | Hardcount collects it: a usage invoice from credit only, an invoice you made from the card | `paid` | `invoice.paid`; `payment.succeeded` for a card payment |
| `finalized`, `uncollectible` | `POST …/record-payment`, for a payment made outside Hardcount; refused on a usage invoice still `finalized` (`409` `paid_from_credit`) | `paid` | `invoice.payment_recorded` and `invoice.paid` |
| `draft`, `finalized`, `uncollectible` | `POST …/void` | `voided` | `invoice.voided` |

- A `paid` invoice cannot be voided. Refund it in Stripe, which Hardcount
  records as a credit note, or grant the customer credit.
- While a card payment may still go through, a void or a recorded payment
  is refused with a `409`, usually `payment_in_flight`. Wait for the
  payment to settle ([Payments](payments.md#when-the-answer-is-unclear)).
  An invoice whose payment is `unknown` can still be voided, or take a
  recorded payment, 5 minutes after the charge began. If that charge
  succeeds later, it is flagged for you to refund.
- To stop collecting an invoice, void it.
- A void gives back any credit the invoice used, to the credit grants it
  came from ([Credits](credits.md#credit-given-back)).
- A draft sends no webhook. A period's invoice that is made already
  finalized sends `invoice.finalized` once, like a draft you finalize.

## How the total is worked out

Hardcount works out an invoice in this order:

1. **Usage.** Each meter adds up the period's events. Each price takes its
   events ([Meters and prices](meters-and-prices.md)).
2. **Lines.** Each price with usage becomes a line. Each line is rounded to whole cents once, half to the
   even cent. A price with no usage makes no line.
3. **Subtotal.** The lines added together, in `subtotal_cents`.
4. **Tax.** A usage invoice carries none: any tax was charged when the
   credit was bought. An invoice you make is taxed on its subtotal
   by your tax setup when you finalize it, in `tax_amount_cents`
   ([Tax](../ops/tax-calculation.md)).
5. **Total.** Subtotal plus tax, in `total_amount_cents`. At first,
   `amount_due_cents` is the same.

With tax-inclusive pricing (**Settings → Tax**), the prices on an invoice
you make already hold the tax. Hardcount then takes the tax out of each
line instead of adding it on top. So the subtotal is lower than the sum of the line prices, and
the total equals that sum.

Then, right after the invoice is finalized, Hardcount collects it:

6. **Credit, on a usage invoice.** A usage invoice, one a subscription's
   billing made, is paid from credit only. Any credit the customer holds in
   the invoice's currency lowers `amount_due_cents`, and
   `credits_applied_cents` shows by how much. The total does not change.
   What is still due waits, and the customer's next credit purchase pays
   it.
7. **The card, on an invoice you make.** It is paid in money, never from
   credit: it is charged to the customer's saved card, or emailed to them
   when there is no card or no Stripe ([Payments](payments.md#the-flow)).

Because credit comes after finalizing, the `invoice.finalized` webhook
shows the amount due before credit. `invoice.paid` shows the final split.

### Worked example

A June usage invoice has three lines of $3.00, $2.62 and $0.60. The
customer holds $5.00 of prepaid credit in USD.

| Field | Sum | Value |
|---|---|---|
| `subtotal_cents` | 300 + 262 + 60 | 622 |
| `tax_amount_cents` | none on a usage invoice | 0 |
| `total_amount_cents` | 622 + 0 | 622 |
| `credits_applied_cents` | the $5.00 of credit | 500 |
| `amount_due_cents` | 622 − 500 | 122 |

$1.22 is still due. When the customer next buys $10.00 of credit, the next
billing run applies $1.22 of it: `credits_applied_cents` is 622,
`amount_due_cents` is 0, and the invoice is paid. The total stays $6.22.

## Due date and number

- **Due date.** `due_at` is the issue date plus your payment terms: 30 days
  unless you change the setting, from 0 (due on receipt) to 365. New invoice
  in the dashboard starts at the setting, and you can pick other terms for
  that one invoice.
- **Number.** Each invoice gets the next number in its mode, such as
  `HC-000001`. Test and live mode count apart. The prefix is a setting.
  The number is taken in the same write that saves the invoice, so a create
  that fails uses no number and leaves no gap.

## PDF and the hosted invoice page

- **PDF:** `GET /v1/invoices/{id}/pdf`, or **⋯** then **Download PDF** on
  the invoice page in the dashboard.
- **Hosted invoice page:** a public page for one issued invoice, which the
  customer opens without signing in. Its address is
  `HOSTED_INVOICE_BASE_URL` + `/invoice/` + the invoice's `public_token`.
  A draft has no page, except a top-up: its page is where the customer pays
  it. Invoice emails link to the page. The page has a **Pay**
  button, which opens Stripe Checkout, when all of these hold:
  - the invoice is `finalized` or an unpaid top-up, so not paid, voided or
    written off;
  - it is an invoice you made, or a top-up: a usage invoice is paid from
    credit, and its page says so instead;
  - money is due;
  - no payment is in flight;
  - Stripe is connected in the invoice's mode;
  - the server has `HOSTED_INVOICE_BASE_URL`, the page's own address, for
    Stripe to send the customer back to;
  - Stripe has not refused the amount as below its minimum charge
    ([what to do](../ops/runbook/below-stripe-minimum.md)).

## Credit notes

A credit note records money given back on a paid invoice. It is issued
when it is made, and it cannot be voided. Hardcount writes one:

- **For a refund made in Stripe.** Hardcount records it by itself, or
  flags it on the invoice for you to record with `POST /v1/credit-notes`
  and its `stripe_refund_id`
  ([A refund made in Stripe](../ops/runbook/refund-made-in-stripe.md)).
- **For a top-up's unused credit refunded**
  (`POST /v1/invoices/{id}/unused-credit/refund`), and for a
  dispute the customer's bank won on a top-up's payment
  ([Sell prepaid credit](../guides/sell-prepaid-credit.md)).

No credit note lowers an unpaid invoice or adds credit. Instead:

- **Usage billed too high:** grant the customer credit
  (`POST /v1/credits/grant`).
- **An unpaid invoice that is wrong:** void it and make a new one.
- **A paid invoice you made:** refund it in Stripe.
- **Money paid back for an invoice paid outside Stripe, or taken back by
  the bank in a lost dispute:** record it in your own books.

Credit notes from releases before migration 00281 may also have lowered an
unpaid invoice or added credit. They keep their documents
([Upgrades](../upgrades.md#migration-00281-credit-notes-only-record-refunds)).

## Webhooks

| Event | When |
|---|---|
| `invoice.finalized` | The invoice is issued. It shows the amount before credit. |
| `invoice.paid` | Nothing is left due, whatever paid it. |
| `invoice.payment_recorded` | You recorded a payment made outside Hardcount. |
| `invoice.voided` | The invoice is voided. |
| `payment.succeeded`, `payment.failed` | A card charge succeeded or failed ([Payments](payments.md#webhooks)). |

More: every event, with an example message: [Webhook events](../api/webhook-events.md#invoices-datainvoice).

**Next:** how prepaid credit lowers an invoice: [Credits](credits.md).
