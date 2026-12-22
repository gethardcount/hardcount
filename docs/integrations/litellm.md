# LiteLLM integration

LiteLLM is an open-source proxy that sits between your app and many AI
providers. This page connects it to Hardcount, so that your customers' AI calls
become usage in Hardcount. You add a few lines to the proxy's config file and
pass each customer's external ID as `user` on every call (step 4). Not
using LiteLLM? Send usage with the API instead: see [Send usage and get
your first invoice](../first-invoice.md).

LiteLLM's delivery to Hardcount can lose calls, in every version, so compare
Hardcount's usage with LiteLLM's spend log
([what to do](#what-litellm-can-lose-and-what-to-do)).

## What you will do

1. Load prices for your models, in one call.
2. Create a customer on the plan.
3. Make a usage-only key, and add Hardcount's callback to the proxy's config,
   so each call's usage reaches Hardcount.
4. Set `user` on every call to the customer's ID.
5. Check that a call became usage.
6. Add the plugin, so the proxy refuses a customer whose credit has run out.

Steps 1 to 5 send usage, and Hardcount bills it. The stop at zero is step 6,
and it needs steps 1 to 4 too: the credit goes down only as usage arrives.
After step 6 the page is reference, and you can stop there.

**LiteLLM versions:** tested with 1.83.9 on each change, and with 1.111.0 and 1.112.0.
From 1.84.0 the callback's retry settings take effect (step 3). From 1.109.1,
install LiteLLM's database client too, or a refused batch call answers `500`
([below](#before-you-start)).

**The plugin serves when Hardcount cannot answer,** by default
(`HARDCOUNT_ON_ERROR` is `serve`): a customer with no recent answer is served,
also past zero, until Hardcount answers. Decide whether that suits you before
you bill real customers ([step 6](#6-stop-a-customer-whose-credit-has-run-out)).

## Before you start

1. **Hardcount running, and a secret API key.** From the `hardcount` folder
   of the [quick start](../quick-start.md), save its address and the test
   secret key it saved, as [the first invoice
   page](../first-invoice.md#before-you-start) does:

   ```bash
   export HARDCOUNT=http://localhost:8080
   export HARDCOUNT_KEY=$(jq -r .secret_key_test deploy/compose/quickstart-credentials.json)
   ```

   The proxy gets a different key, a usage-only one (step 3).

2. **A LiteLLM proxy that can reach Hardcount.** This page was tested with
   LiteLLM 1.83.9 on Python 3.13. Install LiteLLM's database client in the
   same Python environment:

   ```bash
   pip install 'litellm[proxy]==1.83.9' prisma==0.11.0
   ```

   Install the client even with no database. Without it, LiteLLM 1.109.1
   and later answer a batch or fine-tuning call that Hardcount refuses with
   `500`, not `402` or `403`; the call is still not sent. LiteLLM's Docker
   image `ghcr.io/berriai/litellm:1.111.0` has the client already.

   The proxy needs your provider's API key and a `model_list` entry for each
   model (step 3 shows one). If the proxy runs in Docker, it reaches a
   Hardcount on the same computer at `http://host.docker.internal:8080`,
   not `localhost` (step 3).

   Every step on this page works without a database: the client is
   installed, and no database is set up. Before you bill real
   customers, give the proxy one, so that it keeps a spend log. Comparing
   Hardcount's usage with that log is how lost calls are found
   ([What LiteLLM can lose, and what to do](#what-litellm-can-lose-and-what-to-do)).
   The database needs the client generated once in the Python environment of the
   proxy (tested with Node.js installed):

   ```bash
   prisma generate --schema "$(python -c 'import litellm, os; print(os.path.join(os.path.dirname(litellm.__file__), "proxy", "schema.prisma"))')"
   ```

   Then start the proxy with `DATABASE_URL=postgresql://…`, an empty Postgres
   database of its own. It makes its tables.

Do steps 1 and 2 before LiteLLM sends its first call. Usage that arrives
before the customer or the meter exists is held. Once released, usage for a
customer created after the calls is usually not invoiced, because it
predates the subscription
([held usage](#usage-for-a-customer-hardcount-does-not-know-yet)).

## 1. Load prices for your models

Apply the `ai_models` recipe. Its plan prices Claude and OpenAI models;
for one provider's, send `providers`, such as `{"providers": ["anthropic"]}`
([what it creates and prices](../ai-pricing.md#ready-made-recipes)).

```bash
PLAN_ID=$(curl -s -X POST "$HARDCOUNT/v1/recipes/ai_models/instantiate" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{}' | jq -r '.created_objects.plan_ids[0]')
echo "$PLAN_ID"
```

**You see:** the plan ID, such as `hc_pln_…`.

You can also create the meter by hand. You then also need a price for each
model and kind of token
([how](../ai-pricing.md#price-a-model-a-recipe-does-not-cover)):

```bash
curl -s -X POST "$HARDCOUNT/v1/meters" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"event_name":"tokens","name":"Tokens","unit":"tokens"}'
```

## 2. Create the customer and put it on a plan

Hardcount bills each call to the customer whose external ID (your own ID
for it) is the call's `user`. Create the customer on the plan from step 1,
so that its usage lands on an invoice:

```bash
CUSTOMER_REF=acme-proxy
jq -n --arg ref "$CUSTOMER_REF" --arg plan "$PLAN_ID" \
    '{external_id: $ref, display_name: "ACME Corp", email: "billing@acme.com",
      plan_id: $plan}' \
  | curl -s -X POST "$HARDCOUNT/v1/customers" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" \
    -d @- | jq '{id, plan_id}'
```

**You see:** the customer's ID, and `plan_id` set to the plan's ID.

Your app can then hand the customer their credit page, with no dashboard, in
one more call with the `id` from that answer:

```bash
CUSTOMER_ID=hc_cus_…   # the id above
curl -s -X POST "$HARDCOUNT/v1/customers/$CUSTOMER_ID/rotate-cost-dashboard-token" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" | jq '{page_url, public_url}'
```

**You see:** `page_url`, the customer's credit page, and `public_url`, the
same figures as JSON, with their usage and cost, for your own app. This answer is the only time you see them, and
calling it again ends them
([the credit page](../guides/sell-prepaid-credit.md#let-customers-buy-from-their-credit-page)).

## 3. Add Hardcount to the proxy config

First create a usage-only key for the proxy. It can send usage, read a
customer's live credit balance and ask whether to serve one, and nothing
else, so the key in the proxy's
config cannot refund, void, or read your customers or invoices ([key types](../api/authentication.md#key-types)). In the dashboard, open **API
keys**, click **Create API key** and pick **Usage only**; the API calls a
usage-only key `ingest`. After an upgrade
from v0.12.0 or earlier, make this key again and put it in the proxy's
config: a key made before it stops working ([why](../upgrades.md#your-api-keys-stop-working)). Or:

```bash
curl -s -X POST "$HARDCOUNT/v1/api-keys" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"LiteLLM proxy","key_type":"ingest"}' | jq -r '.raw_key'
```

**You see:** the key, such as `hc_ingest_test_…`. It is shown only this
once.

Then write your `litellm_config.yaml`. The `callback_settings` part uses
LiteLLM's `generic_api` callback, which sends a record of each finished
call to a web address. The `model_list` part is one Claude model, as an
example.

```yaml
model_list:
  - model_name: claude-sonnet-4-5
    litellm_params:
      model: anthropic/claude-sonnet-4-5-20250929
      api_key: os.environ/ANTHROPIC_API_KEY

litellm_settings:
  callbacks: ["hardcount"]

callback_settings:
  hardcount:
    callback_type: generic_api
    endpoint: "http://localhost:8080/v1/integrations/litellm/spend"   # your Hardcount address
    headers:
      Authorization: Bearer hc_ingest_test_…   # the usage-only key
    # LiteLLM 1.84.0 and later read these three; 1.83.9 ignores them.
    # They do not make delivery safe: see "What LiteLLM can lose".
    max_retries: 4
    retry_delay: 5
    timeout: 10
```

No provider key yet? Add `mock_response: "Hello"` to the model's
`litellm_params` and set any value as its key. LiteLLM then answers itself, and
reports 10 input and 20 output tokens for every call.

Start the proxy:

```bash
export ANTHROPIC_API_KEY=sk-ant-…
export LITELLM_MASTER_KEY=sk-…      # the key your app sends to the proxy
litellm --config litellm_config.yaml
```

**You see:** the proxy starts on port 4000.

- **`endpoint`:** your Hardcount address. The example is the one for
  your own computer; on a server it is `https://<your-hardcount-host>`.
  If LiteLLM runs in a Docker container and Hardcount
  does not, `localhost` points at the container itself. Use
  `http://host.docker.internal:8080` instead. On Linux, start the container
  with `--add-host=host.docker.internal:host-gateway` for that name to
  work.
- **`Authorization`:** the usage-only key you just created. A secret key
  also works, but it can do everything in the account.
- **`max_retries`, `retry_delay` and `timeout`:** on 1.83.9 they do
  nothing. On later versions they cover only some failures: see
  [What LiteLLM sends again, and what is lost](#what-litellm-sends-again-and-what-is-lost).

The older form is `success_callback: ["generic_api"]`, with the address in
the `GENERIC_LOGGER_ENDPOINT` environment variable and the header in
`GENERIC_LOGGER_HEADERS` (`Authorization=Bearer hc_ingest_test_…`). It
takes no retry settings, so in every LiteLLM version it behaves like 1.83.9
below: only a refused or dropped connection is tried once more. Use the
form above.
With either form, Hardcount accepts a single record, a list of records
(`json_array`, the default), records one a line (`log_format: ndjson`, any
number of them), or `{"events": [...]}`.

## 4. Set `user` on every call

Hardcount finds the customer by LiteLLM's `user` field: it must equal the
external ID of a customer you created in Hardcount (step 2). Set it on
every call
your app sends to the proxy:

```bash
curl -s http://localhost:4000/v1/chat/completions \
  -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "claude-sonnet-4-5",
       "messages": [{"role": "user", "content": "Hello"}],
       "user": "acme-proxy",
       "metadata": {"team_id": "team_engineering"}}'
```

**You see:** the model's reply as JSON. `user` is the customer's external
ID in Hardcount. `metadata.team_id` becomes a label on the usage.

With the OpenAI SDK, point `base_url` at the proxy and pass `user` in the
same way. Calling LiteLLM as a Python library (`litellm.completion()`)
does not go through the proxy, so the proxy config above does not apply.

The proxy logs `user` as `end_user`, and Hardcount reads it from there. A
record you build by hand can send `user` instead. The customer is the first of
these that a call carries: the `x-litellm-customer-id` header, the
`x-litellm-end-user-id` header, `user`.

**The call names the customer, so whoever makes the call chooses who is billed.**
A virtual key does not choose it: not by its `user_id`, its alias or its metadata.
If your customers call the proxy with keys of their own, put a service of yours in
front, and let nothing reach the proxy but through it. The service knows the
customer by the key. It drops both headers from what the caller sent, and sets
`x-litellm-customer-id` itself, which goes before anything in the body. Nothing on
the proxy, or in Hardcount, does this for you.

A call without `user` is refused, and the refused row is lost
([Response](#response)).

### Clients that cannot set `user`: Claude Code and Codex

Claude Code (`/v1/messages`) and Codex-style clients (`/v1/responses`) do
not send `user`. Have them send the customer's external ID in the
`x-litellm-customer-id` header instead. LiteLLM logs it as the call's end
user, which is where Hardcount reads the customer. For Claude Code, set
`ANTHROPIC_CUSTOM_HEADERS="x-litellm-customer-id: acme-proxy"` where it runs.

Without the header:

- Claude Code calls arrive with Claude Code's own user ID (its
  `metadata.user_id`, which includes the session) as the customer. Hardcount
  holds them under that ID, so there is no customer to release them to.
- A call with no customer at all is refused, as above.

The client chooses this header, so whoever runs the client chooses the
customer it is billed to. Give the header only to clients you trust.

## 5. Check that it worked

1. **Make one call through the proxy** for your customer, as in step 4:

   ```bash
   curl -s http://localhost:4000/v1/chat/completions \
     -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
     -H "Content-Type: application/json" \
     -d '{"model": "claude-sonnet-4-5",
          "messages": [{"role": "user", "content": "Hello"}],
          "user": "acme-proxy",
          "metadata": {"team_id": "team_engineering"}}' \
     | jq -c '.usage | {prompt_tokens, completion_tokens}'
   ```

   **You see:** the call's token counts, such as
   `{"prompt_tokens":10,"completion_tokens":20}`.

2. **Wait about 5 seconds**, so LiteLLM sends its queue to Hardcount.
3. **List the customer's usage.** The usage list takes Hardcount's own
   customer ID, so the first command looks it up from the external ID.

   ```bash
   CUSTOMER_ID=$(curl -s "$HARDCOUNT/v1/customers?external_id=acme-proxy" \
     -H "Authorization: Bearer $HARDCOUNT_KEY" | jq -r '.data[0].id')
   curl -s "$HARDCOUNT/v1/usage-events?customer_id=$CUSTOMER_ID&limit=5" \
     -H "Authorization: Bearer $HARDCOUNT_KEY" | jq -c '.data[] | {quantity, dimensions}'
   ```

   **You see:** one line for each event, newest first, with the counts from
   step 1, such as:

   ```text
   {"quantity":"20","dimensions":{"model":"claude-sonnet-4.5","model_raw":"anthropic/claude-sonnet-4-5-20250929","provider":"anthropic","team_id":"team_engineering","token_type":"output"}}
   {"quantity":"10","dimensions":{"model":"claude-sonnet-4.5","model_raw":"anthropic/claude-sonnet-4-5-20250929","provider":"anthropic","team_id":"team_engineering","token_type":"input"}}
   ```

   The events also show on the **Usage** page in the dashboard. Nothing
   there after a minute? Look for `Generic API Logger` in the proxy's log.

4. **See what the usage will bill.** The customer's first invoice is issued
   when its billing month ends. Until then, the
   customer's page in the dashboard shows the invoice so far, under
   **Upcoming invoices**. From the API:

   ```bash
   jq -n --arg cus "$CUSTOMER_ID" '{customer_id: $cus}' \
     | curl -s -X POST "$HARDCOUNT/v1/invoices/create_preview" \
       -H "Authorization: Bearer $HARDCOUNT_KEY" \
       -H "Content-Type: application/json" \
       -d @- | jq '{lines: [.lines[] | {description, quantity, amount_cents}], totals}'
   ```

   **You see:** one line for each model and kind of token, priced, and the
   total so far. A few test calls cost less than a cent, so their lines read 0.
   A million input tokens and 200,000 output tokens on
   `claude-sonnet-4.5` read:

   ```json
   {
     "lines": [
       {
         "description": "Tokens (claude-sonnet-4.5 · input)",
         "quantity": "1000000",
         "amount_cents": 300
       },
       {
         "description": "Tokens (claude-sonnet-4.5 · output)",
         "quantity": "200000",
         "amount_cents": 300
       }
     ],
     "totals": [
       {
         "currency": "USD",
         "amount_cents": 600
       }
     ]
   }
   ```

   The preview creates nothing. For a test customer, ending its plan
   issues the invoice at once: [First invoice](../first-invoice.md#steps), step 6.

Once this works, read [What LiteLLM can lose, and what to
do](#what-litellm-can-lose-and-what-to-do) before you bill real customers
from it.

## 6. Stop a customer whose credit has run out

For customers you sell prepaid credit to. A plugin asks Hardcount before each
call whether to serve the customer, and refuses the call when Hardcount says no.
Which customers are refused, and how far past zero one can go:
[Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md).

1. **Copy the plugin** next to your `litellm_config.yaml`:
   [`hardcount_litellm.py`](../../integrations/litellm/hardcount_litellm.py), from
   the tag of your Hardcount version. If the proxy runs in Docker, mount it in the
   directory of the config.
2. **Add it to the callbacks:**

   ```yaml
   litellm_settings:
     callbacks: ["hardcount", "hardcount_litellm.gate"]
   ```

3. **Start the proxy** with two more variables:

   ```bash
   export HARDCOUNT_URL=http://localhost:8080
   export HARDCOUNT_INGEST_KEY=hc_ingest_test_…   # the usage-only key of step 3
   litellm --config litellm_config.yaml
   ```

   In Docker, pass both with `-e`. The proxy does not start when a setting is
   wrong, or when what answers at the address is not the gate: a refused key, a
   redirect (give the address it leads to), a web page. The reason is the last
   line of the error it prints, which starts `hardcount_litellm.Misconfigured`. It
   does start when nothing answers there, and calls then go by
   `HARDCOUNT_ON_ERROR`.

4. **Try it.** Make the call of step 4 again. Your test customer has no credit, so
   from now on its calls get this, until you give it some.

   **You see:** `402`, and `Your prepaid credit is used up. Top up to continue.`

   Give it a dollar of credit, with no payment:

   ```bash
   jq -n --arg cus "$CUSTOMER_ID" \
       '{customer_id: $cus, currency: "USD", amount_cents: 100, description: "Test credit"}' \
     | curl -s -X POST "$HARDCOUNT/v1/credits/grant" \
       -H "Authorization: Bearer $HARDCOUNT_KEY" \
       -H "Content-Type: application/json" \
       -d @- | jq '{entry_type, amount_cents, balance_after}'
   ```

   **You see:** the grant, and within about 7 seconds the call of step 4 answers,
   with nothing to restart. A [top-up](../guides/sell-prepaid-credit.md) does the
   same.

   Use it up. A few test calls cost less than a cent, so report the usage of a
   large one yourself, 600,000 input tokens or $1.80:

   ```bash
   curl -s -X POST "$HARDCOUNT/v1/usage-events" \
     -H "Authorization: Bearer $HARDCOUNT_KEY" \
     -H "Content-Type: application/json" \
     -d '{"external_customer_id":"acme-proxy","event_name":"tokens","quantity":"600000","idempotency_key":"use-it-up-1","dimensions":{"model":"claude-sonnet-4.5","token_type":"input"}}' \
     | jq '{id, quantity}'
   ```

   **You see:** the event. Make the call of step 4 again, and once more a few
   seconds later: at the first, Hardcount reads the new figure, and the second gets
   the `402`.

| Setting | Default | Means |
|---|---|---|
| `HARDCOUNT_URL` | required | Your Hardcount address |
| `HARDCOUNT_INGEST_KEY` | required | The usage-only key |
| `HARDCOUNT_ON_ERROR` | `serve` | What a call gets when Hardcount cannot answer (`429`, `5xx`, no connection) and no recent answer is held: `serve` or `refuse`. Serving can cost you usage on credit the customer does not have. |
| `HARDCOUNT_UNKNOWN_CUSTOMER` | `refuse` | A call with no customer, or one Hardcount does not know: `serve` or `refuse`. Such usage is held or lost, not billed. |
| `HARDCOUNT_LAST_ANSWER_SECONDS` | `300` | Whole seconds, 0 to 3600. How old the last answer for a customer may be when Hardcount cannot answer. A customer last refused stays refused until then. |
| `HARDCOUNT_TOP_UP_URL` | none | An `http://` or `https://` address in ASCII, with no spaces: your billing page, or the page where your app gives each customer their credit page. The `402` then reads `Top up at <address>.` Not one customer's credit page: every refused customer would see it. |

**How far past zero while Hardcount cannot answer,** with the defaults:

- **A customer served in the last 300 seconds** is served until their last answer
  is that old. At 2 calls a second of $0.01 each, that is $6. It is
  `HARDCOUNT_LAST_ANSWER_SECONDS` of usage.
- **A customer with no such answer** is served until Hardcount answers, with no
  limit: one not heard of since the proxy started, or in the last 300 seconds. With
  `HARDCOUNT_ON_ERROR=refuse` they are refused.
- **More than 200 asks a second** with one key get a `429`, which counts as no
  answer. An ask is made per customer, every 1 to 5 seconds while they call
  ([raise it](../api/rate-limits.md)).

What a caller gets:

| Status | When |
|---|---|
| `402` | The credit is used up |
| `403` | No active subscription, an unknown customer, one archived with `PATCH /v1/customers/{id}` (`"status": "archived"`), or no customer named |
| `503`, or `424` on the routes gated through LiteLLM's deployment hook (below; a LiteLLM later than 1.83.9 gates `generateContent` earlier and answers `503`) | Hardcount cannot answer and `HARDCOUNT_ON_ERROR` is `refuse`. Or the answer is not the gate's (the key was revoked, something else answers), or the plugin fails: these never serve. |

The text is in `error.message`, or in `detail` on `generateContent`, RAG and speech.

How it works:

- **The customer is the one LiteLLM bills:** what it logs as `end_user`.
- **An answer is kept for 1 to 5 seconds,** as Hardcount says, in each proxy
  worker. One ask for a customer is in flight at a time, and one that failed is
  not made again for a second. A worker holds the last 50,000 customers' answers.
- **The routes that make new work are gated:** chat, completions, messages,
  responses, embeddings, images, speech, batches and the pass-through routes. The
  native `generateContent` routes, `/v1/rag`, and the Azure and vLLM
  pass-through of a model in your config are gated through LiteLLM's
  deployment hook; with a fallback configured the check runs once per deployment
  tried.
- **A refused customer can still read what they have:** batches, files, stored
  responses. Through a pass-through route every call is asked about.
- **What goes wrong is logged** under `hardcount`, at most one line a second for
  each kind: no answer (a warning), an answer that is not the gate's, or a fault of
  the plugin (errors).

Limits:

- A websocket (realtime, responses, `/vertex_ai/live`) is asked about once, when it
  opens, so a long session can run past zero.
- A batch is asked about by the customer of the call that creates it. The
  customers named inside its file are not read.
- Token counting, MCP tool calls and an assistant's runs
  (`POST /v1/threads/{id}/runs`) are not gated.
- On 1.83.9 an `/azure` or `/vllm` call of a model in your config names no customer,
  so it is refused as one (`403`).

Not tested:

- A websocket after it opens.
- A proxy with several workers.
- Python below 3.13.

Tested with LiteLLM 1.83.9, on each change, and with 1.111.0 and 1.112.0, all on Python 3.13.

---

The steps end here. The rest of the page is reference: what lands in
Hardcount, what LiteLLM can lose, and the answers it gets.

## What lands in Hardcount

Each AI call becomes one usage event for each kind of token it has, on the
`tokens` meter. The `token_type` label tells them apart, and no token is
counted twice.
LiteLLM's `prompt_tokens` already includes the tokens read from and written
to the cache, so Hardcount takes those out of `input`.

| `token_type` | Quantity | Idempotency key |
|---|---|---|
| `input` | `prompt_tokens` minus the cache reads and cache writes | `<call>:input` |
| `cache_read` | `prompt_tokens_details.cached_tokens` or `cache_read_input_tokens`, if any | `<call>:cache_read` |
| `cache_write_5m` | cache writes with the 5-minute lifetime, if any | `<call>:cache_write_5m` |
| `cache_write_1h` | cache writes with the 1-hour lifetime, if any | `<call>:cache_write_1h` |
| `cache_write_30m` | OpenAI cache writes with the 30-minute lifetime, if any | `<call>:write_30m` |
| `cache_write_12h` | OpenAI cache writes with the 12-hour lifetime, if any | `<call>:write_12h` |
| `output` | `usage.completion_tokens` | `<call>:output` |

The idempotency key is a unique ID for each event. If LiteLLM sends the same
call again, Hardcount counts it once. Hardcount saves a call's events together, or
none of them. Each event is dated with the time the call ended.

`<call>` is LiteLLM's call ID, the same ID as the call's row in
LiteLLM's spend log, so a replay from that log counts each call once.
When the ID is longer than 240 characters (a `/v1/responses` ID can be
over 400), `<call>` is `sha256-` followed by the ID's SHA-256 in hex. For
chat completions, text completions and embeddings, that starts at 250
characters. On a
streamed `/v1/messages` call LiteLLM uses the client's `x-litellm-call-id`
header as the call ID. Two calls that send the same value count once in
Hardcount, as in LiteLLM's spend log, so don't reuse that header.

Each event also carries these labels (dimensions):

- `model`: the model family name that prices are set on. Hardcount turns
  LiteLLM's model name into it, for example `claude-sonnet-4-5-20250929`
  becomes `claude-sonnet-4.5`. It first removes provider and route
  prefixes such as `bedrock/`, `converse/`, `vertex_ai/`, `azure_ai/` and
  `anthropic.`, and Bedrock cross-region prefixes (`global.`, `us.`, `eu.`,
  `apac.`, `jp.`, `au.`, `us-gov.`). So
  `bedrock/global.anthropic.claude-opus-5-5` and
  `vertex_ai/claude-opus-4-6@default` become `claude-opus-5.5` and
  `claude-opus-4.6`. A Claude name matches only the model's id, or the id
  with a date or version ending. A name Hardcount does not know, such as
  `anthropic/claude-opus-4-9`, keeps the name exactly as LiteLLM sent it,
  prefix included. It has no price until you add one, and is logged as a
  warning
  ([how to price it](../ai-pricing.md#price-a-claude-model-hardcount-does-not-know)).
  An OpenAI or embedding name matches the same way: the model's id, or the
  id with a date or version ending (`-2025-08-07`, `-0125`, `-v2`). So
  `gpt-4o-2024-05-13` is priced as `gpt-4o`, although OpenAI lists another
  price for that older snapshot; to charge it its own rate, add a price
  that names its `model_raw`
  ([how](../ai-pricing.md#price-one-platforms-model-name-differently)).
  Any other OpenAI name, such as `gpt-5-pro`, `gpt-5.5-cyber` or an
  Azure deployment named `gpt-4o-eu`, keeps its own name and has no price
  until you add one.
- `model_raw`: the model name exactly as LiteLLM sent it. The name
  depends on the route. On the proxy's own routes, such as
  `/v1/chat/completions`, `/v1/messages` and `/v1/responses`, it is the
  `model` of the `model_list` entry, such as
  `anthropic/claude-sonnet-4-5-20250929`. On a pass-through route, such as
  `/anthropic/v1/messages`, it is the name the client sent, with no
  prefix, such as `claude-sonnet-4-5-20250929`. A price on `model_raw` must name each form
  your traffic shows.
- `context_tier`, on the events of a model with a higher price for long
  prompts: `prompt_up_to_100k` or `prompt_over_100k` on Claude Haiku 5.5,
  `prompt_up_to_272k` or `prompt_over_272k` on the OpenAI models with
  long-context prices (the GPT-6 and GPT-5.6 models, GPT-5.5, GPT-5.4 and
  their Pro models). The prompt counts input, cache reads and cache writes.
  For OpenAI it is `prompt_tokens`, the count LiteLLM's own cost compares
  with 272,000. Provider costs have no `context_tier`, so one cost covers
  both prices ([see your margin](../ai-pricing.md#see-your-margin)).
- `provider`: the provider, from LiteLLM's `custom_llm_provider`.
- `team_id`, when the call has one in `metadata`.
- `request_tags`, when the call has them in `metadata`: the tags, sorted
  and joined with commas.

Hardcount keeps the call ID only in the idempotency keys (`<call>`, above).
LiteLLM's `response_cost` and the call's other metadata
are not stored ([what cost is saved](#things-to-know)).

**Cache writes** cost more than input. On Anthropic: 1.25 times for the
5-minute lifetime and 2 times for the 1-hour one. On OpenAI's GPT-5.6 and
later: 1.25 times for the 30-minute lifetime and 2.5 times for the
12-hour one. LiteLLM reports how many write tokens used each lifetime,
under
`metadata.usage_object.prompt_tokens_details.cache_creation_token_details`,
and Hardcount bills each lifetime as its own `token_type`. The
`ai_models` recipe prices them. If you set your own prices, add a price
for each lifetime of each model, or those tokens are billed at $0 and show
as usage with no price.

If a record has cache writes but no usable split, Hardcount bills them as
`input`, below what the provider charges, and counts the call in
`hardcount_litellm_cache_write_unsplit_total`.

For the cost side (your margin), a call with writes of one lifetime takes
LiteLLM's own cost figures. A call with 1-hour writes, or with writes of
two lifetimes, takes its input and write costs from your
[provider cost rates](../ai-pricing.md#see-your-margin) instead:
LiteLLM 1.83.9's figures do not price the 1-hour writes correctly, and
LiteLLM gives one figure for all of a call's writes.

Hardcount builds from before this split saved a call's cache writes inside
one `input` event. If LiteLLM sends again a call that such a build saved
that way, Hardcount saves it the old way again. A cache-write row of that
call that Hardcount was holding is then not billed when you release it. So
its writes are not billed twice.

A streamed Claude call (Claude Code streams) usually arrives without the
split: LiteLLM 1.83.9 keeps only the usage of the last streamed event,
which carries no split. Its cache writes bill as `input` and count in
`hardcount_litellm_cache_write_unsplit_total`. The same happens to a
`/v1/responses` call to a Claude model when the proxy has a `post_call`
guardrail. LiteLLM's record then has a cache-write cost but no cache-write
count, and the call counts under `reason="no_count"`.

OpenAI's split arrives only from LiteLLM 1.111.0, on a `/v1/responses`
call. With LiteLLM 1.83.9, or on a `/v1/chat/completions` call, OpenAI's
cache writes have no split: they bill as `input`, and count in
`hardcount_litellm_cache_write_unsplit_total` when the record counts them.

**Calls that bill nothing.** A call LiteLLM answered from its own response
cache (`cache_hit` `true`) is skipped: the provider charged nothing for it.
A call LiteLLM reports as failed (`status` `failure`) is skipped too. Most
cost nothing, but a provider can bill a call that timed out or was
cancelled after it reached the provider. LiteLLM reports that call as
failed, so Hardcount bills nothing for it. On LiteLLM 1.111.0, a stream
cut off part-way arrives as failed with its tokens and a cost. Hardcount
bills nothing for it either, and counts it in
`hardcount_litellm_skipped_with_tokens_total{call_type="failure"}` with a
WARN. A failed call with no tokens and no cost is not counted.
Prompt-cache reads (`cache_read`) are a different thing, and are billed.

### Which LiteLLM calls bill

Hardcount bills a call by its token counts. It skips only kinds of calls whose
tokens it does not price.

- **Billed:** chat completions (`/v1/chat/completions`), text completions,
  embeddings, `/v1/messages` (Claude Code), `/v1/responses`, Gemini
  `generateContent` and `streamGenerateContent`, and LiteLLM's provider
  pass-through routes such as `/anthropic/v1/messages`. Through `/openai/*`
  pass-through, only chat completions carry tokens.
- **Not billed:** images, audio (speech, transcription, realtime, Vertex AI
  Live), moderation, rerank, search, OCR and video. Also batches, files,
  fine-tuning, assistants, vector stores, containers, evals, MCP tools,
  agent-to-agent (A2A) messages, and fetching or cancelling a stored
  response.

A skipped call that carries tokens is logged as a WARN with its
`call_type`, and counted in
`hardcount_litellm_skipped_with_tokens_total{call_type}`. Image calls on
`gpt-image-*` models do this every time; a call type that is new to you
there means LiteLLM sent usage that Hardcount does not bill. A failed call
that carries tokens or a cost counts under `call_type="failure"`, with the
WARN "skipped a failed call".

A model you have no price for is not charged: its usage shows as usage
with no price. Gemini models have no ready-made prices, so Gemini usage
shows that way until you price it. But if the plan has a price on the
`tokens` meter that does not name a `model`, that price charges it.

Known limits:

- LiteLLM 1.83.9's code does not pass a customer on `/vllm/*` and
  `/azure/*` pass-through calls, so Hardcount refuses them.
- A `/v1/responses` call that uses `file_search` on a provider without it
  makes two model calls, and LiteLLM reports the tokens of the second only.

## What LiteLLM can lose, and what to do

**LiteLLM's delivery to Hardcount can lose calls, in every version.**
Compare Hardcount's usage with LiteLLM's spend log after any outage, and
regularly, for example once a day. Send any missing calls again from the
spend log before the period's invoice is built:
[LiteLLM spend gap after an outage](../ops/runbook/litellm-spend-gap.md).

What is lost, and when, depends on LiteLLM's version, on the size of each
send, and on what else is in its queue. The three parts below give the
settings that keep losses small.

### Keep each send under the size limit

A send over the size limit is refused, and LiteLLM never sends a refused
send again, so every call in it is lost.

The limit is 32 MB (33,554,432 bytes) on this route, also when the request
passes through the nginx proxy of the Docker Compose setup and the quick
start. Over it, Hardcount answers
`413 batch_too_large` and saves nothing. That nginx stops bodies over
33 MB itself, with its own 413 page, before Hardcount sees them. If you put your own proxy in front
of Hardcount, give this route a limit above 32 MB (in nginx,
`client_max_body_size 33m`, as `deploy/compose/nginx.conf` does). Most
proxies default to far less.

LiteLLM sends the calls it has queued when the queue reaches
`DEFAULT_BATCH_SIZE` calls (512 unless you set it), or every
`DEFAULT_FLUSH_INTERVAL_SECONDS` (5 seconds). Each call's record carries
the prompt and the reply. Even with a one-word prompt, a 1.83.9 record is
7 to 9 KB, so a full default batch is about 4 MB.

A full default batch fits while its records average under 64 KB
(32 MB ÷ 512). With longer prompts, use one of the settings below.

Two settings keep a send smaller:

- **Set `DEFAULT_BATCH_SIZE`** in the proxy's environment. With 50, a send
  of short-prompt records is at most about 450 KB (50 × 9 KB) when no send
  is waiting to retry. A send waiting to retry lets the queue grow past that (see
  [Calls lost when nothing failed](#calls-lost-when-nothing-failed)). A
  smaller batch size has a cost: more sends start from a full queue, which
  LiteLLM retries for a shorter time
  ([What LiteLLM sends again](#what-litellm-sends-again-and-what-is-lost)).
- **With long prompts, leave the text out.** Add
  `turn_off_message_logging: true` under `litellm_settings`. LiteLLM then
  puts `redacted-by-litellm` in place of the prompt and the reply. Hardcount
  does not read either, so billing is the same. This setting applies to
  every logging callback of the proxy, not only Hardcount's.

A refused send shows in the proxy's log as `Generic API Logger Error
sending batch`. Hardcount counts its 413 on
`/v1/integrations/litellm/spend` in `hardcount_http_requests_total`. A 413
from a proxy in front of Hardcount never reaches it: look for it in that
proxy's log.

### What LiteLLM sends again, and what is lost

LiteLLM starts a send in two ways: every 5 seconds from a timer, or at
once when its queue reaches `DEFAULT_BATCH_SIZE`. What it does after a
failed send depends on its version and on how the send started.

| LiteLLM | A timeout, a connection error, or a 5xx such as 503 | A 4xx: 400, 401, 413, 429 |
|---|---|---|
| 1.83.9 (tested) | Lost. A refused or dropped connection is tried once more at once; nothing else is sent again. | Lost. |
| 1.84.0 and later, with `max_retries: 4` and `retry_delay: 5`: a send from the 5-second timer | Sent again up to 4 times, after 5, 10, 20 and 40 seconds (`retry_delay` doubles each time). Lost if the last try fails. | Lost. Never sent again. |
| 1.84.0 and later: a send started because the queue reached `DEFAULT_BATCH_SIZE` | Sent again after 5 and 15 seconds at most, then lost. This send runs as LiteLLM logging work, which LiteLLM stops after 20 seconds (`LOGGING_WORKER_MAX_TIME_PER_COROUTINE`). | Lost. Never sent again. |

The queue reaches the batch size within the 5 seconds once the proxy
handles more than about 100 calls a second with the default 512 (512
calls in 5 seconds), or more than about 10 with `DEFAULT_BATCH_SIZE=50`.
From there, most sends get only the shorter retries.

"Lost" means LiteLLM drops the whole send from its queue, and Hardcount
never sees those calls. While Hardcount restarts, it refuses connections.
It answers 503 while its database is out of reach, such as during a
failover, and when a send runs past the route's 30-second limit.

The 1.84.0 rows come from LiteLLM's source, which is the same up to
1.106.6, the newest release on 2026-10-31. Hardcount's own tests use
records from a 1.83.9 proxy.

### Calls lost when nothing failed

In every version, LiteLLM empties its whole queue when a send ends, and
keeps no copy of the calls that were not in that send:

- **A call queued while a send is in flight, or waiting to retry, can be
  dropped,** even when the send succeeds. The send's end empties the queue
  with that call still in it, unless a later send already carried it.
- **While a send waits to retry,** each new call past `DEFAULT_BATCH_SIZE`
  starts another send of the whole queue, which keeps growing. Such a send
  can pass the size limit and be refused, and a refused send is never sent
  again.

The rows that do arrive are counted once: a call sent twice comes back as
`deduplicated`. The calls LiteLLM dropped are found only by comparing with
its spend log, as above.

## Response

`POST /v1/integrations/litellm/spend` answers 200 with counts, plus an
`errors` list when some rows were refused. For a call whose `user` is not a
Hardcount customer yet, both of its events are held:

```json
{
  "accepted": 0,
  "deduplicated": 0,
  "held": 2,
  "skipped": 0,
  "cache_hits": 0,
  "after_close": 0,
  "no_price": 0,
  "not_on_plan": 0,
  "outside_subscription": 0
}
```

| Field | Meaning |
|---|---|
| `accepted` | New events Hardcount saved. |
| `deduplicated` | Events Hardcount already had, or already held, from an earlier send of the same call. |
| `held` | Events Hardcount kept but did not bill, because the customer or the `tokens` meter does not exist yet. See the next section. |
| `skipped` | Calls that bill nothing: a kind of call Hardcount does not bill (see [Which LiteLLM calls bill](#which-litellm-calls-bill)), a call with zero tokens, a failed call, or a LiteLLM response-cache hit. |
| `cache_hits` | The LiteLLM response-cache hits among `skipped`. LiteLLM's own spend counts them as $0. |
| `after_close` | Of `accepted`, events whose time was already invoiced, such as a replay after the invoice was built. To charge them, see [late usage](../concepts/usage-events.md#late-usage). A resent event counted in `deduplicated` is never counted here. |
| `no_price` | Of `accepted`, events no price of the customer's plan takes: usually a model the plan has no price for. To bill later calls, add a price for the model: from each subscriber's next billing period, or from now with `effective: from_now`. |
| `not_on_plan` | Of `accepted`, events in a billing period not invoiced yet, of a meter the customer's plan has no price for. |
| `outside_subscription` | Of `accepted`, events whose time no subscription of the customer bills. For example, there is none yet, or the call was before the plan started, or after it ended. |
| `errors` | Rows Hardcount refused and did not keep: a call with no `user` or no `id`, or a record that is not valid. |

The four counts `after_close`, `no_price`, `not_on_plan` and
`outside_subscription` say what Hardcount found when each event arrived.
They are not a promise:

- An event in none of them is not promised to be billed.
- Hardcount does not check the time after a period's end, while its
  invoice is not built yet.
- A later change, such as an added price, can change the outcome either
  way. A plan that starts later does not: it bills no usage from before it
  started.
- One delivery reads the customer's subscriptions once. A subscription
  change saved during that delivery can make a count wrong.

The invoice is the final answer
([what Hardcount found when the event arrived](../api-surface.md#what-hardcount-found-when-the-event-arrived)).

A refused row does not fail the batch. LiteLLM sees a 200 and treats the
batch as delivered, and does not send it again. So a row in `errors` is
lost unless you fix the call and send it again.

The status code answers a different question: could Hardcount save the batch
at all?

| Status | Meaning | What to do |
|---|---|---|
| 400 | The body is empty or not valid JSON. The batch was not saved. The message names the first bad record and its line, such as `invalid JSON body at line 3 (record 3)`. A body cut short names the line it ends on. | Fix that record. |
| `413 batch_too_large` | The body is over 32 MB. The batch was not saved. | Have LiteLLM send fewer records at once ([how](#keep-each-send-under-the-size-limit)). A batch this size gets this answer every time. |
| 413, from a proxy in front | Your own proxy's body limit for this route is below 32 MB. The batch did not reach Hardcount. | Raise that proxy's limit for this route above 32 MB ([how](#keep-each-send-under-the-size-limit)). |
| 401 | The API key is missing, wrong, revoked or expired. The batch was not saved. | Fix the `Authorization` header. |
| 403 | The key cannot send usage. Every Hardcount key type can, so this does not happen with a key Hardcount made. The batch was not saved. | Use a usage-only or secret key. |
| `429 rate_limited` | Too many requests. The batch was not saved. | Send the whole batch again after `Retry-After` seconds. |
| `503 authentication_unavailable` | Hardcount could not check the API key. The batch was not saved. | Send the whole batch again. |
| `503 ingest_unavailable` | Hardcount could not reach or write its usage store. It stopped at that call: calls before it in the batch were saved, the rest were not. | Send the whole batch again. |

When you send a batch again, rows that were saved before the failure come
back as `deduplicated`. LiteLLM sends a batch again only in the cases in
[What LiteLLM sends again, and what is lost](#what-litellm-sends-again-and-what-is-lost):
never after a 4xx, and on 1.83.9 only after a refused or dropped
connection.

## Usage for a customer Hardcount does not know yet

When a call's `user` matches no customer, or the `tokens` meter does not
exist, Hardcount holds the call's events instead of billing them:

- **Kept.** Each event is stored with its idempotency key, quantity,
  labels and time. Nothing is lost.
- **Shown.** The **Usage** page shows a notice such as "2 usage rows held:
  customer 'acme-2' does not exist yet", with what to do.
  `GET /v1/usage-events/held` returns the same list.
- **Released once.** Create the customer (or the meter), then click
  **Release** on the notice, or call:

  ```bash
  curl -s -X POST "$HARDCOUNT/v1/usage-events/held/release" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" \
    -d '{"external_customer_id":"acme-2"}'
  ```

  Each held event becomes a usage event under its original idempotency
  key and time, so a call LiteLLM sent again after you created the
  customer is not counted twice. Releasing twice adds nothing. If the
  `user` value had a typo, pass `"customer_id":"hc_cus_…"` to release
  into the right customer. One release takes at most 5,000 events;
  `more_to_release` counts the rest, and releasing again takes them.
- **Resent after the customer exists.** If LiteLLM sends a held call again
  after you create the customer, Hardcount records it then and marks the held
  events released. There is nothing left to release for that call.
- **Discarded, if wrong.** **Discard** (or `POST
  /v1/usage-events/held/discard`) marks the events as never to be billed.
  Hardcount keeps them as a record. If LiteLLM sends a discarded call again,
  even after you create the customer, it is counted as `deduplicated` and
  not billed.

**What a release counts.** A released event counts toward the billing
period its time falls in, the same rule as any late usage
([the decision](../adr/120-invoice-grace-period-for-late-usage.md)). The release
answer counts what Hardcount found for each event when it wrote it, the same
way as the counts above:

- `in_open_period`: in a billing period not invoiced yet, and a price of
  the plan that bills that time takes it. Events Hardcount does not check
  count here too: after the end of the subscription's current period.
- `no_price`: in a billing period not invoiced yet, and that plan prices
  the meter but no price takes the event (a model with no price).
- `not_on_plan`: in a billing period not invoiced yet, on a meter the plan
  does not price. Add the meter to the plan if later usage should be
  charged.
- `outside_open_period`: before the day the subscription started, after it
  ended, or in a period whose invoice is already built. For a customer created after the calls, this is the usual case.
  To charge for it, see [late usage](../concepts/usage-events.md#late-usage).

The invoice is the final answer. Events whose meter still does not exist
stay held, counted in `still_held`.

The Usage page lists the 200 customers whose usage was held most recently.
When more are held, the notice says how many it does not list. `GET
/v1/usage-events/held` returns `total_customers` and `total_rows` for all
of them.

## Things to know

- **Put a new usage key in place before you revoke the old one.** Hardcount
  answers `401` to a key that no longer works: revoked, expired or
  mistyped. LiteLLM then drops its usage sends, which are lost. The plugin
  refuses every call with `503`, "The credit check is not set up
  correctly.", whatever `HARDCOUNT_ON_ERROR` says, and a proxy that
  restarts with that key stops at start-up. Set `HARDCOUNT_INGEST_KEY` to
  the new key, restart the proxy, then revoke the old key.
- **A call's cost is LiteLLM's figure where Hardcount can use it, and it
  never sets the bill.**
  - What the customer pays comes from your prices in Hardcount.
  - What a call cost you is LiteLLM's figure for each kind of token, from
    the record's `cost_breakdown`. Hardcount saves it on each event when it
    arrives: `output_cost` on `output`, `cache_read_cost` on `cache_read`,
    `cache_creation_cost` on `cache_write_5m`, and the rest of `input_cost`
    on `input` (LiteLLM's `input_cost` includes cache reads and cache
    writes).
  - A provider discount set in LiteLLM
    ([`cost_discount_config`](https://docs.litellm.ai/docs/proxy/provider_discounts))
    is taken off each figure. LiteLLM's margin (`cost_margin_config`) is left
    out: it is a fee on top, not what the provider charges. To change a
    model's cost, set its prices in LiteLLM, under the model's `model_info`
    ([custom pricing](https://docs.litellm.ai/docs/proxy/custom_pricing)).
  - LiteLLM's `response_cost` is one total for the whole call, which can
    span up to five events. So Hardcount never saves it on an event.
  - Your [provider costs](../ai-pricing.md#see-your-margin) (`PUT
    /v1/provider-costs`) are used where LiteLLM's figure cannot be. They
    take no LiteLLM discount.
    - Every event of the call: when the record has no `cost_breakdown`,
      when its figures hold LiteLLM's margin, and with a discount that its
      figures do not match or that is below 0 or above 1.
    - `input` and `cache_read`: there were cache reads but no
      `cache_read_cost`.
    - `input` and the cache writes: there were 1-hour writes, which LiteLLM
      1.83.9 prices wrong; or there is no `cache_creation_cost`, or it is
      more than the rest of `input_cost`.
    - `input`: LiteLLM priced cache writes the record does not count.
    - Any event whose figure is below zero.
- **A Bedrock application inference-profile ARN, a `bedrock/<region>/`
  path, or an aggregator's own name** (such as
  `openrouter/anthropic/claude-sonnet-4.6`) does not match a model. Its
  usage keeps the raw name and has no price until you add one.
- **Claude on AWS Bedrock or Google Vertex has a different provider.**
  The `provider` label comes from LiteLLM's `custom_llm_provider`. Claude
  through Bedrock arrives as `bedrock`, and through Vertex as `vertex_ai`,
  not `anthropic`. Provider costs match on provider, so add costs for
  `bedrock` or `vertex_ai` too, for the events that take your provider
  costs. Without them, those events have no cost, and the margin report
  counts them as unresolved.
- **The `tokens` meter must exist.** Without it, each event is held, the
  same as for an unknown `user`, until you create the meter and release
  it.
- **One Hardcount account for each API key.** Each key belongs to one
  account, a separate set of customers, data and keys. A LiteLLM proxy that
  serves several accounts must send each account's usage with that
  account's key. A field in the call's metadata cannot choose the account.

**Next:** [see your margin per customer](../ai-pricing.md#see-your-margin).
