package domain

import (
	"math/rand/v2"
	"testing"
	"time"
)

// Property tests for the period's date math. Its past bugs were month-end
// and zone effects: ADR-058's calendar-month overflow (Jan 31 + 1 month is
// Mar 3 in Go's AddDate, which skipped February) and ADR-091's timezone seam.
// So the generator concentrates on the dangerous inputs:
//   - days 28, 29, 30, 31, not just safe mid-month days
//   - February in leap and non-leap years
//   - zones with non-hour offsets and southern-hemisphere DST, where a
//     "day" boundary moves relative to UTC

const dateIters = 4000

func dateRand() *rand.Rand { return rand.New(rand.NewPCG(0xDA7E, 0x5EED)) }

func dateZones(t *testing.T) []*time.Location {
	names := []string{
		"UTC",
		"Asia/Kolkata",        // +05:30, non-hour offset
		"America/New_York",    // northern DST
		"Australia/Lord_Howe", // +10:30 / +11:00, half-hour DST shift
		"Pacific/Chatham",     // +12:45 / +13:45
	}
	locs := make([]*time.Location, 0, len(names))
	for _, n := range names {
		loc, err := time.LoadLocation(n)
		if err != nil {
			t.Skipf("tzdata unavailable for %s: %v", n, err)
		}
		locs = append(locs, loc)
	}
	return locs
}

// genRiskyDate returns an instant weighted toward month ends and February,
// which is where every historical bug in this area has been.
func genRiskyDate(r *rand.Rand, loc *time.Location) time.Time {
	year := 2024 + r.IntN(8) // spans leap years 2024 and 2028
	month := time.Month(r.IntN(12) + 1)
	if r.IntN(3) == 0 {
		month = time.February // over-sample February
	}
	last := time.Date(year, month+1, 1, 0, 0, 0, 0, loc).AddDate(0, 0, -1).Day()
	var day int
	if r.IntN(2) == 0 {
		day = last - r.IntN(3) // 28..31 region
		if day < 1 {
			day = 1
		}
	} else {
		day = r.IntN(last) + 1
	}
	return time.Date(year, month, day, r.IntN(24), r.IntN(60), 0, 0, loc)
}

// From any instant, the next period's end is after it, at 00:00 on the first
// of the next month in the zone. A boundary that does not advance bills the
// same period forever. ADR-058's bug was a day-31 end reaching this path:
// adding the month first overflows Jan 31 to Mar 3, which snaps to Mar 1 and
// skips February.
//
// The generator feeds risky days (29, 30, 31), not month boundaries, on
// purpose. Mutation testing caught this: an earlier draft snapped the input
// to the 1st, and reintroducing ADR-058 then survived, because from the 1st
// both orderings agree.
func TestProperty_NextBillingPeriodEnd_IsTheNextFirst(t *testing.T) {
	r := dateRand()
	for _, loc := range dateZones(t) {
		for i := 0; i < dateIters; i++ {
			start := genRiskyDate(r, loc)
			next := NextBillingPeriodEnd(start, loc)
			if !next.After(start) {
				t.Fatalf("boundary did not advance: start=%s zone=%s next=%s",
					start.Format(time.RFC3339), loc, next.Format(time.RFC3339))
			}
			if l := next.In(loc); l.Day() != 1 || l.Hour() != 0 || l.Minute() != 0 {
				t.Fatalf("boundary is not 00:00 on the 1st: start=%s zone=%s next=%s",
					start.Format(time.RFC3339), loc, l.Format(time.RFC3339))
			}
			// Landing on the 1st is not enough — it must be the 1st of the
			// NEXT month. ADR-058's bug landed on the 1st of the month AFTER
			// next (Jan 31 -> Mar 1), skipping February entirely, so an
			// assertion that only checks the day-of-month cannot see it.
			wantMonth := beginningOfMonthIn(start, loc).In(loc).AddDate(0, 1, 0).Month()
			if got := next.In(loc).Month(); got != wantMonth {
				t.Fatalf("calendar boundary skipped a month: start=%s zone=%s next=%s (month %s, want %s)",
					start.Format(time.RFC3339), loc, next.In(loc).Format(time.RFC3339), got, wantMonth)
			}
		}
	}
}
