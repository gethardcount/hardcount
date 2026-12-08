// hardcount-bootstrap runs the database migrations, then creates a tenant
// with its settings, API keys and owner login, and prints the credentials.
// Run it again with a different owner email to add another tenant to the
// same deployment.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/config"
	"github.com/gethardcount/hardcount/internal/platform/migrate"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/user"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := config.Load()
	if err != nil {
		fatal("load config: %v", err)
	}
	signIn, err := signInURL(cfg.Server.DashboardBaseURL)
	if err != nil {
		fatal("sign-in address: %v", err)
	}

	// Run the migrations first. migrate.Up manages its own short-lived pool.
	if err := migrate.Up(cfg.DB.URL); err != nil {
		fatal("migrations: %v", err)
	}

	pool, err := config.OpenPostgres(cfg.DB)
	if err != nil {
		fatal("open database: %v", err)
	}
	defer func() { _ = pool.Close() }()

	db := postgres.NewDB(pool, 5*time.Second)
	ctx := context.Background() //nolint:forbidigo // ctx-root: a command

	bootstrapEmail := strings.TrimSpace(os.Getenv("HARDCOUNT_BOOTSTRAP_EMAIL"))
	bootstrapPassword := strings.TrimSpace(os.Getenv("HARDCOUNT_BOOTSTRAP_PASSWORD"))

	// The tenant name comes from the first of these that is set:
	//   1. The HARDCOUNT_BOOTSTRAP_TENANT env var. It works through
	//      `make bootstrap`. Make takes positional arguments as separate
	//      targets, so `make bootstrap "Tenant B"` would not pass
	//      "Tenant B" to the binary.
	//   2. Positional arguments. They work when the binary runs directly
	//      (`go run ./cmd/hardcount-bootstrap "Tenant B"`).
	//   3. RunBootstrap's default, "Demo Tenant".
	tenantName := strings.TrimSpace(os.Getenv("HARDCOUNT_BOOTSTRAP_TENANT"))
	if tenantName == "" && len(os.Args) > 1 {
		tenantName = strings.Join(os.Args[1:], " ")
	}

	// The CLI is a thin caller of the single bootstrap writer,
	// tenant.RunBootstrap (ADR-073). One all-or-nothing transaction creates
	// the tenant, its settings, its keys and the owner user. RunBootstrap's
	// guards run under the bootstrap advisory lock, which makes them the
	// authoritative check. The CLI does not block creating more tenants,
	// because Hardcount is multi-tenant in the data layer. Pass a different
	// email to add a second tenant to the same deployment. That is useful
	// for cross-tenant tests, and it stands in for a "platform admin" UI
	// until one exists.
	userStore := user.NewPostgresStore(db)
	auditLogger := audit.NewLogger(db)
	result, err := tenant.RunBootstrap(ctx, db, tenant.BootstrapDeps{
		HashPassword: user.HashPassword,
		CreateUserTx: userStore.CreateInTx,
		CreateKeyTx:  auth.NewService(db, auditLogger).CreateKeyTx,
		// The same provisioning audit rows as the HTTP bootstrap route
		// (ADR-090). The CLI must not be the path that mints a live key with
		// no record.
		Audit: auditLogger,
	}, tenant.BootstrapOpts{
		TenantName:      tenantName,
		OwnerEmail:      bootstrapEmail,
		OwnerPassword:   bootstrapPassword,
		FirstTenantOnly: false,
	})
	if err != nil {
		if errors.Is(err, tenant.ErrOwnerEmailExists) {
			printEmailExistsGuidance(bootstrapEmail, signIn)
		}
		fatal("bootstrap: %v", err)
	}

	fmt.Println("========================================")
	fmt.Println("  Hardcount Bootstrap Complete")
	fmt.Println("========================================")
	fmt.Println()
	fmt.Printf("  Tenant:     %s\n", result.Tenant.Name)
	fmt.Printf("  Tenant ID:  %s\n", result.Tenant.ID)
	fmt.Println()
	fmt.Printf("  Dashboard sign-in (%s):\n", signIn)
	fmt.Printf("  Email:    %s\n", result.OwnerUser.Email)
	if result.PasswordGenerated {
		fmt.Printf("  Password: %s   (generated — save this; not retrievable)\n", result.OwnerPassword)
	} else {
		fmt.Println("  Password: (the value of HARDCOUNT_BOOTSTRAP_PASSWORD)")
	}
	fmt.Println()
	fmt.Println("  API keys for SDK / curl callers:")
	fmt.Println()
	fmt.Println("  Secret Key — TEST mode (no real money):")
	fmt.Printf("  %s\n", result.TestSecretKey)
	fmt.Println()
	fmt.Println("  Secret Key — LIVE mode (charges real cards):")
	fmt.Printf("  %s\n", result.LiveSecretKey)
	fmt.Println()
	fmt.Println("  Try it on the API:")
	fmt.Printf("  curl -H 'Authorization: Bearer %s' %s\n", result.TestSecretKey, apiCustomersURL(cfg.Server.APIBaseURL, cfg.Port))
	fmt.Println()
	fmt.Println("  Need a second tenant for cross-tenant tests? Re-run with a")
	fmt.Println("  different email:")
	fmt.Println(`    make bootstrap HARDCOUNT_BOOTSTRAP_EMAIL=tenant-b@hardcount.local \`)
	fmt.Println(`      HARDCOUNT_BOOTSTRAP_PASSWORD='choose-a-password' \`)
	fmt.Println(`      HARDCOUNT_BOOTSTRAP_TENANT='Tenant B'`)
	fmt.Println("========================================")
}

// suggestFreeEmail returns an example owner address that is guaranteed to
// differ from the one that just collided, so the printed remedy is always
// runnable as-is.
func suggestFreeEmail(taken string) string {
	const preferred = "tenant-b@hardcount.local"
	if !strings.EqualFold(strings.TrimSpace(taken), preferred) {
		return preferred
	}
	return "tenant-c@hardcount.local"
}

// printEmailExistsGuidance prints the ways to re-run the CLI after an
// owner-email conflict. This is the one bootstrap failure a developer hits
// routinely: re-running `make bootstrap` with the default email.
func printEmailExistsGuidance(email, signIn string) {
	if email == "" {
		email = "admin@hardcount.local"
	}
	fmt.Fprintf(os.Stderr, "ERROR: an account already exists for %s.\n\n", email)
	fmt.Fprintln(os.Stderr, "Hardcount is already bootstrapped for this email. Pick one:")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintf(os.Stderr, "  1. Sign in with the existing credentials at %s\n", signIn)
	fmt.Fprintln(os.Stderr, "  2. Create an ADDITIONAL tenant in the same deployment — each tenant")
	fmt.Fprintln(os.Stderr, "     needs its OWN owner email, so pick one you have not used yet:")
	fmt.Fprintln(os.Stderr, "")
	// Suggest an address that differs from the one that just failed, so the
	// printed command does not repeat the failure.
	fmt.Fprintf(os.Stderr, "       make bootstrap HARDCOUNT_BOOTSTRAP_EMAIL=%s \\\n", suggestFreeEmail(email))
	fmt.Fprintln(os.Stderr, `         HARDCOUNT_BOOTSTRAP_PASSWORD='choose-a-password' \`)
	fmt.Fprintln(os.Stderr, `         HARDCOUNT_BOOTSTRAP_TENANT='Tenant B'`)
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  3. Wipe and re-bootstrap (loses all dev data):")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "       docker compose down -v && docker compose up -d postgres redis mailpit")
	fmt.Fprintln(os.Stderr, "       make bootstrap")
	os.Exit(1)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}

// signInURL is the dashboard's sign-in page: under the configured
// DASHBOARD_BASE_URL when it is set, as the links in emails are, else the
// dashboard's default local address. The error is a value that does not
// parse, which config.Load refuses.
func signInURL(dashboardBaseURL string) (string, error) {
	base := dashboardBaseURL
	if base == "" {
		base = "http://localhost:5173"
	}
	return weblink.Build(base, nil, "login")
}

// apiCustomersURL is the address of the customer list for the printed curl
// example: on HARDCOUNT_API_BASE_URL when it is set, otherwise on localhost
// at the server's PORT. It is only printed, so no value stops the bootstrap.
func apiCustomersURL(apiBaseURL, port string) string {
	if apiBaseURL != "" {
		if u, err := weblink.Build(apiBaseURL, nil, "v1", "customers"); err == nil {
			return u
		}
	}
	return "http://localhost:" + port + "/v1/customers"
}
