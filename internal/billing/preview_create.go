package billing

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// CustomerLookup is the narrow surface PreviewService needs from
// customer.Store. Returns errs.ErrNotFound for cross-tenant IDs (RLS hides
// the row); the handler propagates that as 404 customer_not_found.
type CustomerLookup interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
}

// SubscriptionLister lists a customer's subscriptions and reads one by id,
// so CreatePreview can choose a subscription when the request names none.
// Its List is the same method as usage.SubscriptionLister's, so one
// subscription store serves both.
type SubscriptionLister interface {
	List(ctx context.Context, filter subscription.ListFilter) ([]domain.Subscription, int, error)
	Get(ctx context.Context, tenantID, id string) (domain.Subscription, error)
}

// PreviewService answers POST /v1/invoices/create_preview. See
// docs/dev/design/create-preview.md.
//
// It checks the customer exists, picks the subscription and the period,
// and asks the engine for the lines (previewCycle or previewWithWindow). It
// rates nothing itself. The engine prices with the rater that prices the
// invoice (rateUsageWindows, rate.go) and domain.ComputeAmountCents. A
// preview reads every meter's usage per price through usage.AggregateClaims;
// the invoice reads a meter priced by one catch-all price as a meter total
// (AggregateForBillingPeriodByAgg). So the two agree only while those reads
// agree.
type PreviewService struct {
	engine        *Engine
	customers     CustomerLookup
	subscriptions SubscriptionLister
}

// NewPreviewService wires the composition. All three collaborators are
// required.
func NewPreviewService(engine *Engine, customers CustomerLookup, subscriptions SubscriptionLister) *PreviewService {
	return &PreviewService{
		engine:        engine,
		customers:     customers,
		subscriptions: subscriptions,
	}
}

// CreatePreviewPeriod is the input window. Both From and To zero → default
// to the resolved subscription's current billing cycle. Partial bounds
// (one zero, one non-zero) are rejected with a 400 by resolveCreatePreviewPeriod.
type CreatePreviewPeriod struct {
	From time.Time
	To   time.Time
}

// CreatePreviewRequest is the input shape for POST /v1/invoices/create_preview.
//
//   - CustomerID: required. The customer to preview against. Cross-tenant
//     IDs surface as 404 via the RLS-safe customer lookup.
//   - SubscriptionID: optional. When omitted, the service picks the
//     customer's primary active subscription (most recent
//     cycle start wins). When passed, the service verifies the sub
//     belongs to the customer (defensive against the rare double-typo
//     case).
//   - Period: optional. Defaults to the resolved subscription's current
//     billing cycle. Both bounds must be supplied together if explicit;
//     partial windows are rejected.
type CreatePreviewRequest struct {
	CustomerID     string
	SubscriptionID string
	Period         CreatePreviewPeriod
}

// CreatePreview produces a dry-run invoice preview for the customer's
// next billing event. Composition order:
//  1. Customer existence (RLS makes cross-tenant IDs return ErrNotFound).
//  2. Subscription resolution (explicit ID, or pick primary active sub).
//  3. Period resolution (explicit window, or sub's current cycle).
//  4. Defer to the engine: previewCycle (mirrors the cycle close) for the
//     default window, previewWithWindow for an explicit one.
//
// Returns a PreviewResult, the one wire shape the subscription page and the
// cost dashboard both read.
func (s *PreviewService) CreatePreview(ctx context.Context, tenantID string, req CreatePreviewRequest) (PreviewResult, error) {
	customerID := strings.TrimSpace(req.CustomerID)
	if customerID == "" {
		return PreviewResult{}, errs.Required("customer_id")
	}

	if _, err := s.customers.Get(ctx, tenantID, customerID); err != nil {
		return PreviewResult{}, err
	}

	sub, err := s.resolveSubscription(ctx, tenantID, customerID, req.SubscriptionID)
	if err != nil {
		return PreviewResult{}, err
	}

	from, to, err := resolveCreatePreviewPeriod(req.Period, sub)
	if err != nil {
		return PreviewResult{}, err
	}

	// No explicit window: the caller asks what the next invoice will be,
	// so mirror the cycle close (proration included). An explicit window is
	// a flat estimate over that window.
	if req.Period.From.IsZero() && req.Period.To.IsZero() {
		return s.engine.previewCycle(ctx, sub)
	}
	return s.engine.previewWithWindow(ctx, sub, from, to)
}

// resolveSubscription returns the subscription the preview runs against:
//
//   - subscriptionID set: read it; ErrNotFound becomes a 404. A subscription
//     of another customer is a 422 validation_error, in case the caller
//     mistyped both ids into a pair that exists but does not match.
//   - subscriptionID empty: the customer's active subscription whose current
//     period started last (pickPrimarySubscription, the customer usage
//     view's choice too). With none, a 422 with code
//     customer_has_no_subscription, the code the customer usage endpoint
//     answers too, so the dashboard handles both with one branch.
func (s *PreviewService) resolveSubscription(ctx context.Context, tenantID, customerID, subscriptionID string) (domain.Subscription, error) {
	subscriptionID = strings.TrimSpace(subscriptionID)

	if subscriptionID != "" {
		sub, err := s.subscriptions.Get(ctx, tenantID, subscriptionID)
		if err != nil {
			return domain.Subscription{}, err
		}
		if sub.CustomerID != customerID {
			return domain.Subscription{}, errs.Invalid(
				"subscription_id",
				"subscription does not belong to the requested customer",
			)
		}
		return sub, nil
	}

	subs, _, err := s.subscriptions.List(ctx, subscription.ListFilter{
		TenantID:   tenantID,
		CustomerID: customerID,
	})
	if err != nil {
		return domain.Subscription{}, fmt.Errorf("list subscriptions: %w", err)
	}

	primary, ok := pickPrimarySubscription(subs)
	if !ok {
		return domain.Subscription{}, errs.Invalid(
			"customer_id",
			"customer has no active subscription; pass subscription_id explicitly to preview a non-active sub",
		).WithCode("customer_has_no_subscription")
	}
	return primary, nil
}

// pickPrimarySubscription mirrors customer-usage's "primary active
// subscription" heuristic: filter to active, pick the most
// recent current_period_start. A canceled sub is excluded: it has no
// projected bill to preview.
func pickPrimarySubscription(subs []domain.Subscription) (domain.Subscription, bool) {
	var primary *domain.Subscription
	for i := range subs {
		sub := &subs[i]
		if sub.Status != domain.SubscriptionActive {
			continue
		}
		if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
			continue
		}
		if primary == nil || sub.CurrentBillingPeriodStart.After(*primary.CurrentBillingPeriodStart) {
			primary = sub
		}
	}
	if primary == nil {
		return domain.Subscription{}, false
	}
	return *primary, true
}

// resolveCreatePreviewPeriod decides the [from, to) window to preview.
// Default is the resolved subscription's current cycle. Explicit
// from/to must both be set and form a strictly increasing window.
//
// Partial windows (one zero, one non-zero) are rejected — a half-set
// period is almost always a caller bug, not an intent. Same shape as
// customer-usage.resolvePeriod minus the 1-year cap (a preview is always
// within a single cycle, so no cap makes sense).
func resolveCreatePreviewPeriod(period CreatePreviewPeriod, sub domain.Subscription) (time.Time, time.Time, error) {
	hasFrom := !period.From.IsZero()
	hasTo := !period.To.IsZero()

	if hasFrom != hasTo {
		return time.Time{}, time.Time{}, errs.Invalid("period", "both from and to must be supplied together")
	}

	if hasFrom && hasTo {
		if !period.From.Before(period.To) {
			return time.Time{}, time.Time{}, errs.Invalid("period", "from must be strictly before to")
		}
		return period.From, period.To, nil
	}

	// Refuse with subscription_has_no_cycle when the subscription has no
	// current period. Only one canceled before it ever started (a draft in
	// earlier releases, or canceled by migration 00235) has none.
	if sub.CurrentBillingPeriodStart == nil || sub.CurrentBillingPeriodEnd == nil {
		return time.Time{}, time.Time{}, errs.Invalid(
			"period",
			"subscription has no current billing cycle; pass period.from and period.to explicitly",
		).WithCode("subscription_has_no_cycle")
	}
	return *sub.CurrentBillingPeriodStart, *sub.CurrentBillingPeriodEnd, nil
}
