package billing

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// partsDay is day d of the window the parts tests price, at the hour h.
func partsDay(d, h int) time.Time {
	return time.Date(2026, 3, d, h, 0, 0, 0, time.UTC)
}

// partsEvent is one usage event of meter "m" (or "m2").
type partsEvent struct {
	meter  string
	at     time.Time
	qty    int64
	labels map[string]string
}

// eventReads answers each read from the events, as AggregateClaims does:
// each event goes to the first price of the claim order whose match its
// labels contain, the rest to PriceID "". It records each read.
type eventReads struct {
	events []partsEvent
	reads  []string
}

func (e *eventReads) AggregateClaims(_ context.Context, _, _, meterID string, claims []domain.UsageClaim, from, to time.Time) ([]domain.ClaimedUsage, error) {
	e.reads = append(e.reads, fmt.Sprintf("%s [%s, %s)", meterID, from.Format("2T15"), to.Format("2T15")))
	var prices []domain.PlanPrice
	for _, c := range claims {
		prices = append(prices, domain.PlanPrice{ID: c.PriceID, DimensionMatch: c.Match})
	}
	return e.claim(meterID, prices, usageInterval{start: from, end: to}), nil
}

func (e *eventReads) claim(meterID string, prices []domain.PlanPrice, iv usageInterval) []domain.ClaimedUsage {
	sums := map[string]decimal.Decimal{}
	for _, ev := range e.events {
		if ev.meter != meterID || ev.at.Before(iv.start) || !ev.at.Before(iv.end) {
			continue
		}
		id := claimOf(prices, ev.labels).ID
		sums[id] = sums[id].Add(decimal.NewFromInt(ev.qty))
	}
	var out []domain.ClaimedUsage
	for _, p := range prices {
		if q, ok := sums[p.ID]; ok {
			out = append(out, domain.ClaimedUsage{PriceID: p.ID, Quantity: q})
		}
	}
	if q, ok := sums[""]; ok {
		out = append(out, domain.ClaimedUsage{Quantity: q})
	}
	return out
}

// claimOf is the price of prices (in claim order) that takes an event with
// labels, or the zero price.
func claimOf(prices []domain.PlanPrice, labels map[string]string) domain.PlanPrice {
	for _, p := range prices {
		takes := true
		for k, v := range p.DimensionMatch {
			if labels[k] != v {
				takes = false
			}
		}
		if takes {
			return p
		}
	}
	return domain.PlanPrice{}
}

// fixedPrices is a PriceSource that answers one PricesFromPin for every plan.
type fixedPrices struct{ pp domain.PricesFromPin }

func (f fixedPrices) Meter(_ context.Context, _, meterID string) (domain.Meter, error) {
	return domain.Meter{ID: meterID, EventName: meterID, Unit: "unit"}, nil
}

func (f fixedPrices) PlanPrices(context.Context, string, string, Pin) (domain.PricesFromPin, error) {
	return f.pp, nil
}

// partsPrice is a price of meter with match and a rate in cents, at version
// vid. created orders prices of equal specificity.
func partsPrice(id, vid, meter string, match map[string]string, rate string, created int) domain.PlanPrice {
	if match == nil {
		match = map[string]string{}
	}
	return domain.PlanPrice{ID: id, VersionID: vid, MeterID: meter, DimensionMatch: match,
		PriceShape: domain.PriceShape{UnitAmountCents: decimal.RequireFromString(rate)},
		CreatedAt:  partsDay(1, 0).Add(time.Duration(created) * time.Second)}
}

// fromNow is a from_now version of p at at; rate "" removes the price.
func fromNow(p domain.PlanPrice, vid string, at time.Time, rate string) domain.PriceVersion {
	v := domain.PriceVersion{PlanPrice: p, ValidFrom: at, Removed: rate == ""}
	v.VersionID = vid
	if rate != "" {
		v.UnitAmountCents = decimal.RequireFromString(rate)
	}
	return v
}

// rateOneMonth rates meters "m" and "m2" over March, one window each.
func rateOneMonth(t *testing.T, pp domain.PricesFromPin, events []partsEvent) ([]ratedBucket, *eventReads) {
	t.Helper()
	reads := &eventReads{events: events}
	r := rater{prices: fixedPrices{pp: pp}, usage: reads, pin: Pin{At: partsDay(1, 0)}, tenantID: "t"}
	month := usageInterval{start: partsDay(1, 0), end: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)}
	buckets, err := r.rateUsageWindows(context.Background(), []meterWindow{
		{planID: "p", meterID: "m", iv: month}, {planID: "p", meterID: "m2", iv: month},
	})
	if err != nil {
		t.Fatalf("rate: %v", err)
	}
	return buckets, reads
}

// bucketText is a bucket as the tests compare it: the price, the version's
// rate, the quantity, the amount and the days, or the reason it is left out.
func bucketText(b ratedBucket) string {
	span := fmt.Sprintf("[%s, %s)", b.w.iv.start.Format("2T15"), b.w.iv.end.Format("2T15"))
	if !b.priced {
		return fmt.Sprintf("%s left out %s %s %s", b.w.meterID, b.agg.PriceID, b.agg.Quantity, span)
	}
	return fmt.Sprintf("%s %s@%s x%s = %d %s", b.w.meterID, b.price.ID, b.price.UnitAmountCents, b.agg.Quantity, b.amount, span)
}

// TestRateParts_BillsEachVersionItsOwnUsage: a from_now version splits its
// meter's window at its valid_from, and each version bills one line over
// the parts it was in force. A correction below zero takes from the same
// price's nearest earlier part, then the nearest later.
// Meter m2, which no version changed, keeps one read and one line.
func TestRateParts_BillsEachVersionItsOwnUsage(t *testing.T) {
	calls := partsPrice("calls", "v1", "m", nil, "1", 0)
	other := partsPrice("other", "o1", "m2", nil, "5", 0)
	images := partsPrice("images", "i1", "m", map[string]string{"kind": "image"}, "4", 1)
	m2 := []partsEvent{{meter: "m2", at: partsDay(3, 0), qty: 7}}
	cases := []struct {
		name      string
		atPin     []domain.PlanPrice
		fromNow   []domain.PriceVersion
		events    []partsEvent
		want      []string
		wantReads []string
	}{
		{
			name:    "a rate changed from now on the 10th: two lines, one per version",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "3")},
			events:  []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 20}, {meter: "m", at: partsDay(20, 0), qty: 20}, {meter: "m", at: partsDay(25, 0), qty: 10}},
			want:    []string{"m calls@1 x20 = 20 [1T00, 10T00)", "m calls@3 x30 = 90 [10T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
			wantReads: []string{
				"m [1T00, 10T00)", "m [10T00, 1T00)", "m2 [1T00, 1T00)",
			},
		},
		{
			name:    "a correction below zero takes from the nearest later part when no earlier one has usage",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "2")},
			events:  []partsEvent{{meter: "m", at: partsDay(2, 0), qty: 100}, {meter: "m", at: partsDay(5, 0), qty: -120}, {meter: "m", at: partsDay(20, 0), qty: 50}},
			want:    []string{"m calls@2 x30 = 60 [10T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:    "a later part below zero takes from the earlier one first",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "2")},
			events:  []partsEvent{{meter: "m", at: partsDay(2, 0), qty: 100}, {meter: "m", at: partsDay(12, 0), qty: -60}, {meter: "m", at: partsDay(20, 0), qty: 10}},
			want:    []string{"m calls@1 x50 = 50 [1T00, 10T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:    "a correction takes from the nearest earlier part first",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "2"), fromNow(calls, "v3", partsDay(20, 0), "3")},
			events:  []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 10}, {meter: "m", at: partsDay(15, 0), qty: 10}, {meter: "m", at: partsDay(25, 0), qty: -15}},
			want:    []string{"m calls@1 x5 = 5 [1T00, 10T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:    "a correction takes from an earlier part before a later one",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "2"), fromNow(calls, "v3", partsDay(20, 0), "3")},
			events:  []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 10}, {meter: "m", at: partsDay(15, 0), qty: -5}, {meter: "m", at: partsDay(25, 0), qty: 10}},
			want:    []string{"m calls@1 x5 = 5 [1T00, 10T00)", "m calls@3 x10 = 30 [20T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:    "two prices changed at one instant split the window once",
			atPin:   []domain.PlanPrice{images, calls, other},
			fromNow: []domain.PriceVersion{fromNow(images, "i2", partsDay(10, 0), "6"), fromNow(calls, "v2", partsDay(10, 0), "2")},
			events: []partsEvent{
				{meter: "m", at: partsDay(5, 0), qty: 6, labels: map[string]string{"kind": "image"}}, {meter: "m", at: partsDay(5, 0), qty: 3},
				{meter: "m", at: partsDay(20, 0), qty: 5, labels: map[string]string{"kind": "image"}}, {meter: "m", at: partsDay(20, 0), qty: 2},
			},
			want:      []string{"m images@4 x6 = 24 [1T00, 10T00)", "m images@6 x5 = 30 [10T00, 1T00)", "m calls@1 x3 = 3 [1T00, 10T00)", "m calls@2 x2 = 4 [10T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
			wantReads: []string{"m [1T00, 10T00)", "m [10T00, 1T00)", "m2 [1T00, 1T00)"},
		},
		{
			name:    "below zero over the whole window: left out once, as without parts",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "2")},
			events:  []partsEvent{{meter: "m", at: partsDay(2, 0), qty: 10}, {meter: "m", at: partsDay(20, 0), qty: -25}},
			want:    []string{"m left out calls -15 [1T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:    "a price added from now takes its events from then; the catch-all keeps one line",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(images, "i1", partsDay(10, 0), "4")},
			events: []partsEvent{
				{meter: "m", at: partsDay(5, 0), qty: 6, labels: map[string]string{"kind": "image"}},
				{meter: "m", at: partsDay(20, 0), qty: 5, labels: map[string]string{"kind": "image"}},
				{meter: "m", at: partsDay(21, 0), qty: 3},
			},
			want: []string{"m calls@1 x9 = 9 [1T00, 1T00)", "m images@4 x5 = 20 [10T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:    "a meter first priced from now bills from then and reads nothing before",
			atPin:   []domain.PlanPrice{other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v1", partsDay(10, 0), "2")},
			events:  []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 30}, {meter: "m", at: partsDay(20, 0), qty: 5}},
			want:    []string{"m calls@2 x5 = 10 [10T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
			wantReads: []string{
				"m [10T00, 1T00)", "m2 [1T00, 1T00)",
			},
		},
		{
			name:    "the last price removed from now: its usage after is not read",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "")},
			events:  []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 30}, {meter: "m", at: partsDay(20, 0), qty: 5}},
			want:    []string{"m calls@1 x30 = 30 [1T00, 10T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
			wantReads: []string{
				"m [1T00, 10T00)", "m2 [1T00, 1T00)",
			},
		},
		{
			name:    "a removed labelled price: its events go to the catch-all from then",
			atPin:   []domain.PlanPrice{images, calls, other},
			fromNow: []domain.PriceVersion{fromNow(images, "i2", partsDay(10, 0), "")},
			events: []partsEvent{
				{meter: "m", at: partsDay(5, 0), qty: 6, labels: map[string]string{"kind": "image"}},
				{meter: "m", at: partsDay(20, 0), qty: 5, labels: map[string]string{"kind": "image"}},
			},
			want: []string{"m images@4 x6 = 24 [1T00, 10T00)", "m calls@1 x5 = 5 [1T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:    "rates A, B, A: a line per version, so no two lines overlap",
			atPin:   []domain.PlanPrice{calls, other},
			fromNow: []domain.PriceVersion{fromNow(calls, "v2", partsDay(10, 0), "2"), fromNow(calls, "v3", partsDay(20, 0), "1")},
			events:  []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 3}, {meter: "m", at: partsDay(15, 0), qty: 4}, {meter: "m", at: partsDay(25, 0), qty: 5}},
			want:    []string{"m calls@1 x3 = 3 [1T00, 10T00)", "m calls@2 x4 = 8 [10T00, 20T00)", "m calls@1 x5 = 5 [20T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:   "corrections that take usage to exactly zero: no line",
			atPin:  []domain.PlanPrice{calls, other},
			events: []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 20}, {meter: "m", at: partsDay(20, 0), qty: -20}},
			want:   []string{"m2 other@5 x7 = 35 [1T00, 1T00)"},
		},
		{
			name:      "no from_now version: one window read and one line per price",
			atPin:     []domain.PlanPrice{calls, other},
			events:    []partsEvent{{meter: "m", at: partsDay(5, 0), qty: 20}, {meter: "m", at: partsDay(20, 0), qty: 30}},
			want:      []string{"m calls@1 x50 = 50 [1T00, 1T00)", "m2 other@5 x7 = 35 [1T00, 1T00)"},
			wantReads: []string{"m [1T00, 1T00)", "m2 [1T00, 1T00)"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pp := domain.PricesFromPin{AtPin: tc.atPin, FromNow: tc.fromNow}
			domain.ClaimOrder(pp.AtPin)
			buckets, reads := rateOneMonth(t, pp, append(tc.events, m2...))
			var got []string
			for _, b := range buckets {
				got = append(got, bucketText(b))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("buckets:\n got  %q\n want %q", got, tc.want)
			}
			if tc.wantReads != nil && !slices.Equal(reads.reads, tc.wantReads) {
				t.Errorf("reads:\n got  %q\n want %q", reads.reads, tc.wantReads)
			}
		})
	}
}

// TestRateParts_EachPriceBillsItsNet checks, over 500
// generated months of from_now changes (rate edits, adds, removals and
// adds back) and corrections: for each price, the quantity billed over its
// own parts is max(0, its net), the net of the events it takes at their own
// time; each version bills one line at its own rate, rounded once, dated
// from the version's start to its price's next version, and with no part
// below zero it bills its own events; and the usage no price takes is the
// events no price in force at their time takes. No other bucket is billed.
func TestRateParts_EachPriceBillsItsNet(t *testing.T) {
	for seed := int64(0); seed < 500; seed++ {
		rng := rand.New(rand.NewSource(seed))
		rate := func() string { return decimal.New(int64(rng.Intn(400)+1), -int32(rng.Intn(3))).String() }
		pin := []domain.PlanPrice{
			partsPrice("all", "all.0", "m", nil, rate(), 0),
			partsPrice("a", "a.0", "m", map[string]string{"model": "a"}, rate(), 1),
		}
		newB := partsPrice("b", "", "m", map[string]string{"model": "b"}, "1", 2)
		var versions []domain.PriceVersion
		at := partsDay(1, 0)
		for i, n := 0, rng.Intn(5); i < n; i++ {
			at = at.Add(time.Duration(rng.Intn(150)+1) * time.Hour)
			if !at.Before(partsDay(31, 0)) {
				break
			}
			target := []domain.PlanPrice{pin[0], pin[1], newB}[rng.Intn(3)]
			r := rate()
			if rng.Intn(4) == 0 {
				r = "" // a removal
			}
			versions = append(versions, fromNow(target, fmt.Sprintf("%s.%d", target.ID, i+1), at, r))
		}
		var events []partsEvent
		labels := []map[string]string{nil, {"model": "a"}, {"model": "b"}, {"model": "c"}}
		for i, n := 0, rng.Intn(14)+1; i < n; i++ {
			events = append(events, partsEvent{meter: "m", at: partsDay(1, 0).Add(time.Duration(rng.Intn(30*24)) * time.Hour),
				qty: int64(rng.Intn(150) - 50), labels: labels[rng.Intn(len(labels))]})
		}
		pp := domain.PricesFromPin{AtPin: pin, FromNow: versions}
		buckets, _ := rateOneMonth(t, pp, events)

		// The oracle: each event at the version of each price in force at its
		// own time (the pin's, or the latest from_now one at or before it).
		inForce := func(t time.Time) []domain.PlanPrice {
			byID := map[string]domain.PriceVersion{}
			for _, p := range pin {
				byID[p.ID] = domain.PriceVersion{PlanPrice: p}
			}
			for _, v := range versions {
				if !v.ValidFrom.After(t) {
					byID[v.ID] = v
				}
			}
			var out []domain.PlanPrice
			for _, v := range byID {
				if !v.Removed {
					out = append(out, v.PlanPrice)
				}
			}
			domain.ClaimOrder(out)
			return out
		}
		// Every version is on meter m, so each splits the window: the part of
		// an instant is how many versions start at or before it.
		partOf := func(t time.Time) int {
			n := 0
			for _, v := range versions {
				if !v.ValidFrom.After(t) {
					n++
				}
			}
			return n
		}
		net := map[string]decimal.Decimal{}
		byVersion := map[string]decimal.Decimal{}
		belowZeroPart := map[string]bool{}
		byPart := map[string]map[int]decimal.Decimal{}
		for _, ev := range events {
			prices := inForce(ev.at)
			if len(prices) == 0 {
				continue
			}
			p, q := claimOf(prices, ev.labels), decimal.NewFromInt(ev.qty)
			net[p.ID] = net[p.ID].Add(q)
			byVersion[p.VersionID] = byVersion[p.VersionID].Add(q)
			if byPart[p.ID] == nil {
				byPart[p.ID] = map[int]decimal.Decimal{}
			}
			byPart[p.ID][partOf(ev.at)] = byPart[p.ID][partOf(ev.at)].Add(q)
		}
		for id, parts := range byPart {
			for _, q := range parts {
				belowZeroPart[id] = belowZeroPart[id] || q.IsNegative()
			}
		}
		// Each version's span: from its start (the pin's from the window
		// start) to its price's next version, or the window's end.
		span := map[string]usageInterval{}
		for _, p := range append(slices.Clone(pin), newB) {
			start, vid := partsDay(1, 0), p.VersionID
			for _, v := range versions {
				if v.ID == p.ID {
					span[vid] = usageInterval{start, v.ValidFrom}
					start, vid = v.ValidFrom, v.VersionID
				}
			}
			span[vid] = usageInterval{start, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)}
		}

		billed := map[string]decimal.Decimal{}
		leftOut := map[string]decimal.Decimal{}
		lines := map[string]bool{}
		for _, b := range buckets {
			if b.w.meterID != "m" {
				continue
			}
			if !b.priced {
				leftOut[b.agg.PriceID] = leftOut[b.agg.PriceID].Add(b.agg.Quantity)
				continue
			}
			if lines[b.price.VersionID] {
				t.Fatalf("seed %d: version %s billed in two lines", seed, b.price.VersionID)
			}
			lines[b.price.VersionID] = true
			want, err := domain.ComputeAmountCents(b.price.PriceShape, b.agg.Quantity)
			if err != nil || b.amount != want || b.agg.Quantity.IsNegative() {
				t.Fatalf("seed %d: line %s: amount %d at quantity %s, want %d rounded once (%v)", seed, bucketText(b), b.amount, b.agg.Quantity, want, err)
			}
			if b.w.iv != span[b.price.VersionID] {
				t.Fatalf("seed %d: line %s, want it dated %v", seed, bucketText(b), span[b.price.VersionID])
			}
			if !belowZeroPart[b.price.ID] && !b.agg.Quantity.Equal(byVersion[b.price.VersionID]) {
				t.Fatalf("seed %d: line %s, want the %s its version took", seed, bucketText(b), byVersion[b.price.VersionID])
			}
			billed[b.price.ID] = billed[b.price.ID].Add(b.agg.Quantity)
		}
		for id := range billed {
			if _, ok := net[id]; !ok {
				t.Fatalf("seed %d: price %s billed, but took no event", seed, id)
			}
		}
		for id, q := range leftOut {
			if n, ok := net[id]; !ok || (id != "" && !n.IsNegative()) {
				t.Fatalf("seed %d: %q left out as %s, but nets %s", seed, id, q, n)
			}
		}
		for id, n := range net {
			if id == "" {
				if !leftOut[""].Equal(n) {
					t.Fatalf("seed %d: usage no price takes: left out %s, want %s", seed, leftOut[""], n)
				}
				continue
			}
			if want := decimal.Max(n, decimal.Zero); !billed[id].Equal(want) {
				t.Fatalf("seed %d: price %s billed %s, want max(0, %s)\nversions %+v\nevents %+v", seed, id, billed[id], n, versions, events)
			}
			if n.IsNegative() && !leftOut[id].Equal(n) {
				t.Fatalf("seed %d: price %s nets %s and is left out as %s", seed, id, n, leftOut[id])
			}
		}
	}
}

// TestRateParts_FinalBillReadsVersionsUntilTheCancel: a cancel's final bill
// splits at a from_now version written before the cancel and reads none
// written after it. The plan's pin reads up to the end of the subscription's
// time on the plan (Pin.Until), so a meter first priced after the cancel
// is not on the bill.
//
// Mutation: read every version to the period's end, and the meter priced on
// the 20th is read: the cancel fails, since the mock has no such meter.
func TestRateParts_FinalBillReadsVersionsUntilTheCancel(t *testing.T) {
	ps, pe := partsDay(1, 0), time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	cancelAt := partsDay(15, 0)
	pricing := callsPricing()
	calls := pricing.prices["pln_1"][0]
	calls.VersionID = "v1"
	pricing.prices["pln_1"][0] = calls
	pricing.fromNow = map[string][]domain.PriceVersion{"pln_1": {
		fromNow(calls, "v2", partsDay(10, 0), "3"),
		fromNow(partsPrice("prc_new", "n1", "mtr_new", nil, "5", 1), "n1", partsDay(20, 0), "5"),
	}}
	usage := &mockUsage{perInterval: map[string]int64{
		mockIntervalKey("mtr_calls", ps, partsDay(10, 0)):       20,
		mockIntervalKey("mtr_calls", partsDay(10, 0), cancelAt): 30,
	}}
	sub := domain.Subscription{ID: "sub_1", TenantID: "t1", CustomerID: "cus_1", Status: domain.SubscriptionActive,
		PlanID: "pln_1", CurrentBillingPeriodStart: &ps, CurrentBillingPeriodEnd: &pe}
	e := wireBaseTax(NewEngine(&mockSubs{subs: map[string]domain.Subscription{sub.ID: sub}}, usage, pricing, &mockInvoices{}, nil, &mockSettings{}, nil, nil, billingTestClock()))

	lines, subtotal, err := e.buildLineItems(context.Background(), sub, ps, cancelAt, "USD", true, unpricedUsage{})
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	var got []string
	for _, l := range lines {
		got = append(got, fmt.Sprintf("%s x%d = %d [%s, %s)", l.NominalUnitAmountDecimal, l.Quantity, l.AmountCents, l.BillingPeriodStart.Format("2T15"), l.BillingPeriodEnd.Format("2T15")))
	}
	if want := []string{"1 x20 = 20 [1T00, 10T00)", "3 x30 = 90 [10T00, 15T00)"}; !slices.Equal(got, want) || subtotal != 110 {
		t.Errorf("final bill = %q, subtotal %d; want %q, 110", got, subtotal, want)
	}
}

// TestPeriodClose_PricesAgainAfterAFromNowWriteCommits: a from_now price
// write that commits just after a bill read its prices, before the bill
// commits, makes the commit answer ErrPeriodMoved (proveFromNowTx). The next
// pass of the close prices again and bills each part at its version. A
// cancel's final bill is refused the same way. Both hold for a write that
// prices a meter the plan did not, where the stale read bills nothing.
//
// Mutation:
//   - drop the proof from commitPeriodClose, or read the plan's from_now
//     versions after pricing: the edit bills all 50 calls at 1c;
//   - prove only when the close has lines: the add bills nothing;
//   - drop the proof from writeFinalOnCancel, prove only when it writes an
//     invoice, or read the from_now versions after pricing: a final bill
//     writes with no error.
func TestPeriodClose_PricesAgainAfterAFromNowWriteCommits(t *testing.T) {
	ps, pe := partsDay(1, 0), time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	calls := perUnit("prc_calls", "mtr_calls", 1)
	calls.VersionID = "v1"
	seats := perUnit("prc_seats", "mtr_seats", 2)
	cases := []struct {
		name   string
		atPin  []domain.PlanPrice
		racing domain.PriceVersion
		want   []string
	}{
		{"an edit", []domain.PlanPrice{calls}, fromNow(calls, "v2", partsDay(10, 0), "3"),
			[]string{"1 x20 = 20 [1T00, 10T00)", "3 x30 = 90 [10T00, 1T00)"}},
		{"an add on a meter the plan did not price", nil, fromNow(seats, "v3", partsDay(10, 0), "2"),
			[]string{"2 x30 = 60 [10T00, 1T00)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pricing := callsPricing()
			pricing.meters["mtr_seats"] = domain.Meter{ID: "mtr_seats", Name: "Seats", Unit: "seats"}
			pricing.prices["pln_1"] = tc.atPin
			racing := tc.racing
			pricing.racing = &racing
			usage := &mockUsage{perInterval: map[string]int64{
				mockIntervalKey("mtr_calls", ps, partsDay(10, 0)): 20,
				mockIntervalKey("mtr_calls", partsDay(10, 0), pe): 30,
				mockIntervalKey("mtr_calls", ps, pe):              50,
				mockIntervalKey("mtr_seats", partsDay(10, 0), pe): 30,
			}}
			subs := &mockSubs{subs: map[string]domain.Subscription{"sub_1": {
				ID: "sub_1", TenantID: "t1", CustomerID: "cus_1", PlanID: "pln_1", Status: domain.SubscriptionActive,
				CurrentBillingPeriodStart: &ps, CurrentBillingPeriodEnd: &pe,
			}}, cycleUpdated: map[string]bool{}}
			invoices := &mockInvoices{}
			e := wireBaseTax(NewEngine(subs, usage, pricing, invoices, nil, &mockSettings{}, nil, nil, clock.NewFake(pe.Add(time.Second))))
			ctx := postgres.WithLivemode(context.Background(), true)

			if _, errs := e.RunCycle(ctx, 50, nil); len(errs) > 0 {
				t.Fatalf("run: %v", errs)
			}
			var got []string
			for _, l := range invoices.lineItems {
				got = append(got, fmt.Sprintf("%s x%d = %d [%s, %s)", l.NominalUnitAmountDecimal, l.Quantity, l.AmountCents, l.BillingPeriodStart.Format("2T15"), l.BillingPeriodEnd.Format("2T15")))
			}
			if len(invoices.invoices) != 1 || !slices.Equal(got, tc.want) {
				t.Errorf("close: %d invoices with lines %q, want 1 with %q", len(invoices.invoices), got, tc.want)
			}

			// A final bill priced before the write is refused when it writes.
			pricing.fromNow = nil
			pricing.racing = &racing
			canceled := partsDay(15, 0)
			cancel := domain.Subscription{ID: "sub_2", TenantID: "t1", CustomerID: "cus_1", PlanID: "pln_1", Status: domain.SubscriptionActive,
				CurrentBillingPeriodStart: &ps, CurrentBillingPeriodEnd: &pe}
			subs.subs[cancel.ID] = cancel
			usage.perInterval[mockIntervalKey("mtr_calls", ps, canceled)] = 30
			write, err := e.PriceCancelBill(ctx, cancel, canceled)
			if err != nil {
				t.Fatalf("plan the final bill: %v", err)
			}
			if _, _, err := write(ctx, nil, cancel); !errors.Is(err, subscription.ErrPeriodMoved) {
				t.Errorf("final bill priced before the write: %v, want ErrPeriodMoved", err)
			}
		})
	}
}
