package domain

import (
	"time"
)

// The charge hold is invoices.auto_charge_claimed_until (ADR-127). Read on
// the database clock, it is one of two things:
//
//   - Live (set, not ended): a charge holds the invoice. While it is live, no
//     other charge takes it, and void and offline payment are refused.
//   - Free (NULL, or set and ended): no charge holds the invoice.
//
// An ended hold is free because a charge confirms only a PaymentIntent it
// wrote on the invoice (StampPendingConfirm) while its hold was live
// (ADR-137). So the attempt that held an ended hold did one of two things:
//   - it wrote its PaymentIntent, and payment_status is unknown or settled;
//   - it did not, and it never will, so it confirms nothing.
//
// A claim that takes an ended hold moves the charge counter
// (charge_attempt_seq), so the next charge sends a fresh idempotency key:
// Stripe may have saved an error under the old one (ADR-127, amendment
// 2026-12-15).
//
// These writes clear a hold:
//   - the charge that took it, by comparing the value it wrote;
//   - marking the invoice paid, which clears any hold: nothing can charge a
//     paid invoice, and a charger that has claimed and not yet written its
//     PaymentIntent finds that write refused;
//   - marking it failed, only when it was in flight (unknown or processing)
//     on that PaymentIntent: no claim admits an in-flight invoice, so that
//     hold is the attempt's own;
//   - marking it failed because Stripe refused the charge itself, under the
//     charge counter the attempt read: a claim that takes an ended hold moves
//     the counter;
//   - ending an unknown attempt whose PaymentIntent took nothing
//     (EndAttemptWithoutPayment), which also moves the charge counter;
//   - a void, which is refused while a hold is live.
//
// A hold nobody clears simply ends.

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
