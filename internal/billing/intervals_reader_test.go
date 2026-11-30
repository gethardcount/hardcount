package billing

import (
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Unit tests for the ADR-101 segment-source seam's pure pieces.

var (
	irPS = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	irPE = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

// planStretches clips each row to the window, drops what falls outside or
// has no width, and merges touching rows on one plan. A plan change survives
// as two stretches; a gap on one plan stays two stretches.
func TestPlanStretches_ClipsDropsAndMerges(t *testing.T) {
	t1 := irPS.AddDate(0, 0, 10)
	t2 := irPS.AddDate(0, 0, 20)
	before := irPS.AddDate(0, -1, 0)
	after := irPE.AddDate(0, 0, 5)
	iv := func(plan string, start time.Time, end *time.Time) domain.PlanInterval {
		return domain.PlanInterval{PlanID: plan, StartsAt: start, EndsAt: end}
	}
	type want struct {
		plan       string
		start, end time.Time
	}
	cases := []struct {
		name string
		rows []domain.PlanInterval
		want []want
	}{
		{"open row from before the window is clipped to it",
			[]domain.PlanInterval{iv("a", before, nil)},
			[]want{{"a", irPS, irPE}}},
		{"a row sealed inside the window and its successor give two stretches",
			[]domain.PlanInterval{iv("a", before, &t1), iv("b", t1, nil)},
			[]want{{"a", irPS, t1}, {"b", t1, irPE}}},
		{"a zero-width row is dropped and its successor stays",
			[]domain.PlanInterval{iv("a", before, &t1), iv("a", t1, &t1), iv("b", t1, nil)},
			[]want{{"a", irPS, t1}, {"b", t1, irPE}}},
		{"touching rows on one plan merge",
			[]domain.PlanInterval{iv("a", before, &t1), iv("a", t1, &t2), iv("b", t2, nil)},
			[]want{{"a", irPS, t2}, {"b", t2, irPE}}},
		{"a gap on one plan keeps two stretches",
			[]domain.PlanInterval{iv("a", before, &t1), iv("a", t2, nil)},
			[]want{{"a", irPS, t1}, {"a", t2, irPE}}},
		{"a row that ends after the window is clipped to the window's end",
			[]domain.PlanInterval{iv("a", before, &after)},
			[]want{{"a", irPS, irPE}}},
		{"a row entirely after the window gives nothing",
			[]domain.PlanInterval{iv("a", after, nil)},
			nil},
	}
	for _, c := range cases {
		got := planStretches(c.rows, irPS, irPE)
		if len(got) != len(c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
			continue
		}
		for i, w := range c.want {
			if got[i].planID != w.plan || !got[i].start.Equal(w.start) || !got[i].end.Equal(w.end) {
				t.Errorf("%s: stretch %d = %+v, want %+v", c.name, i, got[i], w)
			}
		}
	}
}

func TestSetIntervalReader_Validation(t *testing.T) {
	e := &Engine{}
	mustPanic := func(fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic")
			}
		}()
		fn()
	}
	// billing_intervals is the ONLY segment source (Phase 4) — a nil
	// snapshotter can never be a legitimate configuration.
	mustPanic(func() { e.SetIntervalReader(nil) })
}
