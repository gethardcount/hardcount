package customer

import (
	"context"
	"database/sql"

	"github.com/gethardcount/hardcount/internal/domain"
)

type Store interface {
	Create(ctx context.Context, tenantID string, c domain.Customer) (domain.Customer, error)
	// CreateAudited runs emit on the SAME transaction as the customer INSERT
	// (ADR-090 in-tx emission): the customer row, its audit row and its plan
	// commit or roll back together. The service builds emit (it owns the
	// audit-row content and the plan); the store owns the transaction and
	// exposes it. emit receives the persisted customer so the rows can
	// reference the store-assigned id. nil emit = unaudited write (narrow
	// tests, internal callers).
	CreateAudited(ctx context.Context, tenantID string, c domain.Customer, emit func(tx *sql.Tx, out domain.Customer) error) (domain.Customer, error)
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetByExternalID(ctx context.Context, tenantID, externalID string) (domain.Customer, error)
	List(ctx context.Context, filter ListFilter) ([]domain.Customer, int, error)

	// WithCustomerRulesLock opens a tenant transaction, takes the
	// customer-rules lock (postgres.LockCustomerRulesTx), reads the customer
	// on that transaction and calls fn with both. It commits when fn returns
	// nil and rolls back otherwise. ErrNotFound when RLS shows no such
	// customer; fn is then not called.
	//
	// The read comes after the lock, so locked holds every change that an
	// earlier holder committed: another customer update, or a subscription
	// create or item change, which take the same lock. fn runs
	// its checks on locked and then writes on tx.
	WithCustomerRulesLock(ctx context.Context, tenantID, id string, fn func(tx *sql.Tx, locked domain.Customer) error) error
	// UpdateTx writes c's display name, email, CC list and status on tx and
	// returns the saved row. ErrNotFound when the row is gone. Call it
	// inside WithCustomerRulesLock.
	UpdateTx(ctx context.Context, tx *sql.Tx, c domain.Customer) (domain.Customer, error)

	// UpsertBillingProfileTx writes the customer's billing profile on tx.
	// Call it inside WithCustomerRulesLock, so its currency check and its
	// write are one step against subscription creates.
	UpsertBillingProfileTx(ctx context.Context, tx *sql.Tx, tenantID string, bp domain.CustomerBillingProfile) (domain.CustomerBillingProfile, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)

	// SetStripeCustomerID writes the canonical Stripe Customer mapping
	// onto the customers row (migration 0096). Replaces the older
	// UpsertPaymentSetup-on-store path that doubled as a 1:1 summary
	// cache. Card details and default-PM flag now live on
	// payment_methods rows, written by paymentmethods.Service.
	SetStripeCustomerID(ctx context.Context, tenantID, customerID, stripeCustomerID string) error

	// SetCostDashboardToken writes (or rotates) the public cost-dashboard
	// token on a customer row. Old tokens are discarded immediately —
	// the public route validates against this single column, so the
	// previous URL stops working as soon as the UPDATE commits.
	SetCostDashboardToken(ctx context.Context, tenantID, customerID, token string) error

	// GetByCostDashboardToken resolves the customer behind a public
	// cost-dashboard token. RLS-bypass query (the token IS the
	// credential — no tenant context yet); the returned customer's
	// tenant_id scopes everything that follows.
	GetByCostDashboardToken(ctx context.Context, token string) (domain.Customer, error)
}

type ListFilter struct {
	TenantID   string
	Status     string
	ExternalID string
	// Search filters by display_name, email, external_id, or id —
	// case-insensitive substring. display_name and email are encrypted
	// at rest, so the store CANNOT push this into SQL ILIKE; it streams
	// a bounded scan, decrypts, and matches in Go (see listSearch).
	// Empty = no filter. Backs the dashboard search box and the
	// command palette.
	Search string
	// IDs scopes the result to a specific set of customer IDs. Used by
	// other list pages (Invoices, Subscriptions, etc.) to fetch
	// exactly the customers referenced by their primary rows, avoiding
	// the "list-then-client-side-join" anti-pattern that surfaces
	// "Unknown" rows when a referenced customer falls off the default
	// 50-row page of an unrelated list. Empty = no ID filter applied.
	IDs []string
	// NoPlan keeps the customers with no active subscription (?plan=none):
	// Home's count of customers with no plan opens this list.
	NoPlan bool
	// Failing keeps the customers whose plan's billing is failing
	// (?billing=failing), by the predicate GET /v1/subscriptions?billing=failing
	// uses: Home's count of them opens this list.
	Failing bool
	Limit   int
	Offset  int
	Sort    string // closed allow-list (validated in store); empty defaults to created_at
	SortDir string // "asc" or "desc"; empty defaults to desc
}
