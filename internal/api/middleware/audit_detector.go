package middleware

import (
	"log/slog"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	dto "github.com/prometheus/client_model/go"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/platform/request"
)

// auditUncoveredMutations counts requests that changed something and wrote no
// audit row. The label is the route's pattern. The raw path holds IDs and
// payment tokens, and would make a series for each.
//
// Alert on any value above zero. The tests check that every route says how it
// is audited, but not that it still writes its row. This counter shows that.
var auditUncoveredMutations = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "hardcount_audit_uncovered_mutation_total",
		Help: "Successful mutating requests that produced no audit row and are not declared exempt, by route pattern. Any value > 0 is a compliance gap.",
	},
	[]string{"route"},
)

// AuditCoverage counts each POST, PUT, PATCH or DELETE that succeeded, wrote
// no audit row, did not call audit.MarkSkip and is not exempt. exempt says
// whether the route table exempts a route; it is an argument because package
// api imports this one.
//
// It only counts and never changes the answer. The change is saved, and a
// client that is told otherwise could make it again (ADR-089).
func AuditCoverage(exempt func(*http.Request) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)

			if !isMutating(r.Method) {
				return
			}
			// Only a change that succeeded needs a row, whatever the 2xx.
			status := request.Of(r.Context()).Status()
			if status < 200 || status >= 300 {
				return
			}
			// The request wrote its row, or said that it changed nothing.
			if audit.WasHandled(r.Context()) {
				return
			}

			if exempt(r) {
				return
			}

			pattern := request.Of(r.Context()).Route().Pattern
			auditUncoveredMutations.WithLabelValues(pattern).Inc()
			slog.ErrorContext(r.Context(), "UNCOVERED MUTATION — a state change committed with no audit row",
				"method", r.Method,
				"path", pattern,
				"status", status,
				"remedy", "emit the row in the business transaction (audit.Logger.LogInTx) and declare the route in internal/api/route_table.go")
		})
	}
}

func isMutating(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// AuditUncoveredMutationsByRoute returns the counter's values by route, for
// tests. It reads only this counter, because other metrics query the database.
func AuditUncoveredMutationsByRoute() map[string]float64 {
	ch := make(chan prometheus.Metric)
	go func() {
		auditUncoveredMutations.Collect(ch)
		close(ch)
	}()

	out := map[string]float64{}
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			continue
		}
		for _, l := range pb.GetLabel() {
			if l.GetName() == "route" {
				out[l.GetValue()] = pb.GetCounter().GetValue()
			}
		}
	}
	return out
}
