package domain

import (
	"math"
	"testing"

	"github.com/shopspring/decimal"
)

// computeInt is a test-only convenience wrapping ComputeAmountCents with
// an int64 quantity input. The production signature takes decimal.Decimal
// (fractional usage is supported); these table tests still express
// quantity as int for readability so we wrap once at the call site.
func computeInt(rule PriceShape, n int64) (int64, error) {
	return ComputeAmountCents(rule, decimal.NewFromInt(n))
}

func TestComputeAmountCents_Flat(t *testing.T) {
	rule := PriceShape{UnitAmountCents: decimal.NewFromInt(500)}

	tests := []struct {
		name    string
		qty     int64
		wantAmt int64
		wantErr bool
	}{
		{"zero quantity", 0, 0, false},
		{"positive quantity", 100, 50000, false},
		{"negative quantity", -1, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := computeInt(rule, tt.qty)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if got != tt.wantAmt {
				t.Errorf("got %d, want %d", got, tt.wantAmt)
			}
		})
	}
}

// TestComputeAmountCents_SubCentFlatRate locks the ADR-045 motivating case:
// a sub-cent-per-unit decimal rate ($3.00 / 1,000,000 tokens = 0.0003
// cents/token) prices linearly and exactly — integer cents could not.
func TestComputeAmountCents_SubCentFlatRate(t *testing.T) {
	rule := PriceShape{UnitAmountCents: decimal.RequireFromString("0.0003")}
	cases := []struct {
		qty  int64
		want int64
	}{
		{1_000_000, 300}, // 1M tokens @ $3/M = 300c
		{500_000, 150},   // exact half — no per-million block leakage
		{1, 0},           // a single token rounds to 0c (line amount), but...
		{3333, 1},        // 3333 * 0.0003 = 0.9999c -> banker's-rounds to 1c
	}
	for _, c := range cases {
		got, err := computeInt(rule, c.qty)
		if err != nil {
			t.Fatalf("qty %d: unexpected err %v", c.qty, err)
		}
		if got != c.want {
			t.Errorf("qty %d @ 0.0003c: got %dc, want %dc", c.qty, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Edge case: flat pricing — overflow, negative unit price, large quantity
// ---------------------------------------------------------------------------

func TestComputeAmountCents_Flat_NegativeUnitPrice(t *testing.T) {
	rule := PriceShape{UnitAmountCents: decimal.NewFromInt(-1)}
	_, err := computeInt(rule, 10)
	if err != errInvalidPricingConfig {
		t.Fatalf("expected errInvalidPricingConfig for negative flat price, got %v", err)
	}
}

func TestComputeAmountCents_Flat_LargeQuantityOverflowCheck(t *testing.T) {
	// Verify large quantity * unit price doesn't silently overflow.
	// With UnitAmountCents=1000 ($10) and quantity near int64 max / 1000,
	// the multiplication should still produce a valid result.
	rule := PriceShape{UnitAmountCents: decimal.NewFromInt(1000)}
	qty := int64(math.MaxInt64 / 1000) // largest safe quantity
	got, err := computeInt(rule, qty)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expected := qty * 1000
	if got != expected {
		t.Errorf("got %d, want %d", got, expected)
	}
}

func TestComputeAmountCents_Flat_OverflowDetected(t *testing.T) {
	// Pathological input: qty * unit would wrap int64. Must be rejected,
	// not silently produce a negative invoice line.
	rule := PriceShape{UnitAmountCents: decimal.NewFromInt(2)}
	_, err := computeInt(rule, math.MaxInt64)
	if err != ErrAmountOverflow {
		t.Fatalf("expected ErrAmountOverflow, got %v", err)
	}
}

func TestComputeAmountCents_Flat_ZeroUnitPrice(t *testing.T) {
	// Free tier: 0 cents per unit
	rule := PriceShape{UnitAmountCents: decimal.NewFromInt(0)}
	got, err := computeInt(rule, 999999)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 0 {
		t.Errorf("expected 0 for free tier, got %d", got)
	}
}

// A negative quantity does not bill: it is a logic error upstream.
func TestComputeAmountCents_NegativeQuantity(t *testing.T) {
	if _, err := computeInt(PriceShape{UnitAmountCents: decimal.NewFromInt(100)}, -1); err != errInvalidPricingConfig {
		t.Fatalf("negative quantity: got %v, want errInvalidPricingConfig", err)
	}
}
