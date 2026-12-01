package testutil

import (
	"context"
	"database/sql"
	"sync"
	"testing"
)

// HoldLock opens a transaction on admin and runs lock in it, such as a SELECT
// ... FOR UPDATE. The locks stay until release is called or the test ends.
func HoldLock(t *testing.T, admin *sql.DB, lock string, args ...any) (release func()) {
	t.Helper()
	tx, err := admin.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("HoldLock: begin: %v", err)
	}
	release = sync.OnceFunc(func() { _ = tx.Rollback() })
	t.Cleanup(release)
	if _, err := tx.ExecContext(context.Background(), lock, args...); err != nil {
		t.Fatalf("HoldLock: %s: %v", lock, err)
	}
	return release
}
