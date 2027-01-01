// Hardcount is the billing server. With no arguments it serves the API and
// runs the background workers. "hardcount migrate" applies the pending
// database migrations, and "hardcount help" lists the commands and the main
// settings. docs/settings.md lists every setting.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	neturl "net/url"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gethardcount/hardcount/internal/api"
	mw "github.com/gethardcount/hardcount/internal/api/middleware"
	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/config"
	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/migrate"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/telemetry"
	"github.com/gethardcount/hardcount/internal/platform/wired"
	"github.com/gethardcount/hardcount/internal/version"
	"github.com/gethardcount/hardcount/internal/webhook"
)

func main() {
	// Set the process to UTC (ADR-075). pgx returns times in the machine's
	// zone, and the API would then show "+05:30" and not "Z". Do this first,
	// before anything can read time.Local. The dates of billing do not use
	// time.Local (ADR-058, ADR-074).
	time.Local = time.UTC

	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	subcmd := ""
	if len(os.Args) > 2 {
		subcmd = os.Args[2]
	}

	switch cmd {
	case "serve":
		serve()
	case "migrate":
		switch subcmd {
		case "status":
			runMigrateStatus()
		case "rollback":
			runMigrateRollback()
		case "":
			runMigrate()
		default:
			fmt.Fprintf(os.Stderr, "unknown migrate subcommand: %s\navailable: status, rollback\n", subcmd)
			os.Exit(1)
		}
	case "restore":
		var args []string
		if len(os.Args) > 3 {
			args = os.Args[3:]
		}
		runRestore(subcmd, args)
	case "doctor":
		runDoctor()
	case "password-link":
		os.Exit(passwordLink(os.Args[2:], os.Stdout, os.Stderr))
	case "version":
		fmt.Println("hardcount " + version.Version)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}
}

func serve() {
	logger, err := newLogger(os.Stdout)
	if err != nil {
		slog.Error("load config", "error", err)
		os.Exit(1)
	}
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		slog.Error("load config", "error", err)
		os.Exit(1)
	}

	root := context.Background() //nolint:forbidigo // ctx-root: the process

	slog.Info("hardcount starting", "env", cfg.Env, "port", cfg.Port)

	pool, err := config.OpenPostgres(cfg.DB)
	if err != nil {
		slog.Error("open database", "error", err)
		os.Exit(1)
	}
	defer func() { _ = pool.Close() }()

	if cfg.Migrate {
		// This is info and not a warning, because it is a normal way to
		// upgrade, also with several copies (docs/upgrades.md).
		slog.Info("running migrations on start (RUN_MIGRATIONS_ON_BOOT=true)")
		if err := migrate.Up(cfg.DB.URL); err != nil {
			slog.Error("run migrations", "error", err)
			os.Exit(1)
		}
	}

	// Refuse to start if the schema is behind what this binary expects. The
	// check catches a missed migration Job, a race during a rolling deploy,
	// and a dirty migration.
	if err := migrate.CheckSchemaReady(pool); err != nil {
		slog.Error("schema check failed", "error", err)
		os.Exit(1)
	}

	// Refuse to start on a restored database until it has caught up with
	// Stripe (ADR-135). It holds none of the payments and refunds Stripe made
	// after the backup, so any request or job could charge or refund that
	// money again. This runs before anything listens or takes a lease, and
	// after RUN_MIGRATIONS_ON_BOOT, which keeps the marker.
	if m, restored, err := readRestoreMarker(root, pool); err != nil {
		slog.Error("refusing to start: could not read the restore marker", "error", err)
		os.Exit(1)
	} else if restored {
		slog.Error("refusing to start: this database was restored from a backup and has not caught up with Stripe. Run `hardcount restore catch-up` first (docs/ops/restore.md)",
			"restored_at", m.SetAt, "restored_by", m.SetBy)
		os.Exit(2)
	}

	appPool, closeAppPool := openAppPool(root, cfg, pool)
	defer closeAppPool()

	db := postgres.NewDB(appPool)
	registerMetrics(prometheus.DefaultRegisterer, appPool, db, cfg.InvoiceGracePeriod)

	// Each background job runs on one copy of the server at a time, by a lease
	// in leader_leases (ADR-114).
	gate := leader.New(appPool, func(role leader.Role, reason string) {
		leader.RecordLeaseLost(string(role), reason)
	})

	server := api.NewServer(db, nil,
		api.WithInvoiceGrace(cfg.InvoiceGracePeriod),
		api.WithAppEnv(cfg.Env))
	billingInterval := 1 * time.Hour
	if cfg.Env == "local" {
		billingInterval = 5 * time.Minute
	}
	// Log the grace and the billing interval together. A period closes on
	// the first billing tick after its end plus the grace, so an operator
	// needs both to know when invoices are built.
	slog.Info("invoice grace period", "invoice_grace_period", cfg.InvoiceGracePeriod, "billing_interval", billingInterval)
	scheduler := billing.NewScheduler(server.BillingEngine, billingInterval, 50, nil, server.CreditSvc)
	scheduler.SetIdempotencyCleaner(mw.NewIdempotencyCleaner(db))
	scheduler.SetLoginThrottleCleaner(server.LoginThrottle)
	scheduler.SetTaxTransactionRetrier(server.InvoiceSvc)
	// Make the tax reversal an issued credit note still owes.
	scheduler.SetCreditNoteTaxReversalRetrier(server.CreditNoteSvc)
	scheduler.SetPaymentReconciler(server.PaymentReconciler)
	scheduler.SetTopupWithdrawer(server.InvoiceSvc)
	scheduler.SetUnpricedReporter(server.UnpricedReporter)
	scheduler.SetGate(gate)
	emails := email.NewDispatcher(server.EmailOutboxStore, server.EmailSender, email.DispatcherConfig{}, gate)
	emails.SetSettledChecker(server.EmailSettledChecker)
	// Stop the start if a part is not set, because the scheduler would skip
	// its job without an error. The encryptor may be missing in development.
	wired.Must(scheduler, (*crypto.Encryptor)(nil))
	wired.Must(emails, (*crypto.Encryptor)(nil))

	srv := &http.Server{
		Addr:    fmt.Sprintf(":%s", cfg.Port),
		Handler: server,
		// ReadHeaderTimeout stops a client that sends its headers very slowly.
		// ReadTimeout leaves time for 1,000 events over a slow connection.
		//
		// WriteTimeout must be longer than the 30s limit of a request, so that
		// the 504 still goes out. A refund has its own limit of 5 minutes, and
		// can take about 90s when Stripe is slow. Its answer can then be lost.
		// A client that sent an Idempotency-Key gets it by sending the request
		// again.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 13, // 8 KB
	}

	// A shutdown takes at most SHUTDOWN_DRAIN_DELAY plus 60s, in two stages,
	// and usually less than two seconds. What is cut off after that can be
	// taken up again later. Give the container more time than that before it
	// is killed: 90s with the default delay of 5s
	// (docs/ops/high-availability.md). Docker's default of 10s is too short.
	const (
		shutdownHTTPDrain   = 30 * time.Second // stage 1: in-flight requests
		shutdownWorkerDrain = 30 * time.Second // stage 2: scheduler and dispatcher ticks
	)

	ctx, stop := signal.NotifyContext(root, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Track the background workers, so shutdown can wait for each to finish
	// its current tick before the process exits. Otherwise a SIGTERM during a
	// billing run could leave partial work: half-built invoices, ledger
	// entries without their invoice update, or webhook deliveries in flight.
	var workers sync.WaitGroup

	workers.Add(3)
	go func() {
		defer workers.Done()
		scheduler.Start(ctx)
	}()
	go func() {
		defer workers.Done()
		server.WebhookOutSvc.StartRetryWorker(ctx, 30*time.Second, gate)
	}()
	go func() {
		defer workers.Done()
		server.CreditWarner.Start(ctx, gate)
	}()

	// The webhook dispatcher turns webhook_outbox rows into events and
	// deliveries. The email dispatcher sends the rows of email_outbox. Both
	// always run (ADR-040), on one copy at a time (ADR-114). To pause one, an
	// operator runs `SELECT leader_pause('webhook_outbox', 'oncall', 'why')`
	// (docs/ops/runbook/background-job-stuck.md).
	workers.Add(1)
	go func() {
		defer workers.Done()
		dispatcher := webhook.NewDispatcher(server.OutboxStore, server.WebhookOutSvc, webhook.DispatcherConfig{}, gate)
		dispatcher.Start(ctx)
	}()

	workers.Add(1)
	go func() {
		defer workers.Done()
		emails.Start(ctx)
	}()

	go func() {
		slog.Info("listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down — announcing drain, then draining workers and in-flight requests",
		"drain_delay", cfg.ShutdownDrainDelay)

	// First answer 503 on /health/ready, while /health stays 200, and keep
	// taking requests for the configured delay. A load balancer then has time
	// to send its requests elsewhere. Otherwise every deploy would break some
	// connections. The delay is 0 in local.
	api.SetDraining()
	if cfg.ShutdownDrainDelay > 0 {
		time.Sleep(cfg.ShutdownDrainDelay)
	}

	// Stage 1, at most 30s: take no new requests and finish the ones that run.
	// A refund that waits for a slow Stripe may be cut off. Its credit note is
	// then issued without an outcome, and Retry refund finds the refund at
	// Stripe by its key.
	shutdownCtx, cancel := context.WithTimeout(root, shutdownHTTPDrain)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("http shutdown error", "error", err)
	}

	// Stage 2, at most 30s: wait for the background jobs. Their ctx is
	// cancelled, so they stop at the next database call. Some steps go on
	// after that (run.Detach, run.Record), such as a charge at Stripe, and get
	// time to save their result. Otherwise a row would stay taken until its
	// lease ends.
	//
	// A call to Stripe can take longer than this, because it is tried up to
	// three times with 30s each. A tax commit that is cut off is done again by
	// the next billing run. The limit is there so that a job that hangs cannot
	// stop the exit.
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		slog.Info("workers drained cleanly")
	case <-time.After(shutdownWorkerDrain):
		slog.Warn("workers did not drain within the budget — forcing exit; claimed rows resume via their leases")
	}
}

// loadDSN loads only the database URL, for the migrate subcommands. It skips
// the checks of the other settings, which migrations do not need.
func loadDSN() string {
	cfg, err := config.LoadDBOnly()
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}
	return cfg.URL
}

func runMigrate() {
	sum, err := migrate.UpReport(loadDSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "migration failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(migrateSummaryLine(sum))
}

// migrateSummaryLine says what `hardcount migrate` did, also when there was
// nothing to do.
func migrateSummaryLine(sum migrate.UpSummary) string {
	switch sum.Applied {
	case 0:
		return fmt.Sprintf("already up to date: the database is at version %d", sum.Version)
	case 1:
		return fmt.Sprintf("applied 1 migration: the database is at version %d", sum.Version)
	default:
		return fmt.Sprintf("applied %d migrations: the database is at version %d", sum.Applied, sum.Version)
	}
}

// runMigrateStatus prints the upgrade plan: the database's version, this
// release's, the state, the files still to apply and whether a migration
// is running now. It reads only, takes no lock and creates nothing, so it
// is safe to run with the new release before an upgrade. It exits 0 when
// it could read the state.
func runMigrateStatus() {
	p, err := migrate.ReadPlan(loadDSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "status failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(migrate.FormatPlan(p, version.Version))
}

// rollbackRefused is what `hardcount migrate rollback` prints outside local.
const rollbackRefused = `hardcount migrate rollback runs only with APP_ENV=local.
Rolling back in staging or production loses data the newer release wrote. To go back, restore the backup taken before the upgrade: docs/upgrades.md#going-back`

// runMigrateRollback undoes the latest migration, one step, on a local
// database. It is for the edit-and-retry loop while writing a new migration.
// Migration 259, the baseline, never rolls back.
func runMigrateRollback() {
	if config.AppEnv() != "local" {
		fmt.Fprintln(os.Stderr, rollbackRefused)
		os.Exit(2)
	}
	v, err := migrate.Down(loadDSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "rollback failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("rolled back to version %d\n", v)
}

// newLogger returns the server's JSON logger at LOG_LEVEL
// (config.ParseLogLevel), so production can change verbosity without a
// rebuild. An unknown level is an error and the server does not start.
// Falling back to info without a word would let LOG_LEVEL=verbose, meant as
// debug, hide every debug line it was set to show.
func newLogger(w io.Writer) (*slog.Logger, error) {
	level, err := config.ParseLogLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return nil, err
	}
	jsonHandler := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})
	return slog.New(telemetry.NewContextHandler(jsonHandler)), nil
}

func printUsage() {
	fmt.Println(`hardcount — usage-based billing engine

Commands:
  serve                Start the API server (default)
  migrate              Apply pending migrations
  migrate status       Show the upgrade plan: the database's version, the
                       migrations still to apply, and whether one is running
  migrate rollback     Undo the latest migration (APP_ENV=local only; never
                       below 259, the baseline)
  restore begin        Mark a database restored from a snapshot or to a point
                       in time, and pause billing.
                       scripts/restore.sh does this for a dump. serve
                       refuses to start until the catch-up finishes.
                       Refused while a copy of Hardcount runs on the
                       database, unless --force.
  restore catch-up     Apply what Stripe did since the backup, then let serve
                       start. Flags: --acknowledge pi_…|re_…|evt_…,
                       --stripe-key <tenant>:<live|test>=@<file>,
                       --since <time>
  restore status       Show whether the database is marked as restored, and
                       whether billing is paused
  doctor               Check the database for money records that break
                       Hardcount's rules. Reads only. Exits 1 if it finds one
  password-link EMAIL  Print a link that sets a new password for that person.
                       It works once, for an hour. Needs DASHBOARD_BASE_URL,
                       but no email setup and no running server.
                       --add makes the person a member first; --workspace ID
                       says of which workspace, when there are several
  version              Print version
  help                 Show this help

Environment:
  DATABASE_URL               PostgreSQL connection string — admin/migration role
                             (every setting is in docs/settings.md)
  APP_DATABASE_URL           Runtime connection for the least-privilege hardcount_app role (RLS
                             enforced). Used verbatim; REQUIRED in staging/production. Local
                             dev derives hardcount_app:hardcount_app from DATABASE_URL when unset.
  PORT                       HTTP port (default: 8080)
  APP_ENV                    Environment: local, staging, production (default: local)
  RUN_MIGRATIONS_ON_BOOT     Run migrations on server start (default: false)
  HARDCOUNT_BOOTSTRAP_TOKEN  Token for POST /v1/bootstrap endpoint (min 16 chars outside local)
  HARDCOUNT_ENCRYPTION_KEY   64-char hex key for PII encryption at rest`)
}

// deriveAppURL replaces the user:password in a DATABASE_URL with
// hardcount_app:hardcount_app. It returns "" if the URL cannot be parsed. It
// is for local development only (ADR-073): staging and production require an
// explicit APP_DATABASE_URL.
func deriveAppURL(adminURL string) string {
	u, err := neturl.Parse(adminURL)
	if err != nil {
		return ""
	}
	u.User = neturl.UserPassword("hardcount_app", "hardcount_app")
	return u.String()
}

// resolveAppURL chooses the database URL for requests, where row-level
// security must apply (ADR-073). It returns one of:
//
//   - url: open this one.
//   - fallbackWarn: use the admin pool and log this text. Only in local
//     development.
//   - err: do not start.
func resolveAppURL(env, adminURL, appURL string) (url, fallbackWarn string, err error) {
	local := env == "local"

	if appURL != "" {
		u, perr := neturl.Parse(appURL)
		if perr != nil || u.User == nil {
			// The error names the setting only: the URL holds the password.
			return "", "", errors.New("APP_DATABASE_URL must be a URL with a user name and password: postgres://USER:PASSWORD@HOST:5432/NAME, with special characters in them percent-encoded, such as ? as %3F and # as %23. On Docker Compose, set a new password instead: see deploy/compose/README.md")
		}
		username := u.User.Username()
		password, _ := u.User.Password()
		if !local {
			// Refuse the default password and an empty one. With either,
			// anyone who can reach the database could read and change the data
			// of all tenants.
			switch password {
			case "":
				return "", "", fmt.Errorf("APP_DATABASE_URL has no password (trust-auth shape) — forbidden in %s; set a real password for the app role (ALTER ROLE %s PASSWORD ...)", env, username)
			case "hardcount_app", username:
				return "", "", fmt.Errorf("APP_DATABASE_URL uses the default/guessable password for role %q — forbidden in %s; rotate it (openssl rand -hex 24, then ALTER ROLE ... PASSWORD) and update APP_DATABASE_URL", username, env)
			}
		}
		return appURL, "", nil
	}

	if !local {
		return "", "", fmt.Errorf("APP_DATABASE_URL is required in %s: the runtime pool must be a least-privilege role with its own password, not one derived from DATABASE_URL with the documented default — see docs/ops/postgres-requirements.md#the-two-database-users", env)
	}

	derived := deriveAppURL(adminURL)
	if derived == "" || derived == adminURL {
		return "", "running with admin database connection — RLS NOT enforced. Create the hardcount_app role.", nil
	}
	return derived, "", nil
}

// roleCheckLimit bounds start-up's reads of the app role.
const roleCheckLimit = 30 * time.Second

// checkRLSCapability reports whether the pool's role ignores row-level
// security: a superuser, or a role with BYPASSRLS. The owner of the tables
// does not (FORCE ROW LEVEL SECURITY).
func checkRLSCapability(ctx context.Context, pool *sql.DB) (role string, canBypass bool, err error) {
	err = pool.QueryRowContext(ctx,
		`SELECT current_user, (rolsuper OR rolbypassrls) FROM pg_roles WHERE rolname = current_user`,
	).Scan(&role, &canBypass)
	return role, canBypass, err
}

// warnIfNoIdleTxTimeout logs one warning when idle_in_transaction_session_timeout
// is 0 for the pool's role, which Postgres reads as no limit. Without it, a
// Hardcount process that freezes inside a transaction keeps its row locks
// until something ends its session. It warns and does not stop the boot: the
// server works without the setting, and a Compose data volume created before
// the stack set it has none. A failed read is logged too, so a check that did
// not run never looks like a role that passed it.
func warnIfNoIdleTxTimeout(ctx context.Context, logger *slog.Logger, pool *sql.DB, role string) {
	var timeout string
	if err := pool.QueryRowContext(ctx, `SELECT current_setting('idle_in_transaction_session_timeout')`).Scan(&timeout); err != nil {
		logger.WarnContext(ctx, "could not read the app database role's idle_in_transaction_session_timeout, so start-up did not check it — see docs/ops/postgres-requirements.md#timeouts-on-the-limited-user.",
			"role", role, "error", err)
		return
	}
	if timeout == "0" {
		logger.WarnContext(ctx, "the app database role has no idle-transaction timeout (idle_in_transaction_session_timeout is 0), so a Hardcount process that freezes inside a transaction keeps its locks until its session ends. Set it as the admin role, then restart Hardcount — see docs/ops/postgres-requirements.md#timeouts-on-the-limited-user.",
			"role", role, "statement", "ALTER ROLE "+role+" SET idle_in_transaction_session_timeout = '30s'")
	}
}

// openAppPool opens the pool for requests, where row-level security must apply
// (ADR-073). In staging and production the server does not start without
// APP_DATABASE_URL, with an empty or the default password, or with a role that
// ignores row-level security. That last check finds a DATABASE_URL that was
// copied into APP_DATABASE_URL.
//
// In local development the URL can be left out. hardcount_app is then tried,
// and the admin pool is used with a warning if that fails. The returned
// function closes the pool.
func openAppPool(ctx context.Context, cfg config.Config, adminPool *sql.DB) (*sql.DB, func()) {
	ctx, cancel := context.WithTimeout(ctx, roleCheckLimit)
	defer cancel()
	noop := func() {}

	appURL, fallbackWarn, err := resolveAppURL(cfg.Env, cfg.DB.URL, cfg.DB.AppURL)
	if err != nil {
		slog.ErrorContext(ctx, "refusing to start: "+err.Error(), "env", cfg.Env)
		os.Exit(1)
	}
	if fallbackWarn != "" {
		slog.WarnContext(ctx, fallbackWarn)
		return adminPool, noop
	}

	appCfg := cfg.DB
	appCfg.URL = appURL
	appPool, err := config.OpenPostgres(appCfg)
	if err != nil {
		// An APP_DATABASE_URL that is set but does not work stops the boot
		// in every environment: a setting someone chose never falls back
		// quietly. Only the URL derived in local development falls back with
		// a warning, for when the role has not been created.
		if cfg.DB.AppURL != "" || cfg.Env != "local" {
			slog.ErrorContext(ctx, "refusing to start: could not open the app database connection, so RLS would not be enforced and tenants would not be isolated. Check APP_DATABASE_URL and that the role exists with LOGIN — see docs/ops/postgres-requirements.md#the-two-database-users.", "error", err, "env", cfg.Env)
			os.Exit(1)
		}
		slog.WarnContext(ctx, "could not open app database connection, falling back to admin", "error", err)
		return adminPool, noop
	}

	role, canBypass, err := checkRLSCapability(ctx, appPool)
	if err != nil {
		slog.ErrorContext(ctx, "refusing to start: could not verify the app role's RLS posture", "error", err, "env", cfg.Env)
		os.Exit(1)
	}
	if canBypass {
		if cfg.Env != "local" {
			slog.ErrorContext(ctx, "refusing to start: the APP_DATABASE_URL role can BYPASS row-level security (superuser or BYPASSRLS) — tenants would not be isolated. Point APP_DATABASE_URL at a least-privilege role like hardcount_app, not the admin role — see docs/ops/postgres-requirements.md#the-two-database-users.", "role", role, "env", cfg.Env)
			os.Exit(1)
		}
		slog.WarnContext(ctx, "app database role can bypass RLS — acceptable in local dev only", "role", role)
	}

	// The role must be able to read and write the app's tables. If a right is
	// missing, the server does not start, in any environment, and the log
	// names it. Otherwise requests would fail later.
	if _, missing, err := missingAppGrants(ctx, appPool); err != nil {
		slog.ErrorContext(ctx, "refusing to start: could not read the app role's table privileges", "role", role, "error", err)
		os.Exit(1)
	} else if len(missing) > 0 {
		slog.ErrorContext(ctx, "refusing to start: the app database role is missing grants the app needs. Run these as the admin role, then set the default privileges for new tables — see docs/ops/postgres-requirements.md#the-two-database-users.",
			"role", role, "grants", strings.Join(missing, "; "))
		os.Exit(1)
	}

	warnIfNoIdleTxTimeout(ctx, slog.Default(), appPool, role)

	slog.InfoContext(ctx, "using app database connection (RLS enforced)", "role", role)
	return appPool, func() { _ = appPool.Close() }
}
