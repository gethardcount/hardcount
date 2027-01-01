package tax

import "time"

// The shortest and the longest wait after a tax commit or reversal failed.
//
// Keep the longest under 24 hours, which is how long Stripe keeps an
// idempotency key. Then, if Stripe recorded the tax and its answer was lost,
// the next try still gets that answer. A later one is refused, and the
// provider looks the first transaction up (StripeTaxProvider.Commit,
// StripeTaxProvider.Reverse).
const (
	retryMinWait = time.Hour
	retryMaxWait = 12 * time.Hour
)

// NextTry returns when to try a failed tax commit or reversal again: after an
// eighth of the time since lastWrite, at least one hour and at most twelve. So
// a new fault is tried about hourly, and one of four days or more twice a day.
//
// Each run takes a fixed number of documents, of all tenants, so one that
// keeps failing must make room for others.
//
// No one counts the tries. lastWrite, when the document last changed, stands
// for when the trouble began, so any other change to it makes the wait short
// again.
func NextTry(now, lastWrite time.Time) time.Time {
	wait := now.Sub(lastWrite) / 8
	wait = max(retryMinWait, min(wait, retryMaxWait))
	return now.Add(wait)
}
