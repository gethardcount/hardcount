package domain

import "time"

// StripeProviderCredentials holds a tenant's connection to its own Stripe
// account for one mode (live or test). Hardcount is a billing engine, not a
// merchant of record. Tenants bring their own Stripe accounts, and Hardcount
// runs billing through the keys they supply. Secret keys and webhook signing
// secrets are encrypted at rest. The plaintext exists only in transit
// (Connect call → Stripe verify → DB row).
type StripeProviderCredentials struct {
	ID                 string     `json:"id"`
	TenantID           string     `json:"tenant_id"`
	Livemode           bool       `json:"livemode"`
	StripeAccountID    string     `json:"stripe_account_id,omitempty"`
	StripeAccountName  string     `json:"stripe_account_name,omitempty"`
	SecretKeyPrefix    string     `json:"secret_key_prefix,omitempty"`
	SecretKeyLast4     string     `json:"secret_key_last4"`
	PublishableKey     string     `json:"publishable_key"`
	WebhookSecretLast4 string     `json:"webhook_secret_last4,omitempty"`
	HasWebhookSecret   bool       `json:"has_webhook_secret"`
	VerifiedAt         *time.Time `json:"verified_at,omitempty"`
	LastVerifiedError  string     `json:"last_verified_error,omitempty"`
	// LastVerifiedErrorKind says what kind of failure LastVerifiedError is:
	// "rejected" (Stripe refused the key) or "unavailable" (Stripe was not
	// reached, or answered 429/5xx, so the key was not checked). Empty when
	// the check passed, and on rows that failed before migration 0178.
	LastVerifiedErrorKind string    `json:"last_verified_error_kind,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// StripeKeyState is what a tenant's stored Stripe key can do in one mode. The
// dashboard's stripeKeyState (web-v2/src/lib/stripeVerify.ts) reads the same
// columns the same way.
type StripeKeyState string

const (
	// StripeKeyNone: no key is stored for the mode.
	StripeKeyNone StripeKeyState = "none"
	// StripeKeyRefused: Stripe refused the stored key, when it was saved or
	// when a charge used it. Saving a key Stripe accepts, or a charge that
	// goes through, clears it.
	StripeKeyRefused StripeKeyState = "refused"
	// StripeKeyConnected: a key is stored and Stripe has not refused it.
	StripeKeyConnected StripeKeyState = "connected"
)
