# How Hardcount works

Hardcount turns what your customers use into a paid invoice. Your app tells
Hardcount what each customer used. Hardcount counts it, prices it, makes the
invoice, and charges the card through Stripe. When a payment fails, Hardcount
tries again.

Think of a taxi meter. It counts the distance, the fare card says what each
kilometre costs, and at the end you get a receipt and pay by card. Hardcount
does the same for usage, such as AI tokens or API calls.

```mermaid
flowchart TB
    A["Your app"] -->|"usage event"| B["Meter<br/>counts it"]
    B -->|"quantity"| C["Price<br/>turns it into money"]
    C -->|"period ends"| D["Invoice"]
    D -->|"saved card"| E["Stripe charge"]
    E -->|"card declined"| F["Payment retries"]
    F -->|"try again"| E
```

## Prepaid credit comes first

Hardcount is built first for selling credit up front. You create a top-up,
an invoice for credit. The customer pays it by card on its page, and the
credit is added when the payment arrives
([Sell prepaid credit](guides/sell-prepaid-credit.md)).

Usage then arrives and is priced as in the steps below, and each period's
invoice is paid from the credit (step 5). Between invoices, your gateway
reads what the customer has left: the credit, less the usage no invoice has
billed yet. It stops serving a customer who has run out. Hardcount records
usage and never refuses it
([Stop usage when credit runs out](stop-usage-when-credit-runs-out.md)).

## The six steps

1. **Your app reports usage.** Each time a customer uses something, your
   app sends Hardcount a usage event: which customer, which meter, how much,
   and an idempotency key (a unique ID, so a resent event is counted once).
   It can add labels, such as the AI model and the token type. You send it
   with `POST /v1/usage-events`, or let a
   [LiteLLM proxy](integrations/litellm.md) send it for you.

   **You see:** the event on the **Usage** page, and on the customer's page
   under **Customers**.

2. **A meter counts it.** A meter is a counter for one kind of usage,
   such as tokens.

   **You see:** **Pricing**, then the meter. Its page lists the plans that
   price it.

3. **A plan's prices turn the count into money.** A plan has a base fee
   and a price for each meter it charges: a rate per unit, tiers, or
   packages. A price can take only the events with certain labels, so one
   Tokens meter can have a rate for each model and token type. A
   subscription puts a customer on a plan and sets their billing period,
   such as each month.

   **You see:** the plan under **Pricing**, the subscription under
   **Subscriptions**, and the bill so far under "Upcoming invoices" on the
   customer page.

4. **The period ends, and Hardcount makes the invoice.** By default this
   happens 1 to 2 hours after the period ends. Hardcount waits an hour so that
   usage arriving a little late is still billed, and its billing run is
   hourly (every 5 minutes when `APP_ENV` is `local` or not set). The
   invoice has a
   line for each price that has usage, and one for the base fee; tax is
   added to the total. It is finalized at once: issued, and no longer a
   draft. It stays a draft only while tax cannot be worked out yet.
   Hardcount tells your app with an `invoice.finalized`
   [webhook](webhooks.md).

   **You see:** the invoice under **Invoices**. Its page shows each line,
   and its **⋯** menu has the PDF.

5. **Credit pays first, then Stripe charges the card.** Right after the
   invoice is finalized, Hardcount uses any credit the customer holds, such as
   credit the customer paid for in advance (a top-up), to lower the
   amount due. So the
   `invoice.finalized` webhook shows the amount before credit. If credit
   covers it all, the invoice is marked paid with no charge. Otherwise, if
   the customer has a saved card and your Stripe account is connected,
   Hardcount asks Stripe to charge that card for what is left. With no saved
   card, Hardcount starts dunning, its automatic payment retries (step 6).
   Once email is set up, it also emails the customer: a link to add a card
   when your Stripe account is connected, or else the invoice itself. Once
   they add a card, the next
   billing run charges it.

   **You see:** the invoice reads **Paid**, with a "Credits applied" line
   if credit paid part of it. The payment shows in your Stripe dashboard.

6. **A failed payment is tried again.** When a charge fails, Hardcount starts
   dunning: it retries the charge on a schedule and, once email is set up,
   emails the customer. Each retry first uses any credit the customer got
   since the last try, so credit added later can pay an older invoice. If
   every retry fails, it does what your dunning policy says. The policy
   makes two separate choices. For the subscription: cancel it, or do
   nothing. For the invoice: write it off, or leave it open.

   **You see:** the invoice on the **Payment retries** page while it is
   being retried. The schedule is under **Payment retries → Policy**: one
   policy for the account, used for every customer. A new account starts
   with three retries over two weeks, after which the subscription keeps
   billing and the invoice stays open.

## See it without waiting a month

The invoice preview shows a customer's invoice so far, priced from the
usage to date. For a test customer you need not wait for the month to end:
canceling its subscription issues its final invoice at once. The quick
start does both for a demo customer. It connects no Stripe account, so
nothing is charged. Step by step:
[Send usage and get your first invoice](first-invoice.md).

**Next:** see these six steps run on your computer: [quick start](quick-start.md).
Each step in detail: [Concepts](concepts/data-model.md).
