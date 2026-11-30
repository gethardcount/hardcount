package migrate

import (
	"context"
	"database/sql"
	_ "embed" // the baseline file
	"errors"

	"github.com/pressly/goose/v3"
)

// baselineVersion is migration 259, the starting schema: the schema of
// release v0.11.0. Files in sql/ start at 00260.
const baselineVersion int64 = 259

// baselineName labels the baseline in logs and errors. It has no file in
// sql/: it is a Go migration.
const baselineName = "00259 baseline"

// baselineSQL is the starting schema. It lives outside sql/, so goose
// never collects it as a migration of its own.
//
//go:embed baseline/00259_baseline.sql
var baselineSQL string

// errBaselineDown is the baseline's Down. The database never goes below
// the baseline.
var errBaselineDown = errors.New("the baseline (migration 259) cannot be rolled back: restore the backup taken before the upgrade")

// newBaselineMigration builds the baseline migration for one provider.
// goose runs it inside its session lock and its transaction, and writes
// its version row in that same transaction, so a failure leaves nothing
// behind and two copies cannot both run it.
func newBaselineMigration() *goose.Migration {
	return goose.NewGoMigration(baselineVersion,
		&goose.GoFunc{RunTx: runBaseline},
		&goose.GoFunc{RunTx: func(context.Context, *sql.Tx) error { return errBaselineDown }},
	)
}

// runBaseline runs the baseline: one Exec with no arguments, which pgx
// sends as one simple query inside goose's transaction.
func runBaseline(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, baselineSQL)
	return err
}
