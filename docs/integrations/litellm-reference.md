# LiteLLM reference

What Hardcount does with the calls a LiteLLM proxy sends it, what can be lost on
the way, and every setting of the plugin. To connect a proxy, start with the
[LiteLLM integration](litellm.md), in 6 steps.

| You want to know | Read |
|---|---|
| The plugin's settings, and who it refuses | [The plugin](#the-plugin) |
| How a call becomes usage, and which calls bill | [What lands in Hardcount](#what-lands-in-hardcount) |
| How calls get lost, and how to lose fewer | [What LiteLLM can lose](#what-litellm-can-lose-and-what-to-do) |
| What the counts and errors of a send mean | [Response](#response) |
| Why the plugin refused a call | [What a caller gets](#what-a-caller-gets) |
| Why a call's usage was refused, and how to send it again | [Usage for a customer Hardcount does not know yet](#usage-for-a-customer-hardcount-does-not-know-yet) |

## The plugin

The plugin asks Hardcount before each call whether to serve the customer
([set it up](litellm.md#6-stop-a-customer-whose-credit-has-run-out)). Its settings
are environment variables of the proxy:

| Setting | Default | Means |
|---|---|---|
| `HARDCOUNT_URL` | required | Your Hardcount address |
| `HARDCOUNT_INGEST_KEY` | required | The usage-only key |
| `HARDCOUNT_ON_ERROR` | `serve` | What a call gets when Hardcount cannot answer (`429`, `5xx`, no connection) and no recent answer is held: `serve` or `refuse`. Serving can cost you usage on credit the customer does not have. |
| `HARDCOUNT_UNKNOWN_CUSTOMER` | `refuse` | A call with no customer, or one Hardcount does not know: `serve` or `refuse`. Such usage is refused, not billed. |
| `HARDCOUNT_LAST_ANSWER_SECONDS` | `300` | Whole seconds, 0 to 3600. How old the last answer for a customer may be when Hardcount cannot answer. A customer last refused stays refused until then. |
| `HARDCOUNT_TOP_UP_URL` | none | An `http://` or `https://` address in ASCII, with no spaces: your billing page, or the page where your app gives each customer their credit page. The `402` then reads `Top up at <address>.` Not one customer's credit page: every refused customer would see it. |

### How far past zero while Hardcount cannot answer

With the defaults:

- **A customer served in the last 300 seconds** is served until their last answer
  is that old. At 2 calls a second of $0.01 each, that is $6. It is
  `HARDCOUNT_LAST_ANSWER_SECONDS` of usage.
- **A customer with no such answer** is served until Hardcount answers, with no
  limit: one not heard of since the proxy started, or in the last 300 seconds. With
  `HARDCOUNT_ON_ERROR=refuse` they are refused.

### What a caller gets

| Status | When |
|---|---|
| `402` | The credit is used up |
| `403` | No active subscription, an unknown customer, one archived with `PATCH /v1/customers/{id}` (`"status": "archived"`), or no customer named |
| `503`, or `424` on the routes gated through LiteLLM's deployment hook (below) | Hardcount cannot answer and `HARDCOUNT_ON_ERROR` is `refuse`. Or the answer is not the gate's (the key was revoked, something else answers), or the plugin fails: these never serve. |

The text is in `error.message`, or in `detail` on `generateContent`, RAG and speech.

### How it works

- **The customer is the one LiteLLM bills:** what it logs as `end_user`.
- **An answer is kept for 1 to 5 seconds,** as Hardcount says, in each proxy
  worker. A worker holds the last 50,000 customers' answers.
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

### Limits

- A websocket (realtime, responses, `/vertex_ai/live`) is asked about once, when it
  opens, so a long session can run past zero.
- A batch is asked about by the customer of the call that creates it. The
  customers named inside its file are not read.
- Token counting, MCP tool calls and an assistant's runs
  (`POST /v1/threads/{id}/runs`) are not gated.

**Not tested:**

- A websocket after it opens.
- A proxy with several workers.
- Python below 3.13.

Tested with LiteLLM 1.112.0 on each change, and once with 1.83.9, 1.111.0 and 1.113.4, all on Python 3.13.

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

The idempotency key is a unique ID for each event. Hardcount saves a call's
events together, or none of them. If LiteLLM sends the same call again, the
first record stays and the second adds nothing, even when the two split the
prompt differently. Each event is dated with the time the call ended.

`<call>` is LiteLLM's call ID, the same ID as the call's row in
LiteLLM's spend log, so a replay from that log counts each call once.
When the ID is longer than 240 characters (a `/v1/responses` ID can be
over 400), `<call>` is `sha256-` followed by the ID's SHA-256 in hex. For
chat completions, text completions and embeddings, that starts at 250
characters. On an embedding call and a Gemini `streamGenerateContent` call,
LiteLLM uses the client's `x-litellm-call-id` header as the call ID. Two that
send the same value count once in Hardcount, as in LiteLLM's spend log, so
don't reuse that header.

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
  Provider costs have no `context_tier`, so one cost covers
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
12-hour one. Hardcount bills each lifetime as its own `token_type`. The
`ai_models` price list has a price for each. If you set your own prices, add a price
for each lifetime of each model, or those tokens are billed at $0 and show
as usage with no price.

If a record has cache writes but no usable split, Hardcount bills them as
`input`, below what the provider charges, and counts the call in
`hardcount_litellm_cache_write_unsplit_total`. Writes that `prompt_tokens`
does not include are not billed
([below](#cached-tokens-that-are-not-billed)).

For the cost side (your margin), a call with writes of one lifetime takes
LiteLLM's own cost figures. A call with 1-hour writes, or with writes of
two lifetimes, takes its input and write costs from your
[provider cost rates](../ai-pricing.md#see-your-margin) instead:
LiteLLM gives one figure for all of a call's writes, and an older LiteLLM
prices the 1-hour ones wrong.

OpenAI's split arrives only on a `/v1/responses` call. On a
`/v1/chat/completions` call OpenAI's cache writes have no split: they bill as
`input`, and count in `hardcount_litellm_cache_write_unsplit_total` when the
record counts them.

### Cached tokens that are not billed

If you run a gateway of your own between LiteLLM and Claude, have it repeat
the cache counts in the last event of a stream. LiteLLM drops the counts when
that event has `null` or `0` for them, and the cached tokens go unbilled.
Nothing in Hardcount shows it.

Hardcount expects `prompt_tokens` to include the cached tokens. An older
LiteLLM leaves them out for some Claude calls on Bedrock
([below](#older-litellm-versions)). When the cached tokens do not fit in `prompt_tokens`, Hardcount logs a WARN
with the call's ID and counts the call: reads in
`hardcount_litellm_cache_read_not_in_prompt_total`, writes in
`hardcount_litellm_cache_write_unsplit_total`.

### Calls and tokens that bill nothing

**Calls that bill nothing.** A call LiteLLM answered from its own response
cache (`cache_hit` `true`) is skipped: the provider charged nothing for it.
A call LiteLLM reports as failed (`status` `failure`) is skipped too. Most
cost nothing, but a provider can bill a call that timed out or was
cancelled after it reached the provider. LiteLLM reports that call as
failed, so Hardcount bills nothing for it. A stream
the provider cuts off arrives as failed with its tokens and a cost. Hardcount
bills nothing for it either, and counts it in
`hardcount_litellm_skipped_with_tokens_total{call_type="failure"}` with the
WARN "skipped a failed call". A failed call with no tokens and no cost is not counted.
When it is the client that disconnects, LiteLLM reports the call as a success
with the tokens used so far, and Hardcount bills those.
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
there means LiteLLM sent usage that Hardcount does not bill.

A model you have no price for is not charged: its usage shows as usage
with no price. Gemini models have no ready-made prices, so Gemini usage
shows that way until you price it. But if the plan has a price on the
`tokens` meter that does not name a `model`, that price charges it.

Known limit:

- A `/v1/responses` call that uses `file_search` on a provider without it
  makes two model calls, and LiteLLM reports the tokens of the second only.

## What LiteLLM can lose, and what to do

**LiteLLM's delivery to Hardcount can lose calls, in every version.**
Compare Hardcount's usage with LiteLLM's spend log after any outage, and
regularly, for example once a day. Send any missing calls again from the
spend log before the period's invoice is built:
[LiteLLM spend gap after an outage](../ops/runbook/litellm-spend-gap.md).

What is lost, and when, depends on the size of each send and on how it
started. The parts below give the settings that keep losses small.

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
the prompt and the reply. Even with a one-word prompt, a record is 15 to
17 KB, so a full default batch is about 9 MB.

A full default batch fits while its records average under 64 KB
(32 MB ÷ 512). With longer prompts, use one of the settings below.

Two settings keep a send smaller:

- **Set `DEFAULT_BATCH_SIZE`** in the proxy's environment. With 50, a send
  of short-prompt records is about 850 KB (50 × 17 KB) when no send is
  waiting to retry. While one waits, new calls queue behind it, and the next
  send carries all of them, so it can still pass the limit. A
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
failed send depends on how the send started. With `max_retries: 4` and
`retry_delay: 5`:

| The send | A timeout, a connection error, or a 5xx such as 503 | A 4xx: 400, 401, 413, 429 |
|---|---|---|
| From the 5-second timer | Sent again up to 4 times, after 5, 10, 20 and 40 seconds (`retry_delay` doubles each time). Lost if the last try fails. | Lost. Never sent again. |
| Started because the queue reached `DEFAULT_BATCH_SIZE` | Sent again after 5 and 15 seconds at most, then lost. | Lost. Never sent again. |

The queue reaches the batch size within the 5 seconds once the proxy
handles more than about 100 calls a second with the default 512 (512
calls in 5 seconds), or more than about 10 with `DEFAULT_BATCH_SIZE=50`.
From there, most sends get only the shorter retries.

"Lost" means LiteLLM drops the whole send from its queue, and Hardcount
never sees those calls. While Hardcount restarts, it refuses connections.
It answers 503 while its database is out of reach, such as during a
failover, and when a send runs past the route's 30-second limit.

### Calls lost when the proxy stops

The calls LiteLLM has not sent yet when it stops never reach Hardcount, even
with a normal stop. After a normal stop they are in its spend log, if the
proxy has a database, so compare after each restart
([how](../ops/runbook/litellm-spend-gap.md)). A proxy that is killed or
crashes can lose its last calls from the log too.

To have none to send again, stop new calls and wait 15 seconds before you stop
the proxy. If its log shows `retrying request`, wait until that ends.

### The older config form

The older form is `success_callback: ["generic_api"]`, with the address in
the `GENERIC_LOGGER_ENDPOINT` environment variable and the header in
`GENERIC_LOGGER_HEADERS` (`Authorization=Bearer hc_ingest_test_…`). It
takes no retry settings, so a send that fails is lost, except that a refused
or dropped connection is tried once more. Use the form of
[step 3](litellm.md#3-add-hardcount-to-the-proxy-config).
With either form, Hardcount accepts a single record, a list of records
(`json_array`, the default), or records one a line (`log_format: ndjson`, any
number of them).
A record you build by hand can name the customer in `user`, in place of the
`end_user` LiteLLM sends.

### Older LiteLLM versions

Upgrade to 1.112.0 if you can. Older versions differ as follows. Where a line
names no version, it was seen on 1.83.9, and the versions between were not
checked.

**Billed too little:**

- **Claude cache writes on a streamed call** (Claude Code streams), and on
  every Claude call through Bedrock Converse, arrive without the split. They
  bill as `input`. So does a `/v1/responses` call to a Claude model when the
  proxy has a `post_call` guardrail. OpenAI's split arrives from 1.111.0.
- **Claude on Bedrock, streamed through `/v1/messages`, before 1.99.0:** the
  cached tokens go unbilled, or some of the input does. If you cannot
  upgrade, use the `bedrock/converse/` route
  (`model: bedrock/converse/anthropic.claude-…`).
- **A streamed `/anthropic/*` pass-through call** reports no tokens when
  `ANTHROPIC_API_BASE` is not Anthropic's own address, and bills nothing. Use
  `/v1/messages`.
- **Two streamed `/v1/messages` calls with the same `x-litellm-call-id`
  header** share a call ID, and the second does not bill.
- **A stream whose client disconnects** sends Hardcount no record, and bills
  nothing.
- **`/azure/*` and `/vllm/*` pass-through calls** name no customer. The
  plugin answers `403`, and without the plugin Hardcount refuses their usage.

**Lost:**

- **Before 1.84.0 no failed send is sent again,** whatever `max_retries`
  says, except that a refused or dropped connection is tried once more.
- **A call queued while a send is in flight can be dropped,** even when the
  send succeeds.
- **Calls made just before the proxy stops** are not in the spend log either,
  so no comparison finds them. Always wait the 15 seconds.

**After you upgrade,** the calls under "Billed too little" bill in full, so
those customers' next invoices are higher. Claude cache writes then bill at
the cache-write price in your plan, not the input price. If no price in the
plan takes `cache_write_5m` and `cache_write_1h`, they bill nothing: add those
prices first.

## Response

`POST /v1/integrations/litellm/spend` answers 200 with counts, plus an
`errors` list when some calls were refused. For one call of `acme-proxy` and
one of `acme-2`, which is not a Hardcount customer:

```json
{
  "accepted": 2,
  "deduplicated": 0,
  "skipped": 0,
  "cache_hits": 0,
  "after_close": 0,
  "no_price": 0,
  "not_on_plan": 0,
  "outside_subscription": 0,
  "errors": [
    {"id": "chatcmpl-AZx81kq4ZtR2", "error": "customer \"acme-2\" not found"}
  ]
}
```

| Field | Meaning |
|---|---|
| `accepted` | New events Hardcount saved. |
| `deduplicated` | Events of calls Hardcount already had from an earlier send. |
| `skipped` | Calls that bill nothing: a kind of call Hardcount does not bill (see [Which LiteLLM calls bill](#which-litellm-calls-bill)), a call with zero tokens, a failed call, or a LiteLLM response-cache hit. |
| `cache_hits` | The LiteLLM response-cache hits among `skipped`. LiteLLM's own spend counts them as $0. |
| `after_close` | Of `accepted`, events whose time was already invoiced, such as a replay after the invoice was built. To charge them, see [late usage](../concepts/usage-events.md#late-usage). A resent event counted in `deduplicated` is never counted here. |
| `no_price` | Of `accepted`, events no price of the customer's plan takes: usually a model the plan has no price for. To bill later calls, add a price for the model: from each subscriber's next billing period, or from now with `effective: from_now`. |
| `not_on_plan` | Of `accepted`, events in a billing period not invoiced yet, of a meter the customer's plan has no price for. |
| `outside_subscription` | Of `accepted`, events whose time no subscription of the customer bills. For example, there is none yet, or the call was before the plan started, or after it ended. |
| `errors` | Calls Hardcount refused and did not keep: the customer or the `tokens` meter does not exist, the call has no `user` or no `id`, or the record is not valid. |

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

A refused call does not fail the batch. LiteLLM sees a 200, treats the
batch as delivered, and does not send it again. So a call in `errors` is
not billed unless you fix the cause and
[send it again](#usage-for-a-customer-hardcount-does-not-know-yet).

The status code answers a different question: could Hardcount save the batch
at all?

| Status | Meaning | What to do |
|---|---|---|
| 400 | The body is empty or not valid JSON. The batch was not saved. The message names the first bad record and its line, such as `invalid JSON body at line 3 (record 3)`. A body cut short names the line it ends on. | Fix that record. |
| `413 batch_too_large` | The body is over 32 MB. The batch was not saved. | Have LiteLLM send fewer records at once ([how](#keep-each-send-under-the-size-limit)). A batch this size gets this answer every time. |
| 413, from a proxy in front | Your own proxy's body limit for this route is below 32 MB. The batch did not reach Hardcount. | Raise that proxy's limit for this route above 32 MB ([how](#keep-each-send-under-the-size-limit)). |
| 401 | The API key is missing, wrong, revoked or expired. The batch was not saved. | Fix the `Authorization` header. |
| 403 | The key cannot send usage. Every Hardcount key type can, so this does not happen with a key Hardcount made. The batch was not saved. | Use a usage-only or secret key. |
| 429, from a proxy in front | Your own proxy's request limit. The batch did not reach Hardcount. | Raise that limit for this route, then send the whole batch again. |
| `503 authentication_unavailable` | Hardcount could not check the API key. The batch was not saved. | Send the whole batch again. |
| `503 ingest_unavailable` | Hardcount could not reach or write its usage store. It stopped at that call: calls before it in the batch were saved, the rest were not. | Send the whole batch again. |

When you send a batch again, rows that were saved before the failure come
back as `deduplicated`. LiteLLM sends a batch again only in the cases in
[What LiteLLM sends again, and what is lost](#what-litellm-sends-again-and-what-is-lost):
never after a 4xx.

## Usage for a customer Hardcount does not know yet

When a call's `user` matches no customer, or the `tokens` meter does not
exist, Hardcount refuses the call. It stores nothing of it, bills nothing,
and does not keep it for later.

**How you find out:**

- The metric `hardcount_litellm_refused_calls_total` rises, by `reason`:
  `customer_not_found`, `meter_not_found`, `no_customer` or `invalid`.
  [Alert on it](../ops/runbook/monitoring.md).
- The server logs one WARN for each refused call, `litellm: refused a call`.
  It names the customer ID the call carried, LiteLLM's call ID, the model,
  the token counts and the time the call ended. It has no prompt or answer
  text.

**What to do:**

1. Create the customer or the meter, or have your app send the right `user`.
2. Send the calls again from LiteLLM's spend log:
   [LiteLLM spend gap](../ops/runbook/litellm-spend-gap.md#send-refused-calls-again).
   You can correct a wrong `user` on the way. A call Hardcount already has is
   not billed twice.

A call sent again is billed in the period it ended in. Two kinds of call are
stored but not billed, and you charge them by hand
([late usage](../concepts/usage-events.md#late-usage)):

- a call from before the customer's plan started;
- a call in a period whose invoice is already built.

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
    Do this for a model LiteLLM has no price for: it reports a cost of `0`,
    and your margin looks too good.
  - Your [provider costs](../ai-pricing.md#see-your-margin) (`PUT
    /v1/provider-costs`) are used where LiteLLM's figure cannot be. They
    take no LiteLLM discount.
    - Every event of the call: when the record has no `cost_breakdown`, or
      every figure in it is 0 although the call cost something, as on
      streamed Gemini calls; when its figures hold LiteLLM's margin; and
      with a discount that its figures do not match or that is below 0 or
      above 1.
    - `input` and `cache_read`: there were cache reads but no
      `cache_read_cost`.
    - `input` and the cache writes: there were 1-hour writes; or there is no
      `cache_creation_cost`, or it is more than the rest of `input_cost`.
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
- **One Hardcount account for each API key.** Each key belongs to one
  account, a separate set of customers, data and keys. A LiteLLM proxy that
  serves several accounts must send each account's usage with that
  account's key. A field in the call's metadata cannot choose the account.

**Next:** [see your margin per customer](../ai-pricing.md#see-your-margin).
