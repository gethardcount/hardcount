package postgres

import "context"

// DeleteInBatchesOf is DeleteInBatches with batches of n.
func (db *DB) DeleteInBatchesOf(ctx context.Context, n int, table, where string, args ...any) (int, error) {
	return db.deleteInBatches(ctx, n, table, where, args...)
}

// DeleteOneBatchOf deletes one batch of at most n.
func (db *DB) DeleteOneBatchOf(ctx context.Context, n int, table, where string, args ...any) (int, error) {
	return db.deleteOneBatch(ctx, n, table, where, args...)
}
