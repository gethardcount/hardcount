package tenant

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// ErrAlreadyBootstrapped is returned when FirstTenantOnly is set and a
// tenant already exists. HTTP maps it to 409.
var ErrAlreadyBootstrapped = errs.InvalidState("bootstrap already completed — tenants exist").WithCode("already_bootstrapped")

// ErrOwnerEmailExists is returned when the owner email already has an
// account. The CLI prints re-run guidance on it; HTTP maps it to 409.
var ErrOwnerEmailExists = errs.AlreadyExists("owner_email", "an account with this email already exists")

// AuditTxLogger writes an audit row in the caller's transaction (ADR-090).
// *audit.Logger implements it.
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// BootstrapDeps are what RunBootstrap needs from other packages. They are
// passed in because this package may not import user. The router and
// cmd/hardcount-bootstrap pass the same functions.
type BootstrapDeps struct {
	// HashPassword checks the password's length and that it is not a common
	// one, and returns its bcrypt hash. It runs before the first write, so a
	// refused password leaves no rows.
	HashPassword func(plaintext string) (string, error)
	// CreateUserTx creates the owner user in the tenant, on the bootstrap's
	// transaction.
	CreateUserTx func(ctx context.Context, tx *sql.Tx, email, passwordHash, tenantID, role string) (domain.User, error)
	// CreateKeyTx creates an API key and its audit row on the bootstrap's
	// transaction (auth.Service.CreateKeyTx), as for any other key. Required.
	CreateKeyTx func(ctx context.Context, tx *sql.Tx, tenantID string, input auth.CreateKeyInput) (auth.CreateKeyResult, error)
	// AuditLogger writes the audit rows of the new tenant and its owner, on
	// the bootstrap's transaction (ADR-090). Without one they are not written.
	// Both callers set it.
	AuditLogger AuditTxLogger
}

// BootstrapOpts are the choices of one bootstrap.
type BootstrapOpts struct {
	TenantName    string // default "Demo Tenant"
	OwnerEmail    string // default admin@hardcount.local
	OwnerPassword string // empty = generate a 96-bit one, returned once
	// FirstTenantOnly refuses when any tenant exists. The HTTP route sets it,
	// so it works once. The command does not: a developer may want several
	// tenants on one server.
	FirstTenantOnly bool
}

// BootstrapResult is what the caller shows. The two keys and the owner's
// password are here in plain text, and cannot be read again later.
type BootstrapResult struct {
	Tenant            domain.Tenant
	OwnerUser         domain.User
	OwnerPassword     string
	PasswordGenerated bool
	TestSecretKey     string
	LiveSecretKey     string
}

// RunBootstrap creates an account: the tenant, its settings, a test and a live
// secret key, the owner user and the audit rows. The HTTP route and
// cmd/hardcount-bootstrap both use it (ADR-073).
//
// It checks the inputs before the first write and does every write in one
// transaction, so a failure leaves no rows and it can be run again.
func RunBootstrap(ctx context.Context, db *postgres.DB, deps BootstrapDeps, opts BootstrapOpts) (BootstrapResult, error) {
	if deps.HashPassword == nil || deps.CreateUserTx == nil || deps.CreateKeyTx == nil {
		return BootstrapResult{}, fmt.Errorf("bootstrap deps not wired")
	}

	tenantName := strings.TrimSpace(opts.TenantName)
	if tenantName == "" {
		tenantName = "Demo Tenant"
	}
	ownerEmail := strings.TrimSpace(opts.OwnerEmail)
	if ownerEmail == "" {
		ownerEmail = "admin@hardcount.local"
	}
	// The owner signs in with this address, and password resets go to it, so
	// it gets the same check as every other address.
	ownerEmail, err := domain.ValidateEmail("owner_email", ownerEmail)
	if err != nil {
		return BootstrapResult{}, err
	}

	ownerPassword := opts.OwnerPassword
	generated := false
	if ownerPassword == "" {
		ownerPassword = generatePassword()
		generated = true
	}
	// Check the password before the first write. HashPassword refuses one that
	// is too short or too long.
	passwordHash, err := deps.HashPassword(ownerPassword)
	if err != nil {
		return BootstrapResult{}, err
	}

	tenantID := postgres.NewID("hc_ten")

	tx, err := db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return BootstrapResult{}, err
	}
	defer postgres.Rollback(tx)

	// Run one bootstrap at a time. Without the lock, two at once would each
	// find no tenant and both create one. It is held until the transaction
	// ends, so the checks below see every bootstrap that committed.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, postgres.LockKeyBootstrap); err != nil {
		return BootstrapResult{}, fmt.Errorf("bootstrap lock: %w", err)
	}

	if opts.FirstTenantOnly {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenants)`).Scan(&exists); err != nil {
			return BootstrapResult{}, fmt.Errorf("check tenants: %w", err)
		}
		if exists {
			return BootstrapResult{}, ErrAlreadyBootstrapped
		}
	}

	var emailTaken bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE email = $1)`, ownerEmail).Scan(&emailTaken); err != nil {
		return BootstrapResult{}, fmt.Errorf("check owner email: %w", err)
	}
	if emailTaken {
		return BootstrapResult{}, ErrOwnerEmailExists
	}

	var createdTenant domain.Tenant
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO tenants (id, name, status)
		VALUES ($1, $2, 'active')
		RETURNING id, name, status, created_at, updated_at
	`, tenantID, tenantName).Scan(&createdTenant.ID, &createdTenant.Name, &createdTenant.Status, &createdTenant.CreatedAt, &createdTenant.UpdatedAt); err != nil {
		return BootstrapResult{}, fmt.Errorf("create tenant: %w", err)
	}

	// Create the settings row with the values of DefaultSettings.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tenant_settings (
			tenant_id, default_currency, timezone, invoice_prefix,
			net_payment_terms, tax_provider
		)
		VALUES ($1, 'USD', 'UTC', 'HC', 30, 'manual')
		ON CONFLICT (tenant_id) DO NOTHING
	`, tenantID); err != nil {
		return BootstrapResult{}, fmt.Errorf("seed tenant settings: %w", err)
	}

	// Set app.tenant_id, which every audit row takes its tenant from. The
	// transaction started without one, because the tenant did not exist yet.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return BootstrapResult{}, fmt.Errorf("stamp tenant: %w", err)
	}

	// Create a test and a live secret key. A key can only create keys of its
	// own mode, so the account's first live key must come from here. The mode
	// is set in two places that must agree: app.livemode gives the key's row
	// and its audit row their mode, and ctx gives the key its prefix.
	mintSecret := func(livemode bool, name string) (string, error) {
		mode := "off"
		if livemode {
			mode = "on"
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.livemode', $1, true)`, mode); err != nil {
			return "", fmt.Errorf("create %s: set livemode: %w", name, err)
		}
		created, err := deps.CreateKeyTx(postgres.WithLivemode(ctx, livemode), tx, tenantID, auth.CreateKeyInput{Name: name, KeyType: auth.KeyTypeSecret})
		if err != nil {
			return "", fmt.Errorf("create %s: %w", name, err)
		}
		return created.RawKey, nil
	}
	testSecretKey, err := mintSecret(false, "Bootstrap Key (Test)")
	if err != nil {
		return BootstrapResult{}, err
	}
	liveSecretKey, err := mintSecret(true, "Bootstrap Key (Live)")
	if err != nil {
		return BootstrapResult{}, err
	}

	// Set live mode for the owner user and the audit rows of the tenant and
	// the owner. None of them belongs to a mode, but an audit row must have one.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.livemode', 'on', true)`); err != nil {
		return BootstrapResult{}, fmt.Errorf("set livemode: %w", err)
	}
	ownerUser, err := deps.CreateUserTx(ctx, tx, ownerEmail, passwordHash, tenantID, "owner")
	if err != nil {
		return BootstrapResult{}, err
	}

	// Record in the new tenant's own audit log when it and its owner were
	// created (ADR-090). The actor is the system, because nobody has signed in
	// yet.
	if deps.AuditLogger != nil {
		if err := deps.AuditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionCreate,
			ResourceType:  "tenant",
			ResourceID:    tenantID,
			ResourceLabel: tenantName,
			// Store the owner's ID, not their email address. Audit rows are
			// never changed, so an address here could never be erased.
			Metadata: map[string]any{
				"action":        "bootstrap_provisioned",
				"owner_user_id": ownerUser.ID,
			},
		}); err != nil {
			return BootstrapResult{}, fmt.Errorf("audit bootstrap tenant: %w", err)
		}

		if err := deps.AuditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:       domain.AuditActionCreate,
			ResourceType: "user",
			ResourceID:   ownerUser.ID,
			Metadata: map[string]any{
				"action": "bootstrap_provisioned",
				"role":   "owner",
			},
		}); err != nil {
			return BootstrapResult{}, fmt.Errorf("audit bootstrap owner: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return BootstrapResult{}, err
	}

	return BootstrapResult{
		Tenant:            createdTenant,
		OwnerUser:         ownerUser,
		OwnerPassword:     ownerPassword,
		PasswordGenerated: generated,
		TestSecretKey:     testSecretKey,
		LiveSecretKey:     liveSecretKey,
	}, nil
}

// generatePassword returns 24 random hex characters (96 bits), more than the
// 12 a password needs.
func generatePassword() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
