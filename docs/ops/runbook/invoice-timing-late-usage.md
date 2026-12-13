# Invoice timing and late usage

Hardcount builds a period's invoice only after a short wait, the invoice
grace period (`INVOICE_GRACE_PERIOD`, 1 hour by default), so usage that
arrives a little late still counts. Once built, an invoice never changes.
Usage for that period that arrives later is stored, and Hardcount never
bills it on its own. This page is for an invoice that is not built yet, or
usage missing from a built one. Its commands use `API` and `KEY` from
[Before you start](index.md#before-you-start).

## The invoice is not built yet

**Why:** the billing run is Hardcount's scheduled job that builds the
invoices that are due. Its first run after the grace period ends builds the
invoice ([how long that takes](../../api/timing-and-limits.md#when-invoices-are-made)).

- The same wait applies to `POST /v1/billing/run`, a billing run you start
  by hand.
- These build the invoice at once, with no grace: a move or end of the
  customer's plan, an archive, and
  `POST /v1/subscriptions/{id}/retry-billing` on a subscription whose
  billing is failing. Usage still on its way then misses it.
- The invoice is still dated at the period end. Its webhook and its use of
  prepaid credit come when it is built.

**Check:**

```bash
SUB=<subscription id>
curl -sS "$API/v1/subscriptions/$SUB" -H "Authorization: Bearer $KEY" \
  | jq '{status, current_billing_period_end, billing_failure}'
# The setting in force is logged at boot, in nanoseconds (3600000000000 = 1 hour):
#   {"msg":"invoice grace period","invoice_grace_period":3600000000000,...}
```

The subscription is due once `current_billing_period_end` is at least
`INVOICE_GRACE_PERIOD` in the past.
`billing_failure` is set when an attempt to bill it failed.

**Fix:**

- **Not due yet:** wait for the grace period and the next billing run.
- **Due, with a `billing_failure`:** go to [Billing failing](billing-failing.md).
- **Due, with no `billing_failure`:** go to
  [A subscription is due but not billed](background-job-stuck.md#a-subscription-is-due-but-not-billed).
- **A test needs a period closed right after it ends:** run a test server
  with `INVOICE_GRACE_PERIOD=0`. The setting applies to every
  subscription. `retry-billing` refuses a subscription whose billing is not
  failing, so it cannot close a healthy one early.

**Verify:** the check above shows `current_billing_period_end` has moved on
one period, and the invoice exists, dated at the end of the period it bills.

## Usage is missing from a built invoice

**Why:** a built invoice never changes. An event stamped inside its period
that arrives later is stored, and Hardcount never bills it. To charge for
it, take it from the customer's credit or put it on an invoice you make.

- Hardcount flags such an event. The API's answer to the request that sent
  it carries `billing_status: "after_close"`, and the answer to a batch or
  a LiteLLM delivery has an `after_close` count.
  `hardcount_usage_unbilled_total{reason="after_close"}` counts it (the
  counter only grows), and a WARN line in Hardcount's log names its
  customer, meter and time. There is no list of such events yet.
- The flag says only that the period was invoiced. It does not check that
  the plan priced the event's meter.
- Usage on an ended subscription is not flagged `after_close`, even for
  a period that was invoiced: it counts as `outside_subscription`. The
  steps below find it too.

**Check:** `METRICS_TOKEN` is the token your server asks for on `/metrics`
([Settings](../../settings.md)). On Docker Compose, Hardcount's log is
`docker compose logs hardcount-api`.

```bash
# How many events arrived after their period's invoice, one line per origin (api or backfill):
curl -sS "$API/metrics" -H "Authorization: Bearer $METRICS_TOKEN" | grep '^hardcount_usage_unbilled_total{' | grep 'reason="after_close"'
# Which ones: the WARN line per event.
#   {"level":"WARN","msg":"usage event arrived after its period was invoiced — stored, billed on no invoice","customer_id":...,"meter_id":...,"timestamp":...}
```

**Fix:** work out the difference once, then charge it one of two ways
(step 4):

- **From their credit,** when they hold enough. It appears on no invoice
  and carries no tax: the credit was taxed when it was bought.
- **On an invoice you make,** when their credit is short or you want an
  invoice for it. It is taxed when you finalize it, and charged to the saved
  card or emailed for them to pay. Credit never pays it.

`PLAN` in step 3 is the plan of the subscription the period belongs to.

1. **List the customer's invoices and credit adjustments,** and keep the
   invoices that are not voided:
   - the period's own invoice: the one built when the period ended. On a
     plan billed in advance before the upgrade from v0.12.0, it carries the
     next period's dates;
   - any charge step 4 made for this period: an invoice you made
     (`billing_reason` `manual`) whose memo starts `Late usage for` and the
     period's invoice number, or an adjustment whose description starts the
     same. Keep also one you know charged this usage. Never keep one made on
     another page, such as for
     [usage with no price](usage-with-no-price.md): that usage is not part
     of the step 3 total.

   If step 4 made a draft before, finalize that draft (step 5) rather than
   make another. If the period also has an invoice with `billing_reason`
   `threshold`, voided or not, see
   [A period with a `threshold` invoice](#a-period-with-a-threshold-invoice).

   ```bash
   CUSTOMER=<customer id>
   # With more than 100 invoices, add &offset=100, 200, ...
   curl -sS "$API/v1/invoices?customer_id=$CUSTOMER&limit=100" -H "Authorization: Bearer $KEY" \
     | jq -c '.data[] | {id, invoice_number, status, billing_reason, billing_period_start, billing_period_end, currency, memo, tax_inclusive, subtotal_cents, total_amount_cents, created_at, voided_at}'
   # Adjustments step 4 made. With more than 100, add &offset=100, 200, ...
   curl -sS "$API/v1/credits/ledger/$CUSTOMER?entry_type=adjustment&limit=100" -H "Authorization: Bearer $KEY" \
     | jq -c '.data[] | select(.description | startswith("Late usage for")) | {id, currency, amount_cents, description, created_at}'
   ```

   If the period's own invoice is not there, read the subscription with the
   check in [The invoice is not built yet](#the-invoice-is-not-built-yet):
   - **Its current period still holds the usage:** the invoice is not
     built yet. Stop, and come back once it is. It bills this usage.
   - **Its current period starts after the usage:** the period ended with
     nothing to bill, so it has no invoice. Go on. Step 3 takes the
     period's start and end, and step 4 takes the subscription ID as
     `INVOICE`, the period's start as `NUMBER` and the plan's currency.

2. **Save the usage lines of the period's own invoice.** `billed` is what
   a line charged, without tax added on top: its `total_amount_cents` when
   the invoice's prices include tax (`tax_inclusive`), else its
   `amount_cents`. A usage invoice from v0.13.0 on carries no tax, so the two
   are equal there.

   ```bash
   for INV in <its id>; do
     curl -sS "$API/v1/invoices/$INV" -H "Authorization: Bearer $KEY" \
       | jq -c '.invoice.tax_inclusive as $inc | .line_items[] | select(.line_type == "usage")
           | {price_id, quantity, billed: (if $inc then .total_amount_cents else .amount_cents end), billing_period_start, billing_period_end}'
   done | tee lines.ndjson
   ```

3. **Compare them with the usage stored for the period.** `FROM` is the
   earliest `billing_period_start` of the step 2 lines, and `TO` the
   latest `billing_period_end` (`from` inclusive, `to` exclusive).
   - If the invoices have no usage line: use the dates of the period's own
     invoice. For a period billed in advance before the upgrade from
     v0.12.0, use those of the invoice built one period earlier instead:
     they are this period's.

   The usage call prices the window at the plan's prices as they are now,
   not as they were then, and with no customer price override: overrides
   were removed in the upgrade from v0.12.0, and a period before it may
   have billed one. So first list the plan's price changes since `FROM`,
   and every override the customer had:

   ```bash
   FROM=<earliest billing_period_start>; TO=<latest billing_period_end>
   PLAN=<the subscription's plan id>
   # With more than 100 changes, add &offset=100, 200, ...
   curl -sS -G "$API/v1/audit-log" -H "Authorization: Bearer $KEY" --data-urlencode "date_from=$FROM" \
     --data-urlencode "resource_type=plan_price" --data-urlencode "limit=100" \
     | jq -c --arg p "$PLAN" '.data[] | select(.metadata.plan_id == $p) | {created_at, action, meter_id: .metadata.meter_id}'
   curl -sS -G "$API/v1/audit-log" -H "Authorization: Bearer $KEY" \
     --data-urlencode "resource_type=price_override" --data-urlencode "limit=100" \
     | jq -c --arg c "$CUSTOMER" '.data[] | select(.metadata.customer_id == $c) | {created_at, action, price_id: .metadata.price_id}'
   ```

   **You see:** nothing, when no price of the plan changed since `FROM`
   and the customer never had an override. Otherwise, leave out of the
   total below every row of each meter a price line names, and the row of
   each price an override line names, whatever its date. These steps
   cannot price that usage at the period's prices. Add it to the total only
   if you can work out its amount at those prices; otherwise leave it
   unbilled.

   Then compare:

   ```bash
   curl -sS -G "$API/v1/customers/$CUSTOMER/usage" -H "Authorization: Bearer $KEY" \
     --data-urlencode "from=$FROM" --data-urlencode "to=$TO" > window.json
   jq -r --slurpfile lines lines.ndjson --arg plan "$PLAN" '
     (.warnings[] | select(test("below zero")) | "warning: " + .),
     (.meters[] | .event_name as $meter | .prices[]
       | select(.plan_id == $plan and (.no_price | not)) | . as $row
       | [$lines[] | select(.price_id == $row.price_id)] as $billed
       | [$meter, .price_id,
          (.quantity | tonumber) - ($billed | map(.quantity | tonumber) | add // 0),
          .amount_cents - ($billed | map(.billed) | add // 0)]
       | @tsv)' window.json
   ```

   **You see:** a line for each price of the plan with usage: its meter,
   its `price_id`, the quantity the step 2 lines did not bill, and the
   cents it adds. If `.subscriptions` in `window.json` does not list the
   subscription the period belongs to, it prints nothing for it: see
   **A subscription that ended** below.
   - **Quantity 0:** nothing of that price is late. Leave its cents out:
     each invoice line was rounded on its own.
   - **Quantity above 0:** usage that missed the invoices. Its cents are
     what to bill.
   - **Quantity below 0, or a `warning` that a meter is below zero:** a
     correction arrived after the invoice, so the invoice billed too much.
     It is not part of the total: see [Usage below zero](usage-below-zero.md).
   - Usage that no price took is left out:
     [Usage with no price](usage-with-no-price.md).

   Add up the cents to charge. Subtract the earlier charges for this usage
   that step 1 kept, but not the period's own invoice or a `threshold`
   invoice. Count an invoice at its `subtotal_cents`, or its
   `total_amount_cents` when its `tax_inclusive` is `true`, and an
   adjustment at its `amount_cents` without its minus. The rest is the
   total to charge.

   **A subscription that ended,** by an end, a move to another plan or an
   archive: the usage call prices only the customer's active subscription,
   so it shows no row of `PLAN` for this period. Read each price's
   quantity instead: `total_units` from
   `GET /v1/usage-events/aggregate?customer_id=$CUSTOMER&meter_id=<meter id>&from=$FROM&to=$TO&dimensions=<key>=<value>,...`,
   with the labels of the price's `dimension_match`
   (`GET /v1/plans/$PLAN/prices` lists them). Where one price's labels
   include all of another's and more, it takes those events first: take its
   quantity off the other's. Compare it
   with the price's step 2 lines, and price what is higher as the line
   priced its quantity: for a price per unit, the extra quantity times
   the line's `unit_amount_decimal` cents.

4. **Charge the total, one of two ways.** `N` goes into the memo
   (`MEMO`) and the idempotency key (`IDEMPOTENCY_KEY`), so each charge for
   this period gets its own. If the command gets no answer, send it again
   within 24 hours: the `Idempotency-Key` returns the same answer. After
   that, start again from step 1.

   ```bash
   INVOICE=<the period's invoice id>; NUMBER=<its invoice_number>; CURRENCY=<its currency>
   N=<earlier charges for this usage, voided ones included, plus 1>; CENTS=<the total>
   MEMO="Late usage for $NUMBER ($N)"
   IDEMPOTENCY_KEY="late-usage-$INVOICE-$N"
   ```

   - **From their credit:** an adjustment down. Then you are done; skip
     step 5.

     ```bash
     jq -n --arg c "$CUSTOMER" --arg cur "$CURRENCY" --arg m "$MEMO" --argjson cents "$CENTS" \
       '{customer_id: $c, currency: $cur, amount_cents: (0 - $cents), description: $m}' > late.json
     curl -sS -X POST "$API/v1/credits/adjust" -H "Authorization: Bearer $KEY" \
       -H "Content-Type: application/json" -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
       -d @late.json | jq '{id, amount_cents, balance_after}'
     ```

     **You see:** an entry whose `amount_cents` is minus `CENTS`. A `422`
     naming `amount_cents` means the customer holds less credit than that:
     nothing was taken. Charge less, or wait until they buy more.

   - **On an invoice you make:** a draft for the total, then step 5. If
     the prices of invoices you make include tax (**Settings**), finalize
     takes the tax out of `CENTS`, so the customer pays less than the same
     usage costs from credit. To match it, set `CENTS` to the total times
     one plus their tax rate.

     ```bash
     jq -n --arg c "$CUSTOMER" --arg cur "$CURRENCY" --arg m "$MEMO" \
       --argjson cents "$CENTS" '{customer_id: $c, currency: $cur, memo: $m, line_items: [{description: $m,
         line_type: "usage", quantity: 1, unit_amount_cents: $cents}]}' > late.json
     curl -sS -X POST "$API/v1/invoices" -H "Authorization: Bearer $KEY" \
       -H "Content-Type: application/json" -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
       -d @late.json | jq '{id, status, currency, total_amount_cents}'
     ```

     **You see:** a `draft` (`hc_inv_…`) in `CURRENCY`, whose
     `total_amount_cents` is `CENTS`.

5. **On an invoice you make: check the draft's amount, then finalize
   it.** Finalizing works out its tax and charges the customer's saved card
   at once. With no card, the invoice is emailed for them to pay.

   ```bash
   curl -sS -X POST "$API/v1/invoices/<draft id>/finalize" -H "Authorization: Bearer $KEY" \
     | jq '{status, payment_status, amount_due_cents}'
   ```

   **You see:** `"status": "finalized"`, or `"paid"` when the card paid it
   at once, and the amount due.

**To stop it happening again:** if a pipeline often delivers later than
the grace, raise `INVOICE_GRACE_PERIOD` above its worst delay (a duration
such as `3h`, at most `72h`) and restart. Every period-end invoice then
comes that much later.

**Verify:** step 1's lists show the charge with its memo: the adjustment,
or the invoice, `finalized` or `paid`.

### A period with a `threshold` invoice

An invoice with `billing_reason` `threshold` billed part of a period's
usage before the period ended. Hardcount does not make one; one in your
records comes from a release before migration 00259
([upgrade note](../../upgrades.md#migration-00259-billing-thresholds-are-removed)).
How the steps above treat it depends on what the period's own invoice
billed:

- **The whole period,** when that invoice was built after your upgrade to
  migration 00259, or after the `threshold` invoice was voided. Leave the
  `threshold` invoice out of steps 1 to 3.
- **Part of it,** in every other case: for a sum or count meter, only the
  usage stamped from the `threshold` invoice's `billing_period_end` on.
  - If the `threshold` invoice is not voided, step 1 keeps it, and step 2
    saves its usage lines too: add its id to the loop.
  - If it was voided after the period's own invoice was built (its
    `voided_at` is later than that invoice's `created_at`), its usage is
    billed nowhere. In step 3, set `FROM` to its `billing_period_start`,
    the period start: its usage is then part of the difference. If you
    voided it to forgive that usage, also subtract its usage lines from the
    total: their `amount_cents`, or their `total_amount_cents` when that
    invoice's `tax_inclusive` is `true`. Read them with `GET /v1/invoices/<its id>`, not
    with the step 2 loop, which would replace `lines.ndjson`.

## Other things the grace delays

- **The subscription's period.** During the grace the subscription still
  shows the ended period. The current credit balance does not count the
  new period's usage until the invoice is built.

Related: [ADR-120](../../adr/120-invoice-grace-period-for-late-usage.md).
