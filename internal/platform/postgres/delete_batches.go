package postgres

import (
	"context"
	"fmt"
)

// deleteBatch is how many rows DeleteInBatches deletes in one transaction: few
// enough to take well under a second.
const deleteBatch = 5000

// DeleteInBatches deletes the rows of table that where selects, in committed
// batches, until none is left or ctx ends, and returns how many it deleted. A
// backlog that takes longer than ctx is shorter the next time. A row another
// transaction holds is left for the next call, so a clean-up never waits
// behind a row a request holds. where takes args from $1; both
// are the caller's constants. It bypasses row-level security (TxBypass).
func (db *DB) DeleteInBatches(ctx context.Context, table, where string, args ...any) (int, error) {
	return db.deleteInBatches(ctx, deleteBatch, table, where, args...)
}

func (db *DB) deleteInBatches(ctx context.Context, batch int, table, where string, args ...any) (int, error) {
	total := 0
	for {
		n, err := db.deleteOneBatch(ctx, batch, table, where, args...)
		total += n
		if err != nil || n < batch {
			return total, err
		}
	}
}

func (db *DB) deleteOneBatch(ctx context.Context, batch int, table, where string, args ...any) (int, error) {
	// The WITH runs the SELECT once; a repeat would delete more than batch
	// (see claimBatch in internal/email/outbox.go).
	query := fmt.Sprintf(`
		WITH batch AS MATERIALIZED (
			SELECT ctid FROM %[1]s WHERE %[2]s LIMIT %[3]d FOR UPDATE SKIP LOCKED
		)
		DELETE FROM %[1]s WHERE ctid IN (SELECT ctid FROM batch)`, table, where, batch)
	tx, err := db.BeginTx(ctx, TxBypass, "")
	if err != nil {
		return 0, err
	}
	defer Rollback(tx)
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(n), nil
}
