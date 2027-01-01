package domain

import (
	"math"
	"strconv"
	"strings"

	"github.com/gethardcount/hardcount/internal/platform/money"
)

// MulCents multiplies two amounts that are not negative. It returns
// ErrAmountOverflow when the result does not fit. Go's own arithmetic would
// give a negative total without an error, and that would pass a check like
// "not more than the invoice".
func MulCents(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, ErrAmountOverflow
	}
	if a != 0 && b > math.MaxInt64/a {
		return 0, ErrAmountOverflow
	}
	return a * b, nil
}

// AddCents adds two amounts that are not negative, and returns
// ErrAmountOverflow when the result does not fit.
func AddCents(a, b int64) (int64, error) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, ErrAmountOverflow
	}
	return a + b, nil
}

// SumCents adds two amounts of any sign, and returns ErrAmountOverflow when
// the result does not fit.
func SumCents(a, b int64) (int64, error) {
	c, ok := money.Add(a, b)
	if !ok {
		return 0, ErrAmountOverflow
	}
	return c, nil
}

// FormatMoneyMinor returns an amount as text for an operator: 10000000 and
// "usd" give "100,000.00 USD".
//
//   - It writes the currency's code. A fixed "$" would be wrong for a tenant
//     who bills in another one.
//   - It uses whole numbers only. A float is not exact for very large amounts.
//   - It separates thousands, because people misread "10000000.00".
//
// It takes the amount as hundredths. Currencies without them, such as JPY, are
// refused (ValidateCurrency); to allow one, change this too.
func FormatMoneyMinor(cents int64, currency string) string {
	code := strings.ToUpper(strings.TrimSpace(currency))

	neg := cents < 0
	// Negate as uint64, because -math.MinInt64 does not fit in an int64.
	var abs uint64
	if neg {
		abs = uint64(-(cents + 1)) + 1
	} else {
		abs = uint64(cents)
	}

	whole := strconv.FormatUint(abs/100, 10)
	frac := abs % 100

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	// Group the integer part in threes from the right.
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	b.WriteByte('.')
	if frac < 10 {
		b.WriteByte('0')
	}
	b.WriteString(strconv.FormatUint(frac, 10))

	if code != "" {
		b.WriteByte(' ')
		b.WriteString(code)
	}
	return b.String()
}
