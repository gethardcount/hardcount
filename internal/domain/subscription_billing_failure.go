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

// DueInstant returns when the billing run next has work for sub: the end of
// its period, or nil when it has none. SubscriptionDueInstantSQL is the same
// in SQL.
//
// A billing failure is saved with this time. Once the work is done the time
// moves, and the failure no longer counts, without being cleared.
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

// SubscriptionBillingFailingSQL is true when the subscription aliased alias is
// failing to bill now: it is active, and its failure was saved for the time
// that is due now. The billing_* columns are not cleared when that time moves,
// so never read them without this. It is never NULL, so it can be used under
// NOT.
func SubscriptionBillingFailingSQL(alias string) string {
	return strings.ReplaceAll(
		`a.status = 'active' AND a.billing_failed_for IS NOT NULL AND a.billing_failed_for IS NOT DISTINCT FROM `,
		"a.", alias+".") + SubscriptionDueInstantSQL(alias)
}
