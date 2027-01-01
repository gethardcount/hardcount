// Package paymentmethods keeps the cards a customer has saved at Stripe, in
// payment_methods. A customer can have several. One is the default, and it is
// the one Hardcount charges.
//
// A card is added when Stripe reports it: by a webhook, or by the reconciler
// for a payment page whose webhook was lost. The operator manages cards through
// the API.
package paymentmethods

import (
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// PaymentMethod is one row of payment_methods.
type PaymentMethod struct {
	ID                    string
	TenantID              string
	Livemode              bool
	CustomerID            string
	StripePaymentMethodID string
	Type                  string // the method's type as Stripe names it; see Chargeable
	CardBrand             string
	CardLast4             string
	CardExpMonth          int
	CardExpYear           int
	// CardFingerprint is Stripe's value for the card number. It stays the same
	// when the customer saves the same card again, so Upsert can replace the
	// older row. Empty on old rows, and for a method that is not a card.
	CardFingerprint string
	IsDefault       bool
	DetachedAt      *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// View returns the payment method as the API and the payment_method.* webhooks
// show it.
func (p PaymentMethod) View() domain.PaymentMethodView {
	return domain.PaymentMethodView{
		ID: p.ID, CustomerID: p.CustomerID, Type: p.Type, Chargeable: p.Chargeable(),
		CardBrand: p.CardBrand, CardLast4: p.CardLast4,
		CardExpMo: p.CardExpMonth, CardExpYr: p.CardExpYear,
		IsDefault: p.IsDefault, CreatedAt: p.CreatedAt,
	}
}

// IsActive reports whether the method has not been removed.
func (p PaymentMethod) IsActive() bool { return p.DetachedAt == nil }

// Chargeable reports whether Hardcount can charge this method
// (domain.PaymentMethodChargeable). One it cannot is saved and listed, but is
// never the default.
func (p PaymentMethod) Chargeable() bool { return domain.PaymentMethodChargeable(p.Type) }
