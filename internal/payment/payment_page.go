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

// stripeCustomerEnsurer finds or creates the Stripe customer for a Hardcount
// customer, and saves the mapping. *paymentmethods.StripeAdapter satisfies
// it. It is an interface because paymentmethods imports this package.
type stripeCustomerEnsurer interface {
	EnsureStripeCustomer(ctx context.Context, tenantID, customerID string) (string, error)
}

// PaymentPage opens the Stripe page a customer pays an invoice on: a Checkout
// Session in payment mode, with one line item that holds the whole total.
// Hardcount computes the tax, so Stripe's automatic_tax is off on purpose:
// the amount already includes the invoice's tax.
//
// It implements hostedinvoice.CheckoutSessionCreator. The caller is a public,
// unauthenticated request, whose mode hostedinvoice.resolveInvoice set on the
// ctx from the invoice's own row.
//
// The metadata carries the invoice's id, by which the payment-intent webhook
// finds the invoice and settles it (Stripe.SettleSucceeded), and
// hardcount_purpose=hosted_invoice_pay, by which a decline on this page leaves
// the invoice as it was.
//
// `ensurer` finds or creates the Stripe customer, so the Checkout session
// can attach the saved card to it. Without `customer` and
// `setup_future_usage=off_session`, Stripe takes the card but never links it
// to the Hardcount customer's Stripe customer record, so it could not be
// charged later.
type PaymentPage struct {
	clients *StripeClients
	ensurer stripeCustomerEnsurer
	// sessions is the checkout-claim ledger (ADR-068). The claim is written
	// first, and the Stripe idempotency key comes from the claim, so one
	// invoice can never hold two live sessions that take payment.
	sessions *CheckoutSessionStore
	// audit emits inside the transaction (ADR-090), so the hosted-checkout
	// claim, the flow's one lasting change, carries its evidence atomically.
	// It is set at construction: a public money path reached with a
	// customer's token must never run unaudited without a word.
	audit *audit.Logger
}

// NewPaymentPage returns the creator of invoice payment pages.
func NewPaymentPage(clients *StripeClients, ensurer stripeCustomerEnsurer, sessions *CheckoutSessionStore, auditLogger *audit.Logger) *PaymentPage {
	return &PaymentPage{clients: clients, ensurer: ensurer, sessions: sessions, audit: auditLogger}
}

// CreateInvoicePaymentSession returns the address of the Stripe page for inv.
// It reuses the invoice's open page while that is live. It returns
// ErrChargeInFlight when a payment may already be under way, and
// stripe_not_connected when the tenant has no key for the mode.
func (a *PaymentPage) CreateInvoicePaymentSession(
	ctx context.Context, tenantID string, inv domain.Invoice, successURL, cancelURL string,
) (string, error) {
	if a == nil || a.clients == nil {
		return "", fmt.Errorf("stripe not configured")
	}
	if a.sessions == nil {
		// Fail loudly. Creating a session without the claim ledger allows
		// the double charge this type exists to prevent (ADR-068).
		return "", fmt.Errorf("hosted invoice: checkout session store not wired")
	}
	// Livemode comes from ctx, where resolveInvoice pinned it from the
	// public_token lookup. Do not read it with a raw db.Pool query on
	// `invoices`: that table has RLS, and without app.tenant_id or
	// app.bypass_rls on the session the policy returns no rows ("resolve
	// livemode: sql: no rows in result set").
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
	if a.ensurer == nil {
		return "", fmt.Errorf("hosted invoice: Stripe customer ensurer not wired")
	}
	stripeCustomerID, err := a.ensurer.EnsureStripeCustomer(ctx, tenantID, inv.CustomerID)
	if err != nil {
		return "", fmt.Errorf("ensure stripe customer: %w", err)
	}

	// ---- Claim protocol (ADR-068) ----
	// Reuse an open claim while its session is live, and supersede it once it
	// has expired. When two POSTs race, the loser gets the winner's session
	// through the claim's idempotency key. To re-drive a claim is to send its
	// Stripe create again with that key.
	claim, err := a.sessions.GetOpenForInvoice(ctx, tenantID, inv.ID)
	switch {
	case err == nil:
		expired := claim.ExpiresAt != nil && time.Now().After(claim.ExpiresAt.Add(-time.Minute))
		if claim.URL == "" && time.Since(claim.CreatedAt) > checkoutPendingRedriveLimit {
			// A pending claim too old to re-drive: supersede and claim fresh.
			expired = true
		}
		if !expired && claim.URL != "" {
			// Plain reuse: both devices get the same session. Nothing
			// changes, because the claim already exists and only its
			// winner emitted a row. Tell the audit observer so. Otherwise
			// a customer who clicks "Pay" twice is reported as an
			// uncovered change forever. A detector that raises false
			// alarms on a normal retry is one nobody keeps (ADR-090).
			audit.MarkSkip(ctx)
			return claim.URL, nil
		}
		if !expired && claim.URL == "" {
			// A pending claim: a crash between insert and create, or a
			// racing winner still creating. Re-drive the create with the
			// claim's own idempotency key, and Stripe returns the same
			// session either way. There is no new claim row, so there is
			// no emission: declare the skip, as above.
			audit.MarkSkip(ctx)
			return a.mintForClaim(ctx, sc, claim, stripeCustomerID, inv, successURL, cancelURL)
		}
		if expired && claim.StripeSessionID != "" {
			// The claim is at the end of its life, and its session may
			// still be live: the customer may be paying it right now. Ask
			// Stripe for the session's real state before creating a second
			// way to pay. Expiring a completed session fails, and creating a
			// new one anyway would charge twice.
			if perr := ExpireStripeSession(ctx, sc, claim.StripeSessionID); perr != nil {
				if errors.Is(perr, ErrSessionCompleted) {
					// The customer already paid, and the webhook settles
					// it. Never create a new session here.
					return "", ErrChargeInFlight
				}
				// Neither expired nor confirmed closed: the old page may
				// still take payment, so a second page could take two
				// payments. Fail, and the customer retries. The old page
				// also expires on its own within the hour.
				return "", fmt.Errorf("expire the previous payment page: %w", perr)
			}
		}
		// Supersede the stale claim. Every caller then claims fresh below,
		// whether its flip won or not: the one-open-claim index lets one
		// insert win, and ClaimOpenAudited hands the others that claim.
		if _, sErr := a.sessions.Supersede(ctx, tenantID, claim.ID); sErr != nil {
			return "", fmt.Errorf("supersede stale claim: %w", sErr)
		}
	case errors.Is(err, errs.ErrNotFound):
		// No open claim. Claim fresh below, after closing any superseded
		// session still live at Stripe. The supersede above can leave one:
		// it supersedes a pending claim without calling Stripe, and a create
		// still in flight can then record its session on that row
		// (mintForClaim). A new page beside it would leave the customer two
		// live pages.
		if cerr := a.expireSupersededSessions(ctx, sc, tenantID, inv.ID); cerr != nil {
			return "", cerr
		}
	default:
		return "", fmt.Errorf("read open checkout claim: %w", err)
	}

	var emit func(tx *sql.Tx, claim CheckoutClaim) error
	if a.audit != nil {
		emit = func(tx *sql.Tx, claim CheckoutClaim) error {
			return a.audit.LogInTx(ctx, tx, audit.Entry{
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
	}
	freshClaim, _, err := a.sessions.ClaimOpenAudited(ctx, tenantID, inv.ID, inv.Currency, livemode, emit)
	if err != nil {
		// ErrInvoiceNotPayable and ErrChargeInFlight return typed, and the
		// handler maps them to accurate 409s.
		return "", err
	}
	if freshClaim.URL != "" {
		// Loser protocol fast path: the winner already filled the session.
		return freshClaim.URL, nil
	}
	return a.mintForClaim(ctx, sc, freshClaim, stripeCustomerID, inv, successURL, cancelURL)
}

// hostedInvoiceCheckoutParams builds the Stripe Checkout session request for
// one hosted-invoice claim. It is a pure function of its inputs: every
// re-drive replays the claim id as the idempotency key, and Stripe rejects a
// replayed key whose params changed.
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
	// Put the metadata on both the session and the PaymentIntent. Session
	// metadata lives only on the checkout_session object, and Stripe does
	// not copy it to the PaymentIntent. The webhook path routes
	// payment_intent.succeeded to its invoice by reading
	// hardcount_invoice_id from the PaymentIntent's metadata
	// (handler.go). So PaymentIntentData.Metadata is the
	// copy that matters. The session copy lets an operator see it when
	// looking at a checkout session in the Stripe dashboard.
	meta := map[string]string{
		"hardcount_invoice_id":  inv.ID,
		"hardcount_tenant_id":   claim.TenantID,
		"hardcount_customer_id": inv.CustomerID,
		"hardcount_purpose":     PurposeHostedInvoicePay,
	}
	// `customer` with `setup_future_usage=off_session` is Stripe's standard
	// pattern for "charge now, and save the card to charge future invoices
	// automatically" (https://docs.stripe.com/payments/save-during-payment).
	// Without `customer`, Stripe makes a guest checkout, and the
	// PaymentMethod is never attached to anything. Without
	// `setup_future_usage`, the one-time PaymentIntent uses up the card and
	// detaches it. The next automatic charge needs both.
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
		// Expire the session at Stripe after 1h (Stripe allows 30m at
		// least, and defaults to 24h). With only the database TTL, a session
		// could take payment for about 23h with no one seeing it (ADR-068).
		// The expiry counts from the claim's creation, not from this call.
		// Every re-drive reuses the claim id as the idempotency key, and
		// Stripe rejects a replayed key whose params changed. So an expiry
		// counted from the call would break every retry.
		ExpiresAt: stripe.Int64(checkoutSessionExpiry(claim).Unix()),
		// Charge in the invoice's own currency. Unset, Stripe applies the
		// account's Adaptive Pricing setting, and may preselect the buyer's
		// local currency with a 2-4% conversion fee. The bank statement
		// then no longer matches the invoice and receipt (for example,
		// USD 10.29 charged as INR 1,010.68).
		AdaptivePricing: &stripe.CheckoutSessionCreateAdaptivePricingParams{
			Enabled: stripe.Bool(false),
		},
		Params: stripe.Params{
			Metadata: meta,
			// The claim id, so every re-drive for this claim gets the
			// same Stripe session.
			IdempotencyKey: stripe.String(claim.ID),
		},
	}
}

// mintForClaim creates the Stripe Checkout session for one claim, or
// re-drives it idempotently, and fills the claim row. The idempotency key is
// the claim id. So a crash before the fill, a concurrent loser and a retry
// all get the same session from Stripe, and one invoice can never have two
// live sessions that take payment.
func (a *PaymentPage) mintForClaim(
	ctx context.Context, sc *stripe.Client, claim CheckoutClaim,
	stripeCustomerID string, inv domain.Invoice, successURL, cancelURL string,
) (string, error) {
	sess, err := sc.V1CheckoutSessions.Create(ctx, hostedInvoiceCheckoutParams(claim, stripeCustomerID, inv, successURL, cancelURL))
	if err != nil {
		// A definite refusal made no session, so nothing can be paid on
		// this claim: release it. Left open, an unfilled claim reads as a
		// link about to reach the customer. It then holds every charge on
		// the invoice for domain.UnfilledClaimBlock
		// (domain.HostedCheckoutLiveSQL). An unclear answer keeps the claim,
		// because its re-drive replays the same idempotency key.
		if IsDefiniteRefusal(err) {
			if rerr := a.sessions.ReleaseRefused(ctx, claim.TenantID, claim.ID); rerr != nil {
				slog.WarnContext(ctx, "checkout: releasing a claim Stripe refused failed; it stops holding charges at holds_until",
					"claim_id", claim.ID, "invoice_id", claim.InvoiceID, "holds_until", claim.CreatedAt.Add(domain.UnfilledClaimBlock), "error", rerr)
			}
		}
		// Below Stripe's minimum charge: the page says so (409
		// amount_below_minimum). Nothing is recorded, as no charge was made.
		if bm := belowMinimumOf(err); bm != nil {
			return "", bm
		}
		return "", fmt.Errorf("checkout session: %w", err)
	}
	// Save Stripe's actual expiry, which Stripe may clamp, with a
	// compare-and-set. Losing the compare-and-set to a concurrent re-drive is
	// fine: same session, same values.
	expiresAt := time.Unix(sess.ExpiresAt, 0).UTC()
	status, fErr := a.sessions.FillSession(ctx, claim.TenantID, claim.ID, sess.ID, sess.URL, expiresAt)
	if fErr != nil {
		// Never hand out a session Hardcount has not recorded. The
		// reconciler and the expire sweeps find sessions by their recorded
		// id, so an unrecorded one could be paid with nothing ever looking
		// at it. The customer retries, and the re-drive replays the same
		// session and fills the row.
		return "", fmt.Errorf("record checkout session: %w", fErr)
	}
	if status != "open" {
		// The claim was closed while this create was in flight: by a settle
		// or a void, or by another Pay press that found it stale. Handing
		// out this URL would leave a page beside a newer one, or on an
		// invoice that is no longer payable. Close this session. If this
		// expire fails, the recorded id lets the sweeps finish the job.
		if perr := ExpireStripeSession(ctx, sc, sess.ID); perr != nil {
			slog.WarnContext(ctx, "checkout: expire of a replaced claim's session failed",
				"claim_id", claim.ID, "error", perr)
		}
		return "", ErrChargeInFlight
	}
	return sess.URL, nil
}

// checkoutPendingRedriveLimit bounds how long a claim whose Stripe create
// never landed may be re-driven: 25 minutes for a one-hour session. Stripe
// requires expires_at at least 30 minutes ahead, and the expiry is fixed when
// the claim is created, so the limit stops 5 minutes short of that. Past it,
// a create that never reached Stripe can no longer succeed. Such a claim's
// URL was never handed out, because mintForClaim returns a URL only once it
// is recorded. So superseding the claim leaves nothing payable behind.
const checkoutPendingRedriveLimit = domain.CheckoutSessionTTL - 30*time.Minute - 5*time.Minute

func checkoutSessionExpiry(claim CheckoutClaim) time.Time {
	return claim.CreatedAt.Add(domain.CheckoutSessionTTL)
}

// expireSupersededSessions expires, at Stripe, every superseded session of
// the invoice that may still be live. A completed one means the customer
// already paid it. It then returns ErrChargeInFlight, so no new session is
// created, and the webhook or the reconciler settles the payment. A session
// that can be neither expired nor confirmed closed fails the create, because
// two payable pages for one invoice could take two payments.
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
			// Unknown state: the superseded page may still take payment,
			// so do not create another one beside it. Fail, and the
			// customer retries.
			return fmt.Errorf("expire superseded payment page %s: %w", c.StripeSessionID, perr)
		}
	}
	return nil
}
