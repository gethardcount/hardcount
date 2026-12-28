# Hardcount documentation

Hardcount is a billing system you run yourself, for teams that resell model
access through their own LLM gateway, such as LiteLLM. Your customers buy
credit by card through Stripe. Your gateway or your app sends usage, and
Hardcount prices it and pays each usage invoice from the credit. Before each
call, your gateway can ask Hardcount whether the customer still has credit.
Hardcount does that one job
([what it does not do](../README.md#is-hardcount-right-for-you)).

**New here?** Read [How Hardcount works](how-hardcount-works.md), then run
the [quick start](quick-start.md).

- **Get started:** [How Hardcount works](how-hardcount-works.md) ·
  [Quick start](quick-start.md) ·
  [Send usage and get your first invoice](first-invoice.md).
- **Concepts:** [The data model](concepts/data-model.md) ·
  [Usage events](concepts/usage-events.md) ·
  [Meters and prices](concepts/meters-and-prices.md) ·
  [Subscriptions](concepts/subscriptions.md) ·
  [Invoices](concepts/invoices.md) · [Credits](concepts/credits.md) ·
  [Payments](concepts/payments.md) · [Margin](concepts/margin.md) ·
  [Glossary](glossary.md).
- **Guides:** [AI pricing reference](ai-pricing.md) ·
  [Bill for AI tokens by model](guides/bill-for-ai-tokens.md) ·
  [Sell prepaid credit](guides/sell-prepaid-credit.md) ·
  [Let customers buy credit](guides/let-customers-buy-credit.md) ·
  [Automatic top-up](guides/automatic-top-up.md) ·
  [Refund unused credit](guides/refund-unused-credit.md) ·
  [Move customers to prepaid credit](guides/move-customers-to-prepaid-credit.md) ·
  [Stop usage when credit runs out](stop-usage-when-credit-runs-out.md) ·
  [Send usage from LiteLLM](integrations/litellm.md) ·
  [LiteLLM reference](integrations/litellm-reference.md) ·
  [Receive webhooks](guides/receive-webhooks.md) ·
  [Connect Stripe](guides/connect-stripe.md) ·
  [Manage API keys](api-keys.md) · [Set up tax](ops/tax-calculation.md).
- **API reference:** [API overview](api-surface.md) ·
  [Authentication and keys](api/authentication.md) ·
  [Errors](api/errors.md) · [Idempotency](api/idempotency.md) ·
  [Pagination](api/pagination.md) · [Versioning](versioning.md) ·
  [Rate limits](api/rate-limits.md) ·
  [Timing and limits](api/timing-and-limits.md) ·
  [Code samples: curl, Node, Python, Go](api/two-calls.md) ·
  [Every endpoint](../api/openapi.yaml)
  ([the OpenAPI file](https://raw.githubusercontent.com/gethardcount/hardcount/main/api/openapi.yaml)) ·
  [Webhooks](webhooks.md) · [Webhook events](api/webhook-events.md).
- **Self-host:** [Overview](self-host.md) ·
  [Production on one VM](production-one-vm.md) ·
  [The Compose files](../deploy/compose/README.md) ·
  [High availability](ops/high-availability.md) ·
  [Settings](settings.md) · [Postgres](ops/postgres-requirements.md) ·
  [Backups](ops/backup-considerations.md) · [Restore](ops/restore.md) ·
  [Upgrades](upgrades.md) ·
  [How much it handles](scale.md) ·
  [Monitoring](ops/runbook/monitoring.md) ·
  [Set up email](ops/email-setup.md) ·
  [Payment failure handling](payments.md) ·
  [Runbook](ops/runbook/index.md).
- **Security:** [Security policy](../SECURITY.md) ·
  [Threat model](security/threat-model.md) ·
  [What data Hardcount stores](security/data.md) ·
  [Verify a release](ops/verify-a-release.md).
- **Internals:** [How the hard parts work](how-the-hard-parts-work.md) ·
  [Architecture](architecture.md) ·
  [How we test](testing.md) · [How Hardcount keeps a bill right](ENGINEERING.md) ·
  Benchmarks: [what a crash does to your bills](benchmarks/failure-correctness.md)
  and [how fast Hardcount takes usage](benchmarks/sustained-throughput.md) ·
  [Design decisions](adr/README.md) · [Records](dev/records/README.md).
- **Project:** [What Hardcount does](features.md) ·
  [How Hardcount compares](comparison.md) · [Roadmap](roadmap.md) ·
  [CHANGELOG](../CHANGELOG.md).
- **Contribute** (changing Hardcount itself):
  [Guides for contributors](dev/README.md) ·
  [Contributing](../CONTRIBUTING.md).
