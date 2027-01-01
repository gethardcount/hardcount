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

// A customer's plan changes on the customer. POST /v1/customers/{id}/plan
// moves them to a plan, or gives one to a customer with none; DELETE ends
// it; archiving the customer ends it too (ADR-067, amended 2026-12-08). Each
// ends the active record (CancelTx, with its final invoice), then a move
// creates the new one, in one transaction that holds the customer-rules lock.

// PlanChange is a plan change's answer: the customer as they are after it,
// and the final invoice it billed, left out when it billed none.
type PlanChange struct {
	domain.Customer
	FinalInvoiceID string `json:"final_invoice_id,omitempty"`
}

// planEnd is the end of a customer's active record. pricePlanEnd fills it
// before the transaction (ADR-139), and endPlanTx adds what it wrote.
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

// pricePlanEnd reads the customer's active record and prices its final bill at
// the request's instant, with no transaction open. A move passes the
// plan it goes to as keep, and a record already on it is not priced, because
// nothing will change. An end passes "". An ended period is billed first
// (closeEndedPeriods).
//
// A record that started after the instant is refused with ErrPeriodMoved: a
// move that committed first made it, so its final bill at this instant would
// end before it started.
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
	// Refuse a record that was canceled meanwhile, or that started, or whose
	// period started, after the request's instant. Its final invoice would end
	// before the period it bills. The caller tries once more.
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

// checkPlanNotMovedTx proves on tx, which holds the customer-rules lock, that
// the customer's active record is the one pricePlanEnd read, or still none.
// Every plan change takes that lock, so a change that committed after
// pricePlanEnd read is seen here, and the answer is ErrPeriodMoved.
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

// endPlanTx ends the record on tx: the cancel, then its final invoice, its
// audit row and subscription.canceled. ErrPeriodMoved means a period close came
// between, or the plan's prices changed. Any error rolls the whole end back. It
// does nothing when the customer has no plan.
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

// collectPlanEnd runs after the transaction that ended the plan committed: the
// bill's after-commit step, then the collection of the final invoice from
// credit. The collection takes the invoice's own hold and writes in its own
// transactions.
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
// both. It runs after the commit. It reads first because the collection can
// outlast the request.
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
// usage so far is billed on a final invoice and collected from credit. A
// customer with no plan is left as they are.
//
// The bill is priced before the transaction (ADR-139), so a period close, a
// price change or another plan change can come between. The transaction then
// writes nothing, and a second attempt prices the plan as it is now. A second
// change answers ErrPeriodMoved. An ended period that pricePlanEnd billed stays
// billed.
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

// MovePlan puts the customer on planID now (POST /v1/customers/{id}/plan). A
// customer on another plan has it ended first, in the same transaction, as
// EndPlan ends it: the usage so far is billed at the old plan's prices. The
// new record's first period runs from 00:00 today to the 1st, as a create's
// does, and it bills usage from its start, where the old record's ended
// (intervalOpen). A customer already on planID is left as they are, even
// when that plan is archived.
//
// Refused: an archived customer, an unknown or archived plan, and a plan
// whose currency is not the billing profile's. CreateOnPlanTx reads the plan
// again under the lock, so a plan archived meanwhile is refused too.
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
		// Refused before anything is priced, unless the customer is on it.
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

// startPlanTx creates the customer's new record on planID, from at, and its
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

// PrepareEndPlan prepares the end of a customer's plan for their archive
// (ADR-067, amended 2026-12-08), priced now with no transaction open. end
// runs on the archive's transaction, which holds the customer-rules lock:
// it ends the plan as EndPlan does, and answers ErrPeriodMoved, having
// written nothing, when the plan changed since. afterCommit collects the
// final invoice once the archive committed.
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

// auditCreatedTx writes the audit row of a record a customer create or a
// move made, on their transaction.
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

// auditCanceledTx writes the audit row of a record a plan's end canceled, on
// its transaction.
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
