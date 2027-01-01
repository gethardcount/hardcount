package paymentmethods

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/weblink"
)

// StripeAPI is what this package asks of Stripe. *StripeAdapter implements it.
type StripeAPI interface {
	// CreateSetupCheckoutSession makes a page at Stripe where the customer
	// adds a card without being charged, and returns its URL. Stripe then
	// sends them to successURL or cancelURL.
	CreateSetupCheckoutSession(ctx context.Context, stripeCustomerID, successURL, cancelURL string, metadata map[string]string) (checkoutURL, sessionID string, err error)

	// EnsureStripeCustomer returns the customer's ID at Stripe. When they have
	// none, it creates the Stripe customer and saves the ID.
	EnsureStripeCustomer(ctx context.Context, tenantID, customerID string) (string, error)

	// DetachPaymentMethod removes the card at Stripe. It returns
	// errs.ErrNotFound when Stripe no longer has it.
	DetachPaymentMethod(ctx context.Context, stripePaymentMethodID string) error

	// SetDefaultPaymentMethod makes the card the default of the Stripe
	// customer too, so Stripe's own pages show the same one. Charges do not
	// depend on it (ADR-053). When it fails, log it and go on.
	SetDefaultPaymentMethod(ctx context.Context, tenantID, customerID, stripePaymentMethodID string) error

	// FetchPaymentMethod reads the method's type and, for a card, its details.
	FetchPaymentMethod(ctx context.Context, stripePaymentMethodID string) (MethodDetails, error)
}

// MethodDetails is what Stripe says of a payment method. Type is Stripe's name
// for it. The other fields are set for a card only. Fingerprint is
// PaymentMethod.CardFingerprint.
type MethodDetails struct {
	Type        string
	Brand       string
	Last4       string
	ExpMonth    int
	ExpYear     int
	Fingerprint string
}

// Service manages customers' saved cards. payment_methods says which cards a
// customer has and which is the default; customers.stripe_customer_id says who
// they are at Stripe. Keep no copy of either anywhere else.

type Service struct {
	store            Store
	stripe           StripeAPI
	customerPagesURL string // SPA base URL; setup-session return URL is customerPagesURL + setupCompletePath when caller doesn't pass one
	auditLogger      AuditLogger
}

// setupCompletePath is the page Stripe sends the customer to after they add a
// card or cancel. It needs no sign-in, because they came from an email.
// ?status= says which of the two happened.
const setupCompletePath = "/payment-method-added"

// AuditLogger writes audit rows. *audit.Logger implements it.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

// NewService returns a Service. The last argument is not used.
func NewService(store Store, stripe StripeAPI, _ any) *Service {
	return &Service{store: store, stripe: stripe}
}

// SetCustomerPagesURL sets the address of the customer pages
// (HOSTED_INVOICE_BASE_URL). A customer returns there from Stripe when the
// caller gave no return_url. When it is empty, CreateSetupSession requires
// one.
func (s *Service) SetCustomerPagesURL(u string) {
	s.customerPagesURL = strings.TrimSpace(u)
}

// SetAuditLogger sets what writes the audit rows. With none, as in unit tests,
// no row is written; wired.Must stops the server from starting that way.
func (s *Service) SetAuditLogger(a AuditLogger) {
	s.auditLogger = a
}

// List returns the customer's cards that are not removed, the default first.
func (s *Service) List(ctx context.Context, tenantID, customerID string) ([]PaymentMethod, error) {
	return s.store.List(ctx, tenantID, customerID)
}

// CustomersWithDefault reports which of these customers have a default card,
// in one read.
func (s *Service) CustomersWithDefault(ctx context.Context, tenantID string, customerIDs []string) (map[string]bool, error) {
	return s.store.CustomersWithDefault(ctx, tenantID, customerIDs)
}

// CreateSetupSession makes a page at Stripe where the customer adds a card
// without being charged, and returns its URL. When they have, Stripe's webhook
// saves the card here (AttachForWebhook).
func (s *Service) CreateSetupSession(ctx context.Context, tenantID, customerID, returnURL string) (checkoutURL, sessionID string, err error) {
	if tenantID == "" || customerID == "" {
		return "", "", errs.Required("tenant_id, customer_id")
	}
	// Stripe would have no page to send the customer back to, so refuse before
	// calling it.
	if returnURL == "" && s.customerPagesURL == "" {
		return "", "", errs.ReturnAddressNotSet("HOSTED_INVOICE_BASE_URL")
	}
	// Check the caller's address before calling Stripe.
	if returnURL != "" && !isFullURL(returnURL) {
		return "", "", errs.Invalid("return_url", "must be a full http:// or https:// URL, such as https://app.example.com/payment-method-added")
	}
	// Return the customer to our own page. Its path must be one the web app
	// has, or they see a blank page.
	if returnURL == "" {
		if returnURL, err = weblink.Build(s.customerPagesURL, nil, setupCompletePath); err != nil {
			return "", "", err
		}
	}
	// Put the outcome in ?status=, so one page can show the right text for
	// either.
	successURL, err := weblink.Build(returnURL, url.Values{"status": {"success"}})
	if err != nil {
		return "", "", err
	}
	cancelURL, err := weblink.Build(returnURL, url.Values{"status": {"cancel"}})
	if err != nil {
		return "", "", err
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return "", "", err
	}
	stripeCustomerID, err := s.stripe.EnsureStripeCustomer(ctx, tenantID, customerID)
	if err != nil {
		// Return a refusal as it is, so the caller reads only its own
		// sentence.
		var de *errs.DomainError
		if errors.As(err, &de) {
			return "", "", err
		}
		return "", "", fmt.Errorf("ensure stripe customer: %w", err)
	}
	metadata := map[string]string{
		"hardcount_tenant_id":   tenantID,
		"hardcount_customer_id": customerID,
		"hardcount_livemode":    strconv.FormatBool(livemode),
		"hardcount_purpose":     "portal_add_payment_method",
	}
	checkoutURL, sessionID, err = s.stripe.CreateSetupCheckoutSession(ctx, stripeCustomerID, successURL, cancelURL, metadata)
	if err != nil {
		// No link was made, so write no audit row.
		return "", "", err
	}
	// Write an audit row for every link, because whoever has it can add a card
	// to this customer. It is a transaction of its own: the link is made at
	// Stripe, and nothing else is saved here.
	//
	// If the row cannot be written, return the error and not the link. An
	// unused link charges nothing and expires, and a new request makes
	// another.
	if s.auditLogger != nil {
		// Leave the label empty. This service does not read the customer's
		// name, and one taken from the request could be wrong in a row that is
		// never changed. The dashboard links to the customer instead.
		if err := s.auditLogger.Log(ctx, tenantID, domain.AuditActionUpdate, "customer", customerID, "", map[string]any{
			"action":     "setup_session_created",
			"session_id": sessionID,
		}); err != nil {
			return "", "", fmt.Errorf("audit setup session: %w", err)
		}
	}
	return checkoutURL, sessionID, nil
}

// isFullURL reports whether s is an http or https address with a host, as
// HOSTED_INVOICE_BASE_URL must be.
func isFullURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

// SetDefault makes this card the one Hardcount charges.
func (s *Service) SetDefault(ctx context.Context, tenantID, customerID, paymentMethodID string) (PaymentMethod, error) {
	pm, err := s.store.SetDefault(ctx, tenantID, customerID, paymentMethodID)
	if err != nil {
		return pm, err
	}

	// Tell Stripe too, so its pages show the same default. If that fails, the
	// change here stands: charges use this one. The failure is logged and put
	// on the audit row.
	stripeSyncErr := ""
	if pm.StripePaymentMethodID != "" {
		if err := s.stripe.SetDefaultPaymentMethod(ctx, tenantID, customerID, pm.StripePaymentMethodID); err != nil {
			slog.WarnContext(ctx, "failed to sync default payment method to Stripe",
				"tenant_id", tenantID, "customer_id", customerID,
				"stripe_payment_method_id", pm.StripePaymentMethodID,
				"error", err)
			stripeSyncErr = err.Error()
		}
	}

	if s.auditLogger != nil {
		meta := map[string]any{
			"action":      "default_changed",
			"customer_id": customerID,
			"card_brand":  pm.CardBrand,
			"card_last4":  pm.CardLast4,
		}
		if stripeSyncErr != "" {
			meta["stripe_sync_error"] = stripeSyncErr
		}
		_ = s.auditLogger.Log(ctx, tenantID, "update", "payment_method", pm.ID, pmLabel(pm), meta)
	}
	return pm, nil
}

// Detach removes a card at Stripe and here. If it was the default, the newest
// card that can be charged becomes the default in the same transaction, and
// Stripe is told.
func (s *Service) Detach(ctx context.Context, tenantID, customerID, paymentMethodID string) (PaymentMethod, error) {
	pm, err := s.store.Get(ctx, tenantID, paymentMethodID)
	if err != nil {
		return PaymentMethod{}, err
	}
	if pm.CustomerID != customerID {
		return PaymentMethod{}, errs.ErrNotFound
	}

	if err := s.stripe.DetachPaymentMethod(ctx, pm.StripePaymentMethodID); err != nil {
		// Stripe no longer has the card, which is what we want. Return any
		// other error.
		if !errors.Is(err, errs.ErrNotFound) {
			return PaymentMethod{}, fmt.Errorf("stripe detach: %w", err)
		}
	}

	// Remove the card and choose the new default together. Otherwise a
	// customer could be left with cards and no default, and nothing would be
	// charged.
	detached, newDefault, err := s.store.DetachAndRebalance(ctx, tenantID, customerID, paymentMethodID)
	if err != nil {
		return PaymentMethod{}, err
	}

	if s.auditLogger != nil {
		_ = s.auditLogger.Log(ctx, tenantID, "delete", "payment_method", detached.ID, pmLabel(detached), map[string]any{
			"action":      "detached",
			"customer_id": customerID,
			"card_brand":  detached.CardBrand,
			"card_last4":  detached.CardLast4,
			"was_default": pm.IsDefault,
		})
	}

	// Tell Stripe about the new default, as SetDefault does. The removal
	// stands if this fails.
	if newDefault != nil && newDefault.StripePaymentMethodID != "" {
		stripeSyncErr := ""
		if err := s.stripe.SetDefaultPaymentMethod(ctx, tenantID, customerID, newDefault.StripePaymentMethodID); err != nil {
			slog.WarnContext(ctx, "failed to sync auto-promoted default payment method to Stripe",
				"tenant_id", tenantID, "customer_id", customerID,
				"stripe_payment_method_id", newDefault.StripePaymentMethodID, "error", err)
			stripeSyncErr = err.Error()
		}
		if s.auditLogger != nil {
			meta := map[string]any{
				"action":      "default_changed",
				"customer_id": customerID,
				"card_brand":  newDefault.CardBrand,
				"card_last4":  newDefault.CardLast4,
				"trigger":     "auto_promote_on_detach",
			}
			if stripeSyncErr != "" {
				meta["stripe_sync_error"] = stripeSyncErr
			}
			_ = s.auditLogger.Log(ctx, tenantID, "update", "payment_method", newDefault.ID, pmLabel(*newDefault), meta)
		}
	}

	return detached, nil
}

// AttachForWebhook saves a card as AttachFromSetupIntent does, for Stripe's
// webhook. It returns the card as the API shows it, or nil for a card that was
// removed before, which stays removed.
//
// eventType is the payment_method.* event to send, and extra its fields beside
// the card. The event is queued with the card, and only if the card changed
// (PostgresStore.Upsert).
func (s *Service) AttachForWebhook(ctx context.Context, tenantID, customerID, stripePaymentMethodID string, makeDefault bool, eventType string, extra map[string]any) (*domain.PaymentMethodView, error) {
	pm, err := s.attach(ctx, tenantID, customerID, stripePaymentMethodID, makeDefault, eventType, extra)
	if err != nil {
		return nil, err
	}
	if !pm.IsActive() {
		return nil, nil
	}
	view := pm.View()
	return &view, nil
}

// AttachFromSetupIntent saves a card Stripe holds for the customer, and sends
// no webhook event. AttachForWebhook is the same with one. ctx must carry the
// tenant and the mode.
//
// makeDefault is for a card the customer added through Hardcount's link: it
// becomes the one to charge (ADR-021). Without it, the card becomes the
// default only when there is none, or when the bank has refused the current
// one for good.
//
// Afterwards it:
//
//   - tells Stripe, if the card is now the default. A failure is logged and
//     put on the audit row, as in SetDefault;
//   - writes an audit row, and a second one when the default moved from
//     another card.
//
// A card that was removed before stays removed. It is returned, and nothing
// else happens.
func (s *Service) AttachFromSetupIntent(ctx context.Context, tenantID, customerID, stripePaymentMethodID string, makeDefault bool) (PaymentMethod, error) {
	return s.attach(ctx, tenantID, customerID, stripePaymentMethodID, makeDefault, "", nil)
}

// attach is AttachFromSetupIntent with the webhook event to queue, "" for
// none.
func (s *Service) attach(ctx context.Context, tenantID, customerID, stripePaymentMethodID string, makeDefault bool, eventType string, extra map[string]any) (PaymentMethod, error) {
	details, err := s.stripe.FetchPaymentMethod(ctx, stripePaymentMethodID)
	if err != nil {
		return PaymentMethod{}, fmt.Errorf("fetch payment method: %w", err)
	}
	pm, replacedDefault, err := s.store.Upsert(ctx, tenantID, PaymentMethod{
		CustomerID:            customerID,
		StripePaymentMethodID: stripePaymentMethodID,
		Type:                  details.Type,
		CardBrand:             details.Brand,
		CardLast4:             details.Last4,
		CardExpMonth:          details.ExpMonth,
		CardExpYear:           details.ExpYear,
		CardFingerprint:       details.Fingerprint,
	}, makeDefault, eventType, extra)
	if err != nil {
		return PaymentMethod{}, err
	}
	if !pm.IsActive() {
		slog.InfoContext(ctx, "card already removed; the late attach leaves it removed",
			"tenant_id", tenantID, "customer_id", customerID,
			"stripe_payment_method_id", stripePaymentMethodID)
		return pm, nil
	}

	stripeSyncErr := ""
	if pm.IsDefault && pm.StripePaymentMethodID != "" {
		if err := s.stripe.SetDefaultPaymentMethod(ctx, tenantID, customerID, pm.StripePaymentMethodID); err != nil {
			slog.WarnContext(ctx, "failed to sync the attached default payment method to Stripe",
				"tenant_id", tenantID, "customer_id", customerID,
				"stripe_payment_method_id", pm.StripePaymentMethodID, "error", err)
			stripeSyncErr = err.Error()
		}
	}

	if s.auditLogger != nil {
		meta := map[string]any{
			"action":      "attached",
			"customer_id": customerID,
			"type":        details.Type,
			"card_brand":  details.Brand,
			"card_last4":  details.Last4,
			"is_default":  pm.IsDefault,
		}
		if stripeSyncErr != "" {
			meta["stripe_sync_error"] = stripeSyncErr
		}
		_ = s.auditLogger.Log(ctx, tenantID, "create", "payment_method", pm.ID, pmLabel(pm), meta)

		if replacedDefault {
			trigger := "replaced_refused_default"
			if makeDefault {
				trigger = "setup_link"
			}
			changed := map[string]any{
				"action":      "default_changed",
				"customer_id": customerID,
				"card_brand":  pm.CardBrand,
				"card_last4":  pm.CardLast4,
				"trigger":     trigger,
			}
			if stripeSyncErr != "" {
				changed["stripe_sync_error"] = stripeSyncErr
			}
			_ = s.auditLogger.Log(ctx, tenantID, "update", "payment_method", pm.ID, pmLabel(pm), changed)
		}
	}
	return pm, nil
}

// pmLabel returns the card's name for the audit log, such as "VISA ····4242".
func pmLabel(pm PaymentMethod) string {
	if pm.CardBrand == "" && pm.CardLast4 == "" {
		return pm.Type
	}
	return fmt.Sprintf("%s ····%s", pm.CardBrand, pm.CardLast4)
}
