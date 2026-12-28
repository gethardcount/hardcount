# LiteLLM spend gap after an outage

LiteLLM is an AI proxy that sends each model call's token usage to
Hardcount. LiteLLM also keeps its own spend log: one row per call, in the
`LiteLLM_SpendLogs` table of its database. If Hardcount refuses a call or a
whole batch, and LiteLLM does not send it again, that usage is not billed.
This page finds those calls and sends them again from the spend log. Its
Hardcount commands use `API` and `KEY` from [Before you start](index.md#before-you-start).

## Symptom

- Hardcount's 503 counter for the LiteLLM route,
  `POST /v1/integrations/litellm/spend`, rose while Hardcount could not
  reach its own database, such as during a Postgres failover:
  `hardcount_http_requests_total{method="POST",path="/v1/integrations/litellm/spend",status="503"}`.
- LiteLLM's proxy log shows `Generic API Logger Error sending batch`, its
  error for a batch Hardcount did not take. While Hardcount restarts, its
  own counter shows nothing: it refuses the connection.
- Hardcount's usage for a customer is short of LiteLLM's. This can happen
  with no outage at all: LiteLLM does not send the calls it still holds when
  the proxy stops
  ([why](../../integrations/litellm-reference.md#calls-lost-when-the-proxy-stops)).
  LiteLLM 1.83.9 does not write those to its spend log either, so this page
  cannot find them.

- `hardcount_litellm_refused_calls_total` rose: Hardcount refused single
  calls, such as those of a customer it does not know. Go to
  [Send refused calls again](#send-refused-calls-again).

## Why

Hardcount answers 503 while it cannot reach its database, and refuses
connections while it restarts. LiteLLM sends such a batch again only in some
cases, and only for a short time
([what LiteLLM sends again](../../integrations/litellm-reference.md#what-litellm-sends-again-and-what-is-lost)).
A batch it does not send again is lost, with every call in it.

## Check

Compare each customer's tokens over a window, from a few minutes before the
outage to a few minutes after it. With no outage, use the period you
suspect, for example the last full day, or the current billing period so
far. LiteLLM stores its times in UTC, in columns with no time zone, so
write the window in UTC, ending in `Z`.
`LITELLM_DATABASE_URL` is the address of LiteLLM's database, the
`DATABASE_URL` of the proxy. `end_user` is the customer's external ID: the
`user` field of each request your app sends to LiteLLM.

1. **Sum LiteLLM's tokens per customer.** Save this as `compare.sql`:

   ```sql
   SELECT end_user, sum(prompt_tokens + completion_tokens) AS tokens
   FROM "LiteLLM_SpendLogs"
   WHERE "endTime" >= :'from' AND "endTime" < :'to'
     AND "startTime" >= (:'from')::timestamp - interval '1 hour'
     AND coalesce(status, '') <> 'failure'
     AND coalesce(cache_hit, '') <> 'True'
     AND NOT (call_type = 'pass_through_endpoint' AND request_id LIKE 'vertex-ai-live-%')
   GROUP BY end_user
   ORDER BY end_user;
   ```

   ```bash
   FROM=2026-11-08T13:15:00Z; TO=2026-11-08T13:22:00Z
   psql "$LITELLM_DATABASE_URL" -v from="$FROM" -v to="$TO" -f compare.sql
   ```

   - It picks calls by the time they ended. Hardcount dates each call with
     that time too.
   - The `startTime` line lets Postgres use LiteLLM's index. It leaves out
     a call that ran for more than an hour: if yours can, make the hour
     longer.
   - Failed calls and LiteLLM cache hits are left out: Hardcount bills
     neither.
   - Vertex AI Live calls are left out too: Hardcount does not bill them
     ([which calls bill](../../integrations/litellm-reference.md#which-litellm-calls-bill)).
     The spend log does not keep the route that marks them, so the SQL
     finds them by the call ID LiteLLM gives them: `vertex-ai-live-`, then
     a time.

2. **Sum Hardcount's tokens for each `end_user` that step 1 lists.**
   LiteLLM usage goes to Hardcount's `tokens` meter, as up to five usage
   events per call: input, cache reads, cache writes (two kinds) and
   output. Their sum is LiteLLM's prompt tokens plus completion tokens. The
   window works the same way: `from` inclusive, `to` exclusive, by the time
   each event is dated. This runs step 1 again and looks up each customer
   it lists:

   ```bash
   TOKENS=$(curl -sS "$API/v1/meters" -H "Authorization: Bearer $KEY" \
     | jq -r '.data[] | select(.event_name == "tokens") | .id')
   psql "$LITELLM_DATABASE_URL" -At -v from="$FROM" -v to="$TO" -f compare.sql |
   while IFS='|' read -r EXTERNAL_ID LITELLM; do
     CUSTOMER=
     [ -n "$EXTERNAL_ID" ] && CUSTOMER=$(curl -sS -G "$API/v1/customers" -H "Authorization: Bearer $KEY" \
       --data-urlencode "external_id=$EXTERNAL_ID" | jq -r '.data[0].id // empty')
     if [ -z "$CUSTOMER" ]; then echo "'$EXTERNAL_ID' litellm=$LITELLM no customer"; continue; fi
     HARDCOUNT=$(curl -sS -G "$API/v1/usage-events/aggregate" -H "Authorization: Bearer $KEY" \
       --data-urlencode "customer_id=$CUSTOMER" --data-urlencode "meter_id=$TOKENS" \
       --data-urlencode "from=$FROM" --data-urlencode "to=$TO" | jq -r .total_units)
     echo "$EXTERNAL_ID litellm=$LITELLM hardcount=$HARDCOUNT"
   done
   ```

   **You see:** one line per customer, such as
   `acme-1 litellm=430600 hardcount=430600`. The same two numbers mean
   nothing is lost. A lower `hardcount` means lost calls. A higher one
   means something else sends `tokens` events for that customer, such as
   your own app.
   - `no customer` means Hardcount has no customer with that external ID,
     or the calls have no `end_user`. Sending such calls again lists them in
     `errors`:
     [create the customer or correct the name](#send-refused-calls-again)
     first.
   - Calls of a kind Hardcount does not bill, such as image calls, also
     make Hardcount's number lower. Sending them again changes nothing:
     the answer counts each such call in `skipped`.
   - LiteLLM rounds its times to the millisecond, so a call that ended
     within half a millisecond of `FROM` or `TO` can count on one side
     only. Before you read a difference of one call as lost or extra, run
     the Check again with the window a second wider.

## Fix

Send the window's calls again. Each usage event has an idempotency key, a
unique key Hardcount builds from the call and keeps forever. So a call
Hardcount already holds comes back `deduplicated`, and is never billed
twice. For the same reason, sending a call again cannot change it: do
step 1 before you send anything.

Send them before the period's invoice is built. That happens one grace
period (`INVOICE_GRACE_PERIOD`, 1 hour by default) after the period ends,
at the next billing run
([when invoices are made](../../api/timing-and-limits.md#when-invoices-are-made)).
Hardcount never bills, on its own, a call that arrives after that: step 4
does.

1. **Check your prices first.** A live call has a `team_id` label when your
   app put `team_id` in the request's `metadata`. The spend log does not
   keep that value: its `team_id` column is the team of the LiteLLM key,
   which can differ. So a replayed call has no `team_id` label, and none of
   the `request_tags` labels either. A price that names one of them does not
   take the call, which bills at another price, or as usage with no price.
   For each plan of the customers the Check found short, list the prices that
   name one:

   ```bash
   PLAN=<plan id>
   curl -sS "$API/v1/plans/$PLAN/prices?limit=100" -H "Authorization: Bearer $KEY" \
     | jq -c '.data[] | select(.dimension_match.team_id != null or .dimension_match.request_tags != null) | {id, meter_id, dimension_match}'
   ```

   **You see:** nothing, when no price of the plan names either.
   Otherwise, leave that plan's customers out of the replay: add
   `AND end_user NOT IN ('<external id>', ...)` to the `WHERE` of
   `replay.sql` in step 2. Bill their lost calls by hand:
   [find them](#find-the-calls-hardcount-does-not-count) in LiteLLM's
   spend log, and price only those rows at the plan's prices. Charge the
   total as in steps 4 and 5 of
   [Usage is missing from a built invoice](invoice-timing-late-usage.md#usage-is-missing-from-a-built-invoice).
   Give it its own memo and idempotency key there:
   `MEMO="LiteLLM calls not replayed, $FROM to $TO"` and
   `IDEMPOTENCY_KEY="not-replayed-$CUSTOMER-$FROM"`.

2. **Build one record per spend-log row.** Save this as `replay.sql`:

   ```sql
   SELECT json_build_object(
     'id', request_id,
     'call_type', call_type,
     'model', model,
     'custom_llm_provider', custom_llm_provider,
     'end_user', end_user,
     'startTime', extract(epoch FROM "startTime"),
     'endTime', extract(epoch FROM "endTime"),
     'prompt_tokens', prompt_tokens,
     'completion_tokens', completion_tokens,
     'metadata', json_build_object('usage_object', metadata->'usage_object'))
   FROM "LiteLLM_SpendLogs"
   WHERE "endTime" >= :'from' AND "endTime" < :'to'
     AND "startTime" >= (:'from')::timestamp - interval '1 hour'
     AND coalesce(status, '') <> 'failure'
     AND coalesce(cache_hit, '') <> 'True'
     AND NOT (call_type = 'pass_through_endpoint' AND request_id LIKE 'vertex-ai-live-%')
   ORDER BY "endTime";
   ```

   ```bash
   psql "$LITELLM_DATABASE_URL" -At -v from="$FROM" -v to="$TO" -f replay.sql > replay.ndjson
   ```

   The fields that matter:
   - `id` is LiteLLM's call ID, the same as in the record LiteLLM first
     sent. Hardcount builds the keys from it and the kind of token, so the
     keys match the first send's. `call_type` comes from the same record:
     it decides whether an ID over 240 characters is shortened to its
     SHA-256, as on the first send.
   - `endTime`, in unix seconds, dates the call, so it is billed in the
     period it ended in. Without it, Hardcount dates the call at the moment
     of the replay and bills it in the current period.
   - `end_user` is the customer. A row without one cannot be billed:
     Hardcount lists it in the answer's `errors`. The spend log's `user`
     column (the key's owner, not your customer) is left out.
   - `metadata.usage_object` holds the token counts, with the cache reads
     and cache writes.
   - LiteLLM's own cost is not in the record. A call sent again takes its cost
     from your [provider costs](../../ai-pricing.md#see-your-margin). This
     changes your margin, not the bill.
   - Vertex AI Live calls are left out, as in the Check. A replayed record
     does not carry the route that tells Hardcount to skip them, so they
     would be billed.

3. **Send the records** in parts of 500. LiteLLM itself sends up to 512
   calls in one request. A request has 30 seconds, and Hardcount stores a
   part one call at a time. The loop saves each answer next to its part,
   and sends only the parts with no answer that has an `accepted` count,
   so you can run it again:

   ```bash
   split -l 500 replay.ndjson part-
   for f in part-*; do
     grep -qs '"accepted"' "answer-$f" && continue
     curl -sS -X POST "$API/v1/integrations/litellm/spend" \
       -H "Authorization: Bearer $KEY" -H "Content-Type: application/x-ndjson" \
       --data-binary @"$f" > "answer-$f"
     echo "$f: $(cat "answer-$f")"
   done
   ```

   **You see:** one answer per part, such as
   `part-aa: {"accepted":8,"deduplicated":8,"skipped":0,"cache_hits":0,"after_close":0,"no_price":3,"not_on_plan":0,"outside_subscription":0}`.
   - `accepted` counts the new usage events, and `deduplicated` the ones
     Hardcount already held.
   - `after_close` counts the accepted events whose period was already
     invoiced: step 4.
   - `errors` lists each call Hardcount refused, with the reason, such as
     `customer "acme-2" not found`. Nothing of it is stored:
     [fix the cause](#send-refused-calls-again), then send it again.
   - `outside_subscription` counts events from before the customer's plan
     started, or after it ended. No invoice bills them
     ([charge them by hand](#charge-calls-from-before-the-plan)).
   - `no_price` counts events that no price of the plan takes:
     [Usage with no price](usage-with-no-price.md).
   - A part failed when its answer has no `accepted` count, such as an
     `error` object or an empty answer. Run the loop again until it prints
     nothing. Calls already stored come back `deduplicated`.
   - A part that fails again and again with `ingest_unavailable` after
     about 30 seconds is too big for your database's speed. Split it, such
     as `split -l 100 part-ac part-ac- && rm part-ac`, and run the loop
     again.

4. **Bill what missed its invoice.** A call whose period was already
   invoiced when you sent it is stored, and no invoice bills it. Take each
   customer the Check found short, apart from those step 1 left out. For
   each, follow
   [Usage is missing from a built invoice](invoice-timing-late-usage.md#usage-is-missing-from-a-built-invoice).
   Its step 1 says whether that period's invoice is built yet, and its
   step 3 works out the amount.

   The answers do not name these customers, and they do not count every
   such call:
   - The `after_close` count tells you whether any calls missed their
     invoice. The WARN lines, `usage event arrived after its period was
     invoiced`, tell you which customers did: each carries `customer_id`
     (Hardcount's ID) and `timestamp`. Search the log for them right after
     sending. A second send counts the same calls as `deduplicated`, with
     no WARN line. On Docker Compose:

     ```bash
     docker compose logs --no-log-prefix hardcount-api \
       | grep '"usage event arrived after its period was invoiced' | jq -c '{customer_id, timestamp}'
     ```

   - A call of a canceled subscription is counted in `outside_subscription`
     instead, with no WARN line.

## Verify

Run the Check again: each customer's totals now match. The exceptions are
a customer for whom step 2 of the Check found more in Hardcount, one with
calls skipped or refused, and one that step 1 of the Fix left out. A wrong
name you corrected stays in LiteLLM's log: its line still says `no customer`,
and the right customer shows more in Hardcount by the same tokens.

## Send refused calls again

Hardcount refuses a call inside a batch it answers 200 when its customer or
the `tokens` meter does not exist, when it names no customer, or when its
record is not valid. LiteLLM does not send it again.

1. **List the refused calls.** The server logs one WARN for each. On Docker
   Compose:

   ```bash
   docker compose logs --no-log-prefix hardcount-api \
     | grep '"litellm: refused a call' | jq -c '{reason, external_customer_id, litellm_id, ended_at}'
   ```

2. **Fix the cause.**
   - `customer_not_found`, a new customer: create it, with the
     `external_customer_id` of the line as its external ID.
   - `customer_not_found`, a wrong name: have your app send the right `user`.
     In `replay.sql` of the [Fix](#fix), replace the `'end_user', end_user,`
     line with this one, which corrects the calls already made:

     ```sql
     'end_user', CASE end_user WHEN '<wrong name>' THEN '<external id>' ELSE end_user END,
     ```

   - `meter_not_found`: create the `tokens` meter.
   - `no_customer`: set `user` on every call. Hardcount cannot tell whose the
     calls already made were.
   - `invalid`: the line's `error` says what is wrong.
3. **Send them again** with the [Fix](#fix). Set `FROM` to just before the
   first line's `ended_at` and `TO` to just after the last one's. Calls
   Hardcount already has come back `deduplicated`.

With no spend log, build each record from its log line instead, and send it
as step 3 of the Fix does. The comments name the line's fields:

```jsonc
{
  "id": "…",                    // litellm_id
  "call_type": "…", "model": "…", "custom_llm_provider": "…",
  "user": "…",                  // external_customer_id, corrected if wrong
  "endTime": 1791813787,        // ended_at, in unix seconds
  "metadata": {"team_id": "…", "request_tags": ["…"]},
  "usage": {
    "prompt_tokens": 1200, "completion_tokens": 350,
    "cache_read_input_tokens": 200,      // cache_read_tokens
    "cache_creation_input_tokens": 300,  // cache_write_tokens
    "prompt_tokens_details": {"cache_creation_token_details": {
      "ephemeral_5m_input_tokens": 300   // cache_write_5m_tokens; also 1h, 30m, 12h
    }}
  }
}
```

## Charge calls from before the plan

A plan does not bill a call that ended before it started. Such a call is
stored and answered `outside_subscription`, and
[the customer's usage read](../../api-surface.md) shows no meter for that
time. To charge for it, add up the tokens yourself:

1. List the customer's events with `GET /v1/usage-events`, from the first
   call to the plan's start, and sum `quantity` by `model` and `token_type`
   (both in `dimensions`).
2. Multiply each sum by the plan's price for that `model` and `token_type`
   (`GET /v1/plans/{id}/prices`).
3. Charge the total as in steps 4 and 5 of
   [Usage is missing from a built invoice](invoice-timing-late-usage.md#usage-is-missing-from-a-built-invoice),
   with its own memo and idempotency key.

## Find the calls Hardcount does not count

This lists one customer's spend-log rows in the window that Hardcount has
no usage event for in that window. Price only these rows when you bill
calls by hand: Hardcount already bills the others. It uses `FROM`, `TO`
and `TOKENS` from the Check.

1. **List the calls Hardcount holds in the window.** Each event's
   idempotency key is the call's ID, then `:` and the kind of token:

   ```bash
   CUSTOMER=<the customer's Hardcount id>; offset=0; : > hardcount-ids.txt
   while :; do
     page=$(curl -sSf -G "$API/v1/usage-events" -H "Authorization: Bearer $KEY" \
       --data-urlencode "customer_id=$CUSTOMER" --data-urlencode "meter_id=$TOKENS" \
       --data-urlencode "from=$FROM" --data-urlencode "to=$TO" \
       --data-urlencode "limit=100" --data-urlencode "offset=$offset") \
       || { rm hardcount-ids.txt; echo "The list failed: run this again."; break; }
     jq -r '.data[].idempotency_key | sub(":[^:]*$"; "")' <<<"$page" >> hardcount-ids.txt
     [ "$(jq '.data | length' <<<"$page")" -lt 100 ] && break
     offset=$((offset + 100))
   done
   ```

2. **List the customer's rows that are not among them.** Save this as
   `missing.sql`. It has the filters of `replay.sql`, and it also matches
   a long call ID by its SHA-256, as Hardcount keys it:

   ```sql
   CREATE TEMP TABLE hardcount_ids (id text);
   \copy hardcount_ids FROM 'hardcount-ids.txt'
   SELECT request_id, model, "endTime", prompt_tokens, completion_tokens,
          metadata->'usage_object' AS usage_object
   FROM "LiteLLM_SpendLogs"
   WHERE end_user = :'end_user'
     AND "endTime" >= :'from' AND "endTime" < :'to'
     AND "startTime" >= (:'from')::timestamp - interval '1 hour'
     AND coalesce(status, '') <> 'failure'
     AND coalesce(cache_hit, '') <> 'True'
     AND NOT (call_type = 'pass_through_endpoint' AND request_id LIKE 'vertex-ai-live-%')
     AND request_id NOT IN (SELECT id FROM hardcount_ids)
     AND 'sha256-' || encode(sha256(convert_to(request_id, 'UTF8')), 'hex')
         NOT IN (SELECT id FROM hardcount_ids)
   ORDER BY "endTime";
   ```

   ```bash
   psql "$LITELLM_DATABASE_URL" -v ON_ERROR_STOP=1 -v from="$FROM" -v to="$TO" \
     -v end_user="<external id>" -f missing.sql
   ```

   **You see:** one row per call that Hardcount does not count in the
   window, with its tokens. If step 1 printed `The list failed`, this
   stops with an error on `hardcount-ids.txt`: run step 1 again.

## If you replayed with an earlier version of this page

Its records had no `endTime`. Each call it sent that Hardcount did not hold
yet is dated at the moment of that replay. If the replay fell in a later
billing period than the call, the call is billed in that later period.
Sending it again answers `deduplicated` and cannot move it.

The Check finds these calls: run it over the window of the lost calls, and
those customers still show short. A call replayed in its own period needs
nothing. If both periods price the calls the same, the customer paid the
right amount one period late, and you can leave it. Otherwise, for each
such customer:

1. Send the window's calls again with the [Fix](#fix), then
   [find the calls Hardcount does not count](#find-the-calls-hardcount-does-not-count)
   in the window: they are the calls dated in another period. Charge only
   those, for their own period and priced as that period priced them, as
   in steps 4 and 5 of
   [Usage is missing from a built invoice](invoice-timing-late-usage.md#usage-is-missing-from-a-built-invoice).
   Give it its own memo and idempotency key there, with `N` counting only
   such charges: `MEMO="Replayed calls that belong to $NUMBER ($N)"` and
   `IDEMPOTENCY_KEY="replayed-$INVOICE-$N"`.
2. Once the invoice of the replay's period is built, give the customer what
   those calls added on it as credit (`POST /v1/credits/grant`, in the
   invoice's currency) ([Adding credit](../../concepts/credits.md#adding-credit)).
