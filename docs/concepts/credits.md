# Credits

Credit is money a customer can spend on their usage invoices, such as
prepaid credit they bought or free credit you gave them. This page covers how
credit is added, the order in which it pays invoices, when it expires, and
how your app reads what is left.

Think of a gift card with several top-ups. Each top-up is its own block,
and each usage invoice spends from the blocks in a fixed order.

## The credit ledger

Each customer's credit is a ledger: a list of entries, one for each change.

| Entry | What it is | Who writes it |
|---|---|---|
| `grant` | Credit added: a block that invoices can spend. | You, or Hardcount for a prepaid commit. Before migration 00281, also a credit note that gave credit |
| `usage` | Credit an invoice spent. | Hardcount |
| `expiry` | The unspent part of a block that passed its expiry date. | Hardcount |
| `adjustment` | A correction, up or down. | You, or Hardcount when it revokes prepaid-commit credit |

An entry is dated when it is written, and never before an entry already in
the ledger, so entries list in the order they were written. An `expiry` is
the exception: it is dated when the credit expired. A `usage` entry is
dated when the credit is drawn: for a period's invoice, the billing run just
after the period ends, or a later run when credit bought since pays what
was left. Its text names the period. An invoice that credit pays in full
shows as paid at the period's end. `usage` entries from earlier releases
keep the period's end.

The balance is kept per currency, and credit pays only invoices in its own
currency. A customer with USD and EUR credit has two balances, which are
never added together or converted.

Read them with:

- `GET /v1/credits/balance/{customer_id}`: the settled balance per
  currency. It changes only when an invoice, grant, adjustment or expiry is
  written; usage not invoiced yet does not lower it
  ([the live balance](#your-apps-view-the-live-balance)).
- `GET /v1/credits/ledger/{customer_id}`: every entry.
- `GET /v1/credits/grants/{customer_id}`: each block, with what is used,
  what is left and when it expires.

## Adding credit

There are three ways:

- **A grant:** `POST /v1/credits/grant` with `customer_id`, `currency`,
  `amount_cents` (up to 100,000,000, so $1,000,000), a `description`, and
  optionally `expires_at` and `"grant_kind": "promotional"`. Use it for
  goodwill credit or free promotional credit.
- **A prepaid commit:** the customer pays up front on a top-up and gets
  credit when it is paid. See [Prepaid commits](#prepaid-commits).
- **An adjustment:** `POST /v1/credits/adjust` with a positive or negative
  `amount_cents`. An adjustment down that is larger than the balance is
  refused with `422`.

Hardcount also adds credit itself, for a paid prepaid commit.

## The order credit is spent

When an invoice spends credit, it takes from the blocks in this order:

1. **Promotional credit first**, so free credit is used before any other
   credit.
2. **Then the block that expires soonest.** A block with no expiry comes
   last.
3. **Then the oldest block.**

Only blocks in the invoice's currency count, and a block past its expiry
is skipped.

## When credit pays an invoice

Credit pays only a usage invoice, one a subscription's billing makes. It
pays it right after it is issued:

- It lowers `amount_due_cents`, and `credits_applied_cents` shows by how
  much. The invoice's total does not change.
- A usage invoice carries no tax: the credit was taxed when it was bought.
- If credit covers it all, the invoice is marked `paid`.
- No card is charged for a usage invoice. What credit does not cover stays
  due, and each billing run applies the customer's credit again, so their
  next credit purchase pays it.

An invoice you make by hand, and a top-up, are paid in money: by card, on
the hosted invoice page, or with a payment you record. Credit never pays
them, so a customer's balance is spent only on their usage.

## Expiry

A block with an `expires_at` cannot be spent after that time. Hardcount's
billing run writes an `expiry` entry for its unspent part. A block past its
date is never spent, even before that entry is written.

One exception: a block still valid when a period or a plan ends, or one
that expires at that moment, pays that period's invoice or the plan's final
invoice, even when the invoice is collected after the block expires. It is
retired once that invoice has drawn on it, and it stays in the ledger
balance until then. Its `expiry` entry is written after that draw but
dated when the block expired, so the ledger lists it before the draw, for
the part the invoice did not use. No later invoice draws from it
([ADR-071 §2](../adr/071-credit-expiry-retires-the-block.md)).

## Credit given back

When a void gives back credit the invoice spent, the credit goes back to
the blocks it came from, with their expiry and kind. A share whose block
has already expired expires at once. Before migration 00281, a credit note
on an unpaid invoice gave credit back the same way, and one on a paid
invoice raised the balance by its credit amount.

## Prepaid commits

A prepaid commit is credit the customer pays for up front, such as "pay
$9,000, get $10,000 of credit". You sell it on a top-up: a one-off invoice
whose only line is the commit line.

- `unit_amount_cents` is the price, before tax: any tax is added on top;
- `commit_granted_cents` is the credit they get, and can be more.

A top-up is a draft with no number until it is paid. When it is paid, by
the saved card, on its hosted page or recorded by you, it is numbered and
issued, and the customer gets a block of kind `commit`. The block expires
`topup_credit_valid_days` after the payment, as the setting stood when the
top-up was made; unset, it never expires. The purchase carries the tax;
the usage invoices the credit pays carry none. To withdraw a top-up nobody
paid, void it: it granted nothing.

More: [Sell prepaid credit](../guides/sell-prepaid-credit.md), with every
call, [Let customers buy credit](../guides/let-customers-buy-credit.md), with
what they see, and [tax on prepaid credit](../ai-pricing.md#tax-on-prepaid-credit).

## Worked example: $10,000 of credit, one month of usage

A customer buys a commit: they pay $9,000, plus any tax, and get $10,000 of
credit, with no expiry. You also grant them $500 of promotional credit that expires on
December 31. Their USD blocks:

| Block | Kind | Amount | Expires |
|---|---|---|---|
| 1 | `commit` | $10,000.00 | never |
| 2 | `promotional` | $500.00 | December 31 |

In July they use $1,200.00 of tokens. The July invoice is $1,200.00, with
no tax: the tax was charged when the credit was bought. It is issued on
August 1 and spends credit in order:

1. Block 2 first, because it is promotional: $500.00. Nothing is left in
   it.
2. Then block 1: $1,200.00 − $500.00 = $700.00. $9,300.00 is left.

The invoice shows `credits_applied_cents` 120,000 and `amount_due_cents`
0, so it is paid and no card is charged. The customer's balance is now
$10,500.00 − $1,200.00 = $9,300.00.

If you void that July invoice later, its $1,200.00 goes back: $500.00 to
block 2, still expiring on December 31, and $700.00 to block 1.

## Your app's view: the live balance

The settled balance changes only when an invoice, grant, adjustment or
expiry is written. Usage not invoiced yet does not lower it. To know what a
customer can still spend right now, read the live balance:
`GET /v1/credits/balance/{customer_id}/live`. It subtracts the period's
usage not yet invoiced and what usage invoices still have to draw, and says
how far past zero the customer has gone. The gate gives the same figure.

To stop serving a customer whose credit has run out, see
[Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md).

## Webhooks

| Event | When |
|---|---|
| `credit.balance_low` | The live balance, in the currency the customer is invoiced in, falls below the low-balance threshold in your settings. Checked about once a minute, and sent once until the live balance is back at or above the threshold. With no threshold set, it is never sent. |
| `credit.balance_depleted` | A currency's settled balance reaches 0. |
| `credit.balance_recovered` | A currency's settled balance goes back above 0. |
| `credit.revoked` | A credit note revoked commit credit. |

`credit.balance_depleted` and `credit.balance_recovered` follow the settled
balance, so they can come weeks after the live balance reached 0. Home's
count of low credit balances, and `GET /v1/credits/balances?balance=low`,
follow the settled balance too. Use the events for top-up reminders, not to
stop usage:
[which balance each follows](../webhooks.md#which-balance-each-credit-event-follows).

More: every event, with an example message: [Webhook events](../api/webhook-events.md#credit-datacredit_balance).

**Next:** the payments that settle what credit does not cover:
[Payments](payments.md).
