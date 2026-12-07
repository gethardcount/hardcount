# Subscriptions

A subscription puts a customer on a plan and bills it period after period. This page covers its statuses, what changes them, how
billing periods are dated, how to move a customer to another plan, and what
happens when the subscription is canceled or the customer archived.

A subscription holds one plan, set when it is created (`plan_id`). Its
usage is billed by the plan's prices at the end of each period. A customer
has one active subscription at a time: a second create answers
`409 customer_has_plan`. To bill a customer for more meters, move them to a
plan that prices them ([Another plan](#another-plan)).

## Statuses

| Status | What it means | What you do |
|---|---|---|
| `active` | Billing, period after period. | Nothing. |
| `canceled` | Ended. It never bills again, and it cannot be restarted. | Create a new subscription to bill the customer again. |

A subscription starts when it is created, so there is no status for one
that is set up now and billed later. Create the subscription when it should
bill. Its first invoice is made when its first period ends.

## What changes a subscription

The routes are under `/v1/subscriptions`, except those on the customer.
Each change sends a
[webhook](../api/webhook-events.md#subscriptions-datasubscription).

| From | Caused by | Webhook | To |
|---|---|---|---|
| (new) | `POST /` | `subscription.created` | `active` |
| (new) | `POST /v1/customers` with a plan ([below](#a-plan-from-the-customer-create)) | `subscription.created` | `active` |
| (new) | `POST /v1/customers/{id}/plan` on a customer with none | `subscription.created` | `active` |
| `active` | `POST /v1/customers/{id}/plan` with another plan ([below](#another-plan)) | `subscription.canceled`, then `subscription.created` for the new one | `canceled` |
| `active` | `POST /{id}/cancel`, `DELETE /v1/customers/{id}/plan`, or archiving the customer | `subscription.canceled` | `canceled` |

A subscription bills whether or not the customer has saved a card. Its
invoices are paid from the customer's prepaid credit, never charged to a card
([usage invoices](payments.md#usage-invoices)). Once email is set up, the
customer is emailed each one that credit does not cover.

## A plan from the customer create

`POST /v1/customers` puts the new customer on a plan in the same
transaction: the plan `plan_id` names, or else the mode's default plan. The
plan is a subscription named after it, with its own ID as its `code`, and its
first period starts as any subscription's does. A plan that is archived, or
not in the account and mode, is refused, and no customer is created. With
no default plan and no `plan_id`, the customer starts with no plan: their
usage is recorded and not billed, and Home counts them.

Each mode has at most one default plan, and only an active one. Make a plan
the default with **Give new customers this plan** on its page, with
`default_for_new_customers` on `PATCH /v1/plans/{id}`, or when you install a
recipe. It takes the role from the plan that had it. The default plan
cannot be archived: give the role to another plan first.

## Billing periods

A billing period is the stretch of time one invoice covers. It includes its
start and not its end. Periods start and end at midnight in your account's
billing timezone (a setting, UTC unless you change it).

A period ends on the 1st of a month. A subscription that starts on June 18
has a short first period, June 18 to July 1, then July 1 to August 1, and
so on. A period that an earlier release opened may end on another day; the
period after it runs to the next 1st.

## Another plan

`POST /v1/customers/{id}/plan` with `plan_id` moves the customer now, in one
transaction. Their subscription ends as a [cancel](#cancel) ends it: the
usage so far is billed on a final invoice at the old plan's prices, paid
from credit. A subscription on the new plan starts, named after it. Its
first period runs from 00:00 today, in the billing timezone, to the 1st,
and it bills usage from the move, so the usage before the move is billed
once, on the final invoice. A meter only the new plan prices is billed from
00:00 today. The answer is the customer, with `final_invoice_id` when the
old plan had usage to bill.

The same route puts a customer with no plan on one. That plan bills their
usage from 00:00 today, or from the end of a plan of theirs that ended
today. A move to the plan the customer has changes nothing, even when that
plan is archived. A move is refused with `409 invalid_state` for an
archived customer or an archived plan, and for a plan billed in another
currency than the customer's billing profile; with `409 unbilled_period`
as a cancel is.

`DELETE /v1/customers/{id}/plan` ends the plan and keeps the customer. The
usage so far is billed on a final invoice. Their usage after it is recorded
and not billed, unless they get a plan again the same day: that plan bills
it from the end. On a customer with no plan it changes nothing.

## Archive a customer

Archiving a customer (`status: archived` on `PATCH /v1/customers/{id}`)
ends their plan in the same transaction, as `DELETE /v1/customers/{id}/plan`
does. Their unpaid invoices stay owed. An archived customer cannot be put on
a plan, and restoring them (`status: active`) gives no plan back.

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
