package usage

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/logging"
)

// This file reads the usage no price bills (GET /v1/usage/unpriced), for the
// dashboard's Home page and for the usage.unpriced webhook. It adds up the
// events stored as no_price or not_on_plan (open_period.go).
//
// A line is one plan, one meter and one set of labels. It leaves the list
// once a price of the plan takes its labels. Usage before that price
// takes effect stays unbilled.

// UnpricedWindow is how far back the list reads, by the events' own time. It
// is the same for every customer.
const UnpricedWindow = 30 * 24 * time.Hour

// MeterPrices reads prices by meter. The pricing store implements it.
type MeterPrices interface {
	// PricesOnMeters returns every plan's prices on the meters, each in its
	// latest version, which may start only with the next period. A removed
	// price is left out.
	PricesOnMeters(ctx context.Context, tenantID string, meterIDs []string) ([]domain.PlanPrice, error)
}

// UnpricedStore reads the events no price bills. *PostgresStore implements
// it.
type UnpricedStore interface {
	// UnpricedPairs returns each plan and meter that has such an event in r.
	UnpricedPairs(ctx context.Context, tenantID string, r UnpricedRange) ([]PlanMeter, error)
	// UnpricedLines adds those events up, one line for each plan, meter and
	// set of labels. Only the labels named in keys count.
	UnpricedLines(ctx context.Context, tenantID string, r UnpricedRange, keys map[PlanMeter][]string) ([]domain.UnpricedUsageLine, error)
}

// UnpricedRange is a span of time from Since up to but not including Before;
// a zero Before is no end. It is of the events' own time, or of when they
// arrived (ingested_at) if ByArrival is set.
type UnpricedRange struct {
	Since, Before time.Time
	ByArrival     bool
}

// PlanMeter is a plan and a meter.
type PlanMeter struct{ PlanID, MeterID string }

// UnpricedList is the answer: the lines, most events first, and the start of
// the time it covers.
type UnpricedList struct {
	Since time.Time                  `json:"since"`
	Data  []domain.UnpricedUsageLine `json:"data"`
}

// Unpriced reads the usage no price bills.
type Unpriced struct {
	store  UnpricedStore
	prices MeterPrices
	clock  clock.Clock
}

// NewUnpriced returns an Unpriced. clk is the server's clock.
func NewUnpriced(store UnpricedStore, prices MeterPrices, clk clock.Clock) *Unpriced {
	return &Unpriced{store: store, prices: prices, clock: clk}
}

// List returns the account's lines of the last UnpricedWindow.
func (u *Unpriced) List(ctx context.Context, tenantID string) (UnpricedList, error) {
	since := u.clock.Now(ctx).Add(-UnpricedWindow)
	lines, err := u.lines(ctx, tenantID, UnpricedRange{Since: since})
	if err != nil {
		return UnpricedList{}, err
	}
	return UnpricedList{Since: since, Data: lines}, nil
}

// lines returns the account's lines in r, most events first, without those a
// price now takes.
func (u *Unpriced) lines(ctx context.Context, tenantID string, r UnpricedRange) ([]domain.UnpricedUsageLine, error) {
	out := []domain.UnpricedUsageLine{}
	pairs, err := u.store.UnpricedPairs(ctx, tenantID, r)
	if err != nil || len(pairs) == 0 {
		return out, err
	}
	meters := map[string]bool{}
	for _, pm := range pairs {
		meters[pm.MeterID] = true
	}
	prices, err := u.prices.PricesOnMeters(ctx, tenantID, slices.Sorted(maps.Keys(meters)))
	if err != nil {
		return nil, err
	}
	keys := make(map[PlanMeter][]string, len(pairs))
	for _, pm := range pairs {
		keys[pm] = lineKeys(pm, prices)
	}
	lines, err := u.store.UnpricedLines(ctx, tenantID, r, keys)
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		pm := PlanMeter{l.PlanID, l.MeterID}
		if takenFromNow(pm, l.Labels, prices) {
			continue
		}
		l.Reason = domain.UnpricedNotOnPlan
		if len(pricesOf(pm, prices)) > 0 {
			l.Reason = domain.UnpricedNoPrice
		}
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b domain.UnpricedUsageLine) int {
		return cmp.Or(cmp.Compare(b.Events, a.Events), a.FirstAt.Compare(b.FirstAt),
			cmp.Compare(a.PlanID, b.PlanID), cmp.Compare(a.MeterID, b.MeterID), cmp.Compare(labelsText(a.Labels), labelsText(b.Labels)))
	})
	return out, nil
}

// lineKeys returns the label names that split pm's usage into lines: the ones
// used by the plan's prices on the meter or, if it has none, by any plan's
// prices on that meter. Other labels, such as LiteLLM's team_id, are left
// out: they would split one model into a line for each team.
func lineKeys(pm PlanMeter, prices []domain.PlanPrice) []string {
	named := pricesOf(pm, prices)
	if len(named) == 0 {
		for _, p := range prices {
			if p.MeterID == pm.MeterID {
				named = append(named, p)
			}
		}
	}
	keys := map[string]bool{}
	for _, p := range named {
		for k := range p.DimensionMatch {
			keys[k] = true
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

// takenFromNow reports whether a price of the plan, in its latest version,
// takes the line's events. That version may start only with the next period.
// A label missing from the line is missing from its events too, so the answer
// is the same for each of them.
func takenFromNow(pm PlanMeter, labels map[string]any, prices []domain.PlanPrice) bool {
	for _, p := range pricesOf(pm, prices) {
		if takes(p.DimensionMatch, labels) {
			return true
		}
	}
	return false
}

// pricesOf returns the plan's prices on the meter.
func pricesOf(pm PlanMeter, prices []domain.PlanPrice) []domain.PlanPrice {
	var out []domain.PlanPrice
	for _, p := range prices {
		if p.PlanID == pm.PlanID && p.MeterID == pm.MeterID {
			out = append(out, p)
		}
	}
	return out
}

// labelsText returns labels as JSON with sorted keys, to order lines.
func labelsText(labels map[string]any) string {
	b, _ := json.Marshal(labels)
	return string(b)
}

// ServeList answers GET /v1/usage/unpriced.
func (u *Unpriced) ServeList(w http.ResponseWriter, r *http.Request) {
	list, err := u.List(r.Context(), auth.TenantID(r.Context()))
	if err != nil {
		respond.InternalError(w, r)
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "list unpriced usage", "error", err)
		return
	}
	respond.JSON(w, r, http.StatusOK, list)
}
