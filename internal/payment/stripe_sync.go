package payment

import (
	"context"
	"fmt"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/tax"
)

// StripeBillingSync copies a customer's billing details to their Stripe
// customer, in the mode on ctx.
type StripeBillingSync struct {
	clients *StripeClients
}

// NewStripeBillingSync returns a StripeBillingSync, or nil when clients cannot
// look up keys. The caller then copies nothing.
func NewStripeBillingSync(clients *StripeClients) *StripeBillingSync {
	if !clients.Has() {
		return nil
	}
	return &StripeBillingSync{clients: clients}
}

// SyncCustomer copies the customer's email to the Stripe customer, and changes
// nothing else there. An empty email is not sent, because that would delete
// one set at Stripe.
func (s *StripeBillingSync) SyncCustomer(ctx context.Context, stripeCustomerID, customerEmail string) error {
	if customerEmail == "" {
		return nil
	}
	sc, err := s.client(ctx)
	if err != nil {
		return err
	}
	if _, err := sc.V1Customers.Update(ctx, stripeCustomerID, &stripe.CustomerUpdateParams{
		Email: stripe.String(customerEmail),
	}); err != nil {
		return fmt.Errorf("stripe customer update: %w", err)
	}
	return nil
}

// SyncBillingProfile makes the Stripe customer match the customer's email
// and the whole billing profile. It sets tax_exempt from the profile and
// leaves exactly the profile's tax ID at Stripe, deleting any other. Call it
// only with a profile just read or saved: an empty profile sets tax_exempt
// to none and deletes every tax ID.
func (s *StripeBillingSync) SyncBillingProfile(ctx context.Context, stripeCustomerID, customerEmail string, bp domain.CustomerBillingProfile) error {
	sc, err := s.client(ctx)
	if err != nil {
		return err
	}

	params := &stripe.CustomerUpdateParams{}

	if bp.LegalName != "" {
		params.Name = stripe.String(bp.LegalName)
	}
	if customerEmail != "" {
		params.Email = stripe.String(customerEmail)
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

	// Set tax_exempt from the customer's tax status, so an operator sees it at
	// Stripe. Hardcount never reads it back: a tax calculation sends the
	// customer's details itself.
	switch bp.TaxStatus {
	case tax.StatusExempt:
		params.TaxExempt = stripe.String(string(stripe.CustomerTaxExemptExempt))
	case tax.StatusReverseCharge:
		params.TaxExempt = stripe.String(string(stripe.CustomerTaxExemptReverse))
	case tax.StatusStandard, "":
		params.TaxExempt = stripe.String(string(stripe.CustomerTaxExemptNone))
	}

	_, err = sc.V1Customers.Update(ctx, stripeCustomerID, params)
	if err != nil {
		return fmt.Errorf("stripe customer update: %w", err)
	}

	// The update above stands even if this fails.
	if err := s.reconcileTaxIDs(ctx, sc, stripeCustomerID, bp.TaxIDType, bp.TaxID); err != nil {
		return fmt.Errorf("stripe customer tax_ids reconcile: %w", err)
	}
	return nil
}

// client returns the Stripe client for the tenant and mode on ctx.
func (s *StripeBillingSync) client(ctx context.Context) (*stripe.Client, error) {
	sc, err := s.clients.ResolveCtx(ctx)
	if err != nil {
		return nil, fmt.Errorf("stripe billing sync: read Stripe credentials: %w", err)
	}
	if sc == nil {
		return nil, ErrStripeNotConfigured
	}
	return sc, nil
}

// reconcileTaxIDs makes the Stripe customer's tax IDs match the one Hardcount
// has: it deletes any other, and adds this one if it is missing. With an empty
// one it deletes all. Stripe cannot change a tax ID, so a new value is a
// delete and a create.
func (s *StripeBillingSync) reconcileTaxIDs(ctx context.Context, sc *stripe.Client, stripeCustomerID, desiredType, desiredValue string) error {
	existingMatches := false
	for tid, err := range sc.V1TaxIDs.List(ctx, &stripe.TaxIDListParams{Customer: stripe.String(stripeCustomerID)}) {
		if err != nil {
			return fmt.Errorf("list tax_ids: %w", err)
		}
		if desiredType != "" && desiredValue != "" &&
			string(tid.Type) == desiredType && tid.Value == desiredValue {
			existingMatches = true
			continue
		}
		// Not the customer's tax ID today.
		if _, delErr := sc.V1TaxIDs.Delete(ctx, tid.ID, &stripe.TaxIDDeleteParams{
			Customer: stripe.String(stripeCustomerID),
		}); delErr != nil {
			return fmt.Errorf("delete tax_id %s: %w", tid.ID, delErr)
		}
	}
	if desiredType != "" && desiredValue != "" && !existingMatches {
		if _, err := sc.V1TaxIDs.Create(ctx, &stripe.TaxIDCreateParams{
			Customer: stripe.String(stripeCustomerID),
			Type:     stripe.String(desiredType),
			Value:    stripe.String(desiredValue),
		}); err != nil {
			return fmt.Errorf("create tax_id: %w", err)
		}
	}
	return nil
}
