package billing

import (
	"context"
	"fmt"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// CustomerReader reads a customer. It returns errs.ErrNotFound for another
// tenant's customer too.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
}

// PreviewService answers POST /v1/invoices/create_preview. It finds the
// customer's active subscription and has the engine price it (previewCycle),
// so the preview and the invoice agree. docs/dev/design/create-preview.md has
// the design.
type PreviewService struct {
	engine        *Engine
	customers     CustomerReader
	subscriptions ActiveSubscriptionReader
}

// NewPreviewService needs all three arguments.
func NewPreviewService(engine *Engine, customers CustomerReader, subscriptions ActiveSubscriptionReader) *PreviewService {
	return &PreviewService{
		engine:        engine,
		customers:     customers,
		subscriptions: subscriptions,
	}
}

// CreatePreview estimates the customer's next invoice from the usage so far.
// It writes nothing. A customer with no plan is a 422 customer_has_no_plan,
// the code the customer usage endpoint has too.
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
	// Only old data has no period, and then there is nothing to preview.
	if !found || sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return PreviewResult{}, errs.Invalid("customer_id", "the customer has no plan").WithCode("customer_has_no_plan")
	}
	return s.engine.previewCycle(ctx, sub)
}
