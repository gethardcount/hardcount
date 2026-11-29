package billing

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// One worked case for each reason a reader now divides by a different number
// of days than before CycleDays (TestCycleDays_ComparedWithTheReaders counts
// them). Each period is one the close writes. The fee is 10000c. The comment
// on each case gives the amount before. "No stored anchor" is the legacy row
// of TestEmitBaseSegmentLine_DenominatorFromPeriodAnchor.

// The in-arrears close (R1).
func TestCycleDays_WorkedCases_InArrearsClose(t *testing.T) {
	plan := domain.Plan{Name: "Worked", BaseAmountCents: 10000, BillingInterval: domain.BillingMonthly}
	day := 24 * time.Hour
	cases := []struct {
		name       string
		start, end time.Time
		anchor     int
		split      time.Time // the change between the two segments
		want       [2]int64
	}{
		// Longer than one interval: the tenant moved from Asia/Kolkata to
		// UTC, and the close rolled the period from IST's Jan 2 boundary in
		// UTC, on anchor 2: 32 days. Before: 16/31 + 16/31 = 5161 + 5161 =
		// 10322, more than the fee.
		{"a 32-day seam billed in two 16-day segments", utcAt(2027, 1, 1, 18, 30), utcAt(2027, 2, 2, 18, 30), 2,
			utcAt(2027, 1, 1, 18, 30).Add(16 * day), [2]int64{5000, 5000}},
		// Cut short, longer than nominal: an anchor-31 period from Feb 28 cut
		// short by a swap at Mar 28 12:00 (anchor rewritten to 28) is 28.5
		// days, rounded to 29. Before: 15/28 + 14/28 = 5357 + 5000 = 10357.
		{"a cut-short period longer than a month from its own day", utcAt(2027, 2, 28, 0, 0), utcAt(2027, 3, 28, 12, 0), 28,
			utcAt(2027, 3, 15, 0, 0), [2]int64{5172, 4828}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lines []domain.InvoiceLineItem
			var subtotal int64
			for _, seg := range []baseSegment{{start: tc.start, end: tc.split, quantity: 1}, {start: tc.split, end: tc.end, quantity: 1}} {
				if err := emitBaseSegmentLine(seg, plan, domain.CyclePeriod{Start: tc.start, End: tc.end, BillingTime: domain.BillingTimeAnniversary, Loc: time.UTC, StoredAnchor: tc.anchor}, "USD", &lines, &subtotal); err != nil {
					t.Fatalf("emitBaseSegmentLine: %v", err)
				}
			}
			if len(lines) != 2 || lines[0].AmountCents != tc.want[0] || lines[1].AmountCents != tc.want[1] {
				t.Fatalf("lines = %v, want amounts %v", amounts(lines), tc.want)
			}
			if subtotal != 10000 {
				t.Errorf("subtotal = %d, want the fee, 10000", subtotal)
			}
		})
	}
}

func utcAt(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

func amounts(lines []domain.InvoiceLineItem) []int64 {
	out := make([]int64, len(lines))
	for i, li := range lines {
		out[i] = li.AmountCents
	}
	return out
}

// The in-advance close (R2), for the period it rolls.
func TestCycleDays_WorkedCases_InAdvanceClose(t *testing.T) {
	plans := map[string]domain.Plan{
		"pln": {ID: "pln", Name: "Worked", BaseAmountCents: 10000, BaseBillTiming: domain.BillInAdvance, BillingInterval: domain.BillingMonthly},
	}
	// Seam from day 29-31: the tenant moved from Asia/Kolkata to UTC, and the
	// period that closes at IST's Feb 1 boundary (Jan 31 18:30 UTC) rolls a
	// 1-day period on anchor 1. Before: one month from Jan 31 by AddDate, 31
	// days, 1/31 = 323. Now one month from the 31st, clamped: 1/28.
	sub := domain.Subscription{TenantID: "t1", BillingTime: domain.BillingTimeAnniversary, BillingAnchorDay: 1,
		Items: []domain.SubscriptionItem{{ID: "it1", PlanID: "pln", Quantity: 1}}}
	lines, err := closeBaseFeeLines(sub, nil, plans, utcAt(2027, 1, 1, 0, 0), utcAt(2027, 1, 31, 18, 30), "USD", time.UTC, false, false)
	if err != nil {
		t.Fatalf("closeBaseFeeLines: %v", err)
	}
	if len(lines) != 1 || lines[0].line.AmountCents != 357 {
		var got []int64
		for _, l := range lines {
			got = append(got, l.line.AmountCents)
		}
		t.Fatalf("in-advance base lines = %v, want one of 357 (1/28)", got)
	}
}
