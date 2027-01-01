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
// The hold is invoices.auto_charge_claimed_until (ADR-127). A charge sets it
// when it takes the invoice. By the database clock it is one of two things:
//
//   - Live (set, and not ended): a charge holds the invoice. No other charge
//     takes it, and it cannot be voided or paid offline.
//   - Free (NULL, or ended): no charge holds the invoice.
//
// An ended hold is free because a charge confirms only a payment that it saved
// on the invoice while its hold was live (StampPendingConfirm, ADR-137). So
// the charge that had the hold did one of two things:
//
//   - it saved its payment, and payment_status is unknown or final;
//   - it did not and never will, so it takes no money.
//
// These writes clear a hold:
//
//   - ReleaseChargeHold and EndUnstampedAttempt: the charge that took it sent
//     no confirm. Both compare the value it was given.
//   - Marking the invoice paid clears any hold. A charge that has the hold and
//     has not saved its payment yet can then no longer save it.
//   - Marking it failed on a payment, only when it was unknown on that one. No
//     charge can take an unknown invoice, so the hold is that attempt's own.
//   - StampChargeRefused: Stripe refused the charge itself. It compares the
//     counter, so it cannot clear a later charge's hold.
//   - EndAttemptWithoutPayment: the payment of an unknown attempt took
//     nothing.
//   - A void, which is refused while a hold is live.
//
// A confirm with no clear answer, such as a timeout or a 429, clears nothing:
// it may still be running at Stripe. A hold that nobody clears ends by itself.
//
// # The charge counter
//
// The counter is invoices.charge_attempt_seq (ADR-105). The Stripe idempotency
// key has it in it (payment.ChargeIdempotencyKey), so the next charge is a new
// one for Stripe exactly when the counter has moved.
//
// These writes move it, and no others:
//
//   - Every write of stripe_payment_intent_id, also one that empties it
//     (TestChargeAttemptSeqBumpedByEveryPIStamp checks this). After a decline
//     the next charge is a new one, and not the declined payment again.
//   - EndUnstampedAttempt and EndAttemptWithoutPayment: the attempt took no
//     payment.
//   - A charge that takes an ended hold: the one before it stopped without
//     saying why.
//
// In the last two cases Stripe may have saved an error under the old key, and
// would answer the next charge with it. But a create that got a 429 or a
// refused key, or that was not sent, keeps the counter. The next charge then
// sends the same key. If the first did go through, it gets that payment and
// not a second one.
//
// The counter also shows a late write that something was recorded since its
// attempt began. Such a write compares the value the attempt read, and is
// refused.
//
// The key alone does not stop a second payment: Stripe matches it for 24 hours
// only, and for the same card. What stops it is that the invoice has the
// payment's ID before the confirm, and that no charge takes an unknown
// invoice.

// ChargeHold is one charge's hold on an invoice: the exact
// auto_charge_claimed_until it wrote. Giving the hold back and the check
// before sending compare it, so a slow charge can never clear or use a hold
// that another has taken since. The zero value means the charge did not get
// the hold.
type ChargeHold struct {
	Until time.Time
}

// Held reports whether the charge got the hold.
func (h ChargeHold) Held() bool { return !h.Until.IsZero() }

// ChargeHoldState is what an invoice's hold says when it is read.
type ChargeHoldState int

const (
	// ChargeHoldNone: no hold is set, or it has ended.
	ChargeHoldNone ChargeHoldState = iota
	// ChargeHoldLive: the hold has not ended, and its owner may be working.
	ChargeHoldLive
)

// The hold's timing, which TestChargeHoldTiming checks:
//
//   - A charge takes the hold for ChargeHoldTTL.
//   - Just before sending it checks that ChargeSendMargin is left, and it
//     gives its calls to Stripe ChargeSendBudget. That is no longer than the
//     margin, so no request starts after the hold has ended.
//
// The reconciler waits for the hold to end before it reads an unknown payment,
// so it never reads one whose confirm is still to be sent.
const (
	ChargeHoldTTL    = 5 * time.Minute
	ChargeSendMargin = 2 * time.Minute
	ChargeSendBudget = 2 * time.Minute
)
