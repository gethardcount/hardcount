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
// recorded session's expiry. A session with no expiry recorded counts as
// expiring CheckoutSessionTTL after it was created. cs prefixes the
// checkout_sessions columns, such as "cs." or "".
func RecordedSessionWithinLapseSQL(cs string) string {
	return `COALESCE(` + cs + `expires_at, ` + cs + `created_at + ` + sqlInterval(CheckoutSessionTTL) + `) + ` +
		sqlInterval(recordedSessionLapse) + ` > now()`
}

// HostedCheckoutLiveSQL is the "one payer at a time" rule as a SQL boolean.
// It is true while the invoice has a hosted Checkout page that may still
// take the customer's money, or a hosted payment Hardcount has not recorded
// yet. While it holds, no Hardcount charge may start (the charge claims in
// invoice/postgres_charge_hold.go). The claims share this one fragment, so they cannot
// disagree about when a charge is allowed. invoiceID is the SQL expression
// that names the invoice, such as "invoices.id" or "i.id".
//
// A row blocks in three cases:
//   - It is an unfilled claim (no Stripe session recorded yet). Its link may
//     be about to reach the customer, so it blocks for UnfilledClaimBlock.
//   - It is a recorded session still 'open' or 'superseded'. It blocks until
//     the hosted sweep (payment/reconciler_hosted.go) asks Stripe how it
//     ended and records that, so a payment nobody reported cannot slip past
//     a lapsed timer.
//   - It is 'completed': the customer paid, and until that payment is
//     recorded the invoice still looks unpaid. The claims require an unpaid
//     invoice, so the block ends when the payment settles.
//
// A recorded session stops blocking 24 hours after its expiry in any case
// (RecordedSessionWithinLapseSQL).
// So a session the sweep cannot resolve (a revoked key, a persistent Stripe
// error) delays collection by a day instead of stopping it. The sweep logs
// every failure it hits.
func HostedCheckoutLiveSQL(invoiceID string) string {
	return hostedCheckoutSQL(invoiceID, `
		      AND `+RecordedSessionWithinLapseSQL("cs."))
}

// HostedPaymentUnsettledSQL is HostedCheckoutLiveSQL without the 24-hour
// lapse: true while the invoice has an unfilled claim, or a recorded session
// the hosted sweep has not resolved, however old. The withdrawal of a
// customer's unpaid top-up waits on it (invoice.WithdrawAbandonedTopups): a
// void cannot be undone, so a payment not recorded yet must never lapse
// into one.
func HostedPaymentUnsettledSQL(invoiceID string) string {
	return hostedCheckoutSQL(invoiceID, "")
}

// hostedCheckoutSQL is the two fragments above. recordedLapse ends a
// recorded session's block, or is empty for none.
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
