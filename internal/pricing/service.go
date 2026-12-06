package pricing

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

var slugPattern = regexp.MustCompile(`^[a-zA-Z0-9_\-]+$`)

// AuditEmitter is the narrow in-tx audit seam (ADR-090). The service builds
// the emission content at the mutation site; the store threads the closure
// onto its transaction so the pricing write and the audit row share fate.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// CustomerReader fetches a customer by id on a tenant- and mode-scoped
// transaction. Implemented by *customer.PostgresStore, wired in wire.go.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
}

type Service struct {
	store       Store
	auditLogger AuditEmitter
	customers   CustomerReader
}

func NewService(store Store) *Service {
	return &Service{store: store}
}

// SetAuditLogger wires in-tx audit emission for the pricing mutations that
// own their transaction in the store: meter PATCH and every price write
// (ADR-090). Nil-safe — an unwired service skips emission, which keeps the
// narrow unit tests fake-friendly. The handler's post-hoc AuditWriter (plan
// and meter create, plan PATCH, override) is a separate seam.
func (s *Service) SetAuditLogger(a AuditEmitter) { s.auditLogger = a }

// SetCustomerReader wires the customer read CreateOverride runs before
// writing. When unwired (narrow unit tests) the read is skipped.
func (s *Service) SetCustomerReader(r CustomerReader) { s.customers = r }

// ---------------------------------------------------------------------------
// Meters
// ---------------------------------------------------------------------------

type CreateMeterInput struct {
	// EventName is the event_name usage events send for this meter.
	EventName string `json:"event_name"`
	Name      string `json:"name"`
	Unit      string `json:"unit"`
}

func (s *Service) CreateMeter(ctx context.Context, tenantID string, input CreateMeterInput) (domain.Meter, error) {
	m, err := meterFromInput(input)
	if err != nil {
		return domain.Meter{}, err
	}
	return s.store.CreateMeter(ctx, tenantID, m)
}

// CreateMeterTx is CreateMeter on the caller's transaction (the recipe
// install), with the same checks.
func (s *Service) CreateMeterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.Meter) (domain.Meter, error) {
	checked, err := meterFromInput(CreateMeterInput{EventName: m.EventName, Name: m.Name, Unit: m.Unit})
	if err != nil {
		return domain.Meter{}, err
	}
	return s.store.CreateMeterTx(ctx, tx, tenantID, checked)
}

func meterFromInput(input CreateMeterInput) (domain.Meter, error) {
	eventName := strings.TrimSpace(input.EventName)
	name := strings.TrimSpace(input.Name)
	if eventName == "" {
		return domain.Meter{}, errs.Required("event_name")
	}
	if err := domain.MaxLen("event_name", eventName, 100); err != nil {
		return domain.Meter{}, err
	}
	if !slugPattern.MatchString(eventName) {
		return domain.Meter{}, errs.Invalid("event_name", "must contain only alphanumeric characters, hyphens, and underscores")
	}
	if name == "" {
		return domain.Meter{}, errs.Required("name")
	}
	if err := domain.MaxLen("name", name, 255); err != nil {
		return domain.Meter{}, err
	}
	unit := strings.TrimSpace(input.Unit)
	if unit == "" {
		unit = "unit"
	}
	return domain.Meter{EventName: eventName, Name: name, Unit: unit}, nil
}

// UpdateMeterInput is the PATCH shape: nil = leave unchanged.
type UpdateMeterInput struct {
	Name *string `json:"name,omitempty"`
	Unit *string `json:"unit,omitempty"`
}

// UpdateMeter patches a meter's name and unit, which no amount depends on: they
// are printed on invoice lines. A field the request leaves out is not written.
func (s *Service) UpdateMeter(ctx context.Context, tenantID, id string, input UpdateMeterInput) (domain.Meter, error) {
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" {
			return domain.Meter{}, errs.Required("name")
		}
		if err := domain.MaxLen("name", name, 255); err != nil {
			return domain.Meter{}, err
		}
		input.Name = &name
	}
	if input.Unit != nil {
		unit := cmp.Or(strings.TrimSpace(*input.Unit), "unit")
		input.Unit = &unit
	}
	return s.store.UpdateMeterAudited(ctx, tenantID, id, input.Name, input.Unit, s.meterUpdateEmission(ctx, input))
}

// meterUpdateEmission builds the in-tx audit emission for a meter PATCH.
// Wire strings (action "update", resource "meter") are FROZEN — they match
// the meter CREATE row, so a meter's audit timeline stays one resource.
//
// Metadata records the fields the REQUEST actually set, valued from the
// UPDATE's RETURNING row (read inside the tx), never a diff against a pre-tx
// read that a concurrent PATCH could have made untrue.
func (s *Service) meterUpdateEmission(ctx context.Context, input UpdateMeterInput) func(tx *sql.Tx, out domain.Meter) error {
	if s.auditLogger == nil {
		return nil
	}
	return func(tx *sql.Tx, out domain.Meter) error {
		meta := map[string]any{"event_name": out.EventName}
		if input.Name != nil {
			meta["name"] = out.Name
		}
		if input.Unit != nil {
			meta["unit"] = out.Unit
		}
		return s.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionUpdate,
			ResourceType:  "meter",
			ResourceID:    out.ID,
			ResourceLabel: out.Name,
			Metadata:      meta,
		})
	}
}

func (s *Service) GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error) {
	return s.store.GetMeter(ctx, tenantID, id)
}

// GetMeterByEventName returns the meter usage events name by eventName.
func (s *Service) GetMeterByEventName(ctx context.Context, tenantID, eventName string) (domain.Meter, error) {
	return s.store.GetMeterByEventName(ctx, tenantID, eventName)
}

// GetMeterByEventNameTx reads the meter on tx (the recipe install's adoption
// read).
func (s *Service) GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error) {
	return s.store.GetMeterByEventNameTx(ctx, tx, eventName)
}

// ListMetersPage is one page of the meters, and how many there are.
func (s *Service) ListMetersPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Meter, int, error) {
	return s.store.ListMetersPage(ctx, tenantID, limit, offset)
}

// ---------------------------------------------------------------------------
// Plans
// ---------------------------------------------------------------------------

type CreatePlanInput struct {
	Code            string                 `json:"code"`
	Name            string                 `json:"name"`
	Description     string                 `json:"description,omitempty"`
	Currency        string                 `json:"currency"`
	BillingInterval domain.BillingInterval `json:"billing_interval"`
	// Prices are the plan's usage prices, created with it.
	Prices []PriceInput `json:"prices"`
	// Status is optional and may only be "active": create always makes an
	// active plan. It stays a field so a caller sending "active" is not
	// refused as an unknown field.
	Status  string `json:"status,omitempty"`
	TaxCode string `json:"tax_code,omitempty"`
}

// CreatePlan creates the plan and its prices in one transaction (ADR-130
// §16).
func (s *Service) CreatePlan(ctx context.Context, tenantID string, input CreatePlanInput) (domain.Plan, []domain.PlanPrice, error) {
	p, err := planFromInput(input)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	adds, err := priceAdds(input.Prices)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	return s.store.CreatePlanWithPrices(ctx, tenantID, p, adds)
}

// CreatePlanWithPricesTx creates a plan with its prices on the caller's
// transaction (the recipe install), with the checks CreatePlan runs.
func (s *Service) CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, plan domain.Plan, prices []domain.PlanPrice) (domain.Plan, []domain.PlanPrice, error) {
	input := CreatePlanInput{
		Code: plan.Code, Name: plan.Name, Description: plan.Description, Currency: plan.Currency,
		BillingInterval: plan.BillingInterval, Status: string(plan.Status), TaxCode: plan.TaxCode,
	}
	for _, p := range prices {
		input.Prices = append(input.Prices, PriceInput{MeterID: p.MeterID, DimensionMatch: p.DimensionMatch, PriceShape: p.PriceShape})
	}
	p, err := planFromInput(input)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	adds, err := priceAdds(input.Prices)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	created, err := s.store.CreatePlanTx(ctx, tx, tenantID, p)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	written, err := s.store.WritePricesTx(ctx, tx, created.ID, adds)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	return created, written, nil
}

func planFromInput(input CreatePlanInput) (domain.Plan, error) {
	code := strings.TrimSpace(input.Code)
	name := strings.TrimSpace(input.Name)
	currency := strings.ToUpper(strings.TrimSpace(input.Currency))

	if code == "" {
		return domain.Plan{}, errs.Required("code")
	}
	if err := domain.MaxLen("code", code, 100); err != nil {
		return domain.Plan{}, err
	}
	if !slugPattern.MatchString(code) {
		return domain.Plan{}, errs.Invalid("code", "must contain only alphanumeric characters, hyphens, and underscores")
	}
	if name == "" {
		return domain.Plan{}, errs.Required("name")
	}
	if err := domain.MaxLen("name", name, 255); err != nil {
		return domain.Plan{}, err
	}
	if err := domain.ValidateCurrency(currency); err != nil {
		return domain.Plan{}, err
	}
	if input.BillingInterval != domain.BillingMonthly && input.BillingInterval != domain.BillingYearly {
		return domain.Plan{}, errs.Invalid("billing_interval", "must be monthly or yearly")
	}
	// Create always makes the plan active. A caller sending another status
	// used to get a 201 that ignored it.
	if input.Status != "" && domain.PlanStatus(input.Status) != domain.PlanActive {
		return domain.Plan{}, errs.Invalid("status", "a plan is created active; archive it with PATCH")
	}
	taxCode := strings.TrimSpace(input.TaxCode)
	if err := domain.ValidateStripeTaxCode("tax_code", taxCode); err != nil {
		return domain.Plan{}, err
	}
	return domain.Plan{
		Code:            code,
		Name:            name,
		Description:     strings.TrimSpace(input.Description),
		Currency:        currency,
		BillingInterval: input.BillingInterval,
		Status:          domain.PlanActive,
		TaxCode:         taxCode,
	}, nil
}

func (s *Service) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	return s.store.GetPlan(ctx, tenantID, id)
}

// PlanUsed reports whether the plan is used (ADR-130 §5): a price write then
// applies from each subscriber's next period.
func (s *Service) PlanUsed(ctx context.Context, tenantID, planID string) (bool, error) {
	return s.store.PlanUsed(ctx, tenantID, planID)
}

// GetPlanTx is GetPlan on the caller's transaction (TxTenant).
func (s *Service) GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error) {
	return s.store.GetPlanTx(ctx, tx, id)
}

// PlanCodesTx returns the codes of the plans the caller's transaction sees
// (TxTenant): one tenant's, in one mode.
func (s *Service) PlanCodesTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	return s.store.PlanCodesTx(ctx, tx)
}

// ListPlansPage is one page of the plans, and how many there are.
func (s *Service) ListPlansPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Plan, int, error) {
	return s.store.ListPlansPage(ctx, tenantID, limit, offset)
}

// UpdatePlanInput is the PATCH /v1/plans/{id} body. A field left out keeps
// its stored value. Description and TaxCode are pointers because an empty
// string is a real value for them, so "left out" has to be told apart from
// "set to empty". code, currency and billing_interval
// cannot change, so they are not here.
type UpdatePlanInput struct {
	Name        string  `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Status      string  `json:"status,omitempty"`
	TaxCode     *string `json:"tax_code,omitempty"`
}

// UpdatePlan patches a plan: name, description, tax_code and status change
// at once.
func (s *Service) UpdatePlan(ctx context.Context, tenantID, id string, input UpdatePlanInput) (domain.Plan, error) {
	if input.Status != "" {
		// Checked here, not left to plans_status_check: the constraint's
		// error is a 500, which the idempotency middleware caches.
		switch domain.PlanStatus(input.Status) {
		case domain.PlanActive, domain.PlanArchived:
		default:
			return domain.Plan{}, errs.Invalid("status", "must be active or archived")
		}
	}
	var taxCode string
	if input.TaxCode != nil {
		taxCode = strings.TrimSpace(*input.TaxCode)
		if err := domain.ValidateStripeTaxCode("tax_code", taxCode); err != nil {
			return domain.Plan{}, err
		}
	}

	return s.store.UpdatePlan(ctx, tenantID, id, func(p domain.Plan) (domain.Plan, error) {
		if name := strings.TrimSpace(input.Name); name != "" {
			p.Name = name
		}
		if input.Description != nil {
			p.Description = strings.TrimSpace(*input.Description)
		}
		if input.Status != "" {
			p.Status = domain.PlanStatus(input.Status)
		}
		if input.TaxCode != nil {
			p.TaxCode = taxCode
		}
		return p, nil
	})
}

// ErrNotFoundAs maps a store not-found to the named resource's 404.
func notFoundAs(err error, resource string) error {
	if errors.Is(err, errs.ErrNotFound) {
		return errs.NotFound(resource)
	}
	return err
}
