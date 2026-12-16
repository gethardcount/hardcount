package testutil

import (
	"context"
	"testing"
	"time"
)

// WaitForAdvisoryLockWaiter returns the backend waiting for its key's lock,
// not one waiting for another key's lock, and 0 once done is closed.
func TestWaitForAdvisoryLockWaiter_FindsTheWaiterByItsKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test (use -short=false)")
	}
	admin := AdminPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const mine, other = "testutil:mine", "testutil:other"
	release := HoldLock(t, admin, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0)), pg_advisory_xact_lock(hashtextextended($2, 0))`, mine, other)
	// wait starts a backend waiting for key's lock and returns its pid and a
	// channel closed when it has the lock.
	wait := func(key string) (int, chan struct{}) {
		conn, err := admin.Conn(ctx)
		if err != nil {
			t.Fatalf("conn: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		var pid int
		if err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatalf("backend pid: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
		}()
		return pid, done
	}

	otherPID, otherDone := wait(other)
	if got := WaitForAdvisoryLockWaiter(t, ctx, admin, other, otherDone); got != otherPID {
		t.Fatalf("waiter on %s = %d, want %d", other, got, otherPID)
	}
	minePID, mineDone := wait(mine)
	if got := WaitForAdvisoryLockWaiter(t, ctx, admin, mine, mineDone); got != minePID {
		t.Errorf("waiter on %s = %d, want %d, not %d (the waiter on %s)", mine, got, minePID, otherPID, other)
	}
	release()
	<-mineDone
	<-otherDone
	if got := WaitForAdvisoryLockWaiter(t, ctx, admin, mine, mineDone); got != 0 {
		t.Errorf("after the waiter got the lock: %d, want 0", got)
	}
}
