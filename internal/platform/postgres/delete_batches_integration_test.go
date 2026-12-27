package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/testutil"
)

// A delete in batches keeps what it deleted when its context ends, leaves a row
// another transaction holds for the next call, and keeps each batch to its size.
func TestDeleteInBatches(t *testing.T) {
	db, admin := testutil.SetupTestDB(t), testutil.AdminPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	seed := func() {
		t.Helper()
		if _, err := admin.ExecContext(ctx, `DELETE FROM login_throttle WHERE subject LIKE 'ba7c%'`); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `INSERT INTO login_throttle (subject, last_attempt_at) SELECT 'ba7c' || lpad(g::text, 60, '0'), now() FROM generate_series(1, 7) g`); err != nil {
			t.Fatal(err)
		}
	}
	left := func() (n int) {
		t.Helper()
		if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM login_throttle WHERE subject LIKE 'ba7c%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	seed()
	held, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	if _, err := held.ExecContext(ctx, `SELECT 1 FROM login_throttle WHERE subject = 'ba7c' || lpad('3', 60, '0') FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if n, err := db.DeleteInBatchesOf(ctx, 2, "login_throttle", `subject LIKE $1`, "ba7c%"); err != nil || n != 6 || left() != 1 {
		t.Errorf("deleted %d, %v, %d left; want 6 and the held row", n, err, left())
	}
	_ = held.Rollback()

	// One batch takes no more rows than its size, even when Postgres picks a
	// plan that would repeat the batch's SELECT.
	seed()
	if n, err := testutil.OpenRescanPlanDB(t).DeleteOneBatchOf(ctx, 2, "login_throttle", `subject LIKE $1`, "ba7c%"); err != nil || n != 2 || left() != 5 {
		t.Errorf("one batch of 2 deleted %d, %v, %d left; want 2 and 5 left", n, err, left())
	}

	seed()
	short, stop := context.WithTimeout(ctx, 600*time.Millisecond)
	defer stop()
	// Each batch takes 250 ms, so the third is cut.
	n, err := db.DeleteInBatchesOf(short, 2, "login_throttle", `subject LIKE $1 AND pg_sleep(0.125) IS NOT NULL`, "ba7c%")
	if err == nil || n == 0 || n >= 7 || left() != 7-n {
		t.Errorf("cut after %d, %v, %d left; want some deleted, an error, and the rest left", n, err, left())
	}
}
