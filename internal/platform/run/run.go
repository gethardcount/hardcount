// Package run bounds work that a request does not bound: what goes on after the
// request or the job that started it has returned (Detach), and one row of a
// job (Limit). Each has one deadline, set where it starts, and a run inside
// another ends with it. What a run saves about work that already happened has a
// short limit of its own (Record).
//
// Only this package drops a context's cancel.
package run

import (
	"context"
	"time"
)

// RecordLimit is how long one Record may take: a short transaction, with the
// wait for a connection and for row locks.
const RecordLimit = 10 * time.Second

// endKey carries a run's end. Detach reads it, because context.WithoutCancel
// drops the deadline with the cancel.
type endKey struct{}

// endOf is limit from now, or the end of the run around ctx if that is earlier.
func endOf(ctx context.Context, limit time.Duration) time.Time {
	end := time.Now().Add(limit)
	if outer, ok := ctx.Value(endKey{}).(time.Time); ok && outer.Before(end) {
		return outer
	}
	return end
}

// Limit returns ctx ending limit from now, or with the run around it if that is
// earlier. It keeps ctx's cancel: for one row of a job, which a shutdown or a
// lost lease stops. A Detach inside it ends with it.
func Limit(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	end := endOf(ctx, limit)
	return context.WithDeadline(context.WithValue(ctx, endKey{}, end), end)
}

// Detach returns ctx with its values and without its cancel, ending limit from
// now, or with the run around it if that is earlier, so limits never add up.
func Detach(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	end := endOf(ctx, limit)
	return context.WithDeadline(context.WithValue(context.WithoutCancel(ctx), endKey{}, end), end)
}

// Record returns ctx with its values and without its cancel, for one write
// that saves what already happened: a mark, a stamp, a hold's release, an
// audit row. It has the same short limit wherever it runs, also after ctx's
// run has ended: the record's own end takes the place of the run's.
func Record(ctx context.Context) (context.Context, context.CancelFunc) {
	end := time.Now().Add(RecordLimit)
	return context.WithDeadline(context.WithValue(context.WithoutCancel(ctx), endKey{}, end), end)
}
