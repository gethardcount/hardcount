package payment

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v82"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// stripeCustomerEnsurer finds or creates the Stripe customer of a Hardcount
// customer, and saves the ID. *paymentmethods.StripeAdapter implements it. It
// is an interface because paymentmethods imports this package.
type stripeCustomerEnsurer interface {
	EnsureStripeCustomer(ctx context.Context, tenantID, customerID string) (string, error)
}

// PaymentPage makes the Stripe page on which a customer pays an invoice: a
// Checkout Session with one line for the whole total. The total includes the
// tax Hardcount worked out, so Stripe must not add its own (automatic_tax is
// off).
//
// Its callers are public requests. ctx must carry the invoice's mode, which
// hostedinvoice.resolveInvoice puts there.
//
// The session's metadata has the invoice's ID, by which the webhook finds the
// invoice, and hardcount_purpose=hosted_invoice_pay, by which a declined card
// on this page leaves the invoice as it was.
//
// It implements hostedinvoice.CheckoutSessionCreator.
type PaymentPage struct {
	clients *StripeClients
	ensurer stripeCustomerEnsurer
	// sessions keeps the claims (ADR-068). The claim is saved first and its ID
	// is Stripe's idempotency key, so an invoice never has two pages that can
	// take a payment.
	sessions *CheckoutSessionStore
	// auditLogger records each new page, in the transaction that saves its
	// claim (ADR-090). It is a constructor argument, so a server cannot start
	// without it.
	auditLogger *audit.Logger
}

// NewPaymentPage returns a PaymentPage.
func NewPaymentPage(clients *StripeClients, ensurer stripeCustomerEnsurer, sessions *CheckoutSessionStore, auditLogger *audit.Logger) *PaymentPage {
	return &PaymentPage{clients: clients, ensurer: ensurer, sessions: sessions, auditLogger: auditLogger}
}

// CreateInvoicePaymentSession returns the address of the Stripe page for inv.
// It reuses the invoice's open page while that is live. It returns
// ErrChargeInFlight when a payment may already be under way, and
// stripe_not_connected when the tenant has no key for the mode.
func (a *PaymentPage) CreateInvoicePaymentSession(
	ctx context.Context, tenantID string, inv domain.Invoice, successURL, cancelURL string,
) (string, error) {
	// Take the mode from ctx. A plain query on invoices would find no row:
	// row-level security hides them all without a tenant.
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	sc, err := a.clients.Resolve(ctx, tenantID, livemode)
	if err != nil {
		return "", fmt.Errorf("read Stripe credentials for livemode=%v: %w", livemode, err)
	}
	if sc == nil {
		return "", errs.StripeNotConnected()
	}
	stripeCustomerID, err := a.ensurer.EnsureStripeCustomer(ctx, tenantID, inv.CustomerID)
	if err != nil {
		return "", fmt.Errorf("ensure stripe customer: %w", err)
	}

	// Use the invoice's open claim while its page is live, and replace it once
	// it is too old. Of two requests at once, both get the same page, because
	// both send Stripe the claim's ID as the idempotency key. So a create can
	// always be sent again (ADR-068).
	claim, err := a.sessions.GetOpenForInvoice(ctx, tenantID, inv.ID)
	switch {
	case err == nil:
		expired := claim.ExpiresAt != nil && time.Now().After(claim.ExpiresAt.Add(-time.Minute))
		if claim.URL == "" && time.Since(claim.CreatedAt) > checkoutPendingRedriveLimit {
			// The claim never got a session and is too old to try again:
			// replace it.
			expired = true
		}
		if !expired && claim.URL != "" {
			// The page is still live: give it out again. Nothing changes, so
			// tell the audit check not to expect a row, or every second press
			// of Pay is reported.
			audit.MarkSkip(ctx)
			return claim.URL, nil
		}
		if !expired && claim.URL == "" {
			// The claim has no session yet. Either a crash came first, or
			// another request is creating it now. Send the create again:
			// Stripe returns the same session in both cases. The claim is not
			// new, so there is no audit row.
			audit.MarkSkip(ctx)
			return a.mintForClaim(ctx, sc, claim, stripeCustomerID, inv, successURL, cancelURL)
		}
		if expired && claim.StripeSessionID != "" {
			// The claim is too old, but its page may be live, and the customer
			// may be paying on it now. Close it at Stripe before making
			// another. A page that was paid cannot be closed, and a second one
			// could charge the customer twice.
			if perr := ExpireStripeSession(ctx, sc, claim.StripeSessionID); perr != nil {
				if errors.Is(perr, ErrSessionCompleted) {
					// The customer has paid, and the webhook records it.
					return "", ErrChargeInFlight
				}
				// The old page may still take a payment, so make no second
				// one. The customer can try again, and the old page expires
				// within the hour.
				return "", fmt.Errorf("expire the previous payment page: %w", perr)
			}
		}
		// Replace the old claim. It does not matter which of two requests does
		// this: below, one creates the new claim and the other gets it.
		if _, sErr := a.sessions.Supersede(ctx, tenantID, claim.ID); sErr != nil {
			return "", fmt.Errorf("supersede stale claim: %w", sErr)
		}
	case errors.Is(err, errs.ErrNotFound):
		// There is no open claim. Before making one, close any replaced
		// session that is still live. The step above can leave one: it
		// replaces a claim with no session without asking Stripe, and a create
		// still on its way can then save a session on it (mintForClaim).
		if cerr := a.expireSupersededSessions(ctx, sc, tenantID, inv.ID); cerr != nil {
			return "", cerr
		}
	default:
		return "", fmt.Errorf("read open checkout claim: %w", err)
	}

	emit := func(tx *sql.Tx, claim CheckoutClaim) error {
		return a.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionUpdate,
			ResourceType:  "invoice",
			ResourceID:    inv.ID,
			ResourceLabel: inv.InvoiceNumber,
			Metadata: map[string]any{
				"action":       "hosted_checkout_started",
				"amount_cents": claim.AmountCents,
				"currency":     claim.Currency,
				"claim_id":     claim.ID,
			},
		})
	}
	freshClaim, _, err := a.sessions.ClaimOpenAudited(ctx, tenantID, inv.ID, inv.Currency, livemode, emit)
	if err != nil {
		// The handler answers ErrInvoiceNotPayable and ErrChargeInFlight with
		// a 409.
		return "", err
	}
	if freshClaim.URL != "" {
		// Another request made the claim and its session already.
		return freshClaim.URL, nil
	}
	return a.mintForClaim(ctx, sc, freshClaim, stripeCustomerID, inv, successURL, cancelURL)
}

// hostedInvoiceCheckoutParams returns the Stripe request for a claim's page.
// The same claim must always give the same request: Stripe refuses a repeated
// idempotency key with other values. So read no clock here and nothing that
// can change.
func hostedInvoiceCheckoutParams(
	claim CheckoutClaim, stripeCustomerID string, inv domain.Invoice, successURL, cancelURL string,
) *stripe.CheckoutSessionCreateParams {
	currency := strings.ToLower(claim.Currency)
	productName := "Invoice " + inv.InvoiceNumber
	if inv.BillingReason == domain.BillingReasonTopup {
		// A top-up has no number until it is paid. Stripe's page shows one
		// line for the whole amount, so its name says the tax in it.
		productName = "Prepaid credit"
		if inv.TaxAmountCents > 0 {
			taxName := inv.TaxName
			if taxName == "" {
				taxName = "tax"
			}
			productName += ": " + domain.FormatMoneyMinor(inv.AmountDueCents-inv.TaxAmountCents, inv.Currency) +
				" plus " + domain.FormatMoneyMinor(inv.TaxAmountCents, inv.Currency) + " " + taxName
		}
	}
	// Put the metadata on the PaymentIntent, because Stripe does not copy it
	// from the session, and the webhook finds the invoice by it. It is on the
	// session too, for an operator who looks at it in Stripe.
	meta := map[string]string{
		"hardcount_invoice_id":  inv.ID,
		"hardcount_tenant_id":   claim.TenantID,
		"hardcount_customer_id": inv.CustomerID,
		"hardcount_purpose":     PurposeHostedInvoicePay,
	}
	// Both of these are needed to save the card for later charges
	// (https://docs.stripe.com/payments/save-during-payment). Without the
	// customer, the card belongs to no one. Without setup_future_usage, it can
	// be used only once.
	return &stripe.CheckoutSessionCreateParams{
		Customer: stripe.String(stripeCustomerID),
		Mode:     stripe.String(string(stripe.CheckoutSessionModePayment)),
		LineItems: []*stripe.CheckoutSessionCreateLineItemParams{
			{
				Quantity: stripe.Int64(1),
				PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
					Currency:   stripe.String(currency),
					UnitAmount: stripe.Int64(claim.AmountCents),
					ProductData: &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{
						Name: stripe.String(productName),
					},
				},
			},
		},
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		WalletOptions: &stripe.CheckoutSessionCreateWalletOptionsParams{
			Link: &stripe.CheckoutSessionCreateWalletOptionsLinkParams{Display: stripe.String(domain.CheckoutLinkDisplay)},
		},
		SuccessURL: stripe.String(successURL),
		CancelURL:  stripe.String(cancelURL),
		PaymentIntentData: &stripe.CheckoutSessionCreatePaymentIntentDataParams{
			Metadata:         meta,
			Description:      stripe.String(productName),
			SetupFutureUsage: stripe.String("off_session"),
		},
		// Let the page expire after an hour. Stripe's default is a day, and it
		// could take a payment all that time (ADR-068).
		//
		// Count the hour from the claim's creation, not from now. Sent again,
		// the request must be the same.
		ExpiresAt: stripe.Int64(checkoutSessionExpiry(claim).Unix()),
		// Charge in the invoice's currency. By default Stripe may offer the
		// buyer's own currency, for a fee, and their bank statement then does
		// not match the invoice.
		AdaptivePricing: &stripe.CheckoutSessionCreateAdaptivePricingParams{
			Enabled: stripe.Bool(false),
		},
		Metadata: meta,
		Params: stripe.Params{
			// The claim's ID, so the same claim always gets the same session.
			IdempotencyKey: stripe.String(claim.ID),
		},
	}
}

// mintForClaim creates the Stripe session for a claim and saves it on the
// claim. It can be called again for the same claim, after a crash or by
// another request, and gets the same session, because the claim's ID is the
// idempotency key.
func (a *PaymentPage) mintForClaim(
	ctx context.Context, sc *stripe.Client, claim CheckoutClaim,
	stripeCustomerID string, inv domain.Invoice, successURL, cancelURL string,
) (string, error) {
	sess, err := sc.V1CheckoutSessions.Create(ctx, hostedInvoiceCheckoutParams(claim, stripeCustomerID, inv, successURL, cancelURL))
	if err != nil {
		// Stripe refused, so there is no session: close the claim. Left open
		// it would stop every charge on the invoice for
		// domain.UnfilledClaimBlock, as if the customer were about to pay.
		// After an unclear answer keep it, because sending the create again
		// settles what happened.
		if IsDefiniteRefusal(err) {
			if rerr := a.sessions.ReleaseRefused(ctx, claim.TenantID, claim.ID); rerr != nil {
				slog.WarnContext(ctx, "checkout: releasing a claim Stripe refused failed; it stops holding charges at holds_until",
					"claim_id", claim.ID, "invoice_id", claim.InvoiceID, "holds_until", claim.CreatedAt.Add(domain.UnfilledClaimBlock), "error", rerr)
			}
		}
		// The amount is below Stripe's minimum. The page says so (409
		// amount_below_minimum).
		if bm := belowMinimumOf(err); bm != nil {
			return "", bm
		}
		return "", fmt.Errorf("checkout session: %w", err)
	}
	// Save the expiry Stripe gives, which can differ. If another request saved
	// the session first, it is the same one.
	expiresAt := time.Unix(sess.ExpiresAt, 0).UTC()
	status, fErr := a.sessions.FillSession(ctx, claim.TenantID, claim.ID, sess.ID, sess.URL, expiresAt)
	if fErr != nil {
		// Never give out a session that is not saved. The sweeps find sessions
		// by their saved ID, so a payment on this one could go unnoticed. The
		// customer tries again and gets the same session.
		return "", fmt.Errorf("record checkout session: %w", fErr)
	}
	if status != "open" {
		// The claim was closed meanwhile: the invoice was paid or voided, or
		// another request found the claim too old. Close this page too, and do
		// not give it out. If that fails, the sweeps do it later, by the saved
		// ID.
		if perr := ExpireStripeSession(ctx, sc, sess.ID); perr != nil {
			slog.WarnContext(ctx, "checkout: expire of a replaced claim's session failed",
				"claim_id", claim.ID, "error", perr)
		}
		return "", ErrChargeInFlight
	}
	return sess.URL, nil
}

// checkoutPendingRedriveLimit is how long the create of a claim without a
// session may be sent again: 25 minutes. Stripe wants an expiry at least 30
// minutes ahead, and the expiry is fixed at one hour after the claim was made,
// which leaves 30; 5 are to be safe.
//
// Replacing such a claim after that is safe. Its page was never given out,
// because mintForClaim returns a URL only once it is saved.
const checkoutPendingRedriveLimit = domain.CheckoutSessionTTL - 30*time.Minute - 5*time.Minute

func checkoutSessionExpiry(claim CheckoutClaim) time.Time {
	return claim.CreatedAt.Add(domain.CheckoutSessionTTL)
}

// expireSupersededSessions closes, at Stripe, every replaced page of the
// invoice that may still be live. When one was paid it returns
// ErrChargeInFlight, and the webhook or the reconciler records the payment.
// When one cannot be closed it returns an error. In both cases no new page may
// be made: two live pages could take two payments.
func (a *PaymentPage) expireSupersededSessions(ctx context.Context, sc *stripe.Client, tenantID, invoiceID string) error {
	live, err := a.sessions.ListUnresolvedForInvoice(ctx, tenantID, invoiceID)
	if err != nil {
		return fmt.Errorf("list superseded checkout sessions: %w", err)
	}
	for _, c := range live {
		if c.Status != "superseded" {
			continue
		}
		perr := ExpireStripeSession(ctx, sc, c.StripeSessionID)
		switch {
		case perr == nil:
			if mErr := a.sessions.MarkExpired(ctx, tenantID, c.ID); mErr != nil {
				slog.WarnContext(ctx, "checkout: record superseded session expiry failed",
					"invoice_id", invoiceID, "claim_id", c.ID, "error", mErr)
			}
		case errors.Is(perr, ErrSessionCompleted):
			return ErrChargeInFlight
		default:
			// The page may still take a payment, so make no other beside it.
			return fmt.Errorf("expire superseded payment page %s: %w", c.StripeSessionID, perr)
		}
	}
	return nil
}
