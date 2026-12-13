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

For teams that resell model access to their own customers through an LLM gateway such as LiteLLM. Your customers buy credit by card: on a top-up from you, or on their own credit page. Your gateway sends each call's tokens, Hardcount prices them per model, and your gateway asks Hardcount whether the customer still has credit. Each month Hardcount invoices the usage and pays the invoice from the credit, and you see what each customer costs you. It runs on your own servers, and your billing data stays in your own Postgres.

Hardcount does that one job. It is not a general subscription billing system: a plan has no fixed fee, and usage is never charged to a card. [What it does not do →](#is-hardcount-right-for-you)

Free and open source (MIT): no paid edition, no fee on what you bill, and light enough to run yourself. Stripe charges the card at its normal fee. [Why Hardcount →](#why-hardcount)

---

## What it looks like

From the [demo](#quick-start), in test mode: a customer bought $50.00 of credit and used $5.73 of it. The invoice has one line per model and token type, and the credit pays it, which leaves $44.27. Your margin on it is 51.9% (Sonnet 67.1%, Haiku 20.0%), shown only to you.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/readme-invoice-dark.png">
  <img alt="The lines of the demo invoice in the dashboard: input, output and cache_read tokens for claude-sonnet-4.5, and input and output tokens for claude-haiku-4.5, each priced per 1M tokens, marked canceled mid-period and paid from prepaid credit. Subtotal $5.73, credits applied -$5.73, amount due $0.00. Under them: Paid from prepaid credit. Any tax was charged when the credit was bought." src="docs/assets/readme-invoice-light.png" width="100%">
</picture>

---

## Quick start

Try Hardcount on your own computer. It runs in test mode, where no real money moves, and needs no Stripe account. From the clone to the end of the demo takes about two minutes the first time, most of it downloading the images, and seconds after that. Connecting [LiteLLM](docs/integrations/litellm.md) and [Stripe](docs/guides/connect-stripe.md), for a card payment, are not in that time.

You need git and Docker 24 or newer with the Compose plugin. On Windows, run it inside WSL.

**1. Start Hardcount**

```bash
git clone --branch v0.14.0 https://github.com/gethardcount/hardcount.git
cd hardcount/deploy/compose
./quickstart.sh
```

**You see:** "Hardcount is running.", then your dashboard address, email, password and a test API key. The password is shown only once; the script also saves the email, password and test key, and a live key, in `deploy/compose/quickstart-credentials.json`.

Open `http://localhost:8080` and sign in. Hardcount opens in test mode, and it is empty.

**2. Run the demo**

```bash
./quickstart.sh demo
```

The demo sets up AI token prices, creates a customer and sells them $50.00 of prepaid credit. It sends token usage the way a LiteLLM proxy would, and shows the credit left as your gateway reads it, the invoice so far and the margin report. Then it ends the test customer's plan, so Hardcount issues the invoice now and pays it from the credit.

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

A customer can go a little past zero: what they spend in the seconds before the gateway refuses them, usually a few ([how far](docs/stop-usage-when-credit-runs-out.md#how-far-past-zero-a-customer-can-go)). They go further when their **Stop when credit runs out** switch is off, or when your gateway does not ask. No card is charged for that usage. Their next credit purchase pays it first.

You sell a customer credit with a top-up: an invoice for credit that they pay by card on its page, or that you charge to their saved card. Customers can also buy credit on their own credit page, once you turn that on. The credit arrives with the payment. [Sell prepaid credit, step by step](docs/guides/sell-prepaid-credit.md)

**With LiteLLM, you write no code.** LiteLLM's own callback sends each call's usage to Hardcount, and one plugin file asks Hardcount before each call and refuses a customer whose credit has run out. Each call names the customer in its `user` field. [Connect LiteLLM, step by step](docs/integrations/litellm.md)

**With any other gateway, make two calls,** with a usage-only key (`ingest` in the API). Before a call, ask whether to serve the customer:

```bash
curl -s -G http://localhost:8080/v1/gate --data-urlencode "external_customer_id=acme" \
  -H "Authorization: Bearer $HARDCOUNT_INGEST_KEY"
```

```json
{
  "serve": true,
  "reason": "credit_left",
  "external_customer_id": "acme",
  "currency": "USD",
  "estimated_remaining_cents": 5000,
  "past_zero_cents": 0,
  "computed_at": "2026-12-10T20:26:40.132635837Z",
  "age_seconds": 0,
  "ask_again_seconds": 4
}
```

A customer whose credit is used up gets this, with how far past zero they went:

```json
{
  "serve": false,
  "reason": "credit_used_up",
  "external_customer_id": "acme",
  "currency": "USD",
  "estimated_remaining_cents": 0,
  "past_zero_cents": 80,
  "computed_at": "2026-12-11T04:32:07.560136636Z",
  "age_seconds": 0,
  "ask_again_seconds": 4
}
```

Serve the call when `serve` is true, and refuse it when it is false, with a message that tells the customer to buy credit. Keep the answer for `ask_again_seconds`. [Stop usage when credit runs out](docs/stop-usage-when-credit-runs-out.md)

After the call, send what it used. Once the customer and its prices exist, one usage event looks like this:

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

`external_customer_id` is your own ID for the customer. The `dimensions` pick the price: here, Sonnet 4.5 input tokens. If you send the same `idempotency_key` again, Hardcount counts the event once. [Your first invoice, step by step](docs/first-invoice.md)

---

## Why Hardcount

The gaps Hardcount is built for:

| The gap | What Hardcount does |
|---|---|
| **Stripe Billing takes a cut:** 0.7% of billing volume on its pay-as-you-go plan, and its basic usage billing can't price each model and token type on one meter. | **No Stripe Billing fee.** Stripe still charges the card. One meter prices every model and token type. |
| **Key parts sit behind a paid licence,** such as Lago's live credit balance. | **One free edition.** MIT, with no paid edition. |
| **Some are heavy to run:** Flexprice's default setup runs nine services, including Kafka and ClickHouse. | **One Go program, Postgres and Redis.** The ready-made Compose setup runs five small containers. |
| **A customer can cost you more than they pay,** because AI costs move with usage. | **Margin per customer and per model,** from the provider cost Hardcount records on each usage event as it arrives. OpenMeter and Flexprice report cost too. |

Stripe still charges its normal card fee, and Stripe Tax's fee if you use it. Every claim above has a source in [Why Hardcount exists](docs/why-hardcount.md), and [How it compares](docs/comparison.md) lists where the other projects are ahead.

---

## Is Hardcount right for you?

**Pre-1.0.** Hardcount is young: one maintainer, Stripe and cards only, no SDKs yet, no production users yet. Until 1.0.0, a minor release can break the API, and a patch release can change something you rely on ([versioning before 1.0](docs/versioning.md)).

**A good fit if:**

- **You resell model access through your own LLM gateway,** such as LiteLLM, and sell your customers prepaid credit that their usage draws down, priced per token by model and token type.
- **You want billing on your own servers.** Usage and invoice records stay in your own Postgres. Stripe sees each card payment and the paying customer's details. With Stripe Tax it also sees the lines it taxes: credit purchases and invoices you make by hand, never usage.
- **You are a small or mid-size team.** One engineer can run it, on one server or several.
- **Your volume is up to about a million usage events a day.** A €6.49-a-month server took that rate for 20 minutes with no errors (measured on v0.8.0). Plan 15 to 18 GB of database disk a month at that volume. [How we measured](docs/scale.md)

**Not a fit if you need:**

- **A monthly or per-seat fee, or usage charged to a card after the month.** A plan bills only usage, and credit pays it. Stripe Billing does subscriptions well.
- **Tiered or volume prices, or more than one plan for a customer.** Each price is a rate per unit. For a lower rate, give the customer a plan of their own.
- **A processor other than Stripe, or a way to pay online other than a card.** Stripe is the only one built in today. [Tell us which one you need](https://github.com/gethardcount/hardcount/issues).
- **A marketplace that splits payouts** between sellers (Stripe Connect). Hardcount bills your own customers.
- **Revenue recognition or accounting reports.** Export the data to your own warehouse.
- **Quotes or multi-phase contracts** for sales-led deals.

**Know before you start:**

- **Ready-made price lists cover Anthropic and OpenAI only.** For other models, you set each price yourself ([how](docs/ai-pricing.md#price-a-model-a-recipe-does-not-cover)).
- **A new price list comes with an upgrade of Hardcount.** Then **Update prices** on the plan's page takes it ([how](docs/ai-pricing.md#update-a-plan-from-the-list)).
- **A plan in EUR or GBP takes the list's numbers as they are:** a $3.00 list price is €3.00. The margin report shows no margin for it, because provider costs are in USD ([ready-made recipes](docs/ai-pricing.md#ready-made-recipes)).
- **Usage with no price is recorded, not billed and not taken from the credit,** such as a new model's. Home lists it, and a price you add bills it from when the price applies, not before ([how](docs/ai-pricing.md#how-hardcount-picks-the-price-for-an-event)).
- **Some OpenAI calls bill below what OpenAI charges you:** fast mode, regional processing, and cache writes that LiteLLM passes on with no lifetime (LiteLLM before 1.111.0, and chat completions calls). Web-search fees are not billed for any provider ([what the list leaves out](docs/ai-pricing.md#ready-made-recipes)).
- **There is no automatic top-up.** Your code can sell a customer more credit when theirs runs low ([recipe](docs/guides/sell-prepaid-credit.md#automatic-top-up-with-your-own-code)).
- **The low-credit warning goes to your webhook, not to the customer.** Once you set a level under **Settings → Invoicing**, Hardcount sends `credit.balance_low` to your endpoint and emails the customer nothing.
- **A usage invoice the credit pays in full is not emailed to the customer.** Send it with **Email invoice** on its page if they want one. One the credit does not cover is emailed once ([Payments](docs/concepts/payments.md#usage-invoices)).

---

## What's inside

- **Pricing:** a price per token for each model and token type, on one meter, and ready-made price lists for Anthropic and OpenAI at your markup. [AI pricing](docs/ai-pricing.md)
- **Selling credit:** top-ups paid by card, and a credit page where customers see what they have left and buy more. Your gateway asks Hardcount's gate (`GET /v1/gate`) before each call; a LiteLLM plugin does it for you. [Sell prepaid credit](docs/guides/sell-prepaid-credit.md) · [Stop usage when credit runs out](docs/stop-usage-when-credit-runs-out.md)
- **Billing you can trust:** Hardcount never bills the same period twice, because the database refuses a second invoice for it. Every usage line on an invoice links to the events behind it. [How Hardcount keeps a bill right](docs/ENGINEERING.md)
- **Getting paid:** cards through Stripe. When the bank declines a charge to the saved card for an invoice you made, the customer gets an email, once email is set up. For money a customer sends another way, such as a bank transfer, you record the payment on a top-up or on an invoice you made.
- **Running it:** one Go program with its background jobs inside, Postgres and Redis. No telemetry and no licence check. [Self-host](docs/self-host.md)

Every feature: [What Hardcount does](docs/features.md).

---

## Docs

[`docs/README.md`](docs/README.md) lists every doc by what you want to do: decide if Hardcount fits, try it, connect your product, run it in production, or contribute. Good places to start:

- [How Hardcount works](docs/how-hardcount-works.md): from a usage event to a paid invoice, step by step
- [How it compares](docs/comparison.md) with LiteLLM alone, Flexprice, Lago, OpenMeter and Stripe's token billing
- [Roadmap](docs/roadmap.md) · [Changelog](CHANGELOG.md)

---

## Community and contributing

- **Questions, or evaluating a deployment:** [GitHub Discussions](https://github.com/gethardcount/hardcount/discussions)
- **Bugs:** [Issues](https://github.com/gethardcount/hardcount/issues). Money-path bugs are triaged first.
- **Security:** [`SECURITY.md`](SECURITY.md). Report privately, not in a public issue.
- **Contributing:** we are not accepting outside pull requests at this time. A bug report or a proposed fix in an issue is welcome, and credited: [`CONTRIBUTING.md`](CONTRIBUTING.md).

## License

[MIT](LICENSE)
