package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// aggregationMemo remembers AggregateClaims results for one request, so two
// readers that ask for the same sum read the usage events once.
//
// The public cost dashboard needs it: this period's usage
// (CustomerUsageService) and the estimated remaining credit
// (billing.Engine.LiveCreditBalance) both sum the same meter over the same
// period, and that sum is the slow part of the page. The two are in different
// packages, so the memo travels on ctx.
//
// Never keep one longer than a request: it does not see usage that arrives
// later. It is not safe for concurrent use; the readers of one request run
// one after the other.
type aggregationMemo struct {
	results map[string][]domain.ClaimedUsage
}

type aggregationMemoKey struct{}

// withAggregationMemo returns ctx carrying a new memo.
func withAggregationMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, aggregationMemoKey{}, &aggregationMemo{results: map[string][]domain.ClaimedUsage{}})
}

// through returns the remembered result for key, or runs query and remembers
// its result. An error is not remembered. It copies results, so a caller that
// changes its slice does not change what the next one gets.
func (m *aggregationMemo) through(key string, query func() ([]domain.ClaimedUsage, error)) ([]domain.ClaimedUsage, error) {
	if got, ok := m.results[key]; ok {
		return slices.Clone(got), nil
	}

	got, err := query()
	if err != nil {
		return nil, err
	}
	m.results[key] = slices.Clone(got)
	return got, nil
}

// aggregationMemoKeyFor is the key of a result: everything that decides it,
// the claims included.
func aggregationMemoKeyFor(tenantID, customerID, meterID string, claims []domain.UsageClaim, from, to time.Time) string {
	c, err := json.Marshal(claims)
	if err != nil {
		// Claims that cannot be encoded make the query fail too. Use a key
		// nothing else has, so no result is shared.
		c = []byte(fmt.Sprintf("unkeyable:%p", &claims))
	}
	return fmt.Sprintf("%s|%s|%s|%d|%d|%s", tenantID, customerID, meterID, from.UnixNano(), to.UnixNano(), c)
}
