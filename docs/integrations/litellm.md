# LiteLLM integration

LiteLLM is an open-source proxy that sits between your app and many AI
providers. This page connects it to Hardcount, in 6 steps. **At the end,** each
AI call your customers make is priced usage in Hardcount, and the proxy refuses
a customer whose prepaid credit has run out.

Not using LiteLLM? Send usage with the API instead: see [Send usage and get
your first invoice](../first-invoice.md).

## What you will do

1. Load prices for your models, in one call.
2. Create a customer on the plan.
3. Make a usage-only key, and add Hardcount to the proxy's config.
4. Set `user` on every call to the customer's ID.
5. Check that a call became usage, and see its price.
6. Add the plugin, so the proxy refuses a customer whose credit has run out.

Selling no prepaid credit? Stop after step 5. Step 6 needs steps 1 to 4 too: the
credit goes down only as usage arrives.

**LiteLLM version:** this page is written for 1.112.0, which each change is
tested with. The plugin is also tested with 1.113.4. An older LiteLLM loses more
calls, and bills some Claude calls too little:
[what is different](litellm-reference.md#older-litellm-versions).

## Before you start

1. **Hardcount running, and a secret API key.** From the `hardcount` folder
   of the [quick start](../quick-start.md), save its address and the test
   secret key it saved. You also need `jq`, a tool that reads JSON (macOS:
   `brew install jq`; Debian or Ubuntu: `sudo apt install jq`).

   ```bash
   export HARDCOUNT=http://localhost:8080
   export HARDCOUNT_KEY=$(jq -r .secret_key_test deploy/compose/quickstart-credentials.json)
   ```

2. **LiteLLM, with its database client,** in one Python environment. This page
   was tested on Python 3.13:

   ```bash
   pip install 'litellm[proxy]==1.112.0' prisma==0.11.0
   ```

   Install the client even with no database. Without it, LiteLLM answers a
   batch or fine-tuning call that Hardcount refuses with `500`, not `402` or
   `403`; the call is still not sent. LiteLLM's Docker image
   `ghcr.io/berriai/litellm:1.112.0` has the client already.

3. **Your provider's API key,** such as Anthropic's. With none yet, step 3 shows
   how LiteLLM can answer by itself.

Do steps 1 and 2 before LiteLLM sends its first call. Hardcount refuses
usage that arrives before the customer or the meter exists, and stores
nothing of it. You can send it again later, but a plan does not bill calls
from before it started
([an unknown customer](litellm-reference.md#usage-for-a-customer-hardcount-does-not-know-yet)).

## 1. Load prices for your models

Make a plan from the built-in price list, `ai_models`. It prices Claude and
OpenAI models; for one provider's, add `providers` to the body, such as
`"providers": ["anthropic"]`
([what it creates and prices](../ai-pricing.md#price-lists)). It also makes
the `tokens` meter, which counts the usage.

```bash
PLAN_ID=$(curl -s -X POST "$HARDCOUNT/v1/price-lists/ai_models/plans" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name": "LiteLLM", "code": "litellm"}' | jq -r '.id')
echo "$PLAN_ID"
```

**You see:** the plan ID, such as `hc_pln_…`. If it prints `null`, the
call was refused: run it without the `jq` part to see why. A code another plan
has is refused, so use another.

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

## 3. Add Hardcount to the proxy config

First create a usage-only key for the proxy. It can send usage, read a
customer's live credit balance and ask whether to serve one. It cannot refund,
void, or read your customers or invoices
([key types](../api/authentication.md#key-types)).

```bash
curl -s -X POST "$HARDCOUNT/v1/api-keys" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"LiteLLM proxy","key_type":"ingest"}' | jq -r '.raw_key'
```

**You see:** the key, such as `hc_ingest_test_…`. It is shown only this
once. In the dashboard, **API keys → Create API key → Usage only** makes the
same key. A key from v0.12.0 or earlier no longer works after an upgrade
([why](../upgrades.md#your-api-keys-stop-working)): make a new one.

Then write your `litellm_config.yaml`. `model_list` has one Claude model, as an
example. `callback_settings` sends a record of each finished call to Hardcount.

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
    # These three make LiteLLM send a failed batch again.
    # A call can still be lost: see "Before you bill real customers".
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

**You see:** the proxy starts on port 4000. Leave it running. Open a second
terminal for the next steps, and set `HARDCOUNT`, `HARDCOUNT_KEY` and
`LITELLM_MASTER_KEY` there to the same values.

- **On a server,** `endpoint` starts with `https://<your-hardcount-host>`.
- **LiteLLM in a Docker container, on the same computer as Hardcount:** use
  `http://host.docker.internal:8080` in place of `http://localhost:8080`, which
  is the container itself. On Linux, start the container with
  `--add-host=host.docker.internal:host-gateway` for that name to work.
- **Do not put a secret key in this file.** It would work, but it can do
  everything in the account.

## 4. Set `user` on every call

Hardcount finds the customer by LiteLLM's `user` field: it must equal the
external ID of a customer you created in Hardcount (step 2). Set it on
every call your app sends to the proxy. Make one now:

```bash
curl -s http://localhost:4000/v1/chat/completions \
  -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "claude-sonnet-4-5",
       "messages": [{"role": "user", "content": "Hello"}],
       "user": "acme-proxy",
       "metadata": {"team_id": "team_engineering"}}' \
  | jq -c '.error // (.usage | {prompt_tokens, completion_tokens})'
```

**You see:** the call's token counts, such as
`{"prompt_tokens":10,"completion_tokens":20}`, or the error if it failed.
`metadata.team_id` is optional: it becomes a label on the usage.

With the OpenAI SDK, point `base_url` at the proxy and pass `user` in the
same way. Calling LiteLLM as a Python library (`litellm.completion()`)
does not go through the proxy, so the proxy config above does not apply.

The customer is the first of these that a call carries: the
`x-litellm-customer-id` header, the `x-litellm-end-user-id` header, `user`.

**The call names the customer, so whoever makes the call chooses who is billed.**
A virtual key does not choose it: not by its `user_id`, its alias or its metadata.
If your customers call the proxy with keys of their own, put a service of yours in
front, and let nothing reach the proxy but through it. The service knows the
customer by the key. It drops both headers from what the caller sent, and sets
`x-litellm-customer-id` itself, which goes before anything in the body. Nothing on
the proxy, or in Hardcount, does this for you.

A call without `user` is refused, and the refused row is lost
([what Hardcount answers](litellm-reference.md#response)).

### Clients that cannot set `user`: Claude Code and Codex

Claude Code (`/v1/messages`) and Codex-style clients (`/v1/responses`) do
not send `user`. Have them send the customer's external ID in the
`x-litellm-customer-id` header instead. For Claude Code, set
`ANTHROPIC_CUSTOM_HEADERS="x-litellm-customer-id: acme-proxy"` where it runs.

Without the header:

- Claude Code calls arrive with Claude Code's own user ID (its
  `metadata.user_id`, which includes the session) as the customer. No
  customer has that ID, so Hardcount refuses them.
- A call with no customer at all is refused, as above.

The client chooses this header, so whoever runs the client chooses the
customer it is billed to. Give the header only to clients you trust.

## 5. Check that it worked

1. **Wait about 5 seconds** after the call of step 4, so LiteLLM sends it to
   Hardcount.
2. **List the customer's usage.** The usage list takes Hardcount's own
   customer ID, so the first command looks it up from the external ID.

   ```bash
   CUSTOMER_ID=$(curl -s "$HARDCOUNT/v1/customers?external_id=acme-proxy" \
     -H "Authorization: Bearer $HARDCOUNT_KEY" | jq -r '.data[0].id')
   curl -s "$HARDCOUNT/v1/usage-events?customer_id=$CUSTOMER_ID&limit=5" \
     -H "Authorization: Bearer $HARDCOUNT_KEY" | jq -c '.data[] | {quantity, dimensions}'
   ```

   **You see:** one line for each event, newest first, with the counts from
   step 4, such as:

   ```text
   {"quantity":"20","dimensions":{"model":"claude-sonnet-4.5","model_raw":"anthropic/claude-sonnet-4-5-20250929","provider":"anthropic","team_id":"team_engineering","token_type":"output"}}
   {"quantity":"10","dimensions":{"model":"claude-sonnet-4.5","model_raw":"anthropic/claude-sonnet-4-5-20250929","provider":"anthropic","team_id":"team_engineering","token_type":"input"}}
   ```

   The events also show on the **Usage** page in the dashboard. Nothing
   there after a minute? Look for `Generic API Logger` in the proxy's log.

3. **See what the usage will bill.** The customer's first invoice is issued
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

Your calls are now billed. Read [Before you bill real
customers](#before-you-bill-real-customers) next, also if you stop here.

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

3. **Stop the proxy, and start it again** with two more variables:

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

   **You see:** an error with `"code":"402"` and the message `Your prepaid credit
   is used up. Top up to continue.`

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

**Who is refused:** a customer whose credit is used up gets `402`. One with no
active subscription, an archived or unknown one, and a call that names no customer
get `403`. For one you let use more than their credit, turn off **Stop when
credit runs out** on their page.

**When Hardcount cannot answer, the plugin serves,** unless you set
`HARDCOUNT_ON_ERROR=refuse`:

- A customer served in the last 300 seconds is served until that answer is 300
  seconds old. At 2 calls a second of $0.01 each, that is $6.
- A customer refused in the last 300 seconds stays refused until that answer is
  300 seconds old.
- A customer with no answer in the last 300 seconds is served until Hardcount
  answers, with no limit. Decide whether that suits you before you bill real
  customers. With `refuse`, they get `503`, or `424` on some routes.

Every setting, status and limit of the plugin:
[LiteLLM reference](litellm-reference.md#the-plugin).

## Before you bill real customers

**LiteLLM can lose calls on their way to Hardcount, in every version.** A lost
call is not billed, and takes nothing off the customer's credit.

1. **Give the proxy a database,** so that it keeps a spend log: its own record of
   each call. Generate the client once in the Python environment of the proxy
   (tested with Node.js installed):

   ```bash
   prisma generate --schema "$(python -c 'import litellm, os; print(os.path.join(os.path.dirname(litellm.__file__), "proxy", "schema.prisma"))')"
   ```

   Then start the proxy with `DATABASE_URL=postgresql://…`, an empty Postgres
   database of its own. It makes its tables.

2. **Compare Hardcount's usage with the spend log** once a day, and after any
   outage, and send missing calls again before the period's invoice is built
   ([how](../ops/runbook/litellm-spend-gap.md)).
3. **Long prompts?** Set `turn_off_message_logging: true` under
   `litellm_settings`. A send over 32 MB is refused, with every call in it, and
   this leaves the text out, for every logging callback of the proxy
   ([why](litellm-reference.md#keep-each-send-under-the-size-limit)).
4. **Before you stop the proxy,** stop new calls and wait 15 seconds. If its log
   shows `retrying request`, wait until that ends. Otherwise the last calls are
   not sent.

## More about LiteLLM

These are on the [LiteLLM reference](litellm-reference.md) page:

- <a id="what-lands-in-hardcount"></a>[What lands in Hardcount](litellm-reference.md#what-lands-in-hardcount): the events and labels a call becomes.
- <a id="cached-tokens-that-are-not-billed"></a>[Cached tokens that are not billed](litellm-reference.md#cached-tokens-that-are-not-billed).
- <a id="calls-and-tokens-that-bill-nothing"></a><a id="which-litellm-calls-bill"></a>[Which LiteLLM calls bill](litellm-reference.md#which-litellm-calls-bill), and which bill nothing.
- <a id="what-litellm-can-lose-and-what-to-do"></a>[What LiteLLM can lose, and what to do](litellm-reference.md#what-litellm-can-lose-and-what-to-do).
- <a id="keep-each-send-under-the-size-limit"></a>[Keep each send under the size limit](litellm-reference.md#keep-each-send-under-the-size-limit).
- <a id="what-litellm-sends-again-and-what-is-lost"></a>[What LiteLLM sends again, and what is lost](litellm-reference.md#what-litellm-sends-again-and-what-is-lost).
- <a id="calls-lost-when-the-proxy-stops"></a>[Calls lost when the proxy stops](litellm-reference.md#calls-lost-when-the-proxy-stops).
- <a id="older-litellm-versions"></a>[Older LiteLLM versions](litellm-reference.md#older-litellm-versions).
- <a id="response"></a>[What Hardcount answers to a send](litellm-reference.md#response).
- <a id="usage-for-a-customer-hardcount-does-not-know-yet"></a>[Usage for a customer Hardcount does not know yet](litellm-reference.md#usage-for-a-customer-hardcount-does-not-know-yet).
- <a id="things-to-know"></a>[Things to know](litellm-reference.md#things-to-know): changing the key, what a call cost you, Bedrock and Vertex, several accounts.

**Next:** [see your margin per customer](../ai-pricing.md#see-your-margin).
