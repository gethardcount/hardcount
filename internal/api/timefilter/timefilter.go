// Package timefilter reads the date filters of lists and exports, such as from
// and to. All routes take the same two forms:
//
//   - A time, such as "2026-01-01T00:00:00Z". The dashboard sends these, in
//     the tenant's time zone (ADR-010).
//   - A day, such as "2026-01-01", in UTC. As `to` it means the end of that
//     day, so the day is included.
//
// The end of a day is its last microsecond, 23:59:59.999999, because that is
// the last time that Postgres can store.
//
// Most routes include the time `to` itself: the invoice and audit lists and
// all exports. Two do not: usage events (usage.buildUsageWhere), and a
// customer's usage and margin. For a day, that makes no difference in
// practice.
package timefilter

import (
	"net/http"
	"time"

	"github.com/gethardcount/hardcount/internal/errs"
)

// ParseRange reads two query parameters, usually from and to. The audit log's
// are date_from and date_to. A missing one is the zero time. A value that
// cannot be read, or a `to` before `from`, is an errs.Invalid that names the
// parameter.
func ParseRange(r *http.Request, fromParam, toParam string) (from, to time.Time, err error) {
	if v := r.URL.Query().Get(fromParam); v != "" {
		from, err = parseOne(v, false)
		if err != nil {
			return time.Time{}, time.Time{}, errs.Invalid(fromParam, "must be RFC3339 (e.g. 2026-01-01T00:00:00Z) or YYYY-MM-DD")
		}
	}
	if v := r.URL.Query().Get(toParam); v != "" {
		to, err = parseOne(v, true)
		if err != nil {
			return time.Time{}, time.Time{}, errs.Invalid(toParam, "must be RFC3339 (e.g. 2026-12-31T23:59:59Z) or YYYY-MM-DD")
		}
	}
	// Two equal times are fine: where `to` is included, they select that one
	// moment. Where it is not, the route decides.
	if !from.IsZero() && !to.IsZero() && to.Before(from) {
		return time.Time{}, time.Time{}, errs.Invalid(toParam, "must not be before `"+fromParam+"`")
	}
	return from, to, nil
}

// parseOne reads a time, or a day. With endOfDay, a day becomes its last
// microsecond.
func parseOne(s string, endOfDay bool) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		if endOfDay {
			return time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, endOfDayNanos, time.UTC), nil
		}
		return t.UTC(), nil
	}
	return time.Time{}, errInvalidFormat
}

// endOfDayNanos is the last microsecond of a second, in nanoseconds.
// Postgres timestamptz stores microseconds, so this is the latest
// instant of a day it can hold.
const endOfDayNanos = 999_999_000

// errInvalidFormat means that a value is neither a time nor a day. ParseRange
// adds the parameter's name.
var errInvalidFormat = invalidFormatError{}

type invalidFormatError struct{}

func (invalidFormatError) Error() string { return "invalid date format" }
