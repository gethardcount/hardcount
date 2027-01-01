package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/walk"
)

// CustomerTopupOffCode is the code of the refusal when the tenant does not let
// customers buy credit (customer_topup_min_cents is not set).
const CustomerTopupOffCode = "customer_topup_off"

// StartCustomerTopup makes a top-up that a customer asked for on their cost
// page, which shows them their usage and lets them buy credit. It is
// amountCents of credit at that price, in the customer's currency. The
// customer then pays it on its hosted page. ctx carries the customer's mode,
// and the customer as the actor.
//
// Before it works out tax it refuses, in this order:
//
//   - when the tenant does not sell credit this way
//     (customer_topup_min_cents);
//   - when Stripe is not connected in this mode, or refused its key;
//   - when the server has no payment page address (HOSTED_INVOICE_BASE_URL);
//   - an amount below customer_topup_min_cents or above the most a grant may
//     be.
//
// A refusal from Create is put in words for the customer
// (customerTopupRefusal), because its own words name steps only the operator
// can take.
func (s *Service) StartCustomerTopup(ctx context.Context, tenantID, customerID string, amountCents int64) (domain.Invoice, error) {
	ts, err := s.customerTopupOpen(ctx, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	if smallest := *ts.CustomerTopupMinCents; amountCents < smallest {
		return domain.Invoice{}, errs.Invalid("amount_cents", "The smallest purchase is "+pdfdoc.FormatCents("", smallest)+".")
	}
	if amountCents > domain.MaxCreditGrantCents {
		return domain.Invoice{}, errs.Invalid("amount_cents", "The largest purchase is "+pdfdoc.FormatCents("", domain.MaxCreditGrantCents)+".")
	}

	grant := amountCents
	inv, err := s.Create(ctx, tenantID, CreateInput{
		CustomerID: customerID,
		LineItems: []LineItemInput{{
			Description:        "Prepaid credit",
			Quantity:           1,
			UnitAmountCents:    amountCents,
			CommitGrantedCents: &grant,
		}},
		customerStarted: true,
	})
	if err != nil {
		return domain.Invoice{}, customerTopupRefusal(err, ts.CompanyName)
	}
	return inv, nil
}

// CustomerTopupOffer is what a customer can buy from their cost page: credit
// in Currency, at least MinCents of it.
type CustomerTopupOffer struct {
	Currency string
	MinCents int64
}

// CustomerTopupOfferFor returns what the customer can buy from their cost
// page. It returns nil when StartCustomerTopup would refuse any amount, for a
// reason that is known without working out tax: customerTopupOpen refuses, or
// Create would refuse the currency. ctx carries the customer's mode.
func (s *Service) CustomerTopupOfferFor(ctx context.Context, tenantID, customerID string) (*CustomerTopupOffer, error) {
	ts, err := s.customerTopupOpen(ctx, tenantID)
	if err != nil {
		return nil, unlessRefusal(err)
	}
	currency, err := s.resolveCurrency(ctx, tenantID, customerID, "", ts.DefaultCurrency)
	if err != nil {
		return nil, unlessRefusal(err)
	}
	return &CustomerTopupOffer{Currency: currency, MinCents: *ts.CustomerTopupMinCents}, nil
}

// unlessRefusal returns err, or nil when err is a refusal (*errs.DomainError).
// A refusal means there is no offer, not that a read failed.
func unlessRefusal(err error) error {
	if _, refused := errors.AsType[*errs.DomainError](err); refused {
		return nil
	}
	return err
}

// customerTopupOpen returns the tenant's settings when its customers can buy
// credit from their cost pages in ctx's mode. Otherwise it refuses, in words
// for the customer. In order: the tenant does not sell credit this way, Stripe
// refused its key or is not connected, or the server has no payment page
// address.
func (s *Service) customerTopupOpen(ctx context.Context, tenantID string) (domain.TenantSettings, error) {
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		return ts, fmt.Errorf("read tenant settings: %w", err)
	}
	if ts.CustomerTopupMinCents == nil {
		return ts, errs.InvalidState("This account doesn't sell credit from this link.").WithCode(CustomerTopupOffCode)
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return ts, err
	}
	key, err := s.stripeReadiness.KeyStateFor(ctx, tenantID, livemode)
	if err != nil {
		return ts, fmt.Errorf("read the Stripe connection: %w", err)
	}
	mode := domain.ModeName(livemode)
	switch key {
	case domain.StripeKeyRefused:
		return ts, errs.InvalidState(fmt.Sprintf("The seller's Stripe account isn't taking %s payments, so credit can't be bought online.", mode)).WithCode(errs.CodeOnlinePaymentUnavailable)
	case domain.StripeKeyNone:
		return ts, errs.InvalidState(fmt.Sprintf("The seller hasn't connected Stripe for %s payments, so credit can't be bought online.", mode)).WithCode(errs.CodeOnlinePaymentUnavailable)
	}
	if s.hostedPayOff {
		return ts, errs.InvalidState("The seller's server has no payment page address (HOSTED_INVOICE_BASE_URL), so credit can't be bought online.").WithCode(errs.CodeOnlinePaymentUnavailable)
	}
	return ts, nil
}

// customerTopupRefusal puts a refusal in words for the customer. It keeps the
// status and the code, and says what helps: to wait, or to contact the seller
// (the tenant's company name). An error that is not a refusal is returned as
// it is.
func customerTopupRefusal(err error, seller string) error {
	if seller == "" {
		seller = "the seller"
	}
	const later = "right now. Try again in a few minutes."
	contact := "Contact " + seller + "."
	if errors.Is(err, ErrCurrencyUnavailable) {
		return errs.Unavailable("currency_unavailable", "We can't start this purchase "+later, err)
	}
	de, ok := errors.AsType[*errs.DomainError](err)
	if !ok {
		return err
	}
	switch de.Code {
	case "tax_customer_data_invalid":
		return errs.Invalid("", "We can't work out the tax on this purchase. Contact "+seller+" to update your billing details.").WithCode(de.Code)
	case "tax_jurisdiction_unsupported":
		return errs.Invalid("", "We can't work out the tax for your location. "+contact).WithCode(de.Code)
	case "tax_provider_auth", "tax_provider_not_configured":
		return errs.Unavailable(de.Code, "We can't work out the tax on this purchase. "+contact, err)
	}
	if strings.HasPrefix(de.Code, "tax_") {
		return errs.Unavailable(de.Code, "We can't work out the tax on this purchase "+later, err)
	}
	return &errs.DomainError{Kind: de.Kind, Code: de.Code, Message: "We can't start this purchase. " + contact}
}

// WithdrawAbandonedTopups voids the top-ups that customers started and did not
// pay within domain.CustomerTopupAbandonAfter, in ctx's mode. The scheduler
// runs it every tick. It returns how many it withdrew, and an error for each
// that failed.
//
// A void cannot be undone, so a top-up stays while the customer may be paying
// it. The list leaves those out, and withdrawAbandoned checks again on the
// locked row. Both use domain.HostedPaymentUnsettledSQL, which keeps a top-up
// that has:
//
//   - a payment page that is open, or was replaced and may still be open at
//     Stripe, however old it is;
//   - a page on which the customer paid, and the payment is not recorded yet;
//   - a page that is just being made, for 65 minutes.
//
// Starting a charge uses domain.HostedCheckoutLiveSQL instead, which stops
// waiting 24 hours after the page expired. And an operator's void does not
// check for a page at all, because it closes the page on purpose.
//
// It reads the whole list page by page, so a top-up it cannot withdraw does
// not hold back those after it.
func (s *Service) WithdrawAbandonedTopups(ctx context.Context, batch int) (int, []error) {
	madeBy := s.clock.Now(ctx).Add(-domain.CustomerTopupAbandonAfter)
	list := func(ctx context.Context, after walk.Key, limit int) ([]domain.Invoice, error) {
		return s.store.ListAbandonedCustomerTopups(ctx, madeBy, after, limit)
	}
	key := func(inv domain.Invoice) walk.Key { return walk.Key{At: inv.CreatedAt, ID: inv.ID} }
	withdrawn := 0
	var errsOut []error
	for inv, err := range walk.Walk(ctx, "ListAbandonedCustomerTopups", list, key, batch) {
		if err != nil {
			errsOut = append(errsOut, fmt.Errorf("withdraw abandoned top-ups: %w", err))
			break
		}
		rowCtx, cancel := s.rowContext(ctx)
		err := s.withdrawAbandoned(rowCtx, inv.TenantID, inv.ID, madeBy)
		cancel()
		switch {
		case errors.Is(err, errs.ErrInvalidState):
			// It was paid or voided, or a payment started, since the list was
			// read.
		case err != nil:
			errsOut = append(errsOut, fmt.Errorf("withdraw abandoned top-up %s: %w", inv.ID, err))
		default:
			withdrawn++
		}
	}
	return withdrawn, errsOut
}

// withdrawAbandoned voids one top-up from the list, and then does what follows
// a void (AfterVoid). On the locked row it must still be an unpaid top-up that
// the customer started before madeBy, pass the checks of Void, and have no
// payment page that may take money. Otherwise it changes nothing and returns
// an errs.ErrInvalidState error.
func (s *Service) withdrawAbandoned(ctx context.Context, tenantID, id string, madeBy time.Time) error {
	check := func(tx *sql.Tx, locked domain.Invoice) error {
		if !locked.CustomerStarted || !locked.UnpaidTopup() || locked.CreatedAt.After(madeBy) {
			return errs.InvalidState("not an abandoned top-up")
		}
		if err := voidRefusal(locked); err != nil {
			return err
		}
		if err := s.refuseWhileChargeHeld(ctx, tx, locked, domain.ActionVoid); err != nil {
			return err
		}
		unsettled, err := s.store.HostedPaymentUnsettledTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if unsettled {
			return errs.InvalidState("the customer may be paying, or may have paid, on its payment page")
		}
		return nil
	}
	effects := func(tx *sql.Tx, locked domain.Invoice) error {
		return s.voidEffectsTx(ctx, tx, tenantID, locked)
	}
	voided, err := s.store.Void(ctx, tenantID, id, check, effects)
	if err != nil {
		return err
	}
	s.AfterVoid(ctx, tenantID, voided)
	return nil
}
