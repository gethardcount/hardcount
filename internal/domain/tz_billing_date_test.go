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

// TestFormatInclusivePeriod pins the inclusive last-day display (ADR-058
// follow-up): the exclusive period_end is shown as the previous CALENDAR day in
// the tenant TZ — NOT a 24h instant subtraction (which mis-lands across DST /
// non-midnight ends), and tenant-TZ-anchored so an offset tenant and a UTC
// tenant legitimately differ on the same instant.
func TestFormatInclusivePeriod(t *testing.T) {
	ist := mustLoc(t, "Asia/Kolkata")
	// Period [Jun 1 00:00 IST, Jul 1 00:00 IST) — stored end = 2026-06-30 18:30 UTC.
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, ist).UTC()
	end := time.Date(2026, 7, 1, 0, 0, 0, 0, ist).UTC()

	if got := FormatInclusivePeriod(start, end, ist); got != "Jun 1, 2026 – Jun 30, 2026" {
		t.Errorf("IST inclusive period = %q, want \"Jun 1, 2026 – Jun 30, 2026\"", got)
	}
	// Same instants under a UTC tenant: start civil = May 31 18:30 (snap May 31),
	// end civil = Jun 30 18:30 (snap Jun 30, minus one = Jun 29).
	if got := FormatInclusivePeriod(start, end, time.UTC); got != "May 31, 2026 – Jun 29, 2026" {
		t.Errorf("UTC inclusive period = %q, want \"May 31, 2026 – Jun 29, 2026\" (tenant-TZ-anchored divergence)", got)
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
	// Sub-day stub (start != end but < 1 day) must clamp, never invert.
	s := time.Date(2026, 6, 1, 9, 0, 0, 0, ist).UTC()
	e := time.Date(2026, 6, 1, 18, 0, 0, 0, ist).UTC()
	if got := FormatInclusivePeriod(s, e, ist); got != "Jun 1, 2026 – Jun 1, 2026" {
		t.Errorf("sub-day stub = %q, want clamped \"Jun 1, 2026 – Jun 1, 2026\" (no inversion)", got)
	}
}
