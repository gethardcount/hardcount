package domain

import (
	"strings"
	"time"
)

// BillingFailure is why a subscription's last billing attempt failed
// (ADR-119). It is present on a read only while it describes the work that is
// due right now (see SubscriptionBillingFailingSQL). It stops nothing: every
// billing run tries the subscription again.
type BillingFailure struct {
	// LastError is a curated sentence or a generic reference to the
	// subscription id. It is never raw error text.
	LastError string    `json:"last_error"`
	FailedAt  time.Time `json:"failed_at"`
}

// DueInstant is the instant the billing run next owes work for sub: its
// period end. It is the Go form of
// SubscriptionDueInstantSQL. Nil means no work can come due.
//
// A billing-failure record is keyed to this value. Any statement that makes
// the failing work stop being due moves the due instant in that same
// statement, which voids the record with no clear.
func DueInstant(sub Subscription) *time.Time {
	if sub.CurrentBillingPeriodEnd == nil {
		return nil
	}
	t := *sub.CurrentBillingPeriodEnd
	return &t
}

// BillingDueAt reports whether sub owes work to the billing run at now: it can
// still bill (it is active) and its due instant has been reached. It is the Go
// form of what the due scans admit.
func BillingDueAt(sub Subscription, now time.Time) bool {
	if sub.Status != SubscriptionActive {
		return false
	}
	due := DueInstant(sub)
	return due != nil && !due.After(now)
}

// SubscriptionDueInstantSQL is the SQL form of DueInstant for the
// subscriptions row aliased as alias.
func SubscriptionDueInstantSQL(alias string) string {
	return alias + ".current_billing_period_end"
}

// SubscriptionBillingFailingSQL is the one predicate that says a
// subscriptions row (aliased as alias) carries a live billing-failure record:
// a subscription that can still bill, whose record was saved for the due
// instant the row has now. The three billing_* columns are not cleared
// when the due instant moves, so reading them without this predicate reads
// stale data. Every reader goes through it: the list filters and the gauges (a
// hand copy, which a test checks against this predicate).
//
// Every term is two-valued (never NULL), so the predicate is safe under NOT.
func SubscriptionBillingFailingSQL(alias string) string {
	return strings.ReplaceAll(
		`a.status = 'active' AND a.billing_failed_for IS NOT NULL AND a.billing_failed_for IS NOT DISTINCT FROM `,
		"a.", alias+".") + SubscriptionDueInstantSQL(alias)
}
