# Move customers to prepaid credit

A customer who gets an invoice for each month's usage can move to paying up
front, in 5 steps. **At the end,** they hold credit, and their calls stop when it
is used up. Do the steps in this order. Their calls keep working until step 5, so
tell them the date of step 5 in advance.

## Before you start

- Hardcount running, with its address in `HARDCOUNT` and a test secret key
  in `HARDCOUNT_KEY` ([first invoice](../first-invoice.md#before-you-start)).
- A plan, with its ID in `PLAN_ID`.

Your gateway, the software your customers' calls pass
through, must ask Hardcount before each call
([Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md)).
Without that, step 5 stops nobody.

## 1. Settle where the old invoices end

*You invoice them from another system.* Create the customer on a plan, with
the stop off:

```bash
jq -n --arg plan "$PLAN_ID" \
    '{external_id: "globex", display_name: "Globex", plan_id: $plan,
      stop_when_credit_runs_out: false}' \
  | curl -s -X POST "$HARDCOUNT/v1/customers" \
    -H "Authorization: Bearer $HARDCOUNT_KEY" \
    -H "Content-Type: application/json" \
    -d @- | jq -c '{id, plan_id, created_at}'
```

**You see:**
`{"id":"hc_cus_dclm99rmajduk9v81fsg","plan_id":"hc_pln_dcllumjmajds3arkc6ng","created_at":"2026-12-23T06:05:27.888267Z"}`

`created_at` is the exact time, in UTC, when Hardcount starts to bill them.
Bill usage from before it on a last invoice from the old system. Send
Hardcount all usage from that time on, and bill none of it in the old system.
Money for an old system's invoice stays there, so skip step 3.

*Hardcount makes their invoices already.* Check that **Stop when credit runs
out** is off, on their page under **Edit**. Hardcount still makes an invoice
each month, and the credit they buy pays it, along with any usage invoice
still due.

## 2. See what they owe

With the customer's ID in `CUSTOMER_ID`:

```bash
curl -s "$HARDCOUNT/v1/credits/balance/$CUSTOMER_ID/live" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  | jq -c '.balances[] | {past_zero_cents, estimated_remaining_cents}'
```

**You see**, for a customer with November's $50.00 invoice due and $25.00 of
usage so far in December:
`{"past_zero_cents":7500,"estimated_remaining_cents":0}`

`past_zero_cents` is what they owe: unpaid usage invoices, and usage no
invoice has billed yet. `estimated_remaining_cents` is the credit they can
still spend.

## 3. Record money they already sent for a Hardcount invoice

Skip this if
they sent none. Say they paid November's $50.00 by bank transfer. In
Hardcount only credit pays a usage invoice, so the money goes on a top-up:

- [Create the top-up](sell-prepaid-credit.md#1-create-the-top-up) with `commit_granted_cents` 5000,
  the amount of the invoice. `unit_amount_cents` is what they sent, before
  tax: 5000 with no tax, or 4167 with 20% VAT (5000 ÷ 1.20).
- Check that its `amount_due_cents` is what they sent, then
  [record the payment](sell-prepaid-credit.md#record-a-payment-you-received).

The next hourly billing run pays the November invoice from that credit.

## 4. Sell them credit

Sell enough for what they still owe and the usage to come. Run
the call in step 2 again to see what they owe now. Do not also ask them to pay
a usage invoice: the credit pays it. Here $25.00 is still owed, so a top-up
with $100.00 of credit leaves them $75.00 once they
[pay for it](sell-prepaid-credit.md#2-take-the-payment).

## 5. Turn the stop on

Do this once the call in step 2 shows an
`estimated_remaining_cents` above 0. Not earlier: with no credit left, their
calls are refused at once.

```bash
curl -s -X PATCH "$HARDCOUNT/v1/customers/$CUSTOMER_ID" \
  -H "Authorization: Bearer $HARDCOUNT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"stop_when_credit_runs_out": true}' | jq .stop_when_credit_runs_out
```

**You see:** `true`.

**Next:** what they see at zero:
[Stop usage when credit runs out](../stop-usage-when-credit-runs-out.md#what-the-customer-sees-when-their-credit-runs-out).
