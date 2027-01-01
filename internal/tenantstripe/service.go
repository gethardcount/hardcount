// Package tenantstripe keeps each tenant's Stripe keys and webhook secrets, one
// connection for each mode, and serves the settings page that changes them.
package tenantstripe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// StripeClientFactory returns a Stripe client for a secret key. Tests pass one
// that makes no network call.
type StripeClientFactory func(secretKey string) *stripe.Client

// Service saves a tenant's Stripe keys and checks them with Stripe at once, so
// the operator learns now, and not at the first failed charge, that a key is
// wrong.
type Service struct {
	store  *Store
	newCli StripeClientFactory
	logger *slog.Logger
}

func NewService(store *Store, newCli StripeClientFactory) *Service {
	return &Service{
		store:  store,
		newCli: newCli,
		logger: slog.Default(),
	}
}

// ConnectInput is the body of POST /v1/settings/stripe. The tenant is the
// caller's, never in the body.
type ConnectInput struct {
	Livemode       bool   `json:"livemode"`
	SecretKey      string `json:"secret_key"`
	PublishableKey string `json:"publishable_key"`
	WebhookSecret  string `json:"webhook_secret,omitempty"`
}

// checkMode returns errs.ErrForbidden when livemode is not the caller's own
// mode: the mode an API key was made in, or the one a dashboard session is in.
// Each mode has its own Stripe connection.
//
// Every write here calls it first. So the write and its audit row are in the
// mode of the connection they change. A ctx without a mode is a bug, and
// returns postgres.ErrLivemodeUnset.
func checkMode(ctx context.Context, livemode bool) error {
	own, err := postgres.Livemode(ctx)
	if err != nil {
		return err
	}
	if own == livemode {
		return nil
	}
	ownLabel, other := domain.ModeName(own), domain.ModeName(livemode)
	return errs.Forbidden(fmt.Sprintf(
		"a %s-mode request can manage only the %s-mode Stripe connection: for %s mode, use a %s-mode key or switch the dashboard to %s mode",
		ownLabel, ownLabel, other, other, other))
}

// Connect checks the form of the keys, saves them, and then asks Stripe
// whether the secret key works and whose it is.
//
// If Stripe refuses it or does not answer, the keys stay saved. The dashboard
// shows why, and the operator need not enter them again. A mode that is not
// the caller's is errs.ErrForbidden, and nothing is saved or sent.
func (s *Service) Connect(ctx context.Context, tenantID string, in ConnectInput) (domain.StripeProviderCredentials, error) {
	if tenantID == "" {
		return domain.StripeProviderCredentials{}, errs.Required("tenant_id")
	}
	if err := checkMode(ctx, in.Livemode); err != nil {
		return domain.StripeProviderCredentials{}, err
	}
	in.SecretKey = strings.TrimSpace(in.SecretKey)
	in.PublishableKey = strings.TrimSpace(in.PublishableKey)
	in.WebhookSecret = strings.TrimSpace(in.WebhookSecret)

	if err := validateKeyShape(in.SecretKey, in.PublishableKey, in.WebhookSecret, in.Livemode); err != nil {
		return domain.StripeProviderCredentials{}, err
	}

	creds, err := s.store.Upsert(ctx, UpsertInput{
		TenantID:       tenantID,
		Livemode:       in.Livemode,
		SecretKey:      in.SecretKey,
		PublishableKey: in.PublishableKey,
		WebhookSecret:  in.WebhookSecret,
	})
	if err != nil {
		return domain.StripeProviderCredentials{}, err
	}

	// Ask Stripe for the account of this key. An answer means the key works.
	sc := s.newCli(in.SecretKey)
	acct, verifyErr := sc.V1Accounts.Retrieve(ctx, nil)
	if verifyErr != nil {
		kind, msg := describeVerifyError(verifyErr)
		if err := s.store.MarkVerifyFailed(ctx, tenantID, in.Livemode, msg, kind); err != nil {
			s.logger.ErrorContext(ctx, "mark stripe verify failed", "error", err)
		}
		creds.LastVerifiedError = msg
		creds.LastVerifiedErrorKind = kind
		return creds, nil // return creds with error surfaced on the row, not as a 5xx
	}

	name := accountDisplayName(acct)
	if err := s.store.MarkVerified(ctx, tenantID, in.Livemode, acct.ID, name); err != nil {
		return creds, fmt.Errorf("mark verified: %w", err)
	}
	creds.StripeAccountID = acct.ID
	creds.StripeAccountName = name
	now := time.Now().UTC()
	creds.VerifiedAt = &now
	creds.LastVerifiedError = ""

	return creds, nil
}

// List returns the connection of the caller's own mode, without secrets, as a
// list of one or none. With no tenant on ctx it returns
// postgres.ErrTenantUnset, and with no mode postgres.ErrLivemodeUnset.
func (s *Service) List(ctx context.Context, tenantID string) ([]domain.StripeProviderCredentials, error) {
	if tenantID == "" {
		return nil, errs.Required("tenant_id")
	}
	return s.store.ListByTenant(ctx, tenantID)
}

// Delete removes the connection of one mode. It returns errs.ErrNotFound when
// there is none, and errs.ErrForbidden when the mode is not the caller's.
func (s *Service) Delete(ctx context.Context, tenantID string, livemode bool) error {
	if tenantID == "" {
		return errs.Required("tenant_id")
	}
	if err := checkMode(ctx, livemode); err != nil {
		return err
	}
	return s.store.Delete(ctx, tenantID, livemode)
}

// SetWebhookSecret saves the webhook secret. The operator has it only after
// they connect the API keys and add the endpoint in Stripe, so this must not
// ask for the keys again.
//
// Stripe is not asked to check it. A wrong one shows when the next webhook
// fails its signature check. It returns errs.ErrNotFound when no API keys are
// saved, and errs.ErrForbidden when the mode is not the caller's.
func (s *Service) SetWebhookSecret(ctx context.Context, tenantID string, livemode bool, secret string) (domain.StripeProviderCredentials, error) {
	if tenantID == "" {
		return domain.StripeProviderCredentials{}, errs.Required("tenant_id")
	}
	if err := checkMode(ctx, livemode); err != nil {
		return domain.StripeProviderCredentials{}, err
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return domain.StripeProviderCredentials{}, errs.Required("webhook_secret")
	}
	if !strings.HasPrefix(secret, "whsec_") {
		return domain.StripeProviderCredentials{}, errs.Invalid("webhook_secret", `must start with "whsec_"`)
	}
	return s.store.SetWebhookSecret(ctx, tenantID, livemode, secret)
}

// GetPlaintext returns the decrypted secrets for a tenant and mode. No API
// route uses it.
func (s *Service) GetPlaintext(ctx context.Context, tenantID string, livemode bool) (PlaintextSecrets, error) {
	return s.store.GetPlaintext(ctx, tenantID, livemode)
}

// ListAccounts returns every tenant and mode with stored Stripe keys, for the
// restore catch-up. No API route uses it.
func (s *Service) ListAccounts(ctx context.Context) ([]Account, error) {
	return s.store.ListAccounts(ctx)
}

// MarkKeyRejected records that Stripe refused the key when a charge used it:
// 401, or 403 for a restricted key without the permission. Settings → Payments
// then shows it, as it shows a failed Connect. Connecting again clears it, and
// so does the next charge that goes through (ClearKeyRejected). Service
// implements payment.StripeKeyHealth.
func (s *Service) MarkKeyRejected(ctx context.Context, tenantID string, livemode bool, stripeMessage string) error {
	return s.store.MarkVerifyFailed(ctx, tenantID, livemode, stripeMessage, VerifyErrorRejected)
}

// ClearKeyRejected removes that mark once a charge has gone through with the
// stored key.
func (s *Service) ClearKeyRejected(ctx context.Context, tenantID string, livemode bool) error {
	return s.store.ClearKeyRejected(ctx, tenantID, livemode)
}

// LookupEndpoint returns the tenant and the webhook secret of an endpoint ID.
// The webhook handler calls it before it checks an event's signature.
func (s *Service) LookupEndpoint(ctx context.Context, endpointID string) (EndpointLookup, error) {
	return s.store.GetByID(ctx, endpointID)
}

// Kinds of a failed key check, stored in last_verified_error_kind.
const (
	// VerifyErrorRejected: Stripe refused the key (a 4xx). It is wrong,
	// revoked, or restricted without access to the account.
	VerifyErrorRejected = "rejected"
	// VerifyErrorUnavailable: Stripe did not answer, or answered 429 or 5xx,
	// so nothing is known about the key.
	VerifyErrorUnavailable = "unavailable"
)

// describeVerifyError returns the kind of a failed key check and one sentence
// for the operator: Stripe's own when it answered, else the error's text.
func describeVerifyError(err error) (kind, msg string) {
	var se *stripe.Error
	if errors.As(err, &se) {
		msg = strings.TrimSpace(se.Msg)
		if msg == "" {
			msg = fmt.Sprintf("Stripe answered with HTTP %d.", se.HTTPStatusCode)
		}
		kind = VerifyErrorUnavailable
		if se.HTTPStatusCode >= 400 && se.HTTPStatusCode < 500 && se.HTTPStatusCode != http.StatusTooManyRequests {
			kind = VerifyErrorRejected
		}
		return kind, msg
	}
	return VerifyErrorUnavailable, err.Error()
}

// validateKeyShape refuses a key whose prefix is wrong, such as a live key for
// test mode, before anything is saved. The error names the field. Whether the
// key works, only Stripe can say.
func validateKeyShape(secret, publishable, webhook string, livemode bool) error {
	wantSK := "sk_test_"
	wantPK := "pk_test_"
	if livemode {
		wantSK = "sk_live_"
		wantPK = "pk_live_"
	}

	// Restricted keys (rk_test_ / rk_live_) are also valid for secret.
	secretPrefixes := []string{wantSK, strings.Replace(wantSK, "sk_", "rk_", 1)}
	if !hasAnyPrefix(secret, secretPrefixes) {
		return errs.Invalid("secret_key", fmt.Sprintf("must start with %q for this mode", wantSK))
	}
	if !strings.HasPrefix(publishable, wantPK) {
		return errs.Invalid("publishable_key", fmt.Sprintf("must start with %q for this mode", wantPK))
	}
	if webhook != "" && !strings.HasPrefix(webhook, "whsec_") {
		return errs.Invalid("webhook_secret", `must start with "whsec_"`)
	}
	return nil
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// accountDisplayName returns the account's business name, or else its
// dashboard name, or else its email.
func accountDisplayName(acct *stripe.Account) string {
	if acct == nil {
		return ""
	}
	if acct.BusinessProfile != nil && acct.BusinessProfile.Name != "" {
		return acct.BusinessProfile.Name
	}
	if acct.Settings != nil && acct.Settings.Dashboard != nil && acct.Settings.Dashboard.DisplayName != "" {
		return acct.Settings.Dashboard.DisplayName
	}
	return acct.Email
}
