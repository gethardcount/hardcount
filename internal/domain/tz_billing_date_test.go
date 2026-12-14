package domain

import (
	"testing"
	"time"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return loc
}

// The next period's end depends only on the billing timezone, not on the
// input's Location: the same instant built in UTC and scanned on an IST host
// ends its period on the same day (ADR-058). Reading the month in the
// instant's own Location gives May for the UTC value and June for the IST
// one, so their ends would be a month apart.
func TestNextBillingPeriodEnd_ProvenanceIndependent(t *testing.T) {
	ist := mustLoc(t, "Asia/Kolkata")
	// 2026-05-31 18:30 UTC is 2026-06-01 00:00 IST.
	inst := time.Date(2026, 5, 31, 18, 30, 0, 0, time.UTC)
	want := time.Date(2026, 7, 1, 0, 0, 0, 0, ist).UTC()
	for _, in := range []time.Time{inst, inst.In(ist)} {
		if got := NextBillingPeriodEnd(in, ist); !got.Equal(want) {
			t.Errorf("from %s: %s, want %s", in, got, want)
		}
	}
	// In UTC the same instant is May 31, so its period ends Jun 1: the zone
	// is what decides.
	if got := NextBillingPeriodEnd(inst, time.UTC); got.Equal(want) {
		t.Error("the UTC result matched the IST one: the instant no longer tells the zones apart")
	}
}

// Under a non-UTC zone, a period ending on the 1st is followed by a calendar
// month, and one ending mid-month (an earlier release's anniversary or yearly
// period) by a short one to the next 1st.
func TestNextBillingPeriodEnd_TenantTZAnchored(t *testing.T) {
	ist := mustLoc(t, "Asia/Kolkata")
	for _, c := range []struct {
		name            string
		periodEnd, want time.Time
	}{
		// A Jan 31 end rolls to Feb 1, not to Mar 1 (ADR-058's February skip).
		{"Jan 31 -> Feb 1", time.Date(2026, 1, 31, 0, 0, 0, 0, ist), time.Date(2026, 2, 1, 0, 0, 0, 0, ist)},
		{"Feb 1 -> Mar 1", time.Date(2026, 2, 1, 0, 0, 0, 0, ist), time.Date(2026, 3, 1, 0, 0, 0, 0, ist)},
		{"Jun 15 -> Jul 1", time.Date(2026, 6, 15, 0, 0, 0, 0, ist), time.Date(2026, 7, 1, 0, 0, 0, 0, ist)},
		{"Dec 15 -> Jan 1", time.Date(2026, 12, 15, 0, 0, 0, 0, ist), time.Date(2027, 1, 1, 0, 0, 0, 0, ist)},
	} {
		if got := NextBillingPeriodEnd(c.periodEnd.UTC(), ist); !got.Equal(c.want.UTC()) {
			t.Errorf("%s: got %s, want %s", c.name, got.In(ist), c.want)
		}
	}
}

// TestFormatInclusivePeriod: a period shows its start's day and the day of its
// last millisecond, in the zone given. An end at midnight shows the day before;
// any other end shows its own day. The same instants read in another zone show
// other days.
func TestFormatInclusivePeriod(t *testing.T) {
	ist := mustLoc(t, "Asia/Kolkata")
	// Period [Jun 1 00:00 IST, Jul 1 00:00 IST) — stored end = 2026-06-30 18:30 UTC.
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, ist).UTC()
	end := time.Date(2026, 7, 1, 0, 0, 0, 0, ist).UTC()

	if got := FormatInclusivePeriod(start, end, ist); got != "Jun 1, 2026 – Jun 30, 2026" {
		t.Errorf("IST inclusive period = %q, want \"Jun 1, 2026 – Jun 30, 2026\"", got)
	}
	// The same instants read in UTC: May 31 18:30 to Jun 30 18:30.
	if got := FormatInclusivePeriod(start, end, time.UTC); got != "May 31, 2026 – Jun 30, 2026" {
		t.Errorf("UTC inclusive period = %q, want \"May 31, 2026 – Jun 30, 2026\"", got)
	}
	// One-off / no-period invoice (start == end): omit entirely.
	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	if got := FormatInclusivePeriod(now, now, ist); got != "" {
		t.Errorf("one-off period = %q, want \"\" (omit)", got)
	}
	// Single covered day [Jun 1 00:00, Jun 2 00:00) IST → "Jun 1 – Jun 1".
	d1 := time.Date(2026, 6, 1, 0, 0, 0, 0, ist).UTC()
	d2 := time.Date(2026, 6, 2, 0, 0, 0, 0, ist).UTC()
	if got := FormatInclusivePeriod(d1, d2, ist); got != "Jun 1, 2026 – Jun 1, 2026" {
		t.Errorf("single-day period = %q, want \"Jun 1, 2026 – Jun 1, 2026\"", got)
	}
	// A cancel at 14:00 on Jun 14 billed usage of Jun 14: the period shows it.
	cancel := time.Date(2026, 6, 14, 14, 0, 0, 0, ist).UTC()
	if got := FormatInclusivePeriod(start, cancel, ist); got != "Jun 1, 2026 – Jun 14, 2026" {
		t.Errorf("period ended at 14:00 = %q, want \"Jun 1, 2026 – Jun 14, 2026\"", got)
	}
	// West of UTC, the last day is read in the zone too: Nov 30, not Dec 1.
	ny := mustLoc(t, "America/New_York")
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, ny).UTC()
	dec := time.Date(2026, 12, 1, 0, 0, 0, 0, ny).UTC()
	if got := FormatInclusivePeriod(nov, dec, ny); got != "Nov 1, 2026 – Nov 30, 2026" {
		t.Errorf("New York period = %q, want \"Nov 1, 2026 – Nov 30, 2026\"", got)
	}
	// A period shorter than a millisecond still ends on its start's day.
	if got := FormatInclusivePeriod(start, start.Add(500*time.Microsecond), ist); got != "Jun 1, 2026 – Jun 1, 2026" {
		t.Errorf("sub-millisecond period = %q, want \"Jun 1, 2026 – Jun 1, 2026\"", got)
	}
	// Started and ended the same day.
	s := time.Date(2026, 6, 1, 9, 0, 0, 0, ist).UTC()
	e := time.Date(2026, 6, 1, 18, 0, 0, 0, ist).UTC()
	if got := FormatInclusivePeriod(s, e, ist); got != "Jun 1, 2026 – Jun 1, 2026" {
		t.Errorf("same-day period = %q, want \"Jun 1, 2026 – Jun 1, 2026\"", got)
	}
	// Cairo's clock skips from 00:00 to 01:00 on Apr 24, 2026, so that day
	// starts at 01:00: a period ending then shows Apr 23.
	cairo := mustLoc(t, "Africa/Cairo")
	dayStart := time.Date(2026, 4, 23, 22, 0, 0, 0, time.UTC)
	if got := FormatInclusivePeriod(dayStart.AddDate(0, -1, 0), dayStart, cairo); got != "Mar 24, 2026 – Apr 23, 2026" {
		t.Errorf("period ended at the start of Apr 24 in Cairo = %q, want \"Mar 24, 2026 – Apr 23, 2026\"", got)
	}
}
