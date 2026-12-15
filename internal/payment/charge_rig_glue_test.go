package payment

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// The seams the interrupted-charge tests (#976, ADR-127) reach production
// through: taking the hold, charging under it, releasing it, and what the read
// by id returns. This is the only test file written against the API's current
// shape; the scenarios in interrupted_charge_integration_test.go do not
// change when it does.

// chargeClaim is what a claim gave its owner: its hold token.
type chargeClaim struct{ hold domain.ChargeHold }

func (c chargeClaim) ok() bool { return c.hold.Held() }

func (r *chargeRig) claim(kind chargeKind, invoiceID string) (chargeClaim, error) {
	var h domain.ChargeHold
	var err error
	switch kind {
	case autoCharge:
		h, err = r.invoices.ClaimAutoCharge(r.ctx, r.tenantID, invoiceID)
	case collect:
		h, err = r.invoices.ClaimChargeForManualCollect(r.ctx, r.tenantID, invoiceID)
	}
	return chargeClaim{hold: h}, err
}

func (r *chargeRig) chargeUnder(ctx context.Context, c chargeClaim, inv domain.Invoice, card string) (domain.Invoice, error) {
	return r.stripe.ChargeInvoice(ctx, r.tenantID, inv, c.hold, stripeCustomerOf(inv), card)
}

func (r *chargeRig) release(c chargeClaim, invoiceID string) error {
	return r.invoices.ReleaseChargeHold(r.ctx, r.tenantID, invoiceID, c.hold)
}

// setFakeListFields fills what the read reports beyond the common
// PaymentIntent fields: the invoice it is for, and whether any confirm reached
// a bank.
func setFakeListFields(res *PaymentIntentResult, pi *fakePI) {
	res.InvoiceID = pi.invoiceID
	// A charge exists once a confirm reached the card network: it succeeded,
	// is processing, or was declined (and may since have been canceled).
	res.Charged = pi.status == "succeeded" || pi.status == "processing" || pi.declineCode != "" || pi.refunded
}

// fakeAuthFailedErr is LiveStripeClient's error for a rejected API key.
func fakeAuthFailedErr() error {
	return &PaymentError{Message: "Invalid API Key provided"}
}
