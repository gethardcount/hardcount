package usage

import (
	"slices"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

func price(plan, meter string, match map[string]string) domain.PlanPrice {
	return domain.PlanPrice{PlanID: plan, MeterID: meter, DimensionMatch: match}
}

// TestLineKeys is the rule a line of Home's list is keyed by, one case per
// branch.
//
// Mutation: read every plan's prices when the plan has its own → "own keys
// win" gains tier.
func TestLineKeys(t *testing.T) {
	ai := []domain.PlanPrice{
		price("P", "tokens", map[string]string{"model": "a", "token_type": "input"}),
		price("P", "tokens", map[string]string{"model": "a"}),
		price("Q", "tokens", map[string]string{"model": "b", "tier": "long"}),
		price("Q", "calls", map[string]string{}),
	}
	for _, c := range []struct {
		name string
		pm   PlanMeter
		want []string
	}{
		{"own keys win", PlanMeter{"P", "tokens"}, []string{"model", "token_type"}},
		{"no price on the plan: any plan's keys", PlanMeter{"R", "tokens"}, []string{"model", "tier", "token_type"}},
		{"a price with no labels names none", PlanMeter{"Q", "calls"}, nil},
		{"no plan prices the meter", PlanMeter{"P", "images"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := lineKeys(c.pm, ai); !slices.Equal(got, c.want) {
				t.Errorf("lineKeys = %v, want %v", got, c.want)
			}
		})
	}
}

// TestTakenFromNow: a line leaves the list when a price of its own plan and
// meter takes its labels, by the close's rule: every label the price names,
// with the same string.
func TestTakenFromNow(t *testing.T) {
	prices := []domain.PlanPrice{
		price("P", "tokens", map[string]string{"model": "a", "token_type": "input"}),
		price("Q", "tokens", map[string]string{"model": "b"}),
		price("P", "calls", map[string]string{"tier": "1"}),
	}
	for _, c := range []struct {
		name   string
		pm     PlanMeter
		labels map[string]any
		want   bool
	}{
		{"its plan's price takes it", PlanMeter{"P", "tokens"}, map[string]any{"model": "a", "token_type": "input"}, true},
		{"a label the price names differs", PlanMeter{"P", "tokens"}, map[string]any{"model": "a", "token_type": "output"}, false},
		{"another plan's price does not count", PlanMeter{"P", "tokens"}, map[string]any{"model": "b"}, false},
		{"a number never equals a string", PlanMeter{"P", "calls"}, map[string]any{"tier": 1.0}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := takenFromNow(c.pm, c.labels, prices); got != c.want {
				t.Errorf("takenFromNow = %v, want %v", got, c.want)
			}
		})
	}
}
