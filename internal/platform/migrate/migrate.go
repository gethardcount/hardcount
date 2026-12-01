// Package migrate applies Hardcount's database migrations with goose
// (ADR-125).
//
// Migration 259 is a Go migration that runs the baseline, the starting
// schema, on an empty database (baseline.go). Files after it live in sql/
// as NNNNN_name.sql. Each command first reads goose's record, read-only
// (state.go).
package migrate

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// pingLimit bounds the first connection of a migration run.
const pingLimit = 10 * time.Second

// sql/ holds the migrations after the baseline. README.md keeps the embed
// valid while there are none; goose collects only *.sql and *.go files.
//
//go:embed sql
var sqlFS embed.FS

// versionTable is goose's record. It is schema-qualified, because goose
// writes its row in the migration's own transaction, and the baseline sets
// an empty search_path for that transaction.
const versionTable = "public.goose_db_version"

// How long a command waits for another process's migration lock. goose
// polls pg_try_advisory_lock every lockWaitPeriod seconds, lockWaitPolls
// times, which is 30 minutes. It polls instead of blocking in
// pg_advisory_lock, because a blocked lock statement holds a snapshot. An
// index build CONCURRENTLY in the other process waits for every older
// snapshot, so the two would wait on each other (ADR-125, E3). Tests
// shorten the wait.
var (
	lockWaitPeriod uint64 = 5
	lockWaitPolls  uint64 = 360
)

// gooseLockBusy is the error goose's session locker returns when every
// poll found the lock taken (lock/postgres.go in goose v3.27.0).
const gooseLockBusy = "failed to acquire lock"

// migrationFiles returns the embedded files after the baseline.
func migrationFiles() fs.FS {
	sub, err := fs.Sub(sqlFS, "sql")
	if err != nil {
		panic(err) // the embed directive guarantees sql/ exists
	}
	return sub
}

// openPool opens a pool of one connection for one command. The caller
// closes it before returning.
//
// One connection is enough. goose runs every file on the connection that
// holds its lock, and a Go migration in a transaction (the baseline) uses
// that same connection. A Go migration without a transaction would need a
// second connection. goose refuses such a migration when the pool has one
// connection, so the file fails loudly instead of waiting forever.
//
// Every session carries lock_timeout from MIGRATION_LOCK_TIMEOUT (#987), so
// a migration that cannot get a table lock stops instead of queueing every
// app query on that table behind it. statement_timeout is left alone: a
// migration that holds its locks should finish.
//
// Closing the pool matters. An index-build file that fails leaves
// lock_timeout = 0 on its session, because its RESET never ran, and the
// next command must not reuse that session.
func openPool(dsn string) (*sql.DB, error) {
	timeout, err := lockTimeout()
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse migration db url: %w", err)
	}
	cfg.RuntimeParams["lock_timeout"] = strconv.FormatInt(timeout.Milliseconds(), 10)
	cfg.RuntimeParams["application_name"] = "hardcount-migrate"
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), pingLimit) //nolint:forbidigo // ctx-root: a command or start-up, the first ping
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping migration db: %w", err)
	}
	return db, nil
}

// newProvider builds the goose provider for one command. locked adds the
// session locker. ReadPlan and CheckSchemaReady build theirs without it:
// they only list the sources and never call the provider's database
// methods.
func newProvider(db *sql.DB, fsys fs.FS, locked bool) (*goose.Provider, error) {
	opts := []goose.ProviderOption{
		goose.WithTableName(versionTable),
		goose.WithDisableGlobalRegistry(true),
		goose.WithGoMigrations(newBaselineMigration()),
	}
	if locked {
		inner, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(lockWaitPeriod, lockWaitPolls))
		if err != nil {
			return nil, err
		}
		opts = append(opts, goose.WithSessionLocker(migrationSession{inner}))
	}
	return goose.NewProvider(goose.DialectPostgres, db, fsys, opts...)
}

// migrationSession wraps goose's session locker. goose runs every
// migration of a command on the connection it locks, so the locker is also
// where that session is set up:
//
//   - search_path is public. The baseline names every object public.x, so
//     a later file that says CREATE TABLE x must put x in public too.
//     Otherwise x lands in a schema that the admin user's search_path lists
//     first (its own schema, under Postgres's default "$user", public),
//     where hardcount_app would not find it. The pool is closed after the
//     command, so the setting goes with it.
//   - goose's "failed to acquire lock" becomes a LockWaitError. goose
//     wraps the locker's error with %w, so errors.As finds it.
type migrationSession struct{ lock.SessionLocker }

func (m migrationSession) SessionLock(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `SET search_path = public`); err != nil {
		return fmt.Errorf("set search_path for the migration session: %w", err)
	}
	err := m.SessionLocker.SessionLock(ctx, conn)
	if err != nil && err.Error() == gooseLockBusy {
		waited := time.Duration(lockWaitPeriod*lockWaitPolls) * time.Second
		return &LockWaitError{Waited: waited, Err: err}
	}
	return err
}

// Up applies every pending migration with a pool of its own, closed on
// return. The caller's app pool is untouched. Only the DSN is needed.
//
// Several processes may call Up at once, as with RUN_MIGRATIONS_ON_BOOT on
// several copies. They take turns on goose's lock, and each applies only
// what is still missing.
func Up(dsn string) error {
	return up(context.Background(), dsn, migrationFiles()) //nolint:forbidigo // ctx-root: a command or start-up
}

// UpSummary is what Up did: how many files it applied, and the version the
// database is at afterwards.
type UpSummary struct {
	Applied int
	Version int64
}

// UpReport is Up that also reports what it did, for `hardcount migrate` to
// print.
func UpReport(dsn string) (UpSummary, error) {
	return upReport(context.Background(), dsn, migrationFiles()) //nolint:forbidigo // ctx-root: a command
}

// up is Up with the files as a parameter, for tests.
func up(ctx context.Context, dsn string, fsys fs.FS) error {
	_, err := upReport(ctx, dsn, fsys)
	return err
}

func upReport(ctx context.Context, dsn string, fsys fs.FS) (UpSummary, error) {
	db, err := openPool(dsn)
	if err != nil {
		return UpSummary{}, err
	}
	defer func() { _ = db.Close() }()

	st, err := readState(ctx, db)
	if err != nil {
		return UpSummary{}, fmt.Errorf("read migration state: %w", err)
	}
	// Decide before the provider runs, because goose creates
	// goose_db_version first thing.
	switch decide(st) {
	case actRefuse:
		return UpSummary{}, noRecordError(st.gooseVersion())
	case actRefuseVelox:
		return UpSummary{}, ErrVeloxDatabase
	}
	p, err := newProvider(db, fsys, true)
	if err != nil {
		return UpSummary{}, err
	}

	start := time.Now()
	results, err := p.Up(ctx)
	var partial *goose.PartialError
	if errors.As(err, &partial) {
		results = partial.Applied
	}
	for _, r := range results {
		slog.Info("migration applied",
			"migration", sourceName(r.Source),
			"version", r.Source.Version,
			"duration_ms", r.Duration.Milliseconds(),
		)
	}
	if err != nil {
		return UpSummary{Applied: len(results)}, upError(err, fsys, st, results)
	}
	if len(results) == 0 {
		// Read the version again. Another copy may have applied everything
		// after st was read, while this one waited for the lock. Read it
		// through the store, not the provider's GetDBVersion, which takes
		// the migration lock again.
		store, err := versionStore()
		if err != nil {
			return UpSummary{}, err
		}
		version, err := store.GetLatestVersion(ctx, db)
		if err != nil {
			return UpSummary{}, fmt.Errorf("read the applied version: %w", err)
		}
		slog.Info("migrations up to date", "version", version)
		return UpSummary{Version: version}, nil
	}
	slog.Info("migrations applied",
		"version", results[len(results)-1].Source.Version,
		"applied", len(results),
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return UpSummary{Applied: len(results), Version: results[len(results)-1].Source.Version}, nil
}

// upError maps goose's error to Hardcount's typed errors.
func upError(err error, fsys fs.FS, st state, applied []*goose.MigrationResult) error {
	var waited *LockWaitError
	if errors.As(err, &waited) {
		return waited
	}
	var partial *goose.PartialError
	if !errors.As(err, &partial) {
		return fmt.Errorf("apply migrations: %w", err)
	}
	src := partial.Failed.Source
	noTx := src.Type == goose.TypeSQL && isNoTxFile(fsys, src.Path)
	if !noTx && isLockTimeout(partial.Err) {
		prev := st.gooseVersion()
		if len(applied) > 0 {
			prev = applied[len(applied)-1].Source.Version
		}
		timeout, _ := lockTimeout() // already checked when the pool opened
		return &LockTimeoutError{Version: src.Version, Name: sourceName(src), Previous: prev, Timeout: timeout, Err: partial.Err}
	}
	return &FileError{Version: src.Version, Name: sourceName(src), NoTx: noTx, Err: partial.Err}
}

// sourceName is a migration's file name, or baselineName for the baseline.
func sourceName(s *goose.Source) string {
	if s.Version == baselineVersion && s.Type == goose.TypeGo {
		return baselineName
	}
	if s.Path == "" {
		return fmt.Sprintf("%05d", s.Version)
	}
	return s.Path
}

// isNoTxFile reports whether goose runs a migration file without a
// transaction, which marks an index build.
func isNoTxFile(fsys fs.FS, path string) bool {
	body, err := fs.ReadFile(fsys, path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(body), "\n") {
		if cmd, ok := gooseAnnotation(line); ok && strings.EqualFold(cmd, "NO TRANSACTION") {
			return true
		}
	}
	return false
}

// gooseAnnotation reads one line of a migration file the way goose v3.27.0
// does, in internal/sqlparser, which is not importable. A line that starts
// with "--" and contains "+goose" is an annotation. Its command is what
// remains after removing every "--" and the first "+goose", then trimming
// both ends. The command is compared without case. goose refuses an
// indented annotation line, so it never runs such a file at all, and ok is
// false for one. The migration lints use this function too, so they and
// the runtime read a file the same way.
func gooseAnnotation(line string) (cmd string, ok bool) {
	line = strings.TrimRight(line, "\r")
	if !strings.HasPrefix(line, "--") || !strings.Contains(line, "+goose") {
		return "", false
	}
	return strings.TrimSpace(strings.Replace(strings.ReplaceAll(line, "--", ""), "+goose", "", 1)), true
}
