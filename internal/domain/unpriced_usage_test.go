package domain

import (
	"strings"
	"testing"
	"time"
)

// TestNewUnpricedUsageReport_Cap: a usage.unpriced event carries the first
// 100 lines, fewer when they pass 256 KiB, and its totals count every line
// and event.
func TestNewUnpricedUsageReport_Cap(t *testing.T) {
	lines := make([]UnpricedUsageLine, UnpricedReportMaxLines+1)
	for i := range lines {
		lines[i].Events = 2
	}
	r := NewUnpricedUsageReport(time.Time{}, time.Time{}, lines)
	if len(r.Lines) != UnpricedReportMaxLines || r.LinesTotal != 101 || r.EventsTotal != 202 || !r.Truncated {
		t.Errorf("101 lines: %d lines, lines_total %d, events_total %d, truncated %v; want 100, 101, 202, true",
			len(r.Lines), r.LinesTotal, r.EventsTotal, r.Truncated)
	}
	if r := NewUnpricedUsageReport(time.Time{}, time.Time{}, lines[:100]); len(r.Lines) != 100 || r.Truncated {
		t.Errorf("100 lines: %d lines, truncated %v; want 100, false", len(r.Lines), r.Truncated)
	}
	// Each line carries a 30 KiB label: 8 fit in 256 KiB.
	big := make([]UnpricedUsageLine, 10)
	for i := range big {
		big[i].Labels = map[string]any{"model": strings.Repeat("m", 30<<10)}
	}
	if r := NewUnpricedUsageReport(time.Time{}, time.Time{}, big); len(r.Lines) != 8 || r.LinesTotal != 10 || !r.Truncated {
		t.Errorf("10 lines of 30 KiB: %d lines, lines_total %d, truncated %v; want 8, 10, true", len(r.Lines), r.LinesTotal, r.Truncated)
	}
}
