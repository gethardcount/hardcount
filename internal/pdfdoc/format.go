package pdfdoc

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/signintech/gopdf"

	"github.com/gethardcount/hardcount/internal/pdffonts"
)

// currencySymbols maps an ISO currency code to the symbol a PDF prints
// before an amount. Every symbol must have a glyph in the embedded font
// (internal/pdffonts), or the amount prints with no currency mark. THB
// prints as "THB " because the font has no ฿ (U+0E3F).
var currencySymbols = map[string]string{
	"USD": "$", "EUR": "€", "GBP": "£", "JPY": "¥", "CNY": "¥",
	"INR": "₹", "BRL": "R$", "CAD": "CA$", "AUD": "A$", "CHF": "CHF ",
	"SGD": "S$", "HKD": "HK$", "NZD": "NZ$", "MXN": "MX$",
	"KRW": "₩", "ZAR": "R", "PLN": "zł", "AED": "AED ", "SAR": "SAR ",
	"THB": "THB ", "MYR": "RM ", "IDR": "Rp ", "PHP": "₱", "VND": "₫",
}

// CurrencySymbol returns the symbol printed before an amount in an ISO
// currency. The lookup ignores letter case. An unmapped code prints as
// given plus a space ("sek" is "sek "); an empty code prints "$".
func CurrencySymbol(currency string) string {
	if sym, ok := currencySymbols[strings.ToUpper(currency)]; ok {
		return sym
	}
	if currency != "" {
		return currency + " "
	}
	return "$"
}

// FormatCents prints whole cents as an amount after symbol, with thousands
// separators: 123456 with "€" is "€1,234.56", -50 with "$" is "-$0.50". An
// empty symbol prints the bare number. The symbol is a parameter, not
// package state, so concurrent renders in different currencies cannot mix
// symbols.
func FormatCents(symbol string, cents int64) string {
	if cents == 0 {
		return symbol + "0.00"
	}
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	dollars := cents / 100
	remainder := cents % 100
	return fmt.Sprintf("%s%s%s.%02d", sign, symbol, FormatNumber(dollars), remainder)
}

// FormatNumber prints n with a comma every three digits: 1500 is "1,500".
func FormatNumber(n int64) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var result []byte
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			result = append(result, ',')
		}
		result = append(result, byte(c))
	}
	return string(result)
}

// FormatTaxRate prints a tax-rate percent with up to the 4 decimals of the
// stored NUMERIC(7,4) rate, trailing zeros trimmed: 8.8750 is "8.875",
// 13.875 is "13.875", 18 is "18".
func FormatTaxRate(rate float64) string {
	s := strconv.FormatFloat(rate, 'f', 4, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

// CityStatePostal joins an address's "City, State Postal" line, leaving
// out the parts that are empty.
func CityStatePostal(city, state, postal string) string {
	line := city
	if state != "" {
		if line != "" {
			line += ", "
		}
		line += state
	}
	if postal != "" {
		if line != "" {
			line += " "
		}
		line += postal
	}
	return line
}

// StampPageNumbers prints "Page N of M" at the foot of every page, right
// aligned to x+width at y. It runs once the document is complete, because M
// is known only then. A one-page document gets no number. Call it last: it
// leaves the font, text color and current page changed.
func StampPageNumbers(pdf *gopdf.GoPdf, x, width, y float64) error {
	n := pdf.GetNumberOfPages()
	if n < 2 {
		return nil
	}
	if err := pdf.SetFont(pdffonts.FamilyRegular, "", 8); err != nil {
		return fmt.Errorf("render pdf: page numbers: %w", err)
	}
	pdf.SetTextColor(150, 150, 150)
	for i := 1; i <= n; i++ {
		if err := pdf.SetPage(i); err != nil {
			return fmt.Errorf("render pdf: page %d of %d: %w", i, n, err)
		}
		label := fmt.Sprintf("Page %d of %d", i, n)
		tw, err := pdf.MeasureTextWidth(label)
		if err != nil {
			return fmt.Errorf("render pdf: page numbers: %w", err)
		}
		pdf.SetXY(x+width-tw, y)
		if err := pdf.Cell(nil, label); err != nil {
			return fmt.Errorf("render pdf: page numbers: %w", err)
		}
	}
	return nil
}
