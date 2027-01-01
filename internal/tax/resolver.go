package tax

import (
	"context"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Resolver returns the tax provider a tenant's settings name.
type Resolver struct {
	stripe StripeClientResolver
}

// NewResolver returns a resolver. Without stripeClients, a tenant who chose
// stripe_tax gets an error, never another provider (ADR-041).
func NewResolver(stripeClients StripeClientResolver) *Resolver {
	return &Resolver{stripe: stripeClients}
}

// Resolve returns the tenant's provider: none (also for an empty setting),
// manual at the tenant's rate, or stripe_tax.
//
// stripe_tax without a Stripe client is an error, and so is any other value,
// which the settings never save. Falling back to another provider would put a
// wrong tax, or none, on invoices, and no one would notice (ADR-041).
func (r *Resolver) Resolve(_ context.Context, ts domain.TenantSettings) (Provider, error) {
	switch ts.TaxProvider {
	case "stripe_tax":
		if r.stripe == nil {
			return nil, fmt.Errorf("tax_provider=stripe_tax but no Stripe client wired — set tax_provider=manual or configure Stripe")
		}
		return NewStripeTaxProvider(r.stripe), nil
	case "manual":
		return NewManualProvider(ts.TaxRate, ts.TaxName), nil
	case "none", "":
		return NewNoneProvider(), nil
	default:
		return nil, fmt.Errorf("unrecognized tax_provider %q — expected one of none/manual/stripe_tax (settings row is corrupted)", ts.TaxProvider)
	}
}
