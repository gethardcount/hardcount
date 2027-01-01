package respond

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request"
)

// concurrentChangeMessage is the 409's message for API callers. It names no
// cause, no SQL and no idempotency key. The dashboard shows its own sentence
// for the code (web-v2/src/lib/errorCopy.ts).
const concurrentChangeMessage = "Another change to the same records ran at the same time, so this request stopped before it finished. Send it again."

// ConcurrentChange is the 409 concurrent_change: the change stopped, with
// nothing written, because another change to the same records committed
// while it ran, such as a cancel whose subscription changed twice while it
// was priced (ADR-139). The idempotency layer does not store a 409, so the
// client can send the same request again with the same key.
func ConcurrentChange() error {
	return errs.InvalidState(concurrentChangeMessage).WithCode("concurrent_change")
}

// ConcurrentChangeAsConflict turns two Postgres errors into a 409
// concurrent_change: a deadlock (SQLSTATE 40P01), and a wait for a lock that
// took longer than lock_timeout (55P03). Any other error comes back as it is,
// also a statement timeout (57014). The log says which of the two it was, and
// on which route.
//
// Call it only in a handler, and only where the request can safely run again
// from the start (ADR-136 lists the routes). Never call it in a service or a
// store. Their callers take errs.ErrInvalidState as harmless, such as a
// webhook that was handled before, so the work would be dropped and not tried
// again.
func ConcurrentChangeAsConflict(r *http.Request, err error) error {
	if postgres.IsLockTimeout(err) {
		slog.WarnContext(r.Context(), "request's lock wait ended at the lock limit; answering 409",
			"error", err,
			"method", r.Method,
			"path", routePattern(r),
		)
		return ConcurrentChange()
	}
	if !postgres.IsDeadlock(err) {
		return err
	}
	var detail string
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		detail = pgErr.Detail
	}
	slog.WarnContext(r.Context(), "request lost a database deadlock; answering 409",
		"error", err,
		"detail", detail,
		"method", r.Method,
		"path", routePattern(r),
	)
	return ConcurrentChange()
}

// routePattern returns the request's route pattern from its record (for
// example "/v1/api-keys/{id}/rotate"), or "" when it matched none.
func routePattern(r *http.Request) string {
	return request.Of(r.Context()).Route().Pattern
}
