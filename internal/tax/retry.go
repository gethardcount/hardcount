package tax

import "time"

// Bounds of the wait after a tax commit or reversal fails in its sweep. The
// longest wait stays under the 24 hours Stripe keeps an idempotency key: a
// commit or reversal whose answer was lost (Stripe recorded it, Hardcount saw
// a timeout) is then normally retried while Stripe still replays the original
// answer. A retry that comes later can be refused by Stripe naming the
// existing transaction, which the provider then adopts
// (StripeTaxProvider.Commit, StripeTaxProvider.Reverse).
const (
	retryMinWait = time.Hour
	retryMaxWait = 12 * time.Hour
)

// NextTry is when a tax commit or reversal that just failed is tried again:
// after an eighth of the time since the document's last write, no less than an
// hour and no more than twelve. A fault a few hours old is retried about
// hourly; one that has lasted four days or more, twice a day. The sweeps'
// lists hold documents of every tenant and take a fixed number per run, so a
// failing document has to give way to the others.
//
// The document's last write stands in for "how long this has been failing":
// there is no attempt count for this work. Any other write to the document (a
// payment, a credit) resets it, and the wait starts short again.
func NextTry(now, lastWrite time.Time) time.Time {
	wait := now.Sub(lastWrite) / 8
	wait = max(retryMinWait, min(wait, retryMaxWait))
	return now.Add(wait)
}
