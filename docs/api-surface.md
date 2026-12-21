# The Hardcount API

The Hardcount API is how your code talks to Hardcount: you create customers, send
usage, and read invoices with plain HTTP requests and JSON. Everything the dashboard does
goes through the same API.

New to Hardcount? Start with [Send usage and get your first invoice](first-invoice.md).

## Make your first call

Every call needs three things:

- **The address** of your Hardcount server. After the
  [quick start](quick-start.md) it is `http://localhost:8080`. All routes
  start with `/v1/`.
- **An API key** in the header `Authorization: Bearer <key>`. Use a secret
  key from your server. A gateway that sends usage, such as LiteLLM, gets a
  usage-only key, which can also ask the gate and read a customer's live credit balance. See [Key types](api/authentication.md#key-types).
- **`Content-Type: application/json`** on calls that send a body.

Send an `Idempotency-Key` header on every `POST`, `PUT` and `PATCH` you may
retry. It is a unique ID, such as a UUID: make it once, and send it again on
each retry, so a retry cannot do the work twice. Usage events carry their own
key instead. See [Idempotency](api/idempotency.md).

Create a test customer. Put your own test key in place of
`hc_secret_test_…`:

```bash
export HARDCOUNT=http://localhost:8080
export HARDCOUNT_KEY=hc_secret_test_…

curl -s -X POST "$HARDCOUNT/v1/customers" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"external_id": "cust_123", "display_name": "Acme Inc"}'
```

**You see:** status `201` and the new customer as JSON, with an `id` such as
`hc_cus_…`. The `external_id` is your own ID for the customer.

For a worked sequence of calls, see [first invoice](first-invoice.md#steps).
The same two calls in curl, Node, Python and Go, with retries:
[Send usage and read a balance](api/two-calls.md).

## The full reference

This page covers the routes most integrations use. Every route, field and
status is in the OpenAPI file (a standard, machine-readable API
description):

- On a running install, the dashboard serves it:
  `http://localhost/openapi.yaml` with the Compose stack, or
  `http://localhost:5173/openapi.yaml` under `make dev`. The API itself, on
  `:8080`, does not. Open it in any OpenAPI viewer, or import it into
  Postman or Insomnia.
- In the repository: [`api/openapi.yaml`](../api/openapi.yaml).

There is no official SDK (client library) yet. Call the API with any HTTP
client, or generate a client from the OpenAPI file.

The rules every route shares have their own pages:

| Page | What it covers |
|---|---|
| [Authentication and keys](api/authentication.md) | The header, key types and modes, and the answers when a key is refused |
| [Errors](api/errors.md) | The error body, and every status and code with what to do |
| [Idempotency](api/idempotency.md) | Retrying a request without doing it twice |
| [Rate limits](api/rate-limits.md) | How many requests a minute, the headers, and the `429` |
| [Pagination](api/pagination.md) | `limit`, `offset` and `total` on list routes |
| [Timing and limits](api/timing-and-limits.md) | Every fixed time and size, such as when invoices are made |
| [Send usage and read a balance](api/two-calls.md) | Two calls in curl, Node, Python and Go |

The OpenAPI file's `info.version` is a date, not an API version you can pick:
see [Versioning](versioning.md#the-api-version).

## Lists

Every list route takes `limit` (1 to 100, default 50) and `offset`, and
answers `{"data": [...], "total": n}`. There is no cursor. The few lists that
stop at a row limit, or answer in one piece: [Pagination](api/pagination.md).

## Rate limits

By default, each API key may send 1,000 requests a minute, and 1,000 usage
requests a second. A request over the limit gets `429` and a `Retry-After`
header with the seconds to wait. Every limit and header:
[Rate limits](api/rate-limits.md).

## Core routes

### Usage

| Method | Path | What it does |
|---|---|---|
| `POST` | `/v1/usage-events` | Send one usage event, with dimensions (labels) and a decimal value |
| `POST` | `/v1/usage-events/batch` | Send up to 1000 events in one call |
| `POST` | `/v1/usage-events/backfill` | Send one past event (`timestamp` required) |
| `GET` | `/v1/usage-events/held` | LiteLLM usage held because its customer or meter did not exist yet |
| `POST` | `/v1/usage-events/held/release` | Record held usage for a customer, once per idempotency key |
| `POST` | `/v1/usage-events/held/discard` | Mark held usage as never to be billed |
| `GET` | `/v1/usage/unpriced` | Usage of the last 30 days that no price bills, one line per plan, meter and labels |
| `GET` | `/v1/customers/{id}/usage` | A customer's usage for the period, grouped by dimension |

One usage event:

```bash
curl -s -X POST "$HARDCOUNT/v1/usage-events" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "event_name": "tokens",
    "external_customer_id": "acme-1",
    "quantity": 1000000,
    "idempotency_key": "acme-1-call-8812:input",
    "dimensions": {"model": "claude-sonnet-4.5", "token_type": "input"}
  }'
```

- `event_name` picks the meter that counts the event.
- `external_customer_id` is your own ID for the customer, its `external_id`.
- `idempotency_key` names this one event; see
  [the retry rules](#sending-usage-safely).
- `dimensions` are labels; the plan's prices pick events by them.
- `timestamp` is optional: an RFC 3339 time, such as
  `2026-10-31T12:00:00Z`. Without it, the event gets the current time.

**You see:** status `201` and the stored event, with an `id` such as
`hc_evt_…`. The meter and the customer must exist first, or the event is
refused with `422`.

### Pricing

| Method | Path | What it does |
|---|---|---|
| `POST` | `/v1/recipes/{key}/instantiate` | Create a ready-made pricing setup (meter, prices and plan) in one call |
| `POST` | `/v1/recipes/{key}/plans` | Make another plan from a price list, at its own markup and providers |
| `POST` | `/v1/meters` | Create a meter (it adds up one kind of usage) |
| `POST` | `/v1/plans` | Create a plan, with its usage prices |
| `POST` | `/v1/plans/{id}/prices` | Add a price to a plan: a meter, the labels its events must carry, and a rate |
| `PATCH` | `/v1/plans/{id}/prices/{price_id}` | Change a price's rate |
| `GET` | `/v1/plans` | List plans, with their prices |
| `PATCH` | `/v1/plans/{id}` | Rename or archive a plan. With `default_for_new_customers`, make it the plan new customers start on |

**A price belongs to a plan.** Two plans can price one meter differently.
When an event fits more than one price of the plan, the price with the most
labels takes it. A price change applies:

- at once, on a plan no subscription has used;
- from each subscriber's next billing period, on a plan that has been used;
- from now, inside each subscriber's current period too, when you send
  `effective: from_now` (on a removal, `?effective=from_now`). Usage before
  the change keeps the old rate, and the invoice shows each rate on its own
  line;
- from the moment they join, for a subscriber who first joins the plan in a
  period after the change.

**A price bills quantity × `unit_amount_cents`,** which every price must
send. A request that sends `mode`, `tiers`, `package_size` or
`package_amount_cents`, the fields of graduated and package prices, which
are removed, is refused with 422 naming the field.

**Units.** A field named `*_cents` is in the currency's smallest unit, such
as cents for USD. A price you send is a decimal string with at most 12
decimal places: `"0.0003"` is $3.00 per million units. An invoice line
rounds to whole cents once. Provider costs, what an AI provider charges you
per token, follow the same rule: `unit_cost_cents` is US cents per token.
Usage events and the margin report give cost as `provider_cost_cents` and
`cost_cents`.

### Customers and subscriptions

A subscription is the record of a customer's plan. The customer's routes
set, move and end it.

| Method | Path | What it does |
|---|---|---|
| `POST` | `/v1/customers` | Create a customer, on the plan `plan_id` names or on the default plan |
| `GET` | `/v1/customers/{id}` | Read a customer, with their `plan_id` |
| `GET` | `/v1/customers?plan=none` | List the customers with no plan |
| `GET` | `/v1/customers?billing=failing` | List the customers whose plan's billing is failing |
| `GET` | `/v1/customers?external_id=…` | Find a customer by your own ID |
| `POST` | `/v1/customers/{id}/plan` | Move a customer to the plan `plan_id` names now, or give one to a customer with none |
| `DELETE` | `/v1/customers/{id}/plan` | End a customer's plan now |
| `GET` | `/v1/subscriptions/{id}` | Read a subscription, with its plan |
| `POST` | `/v1/subscriptions/{id}/retry-billing` | Clear a billing failure (an ended period that could not be invoiced) and bill now |
| `GET` | `/v1/subscriptions?billing=failing` | List subscriptions whose billing is failing |

A move or end of a customer's plan, and archiving a customer, first bill any period that has already ended, then bill the usage so far
on a final invoice. If that period cannot be billed, the call returns `409`
with code `unbilled_period`. None changes an invoice that already exists.

### Invoices and billing

| Method | Path | What it does |
|---|---|---|
| `GET` | `/v1/invoices` | List invoices |
| `GET` | `/v1/invoices/{id}` | Read an invoice (under `invoice`) and its `line_items` |
| `GET` | `/v1/invoices/{id}/pdf` | Download an invoice as a PDF |
| `POST` | `/v1/invoices` | Create a one-off invoice as a draft. One line with `commit_granted_cents` makes it a top-up, the invoice that sells prepaid credit ([guide](guides/sell-prepaid-credit.md)) |
| `POST` | `/v1/invoices/{id}/collect` | Collect now: a usage invoice from the customer's credit, an invoice you made or a top-up from their saved card |
| `POST` | `/v1/invoices/{id}/send` | Email it to the customer, with a link to the invoice's page. On an invoice you make, they can pay there; a usage invoice's page has no Pay button, because credit pays it |
| `POST` | `/v1/invoices/{id}/record-payment` | Record a payment made outside Hardcount |
| `POST` | `/v1/invoices/{id}/void` | Void it |
| `POST` | `/v1/billing/run` | Bill this account's subscriptions that are due now |
| `POST` | `/v1/invoices/create_preview` | Preview the next invoice without creating it |

`/v1/billing/run` bills what the hourly run would: periods whose grace
period has passed. The grace period (`INVOICE_GRACE_PERIOD`, 1 hour by
default) is the wait after a period ends. The run skips subscriptions
waiting after a failed billing attempt. It also skips parked ones: a parked
subscription is set aside after eight failed billing attempts, until someone
retries it with `retry-billing`. It answers 206 when some subscriptions
could not be billed.

### Credits and refunds

| Method | Path | What it does |
|---|---|---|
| `POST` | `/v1/credit-notes` | Record a refund made in Stripe as a credit note (`stripe_refund_id`). The note is issued at once |
| `POST` | `/v1/invoices/{id}/unused-credit/refund` | Refund a paid top-up's unused credit with a credit note, issued at once. `GET /v1/invoices/{id}/unused-credit` says what it would do |
| `POST` | `/v1/credits/grant` | Give a customer prepaid credit in one currency. It pays only usage invoices in that currency |
| `GET` | `/v1/credits/balance/{customer_id}` | The settled balance, one per currency: changes when an invoice, grant, adjustment or expiry is written |
| `GET` | `/v1/gate` | Whether to serve a customer, by your own ID: the read a gateway makes before a call |
| `GET` | `/v1/credits/balance/{customer_id}/live` | The balance you can spend now, per currency: settled, without expired grants, minus what usage invoices still have to draw and usage not yet invoiced. The gate's figure, with its parts. Poll it and cache it. |

To stop serving a customer when credit runs out, ask the gate. See
[Stop usage when credit runs out](stop-usage-when-credit-runs-out.md).

### Webhooks

| Method | Path | What it does |
|---|---|---|
| `POST` | `/v1/webhook-endpoints/endpoints` | Register a URL in your app that Hardcount calls when something happens. See [Webhooks](webhooks.md). |

## Sending usage safely

A response that is not `2xx` means this request recorded nothing. Retry the
same request, with the same events.

Give every event its own `idempotency_key`. Pick it once, and send the same
key on every retry of that event. Hardcount stores one event per key, forever,
so a retry is never counted twice. An event without a key is refused with
`422`. The usage routes ignore the `Idempotency-Key` header. The full rules,
and what a repeated key answers:
[Idempotency](api/idempotency.md#usage-events-the-idempotency_key-field).

**Send `quantity` on every event.** It is a JSON number (`5`), or a string
that holds one (`"5.5"`, for exact decimals). It has at most 12 decimal
places, is under 10^26, and is at most 100 characters long. A negative value
is a correction, which a usage-only key cannot send. An event with no
`quantity`, or with a value that breaks these rules, is refused with `422`
and `param: quantity`.

**No text in an event can hold a NUL character** (`\u0000`). An event with
one in its `idempotency_key`, `external_customer_id`, `event_name` or
`dimensions` is refused with `422` on that field.

The event's `dimensions` pick its price. `properties` is the old name for
`dimensions`: an event whose `properties` has a key is refused, and `null`
or `{}` is ignored.

### What Hardcount found when the event arrived

Hardcount stores every valid event. The answer to the request that stored it
can carry a `billing_status`: what Hardcount found when the event arrived. Hardcount checked
the event against the customer's subscriptions, the plans and prices in
force, and the invoices already built at that moment. A status that is
present was true at that moment:

| `billing_status` | What Hardcount found | What to do |
|---|---|---|
| `after_close` | The event's time is already invoiced (see Late usage below). | To charge for it, take it from the customer's credit or put it on an invoice you make ([late usage](concepts/usage-events.md#late-usage)). A price added to a plan does not bill it. |
| `not_on_plan` | A billing period not invoiced yet holds the event's time, but its plan has no price for the meter. | To bill later usage, add a price for the meter to the plan, or move the customer to a plan that has one. Check the invoice before you bill this event by hand. |
| `outside_subscription` | No active subscription of the customer bills the event's time. For example, there is none, or the time is before one starts, or after one ends. | Check the event's customer and timestamp. |
| `no_price` | The plan that bills the event's time prices the meter, but no price of it takes the event's `dimensions`. A price takes an event whose dimensions include all of the price's `dimension_match` labels. A price's labels are text, so a number or a true/false value in the event never matches: the number `1` does not match `"1"`. Send dimension values as strings. | Add a price for those dimensions to bill later usage. Check the invoice before you bill this event by hand. |

No `billing_status` means Hardcount found no reason then. It is not a promise
that the event will be billed.

- Hardcount checks only the customer's current billing periods. Time after a
  period end whose invoice is not built yet is not checked.
- A later change can change the outcome either way: a plan set, moved or
  ended, or a price added.
- The invoice is the final answer.

A present status can be wrong in four cases:

- A price change began saving before a billing period started, and
  finished after this request read the prices.
- A subscription change was saved while this request was running.
- A price change from now began saving before this request read the
  prices, finished after it, and the event's time is after the change.
- A price change from now was saved after this request read the prices,
  and the event's time is after the change. An event can be timed at most
  5 minutes ahead.

A LiteLLM delivery reads the subscriptions once, so the second case covers
the whole delivery. A batch or a LiteLLM delivery reads the prices once,
so the last two cases can cover every event of the request they fit.

Where it is sent:

- The single and backfill 201 carry it. `POST /v1/usage-events/batch`
  returns `results[i]` for each event, in the order sent: `status`
  (`ingested` or `deduplicated`) and `billing_status`, plus a count of
  each status.
- The LiteLLM answer counts each status, and the held-usage release counts
  `no_price` and `not_on_plan`. These counts follow the same rules as
  `billing_status`.
- A replay of the single or backfill call answers the `billing_status`
  stored when the event was first written. An event stored by a release
  before this one has none. A deduplicated batch row and a read never
  carry it.

### Late usage

An event counts toward the billing period its `timestamp` falls in.

- Hardcount builds a period's invoice on the first scheduled billing run
  after `INVOICE_GRACE_PERIOD` (default 1 hour) has passed since the period
  ended. The run starts every hour, so the invoice appears 1 to 2 hours after
  the period ends ([timing](api/timing-and-limits.md#when-invoices-are-made)).
  An event that arrives before the invoice is built is on it.
- After that, the invoice does not change. A later event for that period is
  stored, but it is not added to that invoice or to any later one. The
  answer says so: `billing_status: "after_close"` on the event's 201
  (single and backfill), and an `after_close` count on a batch or a
  LiteLLM delivery. A replay of the single or backfill call carries it too.
  What no `billing_status`
  means is [above](#what-hardcount-found-when-the-event-arrived).
- To charge for it, take it from the customer's credit:
  `POST /v1/credits/adjust` with a negative `amount_cents`, which appears
  on no invoice. Or make an invoice: `POST /v1/invoices` with a line, then
  `POST /v1/invoices/{id}/finalize`. It is taxed and charged to the saved
  card or emailed, and credit never pays it
  ([which to use](concepts/usage-events.md#late-usage)).
- These actions build the invoice of an ended period at once, with no grace
  period, whether they come through the API or the dashboard (**End plan**,
  **Move**, **Retry billing** on the customer's page):
  - a move or end of a customer's plan, and an archive;
  - `retry-billing`.

The metric `hardcount_usage_unbilled_total{reason, origin}` counts the events
answered with each `billing_status` (`reason="after_close"` for late usage).
Usage on a canceled subscription is answered `outside_subscription`, not
`after_close`, or `not_on_plan` when another subscription's open period
holds that time without pricing the meter. An event before a
subscription's current period is `after_close` whatever plan it is on now:
adding a price to a plan never bills it. `hardcount_usage_late_event_total`
counts events, not sent through the backfill route, whose `timestamp` is
more than 24 hours older than their arrival. It does not say whether an
event missed an invoice.

## Errors

An error answers with a status and a JSON body,
`{"error": {"type", "code", "message", "request_id", "param"}}`. Read `code`
in your code; `message` is for people. Every answer has a
`Hardcount-Request-Id` header: look it up in your Hardcount server's logs to
see what happened to the request. Every status and code, and what to do about
each: [Errors](api/errors.md).

## Routes you do not call yourself

The OpenAPI file lists these too, but your code does not need them:

- `GET /health`, `GET /health/ready` and `/metrics`, for load balancers
  and Prometheus.
- The data behind the hosted invoice page and the public cost dashboard
  (`/v1/public/invoices/*`, `/v1/public/cost-dashboard/*`). Share the
  page link instead.
- The inbound webhook that Stripe calls
  (`/v1/webhooks/stripe/{endpoint_id}`).

**Next:** let your app react when an invoice is paid or a payment fails: [Webhooks](webhooks.md).
