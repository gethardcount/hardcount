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

// Store keeps each tenant's Stripe keys, encrypted. Most methods return only
// what may be shown, such as the last four characters. GetPlaintext and
// GetByID return secrets.
//
// Upsert, MarkVerified, ListByTenant, SetWebhookSecret and Delete run as the
// caller in ctx (callerTx), for the routes under /v1/settings/stripe.
// Row-level security refuses another tenant's row and the caller's other mode.
// Keep the tenant_id and livemode filters in their SQL all the same: without
// them, a call that names another row would change the caller's own.
//
// The other methods run under TxBypass:
//
//   - GetByID serves Stripe's webhook, which finds its row before it knows the
//     tenant or the mode;
//   - ListAccounts lists every tenant for the restore catch-up;
//   - GetPlaintext, MarkVerifyFailed and ClearKeyRejected serve Hardcount's
//     calls to Stripe, from background jobs too. They filter by tenant_id and
//     livemode themselves.
type Store struct {
	db  *postgres.DB
	enc *crypto.Encryptor
}

func NewStore(db *postgres.DB) *Store {
	return &Store{db: db, enc: crypto.NewNoop()}
}

// callerTx opens a TxTenant transaction for the tenant and mode on ctx. Never
// pass it a tenant from a method's arguments: row-level security would then
// check a row only against the tenant the row itself names.
//
// With no tenant on ctx it returns postgres.ErrTenantUnset, and with no mode
// postgres.ErrLivemodeUnset.
func (s *Store) callerTx(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, postgres.TxTenant, auth.TenantID(ctx))
}

// SetEncryptor sets what encrypts the secret key and the webhook secret. With
// nil they are stored as plain text, which is only for local development
// without HARDCOUNT_ENCRYPTION_KEY.
func (s *Store) SetEncryptor(enc *crypto.Encryptor) {
	if enc == nil {
		s.enc = crypto.NewNoop()
		return
	}
	s.enc = enc
}

// UpsertInput is a connection to store, its secrets not yet encrypted.
// ConnectInput is the same as the API receives it.
type UpsertInput struct {
	TenantID       string
	Livemode       bool
	SecretKey      string
	PublishableKey string
	WebhookSecret  string // optional on initial connect
}

// PlaintextSecrets is a connection's secrets, decrypted, to call Stripe or to
// check a webhook's signature. Never log it or send it in an answer.
type PlaintextSecrets struct {
	SecretKey     string
	WebhookSecret string
	// KeyRefused is true when Stripe refused this key
	// (domain.StripeKeyRefused). A check that got no answer from Stripe
	// ("unavailable") is not a refusal.
	KeyRefused bool
}

// Upsert saves the tenant's connection for one mode, new or in place of the
// old one, and returns it without secrets. It runs as the caller in ctx: the
// database refuses a row of another tenant or mode (SQLSTATE 42501).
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

// MarkVerified records that Stripe accepted the key, and the Stripe account it
// belongs to. It clears the last error. It runs as the caller in ctx, so a row
// of another tenant or mode does not change.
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

// MarkVerifyFailed records why a check of the key failed: Stripe's own
// sentence, and the kind (VerifyErrorRejected or VerifyErrorUnavailable). The
// keys stay, because Stripe may only be down for a moment.
//
// It writes nothing when the row has this error and kind already, because
// every charge that meets a refused key calls it.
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

// ClearKeyRejected removes a "rejected" mark, and no other, once a charge has
// gone through with the stored key. The mark was then out of date: a late
// charge on the old key may have set it after the key was changed, or the
// operator gave the same key its missing permission in Stripe.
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

// ListByTenant returns the tenant's connection in the caller's mode, without
// secrets. It runs as the caller in ctx, so row-level security shows one row
// at most, and none for another tenant's ID.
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

// ListAccounts returns every tenant and mode with stored Stripe keys, without
// secrets, by tenant with live mode first. It is for `hardcount restore
// catch-up`, which reads the Stripe events of every account (ADR-135).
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

// GetPlaintext returns the decrypted secrets of the tenant's connection for
// one mode. No API route returns them.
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

// SetWebhookSecret saves the webhook secret of an existing connection. Without
// one it returns errs.ErrNotFound: the API keys come first. It runs as the
// caller in ctx, so a row of another tenant or mode is not found.
//
// It leaves the result of the last key check as it is, because Stripe was not
// asked again.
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

// EndpointLookup is what the webhook handler needs to check a signature and
// then handle the event. The tenant and the mode come from the stored row,
// never from the URL or the event, so an event cannot name another tenant.
type EndpointLookup struct {
	ID            string
	TenantID      string
	Livemode      bool
	WebhookSecret string
}

// GetByID returns the connection behind a webhook endpoint's ID (hc_spc_…),
// with its webhook secret decrypted. It returns errs.ErrNotFound when the
// tenant has disconnected.
//
// The ID is in the endpoint's URL and is no secret. Knowing it is not enough:
// a webhook must be signed with the webhook secret.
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
		// The API keys are saved but no webhook secret is. Answer "not found",
		// so no unsigned event is accepted.
		return EndpointLookup{}, errs.ErrNotFound
	}

	secret, err := s.enc.Decrypt(webhookEnc.String)
	if err != nil {
		return EndpointLookup{}, fmt.Errorf("decrypt webhook secret: %w", err)
	}
	out.WebhookSecret = secret
	return out, nil
}

// Delete removes the tenant's connection for one mode, or returns
// errs.ErrNotFound. It runs as the caller in ctx, so a row of another tenant
// or mode is not found.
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

// keyPrefix returns the first 12 characters of a key, to show it as the Stripe
// dashboard does ("sk_live_51ab••••••••wxyz"). That is its type and 4 more
// characters: enough to tell keys apart, and no help in guessing one.
func keyPrefix(s string) string {
	const n = 12
	if len(s) > n {
		return s[:n]
	}
	return s
}
