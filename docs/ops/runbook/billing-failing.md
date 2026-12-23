# Subscriptions whose billing is failing

When Hardcount cannot bill a subscription at the end of its period, it saves
the reason on the subscription and tries again on every billing run, once an
hour. Its commands use `API` and `KEY` from
[Before you start](index.md#before-you-start). Back to the
[runbook index](index.md).

## Symptom

- `hardcount_billing_failing_subscriptions{mode}` stays above zero.
- Or a customer was not invoiced for a period that has ended.

## Why

The last attempt to bill the subscription failed. Its `billing_failure` says
why and when. The other subscriptions are billed as usual.

No period is skipped. Once the cause is fixed, the next run bills every
period the subscription missed, one invoice per period. Until then:

- A move or end of the customer's plan, and archiving the customer, try to
  bill the ended period first. If that fails too, they answer `409`
  `unbilled_period` and change nothing.
- Credit that expires while a period waits still pays that period's invoice,
  and stays in the ledger balance until then
  ([Credits](../../concepts/credits.md#expiry)).
- A subscription that waits for a database lock can hold each billing run for
  up to 5 minutes. The subscriptions after it are billed later in that run.

## Check

```bash
# Which subscriptions, and why
curl -sS "$API/v1/subscriptions?billing=failing" -H "Authorization: Bearer $KEY" \
  | jq '.data[] | {id, code, billing_failure}'
```

**You see:** one object per failing subscription. `billing_failure.last_error`
is either a sentence that names the cause, or
`An internal error occurred. Reference: <subscription id>`. For the second
kind, the full error is in the server's log. On Docker Compose:

```bash
docker compose logs --no-log-prefix hardcount-api | grep '"bill subscription failed"' \
  | jq 'select(.subscription_id == "<subscription id>")'
```

Many subscriptions failing with the same error means one shared cause.
Check the last deploy, and any setting the error names, first.

## Fix

1. **Fix the cause.** For three of them the reason alone is not enough:
   - It ran out of its 5 minutes: another database session holds a lock.
     Look for a long transaction and end it.
   - `invoice_number_taken` in the `bill subscription failed` log line: the
     invoice-number counter was set back, so the next number is already
     used. Set `tenant_settings.invoice_next_seq_live` (or
     `invoice_next_seq_test`) above the highest number in use.
   - `invoice_billing_period_taken` in that log line: another invoice already
     bills this subscription and period, because the period was set back in
     the database. Set it forward again.
2. **Wait for the next hourly run, or bill now.** This bills every
   subscription of the account that is due, once the
   [invoice grace](invoice-timing-late-usage.md#the-invoice-is-not-built-yet)
   has passed after its period's end:

   ```bash
   curl -sS -X POST "$API/v1/billing/run" -H "Authorization: Bearer $KEY" | jq
   ```

   **You see:** `invoices_generated`, and `errors`, with one entry for each
   subscription that failed again. `billing run failed` means the call
   reached its 30-second limit before every subscription was tried, for
   example because the first one waits for a lock. The hourly run has no such
   limit, so wait for it. A `500` can mean a panic: look in the log for
   `bill subscription panicked`.

## Verify

The list under [Check](#check) is empty, and
`hardcount_billing_failing_subscriptions` falls to zero on the next scrape.

Related: [ADR-119](../../adr/119-billing-failure-record-keyed-to-the-due-instant.md).
