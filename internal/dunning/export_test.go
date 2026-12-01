package dunning

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// CreateRunTx exposes createRunTx to the race tests in dunning_test: a test
// holds a run insert open on its own transaction to stand in for the
// payment-retry start racing another write.
func (s *PostgresStore) CreateRunTx(ctx context.Context, tx *sql.Tx, tenantID string, run domain.InvoiceDunningRun) (domain.InvoiceDunningRun, error) {
	return s.createRunTx(ctx, tx, tenantID, run)
}

// ProcessDueRunsWithin is ProcessDueRuns with each run limited to limit.
func (s *Service) ProcessDueRunsWithin(ctx context.Context, tenantID string, limit time.Duration) (int, []error) {
	runs, err := s.store.ListDueRuns(ctx, tenantID, s.clock.Now(ctx), 50)
	if err != nil {
		return 0, []error{err}
	}
	return s.processRunsBatch(ctx, tenantID, runs, limit)
}
