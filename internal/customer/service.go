// Package customer keeps the customers that a tenant bills and their billing
// profiles, and serves the cost page that a customer opens with a link.
package customer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/tax"
)

var phonePattern = regexp.MustCompile(`^[\+\d\s\-\(\)]{7,20}$`)

// countryPattern is a two-letter country code. Stripe needs one, so a code
// such as "USA" is refused here instead of failing later, when an invoice is
// made.
var countryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

// currencyPattern is a three-letter currency code in capitals.
var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// StripeSyncer copies a customer to their Stripe customer. Hardcount holds the
// record, and Stripe a copy. The name is not copied; it is set only when the
// Stripe customer is created.
type StripeSyncer interface {
	// SyncCustomer copies the email and nothing else. An empty one is not
	// sent.
	SyncCustomer(ctx context.Context, stripeCustomerID, customerEmail string) error
	// SyncBillingProfile copies the email and the billing profile. It deletes
	// every tax ID at Stripe that the profile does not have, so bp must have
	// just been read or saved.
	SyncBillingProfile(ctx context.Context, stripeCustomerID, customerEmail string, bp domain.CustomerBillingProfile) error
}

// SubscriptionCurrency is the currency of the plan that the customer is on.
type SubscriptionCurrency struct {
	PlanName string // the refusal names the plan by it
	Currency string
}

// SubscriptionChecker reads the currency of a customer's plan, for
// checkProfileCurrency. internal/api implements it. It must read on tx, which
// holds the customer-rules lock (Store.WithCustomerRulesLock). A change of
// plan takes the same lock, so the answer is current.
type SubscriptionChecker interface {
	// PlanCurrency returns the zero value for a customer without a plan
	// (ADR-100).
	PlanCurrency(ctx context.Context, tx *sql.Tx, customerID string) (SubscriptionCurrency, error)
}

// ErrPlanChanged means that the plan changed after PlanEnder computed its last
// invoice. Nothing was written, and the archive tries again.
var ErrPlanChanged = errors.New("customer: the plan changed while its end was priced")

// PlanEnder ends a customer's plan when they are archived (ADR-067).
// internal/api implements it with *subscription.Service.
type PlanEnder interface {
	// PrepareEndPlan computes the last invoice before the transaction
	// (ADR-139). end then runs in the archive's transaction, under the
	// customer-rules lock. It ends the plan and saves the invoice, or does
	// nothing without a plan. If the plan has changed since, it writes nothing
	// and returns ErrPlanChanged. afterCommit runs after the commit and pays
	// the invoice from credit.
	PrepareEndPlan(ctx context.Context, tenantID, customerID string) (end func(tx *sql.Tx) error, afterCommit func(), err error)
}

// PlanStarter puts a new customer on a plan. *subscription.Service implements
// it.
type PlanStarter interface {
	// NewCustomerPlan reads what it needs before the transaction. start then
	// runs in the transaction that creates the customer. It puts them on
	// planID, or on the mode's default plan if planID is empty, and returns
	// the plan's ID. That is "" when there is no default.
	NewCustomerPlan(ctx context.Context, tenantID string) (start func(tx *sql.Tx, customerID, planID string) (string, error), err error)
}

// AuditTxLogger writes an audit row in the caller's transaction, so the change
// and its row are saved together (ADR-090).
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

type Service struct {
	store        Store
	stripeSyncer StripeSyncer
	subChecker   SubscriptionChecker
	planStarter  PlanStarter
	planEnder    PlanEnder
	auditLogger  AuditTxLogger
}

func NewService(store Store) *Service {
	return &Service{store: store}
}

// SetAuditLogger sets what writes the audit row of a new customer. Without
// one, as in unit tests, no row is written; the server does not start that way
// (wired.Must). The handler's audit logger writes the rows of the other
// changes.
func (s *Service) SetAuditLogger(a AuditTxLogger) { s.auditLogger = a }

// SetStripeSyncer sets what copies customers to Stripe.
func (s *Service) SetStripeSyncer(syncer StripeSyncer) {
	s.stripeSyncer = syncer
}

// SetSubscriptionChecker sets what reads the currency of a customer's plan.
// Without one, a billing profile with a currency is refused.
func (s *Service) SetSubscriptionChecker(c SubscriptionChecker) {
	s.subChecker = c
}

// SetPlanStarter sets what puts a new customer on a plan. Create needs it.
func (s *Service) SetPlanStarter(p PlanStarter) {
	s.planStarter = p
}

// SetPlanEnder sets what ends a customer's plan. Without one, an archive is
// refused, because an archived customer would still be billed.
func (s *Service) SetPlanEnder(p PlanEnder) {
	s.planEnder = p
}

type CreateInput struct {
	ExternalID  string `json:"external_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email,omitempty"`
	// AdditionalEmails get a copy of the emails about invoices and credit
	// notes, at most 10 addresses (ADR-082).
	AdditionalEmails []string `json:"additional_emails,omitempty"`
	// StopWhenCreditRunsOut is true when left out. An operator turns it off
	// for a customer who pays by invoice.
	StopWhenCreditRunsOut *bool `json:"stop_when_credit_runs_out,omitempty"`
	// PlanID is the plan to start on. Left out, it is the mode's default plan,
	// if there is one.
	PlanID string `json:"plan_id,omitempty"`
}

func (s *Service) Create(ctx context.Context, tenantID string, input CreateInput) (domain.Customer, error) {
	input.ExternalID = strings.TrimSpace(input.ExternalID)
	input.DisplayName = strings.TrimSpace(input.DisplayName)
	input.Email = strings.TrimSpace(input.Email)

	if input.ExternalID == "" {
		return domain.Customer{}, errs.Required("external_id")
	}
	if err := domain.MaxLen("external_id", input.ExternalID, 255); err != nil {
		return domain.Customer{}, err
	}
	if input.DisplayName == "" {
		return domain.Customer{}, errs.Required("display_name")
	}
	if err := domain.MaxLen("display_name", input.DisplayName, 255); err != nil {
		return domain.Customer{}, err
	}
	if input.Email != "" {
		addr, err := domain.ValidateEmail("email", input.Email)
		if err != nil {
			return domain.Customer{}, err
		}
		input.Email = addr
	}
	cc, err := normalizeAdditionalEmails(input.AdditionalEmails, input.Email)
	if err != nil {
		return domain.Customer{}, err
	}

	input.PlanID = strings.TrimSpace(input.PlanID)
	startPlan, err := s.planStarter.NewCustomerPlan(ctx, tenantID)
	if err != nil {
		return domain.Customer{}, err
	}

	// Save the customer, the audit row and the plan together. If the plan is
	// refused, no customer is created.
	emitAudit := s.createEmission(ctx)
	var planID string
	created, err := s.store.CreateAudited(ctx, tenantID, domain.Customer{
		ExternalID:       input.ExternalID,
		DisplayName:      input.DisplayName,
		Email:            input.Email,
		AdditionalEmails: cc,

		StopWhenCreditRunsOut: input.StopWhenCreditRunsOut == nil || *input.StopWhenCreditRunsOut,
	}, func(tx *sql.Tx, out domain.Customer) error {
		if emitAudit != nil {
			if err := emitAudit(tx, out); err != nil {
				return fmt.Errorf("audit emission: %w", err)
			}
		}
		started, err := startPlan(tx, out.ID, input.PlanID)
		planID = started
		return err
	})
	if err != nil {
		return domain.Customer{}, err
	}
	if planID != "" {
		created.PlanID = &planID
	}
	return created, nil
}

// createEmission returns the function that writes the audit row of a new
// customer. The dashboard filters and links by its action and resource names,
// so they must not change.
//
// It records only whether there is an email. An audit row cannot be deleted,
// so an address in it would stay when the customer's data is erased.
// TestAudit_NoCustomerPIIInMetadata checks that.
func (s *Service) createEmission(ctx context.Context) func(tx *sql.Tx, out domain.Customer) error {
	if s.auditLogger == nil {
		return nil
	}
	return func(tx *sql.Tx, out domain.Customer) error {
		return s.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionCreate,
			ResourceType:  "customer",
			ResourceID:    out.ID,
			ResourceLabel: out.DisplayName,
			Metadata: map[string]any{
				"external_id": out.ExternalID,
				"email_set":   out.Email != "",
			},
		})
	}
}

func (s *Service) Get(ctx context.Context, tenantID, id string) (domain.Customer, error) {
	return s.store.Get(ctx, tenantID, id)
}

// RotateCostDashboardToken gives the customer a new token for their cost page
// and returns it. The old one stops working at once. Only its hash is stored,
// so this is the only time the token can be read.
func (s *Service) RotateCostDashboardToken(ctx context.Context, tenantID, customerID string) (string, error) {
	if _, err := s.store.Get(ctx, tenantID, customerID); err != nil {
		return "", err
	}
	token := NewCostDashboardToken()
	if err := s.store.SetCostDashboardToken(ctx, tenantID, customerID, token); err != nil {
		return "", err
	}
	return token, nil
}

// GetByCostDashboardToken returns the customer whose cost page the token
// opens.
func (s *Service) GetByCostDashboardToken(ctx context.Context, token string) (domain.Customer, error) {
	return s.store.GetByCostDashboardToken(ctx, token)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]domain.Customer, int, error) {
	return s.store.List(ctx, filter)
}

type UpdateInput struct {
	DisplayName string `json:"display_name"`
	Email       string `json:"email,omitempty"`
	Status      string `json:"status,omitempty"`
	// AdditionalEmails replaces the list. Nil leaves it as it is, and an empty
	// list clears it.
	AdditionalEmails *[]string `json:"additional_emails,omitempty"`
	// StopWhenCreditRunsOut stays as it is when nil.
	StopWhenCreditRunsOut *bool `json:"stop_when_credit_runs_out,omitempty"`
}

// Update changes the fields that input sets. It reads, checks and writes the
// customer under the customer-rules lock (Store.WithCustomerRulesLock), so two
// updates at once do not undo each other. Stripe gets its copy after the
// commit.
//
// Archiving a customer also ends their plan, in the same transaction
// (ADR-067). If the plan changed while its last invoice was computed, nothing
// was written and the update runs once more. If that happens again, the answer
// is 409 concurrent_change.
func (s *Service) Update(ctx context.Context, tenantID, id string, input UpdateInput) (domain.Customer, error) {
	// Check what needs only the input before taking the lock.
	name := strings.TrimSpace(input.DisplayName)
	var email string
	if e := strings.TrimSpace(input.Email); e != "" {
		addr, err := domain.ValidateEmail("email", e)
		if err != nil {
			return domain.Customer{}, err
		}
		email = addr
	}
	status := domain.CustomerStatus(input.Status)
	// Without this check, the database would refuse the value and the answer
	// would be a 500.
	if status != "" && status != domain.CustomerStatusActive && status != domain.CustomerStatusArchived {
		return domain.Customer{}, errs.Invalid("status", "must be active or archived")
	}

	var updated domain.Customer
	var emailChanged bool
	var err error
	for attempt := 1; attempt <= 2; attempt++ {
		updated, emailChanged, err = s.updateOnce(ctx, tenantID, id, input, name, email, status)
		if !errors.Is(err, ErrPlanChanged) {
			break
		}
	}
	if errors.Is(err, ErrPlanChanged) {
		return domain.Customer{}, errs.InvalidState("the customer's plan changed while they were archived; send the request again").WithCode("concurrent_change")
	}
	if err != nil {
		return domain.Customer{}, err
	}
	// Stripe needs to know only about a new email. The billing profile is
	// copied when it is saved. The change has committed, so an error is only
	// logged, and the next new email is copied again.
	if s.stripeSyncer != nil && updated.StripeCustomerID != "" && emailChanged {
		if syncErr := s.stripeSyncer.SyncCustomer(ctx, updated.StripeCustomerID, updated.Email); syncErr != nil {
			slog.WarnContext(ctx, "failed to sync customer update to Stripe",
				"tenant_id", tenantID, "customer_id", id,
				"stripe_customer_id", updated.StripeCustomerID, "error", syncErr)
		}
	}
	return updated, nil
}

// updateOnce is one try of Update.
func (s *Service) updateOnce(ctx context.Context, tenantID, id string, input UpdateInput, name, email string, status domain.CustomerStatus) (updated domain.Customer, emailChanged bool, err error) {
	endPlan, afterCommit := func(*sql.Tx) error { return nil }, func() {}
	if status == domain.CustomerStatusArchived {
		if s.planEnder == nil {
			// Refuse. The archived customer would still be billed.
			return domain.Customer{}, false, errors.New("plan ender not wired: an archive cannot end the plan")
		}
		if endPlan, afterCommit, err = s.planEnder.PrepareEndPlan(ctx, tenantID, id); err != nil {
			return domain.Customer{}, false, err
		}
	}
	err = s.store.WithCustomerRulesLock(ctx, tenantID, id, func(tx *sql.Tx, locked domain.Customer) error {
		next := locked
		// Check only a new name. An older version may have stored a longer
		// one, and the dashboard sends the name with every save.
		if name != "" && name != locked.DisplayName {
			if err := domain.MaxLen("display_name", name, 255); err != nil {
				return err
			}
			next.DisplayName = name
		}
		if email != "" {
			next.Email = email
		}
		if status != "" {
			// Archiving ends the plan and bills the usage so far on a last
			// invoice. Unpaid invoices can still be paid. Restoring the
			// customer does not bring the plan back.
			//
			// A change of plan takes the same lock. One that came first is
			// ended here, and one that comes later sees the archived customer
			// (ADR-067).
			if status == domain.CustomerStatusArchived && locked.Status != domain.CustomerStatusArchived {
				if err := endPlan(tx); err != nil {
					return err
				}
			}
			next.Status = status
		}
		if input.StopWhenCreditRunsOut != nil {
			next.StopWhenCreditRunsOut = *input.StopWhenCreditRunsOut
		}
		if input.AdditionalEmails != nil {
			cc, err := normalizeAdditionalEmails(*input.AdditionalEmails, next.Email)
			if err != nil {
				return err
			}
			next.AdditionalEmails = cc
		} else if next.Email != locked.Email {
			// The new address may already be on the list of other addresses.
			// The customer would then get every email twice. Refuse it, and do
			// not change the operator's list silently.
			for _, cc := range next.AdditionalEmails {
				if strings.EqualFold(cc, next.Email) {
					return errs.Invalid("email",
						"this address is on the additional-emails list — remove it there first")
				}
			}
		}
		emailChanged = next.Email != locked.Email
		var err error
		updated, err = s.store.UpdateTx(ctx, tx, next)
		return err
	})
	if err != nil {
		return domain.Customer{}, false, err
	}
	afterCommit()
	return updated, emailChanged, nil
}

// deriveProfileStatus reports whether the profile has all that an invoice
// prints about the customer: legal name, address_line1, city and country.
//
// It does not ask for a postal code or a state, because many countries have
// none. Nor for a tax ID: where one is needed, UpsertBillingProfile refuses a
// profile without it.
func deriveProfileStatus(bp domain.CustomerBillingProfile) domain.BillingProfileStatus {
	for _, required := range []string{bp.LegalName, bp.AddressLine1, bp.City, bp.Country} {
		if strings.TrimSpace(required) == "" {
			return domain.BillingProfileIncomplete
		}
	}
	return domain.BillingProfileReady
}

func (s *Service) UpsertBillingProfile(ctx context.Context, tenantID string, bp domain.CustomerBillingProfile) (domain.CustomerBillingProfile, error) {
	if bp.CustomerID == "" {
		return domain.CustomerBillingProfile{}, errs.Required("customer_id")
	}
	// Check that the customer is the caller's. The foreign key does not,
	// because row-level security does not apply to it. Without this read, the
	// profile could be saved for another tenant's customer.
	if _, err := s.store.Get(ctx, tenantID, bp.CustomerID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return domain.CustomerBillingProfile{}, errs.NotFound("customer")
		}
		return domain.CustomerBillingProfile{}, fmt.Errorf("get customer: %w", err)
	}
	if phone := strings.TrimSpace(bp.Phone); phone != "" {
		if !phonePattern.MatchString(phone) {
			return domain.CustomerBillingProfile{}, errs.Invalid("phone", "must be 7-20 characters and contain only digits, spaces, +, -, (, )")
		}
	}
	// Store the country as two capital letters, and refuse anything else here.
	// Stripe would refuse it only when an invoice is made.
	bp.Country = strings.ToUpper(strings.TrimSpace(bp.Country))
	if bp.Country != "" && !countryPattern.MatchString(bp.Country) {
		return domain.CustomerBillingProfile{}, errs.Invalid("country", "must be an ISO-3166 alpha-2 country code (e.g. 'IN', 'US')")
	}
	// Store the currency in capitals. It replaces the plan's currency on every
	// invoice, so checkProfileCurrency below refuses one that differs from the
	// plan's (ADR-067).
	bp.Currency = strings.ToUpper(strings.TrimSpace(bp.Currency))
	if bp.Currency != "" {
		if !currencyPattern.MatchString(bp.Currency) {
			return domain.CustomerBillingProfile{}, errs.Invalid("currency", "must be an ISO-4217 alpha-3 currency code (e.g. 'USD', 'EUR')")
		}
		// Refuse a currency that Hardcount does not support, such as JPY.
		// Every invoice would be in it (ADR-100).
		if err := domain.ValidateCurrency(bp.Currency); err != nil {
			return domain.CustomerBillingProfile{}, err
		}
		// The check against the customer's plan comes below, under the lock.
	}
	// Store the tax ID and its type in one form, and check those of the types
	// that Hardcount knows. Any other type is accepted as it is.
	bp.TaxIDType = tax.NormalizeTaxIDType(bp.TaxIDType)
	bp.TaxID = tax.NormalizeTaxID(bp.TaxID)
	if err := tax.ValidateTaxID(bp.TaxIDType, bp.TaxID); err != nil {
		return domain.CustomerBillingProfile{}, errs.Invalid("tax_id", err.Error())
	}
	// Without a tax status, the customer is taxed normally. Check the value
	// here, because the database would answer a wrong one with a 500.
	if bp.TaxStatus == "" {
		bp.TaxStatus = tax.StatusStandard
	}
	switch bp.TaxStatus {
	case tax.StatusStandard, tax.StatusExempt, tax.StatusReverseCharge:
	default:
		return domain.CustomerBillingProfile{}, errs.Invalid("tax_status", "must be 'standard', 'exempt', or 'reverse_charge'")
	}
	bp.TaxExemptReason = strings.TrimSpace(bp.TaxExemptReason)
	// An invoice without tax must say why, and needs the data for it:
	//
	//   - exempt needs a reason.
	//   - reverse_charge needs the customer's tax ID, because only a
	//     registered business may pay the tax itself.
	switch bp.TaxStatus {
	case tax.StatusExempt:
		if bp.TaxExemptReason == "" {
			return domain.CustomerBillingProfile{}, errs.Invalid("tax_exempt_reason", "a reason is required when tax_status is 'exempt'")
		}
	case tax.StatusReverseCharge:
		if bp.TaxID == "" {
			return domain.CustomerBillingProfile{}, errs.Invalid("tax_id", "a buyer tax ID is required when tax_status is 'reverse_charge'")
		}
	}
	// Compute the status from the profile, and ignore what the caller sent.
	// Otherwise a caller could call an empty profile ready.
	bp.ProfileStatus = deriveProfileStatus(bp)

	// Check the currency and write under the customer-rules lock. A new
	// subscription takes the same lock, so neither can miss the other.
	var result domain.CustomerBillingProfile
	var cust domain.Customer
	err := s.store.WithCustomerRulesLock(ctx, tenantID, bp.CustomerID, func(tx *sql.Tx, locked domain.Customer) error {
		cust = locked
		if err := s.checkProfileCurrency(ctx, tx, bp); err != nil {
			return err
		}
		var err error
		result, err = s.store.UpsertBillingProfileTx(ctx, tx, tenantID, bp)
		return err
	})
	if err != nil {
		return domain.CustomerBillingProfile{}, err
	}

	// The profile has been saved, so only log an error. The next save copies
	// it again.
	if s.stripeSyncer != nil && cust.StripeCustomerID != "" {
		if syncErr := s.stripeSyncer.SyncBillingProfile(ctx, cust.StripeCustomerID, cust.Email, result); syncErr != nil {
			slog.WarnContext(ctx, "failed to sync billing profile to Stripe",
				"tenant_id", tenantID, "customer_id", bp.CustomerID,
				"stripe_customer_id", cust.StripeCustomerID, "error", syncErr)
		}
	}

	return result, nil
}

// checkProfileCurrency refuses a currency that differs from that of the
// customer's plan. The profile's currency replaces the plan's on every
// invoice, so $100 would become €100. An empty currency is fine. tx must hold
// the customer-rules lock.
func (s *Service) checkProfileCurrency(ctx context.Context, tx *sql.Tx, bp domain.CustomerBillingProfile) error {
	if bp.Currency == "" {
		return nil
	}
	if s.subChecker == nil {
		// Refuse what cannot be checked. It could change the currency of a
		// customer's prices.
		return fmt.Errorf("subscription checker not wired: cannot verify profile currency")
	}
	sub, err := s.subChecker.PlanCurrency(ctx, tx, bp.CustomerID)
	if err != nil {
		return fmt.Errorf("check subscriptions for currency guard: %w", err)
	}
	if sub.Currency != "" && !strings.EqualFold(sub.Currency, bp.Currency) {
		return errs.InvalidState(fmt.Sprintf(
			"billing profile currency %s conflicts with the customer's plan %q, which bills in %s — invoices would relabel plan prices in %s without conversion; end the customer's plan first, or keep the currency",
			bp.Currency, sub.PlanName, strings.ToUpper(sub.Currency), bp.Currency))
	}
	return nil
}

func (s *Service) GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error) {
	return s.store.GetBillingProfile(ctx, tenantID, customerID)
}

// normalizeAdditionalEmails applies the same rules as sending to other
// addresses does (domain.NormalizeAdditionalEmails).
func normalizeAdditionalEmails(list []string, primaryEmail string) ([]string, error) {
	return domain.NormalizeAdditionalEmails(list, primaryEmail)
}
