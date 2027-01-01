// Package pricing stores meters, plans and the prices on them. Package billing
// rates usage at those prices.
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

// AuditTxLogger writes an audit row in the transaction of the change it
// records, so both commit or neither does.
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

type Service struct {
	store       Store
	auditLogger AuditTxLogger
}

func NewService(store Store) *Service {
	return &Service{store: store}
}

// SetAuditLogger sets the logger for the audit rows of meter, plan and price
// changes. A failed audit row fails the change. CreateMeterTx and
// CreatePlanWithPricesTx write none: their caller does. Without a logger, as
// in unit tests, no rows are written.
func (s *Service) SetAuditLogger(a AuditTxLogger) { s.auditLogger = a }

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
	return s.store.CreateMeter(ctx, tenantID, m, func(tx *sql.Tx, created domain.Meter) error {
		return s.emit(ctx, tx, audit.Entry{
			Action: domain.AuditActionCreate, ResourceType: "meter", ResourceID: created.ID, ResourceLabel: created.Name,
		})
	})
}

// emit writes one audit row on tx, or nothing when no logger is wired.
func (s *Service) emit(ctx context.Context, tx *sql.Tx, e audit.Entry) error {
	if s.auditLogger == nil {
		return nil
	}
	return s.auditLogger.LogInTx(ctx, tx, e)
}

// CreateMeterTx is CreateMeter on the caller's transaction, with the same
// checks and no audit row.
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

// UpdateMeterInput is the body of the meter PATCH. A nil field is left as it
// is.
type UpdateMeterInput struct {
	Name *string `json:"name,omitempty"`
	Unit *string `json:"unit,omitempty"`
}

// UpdateMeter changes a meter's name and unit. They are printed on invoice
// lines, but no amount depends on them.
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

// meterUpdateEmission returns the function that writes the audit row of a
// meter change. The row holds the fields the request set, with the values
// that were saved. Its action and resource type are stored values that
// readers match on: do not change them.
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

// GetMeterByEventNameTx reads the meter on tx, for a plan made from a price
// list.
func (s *Service) GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error) {
	return s.store.GetMeterByEventNameTx(ctx, tx, eventName)
}

// ListMetersPage is one page of the meters, and how many there are.
func (s *Service) ListMetersPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Meter, int, error) {
	return s.store.ListMetersPage(ctx, tenantID, limit, offset)
}

type CreatePlanInput struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Currency    string `json:"currency"`
	// Prices are the plan's usage prices, created with it.
	Prices []PriceInput `json:"prices"`
	// Status may only be "active", which every new plan is. The field is here
	// so that sending it is not refused as unknown.
	Status string `json:"status,omitempty"`
}

// CreatePlan creates the plan, its prices and its audit row in one
// transaction.
func (s *Service) CreatePlan(ctx context.Context, tenantID string, input CreatePlanInput) (domain.Plan, []domain.PlanPrice, error) {
	p, adds, err := planFromInput(input)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	return s.store.CreatePlanWithPrices(ctx, tenantID, p, adds, func(tx *sql.Tx, created domain.Plan, prices []domain.PlanPrice) error {
		return s.emit(ctx, tx, audit.Entry{
			Action: domain.AuditActionCreate, ResourceType: "plan", ResourceID: created.ID, ResourceLabel: created.Name,
			Metadata: map[string]any{"prices": len(prices)},
		})
	})
}

// CreatePlanWithPricesTx creates a plan with its prices on the caller's
// transaction (a plan made from a price list), with the checks CreatePlan
// runs. The caller writes the audit row, which also names the list.
func (s *Service) CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, plan domain.Plan, prices []domain.PlanPrice) (domain.Plan, []domain.PlanPrice, error) {
	input := CreatePlanInput{
		Code: plan.Code, Name: plan.Name, Description: plan.Description, Currency: plan.Currency,
		Status: string(plan.Status),
	}
	for _, p := range prices {
		input.Prices = append(input.Prices, PriceInput{MeterID: p.MeterID, DimensionMatch: p.DimensionMatch, PriceShape: p.PriceShape})
	}
	p, adds, err := planFromInput(input)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	return s.store.CreatePlanWithPricesTx(ctx, tx, tenantID, p, adds)
}

// planFromInput checks a new plan and its prices, and returns them as the
// store takes them.
func planFromInput(input CreatePlanInput) (domain.Plan, []PriceChange, error) {
	code := strings.TrimSpace(input.Code)
	name := strings.TrimSpace(input.Name)
	currency := strings.ToUpper(strings.TrimSpace(input.Currency))

	if code == "" {
		return domain.Plan{}, nil, errs.Required("code")
	}
	if err := domain.MaxLen("code", code, 100); err != nil {
		return domain.Plan{}, nil, err
	}
	if !slugPattern.MatchString(code) {
		return domain.Plan{}, nil, errs.Invalid("code", "must contain only alphanumeric characters, hyphens, and underscores")
	}
	if name == "" {
		return domain.Plan{}, nil, errs.Required("name")
	}
	if err := domain.MaxLen("name", name, 255); err != nil {
		return domain.Plan{}, nil, err
	}
	if err := domain.ValidateCurrency(currency); err != nil {
		return domain.Plan{}, nil, err
	}
	// Refuse another status, or the caller would think it was saved.
	if input.Status != "" && domain.PlanStatus(input.Status) != domain.PlanActive {
		return domain.Plan{}, nil, errs.Invalid("status", "a plan is created active; archive it with PATCH")
	}
	adds, err := priceAdds(input.Prices)
	if err != nil {
		return domain.Plan{}, nil, err
	}
	return domain.Plan{
		Code:        code,
		Name:        name,
		Description: strings.TrimSpace(input.Description),
		Currency:    currency,
		Status:      domain.PlanActive,
	}, adds, nil
}

func (s *Service) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	return s.store.GetPlan(ctx, tenantID, id)
}

// PlanUsed reports whether the plan is used. A price change on a used plan
// applies from each subscriber's next period, or from now when the request
// asks for that.
func (s *Service) PlanUsed(ctx context.Context, tenantID, planID string) (bool, error) {
	return s.store.PlanUsed(ctx, tenantID, planID)
}

// PlanPriceList returns the price list the plan follows, or nil when no
// list made it.
func (s *Service) PlanPriceList(ctx context.Context, tenantID, planID string) (*domain.PlanPriceList, error) {
	return s.store.PlanPriceList(ctx, tenantID, planID)
}

// GetPlanTx is GetPlan on the caller's transaction.
func (s *Service) GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error) {
	return s.store.GetPlanTx(ctx, tx, id)
}

// PlanUsedTx is PlanUsed on the caller's transaction.
func (s *Service) PlanUsedTx(ctx context.Context, tx *sql.Tx, planID string) (bool, error) {
	return s.store.PlanUsedTx(ctx, tx, planID)
}

// LatestPricesTx returns every price of the plan, removed ones included,
// each with its latest version, on the caller's transaction.
func (s *Service) LatestPricesTx(ctx context.Context, tx *sql.Tx, planID string) ([]domain.PlanPriceLatest, error) {
	return s.store.LatestPricesTx(ctx, tx, planID)
}

// ListPlansPage is one page of the plans, and how many there are.
func (s *Service) ListPlansPage(ctx context.Context, tenantID string, limit, offset int) ([]domain.Plan, int, error) {
	return s.store.ListPlansPage(ctx, tenantID, limit, offset)
}

// UpdatePlanInput is the body of PATCH /v1/plans/{id}. A field left out keeps
// its value. Description and DefaultForNewCustomers are pointers because ""
// and false are values a caller can set. code and currency cannot change.
type UpdatePlanInput struct {
	Name                   string  `json:"name,omitempty"`
	Description            *string `json:"description,omitempty"`
	Status                 string  `json:"status,omitempty"`
	DefaultForNewCustomers *bool   `json:"default_for_new_customers,omitempty"`
}

// UpdatePlan changes a plan's name, description, status and whether it is the
// default for new customers. The plan that was the default stops being it,
// and gets an audit row of its own.
func (s *Service) UpdatePlan(ctx context.Context, tenantID, id string, input UpdatePlanInput) (domain.Plan, error) {
	if input.Status != "" {
		// The database refuses it too, but as a 500, and the idempotency
		// middleware would then repeat that 500 on every retry.
		switch domain.PlanStatus(input.Status) {
		case domain.PlanActive, domain.PlanArchived:
		default:
			return domain.Plan{}, errs.Invalid("status", "must be active or archived")
		}
	}
	return s.store.UpdatePlan(ctx, tenantID, id, func(p domain.Plan) (domain.Plan, error) {
		// Check only a name that changes: a plan renamed on v0.12.0 or
		// earlier may be longer, and the dashboard sends the name with every
		// save.
		if name := strings.TrimSpace(input.Name); name != "" && name != p.Name {
			if err := domain.MaxLen("name", name, 255); err != nil {
				return domain.Plan{}, err
			}
			p.Name = name
		}
		if input.Description != nil {
			p.Description = strings.TrimSpace(*input.Description)
		}
		if input.Status != "" {
			p.Status = domain.PlanStatus(input.Status)
		}
		if input.DefaultForNewCustomers != nil {
			p.DefaultForNewCustomers = *input.DefaultForNewCustomers
		}
		// An archived plan takes no new customers, so it cannot be their
		// default. The database refuses it too, but as a 500.
		if p.Status == domain.PlanArchived && p.DefaultForNewCustomers {
			if input.DefaultForNewCustomers != nil {
				return domain.Plan{}, errs.InvalidState("an archived plan cannot be the default for new customers; unarchive it first")
			}
			return domain.Plan{}, errs.InvalidState("this plan is the default for new customers; give that role to another plan before archiving it")
		}
		return p, nil
	}, func(tx *sql.Tx, updated domain.Plan, lostDefault *domain.Plan) error {
		var meta map[string]any
		if input.DefaultForNewCustomers != nil {
			meta = map[string]any{"default_for_new_customers": updated.DefaultForNewCustomers}
		}
		if err := s.emit(ctx, tx, audit.Entry{
			Action: domain.AuditActionUpdate, ResourceType: "plan", ResourceID: updated.ID, ResourceLabel: updated.Name,
			Metadata: meta,
		}); err != nil {
			return err
		}
		return s.emitLostDefault(ctx, tx, lostDefault, updated.ID)
	})
}

// MakeDefaultTx makes a plan created on tx the default for new customers, and
// writes the audit row of the plan that was the default.
func (s *Service) MakeDefaultTx(ctx context.Context, tx *sql.Tx, planID string) error {
	lost, err := s.store.MakeDefaultTx(ctx, tx, planID)
	if err != nil {
		return err
	}
	return s.emitLostDefault(ctx, tx, lost, planID)
}

// emitLostDefault writes the audit row of the plan that stopped being the
// default because movedTo became it. A nil lost writes nothing.
func (s *Service) emitLostDefault(ctx context.Context, tx *sql.Tx, lost *domain.Plan, movedTo string) error {
	if lost == nil {
		return nil
	}
	return s.emit(ctx, tx, audit.Entry{
		Action: domain.AuditActionUpdate, ResourceType: "plan", ResourceID: lost.ID, ResourceLabel: lost.Name,
		Metadata: map[string]any{"default_for_new_customers": false, "default_moved_to": movedTo},
	})
}

// notFoundAs turns errs.ErrNotFound into a 404 that names the resource.
func notFoundAs(err error, resource string) error {
	if errors.Is(err, errs.ErrNotFound) {
		return errs.NotFound(resource)
	}
	return err
}
