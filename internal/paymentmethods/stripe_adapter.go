package paymentmethods

import (
	"context"
	"errors"
	"fmt"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/payment"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CustomerStripeLink reads a customer and saves their Stripe ID.
// *customer.PostgresStore implements it. It is an interface because importing
// internal/customer here would make a cycle.
type CustomerStripeLink interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
	SetStripeCustomerID(ctx context.Context, tenantID, customerID, stripeCustomerID string) error
	// GetBillingProfile reads the billing profile, for a new Stripe customer.
	// errs.ErrNotFound means they have none yet.
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// StripeAdapter implements StripeAPI with the tenant's own Stripe client for
// the mode on ctx.
type StripeAdapter struct {
	clients      *payment.StripeClients
	customerLink CustomerStripeLink
}

func NewStripeAdapter(clients *payment.StripeClients, customerLink CustomerStripeLink) *StripeAdapter {
	return &StripeAdapter{clients: clients, customerLink: customerLink}
}

var _ StripeAPI = (*StripeAdapter)(nil)

func (a *StripeAdapter) client(ctx context.Context) (*stripe.Client, error) {
	c, err := a.clients.ResolveCtx(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Stripe credentials: %w", err)
	}
	if c == nil {
		// Return this error, which the API answers with 409 and a sentence the
		// operator can act on. A plain one would be a 500.
		return nil, errs.StripeNotConnected()
	}
	return c, nil
}

// EnsureStripeCustomer implements StripeAPI. The ID is kept in
// customers.stripe_customer_id.
//
// It finds the Stripe client by tenantID and the mode, not by the tenant on
// ctx, because the public invoice page calls it too, and a request there has
// no signed-in tenant.
func (a *StripeAdapter) EnsureStripeCustomer(ctx context.Context, tenantID, customerID string) (string, error) {
	cust, err := a.customerLink.Get(ctx, tenantID, customerID)
	if err != nil {
		// Return the error. Taken for "no Stripe customer yet", it would
		// create a second one, and the cards saved on the first could no
		// longer be charged.
		return "", fmt.Errorf("read customer %s: %w", customerID, err)
	}
	if cust.StripeCustomerID != "" {
		return cust.StripeCustomerID, nil
	}

	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	sc, err := a.clients.Resolve(ctx, tenantID, livemode)
	if err != nil {
		return "", fmt.Errorf("read Stripe credentials for tenant=%s livemode=%v: %w", tenantID, livemode, err)
	}
	if sc == nil {
		// The same error as client() returns, for the same reason.
		return "", errs.StripeNotConnected()
	}

	// Send Stripe what Hardcount knows of the customer, so its pages can fill
	// in the email and its dashboard shows a name.
	params := &stripe.CustomerCreateParams{
		Metadata: map[string]string{
			"hardcount_tenant_id":   tenantID,
			"hardcount_customer_id": customerID,
		},
	}
	if cust.Email != "" {
		params.Email = stripe.String(cust.Email)
	}
	if cust.DisplayName != "" {
		params.Name = stripe.String(cust.DisplayName)
	}
	// Most new customers have no billing profile yet, so go on without one.
	bp, bpErr := a.customerLink.GetBillingProfile(ctx, tenantID, customerID)
	if bpErr == nil {
		if bp.LegalName != "" {
			// The legal name goes before the display name, as in
			// SyncBillingProfile.
			params.Name = stripe.String(bp.LegalName)
		}
		if bp.Phone != "" {
			params.Phone = stripe.String(bp.Phone)
		}
		if bp.AddressLine1 != "" || bp.Country != "" {
			params.Address = &stripe.AddressParams{
				Line1:      stripe.String(bp.AddressLine1),
				Line2:      stripe.String(bp.AddressLine2),
				City:       stripe.String(bp.City),
				State:      stripe.String(bp.State),
				PostalCode: stripe.String(bp.PostalCode),
				Country:    stripe.String(bp.Country),
			}
		}
		switch bp.TaxStatus {
		case domain.TaxStatusExempt:
			params.TaxExempt = stripe.String(string(stripe.CustomerTaxExemptExempt))
		case domain.TaxStatusReverseCharge:
			params.TaxExempt = stripe.String(string(stripe.CustomerTaxExemptReverse))
		case domain.TaxStatusStandard, "":
			params.TaxExempt = stripe.String(string(stripe.CustomerTaxExemptNone))
		}
		// Send the tax ID now. Later changes go through
		// payment.StripeBillingSync.
		if bp.TaxID != "" && bp.TaxIDType != "" {
			params.TaxIDData = []*stripe.CustomerCreateTaxIDDataParams{{
				Type:  stripe.String(bp.TaxIDType),
				Value: stripe.String(bp.TaxID),
			}}
		}
	}

	stripeCust, err := sc.V1Customers.Create(ctx, params)
	if err != nil {
		return "", setupError("stripe create customer", err)
	}

	// Save the ID, and return only a saved one: a card on a Stripe customer
	// Hardcount does not know can never be charged. If saving fails, another
	// request may have saved its own first. Use that one, or else fail.
	if err := a.customerLink.SetStripeCustomerID(ctx, tenantID, customerID, stripeCust.ID); err != nil {
		if now, rerr := a.customerLink.Get(ctx, tenantID, customerID); rerr == nil && now.StripeCustomerID != "" {
			return now.StripeCustomerID, nil
		}
		return "", fmt.Errorf("record stripe customer %s for %s: %w", stripeCust.ID, customerID, err)
	}
	return stripeCust.ID, nil
}

// CreateSetupCheckoutSession implements StripeAPI. The webhook finds the
// customer by metadata.
func (a *StripeAdapter) CreateSetupCheckoutSession(ctx context.Context, stripeCustomerID, successURL, cancelURL string, metadata map[string]string) (string, string, error) {
	sc, err := a.client(ctx)
	if err != nil {
		return "", "", err
	}
	sess, err := sc.V1CheckoutSessions.Create(ctx, &stripe.CheckoutSessionCreateParams{
		Customer:           stripe.String(stripeCustomerID),
		Mode:               stripe.String(string(stripe.CheckoutSessionModeSetup)),
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		WalletOptions: &stripe.CheckoutSessionCreateWalletOptionsParams{
			Link: &stripe.CheckoutSessionCreateWalletOptionsLinkParams{Display: stripe.String(domain.CheckoutLinkDisplay)},
		},
		SuccessURL: stripe.String(successURL),
		CancelURL:  stripe.String(cancelURL),
		// Put the metadata on the SetupIntent too, because Stripe does not
		// copy it there. The webhook makes the card the default only when it
		// finds hardcount_customer_id on it.
		SetupIntentData: &stripe.CheckoutSessionCreateSetupIntentDataParams{Metadata: metadata},
		Metadata:        metadata,
	})
	if err != nil {
		return "", "", setupError("stripe create setup checkout session", err)
	}
	return sess.URL, sess.ID, nil
}

// setupError returns the error of a failed Stripe call. When Stripe refused
// the key, it is the one a charge gives (stripe_key_unusable, with what to
// do), not a 500.
func setupError(call string, err error) error {
	if ke := payment.KeyRefusal(err); ke != nil {
		ke.NotACharge = true
		return fmt.Errorf("%s: %w", call, ke)
	}
	return fmt.Errorf("%s: %w", call, err)
}

func (a *StripeAdapter) DetachPaymentMethod(ctx context.Context, stripePaymentMethodID string) error {
	sc, err := a.client(ctx)
	if err != nil {
		return err
	}
	if _, err := sc.V1PaymentMethods.Detach(ctx, stripePaymentMethodID, nil); err != nil {
		// Stripe answers 404 when the card is removed already or unknown.
		// Return ErrNotFound, and the caller decides.
		var se *stripe.Error
		if errors.As(err, &se) && se.HTTPStatusCode == 404 {
			return errs.ErrNotFound
		}
		return fmt.Errorf("stripe detach: %w", err)
	}
	return nil
}

// SetDefaultPaymentMethod implements StripeAPI. It returns errs.ErrNotFound
// when the customer has no Stripe ID.
func (a *StripeAdapter) SetDefaultPaymentMethod(ctx context.Context, tenantID, customerID, stripePaymentMethodID string) error {
	cust, err := a.customerLink.Get(ctx, tenantID, customerID)
	if err != nil {
		return fmt.Errorf("lookup hardcount customer: %w", err)
	}
	if cust.StripeCustomerID == "" {
		return errs.ErrNotFound
	}
	sc, err := a.client(ctx)
	if err != nil {
		return err
	}
	_, err = sc.V1Customers.Update(ctx, cust.StripeCustomerID, &stripe.CustomerUpdateParams{
		InvoiceSettings: &stripe.CustomerUpdateInvoiceSettingsParams{
			DefaultPaymentMethod: stripe.String(stripePaymentMethodID),
		},
	})
	if err != nil {
		return fmt.Errorf("stripe set default pm: %w", err)
	}
	return nil
}

func (a *StripeAdapter) FetchPaymentMethod(ctx context.Context, stripePaymentMethodID string) (MethodDetails, error) {
	sc, err := a.client(ctx)
	if err != nil {
		return MethodDetails{}, err
	}
	pm, err := sc.V1PaymentMethods.Retrieve(ctx, stripePaymentMethodID, nil)
	if err != nil {
		return MethodDetails{}, fmt.Errorf("stripe retrieve pm: %w", err)
	}
	d := MethodDetails{Type: string(pm.Type)}
	if pm.Card != nil {
		d.Brand = string(pm.Card.Brand)
		d.Last4 = pm.Card.Last4
		d.ExpMonth = int(pm.Card.ExpMonth)
		d.ExpYear = int(pm.Card.ExpYear)
		d.Fingerprint = pm.Card.Fingerprint
	}
	return d, nil
}
