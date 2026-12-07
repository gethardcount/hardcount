package domain

import (
	"testing"

	"github.com/shopspring/decimal"
)

func BenchmarkComputeAmountCents_Flat(b *testing.B) {
	rule := PriceShape{UnitAmountCents: decimal.NewFromInt(500)}
	q := decimal.NewFromInt(1000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = ComputeAmountCents(rule, q)
	}
}
