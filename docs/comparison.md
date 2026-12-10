# How Hardcount compares

This page is for you if you run LiteLLM and want to sell your customers prepaid credit for AI usage. It compares six ways to do that: Hardcount, LiteLLM on its own, three open-source billing engines (Flexprice, Lago and OpenMeter), and Stripe's token billing, which runs through Metronome.

Hardcount is pre-1.0 and has no production users yet. Weigh everything below with that in mind.

**Checked on 2026-12-10.** Each cell comes from the vendor's own page or repository file, read that day and linked under [Sources](#sources). Repository links are pinned to the commit we read. A cell marked ¹ is our reading, not the vendor's own words. Products change: check again any cell you plan to rely on.

## Which to pick

- **Your customers buy credit by card, see it on a page, and are refused at zero, all on your own servers with no paid edition:** Hardcount. It is the youngest here.
- **You take payment some other way and need only a spending cap per customer:** LiteLLM alone. Its budgets refuse a request over the cap.
- **You need automatic top-up, a monthly fee, tiered prices or more than one plan per customer:** Stripe's token billing (hosted), Flexprice or Lago. Check the paid-edition row first.
- **You want nothing to run:** Stripe's token billing, or Autumn or Credyt ([not in the table](#not-in-the-table)).
- **You already run Kong Gateway:** OpenMeter. Kong sells its hosted form.
- **You would change gateway to get all of it in one program:** new-api ([below](#if-you-would-rather-change-gateway)).

## The comparison

| | Hardcount | LiteLLM alone | Flexprice | Lago | OpenMeter | Stripe's token billing, through Metronome |
|---|---|---|---|---|---|---|
| **Your price per model and token type, as a markup over provider cost** | Yes: each model and token type has its own price, the provider's list price plus your markup. You can change any price by hand. | A cost per token for each model, which you can override. A margin, a percentage or a fixed amount, applies per provider or to all. | Yes: override the base rates "per provider, model, or customer, and apply markup when you resell". | Charge filters price each combination of filter values, such as model and token type¹. The Agent SDK prices by markup: 1.2 is +20%. | A price can multiply cost by a factor ("Cost + 20% margin": 1.2), with per-token costs from its LLM cost database. | Yes: rates per model and token type at your markup. In public preview. |
| **Ready-made price lists** | Anthropic and OpenAI, built in. A newer list comes with an upgrade. | A model cost map with pricing for 100+ models. | A public model pricing repository, "refreshed daily". | The Agent SDK reads OpenRouter's public model list and the AWS Bedrock Price List API. | An LLM cost database, synced from several sources, with your own overrides. | Stripe syncs prices for OpenAI, Anthropic and Google models. |
| **When credit bought by card lands** | When the top-up is paid. | LiteLLM sells no credit: "Your product sets the prices, the credit balances, and the plans. Your billing system collects the payment." | "Only after the invoice is paid." | When the payment's status is `succeeded`. | When the credit grant is created: `on_creation` is the only value its API allows. A grant can be funded by one of its invoices. | "Only granted once payment is confirmed successful." |
| **A page where the customer buys credit and sees the balance** | Yes: the credit page, once you set a smallest purchase. | No. | A hosted customer portal shows balances and takes top-ups. Their pricing page marks it ✗ in Open Source. | The customer portal shows the balance and takes top-ups. | None found¹. | An embeddable dashboard shows credit balances. The purchase starts "in your system". |
| **Tax on the purchase** | Yes, with your own rates or Stripe Tax. The usage the credit pays then carries none. | No. | None found on a top-up¹. Their pricing page marks Stripe Tax ✗ in Open Source. | No: "Taxes do not apply to credit purchases." | Stripe Tax on its invoices, through its Stripe app. A grant funded by one carries it¹. | Stripe Tax on the invoices Metronome creates in Stripe, once Metronome support turns it on. A credit purchase is one¹. |
| **What reads the usage** | Usage events from your gateway. The LiteLLM plugin sends one per call. | LiteLLM itself: it records the cost of each request. | Events sent to its API, from an SDK or a collector you run. | Events sent to its API or SDKs. | Events sent to its API. On Kong Gateway, Kong's plugin meters each request. | Usage events you send to Metronome. |
| **The stop at zero** | Your gateway asks the gate before each call and refuses when it says so. Hardcount itself never refuses usage. | A budget per key, team, user or customer refuses requests over it. It is a cap you set, not credit the customer bought. | Their docs describe Flexprice blocking a LiteLLM key, or zeroing its budget, through LiteLLM's management API. | Yours to build: they say to use balance alerts "and your application's access controls". | Your app checks `hasAccess`. Kong's Enterprise plugin blocks at a usage limit. At a credit balance, their pages disagree. | Yours to build: "your system should cut them off". |
| **Whether the balance is live** | Nearly: in 40 tries, a customer was refused 1 to 7 seconds after passing their credit. With 1,000,000 events in a period, it can take about 29 seconds. | Spend counts per request. The production guide writes it to the database every 60 seconds. | Yes. Their pricing page marks the real-time balance ✗ in Open Source. | In under a second, with a premium licence. Without one, the balance changes when an invoice is finalized. | "The current values are always real time." | Yes: the balance decreases "in real time". |
| **A LiteLLM integration** | A plugin in Hardcount's repository: it sends usage and asks the gate. | It is LiteLLM. | Documented three ways. We found no LiteLLM code in their repositories, and no Flexprice callback in LiteLLM's¹. | LiteLLM ships a Lago callback. | LiteLLM ships an OpenMeter callback. | None found¹. |
| **Services in the Compose file** | 5: Postgres, Redis, the API, the dashboard and a front proxy. | 2 by default, LiteLLM and Postgres. Prometheus is optional. | 9 by default, 11 in all. | 8, one of them a one-off migration step. | 12. Their README: "not a production topology". | Hosted only. |
| **Stores** | Postgres and Redis. | Postgres. Redis once you run more than one proxy. | Postgres, Kafka, ClickHouse and Redis, with Temporal for jobs. | Postgres and Redis. | Postgres, Kafka, ClickHouse and Redis, with Svix for webhooks. | Hosted only. |
| **Licence** | MIT. | MIT, except `litellm/enterprise/`, which has its own licence. | Their pages disagree. The README calls 99% of the code AGPLv3. Every service is in `internal/ee`, whose licence allows production use only with an Enterprise licence. | AGPL-3.0. | Apache-2.0. "Releases are beta and can include breaking changes." | A hosted service. |
| **Behind a paid edition** | Nothing: there is no paid edition. | Enterprise: budgets per model, and more than 5 customer organizations. | Marked ✗ in Open Source: the customer portal, the real-time balance, alerts and budgets, Stripe Tax, payment retries. | Premium: the live balance, recurring top-ups, balance alerts, invoice previews. Their pages disagree: the README says Cloud and self-hosted "differ in deployment, not features". | Nothing in its repository. Kong's blocking plugin is Enterprise only. | Not applicable. |
| **Fee** | None. Stripe charges its card fee, and Stripe Tax its own fee if you use it. | Open source: free. Enterprise: "Talk to sales". | Open Source: free. Launch: $99/month. Growth: from $500/month plus 0.40% of billing. Scale: custom. | Self-hosted: free. Launch: 0.7% of billings after the first $100,000. Scale: $12,000 a year at least. | Self-hosted: free. For the hosted form, Kong's pages disagree: "Contact Sales", or $20 per million events and 0.4% of billing volume. | Metronome's Starter plan: 0.8% of billing volume and $0.04 per 1,000 events. |

¹ Our reading of the vendor's pages or repository: none of them says it. "None found" means our search of the vendor's pages and repository found nothing.

## Not in the table

Both are hosted only, so there is nothing to run next to LiteLLM.

- **Autumn** "sits between your app and Stripe". We found no self-hosted edition¹, and its GitHub repository answers 404. Free up to 25K of monthly billing volume, then from $375/month. It has automatic top-up.
- **Credyt** is "cloud-hosted and fully managed": $1 per monthly active wallet, the first 10 free. It has automatic top-up through Stripe. At zero, its pricing page disagrees with itself: "Usage is blocked if balance runs out", but by default it "allows the wallet to go into a negative balance".

## If you would rather change gateway

These replace LiteLLM rather than sit next to it.

- **new-api** (AGPLv3, with extra terms) is a gateway with its own wallet. Customers top up by the methods its admin turns on, such as Stripe, Alipay or WeChat Pay. The balance rises once the payment provider confirms. In "Wallet Only" mode, "a request fails if the balance is insufficient".
- **LLM Gateway** (AGPLv3, with an `ee/` directory under a commercial licence) is free to host yourself. Its hosted service adds 5% to credit purchases, plus 1.5% for cards from outside the US. Its Payments SDK, which gives each of your customers a wallet and charges your markup, is in a preview you must ask for.
- **OpenRouter** is hosted. Its terms forbid using it "for purposes of reselling API access to Models". They also name "your customers", "to the extent you incorporate the Service into your own products and services". Read them before you resell through it. It adds 5.5% to credit purchases on its Standard plan.

## What Hardcount does not do, and who does

**Automatic top-up** is the gap most likely to matter. Flexprice, Stripe with Metronome, Autumn and Credyt all have it. Lago has it with a premium licence. With Hardcount, your own code tops up when its low-credit webhook arrives ([how](guides/sell-prepaid-credit.md#automatic-top-up-with-your-own-code)).

| Hardcount does not do | Who does |
|---|---|
| A recurring fee, such as a monthly plan price | Lago, OpenMeter, Stripe with Metronome |
| Usage charged to a card after the period | OpenMeter, through its Stripe app; Stripe with Metronome |
| Retries of a failed payment | Stripe with Metronome; Lago, as a premium add-on; Flexprice, in its paid plans |
| Tiered or volume prices | Lago, OpenMeter, Stripe with Metronome |
| More than one plan per customer | Lago |
| Payment methods other than cards through Stripe | Lago, which also connects Adyen and GoCardless; OpenMeter, through Stripe; new-api |
| Automatic top-up | Flexprice, Stripe with Metronome, Autumn, Credyt; Lago, with a premium licence |
| SDKs | Flexprice, Lago, OpenMeter |

## Sources

All checked on 2026-12-10.

**Hardcount**

- Prices and price lists: [Ready-made recipes](ai-pricing.md#ready-made-recipes). Tax: [Tax on prepaid credit](ai-pricing.md#tax-on-prepaid-credit).
- Credit and its page: [Sell prepaid credit](guides/sell-prepaid-credit.md#let-customers-buy-from-their-cost-link).
- The gate and how live it is: [Stop usage when credit runs out](stop-usage-when-credit-runs-out.md#how-far-past-zero-a-customer-can-go). Plugin: [LiteLLM integration](integrations/litellm.md).
- Services: [`deploy/compose/docker-compose.yml`](../deploy/compose/docker-compose.yml). Licence: [`LICENSE`](../LICENSE).

**LiteLLM** (repository at [`ef04722`](https://github.com/BerriAI/litellm/tree/ef04722c608c9bd9f29af827d4fec77608bd251d))

- Prices: [custom pricing](https://docs.litellm.ai/docs/proxy/custom_pricing), [margins](https://docs.litellm.ai/docs/proxy/provider_margins).
- No credit sold, and what reads usage: [monetizing AI agents](https://docs.litellm.ai/blog/monetize-ai-agents).
- Budgets, and per-model budgets in Enterprise: [budgets](https://docs.litellm.ai/docs/proxy/users). Customer organizations: [customers](https://docs.litellm.ai/docs/proxy/customers).
- Spend writes, Postgres and Redis: [production](https://docs.litellm.ai/docs/proxy/prod). Services: [`docker-compose.yml`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/litellm/deploy/compose/docker-compose.yml#L19-L90).
- Licence: [`LICENSE`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/LICENSE#L1-L6). Fee: [pricing](https://litellm.ai/pricing).
- Callbacks: [`lago.py`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/litellm/integrations/lago.py), [`openmeter.py`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/litellm/integrations/openmeter.py), [billing](https://docs.litellm.ai/docs/proxy/billing), [OpenMeter](https://docs.litellm.ai/docs/observability/openmeter). No Flexprice or Metronome path in its tree.

**Flexprice** (repository at [`772958f`](https://github.com/flexprice/flexprice/tree/772958f48365ec9b78c48903fc38d6bbfab69614))

- Prices, price list, LiteLLM and the cutoff: [AI cost tracking](https://docs.flexprice.io/docs/ai-cost-tracking/overview), [ingesting AI usage](https://docs.flexprice.io/docs/ai-cost-tracking/ingesting-ai-usage).
- Credit: [top-up](https://docs.flexprice.io/docs/wallet/top-up), [automatic top-up](https://docs.flexprice.io/docs/wallet/auto-top-up), [customer portal](https://docs.flexprice.io/docs/customers/customer-portal). Tax: [taxes](https://docs.flexprice.io/docs/product-catalogue/taxes/overview).
- Editions and fees: [pricing](https://flexprice.io/pricing).
- Services: [`docker-compose.yml`](https://github.com/flexprice/flexprice/blob/772958f48365ec9b78c48903fc38d6bbfab69614/docker-compose.yml#L1-L253).
- Licence: [`README.md`](https://github.com/flexprice/flexprice/blob/772958f48365ec9b78c48903fc38d6bbfab69614/README.md#L195), [`internal/ee/LICENSE`](https://github.com/flexprice/flexprice/blob/772958f48365ec9b78c48903fc38d6bbfab69614/internal/ee/LICENSE#L1-L12), [`internal/ee/service`](https://github.com/flexprice/flexprice/tree/772958f48365ec9b78c48903fc38d6bbfab69614/internal/ee/service), [`internal/service`](https://github.com/flexprice/flexprice/tree/772958f48365ec9b78c48903fc38d6bbfab69614/internal/service).
- No LiteLLM code, searched by path in [`python-sdk`](https://github.com/flexprice/python-sdk/tree/662f2470eb8d5695162adc3bbf4595aa9fb117cd), [`flexprice-adapters`](https://github.com/flexprice/flexprice-adapters/tree/613dccdcb2eafc3e32ca930f784525e0fa8a79df), [`bento-collector`](https://github.com/flexprice/bento-collector/tree/376845d7e98a2b2ad14b24df7d1161cfcce1756c) and the repository above.

**Lago** (repository at [`cc96a92`](https://github.com/getlago/lago/tree/cc96a929896db84f2a577868a1e83e874337c5c8))

- Prices: [charge filters](https://getlago.com/docs/guide/plans/charges/charges-with-filters), [Agent SDK billing](https://getlago.com/docs/guide/ai-agents/agent-sdk/billing), [graduated](https://getlago.com/docs/guide/plans/charges/charge-models/graduated).
- Credit: [wallets](https://getlago.com/docs/guide/wallet-and-prepaid-credits/overview), [top-up](https://getlago.com/docs/guide/wallet-and-prepaid-credits/wallet-top-up-and-void), [customer portal](https://getlago.com/docs/guide/customers/customer-portal), [alerts](https://getlago.com/docs/guide/alerts/credits-consumption-alerts).
- Premium: [previews](https://getlago.com/docs/guide/invoicing/previews), [automatic dunning](https://getlago.com/docs/guide/dunning/automatic-dunning). Several plans: [assign a plan](https://getlago.com/docs/guide/subscriptions/assign-plan#multiple-plans).
- Services: [`docker-compose.yml`](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/docker-compose.yml#L91-L383). Licence: [`LICENSE`](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/LICENSE#L1-L2).
- Editions, subscriptions, providers and SDKs: [`README.md`](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/README.md#L61), [L125](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/README.md#L125), [L136](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/README.md#L136), [L210](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/README.md#L210). Fees: [pricing](https://getlago.com/pricing).

**OpenMeter** (repository at [`5af1766`](https://github.com/openmeterio/openmeter/tree/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5))

- Prices and price list: [`openapi.yaml`](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L36), [margin factor](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L18709).
- Credit: [availability](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L8249-L8259), [funding](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L8285-L8292), [credits flag](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/config.example.yaml#L119-L121).
- Tax, collection and payment methods: [Stripe app](https://openmeter.io/docs/integrations/stripe/overview).
- Access and live values: [entitlements](https://openmeter.io/docs/billing/entitlements/entitlement).
- Kong: [Entitlement Enforcement](https://developer.konghq.com/plugins/entitlement-enforcement/), [Metering & Billing plugin](https://developer.konghq.com/plugins/metering-and-billing/), [pricing](https://konghq.com/pricing).
- Services, maturity, prices, SDKs and licence: [`README.md`](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/README.md#L41-L52), [L194-L197](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/README.md#L194-L197), [L232-L234](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/README.md#L232-L234), [`quickstart/docker-compose.yaml`](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/quickstart/docker-compose.yaml#L9-L155).

**Stripe's token billing, through Metronome**

- Prices: [Stripe's token billing](https://docs.stripe.com/billing/token-billing), [Metronome's token billing](https://docs.metronome.com/guides/pricing-packaging/billing-model-guides/token-billing).
- Credit and the stop: [prepaid credits](https://docs.metronome.com/guides/pricing-packaging/billing-model-guides/prepaid-credits), [dashboard](https://docs.metronome.com/api-reference/customers/get-an-embeddable-customer-dashboard), [Stripe Tax](https://docs.metronome.com/integrations/tax-integrations/stripe-tax).
- Auto-recharge, retries, recurring fees and tiers: [how Metronome works with Stripe](https://docs.stripe.com/billing/how-metronome-works-with-stripe), [Stripe's comparison](https://docs.stripe.com/billing/subscriptions/usage-based/compare-metronome).
- Fee: [Metronome pricing](https://metronome.com/pricing). No LiteLLM page in [Metronome's docs index](https://docs.metronome.com/llms.txt).

**Below the table**

- Autumn: [welcome](https://docs.useautumn.com/welcome), [pricing](https://useautumn.com/pricing), [automatic top-up](https://docs.useautumn.com/documentation/modelling-pricing/auto-top-ups), [repository](https://github.com/useautumn/autumn).
- Credyt: [pricing](https://credyt.ai/pricing), [overview](https://credyt.ai/llms.txt), [automatic top-up](https://docs.credyt.ai/features/auto-topup).
- new-api: [top-up](https://docs.newapi.ai/en/docs/guide/feature-guide/user/topup), [wallet](https://docs.newapi.ai/en/docs/guide/feature-guide/user/wallet), [`README.en.md`](https://github.com/QuantumNous/new-api/blob/bdad0460966bd8f20c3931d6d2b04f7f602b450a/README.en.md#L327-L329).
- LLM Gateway: [pricing](https://llmgateway.io/pricing), [Payments SDK](https://docs.llmgateway.io/features/embeddable-payments), [`LICENSE`](https://github.com/theopenco/llmgateway/blob/4d5a6ee46c82e30636429acb45b0b20e1b851e54/LICENSE#L5-L7), [`README.md`](https://github.com/theopenco/llmgateway/blob/4d5a6ee46c82e30636429acb45b0b20e1b851e54/README.md#L116-L117).
- OpenRouter: [terms](https://openrouter.ai/terms), [pricing](https://openrouter.ai/pricing).
