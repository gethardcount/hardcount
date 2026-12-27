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

Hardcount is billing software you run on your own servers. It sells your customers prepaid credit, prices the AI tokens they use, and tells your gateway when a customer's credit has run out. Each month it invoices the usage and pays the invoice from the credit. You also see what each customer costs you.

It is one program with a dashboard, and needs Postgres. It is free and open source (MIT). There is no paid edition and no fee on what you bill. Stripe charges its normal card fee. [Why Hardcount exists →](docs/why-hardcount.md)

## Who it is for

Teams that resell model access to their own customers through an LLM gateway, such as LiteLLM, and want to be paid before the tokens are used. One engineer can run it.

Hardcount does that one job. It is not a general subscription billing system. A plan is the list of prices a customer pays for usage, and each customer needs one. It has no fixed fee, and usage is never charged to a card. [Is it right for you? →](#is-hardcount-right-for-you)

---

## What it looks like

A customer bought $50.00 of credit and used $5.73 of it in November. On 1 December, Hardcount made this invoice and paid it from the credit, which leaves $44.27. It has one line for each model and type of token.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme-invoice-dark.png">
  <img alt="An invoice in the dashboard, issued Dec 1, 2026 for Nov 1 to Nov 30, 2026. Five lines: input, output and cache_read tokens for claude-sonnet-4.5, and input and output tokens for claude-haiku-4.5. Each is priced per 1M tokens and marked paid from prepaid credit. Subtotal $5.73, credits applied -$5.73, amount due $0.00." src="docs/assets/readme-invoice-light.png" width="100%">
</picture>

The margin report shows what the same usage cost you. Only you see it.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme-margin-dark.png">
  <img alt="The margin report for the same customer and month: usage billed $5.73, provider cost $2.76, margin 51.9%. By model: claude-sonnet-4.5 billed $3.88, cost $1.28, margin 67.1%; claude-haiku-4.5 billed $1.85, cost $1.48, margin 20.0%." src="docs/assets/readme-margin-light.png" width="70%">
</picture>

Both are from test mode. The provider costs are examples.

---

## Quick start

Try Hardcount on your own computer. It starts in test mode, where no real money moves, and needs no Stripe account. The first run takes about two minutes, most of it downloading.

You need git and Docker 24 or newer with the Compose plugin. On Windows, run it inside WSL.

**1. Start Hardcount**

```bash
git clone --branch v0.15.0 https://github.com/gethardcount/hardcount.git
cd hardcount/deploy/compose
./quickstart.sh
```

**You see:** "Hardcount is running.", then your dashboard address, email, password and a test API key. The script also saves them, and a live key, in `deploy/compose/quickstart-credentials.json`.

Open `http://localhost:8080` and sign in. Hardcount opens in test mode, and it is empty.

**2. Run the demo**

```bash
./quickstart.sh demo
```

The demo sells a test customer $50.00 of credit and sends the same usage as in the pictures above, the way LiteLLM would. Then it ends the customer's plan, so you get the invoice now and not at the end of the month.

**You see:** ten steps, each ending in a green ✓, then links to the invoice and the customer. [Each demo step, and where to click](docs/quick-start.md)

**3. Stop or remove it**

`./quickstart.sh stop` keeps your data. `./quickstart.sh destroy` deletes it, and cannot be undone. If port 8080 is taken, start with `HARDCOUNT_PORT=9000 ./quickstart.sh`.

**Next:** [send your own usage and get a first invoice](docs/first-invoice.md) · [connect Stripe and charge a test card](docs/guides/connect-stripe.md) · [run it for real on one VM](docs/production-one-vm.md) · [change Hardcount itself](CONTRIBUTING.md#development-setup)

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

**Selling credit.** You send a customer an invoice for credit. They pay it by card on its page, or you charge their saved card. They can also buy credit on their own credit page, once you turn that on. The credit arrives with the payment. It never expires unless you set a number of days, and you can [refund what a customer has not used](docs/guides/sell-prepaid-credit.md#refund-unused-credit). [Sell prepaid credit](docs/guides/sell-prepaid-credit.md)

**With LiteLLM, you write no code.** LiteLLM sends each call's usage to Hardcount, with the customer named in the call's `user` field. A plugin file asks Hardcount before each call, and refuses a customer whose credit has run out. [Connect LiteLLM](docs/integrations/litellm.md)

**With any other gateway, you make two calls:** one to ask before serving, and one to send the usage after.

<details>
<summary>The two calls</summary>

Use a usage-only API key. Before serving a customer, ask whether they have credit:

```bash
curl -s -G http://localhost:8080/v1/gate --data-urlencode "external_customer_id=acme" \
  -H "Authorization: Bearer $HARDCOUNT_INGEST_KEY"
```

The answer says `"serve": true` or `"serve": false`, and how many seconds to keep it. [Stop usage when credit runs out](docs/stop-usage-when-credit-runs-out.md)

After the call, send the tokens it used:

```bash
curl -X POST http://localhost:8080/v1/usage-events \
  -H "Authorization: Bearer $HARDCOUNT_INGEST_KEY" \
  -H "Content-Type: application/json" \
  -d '{"event_name": "tokens",
       "external_customer_id": "acme",
       "quantity": 1200,
       "dimensions": {"model": "claude-sonnet-4.5", "token_type": "input"},
       "idempotency_key": "req-42:input"}'
```

`external_customer_id` is your own ID for the customer. `dimensions` are labels on the usage, here the model and the kind of token, and they pick the price. Send the same `idempotency_key` again, and Hardcount counts the event once. [Your first invoice, step by step](docs/first-invoice.md)

</details>

**A model with no price is not billed.** Its usage is recorded, and Hardcount tells you on its Home page and by webhook, so you can add a price. [How a price is picked](docs/ai-pricing.md#how-hardcount-picks-the-price-for-an-event)

**A customer can go a little past zero.** Your gateway keeps each answer for a few seconds, and what they use in that time still counts. No card is charged for it: their next credit purchase pays it first. They go further if your gateway does not ask, or if you turn off **Stop when credit runs out** for them. [How far past zero](docs/stop-usage-when-credit-runs-out.md#how-far-past-zero-a-customer-can-go)

---

## Why you can trust it with money

- **A crash during billing bills nobody twice.** We killed the billing process at five different points while it billed 40 customers' plans, then let a second one finish. Each time there were 40 invoices, none twice and none missing (2026-08-15). [What a crash does to your bills, with a newer test](docs/benchmarks/failure-correctness.md)
- **A lost answer from Stripe does not charge a card twice.** Hardcount writes the payment on the invoice before any money moves. If no answer comes, it asks Stripe about that payment before it charges again. [Every payment failure, and what happens](docs/payments.md)
- **If Hardcount is down, your gateway keeps working.** By default, the LiteLLM plugin repeats a customer's last answer for up to 5 minutes, then serves. You can make it refuse instead. Usage sent meanwhile can be lost: LiteLLM retries for up to 75 seconds, and older versions drop it. You can send it again from LiteLLM's spend log. [When Hardcount is down](docs/stop-usage-when-credit-runs-out.md#when-hardcount-or-postgres-is-down)
- **If you run two or more servers, another one takes over billing in about 10 seconds** (measured on one computer, 2026-08-30). [How we measured it](docs/dev/records/failure-correctness-2026-08.md#5-how-fast-a-dead-leader-is-replaced)

For engineers: [how Hardcount is built, and the evidence for each rule](docs/ENGINEERING.md).

---

## Is Hardcount right for you?

**Hardcount is young.** It has one maintainer and no production users yet. Until version 1.0.0, a new release can break the API ([what to expect from each release](docs/versioning.md)). There are no client libraries yet: you call the HTTP API.

**A good fit if:**

- **You sell your customers prepaid credit** for AI usage, priced per token by model.
- **You want billing data on your own servers.** Usage and invoices stay in your own Postgres. Stripe sees each card payment and the paying customer's details. With Stripe Tax, it also sees the credit purchases and handmade invoices it taxes, never usage.
- **You have up to about a million usage events a day.** A €6.49-a-month server took that rate for 20 minutes with no errors (v0.8.0; price checked 2026-10-17). Plan 15 to 18 GB of database disk a month. [Load results, and larger servers](docs/scale.md)

**Not a fit if you need:**

- **A monthly or per-seat fee, or usage charged to a card after the month.** Stripe Billing does subscriptions well.
- **Tiered or volume prices, or more than one plan for a customer.** Each price is a rate per unit. For a lower rate, give the customer a plan of their own.
- **A processor other than Stripe, or a way to pay online other than a card.** You can record a bank transfer by hand. [Tell us which processor you need](https://github.com/gethardcount/hardcount/issues).
- **A marketplace that splits payouts** between sellers (Stripe Connect).
- **Revenue recognition or accounting reports.** Export the data to your own warehouse.
- **Quotes or multi-phase contracts** for sales-led deals.

**Before you start,** read what the [ready-made price lists leave out](docs/ai-pricing.md#price-lists), what Hardcount [does not do when credit runs low](docs/guides/sell-prepaid-credit.md#what-the-customer-sees-when-their-credit-runs-out), and [which invoices it emails](docs/concepts/payments.md#usage-invoices).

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
