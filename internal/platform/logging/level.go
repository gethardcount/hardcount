// Package logging chooses the log level of an error. It is not in
// platform/telemetry, because that would be an import cycle.
package logging

import (
	"context"
	"errors"
	"log/slog"
)

// ErrorLevel returns the level for an error from a request's work: WARN when
// the client has gone, for example after closing the tab, and ERROR for
// everything else. Operators get an alert on ERROR. The 30s time limit is an
// ERROR too, because a slow request is the server's fault. ctx must come from
// the request.
//
// A write with an Idempotency-Key goes on when its client has gone. Its ctx is
// then not cancelled, so its errors stay ERROR (middleware.Idempotency).
//
// Use it only where the harm ends with the request, such as a failed read.
// Where something is lost or half done, such as an audit row, always log
// ERROR.
func ErrorLevel(ctx context.Context, err error) slog.Level {
	if errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled) {
		return slog.LevelWarn
	}
	return slog.LevelError
}
