package billing

import (
	"math/rand"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The constants and functions below are the tax retry policy of the
// background reconciler (ADR-017): which tax error codes it retries
// (taxRetryableCodes), how often (maxTaxRetryAttempts) and how long it waits
// between tries (taxRetryBackoff).
//
// What other billing systems do:
//
//   Stripe:    payment retries cap at 8 attempts over ~3 weeks (its
//              Smart Retries feature). Stripe retries tax inside its own
//              backend; the invoice stays a draft until tax is resolved.
//   Recurly:   retries transient tax errors after 5min → 30min → 1h →
//              6h → 24h, at most ~10 attempts.
//   Chargebee: retries provider_outage / timeout codes only.
//   Lago:      no automatic retry; an operator retries by hand.
//
// Hardcount follows the shape of Recurly's schedule (itself Stripe's
// payment retry shape applied to tax). The 8 retries are spaced by the first
// seven waits of taxRetryBackoff: 5m + 15m + 1h + 4h + 12h + 24h + 48h =
// 3d 17h 20m (±10% jitter, and each retry runs at the first billing tick
// after its wait). So the last retry comes about 3.7 days after the first.
// An operator should know about an outage longer than that.

// maxTaxRetryAttempts is the cap on automatic tax retries; after it the
// reconciler schedules no more. The invoice then stays at
// tax_status=pending with its last tax_error_code, the invoice's
// needs-attention banner in the dashboard turns Critical, and the
// reconciler stops using provider quota. It is domain.MaxTaxRetryAttempts,
// the number the banner (invoice/attention.go) and the reconciler's query
// (ListPendingTaxRetry) also read, so they cannot disagree.
const maxTaxRetryAttempts = domain.MaxTaxRetryAttempts

// taxRetryBackoff returns the wait before the next tax retry. attempts is
// tax_retry_count before the try that just failed:
//
//	0 → 5 min
//	1 → 15 min
//	2 → 1 hour
//	3 → 4 hours
//	4 → 12 hours
//	5 → 1 day
//	6 → 2 days
//
// nextTaxRetry schedules nothing at 7 (maxTaxRetryAttempts-1), so the
// table's last entry (4 days) is never used.
//
// ±10% jitter is added to each interval so a Stripe Tax outage
// recovering at T+5min doesn't produce a thundering herd of every
// stuck invoice retrying within the same second.
func taxRetryBackoff(attempts int) time.Duration {
	schedule := []time.Duration{
		5 * time.Minute,
		15 * time.Minute,
		1 * time.Hour,
		4 * time.Hour,
		12 * time.Hour,
		24 * time.Hour,
		48 * time.Hour,
		96 * time.Hour,
	}
	idx := attempts
	if idx < 0 {
		idx = 0
	}
	if idx >= len(schedule) {
		idx = len(schedule) - 1
	}
	base := schedule[idx]
	// ±10% jitter. rand.Float64() is fine for this — we don't need
	// crypto randomness for backoff timing.
	jitter := time.Duration(float64(base) * (rand.Float64()*0.2 - 0.1))
	return base + jitter
}

// taxRetryableCodes returns the tax_error_code values the reconciler
// retries: domain.TaxRetryableErrorCodes, the list the reconciler's query
// and the invoice's needs-attention banner also read.
// provider_not_configured is on it: it fails before any call to the
// provider (so it uses no quota), and a retry fixes an invoice that was taxed
// while the Stripe account was being connected. The other codes (auth, bad
// customer data, unregistered jurisdiction) need an operator: retrying them
// uses provider quota and cannot succeed.
//
// It is a function, and returns a new slice on each call, so a caller that
// changes the slice cannot change the list for other callers.
func taxRetryableCodes() []string {
	return domain.TaxRetryableErrorCodes()
}
