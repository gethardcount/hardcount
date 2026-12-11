# How Hardcount compares

This page is for you if you run LiteLLM and want to sell your customers prepaid credit for AI usage. It compares six ways to do that: Hardcount, LiteLLM on its own, three open-source billing engines (Flexprice, Lago and OpenMeter), and Stripe's token billing, which runs through Metronome, Stripe's usage-billing product.

Hardcount is pre-1.0 and has no production users yet. Weigh everything below with that in mind. Of the others, OpenMeter calls its releases beta, though its metering engine "has run in production for years". Stripe's token billing is in public preview.

**Checked on 2026-12-10.** Each cell comes from the vendor's own page or repository file, read that day and linked under [Sources](#sources). Repository links are pinned to the commit we read. A cell marked ¹ is our reading, not the vendor's own words. Products change: check again any cell you plan to rely on.

## Which to pick

- **Your customers buy credit by card through Stripe, see it on a page, and are refused at zero, on your own servers without a paid licence:** Hardcount. It is the youngest here, and a customer can go a few seconds past zero.
- **You take payment some other way and need only a spending cap per customer:** LiteLLM alone. Its budgets refuse a request over the cap.
- **You need automatic top-up:** Flexprice, Stripe's token billing, Autumn or Credyt, or Lago with a premium licence. For Flexprice, read its Licence row first.
- **You need a monthly fee, tiered prices or more than one plan per customer:** see [who does what Hardcount does not](#what-hardcount-does-not-do-and-who-does).
- **You want nothing new to run beside LiteLLM:** a hosted service. That is Stripe's token billing, Autumn, Credyt, or a paid cloud plan of Flexprice, Lago or OpenMeter. With Stripe's token billing, your code sends the usage and cuts customers off.
- **You already run Kong Gateway:** OpenMeter. Kong sells a hosted OpenMeter, and plugins that meter and block requests.
- **You would replace LiteLLM to get credit, top-up and the stop in one program:** new-api ([below](#if-you-would-rather-change-gateway)).

## The comparison

| | Hardcount | LiteLLM alone | Flexprice | Lago | OpenMeter | Stripe's token billing, through Metronome |
|---|---|---|---|---|---|---|
| **Your price per model and token type, as a markup over provider cost** | Each model and token type has its own price: the provider's list price plus your markup. You can change any price by hand. | A cost per token for each model, which you can override. You can add a margin, as a percentage or a fixed amount, for one provider or for all. | Override the base rates "per provider, model, or customer, and apply markup when you resell". | Charge filters give each model and token type its own price. Lago's Agent SDK prices by markup: 1.2 is +20%. | Its LLM cost database gives per-token costs. A unit conversion can multiply by a factor ("Cost + 20% margin": 1.2). Used together, a price follows cost plus margin¹. | Rates per model and token type at your markup. |
| **Ready-made price lists** | Anthropic and OpenAI, built in. Newer lists come with Hardcount upgrades. | A model cost map with pricing for 100+ models. | A public model pricing repository, "refreshed daily". | Lago's Agent SDK reads OpenRouter's public model list and the AWS Bedrock Price List API. | An LLM cost database, synced from several sources, with your own overrides. | Stripe syncs prices for OpenAI, Anthropic and Google models. |
| **When credit bought by card lands** | When the top-up is paid. | LiteLLM sells no credit: "Your product sets the prices, the credit balances, and the plans. Your billing system collects the payment." | "Credits become available only after the invoice is paid." | When the payment's status is `succeeded`. | As soon as the credit is granted, which can be before payment¹. `on_creation` is the only availability its API allows. | "…credits are only granted once payment is confirmed successful." |
| **A page where the customer buys credit and sees the balance** | Yes: the credit page, once you set a minimum purchase. | No. | A hosted customer portal shows balances and takes top-ups. Their pricing page puts it outside the free Open Source edition. | The customer portal shows the balance and takes top-ups. | None found¹. | An embeddable dashboard shows credit balances. The purchase starts "in your system". |
| **Tax on the purchase** | Yes, with your own rates or Stripe Tax. Usage paid from the credit is not taxed again. | No. | Every invoice takes your tax rate, and an invoiced purchase raises an invoice. No page says whether that invoice carries tax¹. Stripe Tax is not in Open Source. | No: "Taxes do not apply to credit purchases, which are considered as advance payments." | Stripe Tax on its invoices, through its Stripe app. A grant funded by an invoice would carry it¹. | Stripe Tax on the invoices Metronome creates in Stripe, once Metronome support turns it on. A credit purchase is such an invoice¹. |
| **What reads the usage** | Usage events from your gateway. With LiteLLM, its `generic_api` callback, set in the proxy's config, sends one per call. | LiteLLM itself: it records the cost of each request. | Events sent to its API, from an SDK or from a collector program you run. | Events sent to its API or SDKs. | Events sent to its API. On Kong Gateway, Kong's plugin meters each request. | Usage events you send to Metronome. |
| **The stop at zero** | Before each call, your gateway asks Hardcount's gate (`GET /v1/gate`) and refuses the customer when told to. Hardcount records all usage. Only the gateway refuses calls. | A budget per key, team, user or customer refuses requests over it. It is a cap you set, not credit the customer bought. | Their docs describe Flexprice blocking a LiteLLM key, or zeroing its budget, through LiteLLM's management API. It acts on alerts, which are not in Open Source. | Yours to build: they say to use balance alerts "and your application's access controls". | Your app asks whether the customer still has access (`hasAccess`). Kong's Enterprise plugin blocks at a usage limit. Their pages disagree on whether it blocks at zero credit. | Yours to build: "your system should cut them off". |
| **Whether the balance is live** | Nearly: in 40 tries, a customer was refused 1 to 7 seconds after their credit ran out. With 1,000,000 usage events in a billing period, it can take about 29 seconds. | Yes: budget checks read a live counter in Redis, and set aside a request's estimated cost before sending it. The database copy is written every 60 seconds in the production setup it recommends. | Yes, with the real-time balance, which their pricing page puts outside Open Source. | Typically under a second after an event is counted, with a premium licence. Without one, the balance changes when an invoice is finalized. | For entitlements, "…the current values are always real time." | Yes: customers "watch their credit balance decrease in real time". |
| **A LiteLLM integration** | LiteLLM's `generic_api` callback sends the usage, and a plugin in Hardcount's repository asks the gate before each call. The stop at zero needs both. | It is LiteLLM. | Their docs describe three setups: an SDK callback, a proxy callback and a custom logger. We found none of them as code, in their repositories or LiteLLM's¹. | LiteLLM ships a Lago callback. | LiteLLM ships an OpenMeter callback. | None found¹. |
| **Services in the Compose file** | 5: Postgres, Redis, the API, the dashboard and a front proxy. | 2 by default, LiteLLM and Postgres. Prometheus is optional. | 9 by default, 11 in all. | 8, one of them a one-off migration step. | 11. Their README: "not a production topology". | Hosted only. |
| **Stores** | Postgres and Redis. | Postgres. Redis once you run more than one proxy. | Postgres, Kafka, ClickHouse and Redis, with Temporal for jobs. | Postgres and Redis. | Postgres, Kafka, ClickHouse and Redis, with Svix for webhooks. | Hosted only. |
| **Licence** | MIT. | MIT, except `litellm/enterprise/`, which has its own licence. | AGPLv3 for 99% of the code, says the README. Yet the code that does the billing (events, wallets, invoices, subscriptions, the customer portal) is in `internal/ee`, whose licence allows production use only with an Enterprise licence. Their pages disagree. | AGPL-3.0. | Apache-2.0. | A hosted service. |
| **Behind a paid edition** | Nothing: there is no paid edition. | Enterprise: budgets per model, and more than 5 customer organizations. Customer budgets set by `user` are marked legacy, and are free. | Outside Open Source, per their pricing page: the customer portal, the real-time balance, alerts and budgets, price overrides, commitments, entitlements, Stripe Tax and payment retries. | Premium, on Lago Cloud or Self-Hosted Premium: the live balance, automatic top-ups, balance alerts and invoice previews. | Nothing in its repository. Kong's metering and blocking plugins are Enterprise only, and Metering & Billing is a separate purchase. | Not applicable. |
| **Fee** | None. Stripe charges its card fee, and Stripe Tax its own fee if you use it. | Open source: free. Enterprise: "Talk to sales". | Open Source: free, but see Licence. Paid plans: Launch, $99/month. Growth, from $500/month plus 0.40% of billing. Scale, custom. | Self-hosted: free. Lago Cloud Launch: 0.7% of billings after the first $100,000, and $20 per million events after the first 5 million. Scale: $12,000 a year at least. | Self-hosted: free. For Kong's hosted form, their pages disagree: "Contact Sales", or $20 per million events and 0.4% of billing volume. | Metronome's Starter plan: 0.8% of billing volume and $0.04 per 1,000 events. Stripe's card fee applies too¹. |

¹ Our reading of the vendor's pages or repository: none of them says it. "None found" means our search of the vendor's pages and repository found nothing.

## Not in the table

Two more options, both hosted only. The table leaves them out to stay short.

- **Autumn** "sits between your app and Stripe". We found no self-hosted edition¹, and its GitHub repository answers 404. It is free up to 25K of monthly billing volume, then from $375/month, and "Stripe fees (0.7% and 2.9% + 30¢) still apply". It has automatic top-up.
- **Credyt** is "cloud-hosted and fully managed". It charges $1 per wallet that records a transaction in the month, with the first 10 free, and $2 per million events after the first million. It has automatic top-up through Stripe. By default a wallet can go negative. Wallet controls you turn on block usage at zero.

## If you would rather change gateway

These replace LiteLLM rather than sit next to it.

- **new-api** (AGPLv3, with an added term to keep its attribution notice) is a gateway with its own wallet. Customers top up by the methods its admin turns on, such as Stripe, Alipay or WeChat Pay. The balance rises once the payment provider confirms. In "Wallet Only" mode, "a request fails if the balance is insufficient".
- **LLM Gateway** (AGPLv3, with an `ee/` directory under a commercial licence) is free to host yourself. Its hosted service adds 5% to credit purchases, plus 1.5% for cards from outside the US. Its Payments SDK, which gives each of your customers a wallet and charges your markup, is in a preview you must ask for.
- **OpenRouter** is hosted. Its terms forbid using it "for purposes of reselling API access to Models". Elsewhere they cover "your customers", "to the extent you incorporate the Service into your own products and services". Read them before you resell through it. It adds 5.5% to credit purchases on its Standard plan.

## What Hardcount does not do, and who does

**Automatic top-up** is the gap most likely to matter. Flexprice, Stripe's token billing, Autumn and Credyt all have it. Lago has it with a premium licence. With Hardcount, your own code tops up when its low-credit webhook arrives ([how](guides/sell-prepaid-credit.md#automatic-top-up-with-your-own-code)).

| Hardcount does not do | Who does |
|---|---|
| A recurring fee, such as a monthly plan price | Flexprice, Lago, OpenMeter, Stripe's token billing |
| Usage charged to a card after the period | Lago; OpenMeter, through its Stripe app; Stripe's token billing |
| Retries of a failed payment | Stripe's token billing; Lago, as a premium add-on; Flexprice, in its paid plans |
| Tiered or volume prices | Lago, OpenMeter, Stripe's token billing |
| More than one plan per customer | Lago |
| Payment methods other than cards through Stripe | Lago, which also connects Adyen and GoCardless; OpenMeter, through Stripe; new-api |
| Automatic top-up | Flexprice, Stripe's token billing, Autumn, Credyt; Lago, with a premium licence |
| SDKs | Flexprice, Lago, OpenMeter |

## Sources

All checked on 2026-12-10.

**Hardcount**

- Prices and price lists: [Ready-made recipes](ai-pricing.md#ready-made-recipes). Tax: [Tax on prepaid credit](ai-pricing.md#tax-on-prepaid-credit).
- Credit and its page: [Sell prepaid credit](guides/sell-prepaid-credit.md#let-customers-buy-from-their-credit-page).
- The gate and how live it is: [Stop usage when credit runs out](stop-usage-when-credit-runs-out.md#how-far-past-zero-a-customer-can-go). Plugin: [LiteLLM integration](integrations/litellm.md).
- Services: [`deploy/compose/docker-compose.yml`](../deploy/compose/docker-compose.yml). Licence: [`LICENSE`](../LICENSE).

**LiteLLM** (repository at [`ef04722`](https://github.com/BerriAI/litellm/tree/ef04722c608c9bd9f29af827d4fec77608bd251d))

- Prices: [custom pricing](https://docs.litellm.ai/docs/proxy/custom_pricing), [margins](https://docs.litellm.ai/docs/proxy/provider_margins).
- No credit sold, and what reads usage: [monetizing AI agents](https://docs.litellm.ai/blog/monetize-ai-agents).
- Budgets, the live counter, and per-model budgets in Enterprise: [budgets](https://docs.litellm.ai/docs/proxy/users). Customer organizations: [customers](https://docs.litellm.ai/docs/proxy/customers).
- Spend writes, Postgres and Redis: [production](https://docs.litellm.ai/docs/proxy/prod). Services: [`docker-compose.yml`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/litellm/deploy/compose/docker-compose.yml#L19-L90).
- Licence: [`LICENSE`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/LICENSE#L1-L6). Fee: [pricing](https://litellm.ai/pricing).
- Callbacks: [`lago.py`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/litellm/integrations/lago.py), [`openmeter.py`](https://github.com/BerriAI/litellm/blob/ef04722c608c9bd9f29af827d4fec77608bd251d/litellm/integrations/openmeter.py), [billing](https://docs.litellm.ai/docs/proxy/billing), [OpenMeter](https://docs.litellm.ai/docs/observability/openmeter). No Flexprice or Metronome path in its tree.

**Flexprice** (repository at [`772958f`](https://github.com/flexprice/flexprice/tree/772958f48365ec9b78c48903fc38d6bbfab69614))

- Prices, price list, LiteLLM and the cutoff: [AI cost tracking](https://docs.flexprice.io/docs/ai-cost-tracking/overview), [ingesting AI usage](https://docs.flexprice.io/docs/ai-cost-tracking/ingesting-ai-usage).
- Credit: [top-up](https://docs.flexprice.io/docs/wallet/top-up), [automatic top-up](https://docs.flexprice.io/docs/wallet/auto-top-up), [customer portal](https://docs.flexprice.io/docs/customers/customer-portal). Tax: [taxes](https://docs.flexprice.io/docs/product-catalogue/taxes/overview).
- Editions, subscription plans and fees: [pricing](https://flexprice.io/pricing).
- Services: [`docker-compose.yml`](https://github.com/flexprice/flexprice/blob/772958f48365ec9b78c48903fc38d6bbfab69614/docker-compose.yml#L1-L253).
- Licence: [`README.md`](https://github.com/flexprice/flexprice/blob/772958f48365ec9b78c48903fc38d6bbfab69614/README.md#L195), [`internal/ee/LICENSE`](https://github.com/flexprice/flexprice/blob/772958f48365ec9b78c48903fc38d6bbfab69614/internal/ee/LICENSE#L1-L12), [`internal/ee/service`](https://github.com/flexprice/flexprice/tree/772958f48365ec9b78c48903fc38d6bbfab69614/internal/ee/service), [`internal/service`](https://github.com/flexprice/flexprice/tree/772958f48365ec9b78c48903fc38d6bbfab69614/internal/service).
- No LiteLLM code, searched by path in [`python-sdk`](https://github.com/flexprice/python-sdk/tree/662f2470eb8d5695162adc3bbf4595aa9fb117cd), [`flexprice-adapters`](https://github.com/flexprice/flexprice-adapters/tree/613dccdcb2eafc3e32ca930f784525e0fa8a79df), [`bento-collector`](https://github.com/flexprice/bento-collector/tree/376845d7e98a2b2ad14b24df7d1161cfcce1756c) and the repository above.

**Lago** (repository at [`cc96a92`](https://github.com/getlago/lago/tree/cc96a929896db84f2a577868a1e83e874337c5c8))

- Prices: [charge filters](https://getlago.com/docs/guide/plans/charges/charges-with-filters), [Agent SDK billing](https://getlago.com/docs/guide/ai-agents/agent-sdk/billing), [graduated](https://getlago.com/docs/guide/plans/charges/charge-models/graduated).
- Credit: [wallets](https://getlago.com/docs/guide/wallet-and-prepaid-credits/overview), [top-up](https://getlago.com/docs/guide/wallet-and-prepaid-credits/wallet-top-up-and-void), [customer portal](https://getlago.com/docs/guide/customers/customer-portal), [alerts](https://getlago.com/docs/guide/alerts/credits-consumption-alerts).
- Premium: [previews](https://getlago.com/docs/guide/invoicing/previews), [automatic dunning](https://getlago.com/docs/guide/dunning/automatic-dunning). Several plans: [assign a plan](https://getlago.com/docs/guide/subscriptions/assign-plan#multiple-plans).
- Services: [`docker-compose.yml`](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/docker-compose.yml#L91-L383). Licence: [`LICENSE`](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/LICENSE#L1-L2).
- Subscriptions, providers and SDKs: [`README.md`](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/README.md#L61), [L125](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/README.md#L125), [L136](https://github.com/getlago/lago/blob/cc96a929896db84f2a577868a1e83e874337c5c8/README.md#L136). Fees: [pricing](https://getlago.com/pricing).

**OpenMeter** (repository at [`5af1766`](https://github.com/openmeterio/openmeter/tree/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5))

- Prices and price list: [`openapi.yaml`](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L36), [unit conversion](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L18697-L18711).
- Credit: [availability](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L8249-L8259), [funding](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/api/v3/openapi.yaml#L8280-L8292), [credits flag](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/config.example.yaml#L119-L121).
- Tax, collection and payment methods: [Stripe app](https://openmeter.io/docs/integrations/stripe/overview).
- Access and live values: [entitlements](https://openmeter.io/docs/billing/entitlements/entitlement).
- Kong: [Entitlement Enforcement](https://developer.konghq.com/plugins/entitlement-enforcement/), [Metering & Billing plugin](https://developer.konghq.com/plugins/metering-and-billing/), [pricing](https://konghq.com/pricing).
- Maturity, services, prices, SDKs and licence: [`README.md`](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/README.md#L41-L52), [L194-L197](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/README.md#L194-L197), [L232-L234](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/README.md#L232-L234), [`quickstart/docker-compose.yaml`](https://github.com/openmeterio/openmeter/blob/5af1766dfd23786213bb48c5e2d6ec60a2c8a9e5/quickstart/docker-compose.yaml#L9-L148).

**Stripe's token billing, through Metronome**

- Prices and preview: [Stripe's token billing](https://docs.stripe.com/billing/token-billing), [Metronome's token billing](https://docs.metronome.com/guides/pricing-packaging/billing-model-guides/token-billing).
- Credit and the stop: [prepaid credits](https://docs.metronome.com/guides/pricing-packaging/billing-model-guides/prepaid-credits), [dashboard](https://docs.metronome.com/api-reference/customers/get-an-embeddable-customer-dashboard), [Stripe Tax](https://docs.metronome.com/integrations/tax-integrations/stripe-tax).
- Auto-recharge, retries, recurring fees and tiers: [how Metronome works with Stripe](https://docs.stripe.com/billing/how-metronome-works-with-stripe), [Stripe's comparison](https://docs.stripe.com/billing/subscriptions/usage-based/compare-metronome).
- Fee: [Metronome pricing](https://metronome.com/pricing). No LiteLLM page in [Metronome's docs index](https://docs.metronome.com/llms.txt).

**Below the table**

- Autumn: [welcome](https://docs.useautumn.com/welcome), [pricing](https://useautumn.com/pricing), [automatic top-up](https://docs.useautumn.com/documentation/modelling-pricing/auto-top-ups), [repository](https://github.com/useautumn/autumn).
- Credyt: [pricing](https://credyt.ai/pricing), [overview](https://credyt.ai/llms.txt), [automatic top-up](https://docs.credyt.ai/features/auto-topup).
- new-api: [wallet](https://docs.newapi.ai/en/docs/guide/feature-guide/user/wallet), [`README.en.md`](https://github.com/QuantumNous/new-api/blob/bdad0460966bd8f20c3931d6d2b04f7f602b450a/README.en.md#L327-L331).
- LLM Gateway: [pricing](https://llmgateway.io/pricing), [Payments SDK](https://docs.llmgateway.io/features/embeddable-payments), [`LICENSE`](https://github.com/theopenco/llmgateway/blob/4d5a6ee46c82e30636429acb45b0b20e1b851e54/LICENSE#L5-L7), [`README.md`](https://github.com/theopenco/llmgateway/blob/4d5a6ee46c82e30636429acb45b0b20e1b851e54/README.md#L116-L117).
- OpenRouter: [terms](https://openrouter.ai/terms), [pricing](https://openrouter.ai/pricing).
