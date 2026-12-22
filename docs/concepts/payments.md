# Payments

A customer pays by card, through your own Stripe account, for credit and for
an invoice you make by hand. A top-up, the invoice that sells credit, is
usually paid on its hosted page, or charged to their saved card
([Sell prepaid credit](../guides/sell-prepaid-credit.md)). An invoice for a
subscription's usage is paid from that credit, and no card is charged for it
([Usage invoices](#usage-invoices)). An invoice you make by hand is charged
to the saved card right after it is issued, and credit does not pay it. When the bank
declines that charge, Hardcount emails the customer, and the invoice waits for you
([After a failed payment](#after-a-failed-payment)). This page explains that
flow, the payment statuses, and the webhooks your app gets.

Hardcount uses Stripe to save, charge and refund cards, and, if you choose,
to work out tax. It does not use Stripe Billing or Stripe Invoices: the
invoice is Hardcount's. To connect Stripe, see
[Connect Stripe and take card payments](../guides/connect-stripe.md).

When a customer first sets up a card or pays an invoice, Hardcount creates
a customer for them at Stripe and keeps it up to date. When you change the customer's email, Hardcount sets
it at Stripe. When you save a billing profile, Hardcount also sets the
Stripe customer's name, address, phone, tax status and tax ID, and removes
any other tax ID there. A change to the display name does not reach Stripe.

## Usage invoices

An invoice a subscription's billing makes is paid from the customer's
prepaid credit only. Right after it is issued, Hardcount applies their
credit. If credit covers it all, it is paid. Otherwise what is left stays
due, and the invoice stays open:

- No card is charged for it, and its hosted page has no **Pay** button.
- Each billing run applies the customer's credit again, so their next credit
  purchase pays it.
- Until it is paid, the gate counts its amount due against the customer's
  credit ([Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md)).
- Once email is set up, the customer is emailed the invoice once, saying the
  amount due is taken from their next credit purchase.

An invoice the credit pays in full is not emailed to the customer. To send it,
use **Email invoice** on its page.

Credit is the only thing that pays it. **Collect payment** applies the
credit and answers `409` `paid_from_credit` when some is left, and so does
recording a payment on it. For money the customer sent, sell them a top-up
whose credit is the amount due, priced so its total with tax is what they
sent, and record the payment on the top-up: its credit pays the invoice. Or void it.

## The flow

This flow is for an invoice you make by hand.

1. **The customer saves a card.** They enter it on a Stripe page, never on
   yours or Hardcount's. That page opens from a setup link you send, or
   from **Pay** on the hosted invoice page. A card saved through a setup
   link becomes their default. Those Stripe pages offer cards only. A
   payment method of another type that reaches Hardcount another way is
   listed with its type and never charged, so it never becomes the
   default.
2. **The invoice is issued.** Credit does not pay it: the customer's credit
   pays only their usage invoices ([Credits](credits.md#when-credit-pays-an-invoice)).
3. **Hardcount charges the default card** for the amount due, naming that
   exact card. The charge is a Stripe PaymentIntent: Stripe's record of one
   attempt to take money.
4. **The charge succeeds or fails.** Success marks the invoice `paid`. A
   decline by the bank sends `payment.failed` and, once email is set up,
   emails the customer. A request Stripe refuses itself sends neither.
5. **A failed payment waits for you.** Nothing charges the invoice again on
   its own. See [After a failed payment](#after-a-failed-payment).

With no card saved, step 3 cannot run. Once email is set up, the customer
is emailed the invoice at once. Once they add a card, the next billing run
charges it.

Stripe refuses an amount below its
[minimum charge](https://docs.stripe.com/currencies#minimum-and-maximum-charge-amounts),
such as $0.50 in USD. Nothing is charged, the payment is `failed`, and the
customer gets no email. Void the invoice, record a payment made another way,
or add the amount to the customer's next invoice by hand. On the hosted
invoice page, Pay tells the customer to contact you; you get no notice.

## Payment statuses

An invoice's `payment_status` says where its card payment stands. It sits
beside the invoice's own `status`.

| `payment_status` | What it means |
|---|---|
| `pending` | Not charged yet: the invoice is waiting for a card or its first charge, or, a usage invoice, for credit. |
| `succeeded` | The money arrived. The invoice is `paid`. |
| `failed` | Stripe declined the charge. The invoice stays open until you act. |
| `unknown` | A charge is at Stripe and Hardcount has no answer yet. Every charge is `unknown` for a second or so. It stays `unknown` while Stripe is still working on the charge, or when the answer is unclear. See [When the answer is unclear](#when-the-answer-is-unclear). |

## After a failed payment

Hardcount does not retry a declined charge on a schedule. Home shows a line
for the open invoices with a failed payment, which opens the list. On each
invoice you can:

- **Collect payment** (`POST /v1/invoices/{id}/collect`), or **Retry
  payment** on the decline notice: it charges their default card again.
- **Email invoice**: the customer pays on the hosted invoice page.
- Record a payment made another way, or void it.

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
for the second or so its charge takes. Then it is `succeeded` or
`failed`.

A charge can end without a clear answer: a timeout, a Stripe server error,
a dropped connection, or a payment Stripe is still working on. Hardcount never guesses. If Stripe was already
asked to take the money, the payment status stays `unknown`. The invoice
already names the payment, so Hardcount can look it up.

- **Nothing charges the invoice again** until Stripe's answer is known, so
  the customer is never charged twice. A charge hold makes sure only one
  charge runs at a time. It is a 5-minute claim on the invoice. After an
  unclear answer to the request that takes the money, the hold stays until
  its 5 minutes end, or until the payment's result is recorded, whichever
  comes first.
- **The reconciler finds the answer.** It is a check that asks Stripe what
  happened to payments Hardcount did not hear back about. It runs with
  every billing run: hourly, or every 5 minutes when `APP_ENV` is `local`
  or not set. It reads the payment by its ID once the charge hold has
  ended, usually within about an hour. A Stripe webhook can also settle the
  payment sooner.
- **A payment that Stripe was never asked to take is canceled there**, so
  it can never go through. The invoice is then charged again as usual, and
  the customer gets no payment-failed email. A top-up waits for you to
  charge it again or send its link.
- **An unclear answer to the first step charged nothing.** Stripe had not
  been asked to take the money yet. The invoice keeps its payment status,
  and the next charge can go at once.

While a payment is `unknown`, Hardcount refuses to charge
the invoice again, and the hosted invoice page offers no **Pay**. It refuses to void the invoice or record a payment
on it while a charge holds the invoice. So the customer cannot pay twice, and money cannot arrive on an
invoice that no longer asks for it. That includes the moment a charge is
running.

An invoice whose payment is `unknown` can be voided, or take a recorded
payment, once no charge holds it, 5 minutes after the charge began: for a
customer who paid another way, or a charge Stripe can never be asked about. If Stripe
took that payment after all, it does not pay the invoice. Hardcount flags
it for you to refund: `payment.received_on_voided_invoice` after a void,
`payment.duplicate_charge` after a recorded payment. An unpaid top-up is
different: it can only wait for Stripe's answer.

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
