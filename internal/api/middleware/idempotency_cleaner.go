package middleware

import (
	"context"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// IdempotencyCleaner deletes expired keys, in the shape of the scheduler's
// cleaners (billing.IdempotencyCleaner), so the scheduler does not import
// this package.
type IdempotencyCleaner struct {
	db *postgres.DB
}

// NewIdempotencyCleaner returns an IdempotencyCleaner for the keys in db.
func NewIdempotencyCleaner(db *postgres.DB) *IdempotencyCleaner {
	return &IdempotencyCleaner{db: db}
}

// Cleanup deletes the expired keys of every tenant and returns how many it
// deleted. The scheduler calls it outside any request.
func (c *IdempotencyCleaner) Cleanup(ctx context.Context) (int, error) {
	return c.db.DeleteInBatches(ctx, "idempotency_keys", `expires_at < now()`)
}
