# How Hardcount works

Hardcount turns what your customers use into a paid invoice. Your app tells
Hardcount what each customer used. Hardcount counts it, prices it, makes the
invoice, and pays it from the credit the customer bought in advance. They buy
that credit by card, through Stripe. What their credit does not cover is
taken from their next purchase.

Think of a taxi with a prepaid account. The meter counts the distance, the
rate card says what each kilometre costs, and at the end the fare comes off
your prepaid balance. Hardcount does the same for usage, such as AI tokens or API calls.

```mermaid
flowchart TB
    A["Your app"] -->|"usage event"| B["Meter<br/>counts it"]
    B -->|"quantity"| C["Price<br/>turns it into money"]
    C -->|"period ends"| D["Invoice"]
    D -->|"amount due"| E["Prepaid credit<br/>pays it"]
```

## Prepaid credit comes first

Hardcount is built first for selling credit up front. You create a top-up,
an invoice for credit. The customer pays it by card on its page, and the
credit is added when the payment arrives
([Sell prepaid credit](guides/sell-prepaid-credit.md)).

Usage then arrives and is priced as in the steps below, your gateway stops
a customer whose credit runs out (step 4), and each period's invoice is paid
from the credit (step 6).

## The six steps

1. **Your app reports usage.** Each time a customer uses something, your
   app sends Hardcount a usage event: which customer, which meter, how much,
   and an idempotency key (a unique ID, so a resent event is counted once).
   It can add labels, such as the AI model and the token type. You send it
   with `POST /v1/usage-events`, or let a
   [LiteLLM proxy](integrations/litellm.md) send it for you.

   **You see:** the event on the **Usage** page, and on the customer's page
   under **Customers**.

2. **A meter adds it up.** A meter adds up one kind of usage,
   such as tokens.

   **You see:** **Pricing**, then the meter. Its page lists the plans that
   price it.

3. **A plan's prices turn the count into money.** A plan has a price for
   each meter it charges: a rate per unit. A price can take only the events
   with certain labels, so one Tokens meter can have a rate for each model and
   token type. Each customer is on one plan, billed each calendar month.

   **You see:** the plan under **Pricing**, and on the customer page the
   plan under **Plan** and the bill so far under "Upcoming invoices".

4. **Your gateway stops a customer who has run out.** Before each call, it
   asks Hardcount's gate whether the customer has credit left: the credit,
   less the usage no invoice has billed yet. When the answer is no, the
   gateway refuses the call, because Hardcount records usage and never
   refuses it ([Stop usage when credit runs out](stop-usage-when-credit-runs-out.md)).

5. **The period ends, and Hardcount makes the invoice.** By default this
   happens 1 to 2 hours after the period ends. Hardcount waits an hour so that
   usage arriving a little late is still billed, and its billing run is
   hourly (every 5 minutes when `APP_ENV` is `local` or not set). The
   invoice has a line for each price that has usage, and no tax: any tax
   was charged when the credit was bought. A period with no usage makes
   no invoice. It is finalized at once: issued, and no longer a draft.
   Hardcount tells your app with an `invoice.finalized`
   [webhook](webhooks.md).

   **You see:** the invoice under **Invoices**. Its page shows each line,
   and its **⋯** menu has the PDF.

6. **Credit pays the invoice.** Right after the invoice is finalized,
   Hardcount uses the credit the customer paid for in advance (a top-up) to
   lower the amount due. So the `invoice.finalized` webhook shows the amount
   before credit. If credit covers it all, the invoice is marked paid. No card
   is charged for it: what credit does not cover stays due, each billing run
   applies the customer's credit again, and their next credit purchase pays
   it. An invoice the credit pays in full is not emailed to the customer.
   Once email is set up, one it does not cover is emailed once, and the
   email says the amount due is taken from their next credit purchase.

   **You see:** the invoice reads **Paid**, with a "Credits applied" line.
   One that credit does not cover yet stays open, with the notice **Awaiting
   credit**. Until it is paid, Hardcount's gate counts its amount due against
   the customer's credit.

## An invoice you make by hand

You can bill a customer for something that is not usage, such as a one-time
setup fee, with an invoice you make yourself. Credit does not pay it: it is
charged to the customer's saved card. With no card saved, or no Stripe
connected, it is emailed to them, once email is set up. Besides a purchase of credit, it is the only
invoice a card is charged for.

When the bank declines that charge, Hardcount sends a `payment.failed` webhook
and, once email is set up, emails the customer. Nothing charges the invoice
again on its own. **Collect payment** on the invoice's page charges the card
again; you can also record a payment made another way, or void the invoice.

**You see:** a line on **Home** for the open invoices with a failed payment.
The invoice's page says what failed and what to do.

## See it without waiting a month

The invoice preview shows a customer's invoice so far, priced from the
usage to date. For a test customer you need not wait for the month to end:
ending its plan issues its final invoice at once. The quick
start does both for a demo customer. It connects no Stripe account, so
nothing is charged. Step by step:
[Send usage and get your first invoice](first-invoice.md).

**Next:** see these six steps run on your computer: [quick start](quick-start.md).
Each step in detail: [Concepts](concepts/data-model.md).
