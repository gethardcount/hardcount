package customer

import (
	"context"
	"database/sql"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	Create(ctx context.Context, tenantID string, c domain.Customer) (domain.Customer, error)
	// CreateAudited saves a customer and runs emit in the same transaction.
	// emit gets the saved customer and writes the audit row and the plan, so
	// all of it is saved or none of it (ADR-090). A nil emit writes only the
	// customer.
	CreateAudited(ctx context.Context, tenantID string, c domain.Customer, emit func(tx *sql.Tx, out domain.Customer) error) (domain.Customer, error)
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetByExternalID(ctx context.Context, tenantID, externalID string) (domain.Customer, error)
	List(ctx context.Context, filter ListFilter) ([]domain.Customer, int, error)

	// WithCustomerRulesLock calls fn in a transaction that holds the
	// customer-rules lock (postgres.LockCustomerRulesTx). It commits when fn
	// returns nil. Without such a customer it returns ErrNotFound and does not
	// call fn.
	//
	// locked is read after the lock is taken, so it has every change that an
	// earlier holder made. Other updates of the customer and changes of their
	// plan take the same lock. fn checks its rules on locked and then writes
	// on tx.
	WithCustomerRulesLock(ctx context.Context, tenantID, id string, fn func(tx *sql.Tx, locked domain.Customer) error) error
	// UpdateTx saves c's name, emails, status and whether to stop when credit
	// runs out, and returns the saved customer, or ErrNotFound. Call it inside
	// WithCustomerRulesLock.
	UpdateTx(ctx context.Context, tx *sql.Tx, c domain.Customer) (domain.Customer, error)

	// UpsertBillingProfileTx saves the billing profile. Call it inside
	// WithCustomerRulesLock, so that no plan can change between the currency
	// check and the write.
	UpsertBillingProfileTx(ctx context.Context, tx *sql.Tx, tenantID string, bp domain.CustomerBillingProfile) (domain.CustomerBillingProfile, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)

	// SetStripeCustomerID links the customer to their Stripe customer. Another
	// ID than the stored one is refused.
	SetStripeCustomerID(ctx context.Context, tenantID, customerID, stripeCustomerID string) error

	// SetCostDashboardToken gives the customer a new token for their cost
	// page. The old one stops working at once.
	SetCostDashboardToken(ctx context.Context, tenantID, customerID, token string) error

	// GetByCostDashboardToken returns the customer whose cost page the token
	// opens, in any tenant. What follows must use that customer's tenant.
	GetByCostDashboardToken(ctx context.Context, token string) (domain.Customer, error)
}

type ListFilter struct {
	TenantID   string
	Status     string
	ExternalID string
	// Search keeps the customers whose name, email, external_id or ID contains
	// it, in any case. Names and emails are encrypted, so listSearch compares
	// them in Go.
	Search string
	// IDs keeps only these customers. Other lists use it to read the names
	// that they show.
	IDs []string
	// NoPlan keeps the customers without a plan (?plan=none). The count on
	// Home links to this list.
	NoPlan bool
	// Failing keeps the customers whose billing is failing (?billing=failing),
	// by the same rule as GET /v1/subscriptions?billing=failing. The count on
	// Home links to this list.
	Failing bool
	Limit   int
	Offset  int
	Sort    string // closed allow-list (validated in store); empty defaults to created_at
	SortDir string // "asc" or "desc"; empty defaults to desc
}
