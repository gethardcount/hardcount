# Usage with no price

Hardcount prices each usage event with the prices of the customer's plan. Usage
of a meter that no price of the plan takes is left off the invoice.
Back to the [runbook index](index.md).

## Symptom

| When | What you see |
|---|---|
| The event arrives | `billing_status: "no_price"` in the API's answer, and `hardcount_usage_unbilled_total{reason="no_price"}` rises |
| Any time after | Home's **Usage no price bills** card lists it, by plan, meter and labels, for the last 30 days |
| Within about two hours | The `usage.unpriced` webhook carries it, and again in each hour that more of it arrives ([event](../../api/webhook-events.md#usageunpriced)) |
| The invoice is built | `hardcount_usage_unpriced_quantity_total{mode}` rises, and the server logs a WARN `cycle: usage matched no price of its plan — not billed` |

- The answer is the API's response to the request that sent the event. A
  batch, a LiteLLM delivery and a release of
  [held usage](../../integrations/litellm.md#usage-for-a-customer-hardcount-does-not-know-yet)
  carry a `no_price` count instead.
- Usage of a meter the plan has no price for at all is `not_on_plan`. The
  invoice-time WARN and counter leave it out, and so does the customer
  usage call. Home's card lists it. The Fix below applies to it too: find its events with the
  usage-events call in [Check](#check).
- `mode` is `live` or `test`.
- The metric has no meter label. The WARN names the meter: it carries
  `meter_id`, `meter` (the meter's event name), `plan_id`, `quantity` and
  `subscription_id`. Its prefix is `cycle` or `cancel`.

Alert on `hardcount_usage_unpriced_quantity_total`: it counts usage that an
invoice left off. The first row is what Hardcount found when the event
arrived, an early sign and not a promise. An event with no
`billing_status` can still end up with no price.

## Why

The plan has prices for the meter, but none takes these events. A price
takes an event whose labels include every label of the price, so a common
cause is a new model name on an AI meter whose plan has prices for the
older models only.

- Hardcount builds and sends the invoice without that usage. It does not
  bill it later on its own.
- The counter adds the quantity once for each invoice built without it: the
  invoice at the period's end, or a cancel's final invoice.
- The counter resets when the process restarts.

## Check

Home's card, or `GET /v1/usage/unpriced`, gives each plan, meter and labels
with usage no price took in the last 30 days: the quantity, how many
customers sent it, and since when. It holds only events sent after the
upgrade that added it. For one invoice's usage, start from its WARN:

Take `meter_id`, `subscription_id` and `plan_id` from the WARN. The
subscription names the customer:
`curl -sS "$API/v1/subscriptions/<subscription_id>" -H "Authorization: Bearer $KEY" | jq '{customer_id, plan_id}'`.

```bash
PLAN=<plan_id>; CUSTOMER=<customer_id>; METER=<meter_id>
# The plan's prices, 100 a page (with more, add &offset=100, 200, ...),
# and the customer's usage no price took this period:
curl -sS "$API/v1/plans/$PLAN/prices?limit=100" -H "Authorization: Bearer $KEY" | jq '.data[] | {meter_id, dimension_match}'
curl -sS "$API/v1/customers/$CUSTOMER/usage" -H "Authorization: Bearer $KEY" \
  | jq '.meters[] | {event_name, no_price: [.prices[] | select(.no_price == true) | {plan_id, quantity}]}'
# Which label values have no price (e.g. the model name):
curl -sS "$API/v1/usage-events?customer_id=$CUSTOMER&meter_id=$METER" -H "Authorization: Bearer $KEY"
```

- Without `from` and `to`, the customer usage call covers the current
  period. A WARN at a period's end is about the period that just ended, so
  add `?from=<start>&to=<end>` of that period to see it.
- A customer whose plan ended has no current period: add `from` and `to`.
  The call then counts the ended plan's usage up to its end. See
  [Invoice timing and late usage](invoice-timing-late-usage.md) for details.
- The customer page shows the same "No price matches this usage — not
  billed" row.
- The WARN names no invoice. Match its `subscription_id` and log time with
  that subscription's invoice built at that time.

## Fix

1. **Add a price so usage from now on is billed:** **Add price** on the
   Home line opens the plan's dialog with the meter and labels filled in
   (on a tokens meter, type the rate per 1M tokens, as the plan's rate card
   shows it), or `POST /v1/plans/{id}/prices` with the meter and the labels of the
   usage, or with no labels to take every event of the meter that no other
   price takes. On a plan no one has subscribed to, the price applies at
   once. On a used plan, you choose: from now (`effective: from_now`),
   which takes events from the moment you save, or from each subscriber's
   next billing period. Usage before that is still not billed.
2. **Bill the usage that was left out.** Each WARN line gives the
   quantity one invoice left out: `quantity`, with its `subscription_id`
   and `meter`. For the period that is open now, wait until its invoice is
   built and use its line.
   - Bill every line of each invoice that is not voided. One exception: a
     line logged with the prefix `threshold`, by a release before migration
     00259, for a period that was still open at the upgrade. The period's
     own invoice (`cycle`) counts the same usage again, so bill it once.
   - `CENTS` is that quantity at the price you added in step 1, or at the
     price you meant to charge.
   - If the log is gone, read the quantity from the `no_price` row of the
     customer usage call over the period, with `FROM` and `TO` as in
     step 3 of
     [Usage is missing from a built invoice](invoice-timing-late-usage.md#usage-is-missing-from-a-built-invoice).
     It covers every invoice of the period together: subtract what you
     already billed from that period's WARN lines. The call prices at
     the prices of the subscription's current period: once the price from
     step 1 applies there, this usage shows on that price's row instead.

   Charge it as in steps 4 and 5 of
   [Usage is missing from a built invoice](invoice-timing-late-usage.md#usage-is-missing-from-a-built-invoice).
   `INVOICE` and `NUMBER` are the invoice that left the usage out. Use this
   memo and idempotency key there, with `N` counting only such charges
   for that invoice, so the late-usage steps never count this one as
   theirs:

   ```bash
   MEMO="Usage with no price on $NUMBER ($N)"; IDEMPOTENCY_KEY="no-price-$INVOICE-$N"
   ```

## Verify

From the next billing period, the customer's invoice carries a line for the
usage, and no new WARN names that meter.

Related: [ADR-130](../../adr/130-usage-prices-belong-to-the-plan.md).
