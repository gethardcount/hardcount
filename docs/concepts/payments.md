# Payments

Hardcount charges a customer's saved card through your own Stripe account,
right after an invoice is issued. When a charge fails, it emails the
customer, and the invoice waits for you
([After a failed payment](#after-a-failed-payment)). Credit the customer holds pays an invoice
before the card is charged. A customer can also pay on an invoice's hosted
page, which is how a top-up, the invoice that sells credit, is usually paid
([Sell prepaid credit](../guides/sell-prepaid-credit.md)). This page explains
that flow, the payment statuses, and the webhooks your app gets.

Hardcount uses Stripe to save, charge and refund cards, and, if you choose,
to work out tax. It does not use Stripe Billing or Stripe Invoices: the
invoice is Hardcount's. To connect Stripe, see
[Connect Stripe and take card payments](../guides/connect-stripe.md).

When a customer first sets up a card or pays an invoice, Hardcount creates
a customer for them at Stripe and keeps it up to date. When you change the customer's email, Hardcount sets
it at Stripe. When you save a billing profile, Hardcount also sets the
Stripe customer's name, address, phone, tax status and tax ID, and removes
any other tax ID there. A change to the display name does not reach Stripe.

## The flow

1. **The customer saves a card.** They enter it on a Stripe page, never on
   yours or Hardcount's. That page opens from a setup link you send, or
   from **Pay** on the hosted invoice page. A card saved through a setup
   link becomes their default. Those Stripe pages offer cards only. A
   payment method of another type that reaches Hardcount another way is
   listed with its type and never charged, so it never becomes the
   default.
2. **An invoice is issued.** Hardcount first uses any credit the customer
   holds ([Credits](credits.md)). If credit covers it all, the invoice is
   paid and nothing is charged.
3. **Hardcount charges the default card** for what is left, naming that
   exact card. The charge is a Stripe PaymentIntent: Stripe's record of one
   attempt to take money.
4. **The charge succeeds or fails.** Success marks the invoice `paid`. A
   failure sends `payment.failed` and, once email is set up, emails the
   customer.
5. **A failed payment waits for you.** Nothing charges the invoice again on
   its own. See [After a failed payment](#after-a-failed-payment).

With no card saved, step 3 cannot run. Once email is set up, the customer
is emailed the invoice at once. Once they add a card, the next billing run
charges it.

An amount below Stripe's minimum charge, such as $0.50 in USD, is not
charged. The invoice stays open
([what to do](../ops/runbook/below-stripe-minimum.md)).

## Payment statuses

An invoice's `payment_status` says where its card payment stands. It sits
beside the invoice's own `status`.

| `payment_status` | What it means |
|---|---|
| `pending` | Not charged yet: the invoice is waiting for a card or its first charge. |
| `processing` | Stripe accepted the charge but has not finished it, as with some bank debits. |
| `succeeded` | The money arrived. The invoice is `paid`. |
| `failed` | Stripe declined the charge. The invoice stays open until you act. |
| `unknown` | A charge is at Stripe and Hardcount has no answer yet. Every charge is `unknown` for a second or so. It stays `unknown` when the answer is unclear. See [When the answer is unclear](#when-the-answer-is-unclear). |

## After a failed payment

Hardcount does not retry a declined charge on a schedule. Home shows a line
for the open invoices with a failed payment, which opens the list. On each
invoice you can:

- **Collect payment** (`POST /v1/invoices/{id}/collect`): it first uses any
  credit the customer got since, then charges their default card.
- **Email payment link**: the customer pays on the hosted invoice page.
- Record a payment made another way, write the invoice off, or void it.

Two declines need something from the customer first:

- **A card refused for good**, such as a lost or stolen card. **Collect
  payment** refuses that card; the customer adds another.
- **A bank that wants the customer to confirm the payment** (3-D Secure).
  The email asks the customer to pay on the hosted invoice page, where they
  can confirm.

## When the answer is unclear

Each charge first creates its PaymentIntent at Stripe, which moves no
money, and puts it on the invoice with the payment status `unknown`. Only
then does Hardcount ask Stripe to take the money. So an invoice is `unknown`
for the second or so its charge takes. Then it is `succeeded`, `failed` or
`processing`.

A charge can end without a clear answer: a timeout, a Stripe server error
or a dropped connection. Hardcount never guesses. If Stripe was already
asked to take the money, the payment status stays `unknown`. The invoice
already names the payment, so Hardcount can look it up.

- **Nothing charges the invoice again** until Stripe's answer is known, so
  the customer is never charged twice. A charge hold makes sure only one
  charge runs at a time. It is a 5-minute claim on the invoice. After an
  unclear answer, the hold stays until its 5 minutes end, or until the
  payment's result is recorded, whichever comes first.
- **The reconciler finds the answer.** It is a check that asks Stripe what
  happened to payments Hardcount did not hear back about. It runs with
  every billing run: hourly, or every 5 minutes when `APP_ENV` is `local`
  or not set. It reads the payment by its ID once the charge hold has
  ended, usually within about an hour. A Stripe webhook can also settle the
  payment sooner.
- **A payment that Stripe was never asked to take is canceled there**, so
  it can never go through. The invoice is then charged again as usual, and
  the customer gets no payment-failed email.
- **An unclear answer to the first step charged nothing.** Stripe had not
  been asked to take the money yet. The invoice keeps its payment status,
  and the reconciler frees it for the next charge without asking Stripe, on
  the first billing run at least 15 minutes after the charge began.

While a payment is `processing` or `unknown`, Hardcount refuses to void the
invoice, to record a payment on it or to issue a credit note on it, and the
hosted invoice page offers no **Pay**. So the customer cannot pay twice, and
money cannot arrive on an invoice that no longer asks for it. That includes
the moment a charge is running. It also refuses to write off a `processing`
payment. An `unknown` one can be written off once no charge holds the
invoice, 5 minutes after the charge began.

More: [Card payment failure handling](../payments.md), every case in
detail.

## Webhooks

| Event | When |
|---|---|
| `payment.succeeded` | A card charge succeeded. `invoice.paid` comes with it. |
| `payment.failed` | Stripe declined a charge. |
| `payment.dispute_opened`, `payment.dispute_closed` | A customer disputed a card payment with their bank, and when Stripe closed the dispute. |
| `payment.refunded_in_stripe` | A refund was made in Stripe outside Hardcount. |
| `payment.duplicate_charge`, `payment.amount_mismatch`, `payment.currency_mismatch`, `payment.received_on_voided_invoice` | Money arrived that does not fit the invoice. Check it in Stripe. |

More: every event, with an example message: [Webhook events](../api/webhook-events.md#payments-datainvoice).

**Next:** set it up: [Connect Stripe and take card payments](../guides/connect-stripe.md).
