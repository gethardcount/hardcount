// Package testutil holds helpers that tests share: the integration test
// database (SetupTestDB, AdminPool), a database role for one test
// (CreateRole), a wait for a backend blocked on a lock (WaitForLockWaiter),
// and small readers for credit balances and the mode on a context.
package testutil

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/gethardcount/hardcount/internal/platform/migrate"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

const (
	// defaultAdminDBURL is the superuser URL, used for migrations and
	// cleanup. It bypasses RLS. It points at the hardcount_test database, so
	// tests never touch dev data.
	defaultAdminDBURL = "postgres://hardcount:hardcount@localhost:5432/hardcount_test?sslmode=disable"
	// defaultAppDBURL is the app user URL, used for queries, with RLS
	// enforced.
	defaultAppDBURL = "postgres://hardcount_test_app:hardcount_test_app@localhost:5432/hardcount_test?sslmode=disable"
)

// utcOnce sets the test process to UTC, once, as cmd/hardcount does for the
// server (ADR-075). Otherwise a time read from the database would have the
// zone of the developer's machine.
var utcOnce sync.Once

// SetupTestDB runs the migrations, empties the tables and returns a connection
// of the app user, which row-level security binds.
func SetupTestDB(t *testing.T) *postgres.DB {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping integration test (use -short=false)")
	}
	utcOnce.Do(func() { time.Local = time.UTC })

	adminURL := envOr("TEST_ADMIN_DATABASE_URL", defaultAdminDBURL)
	appURL := envOr("TEST_DATABASE_URL", defaultAppDBURL)

	runMigrations(t, adminURL)

	adminPool := openPool(t, adminURL)
	// Empty the tables before the test and not after it, so that it starts
	// clean even when the last one stopped half-way. The rows of the last test
	// stay, and CI runs `hardcount doctor` on them.
	cleanDB(t, adminPool)

	// The app connection runs the actual queries, with RLS enforced.
	appPool := openPool(t, appURL)
	db := postgres.NewDB(appPool)

	t.Cleanup(func() {
		_ = appPool.Close()
		_ = adminPool.Close()
	})

	return db
}

// OpenTracedDB opens another connection of the app user, whose statements all
// go through tracer. Use it to count the queries of a read, for example to
// check that they do not grow with the rows. Call it after SetupTestDB.
func OpenTracedDB(t *testing.T, tracer pgx.QueryTracer) *postgres.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(envOr("TEST_DATABASE_URL", defaultAppDBURL))
	if err != nil {
		t.Fatalf("parse test db url: %v", err)
	}
	cfg.Tracer = tracer
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(5)
	t.Cleanup(func() { _ = pool.Close() })
	return postgres.NewDB(pool)
}

// OpenExecModeDB opens an app-user connection to the test database that sends
// every statement in the given pgx exec mode. An operator can pick the mode
// with default_query_exec_mode in the database URL
// (docs/ops/postgres-requirements.md), so a test of how a parameter is
// encoded runs in each one. It needs no migrations or clean tables.
func OpenExecModeDB(t *testing.T, mode pgx.QueryExecMode) *sql.DB {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test (use -short=false)")
	}
	cfg, err := pgx.ParseConfig(envOr("TEST_DATABASE_URL", defaultAppDBURL))
	if err != nil {
		t.Fatalf("parse test db url: %v", err)
	}
	cfg.DefaultQueryExecMode = mode
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

// DirectAppConfig is how the app user connects straight to Postgres, at the
// admin URL's address. The app URL can lead to PgBouncer, which refuses a
// planner setting sent at connect and a user it does not know.
func DirectAppConfig(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	app, err := pgx.ParseConfig(envOr("TEST_DATABASE_URL", defaultAppDBURL))
	if err != nil {
		t.Fatalf("parse test db url: %v", err)
	}
	direct, err := pgx.ParseConfig(envOr("TEST_ADMIN_DATABASE_URL", defaultAdminDBURL))
	if err != nil {
		t.Fatalf("parse test admin db url: %v", err)
	}
	direct.User, direct.Password = app.User, app.Password
	return direct
}

// OpenRescanPlanDB opens an app-user connection on which Postgres runs the
// inner side of a join again for each outer row. It is for tests of a
// statement that takes its rows from a subquery with LIMIT and FOR UPDATE SKIP
// LOCKED: run again, that subquery takes more rows each time. Left alone,
// Postgres picks this plan only for some table sizes, so a test could pass by
// luck. The settings below rule out the other plans. Call it after SetupTestDB.
func OpenRescanPlanDB(t *testing.T) *postgres.DB {
	t.Helper()
	cfg := DirectAppConfig(t)
	for _, setting := range []string{"enable_hashjoin", "enable_mergejoin", "enable_hashagg", "enable_sort", "enable_material"} {
		cfg.RuntimeParams[setting] = "off"
	}
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = pool.Close() })
	return postgres.NewDB(pool)
}

func openPool(t *testing.T, url string) *sql.DB {
	t.Helper()

	// Use the "pgx" driver (the pgx stdlib adapter), as production does.
	pool, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("open db (%s): %v", url, err)
	}
	pool.SetMaxOpenConns(5)
	pool.SetMaxIdleConns(2)
	pool.SetConnMaxLifetime(5 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		t.Fatalf("ping db (%s): %v", url, err)
	}
	return pool
}

func cleanDB(t *testing.T, pool *sql.DB) {
	t.Helper()
	if err := cleanDBErr(pool); err != nil {
		t.Fatalf("clean db: %v", err)
	}
}

// cleanDBErr empties every table in public except goose_db_version, in one
// statement. It reads the list of tables from the database, so no new or
// dropped table is missed.
//
// Without the migration record, the next test process would refuse the
// database, drop everything and migrate again. CASCADE is not needed, because
// every table is in the list.
//
// A trigger stops TRUNCATE on audit_log. Replica mode turns it off for this
// transaction only.
func cleanDBErr(pool *sql.DB) error {
	_, err := pool.ExecContext(context.Background(), `
		DO $$
		DECLARE tbls text;
		BEGIN
			PERFORM set_config('session_replication_role', 'replica', true);
			SELECT string_agg(quote_ident(tablename), ', ')
			  INTO tbls
			  FROM pg_tables
			 WHERE schemaname = 'public'
			   AND tablename <> 'goose_db_version';
			IF tbls IS NULL THEN
				RAISE EXCEPTION 'testutil.cleanDB: no public tables found — migrations not applied?';
			END IF;
			EXECUTE 'TRUNCATE ' || tbls;
		END $$;
	`)
	return err
}

// CreateTestTenant inserts an active tenant and returns its ID. The tenants
// table has no row-level security, so the app's connection can write it.
func CreateTestTenant(t *testing.T, db *postgres.DB, name string) string {
	t.Helper()

	id := postgres.NewID("hc_ten")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := db.Pool.ExecContext(ctx,
		`INSERT INTO tenants (id, name, status) VALUES ($1, $2, 'active')`, id, name)
	if err != nil {
		t.Fatalf("create test tenant: %v", err)
	}
	return id
}

func envOr(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

// migrateOnce runs the migrations once in this process, and migrateErr is
// their error. migrateRuns counts the runs, for the test that checks it.
var (
	migrateOnce sync.Once
	migrateErr  error
	migrateRuns int
)

// runMigrations migrates the test database once for each test process, which
// is one package. If that fails, it drops everything and tries again from the
// start. Use it only on a test database.
func runMigrations(t *testing.T, adminURL string) {
	t.Helper()
	migrateOnce.Do(func() {
		migrateRuns++
		if err := migrate.Up(adminURL); err == nil {
			return
		}
		// migrate.Up cannot continue from some states: tables with no goose
		// record, or a version from another branch, which is common after
		// switching branches. Drop everything and retry.
		nukePool, err := sql.Open("pgx", adminURL)
		if err != nil {
			migrateErr = err
			return
		}
		defer func() { _ = nukePool.Close() }()
		if err := dropAllTablesErr(nukePool); err != nil {
			migrateErr = err
			return
		}
		migrateErr = migrate.Up(adminURL)
	})
	if migrateErr != nil {
		t.Fatalf("run migrations: %v", migrateErr)
	}
}

// dropAllTablesErr drops every object in public that no extension owns:
// tables (the migration record with them), views, sequences, functions,
// procedures and types. The baseline creates its functions and types with
// plain CREATE, so anything left behind would fail it.
func dropAllTablesErr(pool *sql.DB) error {
	_, err := pool.ExecContext(context.Background(), `
		DO $$
		DECLARE stmts text[]; stmt text;
		BEGIN
			-- Build all statements before the first DROP. CASCADE can drop an
			-- object that comes later, and its name could then not be read.
			SELECT array_agg(s) INTO stmts FROM (
				SELECT format('DROP %s IF EXISTS %s CASCADE',
				              CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW'
				                             WHEN 'S' THEN 'SEQUENCE' WHEN 'f' THEN 'FOREIGN TABLE' ELSE 'TABLE' END,
				              c.oid::regclass)
				FROM pg_class c
				WHERE c.relnamespace = 'public'::regnamespace
				  AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
				  AND NOT EXISTS (SELECT 1 FROM pg_depend d
				                  WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('e', 'i', 'a'))
				UNION ALL
				SELECT format('DROP %s IF EXISTS %s CASCADE',
				              CASE p.prokind WHEN 'a' THEN 'AGGREGATE' WHEN 'p' THEN 'PROCEDURE' ELSE 'FUNCTION' END,
				              p.oid::regprocedure)
				FROM pg_proc p
				WHERE p.pronamespace = 'public'::regnamespace
				  AND NOT EXISTS (SELECT 1 FROM pg_depend d
				                  WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
				UNION ALL
				SELECT format('DROP TYPE IF EXISTS %s CASCADE', t.oid::regtype)
				FROM pg_type t
				WHERE t.typnamespace = 'public'::regnamespace
				  AND t.typtype IN ('e', 'd', 'c', 'r', 'm')
				  AND (t.typrelid = 0 OR (SELECT relkind FROM pg_class WHERE oid = t.typrelid) = 'c')
				  AND NOT EXISTS (SELECT 1 FROM pg_depend d
				                  WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e')
			) q(s);
			FOREACH stmt IN ARRAY coalesce(stmts, '{}') LOOP
				EXECUTE stmt;
			END LOOP;
		END $$;
	`)
	return err
}

// AdminPoolWithSettings is AdminPool with server settings sent when each
// connection opens, such as default_transaction_isolation. It connects
// directly: PgBouncer refuses a setting it does not know at connect time.
func AdminPoolWithSettings(t *testing.T, settings map[string]string) *sql.DB {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test (use -short=false)")
	}
	cfg, err := pgx.ParseConfig(envOr("TEST_ADMIN_DATABASE_URL", defaultAdminDBURL))
	if err != nil {
		t.Fatalf("parse admin db url: %v", err)
	}
	for k, v := range settings {
		cfg.RuntimeParams[k] = v
	}
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

// AdminPool opens a connection of the owner, the role that runs the
// migrations. Use it in a test that changes the schema, for example to run a
// migration again on old rows.
func AdminPool(t *testing.T) *sql.DB {
	t.Helper()
	pool := openPool(t, envOr("TEST_ADMIN_DATABASE_URL", defaultAdminDBURL))
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}
