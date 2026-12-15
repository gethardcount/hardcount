# A charge's result is unclear

This page is for the operator who sees a card charge whose result Hardcount
does not know yet. Until Hardcount knows, it does not charge that invoice
again, and most cases end on their own within about an hour. Find your case
in the table, then follow its Check, Fix and Verify. Back to the
[runbook index](index.md).

| What you see | Case |
|---|---|
| Invoices show `payment_unconfirmed` for hours, and the invoice has a Stripe PaymentIntent | [Unconfirmed, with a PaymentIntent](#unconfirmed-with-a-paymentintent) |
| `reconciler error` in the logs with `get payment intent`, on every billing run for the same invoice | [Unconfirmed, with a PaymentIntent](#unconfirmed-with-a-paymentintent) |
| An invoice says "Stripe still hasn't confirmed this payment", or its payment is `processing`, for days | [Processing for days](#processing-for-days) |
| **Collect payment**, void or offline payment answers "A charge on this invoice is being confirmed with Stripe" | [A charge hold](#a-charge-hold) |
| Incomplete payments in the Stripe dashboard that Hardcount never confirmed | [How a charge reaches Stripe](#how-a-charge-reaches-stripe) |

## How a charge reaches Stripe

Every charge Hardcount makes without the customer present takes three steps.
That is the automatic charge and **Collect payment**
([ADR-137](../../adr/137-charge-stamps-invoice-before-confirming.md)).

1. Create the Stripe PaymentIntent (PI), unconfirmed. No money moves.
2. Put it on the invoice: the invoice's `payment_status` becomes `unknown`
   on that PI, and the attempt is recorded. This write applies only while
   the charge still holds the invoice, the invoice is still finalized and
   `pending` or `failed`, and its amount due has not changed. The charge
   hold is a 5-minute claim that lets only one charge run on an invoice at
   a time (`auto_charge_claimed_until`).
3. Confirm the PI. Money moves.

Hardcount confirms only a PI that step 2 put on the invoice. So for the
second or so that a charge takes, the invoice shows "Confirming payment"
(`payment_unconfirmed`). Then it is paid, failed or processing.

While the invoice is `unknown`, Hardcount refuses a credit note, a second
charge and **Pay** on the hosted invoice page. A void or an offline payment
is refused while a charge holds the invoice, and allowed once none does,
except on an unpaid top-up, which waits for Stripe's answer.

Where a charge stops decides what it leaves:

- **Before step 2:** nothing was confirmed, so the charge moved no money,
  and the invoice was never `unknown`.
  - An unclear answer to the create (a 5xx, a 409, a timeout or a network
    error), or step 2 not applying because the invoice changed or was paid
    meanwhile, frees the charge hold at once, and the next charge uses a new
    idempotency key.
  - Unreadable Stripe credentials, a 429 or a refused key free the charge
    hold at once, and the next charge sends the same key.
  - A crash, or a database error while freeing the hold, leaves the invoice
    `pending` or `failed` with its charge hold set until its 5 minutes end.
    Then the next charge takes the invoice, asks Stripe nothing first, and
    uses a new idempotency key ([A charge hold](#a-charge-hold)).
- **After step 2, with no definite answer to the confirm:** the invoice
  already says `unknown` on that PI, so nothing more needs saving. That covers
  a crash, a timeout, a 5xx, a 409, a 429, a key Stripe refuses and a
  closed **Collect payment**. The charge hold stays until it ends, at most
  5 minutes after the charge began. Then the reconciler reads the PI by its
  ID and records what Stripe says
  ([Unconfirmed, with a PaymentIntent](#unconfirmed-with-a-paymentintent)).
- **A decline at step 3** is recorded at once, as for any declined charge,
  and the charge hold is freed.

The reconciler is the check that asks Stripe what happened to a payment
Hardcount has no answer for. It runs with every scheduled billing run:
hourly, or every 5 minutes when `APP_ENV` is `local` or unset.

A PI that a charge created and never put on an invoice can stay in the
Stripe dashboard as incomplete (status `requires_confirmation`). It takes no
money: Hardcount confirms only a PI that is on the invoice.

One case can still make a customer pay twice: the same invoice is paid
through two channels. For example, you record a bank transfer as an offline
payment while the customer also completes a payment in Stripe. Hardcount
flags a second payment it learns about (`payment.duplicate_charge`) for you
to refund in Stripe ([ADR-068](../../adr/068-checkout-session-dedup.md)).
A charge Hardcount itself makes cannot be that second channel while it is
at Stripe: the charge holds the invoice, and an offline payment is refused.

## Unconfirmed, with a PaymentIntent

**Symptom:** invoices show the `payment_unconfirmed` attention reason
("Confirming payment") for hours. Their `payment_status` is `unknown`, and
they have a `stripe_payment_intent_id`. Every charge shows this for the
second or so it takes; that needs no action.

**What Hardcount does:** the PI's webhook from Stripe can settle the payment
at once. Otherwise the reconciler reads the PI by its ID on each billing
run. It waits until no charge holds the invoice any more, which is 5 minutes
after the charge began, and until the invoice's last change is a minute old.

| The PI at Stripe | What the reconciler does |
|---|---|
| `succeeded` | Records the invoice paid, also when the payment was refunded at Stripe since (below the table). |
| `processing` | Records what it saw. The invoice stays `unknown`, and the reconciler reads the PI again on each run until it ends. |
| `requires_confirmation`, `requires_action` or `requires_capture`: the payment never finished | Cancels the PI at Stripe, then reads it again. With no charge and no payment error on it, no bank answered, and the attempt ends with no payment (below the table). A decline that landed before the cancel is recorded as a failed payment, and so is a payment that needed the customer to authenticate. |
| `canceled`, with no charge and no payment error | The attempt ends with no payment (below the table). |
| `requires_payment_method` (declined), or `canceled` after a charge or a payment error | Records a failed payment, as for any declined charge. |

**An attempt that ends with no payment.** A canceled PI is final: Stripe
refuses a confirm that arrives later. The invoice goes back to `pending`,
with no payment-failed email, and is charged again as usual, under a new
idempotency key. An automatic charge can go out in the same billing run. If
a bank declined the invoice before, or it was out of the automatic charge's
queue, it goes back to `failed`: Home lists it, and **Collect payment**
charges it.

**A payment refunded at Stripe before Hardcount read it** is still that
payment: the invoice is marked paid, and the refund shows on it as
[a refund made in Stripe](refund-made-in-stripe.md) once Stripe's refund
event arrives.

**Why it lasts hours:**

- The reconciler is not running. See
  [A background job is stuck](background-job-stuck.md).
- Stripe cannot be read: an outage, Stripe disconnected for this mode, a
  rejected key, or a PI that is not in the connected Stripe account. The
  invoice stays `unknown`, and nothing charges it.
- The PI is still `processing` at Stripe. The reconciler waits for it to
  end.
- Stripe refused the cancel of a PI that never finished. Either a confirm
  got there first, and the next run reads what it did, or the account's key
  may read PaymentIntents but not cancel them.

**Check:**

```sql
SET app.bypass_rls = 'on';
SELECT id, status, payment_status, stripe_payment_intent_id, provider_payment_status,
       provider_synced_at, auto_charge_claimed_until, updated_at
FROM invoices
WHERE payment_status = 'unknown' AND stripe_payment_intent_id <> ''
  AND updated_at < now() - interval '1 hour'
  AND NOT (status = 'voided'
       AND payment_anomaly_payment_intent_id IS NOT DISTINCT FROM stripe_payment_intent_id)
LIMIT 20;
```

`provider_payment_status` is the PI's status at Stripe when the reconciler
last read it, and `provider_synced_at` is when it last tried. A voided
invoice whose charge was later flagged as money to refund stays `unknown`
and is left out: its outcome is known. The
reconciler's own log lines start with `reconcile:`; a PI it skips because it
is still processing is logged at DEBUG only. A PI it cannot read logs
`reconciler error` on each run, with
`reconciler` `payment_unknown` and an `error` that starts
`invoice <id>: get payment intent <PI>`. A cancel Stripe refuses logs the
same line with `cancel unfinished payment intent <PI>`. To see that the
reconciler runs at all:
`hardcount_reconciler_sweeps_total{reconciler="payment_unknown",outcome="run"}`
grows once per billing tick.

**Fix:**

There is no bulk or per-invoice re-check, and no dashboard action to charge
it again. Hardcount refuses to charge an invoice whose payment is `unknown`
(**Collect payment** answers 409), so it is never charged twice.

1. **Stripe cannot be read for now:** fix the connection under Settings →
   Payments if it is broken. The next billing run settles the PI.
2. **Stripe refuses the cancel on every run:** cancel the PI in the Stripe
   dashboard, or give the account's key permission to write PaymentIntents.
   The next run records that no money was taken, and the invoice is charged
   again as usual.
3. **Stripe can never show the PI** (the key is revoked for good, or the
   account now uses another Stripe account), or the customer paid another
   way. First, if the Stripe account can still be opened, look at the PI in
   Stripe's own dashboard. If it succeeded, the customer paid by card into
   that account: **Record payment**, with the PI's id in the note.
   Otherwise:
   - The customer paid another way: **Record payment** on the invoice.
   - Nothing was paid, and Stripe can never be asked: **Void invoice**.
   - Both are allowed once no charge holds the invoice, 5 minutes after the
     charge began. Until then they are refused with "A charge on this
     invoice is being confirmed with Stripe"; try again a few minutes later.
   - An unpaid top-up allows neither: it waits for Stripe's answer.
   - Neither moves money. If Stripe took the payment after all, it does not
     pay the invoice: it is flagged for you to refund in Stripe,
     `payment.received_on_voided_invoice` after a void,
     `payment.duplicate_charge` after a recorded payment. The reconciler or
     the webhook finds either.
   - After either, while Stripe can never show the PI, the reconciler still
     tries to read it on each run, and logs a `reconciler error` line for it
     each time.
**Verify:** the query above no longer returns the invoice, and the invoice
no longer shows `payment_unconfirmed`. The exception is a PI Stripe can
never show. The reconciler keeps trying to read it, so its
`reconciler error` line and the `payment_unknown` error count go on each
run. If you voided the invoice, it stays in the query above. If you used
**Record payment**, it moves to the query below.

After **Record payment**, the reconciler reads the PI through the charge's
attempt row until Stripe answers. To list the paid invoices it still reads:

```sql
SET app.bypass_rls = 'on';
SELECT i.tenant_id, i.livemode, i.id, i.paid_at, a.stripe_payment_intent_id, a.outcome
FROM invoices i
JOIN invoice_charge_attempts a ON a.tenant_id = i.tenant_id AND a.invoice_id = i.id
WHERE i.status = 'paid' AND i.paid_out_of_band
  AND a.outcome IN ('pending', 'unknown') AND a.stripe_payment_intent_id <> ''
ORDER BY i.tenant_id, i.livemode, i.id;
```

## Processing for days

**Symptom:** an invoice's `payment_status` is `processing`, and after 6 hours
its notice reads "Stripe still hasn't confirmed this payment after 6 hours,
so check it in Stripe."

**Why:** Stripe has the payment and has not finished it. Card payments end
within seconds; a payment method that settles later, such as a bank debit,
can take days. While the payment is processing, Hardcount does not charge the
invoice. Void and offline payment are refused. The payment's webhook ends the wait. Without one, the
reconciler reads the PaymentIntent on each scheduled run once the payment is
30 minutes old, and records what Stripe said.

**Check:**

```sql
SET app.bypass_rls = 'on';
SELECT id, stripe_payment_intent_id, provider_payment_status, provider_synced_at
FROM invoices
WHERE payment_status = 'processing' AND updated_at < now() - interval '1 day'
LIMIT 20;
```

`provider_payment_status` is the PaymentIntent's status at Stripe when the
reconciler last read it (`provider_synced_at`).

**Fix:**

- Stripe still shows the payment `processing`: wait. Nothing in Hardcount
  ends it sooner, and nothing charges the invoice twice meanwhile.
- Stripe shows it `succeeded` or failed, and the invoice still says
  `processing`: the webhook was lost and the reconciler has not run. Check
  it runs ([A background job is stuck](background-job-stuck.md)); its log
  lines start with `reconcile:`. It settles the payment on its next run.

**Verify:** the query no longer returns the invoice. A payment that
succeeded marks the invoice paid. One that failed puts the invoice back to
`failed`, as any decline does.

<!-- The anchors below keep older links to this page's former "Interrupted" and "A charge hold that does not clear" sections working. -->
<a id="interrupted-hardcount-cannot-ask-stripe"></a>
<a id="a-charge-hold-that-does-not-clear"></a>

## A charge hold

**Symptom:** **Collect payment**, void or offline payment answers "A charge
on this invoice is being confirmed with Stripe. Try again in a few
minutes."

**Why:** a charge holds its invoice for 5 minutes from the moment it takes
it: the charge hold. While the hold lasts, no other charge, void or offline
payment touches the invoice. Nothing has to clear the hold. Once it has
ended, the next charge takes the invoice with a new idempotency key, and
void, offline payment and the hosted page work again
([ADR-127](../../adr/127-a-lost-charge-result-is-resolved-by-asking-stripe.md)).
A charge that stopped before it put its PI on the invoice (step 2 in
[How a charge reaches Stripe](#how-a-charge-reaches-stripe)) confirmed
nothing, so taking its ended hold cannot charge the customer twice.

**Check:**

```sql
SET app.bypass_rls = 'on';
-- When the invoice's charge hold ends, and its payment status
SELECT invoice_number, status, payment_status,
       auto_charge_claimed_until,
       auto_charge_claimed_until > now() AS hold_live
FROM invoices
WHERE id = '<invoice id>';
```

`auto_charge_claimed_until` is the time the hold ends.

**Fix:** wait 5 minutes and try again. If `hold_live` is still true, a new
charge has taken the invoice, and its hold ends the same way. If the action
is refused with another message, read the payment status: `unknown` is
[Unconfirmed, with a PaymentIntent](#unconfirmed-with-a-paymentintent), and
`processing` is [Processing for days](#processing-for-days).

Do not clear `auto_charge_claimed_until` (the charge hold) by hand on an open
invoice. A hold that has not ended belongs to a charge that may be about to
confirm its payment. One that has ended needs nothing.

**Verify:** the action goes through, or the invoice shows a payment status
that one of the sections above covers.

Related: [card payment failure handling](../../payments.md),
[ADR-137](../../adr/137-charge-stamps-invoice-before-confirming.md),
[ADR-127](../../adr/127-a-lost-charge-result-is-resolved-by-asking-stripe.md),
[ADR-107](../../adr/107-unknown-is-terminal-until-a-human.md),
[ADR-059](../../adr/059-guard-invoice-mutations-while-payment-in-flight.md)
and the [glossary](../../glossary.md).
