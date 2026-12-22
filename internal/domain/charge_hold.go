package domain

import (
	"time"
)

// Two columns let only one charge of an invoice run at a time: the charge hold
// and the charge counter. Their rules are here, and the functions that write
// them point here.
//
// # The charge hold
//
// The hold is invoices.auto_charge_claimed_until (ADR-127), set by a charge's
// claim. Read on the database clock, it is one of two things:
//
//   - Live (set, not ended): a charge holds the invoice. No other charge
//     takes it, and void and offline payment are refused.
//   - Free (NULL, or set and ended): no charge holds the invoice.
//
// An ended hold is free because a charge confirms only a PaymentIntent it
// wrote on the invoice (StampPendingConfirm) while its hold was live
// (ADR-137). So the attempt that held an ended hold did one of two things:
//   - it wrote its PaymentIntent, and payment_status is unknown or settled;
//   - it did not, and it never will, so it confirms nothing.
//
// These writes clear a hold:
//   - ReleaseChargeHold and EndUnstampedAttempt: the charge that took it
//     sent no confirm. Both compare the value its claim wrote;
//   - marking the invoice paid, which clears any hold: nothing can charge a
//     paid invoice, and a charge that has claimed and not yet written its
//     PaymentIntent finds that write refused;
//   - marking it failed on a PaymentIntent, only when it was in flight
//     (unknown) on that one: no claim admits an in-flight invoice, so that
//     hold is the attempt's own;
//   - StampChargeRefused: Stripe refused the charge itself. It compares the
//     counter, so it cannot clear a later charge's hold;
//   - EndAttemptWithoutPayment: an unknown attempt's PaymentIntent took
//     nothing;
//   - a void, which is refused while a hold is live.
//
// A confirm with no clear answer (a timeout, a 429) clears nothing: it may
// still be running at Stripe. A hold nobody clears ends by itself.
//
// # The charge counter
//
// The counter is invoices.charge_attempt_seq (ADR-105). The charge's Stripe
// idempotency key is built from it (payment.ChargeIdempotencyKey), so the
// next charge is a new one for Stripe exactly when the counter has moved.
//
// These writes move it, and no others:
//   - every write of stripe_payment_intent_id, including one that sets it to
//     none (TestChargeAttemptSeqBumpedByEveryPIStamp checks this): the charge
//     after a recorded decline is a new one, not the declined PaymentIntent
//     again;
//   - EndUnstampedAttempt and EndAttemptWithoutPayment: the attempt took no
//     payment;
//   - a claim that takes an ended hold: the attempt before it stopped without
//     saying why.
//
// After an attempt that took no payment, or stopped without saying why, Stripe
// may have saved an error under the old key and would answer the next charge
// with it. A create that got a 429 or a refused key, or was not sent because
// the credentials could not be read, keeps the counter: the next charge sends
// the same key, and if the first send went through after all, gets that
// PaymentIntent and not a second one.
//
// The counter also tells an attempt's late write that something was recorded
// since it began: a write that compares the value the attempt read is then
// refused.
//
// The key is not what stops a second payment. Stripe matches it for 24 hours
// and for the same card only. What stops it is the invoice naming the
// PaymentIntent before the confirm: no claim takes an unknown invoice.

// ChargeHold is one owner's hold on an invoice: the exact
// auto_charge_claimed_until value its claim wrote. It is the owner's token.
// The release, and the re-check before a charge is sent, compare against it.
// So a late owner can never clear or use a hold that another owner has taken
// since. The zero value means the claim was refused.
type ChargeHold struct {
	Until time.Time
}

// Held reports whether the claim that returned h took the hold.
func (h ChargeHold) Held() bool { return !h.Until.IsZero() }

// ChargeHoldState is what an invoice's hold says when it is read.
type ChargeHoldState int

const (
	// ChargeHoldNone: no hold is set, or it has ended.
	ChargeHoldNone ChargeHoldState = iota
	// ChargeHoldLive: the hold has not ended, and its owner may be working.
	ChargeHoldLive
)

// The hold's timing, checked by TestChargeHoldTiming:
//
//   - A claim writes now() + ChargeHoldTTL.
//   - Right before it sends, the charge re-checks that its hold has at least
//     ChargeSendMargin left, and it bounds the Stripe call by
//     ChargeSendBudget. ChargeSendBudget <= ChargeSendMargin, so no request
//     for an attempt can start after its hold ends.
//
// The reconciler reads a payment left unknown only once the invoice's hold
// has ended, so it never reads a PaymentIntent whose confirm may still be
// sent.
const (
	ChargeHoldTTL    = 5 * time.Minute
	ChargeSendMargin = 2 * time.Minute
	ChargeSendBudget = 2 * time.Minute
)
