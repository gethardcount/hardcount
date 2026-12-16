package testutil

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// lockWaitTimeout is generous because CI runners have been measured at 2 to
// 4.7 times slower than a laptop. A passing test waits only until the
// goroutine reaches the lock.
const lockWaitTimeout = 15 * time.Second

// WaitForLockWaiter returns once a backend in the test database is waiting on
// a lock while it runs a statement whose text contains queryLike (ILIKE, so
// case does not matter). A race test calls it after starting the goroutine
// that must queue behind a lock the test holds, and before the test lets that
// lock go.
//
// Use it instead of a fixed sleep. On a slow runner, a sleep can end before
// the goroutine reaches the lock. The two sides then run one after the
// other, and the test passes without the interleaving it says it proves.
//
// admin must be able to see other sessions' queries, so pass AdminPool(t).
// Postgres keeps only the first track_activity_query_size bytes (1 KiB by
// default) of a statement in pg_stat_activity. For a long statement, match
// text near its start.
//
// If no such backend appears within 15 seconds, the test fails with "0 of 1
// backends blocked". That usually means the code under test no longer takes
// the lock the test is about, or takes a different one first.
func WaitForLockWaiter(t *testing.T, ctx context.Context, admin *sql.DB, queryLike string) {
	t.Helper()
	WaitForLockWaiters(t, ctx, admin, queryLike, 1)
}

// WaitForLockWaiters is WaitForLockWaiter for a test that sends several
// requests behind one lock: it returns once at least n backends wait.
func WaitForLockWaiters(t *testing.T, ctx context.Context, admin *sql.DB, queryLike string, n int) {
	t.Helper()
	WaitForLockWaitersOrDone(t, ctx, admin, queryLike, n)
}

// WaitForLockWaitersOrDone is WaitForLockWaiters for a race test whose
// writer may not wait at all: it also returns as soon as any channel in done
// is closed. Use it when a writer that does not queue is the bug under test.
// The test then goes on and reads that writer's result, which shows the bug,
// instead of failing here after 15 seconds with no answer.
func WaitForLockWaitersOrDone(t *testing.T, ctx context.Context, admin *sql.DB, queryLike string, n int, done ...<-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(lockWaitTimeout)
	for {
		for _, d := range done {
			select {
			case <-d:
				return
			default:
			}
		}
		var waiting int
		if err := admin.QueryRowContext(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE $1
		`, "%"+queryLike+"%").Scan(&waiting); err != nil {
			t.Fatalf("WaitForLockWaiter: read pg_stat_activity: %v", err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d backends blocked on a lock in a statement matching %q within %s", waiting, n, queryLike, lockWaitTimeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// WaitForAdvisoryLockWaiter returns the process id of the backend waiting
// for the transaction advisory lock on hashtextextended(key, 0), the way the
// code takes one with pg_advisory_xact_lock. It returns 0 as soon as done is
// closed: the code under test finished without waiting.
//
// It finds the backend by the lock's key in pg_locks, not by its statement:
// every advisory lock is taken by the same statement text, so
// WaitForLockWaiter cannot tell them apart. Postgres shows a bigint key's
// high half in classid and its low half in objid, with objsubid 1. Pass
// AdminPool(t) as admin.
//
// If no backend waits within 15 seconds, the test fails.
func WaitForAdvisoryLockWaiter(t *testing.T, ctx context.Context, admin *sql.DB, key string, done <-chan struct{}) int {
	t.Helper()
	deadline := time.Now().Add(lockWaitTimeout)
	for {
		select {
		case <-done:
			return 0
		default:
		}
		var pid int
		err := admin.QueryRowContext(ctx, `
			SELECT pid FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended($1, 0)`, key).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("WaitForAdvisoryLockWaiter: read pg_locks: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backend waited for the advisory lock on %q within %s", key, lockWaitTimeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
