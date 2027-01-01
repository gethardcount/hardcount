package domain

import (
	"fmt"
	"time"
)

// CheckoutSessionTTL is how long a hosted Checkout session stays payable at
// Stripe. Hardcount records a claim row in checkout_sessions before it
// creates the session, and sets the session to expire this long after the
// claim. UnfilledClaimBlock and the SQL conditions below are built from it,
// so they change with it.
const CheckoutSessionTTL = time.Hour

// UnfilledClaimBlock is how long a claim with no Stripe session recorded
// holds charges: the session's life, plus 5 minutes.
const UnfilledClaimBlock = CheckoutSessionTTL + 5*time.Minute

// recordedSessionLapse is the latest a recorded session holds charges: this
// long after its expiry, even if the hosted sweep
// (payment/reconciler_hosted.go) has not recorded how it ended.
const recordedSessionLapse = 24 * time.Hour

// sqlInterval writes d as a SQL interval in whole seconds, never days: a day
// across a daylight-saving change is 23 or 25 hours.
func sqlInterval(d time.Duration) string {
	return fmt.Sprintf("interval '%d seconds'", int64(d.Seconds()))
}

// RecordedSessionWithinLapseSQL is true until recordedSessionLapse after a
// session's expiry. One with no expiry saved counts as expiring
// CheckoutSessionTTL after it was made. cs is the prefix of the
// checkout_sessions columns, such as "cs.", or "".
func RecordedSessionWithinLapseSQL(cs string) string {
	return `COALESCE(` + cs + `expires_at, ` + cs + `created_at + ` + sqlInterval(CheckoutSessionTTL) + `) + ` +
		sqlInterval(recordedSessionLapse) + ` > now()`
}

// HostedCheckoutLiveSQL is true while the customer may be paying the invoice
// on a payment page, or has paid there and Hardcount has not recorded it. No
// charge may start then. invoiceID is the SQL expression for the invoice, such
// as "i.id".
//
// A row of checkout_sessions counts in three cases:
//
//   - It has no Stripe session yet. The customer may be about to get the page,
//     so it counts for UnfilledClaimBlock.
//   - It has one, and is 'open' or 'superseded'. It counts until the
//     reconciler has asked Stripe what became of it
//     (payment/reconciler_hosted.go). Waiting for a time alone could miss a
//     payment that nobody reported.
//   - It is 'completed': the customer has paid. This ends when the payment is
//     recorded, because a paid invoice is not charged.
//
// A session stops counting 24 hours after it expired, whatever its status. So
// one that Stripe cannot be asked about, as with a revoked key, delays the
// charge by a day and does not stop it for good.
func HostedCheckoutLiveSQL(invoiceID string) string {
	return hostedCheckoutSQL(invoiceID, `
		      AND `+RecordedSessionWithinLapseSQL("cs."))
}

// HostedPaymentUnsettledSQL is HostedCheckoutLiveSQL without the 24 hours: a
// session counts until its result is known, however old it is. Withdrawing a
// customer's unpaid top-up waits for it (invoice.WithdrawAbandonedTopups),
// because a void cannot be undone.
func HostedPaymentUnsettledSQL(invoiceID string) string {
	return hostedCheckoutSQL(invoiceID, "")
}

// hostedCheckoutSQL builds both conditions above. recordedLapse is the
// condition that ends a session's block, or empty for none.
func hostedCheckoutSQL(invoiceID, recordedLapse string) string {
	return `EXISTS (
		SELECT 1 FROM checkout_sessions cs
		WHERE cs.invoice_id = ` + invoiceID + `
		  AND (
		    (cs.stripe_session_id IS NULL AND cs.status = 'open'
		      AND cs.created_at + ` + sqlInterval(UnfilledClaimBlock) + ` > now())
		    OR (cs.stripe_session_id IS NOT NULL
		      AND cs.status IN ('open', 'superseded', 'completed')` + recordedLapse + `)
		  )
	)`
}
