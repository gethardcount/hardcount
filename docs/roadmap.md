# Roadmap

What Hardcount is building now, what comes next, what waits for a reason, and
what it will not build. Plans can change; when they do, this page changes
first. Every shipped change, with its date, is in the
[CHANGELOG](../CHANGELOG.md).

## Now

Making the billing path simpler to read and harder to get wrong, one part at
a time. A part is finished when each thing is done one way, nothing falls
back silently, and what nobody uses is gone.

- **Done:** API keys, the path a request travels, and time: one piece of
  work reads one time. In subscriptions: trials, pausing collection, seat
  counts, changes in the middle of a period and spend thresholds are
  removed, and a subscription holds one plan.
- **After that:** the rest of subscriptions, then invoices, payments,
  dunning and signing in.

The first items under [Next](#next) are built beside this work, one at a
time. A release goes out when a part is finished. Where a part holds
something only a general subscription product needs, it may be removed; the
[changelog](../CHANGELOG.md) says so when it is.

## Next

**Who the next work is chosen for:** a small team that runs its own LLM
gateway, such as LiteLLM, resells model access to its own customers, and
charges their cards through its own Stripe account. That is a bet, not a
finding: if you bill another way and something here is in your way,
[say so](https://github.com/gethardcount/hardcount/issues). Nothing below
works only with LiteLLM. The usage API stays the contract.

In this order:

1. **A top-up your customer starts.** A link where your customer buys credit
   with a card, through your Stripe account. The credit arrives when the
   payment does. Today you create each top-up, and the customer pays it by
   card on its page ([how](guides/sell-prepaid-credit.md)).
2. **Stop a customer whose prepaid credit has run out, at the gateway.**
   Hardcount tells your gateway, and the gateway refuses the calls. A LiteLLM
   proxy does it with a plugin, another gateway with its own code
   ([how](stop-usage-when-credit-runs-out.md)). Hardcount itself still never
   refuses usage.
3. **A usage and balance page your customers can open,** with a way to top
   up. Today's public cost page gives the figures to your app; this is a
   page a customer can use on their own.
4. **Automatic top-ups.** When the balance falls below a level, the
   customer's card is charged for more credit. Today this is your own code,
   from the recipe in the guide
   ([how](guides/sell-prepaid-credit.md#automatic-top-up-with-your-own-code)).
5. **A check against the gateway's own log.** Today you compare Hardcount's
   usage with the gateway's spend log with SQL
   ([how](ops/runbook/litellm-spend-gap.md)).
6. **A price set as your provider's cost plus a markup,** so your prices
   follow the provider's.
7. **Billed or not, on each usage event.** The Usage page shows whether an
   invoice billed each event and, if not, why, with a filter. Hardcount records
   it when it invoices the period, so it says what the invoice did. Today
   only the answer to the event says what Hardcount found when it arrived.
8. **Generated SDKs for Go and TypeScript,** built from
   [`api/openapi.yaml`](../api/openapi.yaml).

## Later

Each item waits until someone using Hardcount needs it:

- Several subscriptions for one customer on one meter, such as one per
  project.
- Spend alerts for usage billed after the period: an alert level on a
  subscription, with a webhook and an email when usage crosses it. Prepaid
  credit already sends low and used-up events
  ([events](api/webhook-events.md)).
- An allowance for each user inside one paying account, with a pool the
  account shares.
- Payment methods beyond cards, such as SEPA or ACH debits, on the hosted
  invoice page.
- A second payment processor.
- Splitting the usage table by month, a retention window for old events,
  and a read replica: when an install passes about 50 million events, or
  expects more than 5 million a day ([scale](scale.md#if-you-need-more)).
- Quarterly billing, volume tiers, a start date on subscriptions, and
  currencies with no minor unit, such as JPY.
- Monthly usage on a yearly plan, on one subscription. Today a yearly plan
  bills its usage at the end of the year; for monthly usage, add a monthly
  subscription ([how](ai-pricing.md#usage-on-a-yearly-plan)).
- Billing late usage on the next invoice.
- After a restore, turning a payment whose invoice the restore lost into
  credit for its customer. Today the catch-up lists such a payment, and the
  operator grants the credit or refunds it by hand
  ([restore](ops/restore.md#payments-whose-invoice-the-restore-lost)).
- Importing LLM prices from a public price list.
- Two-factor sign-in.
- Data deletion, compliance documents (SOC 2, audit-log retention), and
  roles that limit what a team member can do. Every team member has full
  access today.
- A base fee edit on a used plan that applies from each subscriber's next
  period.
- Bulk actions, moving many subscriptions to a new plan at once, and a tool
  to move from Stripe Billing.
- A Helm chart and a Terraform module. Docker Compose is the supported
  install.

## Not building

- Kafka, ClickHouse, Temporal or a fleet of workers. Hardcount stays one server
  program on Postgres, plus Redis in production. Past one table's limits,
  the plan is to split the Postgres table by month.
- Stripe Billing or Stripe Invoicing as a second record of each invoice.
- A licence key or an enterprise edition. Hardcount stays MIT, with one
  edition.
- Entitlements (feature gating) and hard usage caps inside Hardcount. Your app
  enforces limits. This is looked at again if two or more teams using
  Hardcount ask for feature gating.
- A plugin system.
- Plan phases, plan versions, an XML catalog, several API versions side by
  side, or GraphQL beside REST. Because prices are set per plan, keeping
  customers on an old price means a separate plan.
- A double-entry accounting ledger or revenue recognition.
- Duplicate checks that are optional or that expire.
- Money in floating-point numbers.
- Charging a card again, with a new Stripe idempotency key, while Stripe may
  still finish a first charge whose result was unclear. A new key is used
  only once Stripe has shown no payment for that charge for 24 hours
  ([why](adr/127-a-lost-charge-result-is-resolved-by-asking-stripe.md)).
- Coupons, a portal where customers manage their own subscription, quotes,
  contracts and minimum spend.
- Telemetry of any kind.
- Docs kept outside this repo. The pages on gethardcount.com/docs are
  built from this repo's `docs/`.

## Shipped recently

November 2026, v0.12.0 (see the [changelog](../CHANGELOG.md)):

- **A subscription holds one plan.** A customer who needs two plans gets two subscriptions; a plan change is scheduled for the end of the period ([upgrade notes](upgrades.md#upgrade-to-v0120)).
- **A plan's terms hold still once it is used:** its base fee and billing timing are fixed, and a customer has at most one active subscription on a plan.
- **Charging an invoice says why it did not:** Collect refuses an invoice's state with `409` and a code for each cause, and answers `503` when it could not reach Stripe at all ([errors](api/errors.md#409-conflict)).

November 2026, v0.11.0:

- **Prepaid credit is sold as a top-up.** An invoice for credit that the customer pays by card on its page, issued when it is paid. Unused credit can be refunded, and money returned in Stripe takes its credit back ([guide](guides/sell-prepaid-credit.md)).
- **A gateway's usage-only key reads a customer's live credit balance,** so one key reports usage and tells the gateway when to stop serving ([how](stop-usage-when-credit-runs-out.md)).
- **What only a general subscription product needs is removed:** test clocks, trials, pausing collection, a cancel on a chosen date, item changes in the middle of a period, item quantities and spend thresholds ([upgrade notes](upgrades.md)).
- **The dashboard's first steps follow the path:** connect Stripe, make a gateway key, set prices, put a customer on a plan, sell credit. The demo sells credit too.

November 2026, v0.9.1 to v0.10.0:

- **Each API route states who may call it,** and a request that was refused no longer holds its `Idempotency-Key`.
- **Draft subscriptions and the `X-API-Key` header are removed.** A subscription starts when it is created, and a key is sent as `Authorization: Bearer`.
- **A restored database catches up with Stripe before it serves.** After a restore, Hardcount refuses to start until `hardcount restore catch-up` has applied every payment, refund, dispute and saved card Stripe recorded since the backup ([ADR-135](adr/135-restore-refuses-to-serve-until-caught-up.md)).
- **A refund made in the Stripe dashboard is recorded.** It becomes a credit note when it plainly fits the invoice, so the documents and Stripe Tax match the card; otherwise the invoice shows a notice ([ADR-134](adr/134-refunds-made-in-stripe-are-recorded.md)).
- **A usage-only API key for LiteLLM and other gateways.** It sends usage events ([key types](api-keys.md#key-types)). The platform key type and `/v1/tenants`, which nothing could use, are removed ([ADR-133](adr/133-api-key-types-secret-and-ingest.md)).

October 2026, v0.9.0 ([everything it changes](../CHANGELOG.md)):

- **Velox is now Hardcount.** Binaries, settings, key and id prefixes, images, metrics, headers and the cookie carry the new name. v0.9.0 installs fresh: it refuses a database an earlier build made.
- **Usage prices are set per plan.** Two plans can charge different rates for one meter. A price is `per_unit`, `graduated` or `package`, and a change applies from each subscriber's next billing period. The base fee stays locked while a subscription uses the plan; to change it, make a new plan ([ADR-130](adr/130-usage-prices-belong-to-the-plan.md)).
- **A meter has one aggregation,** fixed once it has a usage event. Its `key` is now `event_name`.
- **A usage event says when it will not be billed.** The 201 and each batch result carry a `billing_status`: no price takes it, the plan does not price its meter, no subscription covers its time, or its period was already invoiced.
- **Prepaid credit carries its currency** and pays only invoices in that currency ([ADR-129](adr/129-credit-carries-its-own-currency.md)).
- **3-D Secure is not a decline.** A card payment the bank wants the customer to confirm is no longer treated as a declined card.
- **Migrations run with goose.** A failed migration leaves nothing to repair by hand, and `hardcount migrate force` is gone.
- **One shape for the API.** Lists answer `{data, total}`, every error uses one envelope, request bodies with an unknown field are refused, and publishable API keys are removed.
- **The first-invoice guide runs in CI** on every pull request, and each output is checked against the page.

October 2026 (v0.5.0 to v0.8.2):

- **Try it with one script.** `deploy/compose/quickstart.sh` starts Hardcount from the published images and prints a login, and `./quickstart.sh demo` runs AI token usage through to an invoice.
- **Usage that arrives a little late is billed.** An invoice is built an hour after its period ends (`INVOICE_GRACE_PERIOD`), so usage that arrives a little late still counts.
- **New accounts retry failed payments.** Each new account starts with a retry policy in each mode.
- **Live credit balance.** `GET /v1/credits/balance/{customer_id}/live` and the public cost page show how much prepaid credit a customer has left, including usage not yet invoiced.
- **LiteLLM usage for a customer that does not exist yet is kept.** Hardcount holds it and shows it on the Usage page. Create the customer, then release it once.
- **Issued invoices do not change.** An invoice or credit note keeps the customer and company details it was issued with.
- **Release images for ARM and Intel/AMD**, signed with cosign.

July to September 2026:

- Prepaid commits (credit the customer pays for up front), drawn down by
  later invoices.
- Provider cost tables and per-customer margin.
- Team invites.
- Safer handling of card charges whose outcome is unclear, and of unpaid invoices.
- An automated check that runs the money consistency rules in CI.
- Running several copies of Hardcount at once, with background jobs handed over in seconds when one stops.

**Next:** try it on your computer with the [quick start](quick-start.md).
