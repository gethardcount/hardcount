package billing

import (
	"context"
	"fmt"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// CustomerLookup is the narrow surface PreviewService needs from
// customer.Store. Returns errs.ErrNotFound for cross-tenant IDs (RLS hides
// the row); the handler propagates that as 404 customer_not_found.
type CustomerLookup interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
}

// ActiveSubscriptionLookup reads a customer's active subscription, which a
// preview is for. Implemented by *subscription.PostgresStore.
type ActiveSubscriptionLookup interface {
	ActiveByCustomer(ctx context.Context, tenantID, customerID string) (domain.Subscription, bool, error)
}

// PreviewService answers POST /v1/invoices/create_preview. See
// docs/dev/design/create-preview.md.
//
// It checks the customer exists, reads their active subscription, and asks
// the engine for the lines (previewCycle). It rates nothing itself. The engine prices with the rater that prices the
// invoice (rateUsageWindows, rate.go) and domain.ComputeAmountCents. A
// preview reads every meter's usage per price through usage.AggregateClaims;
// the invoice reads a meter priced by one catch-all price as a meter total
// (AggregateForBillingPeriod). So the two agree only while those reads
// agree.
type PreviewService struct {
	engine        *Engine
	customers     CustomerLookup
	subscriptions ActiveSubscriptionLookup
}

// NewPreviewService wires the composition. All three collaborators are
// required.
func NewPreviewService(engine *Engine, customers CustomerLookup, subscriptions ActiveSubscriptionLookup) *PreviewService {
	return &PreviewService{
		engine:        engine,
		customers:     customers,
		subscriptions: subscriptions,
	}
}

// CreatePreview estimates the next invoice of the customer's active
// subscription from the usage recorded so far. It writes nothing. A customer
// of another account is ErrNotFound (row-level security). A customer with no
// plan is a 422 with code customer_has_no_plan, the code the customer usage
// endpoint answers too, so the dashboard handles both with one branch.
func (s *PreviewService) CreatePreview(ctx context.Context, tenantID, customerID string) (PreviewResult, error) {
	customerID = strings.TrimSpace(customerID)
	if customerID == "" {
		return PreviewResult{}, errs.Required("customer_id")
	}
	if _, err := s.customers.Get(ctx, tenantID, customerID); err != nil {
		return PreviewResult{}, err
	}
	sub, found, err := s.subscriptions.ActiveByCustomer(ctx, tenantID, customerID)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("read the active subscription: %w", err)
	}
	// An active subscription with no current period (old data) has nothing
	// to preview either: the same answer customer usage gives.
	if !found || sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return PreviewResult{}, errs.Invalid("customer_id", "the customer has no plan").WithCode("customer_has_no_plan")
	}
	return s.engine.previewCycle(ctx, sub)
}
