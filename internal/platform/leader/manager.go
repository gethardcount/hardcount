package leader

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Executor runs single statements, each in a transaction of its own. *sql.DB
// implements it.
type Executor interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// LostFunc is called once for a run that did not complete, with the reason:
// "takeover", "paused", "released" or "heartbeat_timeout" when the lease was
// lost, and "panicked" when the work panicked. The server counts them. It may
// be nil.
type LostFunc func(role Role, reason string)

// Manager leads roles for one process.
type Manager struct {
	db       Executor
	holderID string
	onLost   LostFunc
}

// New returns a manager whose statements run on db.
func New(db Executor, onLost LostFunc) *Manager {
	return &Manager{db: db, holderID: holderID(), onLost: onLost}
}

// The statements on a lease. Each is complete in itself, so it also works
// behind a pooler. All times are the database's.
const (
	// sqlAcquire takes the role's lease for one run. It returns a row only if
	// all of these hold:
	//
	//   - The role is not paused (leader_pause()).
	//   - Nobody holds a live lease. Only this rule keeps a second copy from
	//     starting.
	//   - The last completed run ended at least one interval ago.
	//   - not_before has passed, so a run that lost its lease or panicked does
	//     not start again at once.
	//
	// When two copies try together, the second waits for the row and then
	// checks it again. If the row is missing, it is created, with a token
	// higher than any before. A role that does not exist is an error.
	sqlAcquire = `
INSERT INTO leader_leases (role, holder_token, holder_id, acquired_at, heartbeat_at, expires_at)
VALUES ($1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint, $2, now(), now(), now() + make_interval(secs => $3))
ON CONFLICT (role) DO UPDATE
   SET holder_token = leader_leases.holder_token + 1,
       holder_id    = EXCLUDED.holder_id,
       acquired_at  = now(),
       heartbeat_at = now(),
       expires_at   = now() + make_interval(secs => $3)
 WHERE leader_leases.paused_at IS NULL
   AND (leader_leases.expires_at IS NULL OR leader_leases.expires_at <= now())
   AND (leader_leases.last_tick_ended_at IS NULL
        OR leader_leases.last_tick_ended_at <= now() - make_interval(secs => $4))
   AND (leader_leases.not_before IS NULL OR leader_leases.not_before <= now())
RETURNING holder_token`

	// sqlRenew renews the lease. If it changes no row, the lease is lost:
	// taken over, released or paused. A lease that has expired can still be
	// renewed if nobody has taken it. If the statement fails, it is tried
	// again at the next beat.
	sqlRenew = `
UPDATE leader_leases
   SET heartbeat_at = now(),
       expires_at   = now() + make_interval(secs => $3)
 WHERE role = $1 AND holder_token = $2 AND holder_id IS NOT NULL`

	// sqlWhyLost finds out who has the lease now, for the log line.
	sqlWhyLost = `SELECT holder_id, holder_token, paused_by IS NOT NULL FROM leader_leases WHERE role = $1`

	// sqlRelease ends the lease after work. $3 is how the run ended:
	//
	//   - 0, completed. The role is due again after one interval.
	//   - 1, stopped by a shutdown, even if the work then panicked. The role
	//     is still due, so another copy can run it at once.
	//   - 2, the lease was lost. The role waits 60 s, or its interval if that
	//     is shorter.
	//   - 3, the work panicked. The role waits one interval. The other steps
	//     of the run were done, so an earlier run would only panic again.
	//
	// Only 0 sets last_tick_*, because leader_status and the alert on a stuck
	// job count only completed runs. If no row comes back, the lease was
	// already lost.
	sqlRelease = `
UPDATE leader_leases
   SET holder_id = NULL, acquired_at = NULL, heartbeat_at = NULL, expires_at = NULL,
       last_tick_holder   = CASE $3::int WHEN 0 THEN holder_id ELSE last_tick_holder END,
       last_tick_ended_at = CASE $3::int WHEN 0 THEN now()     ELSE last_tick_ended_at END,
       not_before         = CASE $3::int
                              WHEN 0 THEN NULL
                              WHEN 1 THEN not_before
                              WHEN 3 THEN now() + make_interval(secs => $4)
                              ELSE now() + LEAST(make_interval(secs => $4), make_interval(secs => $5))
                            END
 WHERE role = $1 AND holder_token = $2 AND holder_id IS NOT NULL`
)

// Lead implements Gate.
func (m *Manager) Lead(ctx context.Context, role Role, interval time.Duration, work func(context.Context)) (bool, error) {
	token, ok, err := m.acquire(ctx, role, interval)
	if err != nil || !ok {
		return false, err
	}

	workCtx, cancel := context.WithCancelCause(ctx)
	hb := m.startHeartbeat(role, token, cancel)

	// Release the lease also when work panics. returned is then false and the
	// run counts as failed. Counted as completed, a job that panics every time
	// would look healthy. The panic then goes on to the scheduler, which logs
	// it.
	//
	// If ctx was cancelled, its cause decides, even if the work then panicked.
	// A lost lease is released as lost. A shutdown is released as stopped, so
	// that another copy, perhaps with a fix, can run the job at once.
	returned := false
	defer func() {
		hb.stop()
		cause := context.Cause(workCtx)
		outcome := releaseCompleted
		switch {
		case errors.Is(cause, ErrLeaseLost):
			outcome = releaseLost
		case cause != nil:
			outcome = releaseInterrupted // parent cancelled: clean shutdown
		case !returned:
			outcome = releaseFailed
		}
		cancel(nil)
		m.release(role, token, interval, outcome)
		// Report each run once. If the lease was lost, that was reported
		// already, and a panic after it is only a consequence. A panic during
		// a shutdown is still reported.
		if !returned && !errors.Is(cause, ErrLeaseLost) && m.onLost != nil {
			m.onLost(role, "panicked")
		}
	}()

	work(workCtx)
	returned = true
	return true, nil
}

func (m *Manager) acquire(ctx context.Context, role Role, interval time.Duration) (token int64, ok bool, err error) {
	sctx, cancel := context.WithTimeout(ctx, StatementTimeout)
	defer cancel()
	err = m.db.QueryRowContext(sctx, sqlAcquire, string(role), m.holderID, LeaseTTL.Seconds(), interval.Seconds()).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return token, true, nil
}

// How a run ended, as $3 of sqlRelease.
const (
	releaseCompleted   = 0
	releaseInterrupted = 1
	releaseLost        = 2
	releaseFailed      = 3
)

func (m *Manager) release(role Role, token int64, interval time.Duration, outcome int) {
	rctx, cancel := context.WithTimeout(context.Background(), StatementTimeout) //nolint:forbidigo // ctx-root: the lease's own statement, when the tick's context has ended
	defer cancel()
	if _, err := m.db.ExecContext(rctx, sqlRelease, string(role), token, outcome, interval.Seconds(), interruptedCooldown.Seconds()); err != nil {
		// The lease then expires within LeaseTTL. The role is still due,
		// because last_tick_ended_at was not set.
		slog.Error("leader: release failed — lease expires on its own", "role", role, "token", token, "error", err)
	}
}

type heartbeat struct {
	done chan struct{}
	wg   sync.WaitGroup
}

func (h *heartbeat) stop() {
	close(h.done)
	h.wg.Wait()
}

// startHeartbeat renews the lease every HeartbeatEvery until it is stopped,
// also after a shutdown has begun.
//
// Before each renewal it checks how long ago the last successful one was sent.
// After AbandonAfter it cancels the work. The lease lasts at least LeaseTTL
// from that renewal, which is longer, so no other copy can have started yet.
func (m *Manager) startHeartbeat(role Role, token int64, cancel context.CancelCauseFunc) *heartbeat {
	h := &heartbeat{done: make(chan struct{})}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		lastAck := time.Now() // monotonic
		ticker := time.NewTicker(HeartbeatEvery)
		defer ticker.Stop()
		for {
			select {
			case <-h.done:
				return
			case <-ticker.C:
			}
			if time.Since(lastAck) >= AbandonAfter {
				m.lost(role, token, "heartbeat_timeout", cancel)
				return
			}
			sendAt := time.Now()
			sctx, scancel := context.WithTimeout(context.Background(), StatementTimeout) //nolint:forbidigo // ctx-root: the lease's own statement
			renewed, err := m.renew(sctx, role, token)
			scancel()
			switch {
			case renewed:
				lastAck = sendAt
			case err == nil:
				m.lost(role, token, m.whyLost(role, token), cancel)
				return
			default:
				// One failed renewal is not a loss. It is tried again at the
				// next beat, until the check above ends the run.
				slog.Warn("leader: renew failed — will retry", "role", role, "token", token, "error", err)
			}
		}
	}()
	return h
}

// renew renews the lease and reports whether this run still has it.
func (m *Manager) renew(ctx context.Context, role Role, token int64) (bool, error) {
	res, err := m.db.ExecContext(ctx, sqlRenew, string(role), token, LeaseTTL.Seconds())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (m *Manager) whyLost(role Role, token int64) string {
	sctx, cancel := context.WithTimeout(context.Background(), StatementTimeout) //nolint:forbidigo // ctx-root: the lease's own statement, when the tick's context has ended
	defer cancel()
	var holder sql.NullString
	var current int64
	var paused bool
	if err := m.db.QueryRowContext(sctx, sqlWhyLost, string(role)).Scan(&holder, &current, &paused); err != nil {
		return "takeover"
	}
	switch {
	case paused:
		return "paused"
	case current != token:
		return "takeover"
	default:
		return "released"
	}
}

func (m *Manager) lost(role Role, token int64, reason string, cancel context.CancelCauseFunc) {
	slog.Error("leader: lease lost mid-tick — cancelling the tick's work", "role", role, "token", token, "reason", reason, "holder", m.holderID)
	cancel(ErrLeaseLost)
	if m.onLost != nil {
		m.onLost(role, reason)
	}
}
