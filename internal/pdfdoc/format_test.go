package pdfdoc

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// TestFormatTaxRate checks a rate prints with up to 4 decimals, trailing
// zeros trimmed.
func TestFormatTaxRate(t *testing.T) {
	cases := []struct {
		rate float64
		want string
	}{
		{8.875, "8.875"},   // New York City
		{8.8750, "8.875"},  // stored with 4 decimals, trailing zero trimmed
		{18, "18"},         // whole percent, no decimal point
		{9.975, "9.975"},   // Quebec, 3 decimals
		{13.875, "13.875"}, // 10 or more, 3 decimals
		{7.25, "7.25"},
		{8.8, "8.8"},
		{0, "0"},
	}
	for _, c := range cases {
		if got := FormatTaxRate(c.rate); got != c.want {
			t.Errorf("FormatTaxRate(%v) = %q, want %q", c.rate, got, c.want)
		}
	}
}

// TestFormatCents checks the thousands separator, the minus before the
// symbol, and zero as "0.00".
func TestFormatCents(t *testing.T) {
	if got := FormatCents("€", 123456); got != "€1,234.56" {
		t.Errorf("EUR: got %q", got)
	}
	if got := FormatCents("$", -50); got != "-$0.50" {
		t.Errorf("negative: got %q", got)
	}
	if got := FormatCents("SEK ", 0); got != "SEK 0.00" {
		t.Errorf("zero: got %q", got)
	}
}

// TestCurrencySymbol_Unmapped: a code with no symbol prints as given plus a
// space.
func TestCurrencySymbol_Unmapped(t *testing.T) {
	if got := CurrencySymbol("sek"); got != "sek " {
		t.Errorf("got %q", got)
	}
}

// TestCurrencySymbols_HaveGlyphs: a symbol the embedded font cannot draw
// prints as nothing, so the amount loses its currency.
func TestCurrencySymbols_HaveGlyphs(t *testing.T) {
	for code, sym := range currencySymbols {
		if missing := pdftest.MissingGlyphs(t, sym); len(missing) > 0 {
			t.Errorf("%s symbol %q: the PDF font has no glyph for %q", code, sym, missing)
		}
	}
}
