# ADR-063: Refund status is reconciled from Stripe webhooks (async truth)

**Date:** 2026-06-28
**Status:** Accepted (amended 2026-08-04, 2026-10-30, 2026-12-16)

## Summary

Stripe webhooks decide a refund's final status, because Stripe refunds settle later and a `pending` refund can still fail. Hardcount records the status Stripe returns at creation, and the refund webhooks then move it to `succeeded` or `failed`; Stripe's `canceled` counts as `failed`. A late `pending` never overwrites a final status, and the dashboard flags a refund that failed or has been pending over 72 hours. Amended 2026-08-04: because Stripe idempotency keys expire after about 24 hours, a retry first looks the refund up at Stripe and creates a new one only when none is live. Status: active, amended 2026-08-04; refunds are retried only by the operator. Amended 2026-10-30 ([ADR-134](134-refunds-made-in-stripe-are-recorded.md)): a refund made in Stripe outside Hardcount, told apart by its missing `hardcount_cn_id` metadata, is recorded as an issued credit note when it plainly fits the invoice, and flagged otherwise; `refund.created` joins the refund events. Amended 2026-12-16: Retry refund builds its idempotency key from an attempt counter that moves only when Stripe's answer is recorded, and the refund reads `unknown` with that key while the request runs.

## Context

Stripe refunds are **asynchronous**. `Refund.create` is idempotent and often
returns `status=pending`; the final outcome (`succeeded` / **`failed`** /
`canceled`) lands later via a webhook. Even `succeeded` means "submitted to the
card network", **not** "on the cardholder statement" (5–10 business days, no
confirming event). A `pending` refund can flip to **`failed`** (bank reject /
insufficient platform balance → money returns to the *platform* balance, the
customer gets **nothing**).

Hardcount recorded refund status **optimistically from the create-call**:
`StripeRefunder.CreateRefund` dropped `ref.Status` and `creditnote.Issue()` /
`RetryRefund` hard-coded `refund_status = succeeded` on any non-error create.
The webhook switch handled **no** refund events. So a refund recorded
`succeeded` that Stripe later **failed** was a silent, money-wrong state — the
customer is owed money, and nothing surfaced it (it wasn't even `failed`).

#319 had just shipped a "refunds need attention" dashboard alert + Credit Notes
filter keyed on `refund_status IN ('failed','pending')` — written when `pending`
was *rare* (only "no refunder/no PI at issue").

## Decision

1. **Record the create-time status faithfully.** `CreateRefund` returns Stripe's
   actual status (mapped to a Hardcount `refund_status`); `Issue()` and `RetryRefund`
   record `pending` when Stripe says pending, not a blanket `succeeded`. (The
   common healthy card refund still returns `succeeded` synchronously.)

2. **The webhook is the source of truth for the async outcome.** Handle
   `charge.refund.updated`, `refund.updated`, and `refund.failed` (all carry a
   Refund object; one status-driven handler) — admitted via
   `endpointAuthoritativeEvent` (refunds carry no `hardcount_*` metadata; the
   per-tenant endpoint + HMAC is authoritative). Match webhook→credit-note by
   `stripe_refund_id`; apply **monotonically** (terminal wins; a stale
   out-of-order `pending` never clobbers a terminal). Reuse the existing
   event-id dedup. A refund with no matching credit note (Stripe-dashboard /
   direct-API refund) is **ack'd permanently, never auto-creates a credit note**;
   a *very recent* unmatched refund gets a bounded (15-min) redelivery to cover
   the rare create→webhook race.

3. **Status mapping (lossy, no migration).** Stripe's 5 states collapse into
   Hardcount's 4-value `refund_status` CHECK: `succeeded→succeeded`,
   `failed→failed`, **`canceled→failed`** (money returned to platform — the
   operator-actionable bucket), `pending→pending`, `requires_action→pending`.
   The `canceled→failed` collapse is the re-litigable call here.

4. **Co-refine the #319 alert** (same change) so faithful `pending` doesn't flood
   it: "needs attention" = `failed` **OR** (`pending` older than **72h** ≈ 3
   business days). Fresh `pending` is normal async settlement and is shown as a
   neutral per-CN badge, not an alert. The aged-pending arm is also the cheap
   backstop for a **never-delivered** terminal webhook (there is no refund poll).

## Consequences

- A refund that fails asynchronously now becomes `failed` and surfaces; the
  false-success state is closed.
- The refund leg stays **operator-retried** (`RetryRefund`), not auto-swept —
  money-out is conservative; the webhook + alert make stuck refunds *visible*.
- Honest UI: `succeeded` should read as "refund issued / on its way", since even
  Stripe's `succeeded` is "submitted", not "on the statement".

## Deferred (named triggers)

- **Refund-poll / `GetRefund` reconciler** for never-delivered webhooks — the
  aged-pending alert is its stand-in. Trigger: an observed missed webhook.
- **Dedicated `RefundCanceled` enum + CHECK-widening migration (0124)** — trigger:
  a partner actually hits canceled refunds.
- **Ingesting external (dashboard) refunds.** *Built 2026-10-30, see the
  amendment below and [ADR-134](134-refunds-made-in-stripe-are-recorded.md).*

## Related
- #319 (the refund "needs attention" alert this co-refines).
- ADR-061 (atomic `creditnote.Issue()`); ADR-040 (webhook outbox / dedup spine).

## Amendment (2026-08-04): retry convergence cannot rest on the idempotency key

An adversarial architecture review of the refund model found the original
retry contract — "same `hardcount_cn_<id>` key as Issue(), Stripe dedups, so a
retry converges on the original refund" — resting on a premise Stripe does
not provide: **v1 idempotency keys expire after ~24 hours**, while this ADR's
own needs-attention window tells the operator to act at **72 hours**. Two
shipped defects followed:

1. **Double-refund window.** Retrying a stuck *partial* `pending` refund past
   the key horizon minted a second live refund (Stripe's `amount_too_large`
   protects only full-amount refunds), and the persist's overwrite of
   `stripe_refund_id` orphaned the first refund's webhooks as "foreign".
2. **Truth regression.** Within the horizon, a key replay returns the SAVED
   first response — so a retry after a webhook-recorded terminal `failed`
   re-persisted the stale create-time `pending` through the operator writer,
   which (unlike the webhook writer) had no monotonic guard. Event-id dedup
   then swallowed any correcting redelivery forever.

**The amended contract — reconcile, adopt, only then create:**

- Every refund create stamps **metadata `hardcount_cn_id`**. Durable convergence
  is the metadata, not the key: a refund whose response was lost is always
  findable again.
- `RetryRefund` with a stored id calls **`GetRefund`** first — a read, which
  always returns current truth, never a replay. `succeeded` → recovered (this
  also collects the missed-webhook case, the stand-in this ADR deferred the
  poller for); `pending` → **refuse to mint a second refund** while one is in
  flight; `failed` → a new refund is legitimate.
- With no stored id, or past a provider-confirmed-dead one,
  **`FindRefundForCreditNote`** searches the PaymentIntent's refunds by
  metadata (excluding the dead id) and **adopts** a live match instead of
  creating — ADR-108's search-and-adopt, applied to money-out.
- The create key scopes to the CN's **state generation**
  (`hardcount_cn_<id>_r_<hash(refund_id|status)>`): concurrent retries share a
  snapshot and collapse into one refund at Stripe, while a retry after a
  persisted identity/status change gets a fresh key instead of replaying a
  dead attempt's saved response. `updated_at` is deliberately NOT in the
  hash — the finder review showed the reconcile's own row-touch would have
  split two close-together clicks into two keys, re-opening the double.
- Adoption is **live-only**: a provider-failed twin is never adopted. The
  finder review caught an exclude-one-id variant livelocking between two
  dead twins — each click adopting the other dead refund and never reaching
  the create leg. Dead attempts remain in the audit trail.
- Every status persist is **identity-CAS'd** (the writer names the refund id
  its snapshot held; the store skips stale writers), and the same-identity
  regression guard has a **ProviderRead** bypass: a fresh read — unlike a
  webhook delivery — cannot be stale, so it may correct a locally-misstamped
  `failed` upward. A same-value persist no longer touches `updated_at`,
  because re-confirming "still pending" is continued stuckness and resetting
  the 72h attention clock on the operator's own poke hid exactly the rows
  the alert exists for.
- `refund_status=none` on an issued CN **with a refund allocation** is now
  retry-eligible: that state is the Issue-crash window (leg ran, persist
  died), and the adoption lane recovers precisely it.
- The operator writer now refuses **same-identity regressions** (failed is
  absorbing; succeeded yields only to failed) while still emitting the
  audit row — the action is the fact — and a NEW identity may write any
  status, because a fresh attempt legitimately restarts the lifecycle.
  Same-value persists still touch `updated_at` (the 72h window resets on a
  fresh provider confirmation).
- Stripe's **`failure_reason`** now rides every failed transition's audit
  metadata (webhook, reconcile, and create-error paths). Previously it lived
  only in process logs, so refund-failure forensics were unanswerable
  retroactively.

Also shipped with this amendment: `credit_notes` gained its first useful
lookup indexes (migration 0169 — `invoice_id`, partial `stripe_refund_id`);
the webhook match was previously a tenant-wide scan.

Transition note: refunds created before this amendment carry no
`hardcount_cn_id` metadata, so the adoption search cannot see them. No
environment holds such a row with a live lost refund (verified: the two
pre-amendment failed CNs are walk fixtures with no provider refund at all),
but a self-hosted upgrader with a stuck pre-amendment refund should
reconcile it manually in the Stripe dashboard before clicking retry.

Unchanged: refunds stay **operator-retried**, never auto-swept; the refund
remains a leg of the credit note (the review confirmed the peer set —
Lago, Orb, Stripe Billing's own recommendation — models it the same way, and
rejected a freestanding refunds table); the deferred attempt-history table
(`invoice_refund_attempts`, mirroring ADR-102's charge attempts) keeps its
trigger: a DP asking for refund observability, a second PSP, or dispute
ingestion.

## Amendment 2026-10-30: refunds made in Stripe are recorded, not ignored

Decision 2 acknowledged a refund with no matching credit note and never created one. [ADR-134](134-refunds-made-in-stripe-are-recorded.md) replaces that half for refunds made outside Hardcount:

- **`refund.created` joins the handled events**, with `refund.updated`, `refund.failed` and `charge.refund.updated`. One handler reads the Refund each carries.
- **Hardcount's own refund is recognized by its metadata, not the database.** A refund with `hardcount_cn_id` keeps this ADR's path: its status goes to the credit note holding its id, and when none holds it yet, a young refund asks Stripe to deliver it again (the 15-minute window) and an old one is acknowledged for Retry refund to adopt. It is never recorded as a refund made in Stripe.
- **A refund without that metadata goes to `creditnote.Service.RecordStripeRefund`.** That records it as an issued credit note whose refund is already done, when it plainly fits the invoice, or flags it on the invoice (`invoice_stripe_refunds`, migration 00222). It also moves the status of a note that already holds the refund id, with this ADR's monotonic rule, on its own transaction under the invoice lock.
- **The refund stays a leg of its credit note.** The new table is an inbound log of facts from Stripe, like `invoice_disputes`; the freestanding refunds model this ADR rejected stays rejected.

## Amendment 2026-12-16: the retry key is built from an attempt counter

The state-generation key above stayed the same after a refusal. A retry Stripe refused left the note `failed` with the same refund id, so every later press sent the same key, and Stripe answered with its saved refusal for at least 24 hours.

It did not keep two presses to one key either. A retry claimed a failed refund before it asked Stripe, moving the note from `failed` to `pending`, so "returned another way", which needs `failed`, could not land meanwhile. A second press that read `pending` hashed another status. The reconcile wrote the old refund's `failed` back, which ended the claim before the create, and a late webhook for the old refund could end it too.

- **The key from `failed` or `pending` is `hardcount_cn_<id>_r<refund_attempt_seq>`** (migration 00317), built from the counter the press read. Until Stripe's next answer is recorded, every press sends one key, and Stripe makes one refund: 409 while the first request runs, its saved answer after. `unknown` and `none` keep their keys.
- **The counter moves only in the write that records Stripe's answer to a request:** a refund Stripe returned, a refusal Stripe ran, or a refund found by its metadata and adopted. The request sent when the note is issued follows the same rule. Marking the refund returned another way moves it too, so a retry that read the note before the mark records nothing on it. A request Stripe did not run (an invalid API key, missing credentials), or an unclear answer, is no answer: the note is `unknown` with that key.
- **Every refund-status write of Retry refund, and of the request sent at issue, compares the counter it read,** beside the refund id, and is skipped when it moved. A stale press, or a second press's 409 written as `unknown`, never lands over a newer answer.
- **A refund Retry refund gets back is read fresh before it is recorded,** on every retry, since any retry can get a saved answer.
- **The claim runs just before the request, from `failed` or `pending`.** A press's write of the stored refund's status, read from Stripe before the claim, compares the status it read, so it cannot end the claim either. It compares the status, refund id and counter the press read, and writes `unknown` with the key about to be sent; the refund id stays and the counter does not move. `unknown` is the note's true state until Stripe's answer is recorded:
  - no refund webhook moves it, so a late event for the old refund cannot end the claim;
  - "returned another way" and Attach need `failed`, so neither lands while the retry's refund may be made;
  - a second press resends the claim's key, so Stripe makes one refund;
  - a press that stops leaves it `unknown` with the key.

  The reconcile never writes `failed`: the failed stored refund is what the retry replaces.
- **While a retry's request from `failed` or `pending` runs, readers see `unknown`:**
  - the home page counts it in refunds needing attention at once;
  - the invoice's activity line says the payment provider did not say whether the card refund went through;
  - the invoice page shows "refund not confirmed", and the Credit notes list shows "refund pending";
  - the PDF reads "Refund of X scheduled";
  - "returned another way" refuses it: only a failed refund can be marked.
- **A refund that no note records is never silent.** When Hardcount skips the write of Stripe's answer, and the refund in it is not the one the note holds, it logs the refund at ERROR. Retry refund then fails with `RefundNotRecordedError`, which the API answers `409 invalid_state` with a message that names the refund. An Idempotency-Key does not keep a 409, and the next press finds the refund in Stripe. The issue that sent the request returns the issued note instead: an error there would let a client resend it under its key and issue a second note.
- **Three cases reach that error.** A press reads the note before another press's answer is recorded, then resends a key whose answer Stripe did not keep (a refusal Stripe did not save, or a key older than 24 hours), so Stripe runs it again. An old and a new copy run at once during an upgrade, and the old copy records its refund first. And a false alarm: while a request's answer waits on its read, another press records that refund, it fails, and a newer refund is recorded.
