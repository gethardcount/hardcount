package pricelist

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PricingWriter is the part of pricing.Service this package needs, all on the
// caller's transaction.
type PricingWriter interface {
	CreateMeterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.Meter) (domain.Meter, error)
	GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error)
	// CreatePlanWithPricesTx makes the checks POST /v1/plans makes.
	CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan, prices []domain.PlanPrice) (domain.Plan, []domain.PlanPrice, error)
	// MakeDefaultTx makes a plan created on tx the default for new customers,
	// and writes the audit row of the plan that was the default.
	MakeDefaultTx(ctx context.Context, tx *sql.Tx, planID string) error
	GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error)
	// LatestPricesTx returns every price of the plan, removed ones included.
	LatestPricesTx(ctx context.Context, tx *sql.Tx, planID string) ([]domain.PlanPriceLatest, error)
	PlanUsedTx(ctx context.Context, tx *sql.Tx, planID string) (bool, error)
	// LockPlanTx locks the plan before its prices are changed, or returns
	// errs.ErrNotFound.
	LockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error)
	// WritePricesLockedTx saves prices under that lock: one with an ID takes
	// the new rate, one without is added. Each gets its own audit row, and on
	// a used plan all take effect at one instant. With fromNow they count
	// inside the current periods too.
	WritePricesLockedTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, prices []domain.PlanPrice, fromNow bool) ([]domain.PlanPrice, error)
}

// AuditEmitter writes an audit row in the transaction of the change it
// records, so both commit or neither does.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// Service makes a plan from a price list, and updates a plan to its list's
// new rates. Each does all its writes in one transaction.
type Service struct {
	db          *postgres.DB
	store       Store
	registry    *Registry
	pricing     PricingWriter
	costs       CostWriter
	auditLogger AuditEmitter
}

// NewService needs a registry that Load returned.
func NewService(
	db *postgres.DB,
	store Store,
	registry *Registry,
	pricing PricingWriter,
	costs CostWriter,
) *Service {
	return &Service{
		db:       db,
		store:    store,
		registry: registry,
		pricing:  pricing,
		costs:    costs,
	}
}

// SetAuditLogger sets the audit log. Without one, as in unit tests, no rows
// are written; audit.MustWired stops the server from starting that way.
func (s *Service) SetAuditLogger(a AuditEmitter) { s.auditLogger = a }

// Lists returns every price list, by key.
func (s *Service) Lists() []domain.PriceList { return s.registry.List() }

// listCurrencies are the currencies a plan made from a list can have. The
// list's US dollar amounts are taken unchanged in the plan's currency, so in
// one worth much less than a dollar the plan would charge far below cost: 3
// rupees for a 3 dollar price.
var listCurrencies = []string{"USD", "EUR", "GBP"}

// CreatePlanInput holds a request's choices for a new plan.
type CreatePlanInput struct {
	// Name and Code take the checks of POST /v1/plans.
	Name, Code string
	// Currency is one of listCurrencies, USD when empty.
	Currency string
	// MarkupPercent is added to each list price, 0 when nil.
	MarkupPercent *decimal.Decimal
	// Providers are the providers to take prices of. Nil takes them all.
	Providers []string
	// DefaultForNewCustomers makes the plan the default for new customers.
	DefaultForNewCustomers bool
}

// CreatedPlan is the answer to POST /v1/price-lists/{key}/plans. It has the
// shape of pricing.PlanDetailResponse.
type CreatedPlan struct {
	domain.Plan
	Prices    []domain.PlanPrice    `json:"prices"`
	Used      bool                  `json:"used"`
	PriceList *domain.PlanPriceList `json:"price_list"`
}

// CreatePlan makes a plan from the list with this key, in one transaction:
// the meters the account lacks, the plan and its prices, the plan's record of
// the list, the provider costs and the audit row. It refuses a code another
// plan has.
func (s *Service) CreatePlan(ctx context.Context, tenantID, key string, in CreatePlanInput) (CreatedPlan, error) {
	list, ok := s.registry.Get(key)
	if !ok {
		return CreatedPlan{}, errs.NotFound("price list")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	if !slices.Contains(listCurrencies, currency) {
		return CreatedPlan{}, errs.Invalid("currency", "a plan made from a price list is in USD, EUR or GBP: the list's figures are US dollar amounts, taken unchanged. To charge in another currency, create the plan and its prices by hand")
	}
	var markup decimal.Decimal
	if in.MarkupPercent != nil {
		markup = *in.MarkupPercent
	}
	taken, listPrices, err := takeFromList(list, in.Providers, markup)
	if err != nil {
		return CreatedPlan{}, err
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return CreatedPlan{}, err
	}
	defer postgres.Rollback(tx)

	meterIDs := make(map[string]string, len(list.Meters))
	for _, m := range list.Meters {
		if meterIDs[m.EventName], err = s.meterTx(ctx, tx, tenantID, m); err != nil {
			return CreatedPlan{}, err
		}
	}
	planPrices := make([]domain.PlanPrice, 0, len(listPrices))
	for _, lp := range listPrices {
		planPrices = append(planPrices, domain.PlanPrice{
			MeterID:        meterIDs[lp.Meter],
			DimensionMatch: lp.DimensionMatch,
			PriceShape:     lp.PriceShape,
		})
	}
	created, prices, err := s.pricing.CreatePlanWithPricesTx(ctx, tx, tenantID, domain.Plan{
		Code: in.Code, Name: in.Name, Currency: currency, Status: domain.PlanActive,
	}, planPrices)
	if err != nil {
		// Do not wrap it: a 409 shows the whole text to the client.
		return CreatedPlan{}, err
	}
	written := make(map[string]decimal.Decimal, len(prices))
	for _, p := range prices {
		written[p.ID] = p.UnitAmountCents
	}
	if err := s.store.CreatePlanRecordTx(ctx, tx, domain.PlanPriceListRecord{
		PlanID:        created.ID,
		TenantID:      tenantID,
		ListKey:       list.Key,
		ListVersion:   list.Version,
		MarkupPercent: markup,
		Providers:     taken.Providers,
		WrittenRates:  written,
	}); err != nil {
		return CreatedPlan{}, fmt.Errorf("plan %q: price list record: %w", created.Code, err)
	}
	if in.DefaultForNewCustomers {
		if err := s.pricing.MakeDefaultTx(ctx, tx, created.ID); err != nil {
			return CreatedPlan{}, fmt.Errorf("plan %q: default for new customers: %w", created.Code, err)
		}
	}
	// Save the list's rates without the markup as provider costs, so the
	// margin report knows what each call cost.
	costIDs, err := s.saveNewPlanCostsTx(ctx, tx, tenantID, taken.Prices)
	if err != nil {
		return CreatedPlan{}, err
	}
	out := CreatedPlan{Prices: prices, PriceList: &domain.PlanPriceList{
		Key: list.Key, Version: list.Version, MarkupPercent: markup, Providers: taken.Providers,
	}}
	if err := s.emitCreated(ctx, tx, created, out, meterIDs, costIDs, in.DefaultForNewCustomers); err != nil {
		return CreatedPlan{}, err
	}
	// Read the plan again: it may have become the default.
	if out.Plan, err = s.pricing.GetPlanTx(ctx, tx, created.ID); err != nil {
		return CreatedPlan{}, err
	}
	if err := tx.Commit(); err != nil {
		return CreatedPlan{}, err
	}
	return out, nil
}

// emitCreated writes the audit row of a plan made from a list. The row names
// the prices, meters and costs made with it, which get no rows of their own.
func (s *Service) emitCreated(ctx context.Context, tx *sql.Tx, plan domain.Plan, out CreatedPlan, meterIDs map[string]string, costIDs []string, isDefault bool) error {
	if s.auditLogger == nil {
		return nil
	}
	priceIDs := make([]string, 0, len(out.Prices))
	for _, p := range out.Prices {
		priceIDs = append(priceIDs, p.ID)
	}
	meta := map[string]any{
		"price_list":         out.PriceList.Key,
		"price_list_version": out.PriceList.Version,
		"markup_percent":     out.PriceList.MarkupPercent.String(),
		"providers":          out.PriceList.Providers,
		"price_ids":          priceIDs,
		"meter_ids":          slices.Sorted(maps.Values(meterIDs)),
	}
	if len(costIDs) > 0 {
		meta["provider_cost_ids"] = costIDs
	}
	if isDefault {
		meta["default_for_new_customers"] = true
	}
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionCreate,
		ResourceType:  "plan",
		ResourceID:    plan.ID,
		ResourceLabel: plan.Name,
		Metadata:      meta,
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}

// meterTx returns the ID of the account's meter with m's event name, and
// creates it if there is none. It never changes a meter it finds.
func (s *Service) meterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.PriceListMeter) (string, error) {
	existing, err := s.pricing.GetMeterByEventNameTx(ctx, tx, m.EventName)
	if err == nil {
		return existing.ID, nil
	}
	if !errors.Is(err, errs.ErrNotFound) {
		return "", fmt.Errorf("meter %q: read: %w", m.EventName, err)
	}
	created, err := s.pricing.CreateMeterTx(ctx, tx, tenantID, domain.Meter{EventName: m.EventName, Name: m.Name, Unit: m.Unit})
	if err != nil {
		return "", fmt.Errorf("meter %q: %w", m.EventName, err)
	}
	return created.ID, nil
}
