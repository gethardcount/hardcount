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

// CustomerTopupOffCode refuses a purchase on an account that has not turned
// customer purchases on (customer_topup_min_cents unset).
const CustomerTopupOffCode = "customer_topup_off"

// maxCommitGrantCents is the largest credit one top-up can grant: the credit
// grant cap (ADR-078).
const maxCommitGrantCents = 100_000_000

// StartCustomerTopup makes a top-up the customer asked for from their cost
// link: one line selling amountCents of credit at that price, in the
// customer's currency, marked CustomerStarted. The customer pays it on its
// hosted page. ctx carries the customer's mode, and the customer actor for
// the audit row.
//
// It refuses before the tax call, in this order:
//   - the account has not turned purchases on (customer_topup_min_cents);
//   - Stripe is not connected in this mode, or Stripe refused its key;
//   - the server has no payment page address (HOSTED_INVOICE_BASE_URL);
//   - amountCents is under customer_topup_min_cents, or over the grant cap.
//
// A refusal from Create comes back in words for the customer
// (customerTopupRefusal): the operator's words name steps only the seller
// can take.
func (s *Service) StartCustomerTopup(ctx context.Context, tenantID, customerID string, amountCents int64) (domain.Invoice, error) {
	ts, err := s.customerTopupOpen(ctx, tenantID)
	if err != nil {
		return domain.Invoice{}, err
	}
	if smallest := *ts.CustomerTopupMinCents; amountCents < smallest {
		return domain.Invoice{}, errs.Invalid("amount_cents", "The smallest purchase is "+pdfdoc.FormatCents("", smallest)+".")
	}
	if amountCents > maxCommitGrantCents {
		return domain.Invoice{}, errs.Invalid("amount_cents", "The largest purchase is "+pdfdoc.FormatCents("", maxCommitGrantCents)+".")
	}

	grant := amountCents
	inv, err := s.Create(ctx, tenantID, CreateInput{
		CustomerID: customerID,
		LineItems: []AddLineItemInput{{
			Description:        "Prepaid credit",
			LineType:           string(domain.LineTypeAddOn),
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

// CustomerTopupOffer is what a customer can buy from their cost link, the
// credit page of the guides: credit in Currency, from MinCents.
type CustomerTopupOffer struct {
	Currency string
	MinCents int64
}

// CustomerTopupOfferFor returns what the customer can buy from their cost
// link, or nil when StartCustomerTopup refuses whatever the amount, for a
// reason known before the tax provider is asked: purchases off, Stripe not
// connected in this mode, no payment page address, or a currency Create
// refuses. The currency is the one Create gives the top-up. ctx carries the
// customer's mode.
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

// unlessRefusal is err, or nil when err refuses the purchase (an
// *errs.DomainError): a refused purchase means no offer, not a failed read.
func unlessRefusal(err error) error {
	if _, refused := errors.AsType[*errs.DomainError](err); refused {
		return nil
	}
	return err
}

// customerTopupOpen returns the account's settings when its customers can
// buy credit from their cost links in ctx's mode. Otherwise it refuses, in
// the customer's words, in this order: purchases are off, Stripe is not
// connected in this mode or refused its key, or the server has no payment
// page address.
func (s *Service) customerTopupOpen(ctx context.Context, tenantID string) (domain.TenantSettings, error) {
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		return ts, fmt.Errorf("read tenant settings: %w", err)
	}
	if ts.CustomerTopupMinCents == nil {
		return ts, errs.InvalidState("This account doesn't sell credit from this link.").WithCode(CustomerTopupOffCode)
	}
	if s.stripeChecker == nil {
		return ts, errors.New("invoice: Stripe checker not wired (SetStripeChecker), so a purchase cannot tell whether Stripe is connected")
	}
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return ts, err
	}
	key, err := s.stripeChecker.KeyStateFor(ctx, tenantID, live)
	if err != nil {
		return ts, fmt.Errorf("read the Stripe connection: %w", err)
	}
	kind := "test"
	if live {
		kind = "live"
	}
	switch key {
	case domain.StripeKeyRefused:
		return ts, errs.InvalidState(fmt.Sprintf("The seller's Stripe account isn't taking %s payments, so credit can't be bought online.", kind)).WithCode(errs.CodeOnlinePaymentUnavailable)
	case domain.StripeKeyNone:
		return ts, errs.InvalidState(fmt.Sprintf("The seller hasn't connected Stripe for %s payments, so credit can't be bought online.", kind)).WithCode(errs.CodeOnlinePaymentUnavailable)
	}
	if s.hostedPayOff {
		return ts, errs.InvalidState("The seller's server has no payment page address (HOSTED_INVOICE_BASE_URL), so credit can't be bought online.").WithCode(errs.CodeOnlinePaymentUnavailable)
	}
	return ts, nil
}

// customerTopupRefusal words a refusal of the purchase for the customer. It
// keeps the status and code, and says who can fix it: the customer, by
// waiting, or the seller, named by seller (the account's company name).
// An error that is not a refusal (a 500) passes through.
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

// WithdrawAbandonedTopups withdraws the top-ups customers started that are
// still unpaid domain.CustomerTopupAbandonAfter after they were made, in
// ctx's mode. A withdrawal is a void: invoice.voided is sent, and the tax
// calculation, never committed, lapses at Stripe. The scheduler runs it
// every tick.
//
// The list leaves out a top-up whose payment may be under way, and
// withdrawAbandoned checks that again on the locked row. Both use
// domain.HostedPaymentUnsettledSQL, which keeps a top-up while it has:
//   - a Checkout session that is open, or superseded (replaced by a newer
//     page, but perhaps still live at Stripe), until Hardcount records how
//     it ended, however old it is;
//   - a completed session: the customer paid, and the payment is not
//     recorded yet;
//   - a claim, the row a Pay press writes before Stripe creates its
//     session, for 65 minutes.
//
// A void cannot be undone, so the withdrawal waits as long as the page may
// take money. A charge uses domain.HostedCheckoutLiveSQL instead, which
// stops waiting on a session 24 hours after it expired.
//
// Void itself does not check for a payment page: an operator's void closes
// the page on purpose, but here the customer may be paying.
//
// It reads the whole list with a cursor, so a top-up it cannot withdraw
// never holds back the ones after it. It returns how many it withdrew, and
// an error for each top-up that failed.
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
			// No longer abandoned: paid, voided, or a payment started since
			// the list was read.
		case err != nil:
			errsOut = append(errsOut, fmt.Errorf("withdraw abandoned top-up %s: %w", inv.ID, err))
		default:
			withdrawn++
		}
	}
	return withdrawn, errsOut
}

// withdrawAbandoned voids one listed top-up, then runs Void's steps after the
// commit (AfterVoid). On the locked row, before the void, it must still be an
// unpaid top-up the customer started, made at or before madeBy, pass Void's
// checks (no charge in flight or held), and have no hosted payment the sweep
// has not settled. Otherwise it changes nothing and returns an
// errs.ErrInvalidState error.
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
