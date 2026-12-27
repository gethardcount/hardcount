# Card payment failure handling

This is the operator's reference for each card payment failure case: what
Hardcount does, and the gaps still open. How payments work is in
[Payments](concepts/payments.md).

Hardcount charges cards with Stripe PaymentIntents, for a top-up and for an
invoice you make by hand. A usage invoice is paid from the customer's credit
only, and no card is charged for it
([Usage invoices](concepts/payments.md#usage-invoices)).

## Rules

1. **An unclear answer is `unknown`, not failed, and it always names the
   payment.** Each charge goes to Stripe in three steps. It creates the
   PaymentIntent unconfirmed, which moves no money. It puts that
   PaymentIntent on the invoice, whose payment becomes `unknown`. Then it
   confirms it, which moves the money. Hardcount confirms only a
   PaymentIntent that is on the invoice
   ([ADR-137](adr/137-charge-stamps-invoice-before-confirming.md)). So the invoice
   says `unknown` ("Confirming payment") for the second or so a charge
   takes, then paid or failed. It stays `unknown` while Stripe is still
   working on the payment. A Stripe 5xx, any 409, a network
   error or a timeout is an unclear answer.
   - On the create, nothing was confirmed and no money moved. The invoice
     keeps its payment status, the charge frees its charge hold at once,
     and the next charge uses a new idempotency key (rule 3).
   - On the confirm, the invoice already says `unknown` on that
     PaymentIntent, so nothing more needs saving. Nothing charges that invoice
     again until a Stripe webhook or the reconciler gives the answer. The
     reconciler is the check that asks Stripe what happened to a payment
     Hardcount has no answer for.
   - A 409 counts as unclear because Stripe sends it when an idempotency key
     is reused, so an earlier request may have charged the card.
   - The confirm can also end with no answer at all: a crash, a shutdown, a
     closed **Collect payment**, a 429, or a key Stripe refuses. The invoice
     is in the same state: `unknown` on that PaymentIntent.
   - What happens next is in the Cases rows "An unclear answer from Stripe"
     and "Crash after Stripe charged, before Hardcount saved".
2. **One charge per invoice at a time, and none while an earlier one is
   unresolved.**
   - Automatic charges and **Collect payment** share one claim on the
     invoice: the charge hold, which lasts 5 minutes.
   - An open hosted Checkout page blocks these charges, and a running or
     `unknown` charge blocks the page
     ([ADR-068](adr/068-checkout-session-dedup.md)).
   - A charge with a definite answer frees its charge hold at once. So does
     a charge that confirmed nothing for one of these reasons: the
     Stripe credentials unreadable; the Stripe key refused on the create, or
     missing; or a 429 on the create. So does one whose
     invoice changed at the re-check before sending, or before the
     PaymentIntent could be put on it, one whose create got an unclear
     answer, and one whose amount is below Stripe's minimum.
   - A charge that stops after its PaymentIntent is on the invoice, with no
     definite answer, keeps its charge hold until the 5 minutes end. The
     invoice is `unknown`, so nothing charges it, and the reconciler reads
     the PaymentIntent once the charge hold has ended (rule 5). A result
     recorded in the meantime (by the payment's webhook or the reconciler)
     frees the charge hold with it. After a failed result, the hosted page,
     **Collect payment**, void and offline payment work again at once.
   - A charge that stops before that because of a crash, or a database
     error while freeing its hold, leaves its charge hold on a `pending` or
     `failed` invoice until the 5 minutes end. Such a charge never confirmed
     a payment, and never will: only a PaymentIntent on the invoice is
     confirmed.
   - Until that charge hold ends, every charge waits for it, and so do the
     hosted page, void and offline payment. Once it has ended, the next
     charge takes the invoice, with a new idempotency key, and asks Stripe
     nothing first
     ([ADR-127](adr/127-a-lost-charge-result-is-resolved-by-asking-stripe.md)).
3. **Idempotency key per attempt.** Re-sending the same attempt sends the
   same key, so Stripe returns the first PaymentIntent. The same attempt means
   the same attempt counter and the same card: auto-charge and **Collect
   payment** send the same key. The confirm sends the create's key plus
   `_confirm`. A charge after a decline is a new attempt with a new key. So is
   the next charge after the reconciler cancels a payment that never
   finished, and the charge that takes the ended hold of a charge that
   confirmed nothing.
   So is the next charge after an unclear answer to the create, or after a
   PaymentIntent that could not be put on the invoice.
   Stripe may drop a key once it is 24 hours old.
4. **Webhooks: deduplicated, first result wins.** A processed event ID is
   skipped. A failure arriving after the invoice is paid, or from an older
   attempt, is ignored. A transient processing error gets a 5xx, so Stripe
   redelivers; an event that names no Hardcount invoice is acknowledged.
5. **Charges do not wait on webhooks.** The reconciler asks Stripe on every
   scheduled run: hourly, or every 5 minutes when `APP_ENV` is `local` or
   unset. On each run it reads:
   - `unknown` payments that carry a PaymentIntent ID, once no charge holds
     the invoice (5 minutes after the charge began) and the invoice's last
     change is at least 1 minute old;
   - hosted Checkout sessions, once they are at least 5 minutes old.

   These are minimum ages: each waits for the next scheduled run. Results go
   through the same settlement code as webhooks. A pending refund's later
   status still comes only from webhooks. A decline the reconciler finds on
   an `unknown` payment is recorded as a failed payment, as its webhook
   would record it.

## Cases

| Case | Hardcount | Operator |
|---|---|---|
| No card on file, money owed on an invoice you made | The customer is emailed the invoice (PDF and hosted page link), once. With Stripe connected, a card they add is charged on the next run. Paying one invoice on the payment page saves the card, so older invoices still waiting for a card are charged too. Without Stripe for the invoice's mode, no card can be added or charged online, even one saved earlier, and the invoice stays open ([ADR-060](adr/060-no-payment-method-dunning-enrollment.md)). The email is not sent without SMTP or a customer email address; the next run tries again. | With Stripe: send a setup link from the customer's page (**Add payment method**). Without Stripe: **Record offline payment** when the customer pays, or connect Stripe. |
| Card declined on a Hardcount charge | Payment `failed`, `payment.failed` sent. On an invoice you made, the customer is emailed (if SMTP is set). A top-up gets no email, since it owes nothing until it is paid. Nothing charges the invoice again on its own; Home counts it under open invoices with a failed payment. A decline on the hosted page leaves the invoice as it was. A card the customer saves through a setup link becomes the default. | **Collect payment** charges the default card again. Or ask for a new card (**Update payment method**), let the customer pay on the hosted page, record a payment made another way, or void the invoice. |
| Card refused for good: lost, stolen, pick up card, revoked authorization and the rest of Stripe's hard decline codes | As above. A card saved after the refusal becomes the default, as above (paying on the hosted page also saves one). The customer is asked for a different card; the reason is not named. The invoice says "needs a different card". | Ask for a new card (**Update payment method**), or let the customer pay on the hosted page. **Collect payment** refuses that card with a 409 (`card_refused`) and charges nothing. A card saved before the refusal needs **Set as default** on the customer's page ([ADR-126](adr/126-a-card-refused-for-good-is-not-retried.md)). |
| The bank wants the customer to confirm the payment (3-D Secure, Stripe's `authentication_required`) | Payment `failed`, as for a decline; a card saved through a setup link becomes the default. On an invoice you made, the customer's email asks them to confirm on the hosted invoice page, with nothing about a decline. A top-up gets no email. The invoice says "Customer must confirm payment". | **Email payment link**: the customer pays and confirms on the hosted invoice page ([runbook](ops/runbook/customer-must-confirm-payment.md)). |
| Stripe refuses the request itself, not the card (for example, the saved payment method no longer exists at Stripe) | Nothing was charged. Payment `failed` with the reason and no PaymentIntent on the invoice; no payment-failed email, because the customer's bank was never asked. Nothing charges it again on its own. Hardcount asks Stripe to cancel a PaymentIntent that a refused confirm left behind. | Read the payment error on the invoice, fix the cause, then **Collect payment**. |
| An unclear answer from Stripe: a 5xx, any 409, a network error, or a request past the caller's time limit (30 s) | On the create: nothing was confirmed and no money moved. The charge frees its charge hold at once, and the next charge uses a new idempotency key. On the confirm: the invoice already says `unknown` ("Confirming payment") on that PaymentIntent, and nothing charges it. A webhook settles it, or the reconciler reads the PaymentIntent by its ID on the first scheduled run after the charge hold ends, 5 minutes after the charge began. Succeeded marks the invoice paid, a decline is recorded as a failed payment, and one Stripe is still working on is read again on each run. A PaymentIntent that never finished is canceled at Stripe, so a late confirm is refused. One already canceled with no charge ends the same way. The invoice goes back to `pending`, with no payment-failed email, and the automatic charge charges it again under a new idempotency key, possibly in the same run. Nothing charges a top-up again on its own. If a bank declined it before, or it was out of the automatic charge's queue, it goes back to `failed` instead: Home lists it, and the next **Collect payment** charges it ([ADR-137](adr/137-charge-stamps-invoice-before-confirming.md)). | Nothing. If the customer paid another way, **Record offline payment**: it is allowed once the charge hold has ended, 5 minutes after the charge began. An unpaid top-up waits for Stripe's answer. If it lasts hours: [runbook](ops/runbook/unclear-charge.md#unconfirmed-with-a-paymentintent). |
| Crash after finalize, before the charge | Finalize and the charge queue are one write; the next run charges it. | Nothing. |
| Crash after Stripe charged, before Hardcount saved; Hardcount stopped waiting for its own reasons (a shutdown, a closed **Collect payment**); or a 429 or a refused key on the confirm | Nothing is lost: the invoice said `unknown` on the charge's PaymentIntent before the confirm was sent. So nothing charges again: not another charge kind, a changed card, the hosted page, or the same attempt after Stripe dropped its key. Void and offline payment are refused until the charge hold has ended, 5 minutes after the charge began. A webhook marks it paid. Without one, the reconciler reads the PaymentIntent as in the row above. A crash before the PaymentIntent was on the invoice confirmed nothing: the invoice is still `pending` or `failed`, and the next charge takes it once its charge hold has ended, 5 minutes after the charge began (rule 2). | Nothing. If Stripe is disconnected, its key is rejected, or the PaymentIntent is not in the connected Stripe account, the payment stays `unknown`: [runbook](ops/runbook/unclear-charge.md#unconfirmed-with-a-paymentintent). |
| Concurrent charges (auto, manual, second replica) | One wins the charge hold; a refused **Collect payment** says a charge is being confirmed with Stripe. | Nothing. |
| Customer pays on the hosted page during a Hardcount charge | Mutually exclusive (see Rules). Sessions expire after 1 hour. | Nothing. |
| Second payment, amount or currency mismatch, money on a voided invoice | "Payment needs review"; `payment.duplicate_charge`, `payment.amount_mismatch`, `payment.currency_mismatch` or `payment.received_on_voided_invoice` sent. | Refund the extra payment in full in Stripe: the notice, and the line on Home that counts these invoices, then clear. For an amount or currency mismatch, reconcile the difference in Stripe; that notice stays. |
| Customer disputes a card payment (a chargeback: the customer asks their bank to reverse it) | Recorded against the invoice, which stays paid. `payment.dispute_opened` sent, then `payment.dispute_closed` when Stripe closes it. A lost dispute shows a critical notice on the invoice. On a top-up's own payment, a chargeback while open shows a critical notice with the credit the customer can still spend, and the invoice list's filter "Top-up payment disputed" finds it. A lost one is recorded by Hardcount: a credit note for the money the bank returned, which revokes the unused credit it paid for, with a warning. After a loss nothing more is sent to the card. Needs the three `charge.dispute.*` events on the Stripe webhook endpoint. | Respond in Stripe before the deadline. If lost on an invoice you made: record the loss in your own books, since Hardcount leaves the invoice paid, and bill again on a new invoice if the customer still owes it. On a top-up: nothing, unless the notice is critical (remove the credit by hand) or says the customer was paid twice ([runbook](ops/runbook/card-disputes.md)). |
| Void or offline payment while a charge is running | Refused while the charge holds the invoice. An invoice you made whose payment is `unknown` can be voided, or take a recorded payment, once its charge hold has ended, 5 minutes after the charge began. An unpaid top-up waits for Stripe's answer. If that charge later turns out to have succeeded, it does not pay the invoice: it is flagged for you to refund, `payment.received_on_voided_invoice` after a void, `payment.duplicate_charge` after a recorded payment. | Retry after it settles, or once the hold has ended. |
| Stripe failing for every charge | Each billing run tries each queued invoice once. A charge with no answer is given up after 30 s, and the run goes on with the next invoice. No charge is marked `failed`: one whose create got no answer stays `pending` for the next run, and one whose confirm got no answer is `unknown` until the reconciler reads it. The log line `auto-charge: left for the next run` names each one left. | Usually nothing. Check [Stripe's status page](https://status.stripe.com). A run takes longer while Stripe hangs. |
| A refund made in the Stripe dashboard (or Stripe's API) on a Hardcount payment | Hardcount records the refund as an issued credit note when all of these are true: the refund succeeded; it refunds the payment that paid the invoice; the invoice is paid; it is in the invoice's currency; it fits what is left to credit, after the invoice's credit notes and the other refunds made in Stripe that no credit note holds, in flight ones too; and Hardcount hears of it within a day. That credit note's card refund is the Stripe refund, so Hardcount makes no Stripe call. The tax is reversed, and the invoice stays paid. Hardcount records any other refund on the invoice, never as a document. A refund of another payment, or one that failed, shows on the invoice's Activity list. A refund of the invoice's own payment that did not fit shows a notice. `payment.refunded_in_stripe` is sent once. Needs `refund.created` on the Stripe webhook endpoint ([ADR-134](adr/134-refunds-made-in-stripe-are-recorded.md)). | For a notice: record it with a credit note that names the refund, attach it to a note whose refund failed, or dismiss it; never record it by hand. **Retry refund** is refused while one is unsettled ([runbook](ops/runbook/refund-made-in-stripe.md)). |
| Refund pending or failed at the bank | Status follows Stripe's refund webhooks; failed never moves back to succeeded. Failed, or pending over 72 hours, shows on the home page. | **Retry refund** on the credit note. It looks the refund up in Stripe first and reuses it. |
| Refund timeout, Stripe 5xx, 409 or 429 (no clear answer), or a request Stripe did not run (an invalid or restricted API key) | Refund `unknown`: the customer may already be refunded. It shows on the home page at once. Webhooks do not change it. While Retry refund runs on a failed or pending refund, the refund reads `unknown` too. | Don't refund in the Stripe dashboard. If Stripe did not run the request, fix the API key first. Retry the refund: Hardcount looks for the refund in Stripe, then resends the same request with the same idempotency key. While Stripe keeps the key (at least 24 hours), it returns the first result instead of making a second refund. |
| Hardcount stopped between issuing the credit note and saving Stripe's answer to the refund (a crash, or a failed database write) | The refund has no result recorded (`none`), and the customer may already be refunded. An hour after the credit note was issued, it shows on the home page, and the note offers **Retry refund**. | Don't refund in the Stripe dashboard. **Retry refund** on the credit note: Hardcount looks in Stripe for a refund it made for that note and records it. Only if there is none does it send the same request again, with the same idempotency key. |

## Not handled yet

- **The credit notes list shows an `unknown` refund as "refund pending".**
  The note offers **Retry refund**, and the "Refunded to Card" card counts
  its amount under "not confirmed yet".
- **Retrying a refund still `unknown` after 24 hours can refund twice.**
  **Retry refund** (only a person starts it; no job does) searches Stripe,
  then resends the same request under the same idempotency key, as it does
  for a refund that never got a result recorded (`none`). Stripe may drop
  the key after 24 hours, so a refund Stripe makes later, while recovering
  from an incident, could be repeated
  ([ADR-107](adr/107-unknown-is-terminal-until-a-human.md#amendment-2026-10-18--the-refund-half-is-done)).
- **An unclear charge stays `unknown` while Stripe cannot show its
  PaymentIntent**: the key revoked, Stripe disconnected, or the account
  switched to another Stripe account. Nothing charges the invoice until then.
  Fix the connection. On an invoice you made, you can instead record a
  payment, if the customer paid, or void it. A top-up allows neither until
  Stripe answers
  ([runbook](ops/runbook/unclear-charge.md#unconfirmed-with-a-paymentintent)).
- **A PaymentIntent that a charge created and never put on an invoice can
  stay in the Stripe dashboard as incomplete.** It takes no money: Hardcount
  confirms only a PaymentIntent that is on the invoice.
- **Collect payment still charges a card whose bank wants the customer to
  confirm.** The invoice notice no longer offers a retry, but the invoice
  page's **Collect payment** reaches Stripe with that card; Stripe asks
  again. On an invoice you made, the customer gets another email. (A card refused for good is
  refused, [ADR-126](adr/126-a-card-refused-for-good-is-not-retried.md).)
- **A saved card issued in India is declined when Hardcount charges it.**
  India requires a mandate for a charge the customer is not present for, and
  Hardcount asks Stripe for none
  ([Stripe](https://docs.stripe.com/india-recurring-payments)). The customer
  pays each invoice you made on its hosted invoice page.
- **A different card the customer pays with on the hosted page does not
  replace a default that needed confirmation.** It pays that invoice; the
  next invoice charges the old default again, and the bank may ask again.
  If they pay with the same card, the copy that payment saved becomes the
  default (Hardcount keeps one copy of a card), and the next charge uses it.
- **An open dispute on an invoice you made has no badge.** It shows only as
  a row in the invoice's Activity list
  ([runbook](ops/runbook/card-disputes.md)). Read disputes with
  `GET /v1/invoices/{id}/disputes`.
- **A refund made in Stripe whose events never reach Hardcount is not
  recorded.** Hardcount does not poll Stripe for refunds. Stripe retries a
  failed delivery for about three days; an endpoint without
  `refund.created` sees most refunds only through a later `refund.updated`,
  more than a day late, so they are flagged rather than recorded
  ([runbook](ops/runbook/refund-made-in-stripe.md)).
- **The Credit notes page cannot filter to notes recorded from Stripe.**
  Each such note carries the tag "Recorded from Stripe". The notes Hardcount
  and the dashboard record have the reason "Refunded in Stripe", which the
  page's search finds; a note linked through the API keeps the reason it was
  given.

**Next:** react to these events in your app with
[webhooks](webhooks.md#event-catalog). Operators:
[runbook](ops/runbook/index.md).
