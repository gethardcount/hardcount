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

// planEnd is the end of a customer's active record, priced before its
// transaction (ADR-139).
type planEnd struct {
	customerID string
	at         time.Time
	sub        domain.Subscription // the active record prepareEnd read; zero when none
	bill       plannedCancel
	ended      domain.Subscription // set by endTx
	writes     cancelWrites
}

// prepareEnd reads the customer's active record and prices its final bill at
// the request's instant, with no transaction open. A record on plan keep is
// not priced: a move to the plan the customer has changes nothing. An ended
// period is billed first (closeEndedPeriods).
//
// A record that started after the instant is refused with ErrPeriodMoved: a
// move that committed first made it, with its period from 00:00, so priced
// at this instant it would bill again the usage its predecessor's final
// invoice billed.
func (s *Service) prepareEnd(ctx context.Context, tenantID, customerID, keep string) (*planEnd, error) {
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
	// Canceled meanwhile, started after the request's instant, or in a period
	// that starts after it: priced from such a row, the final invoice would
	// bill nothing for a period the record is already in. Read again.
	if sub.Status != domain.SubscriptionActive ||
		(sub.StartedAt != nil && sub.StartedAt.After(e.at)) ||
		(sub.CurrentBillingPeriodStart != nil && sub.CurrentBillingPeriodStart.After(e.at)) {
		return nil, ErrPeriodMoved
	}
	if e.bill, err = s.planCancel(ctx, tenantID, sub, e.at); err != nil {
		return nil, err
	}
	e.sub = sub
	return e, nil
}

// checkTx proves on tx, which holds the customer-rules lock, that the
// customer's active record is the one prepareEnd read, or still none. Every
// plan change takes that lock, so a change that committed after prepareEnd
// read is seen here, and checkTx answers ErrPeriodMoved.
func (e *planEnd) checkTx(ctx context.Context, s *Service, tx *sql.Tx) error {
	active, _, err := s.store.ActiveByCustomerTx(ctx, tx, e.customerID)
	if err != nil {
		return err
	}
	if active.ID != e.sub.ID {
		return ErrPeriodMoved
	}
	return nil
}

// endTx ends the record on tx: the cancel's compare-and-set, which answers
// ErrPeriodMoved when a period close came between, then its final invoice,
// its audit row and subscription.canceled. Nothing when the customer has no
// plan.
func (e *planEnd) endTx(ctx context.Context, s *Service, tx *sql.Tx) error {
	if e.sub.ID == "" {
		return nil
	}
	ended, err := s.store.CancelTx(ctx, tx, e.sub.ID, SnapshotOf(e.sub), e.at, func(tx *sql.Tx, c domain.Subscription) error {
		return e.writes.write(ctx, s, tx, e.bill, c)
	})
	if err != nil {
		return err
	}
	e.ended = ended
	return nil
}

// checkAndEndTx is checkTx, then endTx.
func (e *planEnd) checkAndEndTx(ctx context.Context, s *Service, tx *sql.Tx) error {
	if err := e.checkTx(ctx, s, tx); err != nil {
		return err
	}
	return e.endTx(ctx, s, tx)
}

// afterCommit collects the final invoice once the transaction committed.
func (e *planEnd) afterCommit(ctx context.Context, s *Service) {
	if e.ended.ID != "" {
		e.writes.afterCommit(ctx, s, e.ended)
	}
}

// changePlan runs one change of a customer's plan: prepareEnd, then fn on a
// transaction that holds the customer-rules lock, then the after-commit
// steps, and answers the customer as they are after it. When the record
// moved under it, fn wrote nothing, and it prices again once
// (cancelAttempts); a second move answers ErrPeriodMoved.
// An ended period that prepareEnd billed first stays billed.
func (s *Service) changePlan(ctx context.Context, tenantID, customerID, keep string, fn func(tx *sql.Tx, status domain.CustomerStatus, e *planEnd) error) (PlanChange, error) {
	if s.customers == nil {
		return PlanChange{}, errors.New("plan change: no customer reader wired")
	}
	var err error
	for attempt := 1; attempt <= cancelAttempts; attempt++ {
		var e *planEnd
		if e, err = s.prepareEnd(ctx, tenantID, customerID, keep); err == nil {
			err = s.store.WithCustomerRulesLock(ctx, tenantID, customerID, func(tx *sql.Tx, status domain.CustomerStatus) error {
				return fn(tx, status, e)
			})
		}
		if err == nil {
			// The customer is read before the collection, which can outlast
			// the request, so a change that committed answers what it did.
			cust, getErr := s.customers.Get(ctx, tenantID, customerID)
			e.afterCommit(ctx, s)
			if getErr != nil {
				return PlanChange{}, fmt.Errorf("read the customer after the plan change: %w", getErr)
			}
			return PlanChange{Customer: cust, FinalInvoiceID: e.writes.finalInv.ID}, nil
		}
		if !errors.Is(err, ErrPeriodMoved) {
			return PlanChange{}, err
		}
		slog.InfoContext(ctx, "plan change: the customer's plan changed while it was priced; nothing was written",
			"customer_id", customerID, "tenant_id", tenantID, "attempt", attempt)
	}
	return PlanChange{}, err
}

// EndPlan ends the customer's plan now (DELETE /v1/customers/{id}/plan). The
// usage so far is billed on a final invoice and collected from credit. A
// customer with no plan is left as they are.
func (s *Service) EndPlan(ctx context.Context, tenantID, customerID string) (PlanChange, error) {
	return s.changePlan(ctx, tenantID, customerID, "", func(tx *sql.Tx, _ domain.CustomerStatus, e *planEnd) error {
		if err := e.checkTx(ctx, s, tx); err != nil {
			return err
		}
		if e.sub.ID == "" {
			// No plan: nothing changes, so there is no audit row to write.
			audit.MarkSkip(ctx)
			return nil
		}
		return e.endTx(ctx, s, tx)
	})
}

// MovePlan puts the customer on planID now (POST /v1/customers/{id}/plan). A
// customer on another plan has it ended first, in the same transaction, as
// EndPlan ends it: the usage so far is billed at the old plan's prices. The
// new record's first period runs from 00:00 today to the 1st, as a create's
// does, and the old record's end keeps the morning's usage off it (the
// floors of billing.UsageWindows). A customer already on planID is left as
// they are, even when it is archived.
//
// Refused: an archived customer, an unknown or archived plan, and a plan
// whose currency is not the billing profile's. CreateOnPlanTx reads the plan
// again under the lock, so a plan archived meanwhile is refused too.
func (s *Service) MovePlan(ctx context.Context, tenantID, customerID, planID string) (PlanChange, error) {
	planID = strings.TrimSpace(planID)
	if planID == "" {
		return PlanChange{}, errs.Required("plan_id")
	}
	if s.plans == nil {
		return PlanChange{}, errors.New("plan move: no plan reader wired")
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
	return s.changePlan(ctx, tenantID, customerID, planID, func(tx *sql.Tx, status domain.CustomerStatus, e *planEnd) error {
		if status == domain.CustomerStatusArchived {
			return errs.InvalidState("customer is archived — unarchive them before you give them a plan")
		}
		if err := e.checkTx(ctx, s, tx); err != nil {
			return err
		}
		if e.sub.PlanID == planID {
			// Already on the plan: nothing changes, so no audit row.
			audit.MarkSkip(ctx)
			return nil
		}
		if err := s.refuseOtherCurrency(ctx, tx, customerID, strings.ToUpper(strings.TrimSpace(plan.Currency))); err != nil {
			return err
		}
		if err := e.endTx(ctx, s, tx); err != nil {
			return err
		}
		periodStart, periodEnd := firstPeriodFromStart(e.at, loc)
		created, _, err := s.store.CreateOnPlanTx(ctx, tx, tenantID, domain.Subscription{
			CustomerID:                customerID,
			PlanID:                    planID,
			Status:                    domain.SubscriptionActive,
			StartedAt:                 &e.at,
			CurrentBillingPeriodStart: &periodStart,
			CurrentBillingPeriodEnd:   &periodEnd,
			NextBillingAt:             &periodEnd,
		})
		if err != nil {
			return err
		}
		return s.auditCreatedTx(ctx, tx, created)
	})
}

// PrepareEndPlan prepares the end of a customer's plan for their archive
// (ADR-067, amended 2026-12-08), priced now with no transaction open. end
// runs on the archive's transaction, which holds the customer-rules lock:
// it ends the plan as EndPlan does, and answers ErrPeriodMoved, having
// written nothing, when the plan changed since. afterCommit collects the
// final invoice once the archive committed.
func (s *Service) PrepareEndPlan(ctx context.Context, tenantID, customerID string) (end func(tx *sql.Tx) error, afterCommit func(), err error) {
	e, err := s.prepareEnd(ctx, tenantID, customerID, "")
	if err != nil {
		return nil, nil, err
	}
	return func(tx *sql.Tx) error { return e.checkAndEndTx(ctx, s, tx) },
		func() { e.afterCommit(ctx, s) }, nil
}

// auditCreatedTx writes the audit row of a record a customer create or a
// move made, on their transaction.
func (s *Service) auditCreatedTx(ctx context.Context, tx *sql.Tx, sub domain.Subscription) error {
	if s.audit == nil {
		return nil
	}
	if err := s.audit.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionCreate,
		ResourceType:  "subscription",
		ResourceID:    sub.ID,
		ResourceLabel: sub.Code,
		Metadata:      map[string]any{"customer_id": sub.CustomerID, "plan_id": sub.PlanID},
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}
