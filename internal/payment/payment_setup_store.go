package payment

import (
	"context"
	"database/sql"

	"github.com/gethardcount/hardcount/internal/domain"
)

// PaymentSetupStore keeps a customer's Stripe ID. A read also returns their
// default card, which payment_methods keeps.
type PaymentSetupStore interface {
	// UpsertPaymentSetupAudited saves the customer's Stripe ID and runs emit
	// in the same transaction, for the audit row (ADR-090).
	UpsertPaymentSetupAudited(ctx context.Context, tenantID string, ps domain.CustomerPaymentSetup, emit func(tx *sql.Tx) error) (domain.CustomerPaymentSetup, error)
	GetPaymentSetup(ctx context.Context, tenantID, customerID string) (domain.CustomerPaymentSetup, error)
}
