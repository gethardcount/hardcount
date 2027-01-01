package api

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"github.com/gethardcount/hardcount/internal/api/respond"
)

// refuseUnknownQuery answers 422 to a request with a query parameter that its
// route does not take (routeDecl.query). Otherwise a misspelled filter would
// be ignored, and the list would look filtered. The error names the first such
// parameter in sorted order, so that the same request always gets the same
// answer.
//
// A query string that cannot be parsed is refused too, because Go would drop
// the parts it cannot read. A request that no route serves passes, so that the
// router answers 404 or 405.
//
// It runs after the caller check, so that someone who is not signed in does
// not learn which routes exist. It runs before Idempotency, so that a refused
// request does not use up its key.
func refuseUnknownQuery(next http.Handler) http.Handler {
	return queryChecked{next: next}
}

// queryChecked runs next once the request's query parameters pass;
// refuseUnknownQuery makes it and has the rule.
type queryChecked struct {
	next http.Handler
}

func (h queryChecked) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d, ok := routeTable[routeKeyOf(r.Context())]
	if ok && !d.anyQuery {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			respond.Validation(w, r, "the query string could not be read: check its escapes, and separate parameters with &")
			return
		}
		if name, unknown := firstUnknownQuery(q, d.query); unknown {
			respond.ValidationField(w, r, name, fmt.Sprintf("unknown query parameter %q", name))
			return
		}
	}
	h.next.ServeHTTP(w, r)
}

// firstUnknownQuery is the first name in q, in sorted order, that takes does
// not list.
func firstUnknownQuery(q url.Values, takes []string) (string, bool) {
	for _, name := range slices.Sorted(maps.Keys(q)) {
		if !slices.Contains(takes, name) {
			return name, true
		}
	}
	return "", false
}
