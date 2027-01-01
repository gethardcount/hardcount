package tenantstripe

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Store persists per-tenant Stripe credentials with secrets encrypted at rest.
// A request-scoped view returns metadata only (last4 + verified status); the
// internal path returns plaintext secrets for making Stripe API calls.
//
// Upsert, MarkVerified, ListByTenant, SetWebhookSecret and Delete run as the
// caller in ctx (see callerTx). Only the Stripe connection routes
// (/v1/settings/stripe) reach them. Their arguments name the row, and
// row-level security refuses a row of another tenant or of the caller's other
// mode. Keep the tenant_id and livemode filters in their SQL: without them, a
// call naming another row would act on the caller's own row instead.
//
// The other methods run under TxBypass. GetByID must: the inbound Stripe
// webhook finds its row by endpoint id before it knows the tenant or mode.
// ListAccounts lists every tenant for the restore catch-up. GetPlaintext,
// MarkVerifyFailed and ClearKeyRejected serve the calls Hardcount makes to
// Stripe, from background jobs as well as requests, and filter by tenant_id
// and livemode in their own WHERE clauses.
type Store struct {
	db  *postgres.DB
	enc *crypto.Encryptor
}

func NewStore(db *postgres.DB) *Store {
	return &Store{db: db, enc: crypto.NewNoop()}
}

// callerTx opens a TxTenant transaction as the caller in ctx: the tenant the
// auth middleware set (auth.TenantID) and the mode (postgres.WithLivemode).
// It never takes the tenant from a method's arguments: row-level security
// would then check a row against the tenant the row itself names. A ctx
// without the tenant returns postgres.ErrTenantUnset, and one without the
// mode returns postgres.ErrLivemodeUnset, before anything opens.
func (s *Store) callerTx(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, postgres.TxTenant, auth.TenantID(ctx))
}

// SetEncryptor wires the AES-GCM encryptor used for secret_key and
// webhook_secret columns. When nil / noop, values are stored as plaintext —
// still acceptable in local-dev (no HARDCOUNT_ENCRYPTION_KEY) but the encrypted
// path is mandatory in production.
func (s *Store) SetEncryptor(enc *crypto.Encryptor) {
	if enc == nil {
		s.enc = crypto.NewNoop()
		return
	}
	s.enc = enc
}

// UpsertInput is the plaintext input passed to the store. It never lands on
// disk untransformed — only last4 suffixes and the encrypted envelope do.
// The service-level ConnectInput (in service.go) is the HTTP-facing shape;
// this is its storage-facing counterpart.
type UpsertInput struct {
	TenantID       string
	Livemode       bool
	SecretKey      string
	PublishableKey string
	WebhookSecret  string // optional on initial connect
}

// PlaintextSecrets carries the decrypted credentials needed to build a Stripe
// client or verify a webhook signature. Callers must treat it as sensitive —
// never log, never serialize to the API surface.
type PlaintextSecrets struct {
	SecretKey     string
	WebhookSecret string
	// KeyRefused: Stripe refused this key (domain.StripeKeyRefused). A check
	// that never reached Stripe ("unavailable") is not a refusal.
	KeyRefused bool
}

// Upsert writes a new credential row or updates the existing one for
// (tenant, livemode). Returns the public view (no secrets). It runs as the
// caller in ctx: a row of another tenant or mode is refused by the database
// (SQLSTATE 42501).
func (s *Store) Upsert(ctx context.Context, in UpsertInput) (domain.StripeProviderCredentials, error) {
	if in.TenantID == "" {
		return domain.StripeProviderCredentials{}, errs.Required("tenant_id")
	}
	if in.SecretKey == "" {
		return domain.StripeProviderCredentials{}, errs.Required("secret_key")
	}
	if in.PublishableKey == "" {
		return domain.StripeProviderCredentials{}, errs.Required("publishable_key")
	}

	secretEnc, err := s.enc.Encrypt(in.SecretKey)
	if err != nil {
		return domain.StripeProviderCredentials{}, fmt.Errorf("encrypt secret key: %w", err)
	}
	secretLast4 := last4(in.SecretKey)
	secretPrefix := keyPrefix(in.SecretKey)

	var webhookEnc, webhookLast4 sql.NullString
	if in.WebhookSecret != "" {
		enc, err := s.enc.Encrypt(in.WebhookSecret)
		if err != nil {
			return domain.StripeProviderCredentials{}, fmt.Errorf("encrypt webhook secret: %w", err)
		}
		webhookEnc = sql.NullString{String: enc, Valid: true}
		webhookLast4 = sql.NullString{String: last4(in.WebhookSecret), Valid: true}
	}

	tx, err := s.callerTx(ctx)
	if err != nil {
		return domain.StripeProviderCredentials{}, err
	}
	defer func() { _ = tx.Rollback() }()

	const q = `
		INSERT INTO stripe_provider_credentials (
			tenant_id, livemode,
			secret_key_encrypted, secret_key_last4, secret_key_prefix, publishable_key,
			webhook_secret_encrypted, webhook_secret_last4
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (tenant_id, livemode) DO UPDATE SET
			secret_key_encrypted     = EXCLUDED.secret_key_encrypted,
			secret_key_last4         = EXCLUDED.secret_key_last4,
			secret_key_prefix        = EXCLUDED.secret_key_prefix,
			publishable_key          = EXCLUDED.publishable_key,
			webhook_secret_encrypted = COALESCE(EXCLUDED.webhook_secret_encrypted, stripe_provider_credentials.webhook_secret_encrypted),
			webhook_secret_last4     = COALESCE(EXCLUDED.webhook_secret_last4, stripe_provider_credentials.webhook_secret_last4),
			verified_at              = NULL,
			last_verified_error      = NULL,
			last_verified_error_kind = NULL,
			updated_at               = NOW()
		RETURNING id, tenant_id, livemode, stripe_account_id, stripe_account_name,
			secret_key_prefix, secret_key_last4, publishable_key, webhook_secret_last4,
			(webhook_secret_encrypted IS NOT NULL),
			verified_at, last_verified_error, last_verified_error_kind, created_at, updated_at
	`

	row := tx.QueryRowContext(ctx, q,
		in.TenantID, in.Livemode,
		secretEnc, secretLast4, secretPrefix, in.PublishableKey,
		webhookEnc, webhookLast4,
	)

	out, err := scanPublic(row)
	if err != nil {
		return domain.StripeProviderCredentials{}, fmt.Errorf("upsert stripe credentials: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.StripeProviderCredentials{}, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

// MarkVerified stamps verified_at, clears last_verified_error, and records
// the verified Stripe account identity returned by Stripe on a successful
// V1Accounts.Retrieve call. It runs as the caller in ctx, so a row of another
// tenant or mode is left alone.
func (s *Store) MarkVerified(ctx context.Context, tenantID string, livemode bool, accountID, accountName string) error {
	tx, err := s.callerTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		UPDATE stripe_provider_credentials
		SET stripe_account_id    = $3,
		    stripe_account_name  = $4,
		    verified_at          = NOW(),
		    last_verified_error  = NULL,
		    last_verified_error_kind = NULL,
		    updated_at           = NOW()
		WHERE tenant_id = $1 AND livemode = $2
	`, tenantID, livemode, accountID, accountName)
	if err != nil {
		return fmt.Errorf("mark verified: %w", err)
	}
	return tx.Commit()
}

// MarkVerifyFailed records the error from a failed verify attempt: Stripe's
// own sentence and the kind of failure (VerifyErrorRejected or
// VerifyErrorUnavailable). The row remains present — the operator may have a
// transient Stripe outage, and we don't want to drop credentials they'll
// still need. A row already holding this error and kind is left alone: a
// refused key is marked by every charge that meets it, until it is fixed.
func (s *Store) MarkVerifyFailed(ctx context.Context, tenantID string, livemode bool, errMsg, kind string) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		UPDATE stripe_provider_credentials
		SET last_verified_error      = $3,
		    last_verified_error_kind = $4,
		    updated_at               = NOW()
		WHERE tenant_id = $1 AND livemode = $2
		  AND (last_verified_error, last_verified_error_kind) IS DISTINCT FROM ($3::text, $4::text)
	`, tenantID, livemode, errMsg, kind)
	if err != nil {
		return fmt.Errorf("mark verify failed: %w", err)
	}
	return tx.Commit()
}

// ClearKeyRejected removes a "rejected" mark once a charge has gone through
// with the stored key: the key works, whatever marked it (a 401 from a charge
// still running on the old key after a rotation, or a 403 the operator fixed
// by granting the permission in Stripe, where the key itself is unchanged).
// Other marks are left alone. A row without the mark matches nothing.
func (s *Store) ClearKeyRejected(ctx context.Context, tenantID string, livemode bool) error {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		UPDATE stripe_provider_credentials
		SET last_verified_error      = NULL,
		    last_verified_error_kind = NULL,
		    updated_at               = NOW()
		WHERE tenant_id = $1 AND livemode = $2
		  AND last_verified_error_kind = $3
	`, tenantID, livemode, VerifyErrorRejected)
	if err != nil {
		return fmt.Errorf("clear key rejected: %w", err)
	}
	return tx.Commit()
}

// ListByTenant returns the public view (no secrets) of the tenant's
// connection in the caller's mode. It runs as the caller in ctx, so row-level
// security shows at most one row: the caller's own tenant and mode. Another
// tenant's ID returns no rows.
func (s *Store) ListByTenant(ctx context.Context, tenantID string) ([]domain.StripeProviderCredentials, error) {
	tx, err := s.callerTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, tenant_id, livemode, stripe_account_id, stripe_account_name,
		       secret_key_prefix, secret_key_last4, publishable_key, webhook_secret_last4,
		       (webhook_secret_encrypted IS NOT NULL),
		       verified_at, last_verified_error, last_verified_error_kind, created_at, updated_at
		FROM stripe_provider_credentials
		WHERE tenant_id = $1
	`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list stripe credentials: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.StripeProviderCredentials
	for rows.Next() {
		c, err := scanPublic(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Account is one Stripe connection: a tenant and the mode its keys are for.
type Account struct {
	TenantID string
	Livemode bool
}

// ListAccounts returns every tenant and mode with stored Stripe keys, across
// all tenants, ordered by tenant with live mode first. Its one caller is the
// restore catch-up (`hardcount restore catch-up`, ADR-135), which reads the
// Stripe events of every account. It returns no secrets.
func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return nil, err
	}
	defer postgres.Rollback(tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT tenant_id, livemode FROM stripe_provider_credentials
		ORDER BY tenant_id, livemode DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("list stripe accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Account
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.TenantID, &a.Livemode); err != nil {
			return nil, fmt.Errorf("scan stripe account: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetPlaintext returns the decrypted secrets for a specific (tenant, mode).
// Used by the Stripe client resolver and webhook verifier — never exposed
// over the API.
func (s *Store) GetPlaintext(ctx context.Context, tenantID string, livemode bool) (PlaintextSecrets, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return PlaintextSecrets{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var secretEnc string
	var webhookEnc sql.NullString
	var refused bool
	err = tx.QueryRowContext(ctx, `
		SELECT secret_key_encrypted, webhook_secret_encrypted,
		       COALESCE(last_verified_error, '') <> ''
		         AND last_verified_error_kind IS DISTINCT FROM 'unavailable'
		FROM stripe_provider_credentials
		WHERE tenant_id = $1 AND livemode = $2
	`, tenantID, livemode).Scan(&secretEnc, &webhookEnc, &refused)
	if errors.Is(err, sql.ErrNoRows) {
		return PlaintextSecrets{}, errs.ErrNotFound
	}
	if err != nil {
		return PlaintextSecrets{}, fmt.Errorf("load stripe credentials: %w", err)
	}

	out := PlaintextSecrets{KeyRefused: refused}
	if out.SecretKey, err = s.enc.Decrypt(secretEnc); err != nil {
		return PlaintextSecrets{}, fmt.Errorf("decrypt secret key: %w", err)
	}
	if webhookEnc.Valid {
		if out.WebhookSecret, err = s.enc.Decrypt(webhookEnc.String); err != nil {
			return PlaintextSecrets{}, fmt.Errorf("decrypt webhook secret: %w", err)
		}
	}
	return out, nil
}

// SetWebhookSecret updates only the webhook_secret_encrypted / _last4 columns
// on an existing (tenant, livemode) row. Returns errs.ErrNotFound when no row
// exists — the tenant must complete Connect (API keys) first. It runs as the
// caller in ctx, so a row of another tenant or mode is not found. The API-key
// verify status is left untouched: verified_at / last_verified_error are
// unchanged because we haven't re-probed Stripe.
func (s *Store) SetWebhookSecret(ctx context.Context, tenantID string, livemode bool, plaintext string) (domain.StripeProviderCredentials, error) {
	if tenantID == "" {
		return domain.StripeProviderCredentials{}, errs.Required("tenant_id")
	}
	if plaintext == "" {
		return domain.StripeProviderCredentials{}, errs.Required("webhook_secret")
	}

	enc, err := s.enc.Encrypt(plaintext)
	if err != nil {
		return domain.StripeProviderCredentials{}, fmt.Errorf("encrypt webhook secret: %w", err)
	}
	lastFour := last4(plaintext)

	tx, err := s.callerTx(ctx)
	if err != nil {
		return domain.StripeProviderCredentials{}, err
	}
	defer func() { _ = tx.Rollback() }()

	const q = `
		UPDATE stripe_provider_credentials
		SET webhook_secret_encrypted = $3,
		    webhook_secret_last4     = $4,
		    updated_at               = NOW()
		WHERE tenant_id = $1 AND livemode = $2
		RETURNING id, tenant_id, livemode, stripe_account_id, stripe_account_name,
			secret_key_prefix, secret_key_last4, publishable_key, webhook_secret_last4,
			(webhook_secret_encrypted IS NOT NULL),
			verified_at, last_verified_error, last_verified_error_kind, created_at, updated_at
	`

	row := tx.QueryRowContext(ctx, q, tenantID, livemode, enc, lastFour)
	out, err := scanPublic(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.StripeProviderCredentials{}, errs.ErrNotFound
	}
	if err != nil {
		return domain.StripeProviderCredentials{}, fmt.Errorf("update webhook secret: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.StripeProviderCredentials{}, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

// EndpointLookup is the narrow view returned by GetByID — enough to verify a
// webhook signature and then process the event under the owning tenant.
// Tenant/livemode come from the row itself, not the URL or payload, so a
// forged Stripe-Signature cannot misroute an event.
type EndpointLookup struct {
	ID            string
	TenantID      string
	Livemode      bool
	WebhookSecret string
}

// GetByID resolves an opaque webhook endpoint id (hc_spc_XXX, exposed in the
// Stripe dashboard's endpoint URL) to the owning tenant and the decrypted
// webhook signing secret. Returns errs.ErrNotFound when the row is gone
// (tenant disconnected or rotated).
//
// Defense in depth: the id is not a secret — it's in the URL anyone can see
// — but knowing it doesn't grant anything, because forging a webhook still
// requires the per-endpoint whsec_ secret to produce a matching HMAC.
func (s *Store) GetByID(ctx context.Context, id string) (EndpointLookup, error) {
	if id == "" {
		return EndpointLookup{}, errs.Required("id")
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		return EndpointLookup{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var out EndpointLookup
	var webhookEnc sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, livemode, webhook_secret_encrypted
		FROM stripe_provider_credentials
		WHERE id = $1
	`, id).Scan(&out.ID, &out.TenantID, &out.Livemode, &webhookEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return EndpointLookup{}, errs.ErrNotFound
	}
	if err != nil {
		return EndpointLookup{}, fmt.Errorf("load stripe credentials by id: %w", err)
	}
	if !webhookEnc.Valid {
		// Row exists but no webhook secret registered yet — tenant connected
		// API keys but never completed the webhook half. Treat as not found
		// so the handler 404s rather than accepting unsigned events.
		return EndpointLookup{}, errs.ErrNotFound
	}

	secret, err := s.enc.Decrypt(webhookEnc.String)
	if err != nil {
		return EndpointLookup{}, fmt.Errorf("decrypt webhook secret: %w", err)
	}
	out.WebhookSecret = secret
	return out, nil
}

// Delete removes the credentials for a single (tenant, mode). Returns
// errs.ErrNotFound when no row exists. It runs as the caller in ctx, so a row
// of another tenant or mode is not found.
func (s *Store) Delete(ctx context.Context, tenantID string, livemode bool) error {
	tx, err := s.callerTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		DELETE FROM stripe_provider_credentials
		WHERE tenant_id = $1 AND livemode = $2
	`, tenantID, livemode)
	if err != nil {
		return fmt.Errorf("delete stripe credentials: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return errs.ErrNotFound
	}
	return tx.Commit()
}

// --- helpers ---

type rowScanner interface {
	Scan(dest ...any) error
}

func scanPublic(r rowScanner) (domain.StripeProviderCredentials, error) {
	var c domain.StripeProviderCredentials
	var accountID, accountName, webhookLast4, verifyErr, verifyErrKind sql.NullString
	var verifiedAt sql.NullTime
	err := r.Scan(
		&c.ID, &c.TenantID, &c.Livemode,
		&accountID, &accountName,
		&c.SecretKeyPrefix, &c.SecretKeyLast4, &c.PublishableKey, &webhookLast4, &c.HasWebhookSecret,
		&verifiedAt, &verifyErr, &verifyErrKind, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return c, err
	}
	c.StripeAccountID = accountID.String
	c.StripeAccountName = accountName.String
	c.WebhookSecretLast4 = webhookLast4.String
	c.LastVerifiedError = verifyErr.String
	c.LastVerifiedErrorKind = verifyErrKind.String
	if verifiedAt.Valid {
		t := verifiedAt.Time
		c.VerifiedAt = &t
	}
	return c, nil
}

func last4(s string) string {
	if len(s) <= 4 {
		return s
	}
	return s[len(s)-4:]
}

// keyPrefix captures the leading portion of a Stripe API key to display
// Stripe-dashboard-style ("sk_live_51ab••••••••wxyz"). 12 chars covers the
// type prefix (sk_live_ / rk_test_ / etc., 8 chars) plus 4 account-identifying
// chars — matches what tenants see in their Stripe dashboard, enough to tell
// keys apart at a glance, too short to be useful to an attacker.
func keyPrefix(s string) string {
	const n = 12
	if len(s) > n {
		return s[:n]
	}
	return s
}
