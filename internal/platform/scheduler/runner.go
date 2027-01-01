// Package scheduler runs the background jobs, each at its own interval. To
// find them, search for "scheduler.Run(".
//
// A job runs only when this copy of the server gets its role (ADR-114). Run
// asks every min(interval, leader.MaxPoll), so if a copy dies, another takes
// over within LeaseTTL + MaxPoll. It also recovers a panic and logs each run.
package scheduler

import (
	"context"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
)

// heartbeatThreshold is the interval from which each run is logged at info
// level. Jobs that run more often are logged at debug level, because their
// lines would fill the log.
const heartbeatThreshold = 1 * time.Minute

// WorkFunc is the work of one run. It must return when ctx is cancelled, which
// happens with the cause leader.ErrLeaseLost when the lease is lost. It logs
// its own errors.
type WorkFunc func(ctx context.Context)

// Run runs workFn at each interval until ctx ends. It asks gate every
// min(interval, leader.MaxPoll). If the role is not due, is paused or runs
// elsewhere, nothing happens.
//
// A panic in workFn is logged with its stack, and the run counts as not
// completed, so the alert on a stuck job sees it. An error of gate is logged
// each time.
func Run(ctx context.Context, role leader.Role, interval time.Duration, gate leader.Gate, workFn WorkFunc) {
	if gate == nil {
		slog.ErrorContext(ctx, "scheduler: no leader gate wired — refusing to run an ungated singleton loop", "role", role)
		return
	}
	poll := interval
	if poll > leader.MaxPoll {
		poll = leader.MaxPoll
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	level := slog.LevelInfo
	if interval < heartbeatThreshold {
		level = slog.LevelDebug
	}

	for {
		select {
		case <-ctx.Done():
			slog.InfoContext(ctx, "scheduler stopped", "worker", role)
			return
		case <-ticker.C:
			start := time.Now()
			led, err := leadOneTick(ctx, role, interval, gate, workFn)
			if err != nil {
				slog.ErrorContext(ctx, "scheduler: leader gate error", "worker", role, "error", err)
				continue
			}
			if led {
				slog.Log(ctx, level, "scheduler tick led", "worker", role, "took", time.Since(start).Round(time.Millisecond).String())
			}
		}
	}
}

// leadOneTick asks gate once. A panic in the work is recovered here, after it
// has passed through gate.Lead, so that gate knows of it. Recovered inside the
// work, the run would count as completed, and a job that panics every time
// would look healthy.
//
// For a job that uses Panics, the logged stack ends at Repanic. The stack of
// the panic itself is on the first "step panicked; running the rest" line.
func leadOneTick(ctx context.Context, role leader.Role, interval time.Duration, gate leader.Gate, workFn WorkFunc) (led bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "scheduler panic recovered",
				"worker", role,
				"panic", r,
				"stack", string(debug.Stack()),
			)
			led, err = false, nil
		}
	}()
	// Start without a time in ctx. Each row gets its own.
	return gate.Lead(ctx, role, interval, func(ctx context.Context) { workFn(clock.WithoutInstant(ctx)) })
}
