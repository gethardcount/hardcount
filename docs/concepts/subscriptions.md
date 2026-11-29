# Subscriptions

A subscription puts a customer on one or more plans and bills them period
after period. This page covers its statuses, what changes them, how
billing periods are dated, and what happens when the plan changes, the
subscription is canceled, or collection is paused.

A subscription holds items, set when it is created. Each item is a plan
and a quantity, such as 3 seats of "Team". The quantity multiplies the
plan's base fee. Usage is billed by the plan's prices, whatever the
quantity.

## Statuses

| Status | What it means | What you do |
|---|---|---|
| `active` | Billing, period after period. | Nothing. |
| `canceled` | Ended. It never bills again, and it cannot be restarted. | Create a new subscription to bill the customer again. |

A subscription starts when it is created, so there is no status for one
that is set up now and billed later. Create the subscription when it should
bill. A plan billed in advance is invoiced when the subscription is
created.

Paused collection is not a status. A subscription whose collection is
paused stays `active` and keeps making invoices; see
[Pause collection](#pause-collection).

## What changes a subscription

All the routes are under `/v1/subscriptions`. Each change sends a
[webhook](../api/webhook-events.md#subscriptions-datasubscription).

| From | Caused by | Webhook | To |
|---|---|---|---|
| (new) | `POST /` | `subscription.created` | `active` |
| `active` | `POST /{id}/cancel` | `subscription.canceled` | `canceled` |
| `active` | `POST /{id}/schedule-cancel` | `subscription.cancel_scheduled` | no change yet |
| `active` | Hardcount, when the period a cancel is scheduled for ends | `subscription.canceled` | `canceled` |
| `active` | `DELETE /{id}/scheduled-cancel` | `subscription.cancel_cleared` | no change |
| `active` | Hardcount, when the payment retries for an unpaid invoice (dunning) run out and the dunning policy says cancel | `subscription.canceled` | `canceled` |

A subscription bills whether or not the customer has saved a card. Its
first invoice is collected like any other. Once email is set up, a customer
with no card gets an email:

- with a link to add a card, when Stripe is connected and
  `PAYMENT_UPDATE_URL` and `PAYMENT_UPDATE_RETURN_URL` are set;
- with the invoice itself, when Stripe is not connected.

With Stripe connected and either address unset, the first email is
the reminder of the first payment retry, which asks the customer to pay
the invoice.

## Billing periods

A billing period is the stretch of time one invoice covers. It includes its
start and not its end. Periods start and end at midnight in your account's
billing timezone (a setting, UTC unless you change it).

A plan bills monthly or yearly. `billing_time` on the subscription sets the
day monthly periods start on:

- **`calendar`, the default:** the 1st of each month. A subscription that
  starts on June 18 has a short first period, June 18 to July 1, then
  July 1 to August 1, and so on.
- **`anniversary`:** the day the subscription started. A subscription that
  starts on June 18 bills June 18 to July 18, then July 18 to August 18.

Yearly plans always bill on the anniversary.

When the start day does not exist in a month, the period starts on that
month's last day, and goes back to the start day when it can. A
subscription that starts on January 31, on anniversary billing, bills:

| Period | Start | End |
|---|---|---|
| 1 | January 31 | February 28 (February 29 in a leap year) |
| 2 | February 28 | March 31 |
| 3 | March 31 | April 30 |
| 4 | April 30 | May 31 |

## Plan changes

A subscription's items are set when it is created. To move an item to
another plan, send
`PATCH /v1/subscriptions/{id}/items/{itemID}` with
`{"new_plan_id": "hc_pln_…"}`. The change applies at the end of the
current period:

- Hardcount sends `subscription.pending_change.scheduled`, and the item
  shows the new plan in `pending_plan_id`.
- When the period ends, Hardcount bills it on the item's current plan,
  then moves the item and sends `subscription.pending_change.applied`.
  The next period is billed on the new plan.
- Cancel the change before then with
  `DELETE /v1/subscriptions/{id}/items/{itemID}/pending-change`.

Nothing is charged or credited when you schedule the change, so no money
moves in the middle of a period.

To move a customer to another plan now, cancel the subscription now (see
[Cancel](#cancel)), which bills the usage so far, and create a new
subscription on the other plan.

## Cancel

- **Now:** `POST /v1/subscriptions/{id}/cancel`. Hardcount makes a final
  invoice for the part of the period so far: usage, and a base fee billed
  in arrears for those days. It collects that invoice like any other.
  - A base fee billed in advance is kept, paid or not. The cancel changes
    no invoice that already exists: an unpaid one stays owed and its
    payment retries go on, and a draft stays a draft until it is finalized.
  - To give money back, issue a credit note on the invoice, or grant
    credit with `POST /v1/credits/grant`.
- **At the end of the period:** `POST /v1/subscriptions/{id}/schedule-cancel`,
  with no body. Until then the subscription bills as usual. The period's
  invoice is its last: it bills the period as usual, and a base fee billed
  in advance is not billed for the next period. The customer gave notice,
  and what they paid for the period is used up.
  - `DELETE /v1/subscriptions/{id}/scheduled-cancel` undoes it, until the
    period ends.
  - A body is refused with `422`.

## Pause collection

`PUT /v1/subscriptions/{id}/pause-collection` with
`{"behavior": "keep_as_draft"}` pauses collection. The subscription keeps
its periods, and each new invoice stays a draft: not issued, not charged
and with no payment retries. Add `"resumes_at"` to end the pause at a set
time.

- `DELETE /v1/subscriptions/{id}/pause-collection` resumes it. Invoices of
  periods that ended while paused stay drafts: finalize or void each one
  yourself.
- A pause does not stop the retries of an invoice issued before it. Void
  or write off that invoice to stop them.
- Dunning, Hardcount's payment retries for an unpaid invoice, can pause
  collection as its final action
  ([Payments](payments.md#retries-dunning)). That pause ends by itself
  when the customer pays the invoice.

`GET /v1/subscriptions?collection=paused` lists paused subscriptions.

## Before a change: the ended period is billed first

Each change above first bills any period that has already ended, then
applies the change. If that period cannot be billed, the change is refused
with `409 unbilled_period`, and nothing changes.

A cancel now never bills a fee in advance for a period it ends. When it
finds an ended period not billed yet, and the subscription's plans bill a
base fee in advance, the cancel takes effect at the end of that period: the
period is billed, the subscription is canceled at its end (`canceled_at`),
and no fee is billed for the next period. Usage after that end is not
billed, as for any cancel at the period's end. Hardcount sends
`subscription.cancel_scheduled`, then `subscription.canceled` with
`canceled_by` `schedule`. With plans billed in arrears, the ended period is
billed and the cancel takes effect now, as above.

**Next:** the invoice a period becomes: [Invoices](invoices.md).
More: every route and field is in the [API reference](../api-surface.md).
