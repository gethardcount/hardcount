package credit

import (
	"context"
	"database/sql"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// SetBeforeRestoreHook installs the concurrent-resolver seam of
// ReturnCreditTx (ADR-132): f runs on the return's tx after the source blocks
// are read under the customer's credit lock and before the first restore
// write. Tests only.
func SetBeforeRestoreHook(s *PostgresStore, f func(ctx context.Context, tx *sql.Tx)) {
	s.beforeRestore = f
}

// ExpireGrantRemainderTx is expireGrantRemainderTx, for the real-Postgres
// test of its one-row check.
func (s *PostgresStore) ExpireGrantRemainderTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, grantID, currency string, remaining int64, stampAt time.Time) (domain.CreditLedgerEntry, int64, error) {
	return s.expireGrantRemainderTx(ctx, tx, tenantID, customerID, grantID, currency, remaining, stampAt)
}

// ProcessExpiry is processExpiry, for the real-Postgres test that passes a
// short limit.
func (s *Service) ProcessExpiry(ctx context.Context, grants []domain.CreditLedgerEntry, limit time.Duration) (int, []error) {
	return s.processExpiry(ctx, grants, limit)
}
