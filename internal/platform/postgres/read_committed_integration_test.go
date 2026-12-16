package postgres_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestBeginTx_ReadCommittedWhateverTheDefault: BeginTx opens a transaction at
// READ COMMITTED on a connection whose default is REPEATABLE READ.
func TestBeginTx_ReadCommittedWhateverTheDefault(t *testing.T) {
	pool := testutil.AdminPoolWithSettings(t, map[string]string{"default_transaction_isolation": "repeatable read"})
	ctx := context.Background()
	var def string
	if err := pool.QueryRowContext(ctx, `SHOW default_transaction_isolation`).Scan(&def); err != nil || def != "repeatable read" {
		t.Fatalf("the connection's default is %q (err %v), want repeatable read", def, err)
	}

	tx, err := postgres.NewDB(pool, 0).BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var level string
	if err := tx.QueryRowContext(ctx, `SHOW transaction_isolation`).Scan(&level); err != nil {
		t.Fatalf("read the level: %v", err)
	}
	if level != "read committed" {
		t.Errorf("transaction_isolation = %q, want read committed", level)
	}
}
