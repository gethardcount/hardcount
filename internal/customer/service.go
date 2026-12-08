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

// countryPattern matches an uppercase ISO-3166-1 alpha-2 code. Stripe (Tax and
// payments) expects alpha-2 for every address; validating the format here turns
// a bad code ("USA") into a clean 400 instead of an opaque Stripe-side
// rejection at invoice-compute time. Mirrors the tenant company_country check.
var countryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

// currencyPattern: ISO-4217 alpha-3, canonical UPPERCASE (ADR-067 currency guard).
var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// StripeSyncer copies a customer to its linked Stripe customer. Hardcount is
// the record and Stripe holds a copy, so each call pushes only what the
// caller holds and has just read. The display name is not synced: the
// Stripe customer's name is set from it only at create.
type StripeSyncer interface {
	// SyncCustomer pushes the customer's email and leaves every other field
	// at Stripe as it is. An empty email is not sent.
	SyncCustomer(ctx context.Context, stripeCustomerID, customerEmail string) error
	// SyncBillingProfile pushes the email and the whole profile. It sets
	// tax_exempt and deletes every tax ID at Stripe that is not the
	// profile's, so bp must be a profile just read or saved.
	SyncBillingProfile(ctx context.Context, stripeCustomerID, customerEmail string, bp domain.CustomerBillingProfile) error
}

// TaxFlusher fans out a tax-retry across every draft invoice for one
// customer that's stuck on `customer_data_invalid`. Fired from
// UpsertBillingProfile after a successful save — the only operator
// action that can resolve customer_data_invalid is editing the
// billing profile, so the moment the save lands we replay the tax
// calc against the (now possibly-correct) fields. Operator never has
// to click Retry per-invoice.
//
// Narrow shape (single method, no return values used by the caller)
// keeps the customer→invoice dep one-way: customer doesn't need to
// know what tax retry means, only that it exists. Implemented by
// *invoice.Service.
//
// Mirrors the ADR-019 Stripe-reconnect flush at per-customer scope.
type TaxFlusher interface {
	RetryCustomerDataErrors(ctx context.Context, tenantID, customerID string) (int, []error)
}

// SubscriptionCurrency is the currency of the plan the customer's active
// subscription bills on: what the billing-profile currency guard compares
// against.
type SubscriptionCurrency struct {
	// Code is the subscription's code, which the refusal names.
	Code     string
	Currency string
}

// SubscriptionChecker reads a customer's subscription for the currency
// guard. Narrow interface wired via SetSubscriptionChecker
// (precedent: SetStripeSyncer) so the customer package keeps the
// zero-peer-import rule; implemented by an adapter over the subscription
// store in api/adapters.go.
//
// The service calls it under the customer-rules lock, on the transaction that
// holds it (Store.WithCustomerRulesLock). A plan set or move holds the same
// lock, so the answer sees any that committed first.
type SubscriptionChecker interface {
	// PlanCurrency returns the plan currency of the customer's active
	// subscription; the zero value when there is none (ADR-100).
	PlanCurrency(ctx context.Context, tx *sql.Tx, customerID string) (SubscriptionCurrency, error)
}

// ErrPlanChanged says the customer's plan changed after PlanEnder priced its
// end. Nothing was written, and the archive prices it again.
var ErrPlanChanged = errors.New("customer: the plan changed while its end was priced")

// PlanEnder ends a customer's plan when they are archived (ADR-067, amended
// 2026-12-08). Implemented over *subscription.Service by an adapter in
// api/adapters.go, which turns its own error into ErrPlanChanged.
type PlanEnder interface {
	// PrepareEndPlan prices the end with no transaction open (ADR-139). end
	// runs on the archive's transaction, which holds the customer-rules
	// lock: it ends the active plan and writes its final invoice, or does
	// nothing for a customer with no plan. It answers ErrPlanChanged, having
	// written nothing, when the plan changed since. afterCommit runs once
	// the archive committed: it collects the final invoice from credit.
	PrepareEndPlan(ctx context.Context, tenantID, customerID string) (end func(tx *sql.Tx) error, afterCommit func(), err error)
}

// PlanStarter puts a customer being created on a plan, on the create's
// transaction. Implemented by *subscription.Service, wired in api/wire.go.
type PlanStarter interface {
	// NewCustomerPlan reads what the start needs before the create's
	// transaction opens. start runs on that transaction: it puts the
	// customer on planID, or on the mode's default plan when planID is
	// empty, and returns the plan's id; "" when the mode has no default.
	NewCustomerPlan(ctx context.Context, tenantID string) (start func(tx *sql.Tx, customerID, planID string) (string, error), err error)
}

// AuditEmitter is the narrow in-tx audit seam (ADR-090). The service builds
// the emission content at the mutation site; the store threads the closure
// onto its transaction so the business write and the audit row share fate.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

type Service struct {
	store        Store
	stripeSyncer StripeSyncer
	taxFlusher   TaxFlusher
	subChecker   SubscriptionChecker
	planStarter  PlanStarter
	planEnder    PlanEnder
	auditLogger  AuditEmitter
}

func NewService(store Store) *Service {
	return &Service{store: store}
}

// SetAuditLogger wires in-tx audit emission for customer creation (ADR-090).
// Nil-safe: unwired services skip emission, which keeps narrow unit tests
// fake-friendly. Distinct from Handler.SetAuditLogger (the post-hoc writer
// still used by update / billing-profile / token-rotate) — the same
// *audit.Logger satisfies both.
func (s *Service) SetAuditLogger(a AuditEmitter) { s.auditLogger = a }

// SetStripeSyncer configures Stripe sync (optional, breaks circular dep).
func (s *Service) SetStripeSyncer(syncer StripeSyncer) {
	s.stripeSyncer = syncer
}

// SetSubscriptionChecker wires the archive/currency guard's subscription
// lookup. Production always wires it (api/wire.go); the guarded
// transitions FAIL LOUDLY when it's missing rather than silently
// permitting an archive that keeps billing (ADR-067).
func (s *Service) SetSubscriptionChecker(c SubscriptionChecker) {
	s.subChecker = c
}

// SetPlanStarter wires the plan a create puts the customer on. Production
// always wires it (api/wire.go). Unwired (narrow tests), a create makes no
// plan, and one that names a plan is refused.
func (s *Service) SetPlanStarter(p PlanStarter) {
	s.planStarter = p
}

// SetPlanEnder wires the end of a customer's plan when they are archived.
// Production always wires it (api/wire.go). Unwired, an archive is refused:
// it would leave the plan billing an archived customer.
func (s *Service) SetPlanEnder(p PlanEnder) {
	s.planEnder = p
}

// SetTaxFlusher wires the per-customer tax-retry flush fired after a
// successful billing-profile upsert. Optional — if unwired, the
// flush is a no-op and operators fall back to per-invoice Retry.
// Production wires *invoice.Service via api/wire.go.
func (s *Service) SetTaxFlusher(flusher TaxFlusher) {
	s.taxFlusher = flusher
}

type CreateInput struct {
	ExternalID  string `json:"external_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email,omitempty"`
	// AdditionalEmails are CC'd on billing emails (ADR-082) —
	// normalized, deduped, capped at 10, never equal to the primary.
	AdditionalEmails []string `json:"additional_emails,omitempty"`
	// StopWhenCreditRunsOut is true when left out: credit is sold first, so an
	// operator turns it off for a customer billed by invoice.
	StopWhenCreditRunsOut *bool `json:"stop_when_credit_runs_out,omitempty"`
	// PlanID is the plan the customer starts on. Left out or null, it is
	// the mode's default plan, and no plan when the mode has none.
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
	var startPlan func(tx *sql.Tx, customerID, planID string) (string, error)
	switch {
	case s.planStarter != nil:
		if startPlan, err = s.planStarter.NewCustomerPlan(ctx, tenantID); err != nil {
			return domain.Customer{}, err
		}
	case input.PlanID != "":
		return domain.Customer{}, errors.New("customer create: no plan starter wired")
	}

	// The customer, its audit row and its plan commit together: a create
	// whose plan is refused creates nothing.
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
		if startPlan == nil {
			return nil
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

// createEmission builds the in-tx audit emission for a customer create.
// Wire strings (action "create", resource "customer") are FROZEN — the
// dashboard's filter vocabulary and its /customers/{id} deep-link key on
// them.
//
// PII rule (pinned by TestAudit_NoCustomerPIIInMetadata): audit_log is
// append-only at the DB level, so a customer email copied into metadata
// could never be erased — a GDPR-deletion dead end. Record the FLAG
// (email_set) and the operator's own external_id; the address itself stays
// on the mutable, erasable customer row this audit row links to.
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

// RotateCostDashboardToken mints a fresh public cost-dashboard token
// and writes it to the customer row, invalidating the old token
// (read-only public surface; no grace window needed). Returns the
// raw token — only chance to capture it; the database stores it
// plaintext so the public route can compare directly (256-bit
// entropy makes brute-force infeasible, same shape as the hosted-
// invoice public_token).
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

// GetByCostDashboardToken resolves the customer behind a public token.
// Used by the unauthenticated public route — the lookup is RLS-bypass
// (token IS the credential), and the returned tenant_id is the scope
// every downstream call uses.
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
	// AdditionalEmails replaces the CC list (ADR-082). Pointer for the
	// same omitted-vs-clear distinction: nil = leave as-is; *[] =
	// clear; *[...] = validated replacement.
	AdditionalEmails *[]string `json:"additional_emails,omitempty"`
	// StopWhenCreditRunsOut: nil = leave as-is.
	StopWhenCreditRunsOut *bool `json:"stop_when_credit_runs_out,omitempty"`
}

// Update applies input to the customer and saves it. It reads the customer,
// checks its rules and writes it under the customer-rules lock
// (Store.WithCustomerRulesLock). Two updates at once run one after the
// other, and the second applies its fields to the row the first saved, so
// neither writes back a field it did not send. An archive and a plan change
// are ordered the same way. The Stripe sync runs after the commit.
//
// Archiving ends the customer's plan in the same transaction (ADR-067,
// amended 2026-12-08). When the plan changed while its end was priced,
// nothing was written, and the update runs again once, as a plan's end
// does; a second change answers 409 concurrent_change.
func (s *Service) Update(ctx context.Context, tenantID, id string, input UpdateInput) (domain.Customer, error) {
	// Checks that read only the input run before the lock.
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
	// Checked here, not left to customers_status_check: the constraint's
	// error is a 500, which the idempotency middleware caches.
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
	// The email is the one field an edit changes at Stripe, so only an email
	// change is pushed. The billing profile is pushed when it is saved, so a
	// profile sync that failed is not repeated by a customer edit. The edit
	// has committed: a failed sync is logged, and the next email change
	// pushes again.
	if s.stripeSyncer != nil && updated.StripeCustomerID != "" && emailChanged {
		if syncErr := s.stripeSyncer.SyncCustomer(ctx, updated.StripeCustomerID, updated.Email); syncErr != nil {
			slog.WarnContext(ctx, "failed to sync customer update to Stripe",
				"tenant_id", tenantID, "customer_id", id,
				"stripe_customer_id", updated.StripeCustomerID, "error", syncErr)
		}
	}
	return updated, nil
}

// updateOnce is one attempt of Update: the end of the plan priced first when
// the input archives, then the customer's rules and write under the lock,
// then the plan's after-commit step.
func (s *Service) updateOnce(ctx context.Context, tenantID, id string, input UpdateInput, name, email string, status domain.CustomerStatus) (updated domain.Customer, emailChanged bool, err error) {
	endPlan, afterCommit := func(*sql.Tx) error { return nil }, func() {}
	if status == domain.CustomerStatusArchived {
		if s.planEnder == nil {
			// Fail closed: an archive that cannot end the plan would leave it
			// billing an archived customer.
			return domain.Customer{}, false, errors.New("plan ender not wired: an archive cannot end the plan")
		}
		if endPlan, afterCommit, err = s.planEnder.PrepareEndPlan(ctx, tenantID, id); err != nil {
			return domain.Customer{}, false, err
		}
	}
	err = s.store.WithCustomerRulesLock(ctx, tenantID, id, func(tx *sql.Tx, locked domain.Customer) error {
		next := locked
		// A new name is checked as create checks it. An unchanged one is not:
		// a customer renamed before this check may have a longer one, and the
		// dashboard sends the name with every save.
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
			// Archiving ends the plan and bills the usage so far on a final
			// invoice, which credit pays; unpaid invoices stay collectible.
			// It runs under the lock, so a create that committed first is
			// ended, and one that comes later waits and then sees the archive
			// (ADR-067, amended 2026-12-08). Unarchiving gives no plan back.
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
			// Primary changed without touching the CC list: if the new
			// primary is already on the stored list it would be both To and
			// Cc on every send — reject rather than silently rewrite the
			// operator's list.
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

// deriveProfileStatus answers exactly one question: can the invoice
// Bill-To block be rendered in full from this profile? That block prints
// legal name, address_line1, city, and country (the BILL TO block in
// internal/invoice/pdf.go RenderPDF), so those four are the completeness
// set.
//
// Deliberately NOT required: postal_code and state. Both are legitimately
// absent in real jurisdictions — Hong Kong and the UAE issue no postal
// codes, and most countries have no state/province — so requiring them
// would mark correct profiles incomplete. tax_id is likewise excluded: it
// is only mandatory under reverse_charge, which UpsertBillingProfile
// already hard-rejects above, so a stored profile always satisfies its own
// tax_status requirements.
//
// A customer with no profile row has no status: GetBillingProfile answers
// 404 for it.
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
	// The customer must be the caller's. The foreign key on customer_id is on
	// the id alone and foreign-key checks do not apply row-level security, so
	// without this read the upsert accepts any existing customer id,
	// including another tenant's or the other mode's.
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
	// Normalize + format-validate the billing country to ISO-3166 alpha-2 so it
	// stores canonically ("US", not "us"/" US ") and a bad code fails as a clean
	// 400 here rather than as an opaque Stripe Tax rejection at invoice time. The
	// dashboard already sends a code from a fixed list; this closes the
	// direct-API bypass, like the tax-status enforcement below.
	bp.Country = strings.ToUpper(strings.TrimSpace(bp.Country))
	if bp.Country != "" && !countryPattern.MatchString(bp.Country) {
		return domain.CustomerBillingProfile{}, errs.Invalid("country", "must be an ISO-3166 alpha-2 country code (e.g. 'IN', 'US')")
	}
	// Currency: normalize to canonical UPPERCASE (lowercase broke
	// analytics filters once), format-validate, and — the money
	// guard — reject a currency that mismatches a still-billing
	// subscription's plan currency. The profile currency OVERRIDES the plan
	// currency at every invoice writer, so a mismatch silently
	// re-denominates plan prices ($100 plan invoiced as €100 or ¥100) with
	// no conversion. ADR-067.
	bp.Currency = strings.ToUpper(strings.TrimSpace(bp.Currency))
	if bp.Currency != "" {
		if !currencyPattern.MatchString(bp.Currency) {
			return domain.CustomerBillingProfile{}, errs.Invalid("currency", "must be an ISO-4217 alpha-3 currency code (e.g. 'USD', 'EUR')")
		}
		// Allowlist too (ADR-100): the profile currency is the HIGHEST-
		// precedence invoice-header source, so a well-formed-but-unsupported
		// code here (JPY, or a fictional "QQQ") would relabel every invoice.
		// Format check stays first for its friendlier message on malformed
		// input.
		if err := domain.ValidateCurrency(bp.Currency); err != nil {
			return domain.CustomerBillingProfile{}, err
		}
		// The check against the customer's subscriptions runs under the
		// customer-rules lock, with the write (below).
	}
	// Normalize + format-validate tax IDs. Unknown kinds pass through untouched
	// so we don't reject jurisdictions we haven't added explicit support for.
	// Type is normalized to its canonical Stripe code so storage stays
	// consistent regardless of which alias the caller supplied.
	bp.TaxIDType = tax.NormalizeTaxIDType(bp.TaxIDType)
	bp.TaxID = tax.NormalizeTaxID(bp.TaxID)
	if err := tax.ValidateTaxID(bp.TaxIDType, bp.TaxID); err != nil {
		return domain.CustomerBillingProfile{}, errs.Invalid("tax_id", err.Error())
	}
	// Default to standard tax status so zero-valued API requests behave
	// predictably. The DB CHECK constraint mirrors this enum; validating
	// here produces a clean 400 instead of a constraint error.
	if bp.TaxStatus == "" {
		bp.TaxStatus = tax.StatusStandard
	}
	switch bp.TaxStatus {
	case tax.StatusStandard, tax.StatusExempt, tax.StatusReverseCharge:
	default:
		return domain.CustomerBillingProfile{}, errs.Invalid("tax_status", "must be 'standard', 'exempt', or 'reverse_charge'")
	}
	bp.TaxExemptReason = strings.TrimSpace(bp.TaxExemptReason)
	// Enforce the data each non-standard status legally requires so the
	// invoice can render a defensible legend:
	//   - exempt needs a reason (reseller certificate, non-profit, government)
	//     for the invoice + audit trail.
	//   - reverse_charge needs the buyer's tax ID — "tax payable by the
	//     recipient" is only valid when the buyer is a registered business, so
	//     a $0 reverse-charge invoice with no buyer VAT number is legally
	//     unsupportable.
	// The dashboard already guards both; enforcing here closes the direct-API
	// bypass the tax-flow audit surfaced.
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
	// Derived, never caller-asserted. profile_status names a verdict about
	// the stored data, so accepting it from the request body let a client
	// PUT {profile_status:'ready'} onto a profile with no legal name and no
	// address and have the API echo "ready" back. It was also the one enum
	// on this endpoint with no service-side validation, so an unknown value
	// fell through to the DB CHECK and surfaced as a 500 rather than the
	// clean 400 tax_status gets above.
	bp.ProfileStatus = deriveProfileStatus(bp)

	// The currency check and the write run under the customer-rules lock. A
	// subscription create holds the same lock until it commits, so the check
	// counts one that committed first, and one that comes later waits and
	// then checks against this profile.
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

	// The profile has committed, so a failed Stripe sync is logged and the
	// next save pushes again.
	if s.stripeSyncer != nil && cust.StripeCustomerID != "" {
		if syncErr := s.stripeSyncer.SyncBillingProfile(ctx, cust.StripeCustomerID, cust.Email, result); syncErr != nil {
			slog.WarnContext(ctx, "failed to sync billing profile to Stripe",
				"tenant_id", tenantID, "customer_id", bp.CustomerID,
				"stripe_customer_id", cust.StripeCustomerID, "error", syncErr)
		}
	}

	// Fan out a tax retry across every draft invoice for this customer
	// stuck on `customer_data_invalid`. The operator's edit IS the
	// retry trigger — same shape as ADR-019's Stripe-reconnect flush
	// scoped to one customer. Best-effort: per-invoice failures are
	// logged but don't roll back the profile save.
	if s.taxFlusher != nil {
		processed, retryErrs := s.taxFlusher.RetryCustomerDataErrors(ctx, tenantID, bp.CustomerID)
		if processed > 0 || len(retryErrs) > 0 {
			slog.InfoContext(ctx, "billing profile flush retried tax errors",
				"tenant_id", tenantID,
				"customer_id", bp.CustomerID,
				"processed", processed,
				"errors", len(retryErrs),
			)
		}
		for _, retryErr := range retryErrs {
			slog.WarnContext(ctx, "billing profile flush tax retry failed",
				"tenant_id", tenantID,
				"customer_id", bp.CustomerID,
				"error", retryErr,
			)
		}
	}

	return result, nil
}

// checkProfileCurrency refuses a profile currency that differs from the plan
// currency of the customer's active subscription (InvalidState). The profile
// currency replaces the plan currency on every invoice, so a mismatch would
// relabel plan prices without conversion ($100 invoiced as €100). An empty
// currency checks nothing, and a currency with no checker wired is refused.
// UpsertBillingProfile calls it under the customer-rules lock.
func (s *Service) checkProfileCurrency(ctx context.Context, tx *sql.Tx, bp domain.CustomerBillingProfile) error {
	if bp.Currency == "" {
		return nil
	}
	if s.subChecker == nil {
		// Fail closed, as the archive guard does: a currency saved
		// unchecked can relabel a subscription's prices.
		return fmt.Errorf("subscription checker not wired: cannot verify profile currency")
	}
	sub, err := s.subChecker.PlanCurrency(ctx, tx, bp.CustomerID)
	if err != nil {
		return fmt.Errorf("check subscriptions for currency guard: %w", err)
	}
	if sub.Currency != "" && !strings.EqualFold(sub.Currency, bp.Currency) {
		return errs.InvalidState(fmt.Sprintf(
			"billing profile currency %s conflicts with subscription %s's plan currency %s — invoices would relabel plan prices in %s without conversion; end the customer's plan first, or keep the currency",
			bp.Currency, sub.Code, strings.ToUpper(sub.Currency), bp.Currency))
	}
	return nil
}

func (s *Service) GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error) {
	return s.store.GetBillingProfile(ctx, tenantID, customerID)
}

// normalizeAdditionalEmails delegates to the shared canonicalizer so
// the stored list and the per-send overrides (invoice/CN send
// handlers) enforce identical rules from one source.
func normalizeAdditionalEmails(list []string, primaryEmail string) ([]string, error) {
	return domain.NormalizeAdditionalEmails(list, primaryEmail)
}
