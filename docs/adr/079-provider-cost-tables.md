# ADR-079: Provider cost tables + per-customer margin (COGS)

**Status:** Accepted (2026-07-05; amended 2026-10-14, 2026-10-22, 2026-12-08; units amended by [ADR-130](130-usage-prices-belong-to-the-plan.md) §3, #1381: a rate is `unit_cost_cents`, US cents per token, and the API sends costs as `provider_cost_cents` and `cost_cents`, decimal strings of cents. The stored stamp `provider_cost_micros` is unchanged.)
**Context:** `docs/dev/design/cost-tables.md` (locked design — 4-platform
quote-verified sweep + 5-lens adversarial panel; this ADR records the
decisions, the design doc holds the evidence).

## Summary

Hardcount records what the operator pays LLM providers per token and reports usage margin per customer at `GET /v1/customers/{id}/margin`. Each usage event gets its cost stamped once, at ingest, in `provider_cost_micros`, so a later rate edit never changes past events and nothing recomputes history. Since 2026-08-06, LiteLLM usage carries LiteLLM's own cost for that event's tokens when it reports one; otherwise the cost comes from the operator's rate table. Revenue is split by model only where a price names the model, and the rest goes to `unattributed_revenue_cents` rather than a guessed split. Status: active, amended 2026-10-14: cache reads are now taken out of LiteLLM's input cost, so they are not counted twice. Amended 2026-10-22: rates are in USD only. Amended 2026-12-08: LiteLLM's cost is stamped after the provider discount set in LiteLLM, and without LiteLLM's margin.

## Decision

Model what the OPERATOR pays LLM providers as a first-class, separate
ledger, and report per-customer margin in-app:

1. **`provider_cost_rates`** (migration 0137): per-tenant, per-mode rows
   keyed `(provider, model, token_type)` with `cost_per_token
   NUMERIC(20,12)` — decimal, never float (verified rates reach
   1.5e-06/token). **Current-rate semantics**: one row per key, edited in
   place; NO effective_from (no verified peer effective-dates cost rates;
   trigger to add: first pre-staged price-change ask). Explicit RLS
   ENABLE+FORCE + mode-aware policy + set_livemode trigger.
2. **COGS attaches at INGEST** — the universal verified pattern (snapshot
   semantics). `usage_events.provider_cost_micros BIGINT` (micro-dollars,
   ROUND half-up) + `provider_cost_source` ('table' | 'observed' |
   'not_applicable'), stamped by a scalar subquery inside the single-
   funnel `store.Ingest` INSERT — every path (live, batch, backfill,
   LiteLLM) covered by construction, zero extra round trips. Rate edits
   are non-retroactive; NO recompute/backfill tooling.
3. **Resolution key order:** `model_raw` exact → `model` family → NULL
   (the LiteLLM mapper mixes family tokens and raw ids). NULL-safe
   ordering (`IS NOT DISTINCT FROM`).
4. **Rate-table inference ONLY in phase 1.** LiteLLM's observed cost is
   NOT stamped: it is a whole-call figure fanned across up to 3 per-half
   events (stamping it would multi-count COGS 3×) — and the panel found
   it was never persisted anyway (the "metadata column" was doc-code
   drift, now corrected in payload.go). Named fast-follow rule:
   per-half CostBreakdown only; cache_read and ResponseCost-only
   payloads fall to table inference. *[Amended 2026-10-14] LiteLLM's
   `input_cost` includes cache reads, so the input event taking all of it
   while cache_read was costed from the table counted cache reads twice.
   Now the cache_read event takes `cache_read_cost` and the input event
   takes `input_cost − cache_read_cost`; with cache reads and no
   `cache_read_cost`, both fall to the table. See `observedCostMicros`.*
5. **Honest margin, one surface.** `GET /v1/customers/{id}/margin`:
   headline = total rated USAGE revenue vs total stamped cost (labeled a
   unit-economics view — base fees/credits/taxes excluded); per-model
   revenue + margin ONLY where a pricing rule pins `model` in
   dimension_match; everything else in an explicit
   `unattributed_revenue_cents` bucket — never heuristic allocation.
   Operator-auth only; COGS never renders on the customer-facing cost
   dashboard. `unresolved_events` counts costable-but-unmatched events
   only ('not_applicable' rows are excluded so non-token meters can't
   drown the signal); cache-write exclusion disclosed. *[Amended
   2026-10-24, #1378] An event whose cost does not fit BIGINT micros is
   stored and billed with no cost, and counts as unresolved too.*
6. **Sourcing: operator CRUD only** (`/v1/provider-costs` + dashboard
   page). No import in phase 1 (trigger: first >10-model operator; file
   upload only, never live-URL fetch). Deleting a rate never rewrites
   stamped history. *[Amended 2026-10-22] Rates are in USD only. The
   stamp is micro-dollars and LiteLLM reports its cost in dollars, so a
   rate saved in EUR was counted as dollars and the margin was off by the
   exchange rate. `PUT /v1/provider-costs` now answers 422 for any
   currency other than USD. LLM providers bill in USD, so no peer need
   for another currency is known; adding one means converting at stamp
   time.*
7. **Exports:** the operator usage-events CSV carries
   `provider_cost_micros`/`provider_cost_source` (the verified
   warehouse-join fallback).

## Consequences

- Cost is deterministic per event and immune to later rate edits; the
  price of that is honest NULLs for pre-rate history (MANUAL_TEST flow
  orders rates before ingest; UI copy explains).
- Margin % can read near-100% for cheap models — correct: it is usage
  unit economics, not GAAP margin.
- Deferred (triggers named): observed-cost stamping, effective_from,
  import, regex model match + context-size tiers, cost-plus pricing
  (2-2 verified split — not table stakes), per-customer negotiated
  cost rates.

## Amendment 2026-12-08: a discount set in LiteLLM counts, its margin does not (D4)

LiteLLM takes a provider discount (`cost_discount_config`) off the call's
total only. The parts in `cost_breakdown`, which D4 stamps, stay at the
undiscounted price, with `discount_percent` beside them. Records captured
from the 1.83.9 and 1.112.3 proxies show this. So an operator with a 20%
discount saw the full price as cost. From 1.109, when the upstream reports
its own cost, LiteLLM splits its total into the parts after the discount
and the margin, so a margin there was stamped as cost.

- LiteLLM's margin (`cost_margin_config`) is a reseller's fee, not a
  provider cost, so `total_cost / original_cost` is never the factor.
- A record with no discount and no margin is stamped as before, unchecked.
- With a discount or a margin, the parts (input, output, tool and
  additional costs) are checked against the call's totals, within 1e-9
  dollars:
  - They add up to `original_cost`: each part is stamped at its cost times
    (1 − `discount_percent`), before it is rounded.
  - They add up to `total_cost` with no margin: they already carry the
    discount, and are stamped as they are.
  - They add up to `total_cost` with a margin: they hold the margin, and
    the call falls to the table.
  - Anything else: as before with no discount; the table with one. In
    1.112.3 that is a call with failed attempts, a partial stream, or a
    guardrail cost or customer margin on the reported-cost path, which
    LiteLLM adds to `total_cost` and not to `original_cost`.
- A discount below 0 or above 1, or one of these fields that is not a
  number, sends the call to the table. The record is still accepted.
- The table's own fallbacks take no discount: the table holds the
  operator's costs. Stamped events keep their stamps.

See `providerCostFactor` in `internal/integrations/litellm/mapper.go`.
