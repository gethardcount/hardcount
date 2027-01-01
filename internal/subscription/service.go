// Package subscription puts customers on plans. It stores each subscription,
// its current billing period, and the time its plan bills usage.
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

// SettingsReader reads the account's settings, for the timezone its periods
// start and end in. Implemented by *tenant.SettingsStore.
type SettingsReader interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// CustomerReader reads the customer that a plan change answers with.
// *customer.PostgresStore implements it.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
}

// BillWriter writes a final invoice that was priced before the caller's
// transaction opened (ADR-139). locked is the row that transaction's cancel
// returned. It returns:
//
//   - inv, empty when there is nothing to bill;
//   - afterCommit, which counts the usage the invoice left unpriced. Call it
//     after the commit, so a cancel that rolls back and runs again does not
//     count that usage twice. It is nil only with an error;
//   - ErrPeriodMoved when something the price depends on changed since.
//     Nothing was written: roll back and price again. Any other error must
//     roll back too.
type BillWriter func(ctx context.Context, tx *sql.Tx, locked domain.Subscription) (inv domain.Invoice, afterCommit func(), err error)

// Biller bills the final invoice of a plan that ends. *billing.Engine
// implements it.
type Biller interface {
	// PriceCancelBill prices the final invoice of sub, canceled at `at`. It
	// reads usage and prices with no transaction open, so no lock waits for
	// those reads. The BillWriter it returns writes the invoice.
	//
	// It returns InvalidState (code unbilled_period) when `at` is not before
	// the end of the period. That period ended and was not billed, and no run
	// bills a canceled subscription.
	PriceCancelBill(ctx context.Context, sub domain.Subscription, at time.Time) (BillWriter, error)
	// CollectFinalInvoice pays the final invoice from credit, and emails it to
	// the customer if anything is left. Call it after the commit, never in the
	// transaction. It keeps running when ctx is canceled.
	CollectFinalInvoice(ctx context.Context, sub domain.Subscription, inv domain.Invoice)
}

// DueBiller bills the ended periods of one subscription now, as the billing
// run does, and saves a failure as it does. It does not wait for
// INVOICE_GRACE_PERIOD, because an operator is acting now (ADR-120).
// *billing.Engine implements it.
//
// It is not part of Biller, so that a test's Biller need not have it.
type DueBiller interface {
	BillDueNow(ctx context.Context, tenantID, subscriptionID string) (invoicesGenerated int, err error)
}

type Service struct {
	store Store
	// clock is the server's clock, the one billing uses. The API and the
	// billing run put one time on ctx for each action, and every read of the
	// clock in that action returns it. Otherwise one action's times could
	// differ.
	clock     clock.Clock
	settings  SettingsReader
	customers CustomerReader
	profiles  ProfileCurrencyReader
	plans     PlanReader
	biller    Biller
	dueBiller DueBiller
	// auditLogger writes the audit rows of a plan's start, move and end.
	auditLogger AuditTxLogger
}

// AuditTxLogger writes an audit row in the transaction of the change it
// records, so both commit or neither does (ADR-090). *audit.Logger implements
// it.
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// SetAuditLogger sets what writes the audit rows.
func (s *Service) SetAuditLogger(l AuditTxLogger) {
	s.auditLogger = l
}

func NewService(store Store, clk clock.Clock) *Service {
	if clk == nil {
		clk = clock.Real()
	}
	return &Service{store: store, clock: clk}
}

// SetSettingsReader sets where the account's time zone is read from. The
// server sets this and every reader below before it serves; a method that
// needs a missing one panics.
func (s *Service) SetSettingsReader(r SettingsReader) {
	s.settings = r
}

// SetCustomerReader sets where a plan change reads the customer it answers
// with.
func (s *Service) SetCustomerReader(r CustomerReader) {
	s.customers = r
}

// ProfileCurrencyReader reads a customer's billing profile. Invoices are in
// its currency when it has one, and nothing is converted, so a new plan must
// be in that currency too (ADR-100).
type ProfileCurrencyReader interface {
	GetBillingProfileTx(ctx context.Context, tx *sql.Tx, customerID string) (domain.CustomerBillingProfile, error)
}

func (s *Service) SetProfileReader(r ProfileCurrencyReader) {
	s.profiles = r
}

// SetPlanReader sets where a move reads its plan.
func (s *Service) SetPlanReader(r PlanReader) {
	s.plans = r
}

// SetBiller sets what bills the final invoice.
func (s *Service) SetBiller(b Biller) {
	s.biller = b
}

// SetDueBiller sets what bills an ended period before a plan ends.
func (s *Service) SetDueBiller(b DueBiller) {
	s.dueBiller = b
}

// tenantLocation returns the tenant's billing time zone (ADR-077). A failed
// read is an error, never UTC.
func (s *Service) tenantLocation(ctx context.Context, tenantID string) (*time.Location, error) {
	ts, err := s.settings.Get(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read tenant timezone: %w", err)
	}
	return ts.Location()
}

// firstPeriodFromStart returns the first period of a subscription created at
// `at`: from 00:00 that day to the 1st of the next month, in loc, the
// account's time zone (ADR-077). Usage is billed only from `at` on
// (intervalOpen).
func firstPeriodFromStart(at time.Time, loc *time.Location) (time.Time, time.Time) {
	ps := domain.BeginningOfDayIn(at, loc)
	return ps, domain.NextBillingPeriodEnd(ps, loc)
}

// refuseOtherCurrency refuses a plan in currency target when the customer's
// billing profile is in another one. It reads the profile on tx, the move's
// transaction.
func (s *Service) refuseOtherCurrency(ctx context.Context, tx *sql.Tx, customerID, target string) error {
	if target == "" {
		return nil
	}
	bp, err := s.profiles.GetBillingProfileTx(ctx, tx, customerID)
	switch {
	case errors.Is(err, errs.ErrNotFound):
		// No billing profile: no profile currency to agree with.
		return nil
	case err != nil:
		return fmt.Errorf("currency pin: billing profile: %w", err)
	}
	if pc := strings.ToUpper(strings.TrimSpace(bp.Currency)); pc != "" && pc != target {
		return errs.InvalidState(fmt.Sprintf(
			"the customer's billing profile is set to %s but this plan bills in %s — invoices would relabel amounts without conversion; change the profile currency or pick a %s plan",
			pc, target, pc))
	}
	return nil
}

// NewCustomerPlan prepares the plan of a new customer (POST /v1/customers). It
// reads the time and the time zone before the transaction opens, and returns
// start, which the caller runs in it.
//
// start puts the customer on planID, or on the default plan when planID is
// empty. It returns the plan's ID, or "" when there is no default plan either.
func (s *Service) NewCustomerPlan(ctx context.Context, tenantID string) (start func(tx *sql.Tx, customerID, planID string) (string, error), err error) {
	now := s.clock.Now(ctx)
	loc, err := s.tenantLocation(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	periodStart, periodEnd := firstPeriodFromStart(now, loc)
	return func(tx *sql.Tx, customerID, planID string) (string, error) {
		sub, found, err := s.store.CreateOnPlanTx(ctx, tx, tenantID, domain.Subscription{
			CustomerID:                customerID,
			PlanID:                    planID,
			Status:                    domain.SubscriptionActive,
			StartedAt:                 &now,
			CurrentBillingPeriodStart: &periodStart,
			CurrentBillingPeriodEnd:   &periodEnd,
		})
		if err != nil || !found {
			return "", err
		}
		if err := s.auditCreatedTx(ctx, tx, sub); err != nil {
			return "", err
		}
		return sub.PlanID, nil
	}, nil
}

func (s *Service) Get(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return s.store.Get(ctx, tenantID, id)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.Subscription, int, error) {
	return s.store.List(ctx, filter)
}

// collectFinalInvoice pays the final invoice of a plan that ended from the
// customer's credit. No card is charged: what the credit does not cover is
// taken from their next credit purchase (ADR-088). inv is empty when nothing
// was billed.
//
// If this fails, the billing job collects the invoice later, because it was
// queued when it was created.
func (s *Service) collectFinalInvoice(ctx context.Context, sub domain.Subscription, inv domain.Invoice) {
	if inv.ID == "" {
		return
	}
	s.biller.CollectFinalInvoice(ctx, sub, inv)
}

// cancelActorLabel returns who canceled, for the audit row and the
// subscription.canceled event:
//
//   - "operator" for a dashboard session or an API key;
//   - "customer" for the customer;
//   - "system" when ctx names nobody.
func cancelActorLabel(ctx context.Context) string {
	switch actorType, _ := audit.ResolveActor(ctx); actorType {
	case "user", "api_key":
		return "operator"
	case "customer":
		return "customer"
	}
	return "system"
}

// closeEndedPeriods bills the periods of a subscription that have ended but
// are not billed yet, and returns the row as it is after that. Call it before
// a cancel, whose final invoice can only bill the current period and refuses
// otherwise (unbilled_period).
//
// Such a period is common: the billing run closes it only after
// INVOICE_GRACE_PERIOD, at its next hourly run. This does not wait, because an
// operator is acting now (ADR-120).
//
// A failure is logged here and not returned. The engine has saved it on the
// subscription, and the caller sees that the returned row is still due.
func (s *Service) closeEndedPeriods(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	sub, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return domain.Subscription{}, err
	}
	now := s.clock.Now(ctx)
	if sub.Status != domain.SubscriptionActive || !domain.BillingDueAt(sub, now) {
		return sub, nil
	}
	// Bill the ended periods, log a failure, and read the row again.
	if _, billErr := s.dueBiller.BillDueNow(ctx, tenantID, id); billErr != nil {
		slog.WarnContext(ctx, "billing the ended period before a subscription write failed",
			"subscription_id", id, "tenant_id", tenantID, "error", billErr)
	}
	return s.store.Get(ctx, tenantID, id)
}

// errAlreadyTerminated is CancelTx's error for a subscription already
// canceled.
func errAlreadyTerminated(status domain.SubscriptionStatus) error {
	return errs.InvalidState(fmt.Sprintf("cannot cancel %s subscription (already terminated)", status))
}
