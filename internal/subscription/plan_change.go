package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// This file changes a customer's plan. POST /v1/customers/{id}/plan moves them
// to a plan, or gives one to a customer with none. DELETE ends it, and so does
// archiving the customer (ADR-067).
//
// Each ends the active subscription with a final invoice, and a move then
// creates the new one. All of it is one transaction that holds the
// customer-rules lock (postgres.LockCustomerRulesTx), which every change to a
// customer's plan, status or billing currency takes.

// PlanChange is the answer to a plan change: the customer after it, and the
// final invoice, left out when there was nothing to bill.
type PlanChange struct {
	domain.Customer
	FinalInvoiceID string `json:"final_invoice_id,omitempty"`
}

// planEnd is the end of a customer's active subscription. pricePlanEnd fills
// it in before the transaction (ADR-139), and endPlanTx adds what it wrote.
type planEnd struct {
	customerID string
	at         time.Time
	sub        domain.Subscription // the active record pricePlanEnd read; zero when none
	writeBill  BillWriter

	// Set by endPlanTx.
	ended     domain.Subscription
	finalInv  domain.Invoice // empty when there was nothing to bill
	afterBill func()
}

// pricePlanEnd reads the customer's active subscription and prices its final
// bill at the time of the request, with no transaction open. It first bills a
// period that has ended (closeEndedPeriods).
//
// keep is the plan a move goes to, and "" for an end. A subscription already
// on it is not priced, because nothing will change.
func (s *Service) pricePlanEnd(ctx context.Context, tenantID, customerID, keep string) (*planEnd, error) {
	e := &planEnd{customerID: customerID, at: clock.Now(ctx)}
	sub, found, err := s.store.ActiveByCustomer(ctx, tenantID, customerID)
	if err != nil || !found {
		return e, err
	}
	if sub.PlanID == keep {
		e.sub = sub
		return e, nil
	}
	if sub, err = s.closeEndedPeriods(ctx, tenantID, sub.ID); err != nil {
		return nil, err
	}
	// Return ErrPeriodMoved, so the caller tries once more, when the
	// subscription was canceled meanwhile, or when it or its period started
	// after this request arrived. Its final invoice would end before it
	// starts.
	if sub.Status != domain.SubscriptionActive ||
		(sub.StartedAt != nil && sub.StartedAt.After(e.at)) ||
		(sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodStart.After(e.at)) {
		return nil, ErrPeriodMoved
	}
	if e.writeBill, err = s.biller.PriceCancelBill(ctx, sub, e.at); err != nil {
		return nil, err
	}
	e.sub = sub
	return e, nil
}

// checkPlanNotMovedTx returns ErrPeriodMoved unless the customer's active
// subscription is still the one pricePlanEnd read, or still none. tx must hold
// the customer-rules lock (postgres.LockCustomerRulesTx). Every plan change
// takes it, so one that committed since is seen here.
func (s *Service) checkPlanNotMovedTx(ctx context.Context, tx *sql.Tx, e *planEnd) error {
	active, _, err := s.store.ActiveByCustomerTx(ctx, tx, e.customerID)
	if err != nil {
		return err
	}
	if active.ID != e.sub.ID {
		return ErrPeriodMoved
	}
	return nil
}

// endPlanTx cancels the subscription on tx, and writes its final invoice, its
// audit row and the subscription.canceled event. Any error must roll it all
// back. ErrPeriodMoved means its period closed or the plan's prices changed
// since it was priced. It does nothing when the customer has no plan.
func (s *Service) endPlanTx(ctx context.Context, tx *sql.Tx, e *planEnd) error {
	if e.sub.ID == "" {
		return nil
	}
	var err error
	if e.ended, err = s.store.CancelTx(ctx, tx, e.sub.ID, SnapshotOf(e.sub), e.at); err != nil {
		return err
	}
	if e.finalInv, e.afterBill, err = e.writeBill(ctx, tx, e.ended); err != nil {
		return err
	}
	if err := s.auditCanceledTx(ctx, tx, e.ended); err != nil {
		return err
	}
	return s.store.EnqueueCanceledTx(ctx, tx, e.ended)
}

// collectPlanEnd counts the usage the final invoice left unpriced, then
// collects the invoice from credit. Call it after the transaction commits.
func (s *Service) collectPlanEnd(ctx context.Context, e *planEnd) {
	if e.ended.ID == "" {
		return
	}
	if e.afterBill != nil {
		e.afterBill()
	}
	s.collectFinalInvoice(ctx, e.ended, e.finalInv)
}

// finishPlanChange reads the customer, collects the final invoice, and returns
// both. Call it after the transaction commits. It reads first because
// collecting can take longer than the request.
func (s *Service) finishPlanChange(ctx context.Context, tenantID string, e *planEnd) (PlanChange, error) {
	cust, err := s.customers.Get(ctx, tenantID, e.customerID)
	s.collectPlanEnd(ctx, e)
	if err != nil {
		return PlanChange{}, fmt.Errorf("read the customer after the plan change: %w", err)
	}
	return PlanChange{Customer: cust, FinalInvoiceID: e.finalInv.ID}, nil
}

// logPlanChangeRetry records that a plan change is tried once more.
func logPlanChangeRetry(ctx context.Context, tenantID, customerID string) {
	slog.InfoContext(ctx, "plan change: the customer's plan, period or prices changed while its end was priced; trying once more",
		"customer_id", customerID, "tenant_id", tenantID)
}

// EndPlan ends the customer's plan now (DELETE /v1/customers/{id}/plan). The
// usage so far goes on a final invoice, which is collected from credit. A
// customer with no plan is left as they are.
//
// The bill is priced before the transaction (ADR-139), so the period, the
// prices or the plan can change in between. The transaction then writes
// nothing, and EndPlan tries once more. A second change returns
// ErrPeriodMoved. An ended period it billed on the way stays billed.
func (s *Service) EndPlan(ctx context.Context, tenantID, customerID string) (PlanChange, error) {
	change, err := s.endPlanOnce(ctx, tenantID, customerID)
	if errors.Is(err, ErrPeriodMoved) {
		logPlanChangeRetry(ctx, tenantID, customerID)
		change, err = s.endPlanOnce(ctx, tenantID, customerID)
	}
	return change, err
}

// endPlanOnce is one attempt of EndPlan. ErrPeriodMoved means what it priced
// changed before the transaction, which wrote nothing.
func (s *Service) endPlanOnce(ctx context.Context, tenantID, customerID string) (PlanChange, error) {
	e, err := s.pricePlanEnd(ctx, tenantID, customerID, "")
	if err != nil {
		return PlanChange{}, err
	}
	err = s.store.WithCustomerRulesLock(ctx, tenantID, customerID, func(tx *sql.Tx, _ domain.CustomerStatus) error {
		if err := s.checkPlanNotMovedTx(ctx, tx, e); err != nil {
			return err
		}
		if e.sub.ID == "" {
			// No plan: nothing changes, so there is no audit row to write.
			audit.MarkSkip(ctx)
			return nil
		}
		return s.endPlanTx(ctx, tx, e)
	})
	if err != nil {
		return PlanChange{}, err
	}
	return s.finishPlanChange(ctx, tenantID, e)
}

// MovePlan puts the customer on planID now (POST /v1/customers/{id}/plan). If
// they are on another plan, it ends that one in the same transaction, as
// EndPlan does, with the usage so far billed at the old plan's prices. The new
// one bills usage from the instant the old one ended. Its first period is
// shown from 00:00 today to the 1st.
//
// A customer already on planID is left as they are, even when the plan is
// archived. It refuses:
//
//   - an archived customer;
//   - a plan that is unknown or archived. CreateOnPlanTx checks again under
//     the lock, in case it was archived meanwhile;
//   - a plan in another currency than the customer's billing profile.
//
// It tries once more, as EndPlan does, when what it priced changed.
func (s *Service) MovePlan(ctx context.Context, tenantID, customerID, planID string) (PlanChange, error) {
	planID = strings.TrimSpace(planID)
	if planID == "" {
		return PlanChange{}, errs.Required("plan_id")
	}
	plan, err := s.plans.GetPlan(ctx, tenantID, planID)
	if errors.Is(err, errs.ErrNotFound) {
		return PlanChange{}, errs.Invalid("plan_id", fmt.Sprintf("plan %q not found", planID))
	}
	if err != nil {
		return PlanChange{}, fmt.Errorf("read plan %s: %w", planID, err)
	}
	if plan.Status == domain.PlanArchived {
		// Refuse an archived plan before pricing anything, unless the customer
		// is on it.
		cur, found, err := s.store.ActiveByCustomer(ctx, tenantID, customerID)
		if err != nil {
			return PlanChange{}, err
		}
		if !found || cur.PlanID != planID {
			return PlanChange{}, errs.InvalidState(fmt.Sprintf("plan %q is archived — unarchive it or pick an active plan", planID))
		}
	}
	loc, err := s.tenantLocation(ctx, tenantID)
	if err != nil {
		return PlanChange{}, err
	}
	change, err := s.movePlanOnce(ctx, tenantID, customerID, plan, loc)
	if errors.Is(err, ErrPeriodMoved) {
		logPlanChangeRetry(ctx, tenantID, customerID)
		change, err = s.movePlanOnce(ctx, tenantID, customerID, plan, loc)
	}
	return change, err
}

// movePlanOnce is one attempt of MovePlan. ErrPeriodMoved means what it priced
// changed before the transaction, which wrote nothing.
func (s *Service) movePlanOnce(ctx context.Context, tenantID, customerID string, plan domain.Plan, loc *time.Location) (PlanChange, error) {
	old, err := s.pricePlanEnd(ctx, tenantID, customerID, plan.ID)
	if err != nil {
		return PlanChange{}, err
	}
	err = s.store.WithCustomerRulesLock(ctx, tenantID, customerID, func(tx *sql.Tx, status domain.CustomerStatus) error {
		if status == domain.CustomerStatusArchived {
			return errs.InvalidState("customer is archived — unarchive them before you give them a plan")
		}
		if err := s.checkPlanNotMovedTx(ctx, tx, old); err != nil {
			return err
		}
		if old.sub.PlanID == plan.ID {
			// Already on the plan: nothing changes, so no audit row.
			audit.MarkSkip(ctx)
			return nil
		}
		if err := s.refuseOtherCurrency(ctx, tx, customerID, strings.ToUpper(strings.TrimSpace(plan.Currency))); err != nil {
			return err
		}
		if err := s.endPlanTx(ctx, tx, old); err != nil {
			return err
		}
		return s.startPlanTx(ctx, tx, tenantID, customerID, plan.ID, old.at, loc)
	})
	if err != nil {
		return PlanChange{}, err
	}
	return s.finishPlanChange(ctx, tenantID, old)
}

// startPlanTx creates the customer's subscription to planID from at, and its
// audit row.
func (s *Service) startPlanTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, planID string, at time.Time, loc *time.Location) error {
	periodStart, periodEnd := firstPeriodFromStart(at, loc)
	created, _, err := s.store.CreateOnPlanTx(ctx, tx, tenantID, domain.Subscription{
		CustomerID:                customerID,
		PlanID:                    planID,
		Status:                    domain.SubscriptionActive,
		StartedAt:                 &at,
		CurrentBillingPeriodStart: &periodStart,
		CurrentBillingPeriodEnd:   &periodEnd,
	})
	if err != nil {
		return err
	}
	return s.auditCreatedTx(ctx, tx, created)
}

// PrepareEndPlan prices the end of a customer's plan for their archive
// (ADR-067), with no transaction open. It returns two functions:
//
//   - end ends the plan as EndPlan does, on the archive's transaction, which
//     must hold the customer-rules lock (postgres.LockCustomerRulesTx). It
//     returns ErrPeriodMoved, with nothing written, when the plan changed
//     since it was priced;
//   - afterCommit collects the final invoice, once the archive has committed.
func (s *Service) PrepareEndPlan(ctx context.Context, tenantID, customerID string) (end func(tx *sql.Tx) error, afterCommit func(), err error) {
	e, err := s.pricePlanEnd(ctx, tenantID, customerID, "")
	if err != nil {
		return nil, nil, err
	}
	end = func(tx *sql.Tx) error {
		if err := s.checkPlanNotMovedTx(ctx, tx, e); err != nil {
			return err
		}
		return s.endPlanTx(ctx, tx, e)
	}
	return end, func() { s.collectPlanEnd(ctx, e) }, nil
}

// auditCreatedTx writes the audit row of a new subscription, on tx.
func (s *Service) auditCreatedTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription) error {
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionCreate,
		ResourceType:  "subscription",
		ResourceID:    sub.ID,
		ResourceLabel: sub.DisplayName,
		Metadata:      map[string]any{"customer_id": sub.CustomerID, "plan_id": sub.PlanID},
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}

// auditCanceledTx writes the audit row of a canceled subscription, on tx.
func (s *Service) auditCanceledTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription) error {
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionCancel,
		ResourceType:  "subscription",
		ResourceID:    sub.ID,
		ResourceLabel: sub.DisplayName,
		Metadata: map[string]any{
			"customer_id": sub.CustomerID,
			"plan_id":     sub.PlanID,
			"canceled_by": cancelActorLabel(ctx),
		},
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}
