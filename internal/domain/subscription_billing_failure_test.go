package domain

import (
	"testing"
	"time"
)

// TestDueInstant pins the Go form of the due-instant key against the SQL
// form, the period end: a canceled subscription keeps the same instant, and a
// missing period end means nothing is due.
func TestDueInstant(t *testing.T) {
	nb := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		sub  Subscription
		want *time.Time
	}{
		{"close", Subscription{Status: SubscriptionActive, CurrentBillingPeriodEnd: &nb}, &nb},
		{"canceled", Subscription{Status: SubscriptionCanceled, CurrentBillingPeriodEnd: &nb}, &nb},
		{"nothing due", Subscription{Status: SubscriptionActive}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DueInstant(c.sub)
			if (got == nil) != (c.want == nil) || (got != nil && !got.Equal(*c.want)) {
				t.Fatalf("DueInstant = %v, want %v", got, c.want)
			}
		})
	}
}
