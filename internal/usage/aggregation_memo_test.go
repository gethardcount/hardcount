package usage

import (
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
)

func TestAggregationMemo_SameAggregationRunsOnce(t *testing.T) {
	memo := &aggregationMemo{results: map[string][]domain.ClaimedUsage{}}
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	claims := []domain.UsageClaim{{PriceID: "p1", Match: map[string]string{"model": "a"}}}
	key := aggregationMemoKeyFor("ten", "cus", "mtr", claims, from, to)

	runs := 0
	query := func() ([]domain.ClaimedUsage, error) {
		runs++
		return []domain.ClaimedUsage{{PriceID: "p1", Quantity: decimal.NewFromInt(7)}}, nil
	}
	first, err := memo.through(key, query)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	// A reader that rewrites its slice must not change the next reader's.
	first[0].Quantity = decimal.NewFromInt(999)

	second, err := memo.through(key, query)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if runs != 1 {
		t.Errorf("query ran %d times, want 1", runs)
	}
	if !second[0].Quantity.Equal(decimal.NewFromInt(7)) {
		t.Errorf("second reader got quantity %s, want 7 (the first reader's edit leaked)", second[0].Quantity)
	}

	// A different window is a different aggregation.
	other := aggregationMemoKeyFor("ten", "cus", "mtr", claims, from.Add(time.Hour), to)
	if _, err := memo.through(other, query); err != nil {
		t.Fatalf("other window: %v", err)
	}
	if runs != 2 {
		t.Errorf("a different window ran the query %d times in total, want 2", runs)
	}

	// Other claims are another aggregation too.
	if k := aggregationMemoKeyFor("ten", "cus", "mtr", nil, from, to); k == key {
		t.Errorf("key %q equals the first reader's", k)
	}
}

func TestAggregationMemo_ErrorsAreNotRemembered(t *testing.T) {
	memo := &aggregationMemo{results: map[string][]domain.ClaimedUsage{}}
	boom := errors.New("connection reset")
	fail := true
	query := func() ([]domain.ClaimedUsage, error) {
		if fail {
			return nil, boom
		}
		return []domain.ClaimedUsage{}, nil
	}
	if _, err := memo.through("k", query); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the query error", err)
	}
	fail = false
	if _, err := memo.through("k", query); err != nil {
		t.Errorf("retry after a failed query returned %v, want the fresh result", err)
	}
}
