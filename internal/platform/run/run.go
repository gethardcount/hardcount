// Package run bounds work that goes on after the request or the tick that
// started it has returned, such as the steps after a commit.
//
// Such a run has one deadline, set where it starts (Detach). What it saves
// about work that already happened has a short limit of its own (Record).
// Only this package drops a context's cancel.
package run

import (
	"context"
	"time"
)

// RecordLimit is how long one Record may take: a short transaction, with the
// wait for a connection and for row locks.
const RecordLimit = 10 * time.Second

// endKey carries a detached run's end. Detach reads it, because
// context.WithoutCancel drops the deadline with the cancel.
type endKey struct{}

// Detach returns ctx with its values and without its cancel, ending limit from
// now. Inside a detached run it ends with that run if that is earlier, so
// nested runs never add up.
func Detach(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	end := time.Now().Add(limit)
	if outer, ok := ctx.Value(endKey{}).(time.Time); ok && outer.Before(end) {
		end = outer
	}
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
