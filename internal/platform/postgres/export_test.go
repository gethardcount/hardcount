package postgres

import "context"

// DeleteInBatchesOf is DeleteInBatches with batches of n.
func (db *DB) DeleteInBatchesOf(ctx context.Context, n int, table, where string, args ...any) (int, error) {
	return db.deleteInBatches(ctx, n, table, where, args...)
}
