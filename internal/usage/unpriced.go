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

// Home's list of usage no price bills (GET /v1/usage/unpriced). It reads the
// rows ingest stored as no_price or not_on_plan (open_period.go) in the last
// 30 days, and sums them into lines:
//   - a line is one plan, one meter and the labels the meter's prices name
//     (lineKeys);
//   - a line leaves the list once a price of the plan, as it stands from now
//     on, takes its labels (takenFromNow). The usage before that stays
//     unbilled: adding the price is the seller's choice of when to start.

// UnpricedWindow is how far back the list reads, by the events' own time.
// One window for every customer, not each customer's own period: it is one
// index range (idx_usage_events_unpriced), and the card says it in one
// sentence.
const UnpricedWindow = 30 * 24 * time.Hour

// MeterPrices reads the prices on the listed meters: they give each line
// its labels, and say which lines a price now takes. Implemented by the
// pricing store.
type MeterPrices interface {
	// PricesOnMeters returns every price of any plan on the meters, each as
	// it stands from now on: its latest version, in force now or from the
	// next period. A price whose latest version removes it is left out.
	PricesOnMeters(ctx context.Context, tenantID string, meterIDs []string) ([]domain.PlanPrice, error)
}

// UnpricedStore reads the flagged rows (PostgresStore implements it).
type UnpricedStore interface {
	// UnpricedPairs returns each plan and meter that has a row flagged
	// no_price or not_on_plan in r.
	UnpricedPairs(ctx context.Context, tenantID string, r UnpricedRange) ([]PlanMeter, error)
	// UnpricedLines sums those rows into one line per plan, meter and the
	// labels of keys[plan and meter] that the row carries.
	UnpricedLines(ctx context.Context, tenantID string, r UnpricedRange, keys map[PlanMeter][]string) ([]domain.UnpricedUsageLine, error)
}

// UnpricedRange is the flagged rows a read takes: those whose event time,
// or arrival time (ingested_at) when ByArrival, is at or after Since and
// before Before. A zero Before is no end. Home's list reads by event time;
// the hourly report by arrival.
type UnpricedRange struct {
	Since, Before time.Time
	ByArrival     bool
}

// PlanMeter is a plan and a meter.
type PlanMeter struct{ PlanID, MeterID string }

// UnpricedList is the list: its lines, most events first, and Since, the
// start of the window.
type UnpricedList struct {
	Since time.Time                  `json:"since"`
	Data  []domain.UnpricedUsageLine `json:"data"`
}

// Unpriced reads the list.
type Unpriced struct {
	store  UnpricedStore
	prices MeterPrices
	clock  clock.Clock
}

// NewUnpriced returns the list's reader. clk is the server's clock: the
// window ends at the request's instant.
func NewUnpriced(store UnpricedStore, prices MeterPrices, clk clock.Clock) *Unpriced {
	return &Unpriced{store: store, prices: prices, clock: clk}
}

// List reads the account's list in the request's mode.
func (u *Unpriced) List(ctx context.Context, tenantID string) (UnpricedList, error) {
	since := u.clock.Now(ctx).Add(-UnpricedWindow)
	lines, err := u.lines(ctx, tenantID, UnpricedRange{Since: since})
	if err != nil {
		return UnpricedList{}, err
	}
	return UnpricedList{Since: since, Data: lines}, nil
}

// lines sums the account's rows in r into lines, in the ctx's mode, most
// events first, leaving out those a price now takes. It reads the plans and
// meters with flagged rows, then every price on those meters, then sums the
// rows by the keys those prices name.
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

// lineKeys is the label keys a line of pm is keyed by: those the plan's
// prices on the meter name, or, when the plan has none on it, those any
// plan's prices on it name. Sorted. None: one line for the plan and meter.
//
// An event carries more labels than any price names (LiteLLM sends team_id
// and tags), and grouping by all of them would split one model by team.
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

// takenFromNow reports whether a price of pm's plan on its meter, as it
// stands from now on, takes the line's events (takes, the close's rule).
// The line is keyed by every label the plan's prices name, so a label
// missing from labels was missing from the events too: takes answers for
// labels as it would for each event.
func takenFromNow(pm PlanMeter, labels map[string]any, prices []domain.PlanPrice) bool {
	for _, p := range pricesOf(pm, prices) {
		if takes(p.DimensionMatch, labels) {
			return true
		}
	}
	return false
}

// pricesOf is the prices of pm's plan on pm's meter.
func pricesOf(pm PlanMeter, prices []domain.PlanPrice) []domain.PlanPrice {
	var out []domain.PlanPrice
	for _, p := range prices {
		if p.PlanID == pm.PlanID && p.MeterID == pm.MeterID {
			out = append(out, p)
		}
	}
	return out
}

// labelsText is labels as JSON, keys sorted: the list's last order key.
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
