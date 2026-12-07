# Subscriptions

A subscription puts a customer on a plan and bills it period after period. This page covers its statuses, what changes them, how
billing periods are dated, how to move a customer to another plan, and what
happens when the subscription is canceled.

A subscription holds one plan, set when it is created (`plan_id`). Its
usage is billed by the plan's prices at the end of each period. A customer
has one active subscription at a time: a second create answers
`409 customer_has_plan`. To bill a customer for more meters, put them on a
plan that prices them: cancel the subscription, then create one on that
plan.

## Statuses

| Status | What it means | What you do |
|---|---|---|
| `active` | Billing, period after period. | Nothing. |
| `canceled` | Ended. It never bills again, and it cannot be restarted. | Create a new subscription to bill the customer again. |

A subscription starts when it is created, so there is no status for one
that is set up now and billed later. Create the subscription when it should
bill. Its first invoice is made when its first period ends.

## What changes a subscription

All the routes are under `/v1/subscriptions`. Each change sends a
[webhook](../api/webhook-events.md#subscriptions-datasubscription).

| From | Caused by | Webhook | To |
|---|---|---|---|
| (new) | `POST /` | `subscription.created` | `active` |
| `active` | `POST /{id}/cancel` | `subscription.canceled` | `canceled` |

A subscription bills whether or not the customer has saved a card. Its
invoices are paid from the customer's prepaid credit, never charged to a card
([usage invoices](payments.md#usage-invoices)). Once email is set up, the
customer is emailed each one that credit does not cover.

## Billing periods

A billing period is the stretch of time one invoice covers. It includes its
start and not its end. Periods start and end at midnight in your account's
billing timezone (a setting, UTC unless you change it).

A period ends on the 1st of a month. A subscription that starts on June 18
has a short first period, June 18 to July 1, then July 1 to August 1, and
so on. A period that an earlier release opened may end on another day; the
period after it runs to the next 1st.

## Another plan

A subscription keeps its plan. To move a customer to another plan, cancel
the subscription now (see [Cancel](#cancel)), which bills the usage so far,
and create a new subscription on the other plan.

## Cancel

`POST /v1/subscriptions/{id}/cancel` ends the subscription now. Hardcount
makes a final invoice for the usage of the part of the period so far. It
collects that invoice like any other.

- The cancel changes no invoice that already exists: an unpaid one stays
  owed, and a draft stays a draft until it is
  finalized.
- To give money back, grant credit with `POST /v1/credits/grant`: a
  subscription's invoices are paid from credit
  ([Usage invoices](payments.md#usage-invoices)).

A cancel first bills any period that has already ended, as the billing run
would have. If that period cannot be billed, the cancel is refused with
`409 unbilled_period`, and nothing changes.

**Next:** the invoice a period becomes: [Invoices](invoices.md).
More: every route and field is in the [API reference](../api-surface.md).
