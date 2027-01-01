package payment

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
)

// stripeHTTPClient limits every request to Stripe to 30 seconds. The library's
// default is 80. Background jobs have no limit of their own, and a slow
// request would hold the scheduler's lease and a database connection all that
// time.
var stripeHTTPClient = &http.Client{Timeout: 30 * time.Second}

// StripeCredentials reads a tenant's Stripe keys for a mode, decrypted.
// *tenantstripe.Service implements it.
type StripeCredentials interface {
	GetPlaintext(ctx context.Context, tenantID string, livemode bool) (tenantstripe.PlaintextSecrets, error)
}

// StripeClients makes Stripe clients with each tenant's own keys.
//
// Resolve and ResolveCtx return (nil, nil) only when the tenant has not
// connected Stripe for the mode. Callers turn that into ErrStripeNotConfigured
// or errs.StripeNotConnected(). Any other failure is an error.
type StripeClients struct {
	fetcher StripeCredentials
	http    *http.Client // nil: stripeHTTPClient
}

// NewStripeClients returns a StripeClients, or nil when fetcher is nil.
func NewStripeClients(fetcher StripeCredentials) *StripeClients {
	if fetcher == nil {
		return nil
	}
	return &StripeClients{fetcher: fetcher}
}

// NewStripeClientsWithHTTPClient is NewStripeClients with another HTTP client.
// Tests in other packages use it to answer as Stripe would.
func NewStripeClientsWithHTTPClient(fetcher StripeCredentials, hc *http.Client) *StripeClients {
	c := NewStripeClients(fetcher)
	if c != nil {
		c.http = hc
	}
	return c
}

// errNoTenant means the caller gave no tenant ID, which is a bug.
var errNoTenant = errors.New("stripe credentials: no tenant ID")

// Resolve returns the Stripe client for a tenant and mode, and (nil, nil) when
// the tenant has not connected Stripe for the mode.
func (c *StripeClients) Resolve(ctx context.Context, tenantID string, livemode bool) (*stripe.Client, error) {
	if c == nil {
		return nil, nil
	}
	if tenantID == "" {
		return nil, errNoTenant
	}
	creds, err := c.fetcher.GetPlaintext(ctx, tenantID, livemode)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if creds.SecretKey == "" {
		return nil, nil
	}
	hc := stripeHTTPClient
	if c.http != nil {
		hc = c.http
	}
	return newStripeClient(creds.SecretKey, hc), nil
}

// ResolveCtx is Resolve for the tenant and mode on ctx.
func (c *StripeClients) ResolveCtx(ctx context.Context) (*stripe.Client, error) {
	if c == nil {
		return nil, nil
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, err
	}
	return c.Resolve(ctx, auth.TenantID(ctx), livemode)
}

// Has reports whether keys can be looked up at all. It says nothing about any
// one tenant; HasFor does.
func (c *StripeClients) Has() bool {
	return c != nil && c.fetcher != nil
}

// HasFor reports whether this tenant has saved a Stripe key for the mode.
func (c *StripeClients) HasFor(ctx context.Context, tenantID string, livemode bool) (bool, error) {
	sc, err := c.Resolve(ctx, tenantID, livemode)
	if err != nil {
		return false, err
	}
	return sc != nil, nil
}

// KeyStateFor reports whether this tenant's key can take a card, so that a
// page or an email offers card payment only when it works. The automatic
// charge asks HasFor instead: it still tries with a refused key, because a
// charge that goes through is what clears the refusal.
func (c *StripeClients) KeyStateFor(ctx context.Context, tenantID string, livemode bool) (domain.StripeKeyState, error) {
	if c == nil {
		return domain.StripeKeyNone, nil
	}
	if tenantID == "" {
		return "", errNoTenant
	}
	creds, err := c.fetcher.GetPlaintext(ctx, tenantID, livemode)
	switch {
	case errors.Is(err, errs.ErrNotFound):
		return domain.StripeKeyNone, nil
	case err != nil:
		return "", err
	case creds.SecretKey == "":
		return domain.StripeKeyNone, nil
	case creds.KeyRefused:
		return domain.StripeKeyRefused, nil
	}
	return domain.StripeKeyConnected, nil
}
