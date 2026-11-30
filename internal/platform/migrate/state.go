package migrate

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/pressly/goose/v3/database"
)

// The version record is public.goose_db_version, which goose writes: one
// row per applied migration, plus row 0.
//
// readState reads that record, whether a tenants table exists, and whether
// Velox made that table. It reads without a lock and creates nothing,
// unlike goose's own Status, HasPending and GetVersions, which all create
// goose_db_version. decide turns what readState found into an action. Up,
// Down, CheckSchemaReady and `hardcount migrate status` all use the same
// pair.
//
// Nothing reads public.schema_migrations, the record of Velox 0.8.x. A
// database that moved to goose may still have it, and it is left alone.

// state is what readState found.
type state struct {
	// tenantsTable is true when a tenants table exists in public, or in a
	// schema on the connection's search_path. The baseline creates
	// public.tenants. Velox 0.8.x created its tables unqualified, so an
	// install could keep them in another schema, such as the admin user's
	// own, which the default search_path ("$user", public) lists first.
	tenantsTable bool
	// veloxSchema is true when public.tenants gives new rows a vlx_ id,
	// which means a build of Velox, Hardcount's old name, ran its own
	// baseline, migration 180. Hardcount gives hc_ ids. Velox's record and
	// that of a Hardcount release before v0.11.0 share version numbers, so
	// goose's record cannot tell them apart.
	veloxSchema bool
	gooseTable  bool
	// applied lists the versions in goose_db_version, ascending, without
	// row 0.
	applied []int64
}

func (s state) has(version int64) bool {
	for _, v := range s.applied {
		if v == version {
			return true
		}
	}
	return false
}

// gooseVersion is the highest version goose recorded, 0 when none.
func (s state) gooseVersion() int64 {
	if len(s.applied) == 0 {
		return 0
	}
	return s.applied[len(s.applied)-1]
}

// versionStore reads public.goose_db_version the way goose does.
func versionStore() (database.StoreExtender, error) {
	s, err := database.NewStore(database.DialectPostgres, versionTable)
	if err != nil {
		return nil, err
	}
	ext, ok := s.(database.StoreExtender)
	if !ok {
		return nil, errors.New("goose's postgres store cannot check whether its table exists")
	}
	return ext, nil
}

// readState reads in one read-only REPEATABLE READ transaction, so all
// three reads see the same snapshot. Read one by one, a check could miss
// the baseline's row, then see the tenants table that another copy's
// baseline committed in between. It would then refuse a database that is
// fine.
func readState(ctx context.Context, db *sql.DB) (state, error) {
	var st state
	store, err := versionStore()
	if err != nil {
		return st, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return st, err
	}
	defer func() { _ = tx.Rollback() }()
	// Use pg_tables, not to_regclass. to_regclass reads the catalog as of
	// now, not as of the transaction's snapshot. current_schemas is this
	// connection's search_path, before the migration session sets it to
	// public.
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_tables WHERE tablename = 'tenants'
		  AND (schemaname = 'public' OR schemaname = ANY (current_schemas(false))))`,
	).Scan(&st.tenantsTable); err != nil {
		return st, err
	}
	// pg_get_expr prints the default as the baseline wrote it:
	// ('vlx_ten_'::text || encode(...)).
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_attrdef d
		  JOIN pg_class c ON c.oid = d.adrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		  JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
		  WHERE n.nspname = 'public' AND c.relname = 'tenants' AND a.attname = 'id'
		    AND pg_get_expr(d.adbin, d.adrelid) LIKE '%''vlx\_ten\_''%')`,
	).Scan(&st.veloxSchema); err != nil {
		return st, err
	}
	st.gooseTable, err = store.TableExists(ctx, tx)
	if err != nil {
		return st, err
	}
	if !st.gooseTable {
		return st, nil
	}
	rows, err := store.ListMigrations(ctx, tx)
	if err != nil {
		return st, err
	}
	for _, r := range rows {
		if r.Version != 0 {
			st.applied = append(st.applied, r.Version)
		}
	}
	sort.Slice(st.applied, func(i, j int) bool { return st.applied[i] < st.applied[j] })
	return st, nil
}

// action is what a command does with a state.
type action int

const (
	actNormal      action = iota + 1 // goose has the baseline: run goose as usual
	actBaseline                      // no tables: the baseline migration runs
	actRefuse                        // tables, no baseline row: no command migrates it
	actRefuseVelox                   // Velox ran its baseline: no command migrates it
)

// decide turns a state into an action. It has no side effects:
//
//	goose has rows, Velox schema  ->  refuse (ErrVeloxDatabase)
//	goose has 259, the baseline   ->  run goose
//	tables, no 259                ->  refuse (ErrNoMigrationRecord)
//	otherwise                     ->  migration 259 runs the baseline
//
// The first row is a database a build of Velox made after the switch to
// goose (#1198): its record starts at Velox's own baseline, 180. The third
// row is a database from a Hardcount release before v0.11.0, which
// upgrades to v0.11.0 first. It is also a Velox 0.8.x database, one from
// an older build of main, or a backup restored without its migration
// table, whose version Hardcount cannot tell. "Otherwise" is no goose
// table, or one with only row 0, which a rolled-back baseline leaves.
func decide(s state) action {
	switch {
	case s.veloxSchema && len(s.applied) > 0:
		return actRefuseVelox
	case s.has(baselineVersion):
		return actNormal
	case s.tenantsTable:
		return actRefuse
	}
	return actBaseline
}
