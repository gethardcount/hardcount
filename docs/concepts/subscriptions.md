# Subscriptions

A subscription is the record of a customer's plan: it bills the plan period
after period. This page covers how a customer gets a plan, moves to another
or ends it, how billing periods are dated, and what archiving a customer
does.

A subscription holds one plan (`plan_id`). Its usage is billed by the
plan's prices at the end of each period. A customer has one active
subscription at a time. You do not create or cancel one yourself: the
customer's routes do, below, and `GET /v1/subscriptions` lists them. To
bill a customer for more meters, move them to a plan that prices them
([Another plan](#another-plan)).

## Statuses

| Status | What it means | What you do |
|---|---|---|
| `active` | Billing, period after period. | Nothing. |
| `canceled` | Ended: the customer moved to another plan, their plan ended, or they were archived. It never bills again. | Put the customer on a plan again to bill them. |

A plan starts when the customer is put on it, so there is no status for one
that is set up now and billed later. Put the customer on the plan when it
should bill. Its first invoice is made when its first period ends.

## What changes a subscription

Each change sends a
[webhook](../api/webhook-events.md#subscriptions-datasubscription).

| From | Caused by | Webhook | To |
|---|---|---|---|
| (new) | `POST /v1/customers` with a plan ([below](#a-plan-from-the-customer-create)) | `subscription.created` | `active` |
| (new) | `POST /v1/customers/{id}/plan` on a customer with none | `subscription.created` | `active` |
| `active` | `POST /v1/customers/{id}/plan` with another plan ([below](#another-plan)) | `subscription.canceled`, then `subscription.created` for the new one | `canceled` |
| `active` | `DELETE /v1/customers/{id}/plan` ([below](#end-a-plan)), or archiving the customer | `subscription.canceled` | `canceled` |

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
`default_for_new_customers` on `PATCH /v1/plans/{id}`, or when you make a
plan from a price list. It takes the role from the plan that had it. The default plan
cannot be archived: give the role to another plan first.

## Billing periods

A billing period is the stretch of time one invoice covers. It includes its
start and not its end. Periods start and end at midnight in your account's
billing timezone (a setting, UTC unless you change it).

A period ends on the 1st of a month. A subscription that starts on June 18
has a short first period, June 18 to July 1, then July 1 to August 1, and
so on. Its plan bills usage from the instant it starts: a plan set at 14:13
on June 18 bills the usage from 14:13, though its first period is shown
from 00:00. Usage from before then is not billed by this plan. A period
that an earlier release opened may end on another day; the period after it
runs to the next 1st.

## Another plan

`POST /v1/customers/{id}/plan` with `plan_id` moves the customer now, in one
transaction. Their plan ends as [End a plan](#end-a-plan) says: the usage
so far is billed on a final invoice at the old plan's prices, paid from
credit. A subscription on the new plan starts, named after it. Its
first period runs from 00:00 today, in the billing timezone, to the 1st,
and it bills usage from the move. So the usage before the move is billed
once, on the final invoice, and only for the meters the old plan priced.
The answer is the customer, with `final_invoice_id` when the
old plan had usage to bill.

The same route puts a customer with no plan on one. That plan bills their
usage from the instant it starts. Their usage from before then is not
billed: to charge for it, see [late usage](usage-events.md#late-usage). A
move to the plan the customer has changes nothing, even when that
plan is archived. A move is refused with `409 invalid_state` for an
archived customer or an archived plan, and for a plan billed in another
currency than the customer's billing profile; and with
`409 unbilled_period` as an end is.

Usage stamped before a move, an end or an archive that arrives after it is
recorded and billed on no invoice: the final invoice was written at the
change, and a new plan bills from when it started. Its answer says
`outside_subscription`. A gateway that reports every few seconds, as
LiteLLM does, can leave the last seconds of calls this way. To avoid it,
make the change while the customer is quiet. To charge for such calls, see
[late usage](usage-events.md#late-usage).

## End a plan

`DELETE /v1/customers/{id}/plan`, or **End plan** on the customer's page,
ends the plan now and keeps the customer.
Hardcount makes a final invoice for the usage of the part of the period so
far, and collects it like any other. Their usage after it is recorded and
not billed, also when they get a plan again: a plan bills usage from the
instant it starts. On a customer with no plan it changes nothing.

- The end changes no invoice that already exists: an unpaid one stays
  owed, and a draft stays a draft until it is finalized.
- To give money back, grant credit with `POST /v1/credits/grant`: a
  plan's invoices are paid from credit
  ([Usage invoices](payments.md#usage-invoices)).

An end first bills any period that has already ended, as the billing run
would have. If that period cannot be billed, the end is refused with
`409 unbilled_period`, and nothing changes. A move and an archive do the
same.

## Archive a customer

Archiving a customer (`status: archived` on `PATCH /v1/customers/{id}`)
ends their plan in the same transaction, as [End a plan](#end-a-plan)
says. Their unpaid invoices stay owed, and usage that arrives after it is
not billed, as [Another plan](#another-plan) says of late usage. An
archived customer cannot be put on a plan, and restoring them
(`status: active`) gives no plan back.

**Next:** the invoice a period becomes: [Invoices](invoices.md).
More: every route and field is in the [API reference](../api-surface.md).
