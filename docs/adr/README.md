# Architecture Decision Records

This directory holds Hardcount's Architecture Decision Records (ADRs) —
short docs capturing one architectural decision each. Format follows
[Michael Nygard's 2011 convention](https://cognitect.com/blog/2011/11/15/documenting-architecture-decisions):
Title / Date / Status / Context / Decision / Alternatives / Consequences.
Every ADR also opens with a short **Summary**, so a reader learns the
current rule and status without reading the whole record.

ADRs are written when a decision is **worth re-litigating later** —
either because reasonable alternatives exist, because the constraints
behind the choice will likely shift, or because the decision shapes
multiple downstream design choices. They are **not** prose summaries
of every change; routine refactors and bug fixes belong in commit
messages + CHANGELOG.md, not here.

## Conventions

- **Numbering** is sequential; never re-used. Superseded ADRs stay in
  the directory with their `**Status:** Superseded by ADR-XXX` line —
  the historical context is the whole point.
- **Status** is one of: `Proposed`, `Accepted`, `Superseded by ADR-XXX`,
  `Deprecated`. Amendments to an accepted ADR are noted in the status
  line (e.g. `Accepted (amended YYYY-MM-DD)`); the reason goes in the
  amendment section, and the Summary is updated to the current rule.
- **Date** is when the ADR was first written. Amendment dates go in
  the status line and inline section headers.
- **Multi-platform claims** ("Stripe-parity", "industry standard")
  must quote verified source lines from at least 2-4 reference
  platforms. Single-platform spot-checks aren't research.
- New ADRs start from [TEMPLATE.md](TEMPLATE.md).
- **Deferred work** an ADR deliberately scopes out — with a written revisit
  trigger in its *Consequences* — gets a thin pointer row in
  [Open follow-ups](#open-follow-ups-deferred) below. The rationale stays in the
  ADR (no duplication → nothing to drift); the table only makes open deferrals
  discoverable in one place. Remove the row when the follow-up ships.

## Index

Each row links to the full record. Browse by Topic, or search this page for a term from the [glossary](../glossary.md).

| # | Date | Status | Topic | Decision |
|---|---|---|---|---|
| [001](001-paymentintent-only-stripe.md) | 2026-04-15 | Accepted | Payments | Charge through Stripe PaymentIntents only; Hardcount owns invoices and payment status |
| [002](002-per-domain-package-architecture.md) | 2026-04-15 | Accepted | Platform & ops | Each domain package owns its store, service and handler; peer domains never import each other |
| [003](003-postgresql-rls-multi-tenancy.md) | 2026-04-15 | Accepted | Auth & security | Every table carries `tenant_id`; Postgres Row-Level Security enforces tenant isolation |
| [004](004-event-sourced-credit-ledger.md) | 2026-04-15 | Accepted | Credits | Append-only credit ledger: each entry carries the running balance; no entry's amount is ever edited |
| [005](005-integer-cents-for-money.md) | 2026-04-15 | Accepted (amended); ADR-130 makes package prices decimal too (built in #1381); package prices gone (2026-12-07) | Billing | Store and compute money as integer cents; per-unit rates later became decimals (ADR-045) |
| [006](006-background-scheduler-vs-message-queue.md) | 2026-04-15 | Accepted (amended) | Platform & ops | Run billing on an in-process ticker; one replica runs each loop (ADR-114) |
| [007](007-revert-to-api-key-dashboard-auth.md) | 2026-04-29 | Superseded by ADR-011 | Auth & security | The dashboard logs in with a pasted API key kept in browser storage |
| [008](008-session-from-api-key.md) | 2026-04-29 | Superseded by ADR-011 | Auth & security | Dashboard sessions are httpOnly cookies minted from a validated API key |
| [009](009-invoice-attention.md) | 2026-04-30 | Accepted | Invoices | Every invoice payload carries one server-computed attention field: severity, reason, actions |
| [010](010-tenant-timezone-model.md) | 2026-05-01 | Accepted (amended) | Timezones | Store and send instants in UTC; show dates in the tenant's display timezone |
| [011](011-email-password-auth-and-clean-api-keys.md) | 2026-05-01 | Accepted (amended) | Auth & security | Dashboard signs in with email and password; API keys serve only SDK and curl callers |
| [012](012-day-grade-calendar-billing.md) | 2026-05-01 | Accepted (amended) | Billing | Billing periods start and end at tenant-timezone midnight; a day is the smallest unit |
| [013](013-invoice-attention-collection-state.md) | 2026-05-01 | Accepted | Invoices | Attention reports a missing payment method apart from an invoice that is awaiting payment |
| [014](014-sso-direction-embedded-oidc-saml.md) | 2026-05-02 | Accepted (amended) | Auth & security | When SSO is needed, embed OIDC and SAML libraries in-process; keep passwords homegrown |
| [015](015-test-clock-async-catchup.md) | 2026-05-04 | Accepted (queue and worker superseded by ADR-140) | Test clocks & simulated time | Advancing a test clock returns at once; a background worker runs the catch-up |
| [016](016-test-clock-soft-delete.md) | 2026-05-04 | Superseded by ADR-086 | Test clocks & simulated time | Deleting a test clock soft-deletes it and cancels its pinned subscriptions |
| [017](017-tax-retry-and-auto-finalize.md) | 2026-05-04 | Deprecated (2026-12-15) | Tax | A background job retries failed tax calculation; since 2026-12-10 the operator finalizes the invoice |
| [018](018-test-clock-retry-and-failure-reason.md) | 2026-05-04 | Accepted (amended) | Test clocks & simulated time | A failed test-clock advance stores its reason and can be retried |
| [019](019-stripe-connect-flushes-stuck-tax.md) | 2026-05-04 | Deprecated (2026-12-15) | Tax | Connecting Stripe retries invoices stuck on a missing or unauthorised tax provider |
| [020](020-invoice-timeline-coalesce-and-card-detail.md) | 2026-05-04 | Accepted (partly superseded) | Invoices | The server drops redundant provider rows from the invoice timeline and shows the charged card |
| [021](021-hosted-invoice-pay-flow-saves-pm.md) | 2026-05-03 | Accepted (amended) | Payments | Paying a hosted invoice saves the card to the customer for later off-session charges |
| [022](022-contextual-checkout-return-urls.md) | 2026-05-04 | Accepted | Payments | Stripe Checkout returns the operator to the page they started from, not a fixed URL |
| [023](023-post-decline-rendering-cleanup.md) | 2026-05-05 | Accepted (amended) | Payments | After a decline, one banner and one email per moment; no email during on-page payment |
| [024](024-activity-timeline-design-deferred.md) | 2026-05-05 | Accepted | Invoices | Keep building the timeline from several sources; add new primitives only on a named trigger |
| [025](025-attention-detail-vs-provider-response.md) | 2026-05-05 | Accepted | Invoices | Attention keeps Hardcount's own explanation apart from the raw text a provider returned |
| [026](026-error-boundary-sanitization.md) | 2026-05-05 | Accepted (amended) | Platform & ops | One function turns errors into HTTP responses; only typed, safe messages pass through |
| [027](027-customer-level-test-clock.md) | 2026-05-05 | Accepted | Test clocks & simulated time | Test clocks attach to the customer; subscriptions inherit the customer's clock |
| [028](028-billing-engine-period-loop-and-disjoint-flows.md) | 2026-05-05 | Accepted (amended) | Billing | Bill every due period in one call; cron and test-clock catch-up bill separate subscriptions |
| [029](029-fully-disjoint-test-clock-flows.md) | 2026-05-08 | Accepted | Test clocks & simulated time | Every time-driven job has separate wall-clock and per-test-clock flows |
| [030](030-simulated-time-everywhere-on-clock-pinned-entities.md) | 2026-05-08 | Accepted | Test clocks & simulated time | Every action on a clock-pinned entity runs on the clock's simulated time |
| [031](031-per-plan-base-bill-timing.md) | 2026-05-14 | Deprecated (2026-12-06) | Pricing & usage | Each plan bills its base fee in advance or arrears; usage always bills in arrears; a cancel keeps a fee billed in advance |
| [032](032-public-cost-dashboard-projection.md) | 2026-05-14 | Accepted (amended) | Integrations | A token-protected public JSON endpoint shows one customer's costs, with sanitized fields |
| [033](033-litellm-spend-adapter.md) | 2026-05-14 | Accepted (amended) | Integrations | LiteLLM pushes each call's spend to a Hardcount endpoint, which records it as usage events |
| [034](034-plan-billing-field-immutability.md) | 2026-05-15 | Deprecated (2026-12-06) | Pricing & usage | A plan's billing fields freeze once a live subscription uses it; names stay editable |
| [035](035-per-fact-simulated-time-anchoring.md) | 2026-05-16 | Accepted | Test clocks & simulated time | During test-clock catch-up, each record carries the simulated time its event happened |
| [036](036-dunning-campaigns-model.md) | 2026-05-16 | Deprecated (2026-12-07) | Dunning | A tenant keeps several dunning policies, one default, and can assign a policy per customer |
| [037](037-trial-end-and-activation-period-anchoring.md) | 2026-05-18 | Accepted (amended) | Subscriptions | Shared helpers compute the first period after a trial or activation; trial changes are atomic |
| [038](038-credit-note-three-channel-allocation.md) | 2026-05-24 | Accepted (amended 2026-12-07) | Credits | A credit note splits its amount across refund, credit balance and out-of-band channels; since 2026-12-07 a new note has no credit part |
| [039](039-cut-coupons-pre-launch.md) | 2026-05-30 | Accepted | Product scope | Remove coupons entirely before launch |
| [040](040-outbox-always-on.md) | 2026-05-30 | Accepted (amended) | Platform & ops | Webhooks and emails always go through the outbox; the on/off flags are removed |
| [041](041-tax-fallback-manual-removed.md) | 2026-05-30 | Accepted | Tax | If tax calculation fails, block the invoice; there is no fallback to manual tax |
| [042](042-tax-rate-decimal-precision.md) | 2026-05-31 | Accepted (partly superseded) | Tax | Store tax rates as `NUMERIC(7,4)` and prorate with a whole-day ratio |
| [043](043-drop-tax-rate-bp.md) | 2026-05-31 | Accepted | Tax | Drop the basis-point tax rate column at once; the decimal rate is the only storage |
| [044](044-canonical-ai-token-metering-model.md) | 2026-06-01 | Accepted; ADR-130 changes decision 4 (built in #1386) | Pricing & usage | Meter all AI tokens on one `tokens` meter; token type, model and provider are dimensions |
| [045](045-decimal-per-unit-pricing-rates.md) | 2026-06-01 | Accepted; amended 2026-10-24 (rate limits); ADR-130 changes the rate fields (built in #1381); one rate per price (2026-12-07) | Pricing & usage | Per-unit price rates are decimals (new rates: at most 12 places, under 10^18 cents); invoice amounts stay integer cents |
| [046](046-manual-tax-largest-remainder-apportionment.md) | 2026-06-03 | Accepted | Tax | Manual tax rounds the document total once and spreads the cents by largest remainder |
| [047](047-invoice-tax-rate-displays-statutory-not-effective.md) | 2026-06-05 | Accepted | Tax | Invoices show the statutory tax rate when taxed lines share one; else the effective rate |
| [048](048-credit-clawback-tax-reversal.md) | 2026-06-06 | Deprecated (2026-11-29) | Credits | Credit clawbacks go through a credit note, so the proportional tax is reversed too |
| [049](049-payment-settlement-primitive.md) | 2026-06-07 | Accepted | Payments | One idempotent settle step owns each Stripe charge's paid or failed outcome and side effects |
| [050](050-unpaid-source-proration-policy.md) | 2026-06-08 | Deprecated (2026-11-29) | Subscriptions | While the period invoice is unpaid, block changes that charge more; adjust ones that credit |
| [051](051-remove-customer-self-serve-portal.md) | 2026-06-09 | Accepted (amended 2026-12-01) | Product scope | Remove the customer self-serve portal; it is a B2C pattern our users do not need |
| [052](052-customer-tax-status-engine-determined-vs-override.md) | 2026-06-15 | Accepted | Tax | The tax engine decides tax status by default; manual reverse-charge or exempt overrides it |
| [053](053-explicit-payment-method-at-charge.md) | 2026-06-17 | Accepted | Payments | Hardcount picks the card to charge and names it on the charge; Stripe never chooses |
| [054](054-effective-unit-price-decimal-display.md) | 2026-06-17 | Accepted (amended); every price per unit (2026-12-07) | Invoices | Show per-unit prices at full precision; one backend function picks the billed or effective rate |
| [055](055-anniversary-month-end-anchor.md) | 2026-06-18 | Deprecated (2026-12-06) | Billing | Anniversary billing keeps the original day of month, clamped to each month's last day |
| [056](056-atomic-cross-interval-plan-swap.md) | 2026-06-19 | Accepted (amended) | Subscriptions | An immediate plan swap across billing intervals restructured the cycle in one transaction; the swap is removed (2026-11-29), its first-invoice factoring stays |
| [057](057-atomic-recoverable-downgrade-clawback.md) | 2026-06-20 | Deprecated (2026-11-29) | Credits | A downgrade's clawback credit note is created in the change transaction and issued with retry |
| [058](058-billing-date-math-tenant-timezone.md) | 2026-06-09 | Accepted (amended) | Timezones | All month and year billing date math is anchored in the tenant timezone |
| [059](059-guard-invoice-mutations-while-payment-in-flight.md) | 2026-06-22 | Accepted (amended) | Payments | In-flight payments block void, offline payment and write-off (parked excepted) |
| [060](060-no-payment-method-dunning-enrollment.md) | 2026-06-23 | Deprecated in part (2026-12-07) | Dunning | Invoices with no payment method enter dunning, like declined charges |
| [061](061-credit-note-issue-atomicity.md) | 2026-06-24 | Accepted (amended); ADR-132 decides what kind of credit comes back | Credits | Issuing a credit note commits internal effects in one transaction; external effects retry. Since 2026-12-07 a note is issued where it is made |
| [062](062-async-obligation-backbone.md) | 2026-06-25 | Accepted (amended) | Platform & ops | Move the retry sweeps onto one separate in-database obligations queue; the build is deferred |
| [063](063-refund-status-webhook-reconciliation.md) | 2026-06-28 | Accepted (amended) | Payments | Stripe webhooks decide refund status; a retry looks the refund up before creating one |
| [064](064-dunning-run-creation-derived-from-invoice-state.md) | 2026-07-02 | Deprecated (2026-12-07) | Dunning | A decline starts dunning at once; a background sweep creates any missed run |
| [065](065-threshold-scan-boundary-fire-once-drain.md) | 2026-07-02 | Superseded (2026-11-30) | Billing | The threshold scan skipped ended periods, fired once per cycle and checked every subscription; billing thresholds are removed (2026-11-30) |
| [066](066-threshold-money-semantics.md) | 2026-07-02 | Superseded (2026-11-30) | Billing | Threshold fires prorated a reset's base, and tiers continued across a fire that kept the cycle; billing thresholds are removed (2026-11-30) |
| [067](067-archive-blocks-never-cancels.md) | 2026-07-02 | Accepted (amended) | Subscriptions | Archiving a customer was refused while a subscription still billed; since 2026-12-08 it ends their plan |
| [068](068-checkout-session-dedup.md) | 2026-07-02 | Accepted (amended) | Payments | One open checkout session per invoice; hosted payment and Hardcount charges exclude each other |
| [069](069-trial-cancel-semantics.md) | 2026-07-02 | Deprecated | Subscriptions | Cancelling a trial was free at trial end; trials are removed (2026-11-25) |
| [070](070-price-change-semantics.md) | 2026-07-02 | Accepted (amended); ADR-130 changes decisions 1, 4 and 5 (built in #1386); decision 1 gone with overrides (2026-12-07) | Pricing & usage | Customer price overrides follow the rule across versions; a period keeps its opening price; a meter pricing edit that would reprice usage is refused while a subscription uses the meter |
| [071](071-credit-expiry-retires-the-block.md) | 2026-07-03 | Accepted (amended); ADR-132 removes the void-reversal residual | Credits | An expired credit grant is fully retired in the same transaction as its expiry entry, once no period invoice still owed can draw on it |
| [072](072-transport-lease-model.md) | 2026-07-03 | Accepted (amended) | Platform & ops | Outbox workers claim rows with a time-limited lease; budgets and lease lengths are derived |
| [073](073-selfhost-boot-and-bootstrap-contract.md) | 2026-07-03 | Accepted (amended) | Platform & ops | One bootstrap path creates a tenant in one transaction; migrations run one at a time |
| [074](074-subscription-billing-timezone-snapshot.md) | 2026-07-04 | Superseded by ADR-077 | Timezones | Each subscription snapshots its billing timezone at creation |
| [075](075-canonical-utc-api-timestamps.md) | 2026-07-04 | Accepted | Timezones | The process runs in UTC, so API timestamps are the same on any host |
| [076](076-enforcing-the-timezone-invariant.md) | 2026-07-04 | Accepted | Timezones | A Go test and typed dashboard helpers make every shown date name its timezone |
| [077](077-org-level-billing-timezone.md) | 2026-07-04 | Accepted | Timezones | One org-level billing timezone; subscriptions have none, and each invoice keeps its issue zone |
| [078](078-prepaid-commits-phase-1.md) | 2026-07-05 | Accepted (amended); ADR-132 removes the void re-grant limitation | Credits | A prepaid commit is a credit grant funded at invoice finalize and retired on void |
| [079](079-provider-cost-tables.md) | 2026-07-05 | Accepted (amended) | Pricing & usage | Stamp each usage event's provider cost at ingest; report usage margin per customer |
| [080](080-paid-commit-cn-relief.md) | 2026-07-06 | Accepted; ADR-132 changes the ratio-integrity line | Credits | Refund unused paid commit credits at the price paid per credit, in one transaction |
| [081](081-minimal-team-invites.md) | 2026-07-06 | Accepted (amended 2026-12-28) | Auth & security | Each person has their own sign-in, added on the server; removal ends sessions; roles are not enforced |
| [082](082-email-recipient-semantics.md) | 2026-07-06 | Accepted (amended) | Platform & ops | Up to 10 extra addresses are CC'd on six email types, never on credential emails |
| [083](083-recipe-adoption-conformance-gate.md) | 2026-07-07 | Superseded by ADR-085 | Pricing & usage | A recipe reuses an existing plan or meter only if its money settings match |
| [085](085-recipe-idempotent-apply.md) | 2026-07-08 | Accepted (amended); ADR-130 removes rule adoption (built in #1386) and step 4 (built in #1389) | Pricing & usage | Making a plan from a price list only adds: each call makes one new plan; a taken code is refused (since 2026-12-23) |
| [086](086-simulated-data-lifecycle.md) | 2026-07-09 | Accepted (amended) | Test clocks & simulated time | Money sweeps skip simulated invoices; deleting a clock deletes its data except the audit log |
| [087](087-collect-after-finalize-pipeline.md) | 2026-07-11 | Superseded by ADR-116 | Payments | One method collects payment after every engine finalize; each site keeps its own checks |
| [088](088-credit-balance-applies-to-all-invoices.md) | 2026-07-11 | Accepted (amended) | Credits | The credit balance applies when an invoice is collected, and again on each later attempt; since 2026-12-09 it pays usage invoices only |
| [089](089-retire-audit-fail-closed-response-swap.md) | 2026-07-13 | Accepted | Audit | A failed audit write never changes the API response; it is logged and counted |
| [090](090-audit-in-tx-emission.md) | 2026-07-13 | Accepted | Audit | Audit rows should commit in the business transaction; most writers still write after commit |
| [091](091-org-timezone-change-seam-absorb.md) | 2026-07-14 | Accepted (amended) | Timezones | Changing the org timezone never bills a full fee for the short period it creates |
| [092](092-split-billing-timezone-from-display.md) | 2026-07-14 | Proposed | Timezones | Split the billing timezone from the display timezone; deferred until a partner needs it |
| [093](093-csrf-origin-verification.md) | 2026-07-16 | Accepted | Auth & security | State-changing cookie requests must come from the same site, checked by origin headers |
| [094](094-login-brute-force-throttle.md) | 2026-07-17 | Accepted (amended) | Auth & security | No login lockout. Repeated wrong passwords wait 1 to 15 minutes, per address and email and per email. A browser that signed in before is not slowed by other people's guesses (shipped 2026-10-18) |
| [095](095-login-security-roadmap-and-mfa.md) | 2026-07-17 | Accepted (amended) | Auth & security | TOTP MFA is designed, not built, and waits for a user or security-review ask; the offline breached-password check and the always-Secure production cookie shipped 2026-10-18; since 2026-12-27 one in-memory limit, 200 requests a minute per address, covers sign-in, first setup and the public pages |
| [096](096-unpriced-meter-plan-attach-guard.md) | 2026-07-18 | Accepted (amended); ADR-130 removes the attach and meter-in-use guards (built in #1386) | Pricing & usage | Plans attach only priced meters; a billing meter's last price cannot be removed |
| [097](097-mid-period-scheduled-cancel-fires-as-immediate-cancel.md) | 2026-07-18 | Deprecated | Subscriptions | A scheduled cancel that fell mid-period fired as an immediate cancel at that time; a cancel on a chosen date is removed (2026-11-25) |
| [098](098-postmark-delivery-webhook-ingestion.md) | 2026-07-19 | Deprecated (2026-12-07) | Integrations | Ingest Postmark delivery, bounce and spam-complaint webhooks; ignore opens and clicks |
| [099](099-simulated-time-disclosure-policy.md) | 2026-07-21 | Accepted (amended) | Test clocks & simulated time | Say "Simulated" once per scope: one page banner, or one chip per list row |
| [100](100-currency-coherence-guard-ring.md) | 2026-07-26 | Accepted (amended); ADR-130 removes G1, G2, G2b and G4 (built in #1386) | Pricing & usage | Reject mismatched currencies at every write; the engine never converts |
| [101](101-billing-intervals.md) | 2026-07-27 | Accepted | Subscriptions | Store each item's billable date ranges on change; billing intersects them with the period |
| [102](102-invoice-charge-attempts.md) | 2026-07-28 | Accepted (partly superseded, amended) | Payments | Record each charge attempt as a row, updated by PaymentIntent id as Stripe reports |
| [103](103-single-payment-source.md) | 2026-07-28 | Accepted | Payments | The invoice timeline shows payments only from charge-attempt rows, not from the webhook table |
| [104](104-one-activity-lane-entity-calendar.md) | 2026-07-29 | Accepted (amended) | Test clocks & simulated time | One invoice timeline ordered by the entity's own clock; the real time shows beneath |
| [105](105-charge-idempotency-key-seed.md) | 2026-07-30 | Accepted (amended) | Payments | Seed the Stripe idempotency key from a per-invoice attempt counter, not `updated_at` |
| [106](106-charge-intent-ledger.md) | 2026-07-30 | Superseded by 127 | Payments | Record each charge before calling Stripe, so an unnamed charge can be replayed safely |
| [107](107-unknown-is-terminal-until-a-human.md) | 2026-07-31 | Accepted (amended) | Payments | An unclear charge parks the invoice; Stripe's list of the customer's payments resolves it within a day |
| [108](108-parked-invoices-search-and-adopt.md) | 2026-08-02 | Superseded by 127 | Payments | Resolve unknown charges by searching Stripe, and act only on a payment actually found |
| [109](109-issued-document-snapshot.md) | 2026-08-05 | Accepted (amended) | Invoices | Issued documents print bill-to and supplier details from a copy taken at issue |
| [110](110-written-off-invoices-close-self-service-payment.md) | 2026-08-05 | Accepted (partly superseded) | Invoices | Customers cannot pay a written-off invoice online; its public pages point to support |
| [111](111-a-write-off-has-no-tax-leg.md) | 2026-08-05 | Accepted | Tax | Writing off an invoice does not reverse its tax; voids and credit notes still do |
| [112](112-dunning-exhaustion-settles-two-questions.md) | 2026-08-05 | Deprecated (2026-12-07) | Dunning | When dunning ends, decide the subscription's outcome and the invoice's outcome separately |
| [113](113-nothing-charges-a-written-off-invoice.md) | 2026-08-06 | Accepted | Invoices | Nothing charges a written-off invoice; only a recorded payment or a found charge settles it |
| [114](114-leader-leases-tick-scoped-fencing.md) | 2026-08-30 | Accepted (partly superseded) | Platform & ops | Leader election is one database row per job, with a fencing token on every claim |
| [115](115-one-closer-for-the-billing-period.md) | 2026-08-30 | Accepted (amended) | Billing | Every period write locks the subscription and rechecks its period snapshot first |
| [116](116-collection-intent-at-finalize-one-collector.md) | 2026-10-08 | Accepted (amended) | Payments | Finalize queues the invoice in the same write; one collector charges every queued invoice |
| [117](117-one-payment-intent-per-invoice-deferred.md) | 2026-10-11 | Proposed | Payments | One PaymentIntent per invoice considered and deferred; Hardcount keeps one per charge attempt |
| [118](118-cancel-and-swap-relief-in-the-change-transaction.md) | 2026-10-12 | Deprecated (2026-11-29) | Credits | Credit for unused time on cancel or plan swap is written in the same transaction |
| [119](119-billing-failure-record-keyed-to-the-due-instant.md) | 2026-10-12 | Accepted (amended) | Billing | Billing failures are saved on the subscription; every run tries again |
| [120](120-invoice-grace-period-for-late-usage.md) | 2026-10-14 | Accepted (amended); ADR-130 changed the after_close rule and counter (built in PR-2 and PR-6) | Billing | Invoices are built after a grace period (default 1h); later usage is not billed automatically |
| [121](121-customer-usage-cards-open-on-the-billing-period.md) | 2026-10-16 | Accepted | Pricing & usage | The customer page's Activity and Margin cards open on the current billing period |
| [122](122-hold-and-release-usage-for-unknown-customers.md) | 2026-10-17 | Withdrawn 2026-12-23 | Pricing & usage | LiteLLM usage for an unknown customer or meter was held until an operator released it; it is now refused |
| [123](123-new-accounts-start-with-a-default-dunning-policy.md) | 2026-10-17 | Deprecated (2026-12-07) | Dunning | New accounts start with a default dunning policy that retries three times and changes nothing |
| [124](124-plain-golang-migrate-each-file-sets-its-lock-limit.md) | 2026-10-17 | Superseded by ADR-125 | Platform & ops | Run migrations with plain golang-migrate and a 5-second lock limit per file; never built |
| [125](125-goose-migrations-from-one-v081-baseline.md) | 2026-10-18 | Accepted (amended 2026-10-22, 2026-10-28) | Platform & ops | From v0.9.0, run migrations with goose from one baseline; v0.9.0 installs fresh only |
| [126](126-a-card-refused-for-good-is-not-retried.md) | 2026-10-18 | Accepted (amended 2026-12-07) | Payments | After a hard decline, Collect payment refuses that card for that invoice; another default card is charged |
| [127](127-a-lost-charge-result-is-resolved-by-asking-stripe.md) | 2026-10-19 | Accepted (amended) | Payments | A charge holds its invoice for five minutes; a hold that has ended is free, because a charge confirms only a payment it put on the invoice while its hold was live (ADR-137) |
| [128](128-activity-line-standard.md) | 2026-10-19 | Accepted (amended) | Test clocks & simulated time | Every activity line has one wording, names who acted and follows one clock rule; the backend builds the words |
| [129](129-credit-carries-its-own-currency.md) | 2026-10-23 | Accepted | Credits | Each credit ledger row stores its currency; credit pays only invoices in it, never converted; a manual invoice uses the customer's currency |
| [130](130-usage-prices-belong-to-the-plan.md) | 2026-10-23 | Accepted; amended 2026-12-01: a meter sums its events; amended 2026-12-06: no base fee; amended 2026-12-07: no customer price overrides, then no graduated or package prices (lock order, one rater, price shapes, plan prices, catalog-only recipes and ingest's unbilled statuses shipped; PR-7 cut, PR-8 not built yet) | Pricing & usage | Usage prices are rows on the plan; the most specific price wins; an edit on a used plan applies from each subscriber's next period |
| [131](131-webhook-events-carry-their-resource.md) | 2026-10-24 | Accepted (amended) | Integrations | A webhook event's data is the resource it is about, as the API returns it, plus the few facts the resource lacks; one resource per family |
| [132](132-returned-credit-goes-back-to-its-grants.md) | 2026-10-30 | Accepted (amended 2026-12-14, 2026-12-15, 2026-12-16, 2026-12-29) | Credits | Credit a void hands back goes back to the grants it was drawn from, with their expiry and kind; past expiry, it expires at once |
| [133](133-api-key-types-secret-and-ingest.md) | 2026-10-30 | Accepted (amended 2026-11-30, 2026-12-01) | Platform & ops | API keys are secret or ingest (usage only); platform keys and /v1/tenants are removed |
| [134](134-refunds-made-in-stripe-are-recorded.md) | 2026-10-30 | Accepted (amended 2026-12-07, 2026-12-17, 2026-12-22) | Payments | A refund made in Stripe outside Hardcount is recorded as an issued credit note when it plainly fits the invoice, and flagged otherwise; `payment.refunded_in_stripe` |
| [135](135-restore-refuses-to-serve-until-caught-up.md) | 2026-11-09 | Accepted | Platform & ops | A restored database is marked, and serve refuses to start until `hardcount restore catch-up` has applied Stripe's events since the backup; a payment whose invoice was lost is listed for the operator |
| [136](136-deadlock-loser-answers-409-at-its-handler.md) | 2026-11-09 | Accepted (amended 2026-11-10, 2026-11-29, 2026-11-30, 2026-12-07) | Platform & ops | A request that loses a database deadlock, or whose lock wait Postgres ended, answers `409` `concurrent_change` on twelve routes, so the same idempotency key runs again; Hardcount does not retry it itself |
| [137](137-charge-stamps-invoice-before-confirming.md) | 2026-11-10 | Accepted (amended) | Payments | A charge creates its PaymentIntent unconfirmed, puts it on the invoice as an unknown outcome in one compare-and-set, then confirms; an unclear answer always names the payment, so nothing is parked, nothing waits 24 hours, and a hold that has ended is free |
| [139](139-cancel-prices-before-its-transaction.md) | 2026-11-10 | Accepted (amended) | Billing | A cancel prices its final invoice before its transaction, proves the plan on it (period compare-and-set, items, billing intervals) and plans again once when it moved; the tax call holds no lock or connection |
| [140](140-test-clock-catchup-is-a-leader-role.md) | 2026-11-11 | Accepted | Test clocks & simulated time | The test-clock catch-up is a leader-leased role (`testclock_catchup`): Advance only marks the clock, one replica runs every advancing clock on a 2s tick, and its writes to the clock row prove the lease, so a deploy no longer strands or doubles an advance |
| [141](141-api-key-storage-and-rotation.md) | 2026-11-14 | Accepted | Auth & security | An API key is a shape the database states, stored as its hash and changed in one transaction with its audit row |
| [142](142-the-server-decides-the-gate.md) | 2026-12-01 | Accepted (amended) | Credits | A gateway asks `GET /v1/gate` whether to serve a customer; the rule is the server's, each customer has a switch, and a held figure is given while one read per ask shows that nothing it depends on changed |
| [143](143-a-credit-notes-tax-goes-to-stripe-line-by-line.md) | 2026-12-10 | Accepted | Tax | A credit note's reversal names each line Stripe Tax recorded for the invoice, with the note's share; invoices without stored lines stay flat |

> ℹ️ **ADR-084 was never used.** No file has ever carried that number (verified
> across every ref). It is a skipped number, not a lost decision.
>
> ⚠️ **This index sat frozen at 082 for a month** while ADRs 083–112 shipped —
> 28 decisions, including the whole written-off-invoice arc (110/111/112),
> were undiscoverable here. Backfilled 2026-08-05; dates for the 20 whose
> `**Status:**` line carried no date come from each file's first commit.
> Nothing enforces this table, so it rots silently: add the row in the same PR
> as the ADR.

> ℹ️ **ADR-058 was renumbered from a duplicate ADR-050** (2026-06-21). Two
> concurrent sessions had each taken `050` — the same hazard the migration-numbering
> rule guards against (pick the next number from origin/main, not a local branch).
> The earlier-dated 050 (`unpaid-source-proration`, 2026-06-08) kept the number;
> the later (`date-math`, 2026-06-09) became **058** and all its references were
> updated. The out-of-date-order number is expected for a renumber.

## Open follow-ups (deferred)

Work an ADR deliberately scoped out, as **thin pointers** — the authoritative
rationale and revisit trigger live in each ADR's *Consequences/Deferred* section;
this table only makes the open items discoverable in one place. Remove a row when
its follow-up ships. (None of the first two is a regression; each is guarded today and
gated on a named trigger — see `feedback_pre_launch_scoping`. The two ADR-128 rows
are records it left out.)

| Follow-up | ADR | Code site | Revisit trigger |
|---|---|---|---|
| **`amount_paid` edge — Part C: record from captured** — `MarkPaid` records `amount_paid = amount_due` at settle. Under Hardcount's PaymentIntent-only **full-capture** model this equals the captured amount, so it is **not reachable today** (Hardcount exposes no partial/manual-capture flow). If partial capture is ever added, record from the PI's `amount_received` (the processor's captured amount) instead. | [059](059-guard-invoice-mutations-while-payment-in-flight.md) §Consequences | `internal/invoice/postgres.go` · `MarkPaid` | partial-capture support |
| **Per-customer balance_low threshold** — `credit.balance_low` fires only on the single tenant-level threshold; consumers cannot implement per-customer low alerts from it (falsified 2026-07-06 — the design doc's consumer-side mitigation was impossible). Workaround: smallest-customer tenant threshold + always-per-customer `balance_depleted` + polling `GET /v1/credits/grants/{id}`. Since ADR-129 the one threshold applies in each currency's own units; since 2026-12-10 it is checked against the live figure. | [078](078-prepaid-commits-phase-1.md) §D8 (amended), [129](129-credit-carries-its-own-currency.md) | `internal/gate/warning.go` · `Warner.check` | first DP with heterogeneous commit sizes asking for per-customer low alerts, or a tenant asking for a threshold per currency |
| **A customer-level activity timeline** — customer events (profile, cards, setup links, credit grants) show only in the audit log. | [128](128-activity-line-standard.md) §Consequences | — | an operator asks "what happened to this customer" and the audit log filter is not enough |
| **A record of past billing-run failures** — the page banner shows a subscription's current failure, but a past one leaves no record but the server's log. | [128](128-activity-line-standard.md) §Consequences | `internal/subscription/postgres.go` · `RecordBillingFailure` | an operator needs the history of the failures, not just the current state |
| **Lock-order fixes for the deadlocks that now answer `409`** — a cancel against a payment, a test-clock teardown against a period close, a held-usage release against LiteLLM ingest. Each loser runs again today, except collect's card branch, which keeps the stored `500` on purpose. | [136](136-deadlock-loser-answers-409-at-its-handler.md) §Risks | `internal/api/respond/deadlock.go` · `ConcurrentChangeAsConflict` | the WARN line "request lost a database deadlock" names the same pair again |
| **Collect on the dashboard for an invoice with nothing due** — after collect's `409`, the invoice page shows the invoice open with $0 due and no Collect button. The API resend settles it, and so does the auto-charge sweep while no charge has failed on the invoice. | [136](136-deadlock-loser-answers-409-at-its-handler.md) §Risks | `web-v2/src/lib/invoiceTerminal.ts` · `invoiceShowsCollect` | an operator reports an unpaid invoice at $0 that the dashboard cannot settle |

### Resolved follow-ups

- Stale-deferred-draft alarm: no longer needed since 2026-11-29. Hardcount writes no clawback, so no draft waits to issue by itself. See [059](059-guard-invoice-mutations-while-payment-in-flight.md).
- Clawback post-flip partial-issue window: resolved by ADR-061 (#313). See [057](057-atomic-recoverable-downgrade-clawback.md) and [061](061-credit-note-issue-atomicity.md).
- Cross-interval swap refund lost or double-credited on crash-retry: resolved 2026-07-05 (#381). See [056](056-atomic-cross-interval-plan-swap.md).
- `SettleFailed` event, email and dunning in-tx, plus dunning recovery: resolved. See [064](064-dunning-run-creation-derived-from-invoice-state.md).
- Commit credit-note retire leg: resolved 2026-07-06. See [080](080-paid-commit-cn-relief.md).
- `DispatchTx` seam, atomic lifecycle-event emission: resolved 2026-11-09 (P1-01). Every webhook event is queued in the transaction of its change, and the post-commit path (`domain.EventDispatcher`, `webhook.OutboxDispatcher`) is deleted. See [040](040-outbox-always-on.md).

## Writing a new ADR

```
cp TEMPLATE.md NNN-short-slug.md
```

Pick NNN as the next free number. Nothing checks it, so list `docs/adr/`
on `origin/main` and on every branch first.
