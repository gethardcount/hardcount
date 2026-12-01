package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/pressly/goose/v3"
)

// ErrNothingToRollBack is returned by Down when no migration is applied.
var ErrNothingToRollBack = errors.New("no migration is applied: nothing to roll back")

// Down rolls back the latest migration, one step, and returns the version
// the database is at afterwards. It is the local loop for writing a new
// migration. `hardcount migrate rollback` refuses outside APP_ENV=local,
// because rolling back loses data the newer release wrote. The baseline
// never rolls back (errBaselineDown).
func Down(dsn string) (int64, error) {
	return down(context.Background(), dsn, migrationFiles(), -1) //nolint:forbidigo // ctx-root: a command
}

// down rolls back one step when to < 0, or every migration above to.
//
// One step rolls back to the second-highest applied version with goose's
// Provider.DownTo, not its Provider.Down. Provider.Down looks up the
// migration file of every applied row. A database that v0.11.0 migrated
// file by file keeps rows below the baseline, which no file ships, so
// Provider.Down would fail on them.
func down(ctx context.Context, dsn string, fsys fs.FS, to int64) (int64, error) {
	db, err := openPool(dsn)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()

	st, err := readState(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("read migration state: %w", err)
	}
	switch decide(st) {
	case actRefuse:
		return 0, noRecordError(st.gooseVersion())
	case actRefuseVelox:
		return 0, ErrVeloxDatabase
	case actBaseline:
		return 0, ErrNothingToRollBack
	}
	p, err := newProvider(db, fsys, true)
	if err != nil {
		return 0, err
	}
	if to < 0 {
		to = 0
		if n := len(st.applied); n > 1 {
			to = st.applied[n-2]
		}
	}
	if _, err = p.DownTo(ctx, to); err != nil {
		var partial *goose.PartialError
		switch {
		case errors.Is(err, errBaselineDown):
			return st.gooseVersion(), errBaselineDown
		case errors.As(err, &partial):
			src := partial.Failed.Source
			noTx := src.Type == goose.TypeSQL && isNoTxFile(fsys, src.Path)
			return st.gooseVersion(), &FileError{Version: src.Version, Name: sourceName(src), NoTx: noTx, Err: partial.Err}
		}
		return st.gooseVersion(), upError(err, fsys, st, nil)
	}
	after, err := readState(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("read migration state: %w", err)
	}
	return after.gooseVersion(), nil
}
