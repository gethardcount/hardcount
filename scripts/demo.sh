#!/usr/bin/env bash
# Hardcount demo: a customer buys prepaid credit, uses AI tokens through a
# gateway, and the month's invoice is paid from the credit, end to end.
#
#   ready-made token prices → a demo customer → what the AI provider charges
#   you → prepaid credit sold → token usage sent the way a LiteLLM proxy
#   sends it → the credit left, as a gateway reads it → the invoice so far →
#   your margin on that customer → the invoice issued now, paid from credit,
#   and its PDF.
#
# What each step does, and what to open in the dashboard: docs/quick-start.md
#
# Usage:
#   Started Hardcount with the quick start (deploy/compose/quickstart.sh)?
#     ./quickstart.sh demo          # in deploy/compose; it passes the key for you
#   Working on Hardcount itself?
#     make bootstrap                # prints the test secret key this script needs
#     make dev                      # API on :8080 (separate terminal)
#     ./scripts/demo.sh <hc_secret_test_...>
#
# Every call is checked — the script fails loudly at the first API
# mismatch instead of printing a success banner over broken output.

set -euo pipefail

API_KEY="${1:-}"
BASE="${HARDCOUNT_BASE:-http://localhost:8080}"

if [ -z "$API_KEY" ]; then
  echo "Usage: ./scripts/demo.sh <hc_secret_test_...>"
  echo ""
  echo "This needs a test secret key (it starts with hc_secret_test_)."
  echo "  Started Hardcount with the quick start? Run './quickstart.sh demo' in"
  echo "  deploy/compose instead. It finds the key for you."
  echo "  Working on Hardcount itself? 'make bootstrap' prints the key."
  exit 1
fi

command -v jq >/dev/null || { echo "demo.sh needs jq (brew install jq / apt install jq)"; exit 1; }

green() { printf "\033[32m%s\033[0m\n" "$1"; }
blue()  { printf "\033[34m%s\033[0m\n" "$1"; }
step()  { echo ""; blue "━━━ $1 ━━━"; }
# Cents to dollars with two decimals ("$1.20", not jq's "$1.2").
# usd_cents does the same for provider cost, a decimal string of cents: it
# rounds half up to the cent first ("275.75" is "$2.76").
# pct1 turns basis points into a percent with one decimal (6707 is "67.1%").
USD='def usd: (if . < 0 then "-" else "" end) + "$" + ((fabs / 100 | floor) | tostring) + "." + ((fabs % 100) | tostring | if length < 2 then "0" + . else . end); def usd_cents: tonumber | (if . < 0 then -1 else 1 end) * ((fabs + 0.5) | floor) | usd; def pct1: (if . < 0 then "-" else "" end) + ((fabs + 5) / 10 | floor | ((. / 10 | floor | tostring) + "." + (. % 10 | tostring))) + "%"; '


# req METHOD PATH [JSON_BODY] — curl with auth, fail-fast on non-2xx,
# echo the response body. REQ_KEY, when set, is the key to send instead of
# the demo's own.
req() {
  local method="$1" path="$2" body="${3:-}"
  local args=(-sS -X "$method" "$BASE$path" -H "Authorization: Bearer ${REQ_KEY:-$API_KEY}" -H "Content-Type: application/json" -w '\n%{http_code}')
  [ -n "$body" ] && args+=(-d "$body")
  local out status
  out=$(curl "${args[@]}")
  status=$(echo "$out" | tail -1)
  out=$(echo "$out" | sed '$d')
  if [ "${status:0:1}" != "2" ]; then
    echo "" >&2
    echo "✗ $method $path → HTTP $status" >&2
    echo "$out" | jq . >&2 2>/dev/null || echo "$out" >&2
    exit 1
  fi
  echo "$out"
}

step "1. Check that Hardcount is running"
curl -sf "$BASE/health" >/dev/null || {
  echo "✗ Hardcount is not reachable at $BASE."
  echo "  Started Hardcount with the quick start? Run ./quickstart.sh in deploy/compose,"
  echo "  then ./quickstart.sh demo."
  echo "  Working on Hardcount itself? Run 'make dev' first."
  exit 1
}
green "✓ Hardcount is up at ${HARDCOUNT_PUBLIC_URL:-$BASE}"

step "2. Load ready-made prices for Claude tokens (one call)"
# One recipe = the tokens meter + a per-{model, token_type} price matrix
# (input / output / cache_read, sub-cent decimal rates) + a monthly plan.
# Rerun-friendly: apply is idempotent (ADR-085) — a re-run returns the
# already-installed instance with 2xx, never a 409.
INST_RAW=$(curl -sS -X POST "$BASE/v1/recipes/anthropic_style/instantiate" \
  -H "Authorization: Bearer $API_KEY" -H "Content-Type: application/json" -d '{}' -w '\n%{http_code}')
INST_STATUS=$(echo "$INST_RAW" | tail -1)
INST=$(echo "$INST_RAW" | sed '$d')
if [ "${INST_STATUS:0:1}" = "2" ]; then
  PLAN_ID=$(echo "$INST" | jq -r '.created_objects.plan_ids[0]')
else
  echo "✗ recipe instantiate → HTTP $INST_STATUS"; echo "$INST" | jq . 2>/dev/null || echo "$INST"; exit 1
fi
[ -n "$PLAN_ID" ] && [ "$PLAN_ID" != "null" ] || { echo "✗ no plan found for the recipe"; exit 1; }
green "✓ Prices loaded: a tokens meter, a price for each model and token type, and plan $PLAN_ID"

step "3. Create a demo customer"
NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)
# RUN makes this run's ids unique: customer external_id, subscription code
# and LiteLLM call ids are unique per tenant, and a rerun must not collide.
# Full UTC date and time plus a random suffix: a time of day alone repeats
# the next day, and the PID alone repeats in a fresh container.
RUN="$(date -u +%Y%m%d%H%M%S)-$RANDOM"
CUST=$(req POST "/v1/customers" "{
  \"external_id\": \"acme_$RUN\",
  \"display_name\": \"ACME Corp\",
  \"email\": \"billing@acme.com\"
}")
CUST_ID=$(echo "$CUST" | jq -r '.id')
[ "$CUST_ID" != "null" ] || { echo "✗ customer create failed"; echo "$CUST" | jq .; exit 1; }
green "✓ Customer ACME Corp ($CUST_ID)"

step "4. Put ACME Corp on the plan"
SUB=$(req POST "/v1/subscriptions" "{
  \"code\": \"acme-tokens-$RUN\",
  \"display_name\": \"ACME — usage\",
  \"customer_id\": \"$CUST_ID\",
  \"items\": [{\"plan_id\": \"$PLAN_ID\"}],
  \"billing_time\": \"anniversary\"
}")
SUB_ID=$(echo "$SUB" | jq -r '.id')
[ "$SUB_ID" != "null" ] || { echo "✗ subscription create failed"; echo "$SUB" | jq .; exit 1; }
green "✓ Subscription $SUB_ID, status $(echo "$SUB" | jq -r '.status')"

step "5. Save what the AI provider charges you per token"
# Made-up costs, below the list prices the recipe bills at. Haiku's sit
# closer to its price than Sonnet's, so the two models earn different margins.
for rate in \
  '{"provider": "anthropic", "model": "claude-sonnet-4.5", "token_type": "input",      "unit_cost_cents": "0.00012"}' \
  '{"provider": "anthropic", "model": "claude-sonnet-4.5", "token_type": "output",     "unit_cost_cents": "0.00045"}' \
  '{"provider": "anthropic", "model": "claude-sonnet-4.5", "token_type": "cache_read", "unit_cost_cents": "0.000005"}' \
  '{"provider": "anthropic", "model": "claude-haiku-4.5",  "token_type": "input",      "unit_cost_cents": "0.00008"}' \
  '{"provider": "anthropic", "model": "claude-haiku-4.5",  "token_type": "output",     "unit_cost_cents": "0.0004"}' ; do
  req PUT "/v1/provider-costs" "$rate" >/dev/null
done
green "✓ Saved 5 costs for two models. Hardcount now records your cost on each new usage event."

step "6. Sell ACME Corp \$50.00 of prepaid credit"
# A top-up is an invoice with one line that carries the credit it grants.
# The demo has no card, so it records the payment as received, the way a bank
# transfer is recorded. The payment issues the invoice and adds the credit.
TOPUP=$(req POST "/v1/invoices" "{
  \"customer_id\": \"$CUST_ID\",
  \"line_items\": [{\"description\": \"Prepaid credit\", \"line_type\": \"add_on\", \"quantity\": 1,
    \"unit_amount_cents\": 5000, \"commit_granted_cents\": 5000}]
}")
PAID=$(req POST "/v1/invoices/$(echo "$TOPUP" | jq -r '.id')/record-payment" '{"note": "Demo: paid by bank transfer"}')
echo "$PAID" | jq -e '.status == "paid" and .amount_paid_cents == 5000' >/dev/null \
  || { echo "✗ the top-up is not paid: $(echo "$PAID" | jq -c '{status, amount_paid_cents}')"; exit 1; }
BALANCE=$(req GET "/v1/credits/balance/$CUST_ID")
BALANCE_BEFORE=$(echo "$BALANCE" | jq '[.data[] | select(.currency == "USD") | .balance_cents] | add // 0')
[ "$BALANCE_BEFORE" -eq 5000 ] || { echo "✗ ACME Corp's credit is $BALANCE_BEFORE cents, expected 5000"; exit 1; }
green "✓ The top-up is now paid invoice $(echo "$PAID" | jq -r '.invoice_number'), and ACME Corp has \$50.00 of credit"

step "7. Send token usage, the way a LiteLLM proxy sends it"
# One LiteLLM StandardLoggingPayload = one API call by ACME's end user.
# Hardcount splits it into input / cache_read / output token events with
# {model, token_type} dimensions and dedupes replays by call id.
# Five calls to Claude Sonnet 4.5, with part of each prompt read from the cache:
for i in 1 2 3 4 5; do
  req POST "/v1/integrations/litellm/spend" "{
    \"id\": \"chatcmpl-$RUN-sonnet-$i\",
    \"call_type\": \"completion\",
    \"model\": \"claude-sonnet-4-5-20250929\",
    \"custom_llm_provider\": \"anthropic\",
    \"user\": \"acme_$RUN\",
    \"usage\": {
      \"prompt_tokens\": 120000,
      \"completion_tokens\": 35000,
      \"cache_read_input_tokens\": 40000
    }
  }" >/dev/null
done
# and five calls to Claude Haiku 4.5, with no cache reads.
for i in 1 2 3 4 5; do
  req POST "/v1/integrations/litellm/spend" "{
    \"id\": \"chatcmpl-$RUN-haiku-$i\",
    \"call_type\": \"completion\",
    \"model\": \"claude-haiku-4-5-20251001\",
    \"custom_llm_provider\": \"anthropic\",
    \"user\": \"acme_$RUN\",
    \"usage\": {
      \"prompt_tokens\": 120000,
      \"completion_tokens\": 50000
    }
  }" >/dev/null
done
EVENTS=$(req GET "/v1/usage-events?customer_id=$CUST_ID&limit=100" | jq '.data | length')
[ "$EVENTS" -ge 25 ] || { echo "✗ expected ≥25 token events (5 Sonnet calls × 3 + 5 Haiku calls × 2), got $EVENTS"; exit 1; }
green "✓ 10 AI calls became $EVENTS usage events, one for each token type in each call"

step "8. What ACME Corp has left: the number your gateway reads"
# A gateway reads this on an interval with a usage-only key, which can send
# usage and read this, and nothing else. The demo makes one, keeps it only in
# a variable (it is never printed), reads with it, then revokes it.
GW=$(req POST "/v1/api-keys" "{\"name\": \"Demo gateway $RUN\", \"key_type\": \"ingest\"}")
LIVE=$(REQ_KEY="$(echo "$GW" | jq -r '.raw_key')" req GET "/v1/credits/balance/$CUST_ID/live")
req DELETE "/v1/api-keys/$(echo "$GW" | jq -r '.key.id')" >/dev/null
echo "$LIVE" | jq -r "$USD"'.balances[] | select(.currency == "USD") | "  balance             \(.balance_cents | usd)\n  usage not invoiced  \(.unbilled_usage_cents | usd)\n  left                \(.estimated_remaining_cents | usd)"'
UNBILLED=$(echo "$LIVE" | jq '[.balances[] | select(.currency == "USD") | .unbilled_usage_cents] | add // 0')
echo "$LIVE" | jq -e --argjson b "$BALANCE_BEFORE" '[.balances[] | select(.currency == "USD")] | length == 1 and .[0].balance_cents == $b and .[0].unbilled_usage_cents > 0 and .[0].estimated_remaining_cents == $b - .[0].unbilled_usage_cents' >/dev/null \
  || { echo "✗ the credit left does not add up: $(echo "$LIVE" | jq -c '.balances')"; exit 1; }
green "✓ Checked: left = balance − usage not invoiced. The credit runs down as usage arrives."

step "9. ACME Corp's invoice so far"
# The preview prices the month's usage so far, as the invoice will be at the
# month's end. It creates nothing.
PREVIEW=$(req POST "/v1/invoices/create_preview" "{\"customer_id\": \"$CUST_ID\"}")
echo "$PREVIEW" | jq -r "$USD"'.lines[] | select(.amount_cents != 0) | "    \(.description)  → \(.amount_cents | usd)"' | head -8
echo "$PREVIEW" | jq -e '[.lines[] | select(.line_type == "usage")] | length >= 5' >/dev/null \
  || { echo "✗ expected at least 5 usage lines (3 for Sonnet, 2 for Haiku), got $(echo "$PREVIEW" | jq -c '[.lines[] | .line_type]')"; exit 1; }
PREVIEW_CENTS=$(echo "$PREVIEW" | jq '[.lines[].amount_cents] | add')
echo "$PREVIEW" | jq -e --argjson s "$PREVIEW_CENTS" '.totals[0].amount_cents == $s and $s > 0' >/dev/null \
  || { echo "✗ preview total $(echo "$PREVIEW" | jq -c '.totals') does not equal the sum of its lines $PREVIEW_CENTS"; exit 1; }
[ "$PREVIEW_CENTS" -eq "$UNBILLED" ] || { echo "✗ the invoice so far is $PREVIEW_CENTS cents, but the usage not invoiced is $UNBILLED"; exit 1; }
green "✓ So far this month: $(echo "$PREVIEW_CENTS" | jq -r "$USD"'usd'), one line per model and token type"

step "10. Your margin: what the usage earns you against what the provider charged you (only you see this)"
MARGIN=$(req GET "/v1/customers/$CUST_ID/margin?from=$NOW")
echo "$MARGIN" | jq -r "$USD"'"  billed  \(.revenue_cents | usd)\n  cost    \(.cost_cents | usd_cents)\n  margin  \((.margin_bps // 0) | pct1)"'
# Per model: billed, cost, and the margin on that model. The server works
# each model's margin out with the same formula as the total.
echo "$MARGIN" | jq -r "$USD"'.by_model | sort_by(.model) | .[] | "    \(.model): cost \(.cost_cents | usd_cents)" + (if .attributed then "  billed \((.revenue_cents // 0) | usd)" else "" end) + (if .margin_bps != null then "  margin \(.margin_bps | pct1)" else "" end)'
# The cost follows from this script's own inputs (the token counts in step 6
# and the rates in step 5), and the billed amount must match the preview.
echo "$MARGIN" | jq -e '.cost_cents == "275.75"' >/dev/null \
  || { echo "✗ provider cost is $(echo "$MARGIN" | jq '.cost_cents') cents, expected 275.75"; exit 1; }
echo "$MARGIN" | jq -e '([.by_model[] | {(.model): .cost_cents}] | add) == {"claude-sonnet-4.5": "127.75", "claude-haiku-4.5": "148"}' >/dev/null \
  || { echo "✗ cost by model is $(echo "$MARGIN" | jq -c '[.by_model[] | {(.model): .cost_cents}] | add'), expected Sonnet 127.75 and Haiku 148 cents"; exit 1; }
echo "$MARGIN" | jq -e '[.by_model[] | select(.margin_bps == null)] | length == 0' >/dev/null \
  || { echo "✗ a model has no margin: $(echo "$MARGIN" | jq -c '[.by_model[] | {model, margin_bps}]')"; exit 1; }
echo "$MARGIN" | jq -e --argjson s "$PREVIEW_CENTS" '.revenue_cents == $s' >/dev/null \
  || { echo "✗ margin says billed $(echo "$MARGIN" | jq '.revenue_cents') cents but the invoice so far is $PREVIEW_CENTS"; exit 1; }
green "✓ Checked: the cost matches your rates and usage, and the billed amount matches the invoice so far"

step "11. Issue the invoice now, paid from ACME Corp's credit"
# A subscription's invoice is issued when its month ends. ACME Corp is a
# test customer, so the demo cancels its subscription instead: that ends it
# now and issues its final invoice, for the usage so far. Credit pays an
# invoice before any card is charged.
req POST "/v1/subscriptions/$SUB_ID/cancel" >/dev/null
INVOICES=$(req GET "/v1/invoices?customer_id=$CUST_ID")
INV_ID=$(echo "$INVOICES" | jq -r --arg sub "$SUB_ID" '[.data[] | select(.subscription_id == $sub)][0].id // empty')
[ -n "$INV_ID" ] || { echo "✗ no invoice issued"; echo "$INVOICES" | jq .; exit 1; }
INV=$(req GET "/v1/invoices/$INV_ID")
echo "$INV" | jq -r "$USD"'.invoice | "  \(.invoice_number)  total \(.total_amount_cents | usd) \(.currency)  status \(.status)"'
echo "$INV" | jq -r "$USD"'.line_items[] | "    \(.description)  → \(.amount_cents | usd)"' | head -8
echo "$INV" | jq -r "$USD"'.invoice | "  paid from credit \(.credits_applied_cents | usd)  amount due \(.amount_due_cents | usd)"'
# The numbers are checked, not just printed: a draft invoice, or a subtotal
# that disagrees with its own lines or with the preview, must fail the demo.
echo "$INV" | jq -e '.invoice.status == "finalized" or .invoice.status == "paid"' >/dev/null \
  || { echo "✗ invoice is not finalized (status $(echo "$INV" | jq -r '.invoice.status'))"; exit 1; }
echo "$INV" | jq -e '.invoice.subtotal_cents == ([.line_items[].amount_cents] | add)' >/dev/null \
  || { echo "✗ subtotal $(echo "$INV" | jq '.invoice.subtotal_cents') does not equal the sum of its lines $(echo "$INV" | jq '[.line_items[].amount_cents] | add')"; exit 1; }
echo "$INV" | jq -e --argjson s "$PREVIEW_CENTS" '.invoice.subtotal_cents == $s' >/dev/null \
  || { echo "✗ invoice subtotal $(echo "$INV" | jq '.invoice.subtotal_cents') is not the preview's $PREVIEW_CENTS"; exit 1; }
PDF_BYTES=$(curl -sf "$BASE/v1/invoices/$INV_ID/pdf" -H "Authorization: Bearer $API_KEY" | wc -c | tr -d ' ')
[ "$PDF_BYTES" -gt 5000 ] || { echo "✗ PDF looks empty ($PDF_BYTES bytes)"; exit 1; }
green "✓ The invoice bills what the preview showed, and the PDF renders ($PDF_BYTES bytes)"
BALANCE=$(req GET "/v1/credits/balance/$CUST_ID")
BALANCE_AFTER=$(echo "$BALANCE" | jq '[.data[] | select(.currency == "USD") | .balance_cents] | add // 0')
echo "$INV" | jq -e '.invoice.amount_due_cents == 0 and .invoice.credits_applied_cents == .invoice.total_amount_cents' >/dev/null \
  || { echo "✗ credit did not pay the invoice: $(echo "$INV" | jq -c '.invoice | {total_amount_cents, credits_applied_cents, amount_due_cents}')"; exit 1; }
INV_TOTAL=$(echo "$INV" | jq '.invoice.total_amount_cents')
[ $((BALANCE_BEFORE - INV_TOTAL)) -eq "$BALANCE_AFTER" ] \
  || { echo "✗ ACME Corp's credit went from $BALANCE_BEFORE to $BALANCE_AFTER cents, but the invoice is $INV_TOTAL"; exit 1; }
green "✓ Credit paid the invoice: ACME Corp's credit went from $(echo "$BALANCE_BEFORE" | jq -r "$USD"'usd') to $(echo "$BALANCE_AFTER" | jq -r "$USD"'usd')"

echo ""
blue "━━━ Done: every step above ran and was checked ━━━"
echo ""
echo "  ✓ You sold ACME Corp \$50.00 of prepaid credit, with no card"
echo "  ✓ LiteLLM-shaped calls became usage, priced for each model and token type"
echo "  ✓ What ACME Corp has left, as your gateway reads it with a usage-only key"
echo "  ✓ The invoice issued and paid from credit, and its PDF"
echo "  ✓ Your margin on this customer, by model"
echo ""
DASH="${HARDCOUNT_DASHBOARD_URL:-http://localhost:5173}"
echo "  Open these links to see it in the dashboard (sign in first; it opens"
echo "  in test mode, where the demo ran):"
echo "    Invoice:  $DASH/invoices/$INV_ID"
echo "    Customer: $DASH/customers/$CUST_ID"
echo "  What each step did: docs/quick-start.md"
