# AI pricing reference

**New to Hardcount?** Start with [Send usage and get your first
invoice](first-invoice.md). It runs every call in order. This page assumes
you did it, so `HARDCOUNT`, `HARDCOUNT_KEY` and `CUSTOMER_ID` are set in your
terminal. For a step-by-step walk from a provider's token counts to the
invoice, see [Bill for AI tokens by model](guides/bill-for-ai-tokens.md);
this page is the reference behind it.

## Words on this page

| Word | Meaning |
|---|---|
| Dimensions | Labels on a usage event, such as `model` and `token_type`. |
| Price | One usage rate of a plan: a meter, the labels an event must carry (`dimension_match`), and an amount per unit. |
| Used plan | A plan a subscription has used. A price change on it applies from each subscriber's next billing period. A subscriber who joins the plan after the change pays it from the join, unless the same subscription was on the plan earlier in that period. |

## Ready-made recipes

A recipe creates, in one call, a monthly plan and its
prices: one for each model and kind of token. The built-in recipe,
`ai_models`, has a price for each model in the table below, by provider.
Its prices bill the `tokens` meter. If you have a meter with that event
name, the recipe uses it. If not, the recipe creates it. Each price is the
provider's public list price plus the markup you set, if any. You can
change any price later. The recipe also saves your
[provider costs](#see-your-margin) for the providers you take: each is the
list price, without the markup. A cost you saved before is left alone,
unless it is exactly the list price: that one counts as the list's, and
updating the plan from a later list changes it. It
creates nothing else: set webhook endpoints under **Webhooks**.

| Provider (`providers`) | Models it prices | Kinds of token (`token_type`) |
|---|---|---|
| `anthropic` | `claude-fable-5.2`, `claude-mythos-5.2`, `claude-fable-5.1`, `claude-mythos-5.1`, `claude-opus-5.5`, `claude-sonnet-5.5`, `claude-haiku-5.5` (two prices, by `context_tier`), `claude-fable-5`, `claude-mythos-5`, `claude-opus-5`, `claude-sonnet-5`, `claude-opus-4.8`, `claude-opus-4.7`, `claude-opus-4.6`, `claude-opus-4.5`, `claude-opus-4.1`, `claude-opus-4`, `claude-sonnet-4.6`, `claude-sonnet-4.5`, `claude-sonnet-4`, `claude-haiku-4.5`, `claude-3.5-sonnet`, `claude-3.5-haiku`, `claude-3-opus`, `claude-3-sonnet`, `claude-3-haiku` | `input`, `output`, `cache_read`, `cache_write_5m`, `cache_write_1h` |
| `openai` | `gpt-6.3-astra`, `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6.1-sol`, `gpt-6.1-terra`, `gpt-6-astra`, `gpt-6-sol`, `gpt-6-luna`, `gpt-5.6-sol`, `gpt-5.6-terra`, `gpt-5.6-luna`, `gpt-5.5`, `gpt-5.5-pro`, `gpt-5.4`, `gpt-5.4-pro` (each of these with two prices, by `context_tier`), `gpt-5.4-mini`, `gpt-5.4-nano`, `gpt-5.3-codex`, `gpt-5.2`, `gpt-5.2-pro`, `chat-latest`, `gpt-5.1`, `gpt-5.1-codex`, `gpt-5.1-codex-max`, `gpt-5.1-codex-mini`, `gpt-5.1-chat`, `gpt-5.1-chat-latest`, `gpt-5`, `gpt-5-codex`, `gpt-5-chat`, `gpt-5-chat-latest`, `gpt-5-mini`, `gpt-5-nano`, `gpt-4.1`, `gpt-4.1-mini`, `gpt-4.1-nano`, `gpt-4o`, `gpt-4o-mini`, `gpt-4-turbo`, `gpt-3.5-turbo`, `o1`, `o1-pro`, `o1-mini`, `o3`, `o3-pro`, `o3-mini`, `o4-mini`, `text-embedding-3-large`, `text-embedding-3-small`, `text-embedding-ada-002` | `input`, `output`, `cache_read` where the model has it, and `cache_write_30m` and `cache_write_12h` on the GPT-6 and GPT-5.6 models |

Send the model name exactly as the table shows it, in the `model`
dimension. A LiteLLM proxy does this for you: Hardcount turns a name such as
`claude-sonnet-4-5-20250929` into `claude-sonnet-4.5`.

- **A Claude name matches a model only when it is the model's id, or the id
  with a date or version ending,** such as `-20250929`, `-v1:0`,
  `@20250805` or `@default`. Bedrock, Google Cloud and Foundry prefixes are
  removed first. A name Hardcount does not know, such as
  `anthropic/claude-opus-4-9`, is never priced as an older model. It keeps
  the name LiteLLM sent, and has no price until you add one
  ([how](#price-a-claude-model-hardcount-does-not-know)).
- **The name LiteLLM sends depends on the route.** On the proxy's own
  routes, such as `/v1/chat/completions` and `/v1/messages`, it is the
  `model` of the proxy's `model_list` entry, with its provider prefix:
  `anthropic/claude-sonnet-4-5-20250929`. On a pass-through route, such as
  `/anthropic/v1/messages`, it is the name the client sent, with no
  prefix, such as `claude-sonnet-4-5-20250929`. Both become `claude-sonnet-4.5` in `model`;
  `model_raw` keeps each as sent.
- **An OpenAI name matches a model the same way: the model's id, or the id
  with a date or version ending,** such as `-2025-08-07`, `-0125` or
  `-v2`. So `gpt-4o-2024-05-13` is priced as `gpt-4o`, although OpenAI
  lists another price for that snapshot. Any other name, such as
  `gpt-5-pro`, `gpt-5.5-cyber` or `gpt-6.1-sol-healthcare`, keeps its
  own name and has no price until you add one. On Azure, LiteLLM sends
  your deployment's name: a deployment named `gpt-4o-eu` has no price
  until you add one for that name.
- **Some models have two prices, by the prompt's length:** Claude Haiku 5.5
  over 100,000 tokens, and the OpenAI models marked in the table over
  272,000. A call whose prompt is longer pays the higher prices, for every
  token of the call, output included. The prompt counts input, cache reads
  and cache writes, and exactly 100,000 or 272,000 is short. Their events
  carry `context_tier`: `prompt_up_to_100k` or `prompt_over_100k` for
  Haiku 5.5, `prompt_up_to_272k` or `prompt_over_272k` for OpenAI.
  - Haiku 5.5's prices both name `context_tier`. If you price it
    yourself, put `context_tier` in every price: a price without it prices
    both at one rate.
  - An OpenAI model's price for short prompts names no `context_tier`, as
    before, and its price for long prompts names `prompt_over_272k`. On a
    long prompt both match, and the one with the extra label wins
    ([how a price is picked](#how-hardcount-picks-the-price-for-an-event)).
    A plan without the long prices bills a long prompt at the short rate.
  - A provider cost has no `context_tier`, so the recipe saves the price
    for short prompts as the cost. Where Hardcount uses that cost, your
    margin on longer prompts reads too high
    ([see your margin](#see-your-margin)).
- **The prices are Anthropic's list prices, plus your markup.** On Bedrock and Google Cloud,
  a regional endpoint costs you 10% more than global for Claude 4.5 and
  later models; the recipe charges the same for both. Fast mode, US-only
  inference and batch prices are not applied.
- **OpenAI's prices are from its pricing page on 2026-12-13, plus your
  markup.** Models the page no longer lists keep their last published
  price. The list bills some calls below what OpenAI charges you:
  - **Cache writes on GPT-5.6 and later** cost 1.25x input for the
    30-minute lifetime, or 2.5x for the 12-hour one. The list prices both,
    as `cache_write_30m` and `cache_write_12h`. LiteLLM 1.111.0 and later
    report them on a `/v1/responses` call. LiteLLM 1.83.9, and a
    `/v1/chat/completions` call, give no split by lifetime: those writes
    bill as `input`, at 1x
    ([how](integrations/litellm.md#what-lands-in-hardcount)).
  - **Fast mode and regional processing** cost more than the standard
    rate: regional processing adds 10% for models released on or after
    March 5, 2026. The list bills both at the standard rate.
  - **The newest models the list prices are the GPT-6 models.** A newer
    model has no price, so its usage is not billed until you add one. Nor
    do OpenAI's specialized models (such as the `-cyber`, `-healthcare` and
    `-law` ones) or its search models, such as `gpt-5-search-api`.
- **Per-call tool fees are not billed,** for any provider: web search, at
  $10 per 1,000 searches on both Anthropic and OpenAI, or OpenAI's file
  search. Hardcount bills tokens only, so these fees are not in your
  margin either. The search results count in the call's input tokens, so
  they bill as `input`.

The plan gets every provider's prices unless you name the ones you want
in `providers`: `["anthropic"]`, `["openai"]`, or both. With both, one
customer on the plan can use both providers' models. A recipe applies once
in each mode. To add the other provider's models later, tick it when you
[update the plan](#update-a-plan-from-the-list).

Earlier releases had a recipe for each provider, `anthropic_style` and
`openai_style`. If you applied one, `ai_models` counts as applied: applying
it returns that install and creates nothing
([upgrading](upgrades.md#migration-00288-one-recipe-for-anthropic-and-openai)).

To see the recipes, and to apply one for OpenAI's models with your own
plan name:

```bash
curl -s "$HARDCOUNT/v1/recipes" -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -c '[.data[] | {key, name, providers}]'
curl -s -X POST "$HARDCOUNT/v1/recipes/ai_models/instantiate" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"providers": ["openai"], "overrides": {"plan_name": "GPT API", "markup_percent": 30}}' \
  | jq -c '{recipe_key, plans: .created_objects.plan_ids}'
```

**You see:** the recipe and its providers, then the recipe you applied and
its new plan:

```text
[{"key":"ai_models","name":"AI models token pricing","providers":["anthropic","openai"]}]
{"recipe_key":"ai_models","plans":["hc_pln_…"]}
```

The overrides are `currency` (`USD`, `EUR` or `GBP`), `plan_name`,
`plan_code` and `markup_percent`. A plan in EUR or GBP takes the list's USD
figures as amounts in its own currency: a $3.00 list price is €3.00 on a EUR
plan.

- **`markup_percent` raises every price by that percentage:** 30 makes a
  $1.00 list price $1.30. It is from 0 to 1000, and 0 when left out. Send
  a number or a string holding one, such as `30` or `"12.5"`. When the
  list price is your cost, your margin is markup ÷ (100 + markup): 30
  gives 23.08% (`margin_bps` 2308, shown as 23.1%), not 30%.
- **Hardcount does not round a marked-up price.** A markup that would give
  a price more than 12 decimal places is refused with 422, naming the
  price. A markup with at most two decimal places, such as `12.5` or
  `7.25`, fits every price of the recipe.
- **The markup counts only when the list writes the prices:** at install,
  when you [update the plan](#update-a-plan-from-the-list) and when you
  [make another plan](#another-plan-from-the-same-list). Between
  those they are ordinary prices: you change one as any other. The install
  record keeps the markup it was given, as `"30"`.
- **Applying a recipe a second time returns the setup it made the first
  time,** so the overrides count only on the first apply, the markup
  included. A second apply with a markup or other value the first would
  refuse is refused too.

### Update a plan from the list

A release can bring a new version of `ai_models`, with new models or new
prices. A plan the recipe made keeps its prices until you update it. Its
page says which list made it, such as "Made from the price list “AI models
token pricing”, version 2.0.0, at a 30% markup, for Anthropic."

1. On the plan's page, click **Update prices**. The dialog shows what the
   list in this release changes on the plan, at its markup and providers.
   Change the markup or tick a provider, and it shows the changes again.
2. Read what changes: each price with its rate now and the list's, the new
   prices, and the [provider costs](#see-your-margin) to save. A changed
   price counts as a price you edit by hand does: at once on a plan no
   customer has used. On a used one, the dialog asks **When does it
   count?** Pick **From each customer's next billing period** (the
   default) or **From now**. Through the API, send
   `"effective": "from_now"` to `POST /v1/plans/{id}/update-prices`.
3. Read what stays as it is, with the reason:
   - **Edited by you:** you changed the rate the list wrote. The line shows
     the list's rate beside yours.
   - **Set by you:** the list has this price too, but no rate the list wrote
     is on record for it, such as a price you added before the list did.
   - **Removed by you.**
   - **No longer in the list.**
   - **Provider not taken:** the plan has these prices, but you did not tick
     their provider. They stop following the list; tick the provider to keep
     them following it.
   - **Would clash with another price:** the plan has another price for the
     same events.

   A provider cost you changed stays as it is too. A price the list never
   had, such as one for your own model or for one route, is never touched,
   and the dialog does not list it.
4. Click **Update prices**. It writes exactly what the dialog shows. If a
   price or cost the dialog lists, or the list itself, changed after the
   dialog showed it, nothing is written: the dialog shows the new changes
   under "The preview changed". Check them, then click again. Changing the
   rate of a price the list never had does not stop the update.

- **A price at exactly the list's rate at your markup counts as the
  list's,** whether the list wrote it or you typed it, and the next list
  change updates it. So does a cost at exactly the list's cost. The dialog
  counts the ones it has not yet recorded as the list's in one sentence,
  such as "3 prices and 2 costs already match the list and will follow it
  again."
- **To make a price you edited follow the list again,** type the list's
  rate (shown under **Edited by you**), then update.
- **The costs it saves are the list's,** under `anthropic` and `openai`.
  They are used for usage that arrives without its own cost
  ([which](#see-your-margin)). If that usage goes through Bedrock, Google
  Cloud or Azure, type its costs yourself. Your margin is not your markup: a
  30% markup gives 23.08%.

Through the API, preview the update at a 30% markup, then make it with the
preview's `fingerprint`:

```bash
curl -s -X POST "$HARDCOUNT/v1/plans/$PLAN_ID/update-prices/preview" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" -d '{"markup_percent": 30}' \
  | tee preview.json | jq -c '{to, markup_percent, up_to_date, changes: (.prices.changes | length), left_alone: [.prices.left_alone[].kind]}'
jq '{markup_percent, providers, fingerprint}' preview.json \
  | curl -s -X POST "$HARDCOUNT/v1/plans/$PLAN_ID/update-prices" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" -d @- | jq -c '{to, markup_percent}'
```

**You see,** for an Anthropic plan made at another markup, with one price
you edited:

```text
{"to":{"key":"ai_models","version":"2.0.0"},"markup_percent":"30","up_to_date":false,"changes":134,"left_alone":["edited"]}
{"to":{"key":"ai_models","version":"2.0.0"},"markup_percent":"30"}
```

If anything the preview shows changed after it, such as a price or cost it
lists, or the list itself, the update answers `409` `price_list_changed`
and writes nothing: preview again. Changing the rate of a price the list
never had leaves the preview valid.

### Another plan from the same list

A second tier, or one customer on a negotiated rate, is another plan from
the list at another markup. Say your customers are on the 30% plan, and Bob
agreed to 20%:

1. On **Pricing → Recipes**, click **New plan** on the list. The form is
   the install's: type the plan's name and ID and a markup of 20, and
   untick **OpenAI**. New customers get the plan only if you tick **New
   customers get this plan**.
2. Click **Create plan**. The new plan's page says "Made from the price list
   “AI models token pricing”, version 2.0.0, at a 20% markup, for
   Anthropic." It updates from the list as the first plan does.
3. On Bob's page, click **Move** and pick the new plan. His usage so far is
   billed at the old plan's prices, and the new plan bills from now.

- **An ID another plan has is refused,** and nothing is made: type another.
- **The plan saves the list's provider costs** as the install does, so a
  plan with a provider the first plan did not take gets that provider's
  costs too. A cost you changed stays as it is.

Through the API, the list need not be installed:

```bash
curl -s -X POST "$HARDCOUNT/v1/recipes/ai_models/plans" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"overrides": {"plan_name": "AI API at 20%", "plan_code": "ai_api_20", "markup_percent": 20}, "providers": ["anthropic"]}' \
  | jq -c '{code, used, price_list}'
```

**You see:**

```text
{"code":"ai_api_20","used":false,"price_list":{"key":"ai_models","version":"2.0.0","markup_percent":"20","providers":["anthropic"]}}
```

## Price a model a recipe does not cover

Add a price to the plan. It names the meter, the labels an event must carry
(`dimension_match`), and the rate. It bills each unit at
`unit_amount_cents`, the price of one unit in cents, which can be a
fraction: `0.0002` cents per token is $2.00 per million tokens. The price
takes the plan's currency.

1. **Find the `tokens` meter and your plan.**

   ```bash
   METER_ID=$(curl -s "$HARDCOUNT/v1/meters?limit=100" -H "Authorization: Bearer $HARDCOUNT_KEY" \
     | jq -r '.data[] | select(.event_name == "tokens") | .id')
   PLAN_ID=$(curl -s "$HARDCOUNT/v1/plans?limit=100" -H "Authorization: Bearer $HARDCOUNT_KEY" \
     | jq -r '.data[] | select(.name == "GPT API") | .id')
   echo "$METER_ID $PLAN_ID"
   ```

   This reads your 100 newest meters and plans. If you have more, add
   `&offset=100` to look further ([Lists](api-surface.md#lists)).

   **You see:** the two IDs, such as `hc_mtr_… hc_pln_…`.

2. **Add the price.**

   ```bash
   jq -n --arg meter "$METER_ID" \
       '{meter_id: $meter, dimension_match: {model: "my-model", token_type: "input"},
         unit_amount_cents: "0.0002"}' \
     | curl -s -X POST "$HARDCOUNT/v1/plans/$PLAN_ID/prices" \
       -H "Authorization: Bearer $HARDCOUNT_KEY" \
       -H "Content-Type: application/json" \
       -d @- | jq -c '{id, dimension_match, unit_amount_cents, effective}'
   ```

   **You see:**
   `{"id":"hc_prc_…","dimension_match":{"model":"my-model","token_type":"input"},"unit_amount_cents":"0.0002","effective":"next_period"}`

`effective` says when it applies. On a plan no subscription has used it is
`now`. On a used plan it is `next_period`: each subscriber pays it from
their next billing period, and the period already open keeps the prices it
started with. A subscriber who joins the plan after the change pays it from
the moment they join ([Change a price](#change-a-price)). Add one price for
each kind of token you sell. Other plans that price the `tokens` meter are
not changed.

## How Hardcount picks the price for an event

- **One price for each event.** A price takes an event whose labels include
  every label of the price. When several prices of the plan take an event,
  the one with the most labels bills it. So nothing is counted twice.
- **One price for each model and kind of token.** Kinds of token do not
  overlap, so with one price for each `{model, token_type}`, every event
  fits exactly one price. This is what the recipes do.
- **A broad price and finer prices together.** A price for a whole model
  (`{"model": "my-model"}`) next to prices for each kind of token bills the
  kinds of token that have no price of their own. A price with no labels
  takes every event no other price takes.
- **Two prices that could tie are refused.** Two prices with the same
  number of labels that could both take one event, such as
  `{"model": "a"}` and `{"token_type": "input"}`, have no winner. The second
  one is refused with 409 `price_conflict`, which names the first. Add a
  label to one of them, or give a shared label another value.

**Usage that no price takes is not billed.** The usual cause is a new model
name. Hardcount makes and sends the invoice without that usage. It takes
nothing from the customer's credit either, so the gate keeps serving a
customer with credit left, however much of it they send. The gate asks about
the customer, not the model: one whose credit is used up is refused for every
model. You see it in seven places:

- the answer that sent the event: `billing_status: "no_price"` on its 201,
  or a `no_price` count on a batch or a LiteLLM delivery, counted in
  `hardcount_usage_unbilled_total{reason="no_price"}`. It is what Hardcount found
  when the event arrived. An event with no `billing_status` is not
  promised to be billed
  ([what Hardcount found when the event arrived](api-surface.md#what-hardcount-found-when-the-event-arrived));
- the **Usage no price bills** card on Home, and `GET /v1/usage/unpriced`:
  the last 30 days, one line per plan, meter and labels, `no_price` and
  `not_on_plan` both. A line is keyed by plan, meter and the labels the
  meter's prices name: the plan's own prices on the meter, or any plan's
  when the plan has none on it. Its **Add price** opens the plan's price
  dialog filled in. On a tokens meter, type the rate per 1M tokens, as the
  plan's rate card shows it. A line leaves as soon as the plan has a price
  for that usage, from now or from the next period. With a price from the
  next period, usage keeps arriving unbilled until each customer's period
  ends, and the list no longer shows it;
- the `usage.unpriced` webhook: once an hour, the same lines for the usage
  that arrived since the last event, while it keeps coming
  ([event](api/webhook-events.md#usageunpriced));
- the "not billed" row of the customer's usage, on the customer page and
  in `GET /v1/customers/{id}/usage` (the current billing period, unless
  you pass `from` and `to`), marked `no_price`;
- the warning on the invoice preview, which gives the quantity;
- the `hardcount_usage_unpriced_quantity_total{mode}` metric;
- a server log line when the invoice is made.

To bill it from now on, add a price: from now, or from each customer's
next billing period. Usage from before the price stays unbilled unless you
bill it with a one-off invoice
([runbook](ops/runbook/usage-with-no-price.md)).

## Change a price

A price's rate changes with `PATCH /v1/plans/{id}/prices/{price_id}`, and
`DELETE` removes it. Its meter and labels never change: for other events,
add another price. Each billing period of a subscription pays the plan's
prices as they were at the period's start, and each change made from now
from its instant. If the subscription joined the plan during the period,
it pays them as they were when it first joined the plan in that period.
So:

- On a plan no subscription has used, a change applies at once
  (`effective: now`).
- On a used plan, it applies from each subscriber's next billing period
  (`effective: next_period`). The period already open keeps the prices it
  started with.
- On a used plan, send `"effective": "from_now"` in the body (on a
  `DELETE`, `?effective=from_now`) and the change applies from now, in the
  periods already open too. Usage before the change keeps the old rate,
  and the invoice shows each rate on its own line. Say Acme takes a price
  from 1¢ to 3¢ on the 10th. Bob's 2,000 units before the 10th bill $20.00
  at the old rate, and his 2,000 after it bill $60.00 at the new one. A new
  price is refused with 409 `price_conflict` when it ties with a price some
  open period still bills, a price you removed from the next period
  included. Remove that one from now first.
- A new subscription that starts on the plan after a change pays it from
  its start.

  So a subscription that starts later on the day of a change follows the
  change from its first period. It pays the new rate, bills a price added
  earlier, and does not bill a price removed earlier.

On the dashboard, open the plan under **Pricing**. Its **Usage prices**
card shows the prices per 1M tokens. When every price has a token type, as
on a plan of Anthropic's models only, the card is a rate card: one row per
model, with a column per token type. A plan with OpenAI's models lists its
prices one per row instead, because the three embedding prices have no
token type. Type a model's name in the search box to find its prices.
Select a price to change or remove it. On
a plan no customer has used, the change applies at once. On a used plan,
the add, change and remove dialogs ask when the change counts. Pick **From
each customer's next billing period** (the default) or **From now**. The
page does not list a price you removed from the next period. If a new price
from now ties with one, the dialog names it. Remove that price from now
through the API, with
`DELETE /v1/plans/{id}/prices/{price_id}?effective=from_now`, or choose
the next period.

## Price a Claude model Hardcount does not know

A Claude name from LiteLLM that Hardcount does not know keeps, in `model`,
the name exactly as LiteLLM sent it; the event's `model_raw` shows the same
name. The name depends on the route: `anthropic/claude-opus-4-9` on the
proxy's own routes, and `claude-opus-4-9` on a pass-through route such as
`/anthropic/v1/messages`. Price each name your traffic shows, as in [Price
a model a recipe does not cover](#price-a-model-a-recipe-does-not-cover),
with one price for each kind of token. This example adds the first name to
the recipe's plan "AI API":

```bash
# Your 100 newest plans. With more, add &offset=100 to look further.
CLAUDE_PLAN_ID=$(curl -s "$HARDCOUNT/v1/plans?limit=100" -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -r '.data[] | select(.name == "AI API") | .id')
jq -n --arg meter "$METER_ID" \
    '{meter_id: $meter, dimension_match: {model: "anthropic/claude-opus-4-9", token_type: "input"},
      unit_amount_cents: "0.0015"}' \
  | curl -s -X POST "$HARDCOUNT/v1/plans/$CLAUDE_PLAN_ID/prices" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" \
    -d @- | jq -c '{dimension_match, effective}'
```

**You see,** on a plan a subscription has used (on an unused plan,
`effective` is `now`):
`{"dimension_match":{"model":"anthropic/claude-opus-4-9","token_type":"input"},"effective":"next_period"}`

If a later release learns the model and renames it, the price stops
matching, and the usage shows as not billed until you price the new name.

## Price one platform's model name differently

Each event keeps the name LiteLLM sent in `model_raw`, such as
`vertex_ai/claude-opus-4-6@default`. That name depends on the route the
call took, so check the `model_raw` values your usage shows and price each
one. To charge a name another rate,
add a price with one more label than the recipe's price for the model:
`model_raw` beside its labels. The price with more labels wins. This
example charges Claude Opus 4.6 input tokens sent under that name $5.50
per million, on the recipe's plan "AI API":

```bash
# Your 100 newest plans. With more, add &offset=100 to look further.
CLAUDE_PLAN_ID=$(curl -s "$HARDCOUNT/v1/plans?limit=100" -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -r '.data[] | select(.name == "AI API") | .id')
jq -n --arg meter "$METER_ID" \
    '{meter_id: $meter,
      dimension_match: {model: "claude-opus-4.6", model_raw: "vertex_ai/claude-opus-4-6@default", token_type: "input"},
      unit_amount_cents: "0.00055"}' \
  | curl -s -X POST "$HARDCOUNT/v1/plans/$CLAUDE_PLAN_ID/prices" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" \
    -d @- | jq -c '{dimension_match, effective}'
```

**You see,** on a plan a subscription has used (on an unused plan,
`effective` is `now`):
`{"dimension_match":{"model":"claude-opus-4.6","model_raw":"vertex_ai/claude-opus-4-6@default","token_type":"input"},"effective":"next_period"}`

- Keep `model` in the price. `{model_raw, token_type}` beside the recipe's
  `{model, token_type}` has as many labels, and both could take one event,
  so it is refused with 409 `price_conflict`.
- A model with two prices by prompt length has a recipe price that names
  `context_tier`, so a price for one of its names needs four labels:
  `model`, `model_raw`, `context_tier` and `token_type`, one price for each
  tier. For an OpenAI model, name `prompt_up_to_272k` in the price for
  short prompts.
- **To charge a whole platform another rate,** name `provider` instead of
  `model_raw`: `{"model": "claude-opus-4.6", "provider": "bedrock",
  "token_type": "input"}` bills every Bedrock call whose name Hardcount
  turns into `claude-opus-4.6`, by any route. `provider` is LiteLLM's
  `custom_llm_provider`. For a model with two prices by prompt length, add
  `context_tier` too, in a price for each tier.
- **A `model_raw` price and a `provider` price for the same model and kind
  of token tie.** Both have three labels and could take one event, so the
  second is refused with 409 `price_conflict`. To keep both, give one all
  four labels: `model`, `provider`, `model_raw` and `token_type`.

## Sell prepaid credit (a prepaid commit)

A prepaid commit is credit a customer pays for up front, such as $9,000 for
$10,000 of credit. You sell it on a top-up: an invoice with one line that
carries `commit_granted_cents`, which stays an unnumbered draft until it is
paid. Its payment issues it and adds the credit, and later usage invoices
in the same currency draw it down. Every call, what the customer sees, and how to
top up automatically: [Sell prepaid credit](guides/sell-prepaid-credit.md).

### Tax on prepaid credit

With a tax provider on, Hardcount charges tax once: on the credit purchase,
not on the usage. A top-up's price is before tax, and the tax is added on
top when the top-up is created. The usage invoices the credit pays carry no
tax.

At 10% tax, the commit above costs $9,000 plus $900 of tax: $9,900. The tax
is on the price paid, not on the $10,000 of credit. A later usage invoice of
$1,000 carries no tax, and the credit pays all of it, so the $10,000 of
credit pays for $10,000 of usage.

- **You see:** the top-up, its page, its email and its PDF show the price,
  the tax and the total. A usage invoice's lines have tax 0 and
  `"tax_reason": "paid_from_prepaid_credit"`. The dashboard marks them "Paid
  from prepaid credit", and the PDF says the tax was charged when the credit
  was bought.
- **When the tax provider cannot answer,** the top-up is not created: `422`
  when it cannot tax the customer, for example with no country on their
  billing details, and `503` when it is down. Fix the details, or try again.
- **A top-up can be paid for 60 days** after it was made. After that no
  payment starts on it and none is recorded: **Collect payment**,
  **Record a payment** and **Email payment link** answer `409` `topup_too_old`, and its page says the
  offer has expired. A payment that started before then still goes
  through. Withdraw the top-up and sell the credit again.
- **A top-up keeps the tax worked out when it was made.** After a tax rate,
  your tax setup or the customer's billing details change, withdraw the
  unpaid top-ups and sell them again.
- **Refunds:** refunding unused credit gives back its share of the tax.
  A lost dispute gives back none: the tax on that payment stays charged,
  and its notice says so
  ([how a refund works](adr/080-paid-commit-cn-relief.md)).
- **Money received for credit goes on a top-up,** a bank transfer too:
  record the payment on the top-up. A grant (`POST /v1/credits/grant`) is
  for free credit only, and never carries tax.
- **Free (promotional) credit** pays usage invoices the same way. Nobody
  paid for it, so it carried no tax.
- **If your account starts charging tax later,** credit it sold before then
  was sold without tax, and the usage that credit pays carries none.
- **Tax-inclusive prices** (**Settings → Tax**) apply to invoices you make
  by hand. A top-up's price is always before tax.

With Stripe Tax, the top-up's line is sent with the account's **Default
product tax code**, as every line is. The default, `txcd_10103001`, is
software as a service bought by a business. If you sell credit to people
for their personal use, set `txcd_10103000`
([Tax](ops/tax-calculation.md#stripe-tax)).

Tax rules for prepayments differ by country. Taxing the purchase fits
credit for one service at one rate. Before you sell credit with tax on,
check with your tax adviser:

- if the credit can be spent on services taxed at different rates;
- if you sell in a US state that taxes a prepayment when it is used, not
  when it is bought;
- what your top-ups must say about the credit they sell.

[The decision and its reasons](adr/078-prepaid-commits-phase-1.md#amendment-2026-12-09--the-purchase-carries-the-tax-the-usage-carries-none).

## See your margin

Your margin on a customer is what their usage in the window earns at your
current prices, against what that usage cost you. It is an estimate:
revenue is rated for every subscription whose plan covered part of the
window, a canceled one up to its cancel, invoiced or not. Each is priced at
its current-period prices, a canceled one at its last period's. After a
price change, it differs from what you billed. Only you see it, never the
customer.

A call from LiteLLM brings LiteLLM's cost for it, and Hardcount uses that
cost. To change it, set the model's price or a provider discount in
LiteLLM. The costs you save in Hardcount are used for usage that arrives
with no cost: events you send to the API yourself, and parts of some
LiteLLM calls
([which, and the LiteLLM settings](integrations/litellm.md#things-to-know)).

1. **Save what your provider charges you per token.** Do this before the
   usage arrives. Hardcount records the cost on each event when it arrives, so
   a cost you change later applies only to later events. Save one cost for
   each model and kind of token. These are made-up costs for Claude Sonnet
   4.5: $1.20 per million input tokens and $4.50 per million output tokens.

   If you installed `ai_models`, it saved the list price of each model it
   prices as your cost. Save a cost only where you pay something else.
   Usage through Bedrock, Google Cloud or Azure names another provider, so
   when it arrives with no cost, the list's costs do not cover it
   ([why](integrations/litellm.md#things-to-know)).

   `model` must be the name the usage carries exactly, either `model` or
   `model_raw`. A cost on `claude-opus-5` does not cover
   `claude-opus-5.5`.

   A cost has no `context_tier`. So one cost covers both prices of a model
   priced by prompt length, and the margin is wrong for one of them. At
   list prices, a Claude Haiku 5.5 prompt over 100,000 tokens costs 5 times
   as much, and an OpenAI prompt over 272,000 up to twice as much: if you
   save the cost of shorter prompts, the margin on longer ones reads too
   high. A call that arrives with LiteLLM's cost takes that cost instead,
   which prices the long prompt.

   A cost is `unit_cost_cents`, US cents per token, like every `*_cents`
   field: `0.00012` cents per token is $1.20 per million tokens.

   ```bash
   save_cost() {   # save_cost <token type> <cost per token in cents>
     jq -n --arg type "$1" --arg cost "$2" \
         '{provider: "anthropic", model: "claude-sonnet-4.5",
           token_type: $type, unit_cost_cents: $cost}' \
       | curl -s -X PUT "$HARDCOUNT/v1/provider-costs" \
         -H "Authorization: Bearer $HARDCOUNT_KEY" \
         -H "Content-Type: application/json" \
         -d @- | jq -c '{id, token_type, unit_cost_cents}'
   }
   save_cost input 0.00012
   save_cost output 0.00045
   ```

   **You see:**

   ```text
   {"id":"hc_pcr_…","token_type":"input","unit_cost_cents":"0.00012"}
   {"id":"hc_pcr_…","token_type":"output","unit_cost_cents":"0.00045"}
   ```

   The **Provider costs** tab of the **Pricing** page lists them.

2. **Read the margin so far.** This reads the margin on the customer in
   `CUSTOMER_ID` over the last 30 days. For the customer of the
   [first invoice page](first-invoice.md#steps), read it before that page's
   step 6: that step ends the customer's plan, and the margin rates usage
   on active plans only.

   ```bash
   curl -s "$HARDCOUNT/v1/customers/$CUSTOMER_ID/margin" \
     -H "Authorization: Bearer $HARDCOUNT_KEY" | jq '{revenue_cents, cost_cents, margin_bps}'
   ```

   **You see,** for that customer, with its usage sent after you saved these
   two costs:

   ```json
   {
     "revenue_cents": 600,
     "cost_cents": "210",
     "margin_bps": 6500
   }
   ```

   Usage revenue $6.00, cost $2.10 (`cost_cents` is in cents, as a decimal
   string), and a 65% margin (`margin_bps` is in hundredths of a percent).

The margin covers usage only: credits and taxes are left out.

- **Revenue with no model.** Revenue Hardcount cannot match to a model is
  shown apart, in `unattributed_revenue_cents`.
- **Events with no cost.** A token event is counted in
  `unresolved_events` when it names its `provider`, `token_type` and
  `model`, brings no cost from LiteLLM, and matches no cost rate. So is an event whose cost, quantity ×
  `unit_cost_cents`, is too large to record (about $9.2 trillion or more);
  it is still billed.
- **Events with no cost labels.** An event sent through the usage API
  without one of those three labels, such as usage on a meter that is not
  for tokens, gets no cost, and `unresolved_events` does not count it. Its
  price is still in `revenue_cents`, so `margin_bps` reads higher than your
  real margin.

`margin_bps` is left out:

- while any event counted in `unresolved_events` is in the window;
- when no event in the window carries a cost;
- when revenue is 0;
- when revenue and cost are in different currencies. Provider costs are in
  USD, so a plan priced in EUR or GBP shows no margin.

Left out, `to` is the current time and `from` is 30 days before that
time. A window can be at most one year; a longer one is refused with `422`. The **Margin**
card on the customer page starts on the current billing period. What each
figure means: [Margin](concepts/margin.md).

## Usage from a LiteLLM proxy

A LiteLLM proxy can send each AI call to Hardcount as token events on the
`tokens` meter. Setup, the `user` field, which calls are billed and how
cache tokens are billed: [LiteLLM integration](integrations/litellm.md).

Next: [Stop usage when credit runs out](stop-usage-when-credit-runs-out.md).
