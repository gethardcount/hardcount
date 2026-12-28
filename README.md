<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme-logo-dark.png">
    <img alt="Hardcount" src="docs/assets/readme-logo-light.png" width="372">
  </picture>
</p>

<p align="center"><strong>Billing for AI usage, kept simple.</strong><br>
Your customers buy credit first, and your gateway stops them when it runs out.</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="https://gethardcount.com/docs/">Docs</a> ·
  <a href="docs/comparison.md">How it compares</a> ·
  <a href="https://github.com/gethardcount/hardcount/discussions">Discussions</a>
</p>

<p align="center">
  <a href="https://github.com/gethardcount/hardcount/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/gethardcount/hardcount/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://go.dev"><img alt="Go" src="https://img.shields.io/badge/Go-1.27-00ADD8?logo=go"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/License-MIT-green"></a>
  <a href="CHANGELOG.md"><img alt="Release" src="https://img.shields.io/github/v/tag/gethardcount/hardcount?label=release"></a>
</p>

Hardcount is billing software you run on your own servers. It sells your customers prepaid credit, prices the AI tokens they use, and tells your gateway when a customer's credit has run out. Each month it invoices the usage and pays the invoice from the credit. You also see [what each customer costs you](docs/ai-pricing.md#see-your-margin).

It is one program with a dashboard, and needs Postgres. To take cards, you connect your own Stripe account. It is free and open source (MIT), with no paid edition and no fee on what you bill. Stripe charges its normal card fee. [Why Hardcount exists →](docs/why-hardcount.md)

**Hardcount is young.** It has one maintainer and no production users yet, and until version 1.0.0 a new release can break the API ([what to expect from each release](docs/versioning.md)).

## Who it is for

Teams that resell model access to their own customers through an LLM gateway, such as LiteLLM, and want to be paid before the tokens are used. One engineer can run it.

Hardcount does that one job. Usage is never charged to a card. [Is it right for you? →](#is-hardcount-right-for-you)

---

## How it works

```mermaid
%%{init: {"sequence": {"mirrorActors": false}}}%%
sequenceDiagram
    participant C as Your customer
    participant H as Hardcount
    participant G as Your gateway<br/>or LiteLLM
    C->>H: Buys credit by card
    Note over H: Credit: $50.00
    G->>H: Credit left?
    H-->>G: Yes: serve the call
    G->>H: Tokens used
    Note over H: Prices the tokens:<br/>the credit left goes down
    G->>H: Credit left?
    H-->>G: No: refuse the call
    C->>H: Buys more credit
    Note over H: Each month: an invoice and PDF,<br/>paid from the credit
```

**Selling credit.** You send a customer an invoice for credit. They pay it by card on its page, or you charge their saved card. You can also let them buy credit on their own credit page. The credit arrives with the payment, and you can [refund what a customer has not used](docs/guides/refund-unused-credit.md). [Sell prepaid credit](docs/guides/sell-prepaid-credit.md)

**With LiteLLM, you write no code.** LiteLLM sends each call's usage to Hardcount. A plugin file asks Hardcount before each call, and refuses a customer whose credit has run out. [Connect LiteLLM](docs/integrations/litellm.md)

**With any other gateway, you make two calls:** one to [ask before serving](docs/stop-usage-when-credit-runs-out.md), and one to [send the usage after](docs/first-invoice.md).

**Prices.** Each customer needs a plan: a list of prices for each model and type of token. Usage of a model with no price is recorded but not billed, and Hardcount tells you, so you can add one. [How a price is picked](docs/ai-pricing.md#how-hardcount-picks-the-price-for-an-event)

**A customer can go a little past zero.** Hardcount's figure and the answer your gateway keeps are each some seconds old. In our tests, with usage sent at once, a customer was refused 1 to 7 seconds after passing zero. LiteLLM sends usage every 5 seconds, which can add up to 5 more. A customer with very many events takes longer, and one your gateway does not ask about is not stopped. No card is charged for it: their next credit purchase pays it first. [How far past zero](docs/stop-usage-when-credit-runs-out.md#how-far-past-zero-a-customer-can-go)

---

## What it looks like

**1. A customer buys credit and uses it.** This one bought $50.00 and used $5.73 in November.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme-credit-dark.png">
  <img alt="A customer's credit page in the dashboard. Credit balance $44.27. Two entries: $50.00 of credit bought with a top-up, and $5.73 applied to an invoice." src="docs/assets/readme-credit-light.png" width="100%">
</picture>

**2. When the credit runs out, your gateway stops them.** It asks before each call:

```bash
curl -G https://billing.example.com/v1/gate -d external_customer_id=acme \
  -H "Authorization: Bearer $HARDCOUNT_INGEST_KEY"
```

```text
{"serve": false, "reason": "credit_used_up", "external_customer_id": "acme", …}
```

With LiteLLM, the plugin asks for you, and the caller gets a `402`: "Your prepaid credit is used up. Top up to continue."

**3. Each month, the usage becomes an invoice, paid from the credit.** It has one line for each model and type of token.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme-invoice-dark.png">
  <img alt="An invoice in the dashboard, issued Dec 1, 2026 for Nov 1 to Nov 30, 2026. Five lines: input, output and cache_read tokens for claude-sonnet-4.5, and input and output tokens for claude-haiku-4.5. Each is priced per 1M tokens and marked paid from prepaid credit. Subtotal $5.73, credits applied -$5.73, amount due $0.00." src="docs/assets/readme-invoice-light.png" width="100%">
</picture>

The pictures are from test mode.

---

## Quick start

Try Hardcount on your own computer. It starts in test mode, where no real money moves, and needs no Stripe account. The first run takes about two minutes, most of it downloading.

You need git and Docker 24 or newer with the Compose plugin. On Windows, run it inside WSL.

**1. Start Hardcount**

```bash
git clone --branch v0.16.1 https://github.com/gethardcount/hardcount.git
cd hardcount/deploy/compose
./quickstart.sh
```

If port 8080 is taken, run `./quickstart.sh destroy`, then `HARDCOUNT_PORT=9000 ./quickstart.sh`, and use port 9000 below.

**You see:** "Hardcount is running.", then your dashboard address, email, password and a test API key. The script also saves them, and a live key, in `deploy/compose/quickstart-credentials.json`.

Open `http://localhost:8080` and sign in. Hardcount opens in test mode, and it is empty.

**2. Run the demo**

```bash
./quickstart.sh demo
```

The demo sells a test customer $50.00 of credit and sends usage, the way LiteLLM would. Then it ends the customer's plan, so you get the invoice now and not at the end of the month.

**You see:** ten steps, each ending in a green ✓, then links to the invoice and the customer. [Each demo step, and where to click](docs/quick-start.md)

**3. Stop or remove it**

`./quickstart.sh stop` keeps your data. `./quickstart.sh destroy` deletes it, and cannot be undone.

**Next:** [see a customer refused at zero](docs/quick-start.md#part-4-optional-see-the-gate-refuse-a-customer) · [send your own usage and get a first invoice](docs/first-invoice.md) · [connect Stripe and charge a test card](docs/guides/connect-stripe.md) · [run it for real on one VM](docs/production-one-vm.md)

---

## Why you can trust it with money

- **A crash during billing bills nobody twice.** Four times, we stopped or froze the server that was billing 300 customers. All 1,200 bills were made, none of them twice. With two servers, the other one takes over in about 10 seconds. [What a crash does to your bills](docs/benchmarks/failure-correctness.md)
- **A lost answer from Stripe does not charge a card twice.** Hardcount writes the payment on the invoice before any money moves. If no answer comes, it asks Stripe about that payment before it charges again. [Every payment failure, and what happens](docs/payments.md)
- **If Hardcount is down, your gateway keeps working.** The LiteLLM plugin serves by default, and you can make it refuse. Usage sent meanwhile can be lost, and you can send it again from LiteLLM's spend log. [When Hardcount is down](docs/stop-usage-when-credit-runs-out.md#when-hardcount-or-postgres-is-down)

**For engineers:** [how the hard parts work](docs/how-the-hard-parts-work.md): the transactional outbox, leader leases, locks, reconcilers, and a card charge whose answer got lost. Each with its code and its test.

---

## Is Hardcount right for you?

**A good fit if:**

- **You sell your customers prepaid credit** for AI usage, priced per token by model.
- **You want billing data on your own servers.** Usage and invoices stay in your own Postgres. Stripe sees what it charges or taxes, and that customer's details, never usage.
- **You have up to about a million usage events a day.** A small server took that rate in our test. [Load results, and larger servers](docs/scale.md)

**Not a fit if you need:**

- **A monthly or per-seat fee, or usage charged to a card after the month.** Stripe Billing does subscriptions well.
- **Tiered or volume prices, or more than one plan for a customer.** Each price is a rate per unit.
- **A processor other than Stripe, or a way to pay online other than a card.** You can record a bank transfer by hand.
- **A client library.** There are none yet: you call the HTTP API.
- **Payouts split between sellers, accounting reports, or sales contracts with phases.**

[How it compares](docs/comparison.md) with LiteLLM alone, Flexprice, Lago, OpenMeter and Stripe's token billing, and where they are ahead.

---

## Docs

- [How Hardcount works](docs/how-hardcount-works.md): from a usage event to a paid invoice, step by step
- [Every feature](docs/features.md)
- [All docs](docs/README.md), by what you want to do
- [Roadmap](docs/roadmap.md) · [Changelog](CHANGELOG.md)

---

## Community and contributing

- **Questions, or evaluating a deployment:** [GitHub Discussions](https://github.com/gethardcount/hardcount/discussions)
- **Bugs:** [Issues](https://github.com/gethardcount/hardcount/issues). Bugs that affect money come first.
- **Security:** [`SECURITY.md`](SECURITY.md). Report privately, not in a public issue.
- **Contributing:** we are not accepting outside pull requests at this time. A bug report or a proposed fix in an issue is welcome, and credited: [`CONTRIBUTING.md`](CONTRIBUTING.md).

## License

[MIT](LICENSE)
