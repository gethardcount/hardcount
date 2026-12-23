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

// PricingWriter is the part of pricing.Service this package needs, on the
// caller's transaction. It is defined here, so unit tests can use fakes.
type PricingWriter interface {
	CreateMeterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.Meter) (domain.Meter, error)
	// GetMeterByEventNameTx reads the account's meter that a list's prices
	// go on.
	GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error)
	// CreatePlanWithPricesTx creates a plan and its prices on tx, with the
	// checks POST /v1/plans runs.
	CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan, prices []domain.PlanPrice) (domain.Plan, []domain.PlanPrice, error)
	// MakeDefaultTx gives a plan created on tx the default role, and writes
	// the audit row of the plan that lost it.
	MakeDefaultTx(ctx context.Context, tx *sql.Tx, planID string) error
	// GetPlanTx, LatestPricesTx and PlanUsedTx read the plan an update
	// previews: whether it exists, its prices with their latest versions,
	// and whether it is used (ADR-130 §5). CreatePlan reads its new plan
	// back with GetPlanTx.
	GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error)
	LatestPricesTx(ctx context.Context, tx *sql.Tx, planID string) ([]domain.PlanPriceLatest, error)
	PlanUsedTx(ctx context.Context, tx *sql.Tx, planID string) (bool, error)
	// LockPlanTx locks the plan an update writes, as a hand price write
	// does, or returns errs.ErrNotFound.
	LockPlanTx(ctx context.Context, tx *sql.Tx, planID string) (domain.Plan, error)
	// WritePricesLockedTx writes the update's prices under that lock: a
	// price with an id takes its new rate, one without is added. All take
	// effect at one instant, from now with fromNow, and each gets the audit
	// row a hand write gets.
	WritePricesLockedTx(ctx context.Context, tx *sql.Tx, tenantID, planID string, prices []domain.PlanPrice, fromNow bool) ([]domain.PlanPrice, error)
}

// AuditEmitter writes an audit row on the transaction of the change it
// records (ADR-090), so both commit or neither does.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// Service makes a plan from a price list, and updates a plan to its list's
// new rates. Meters, plans and prices are written through the pricing
// domain and provider costs through the usage domain, all on one
// transaction with the plan's record of the list it follows.
type Service struct {
	db          *postgres.DB
	store       Store
	registry    *Registry
	pricing     PricingWriter
	costs       CostWriter
	auditLogger AuditEmitter
}

// NewService wires the service. registry must already be loaded with
// Load().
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

// SetAuditLogger wires the audit rows. With no logger the service writes
// none, which unit tests rely on. The composition root's audit.MustWired
// check stops a boot that forgot it.
func (s *Service) SetAuditLogger(a AuditEmitter) { s.auditLogger = a }

// Lists returns every price list, by key.
func (s *Service) Lists() []domain.PriceList { return s.registry.List() }

// listCurrencies are the currencies a plan made from a list can have. The
// list's figures are US prices and are taken unchanged in the plan's
// currency. In a currency worth much less than a dollar that would charge a
// small part of the cost, such as 3 rupees for a 3 dollar price.
var listCurrencies = []string{"USD", "EUR", "GBP"}

// CreatePlanInput holds a request's choices for a new plan.
type CreatePlanInput struct {
	// Name and Code take the checks of POST /v1/plans.
	Name, Code string
	// Currency is one of listCurrencies, USD when empty.
	Currency string
	// MarkupPercent is added to each list price, 0 when nil.
	MarkupPercent *decimal.Decimal
	// Providers names the provider blocks whose prices the plan takes. Nil
	// takes them all, and an empty list is refused.
	Providers []string
	// DefaultForNewCustomers gives the plan the default role, taken from
	// the plan that has it.
	DefaultForNewCustomers bool
}

// CreatedPlan is the POST /v1/price-lists/{key}/plans answer, in the shape POST
// /v1/plans answers (PlanDetail): the plan, its prices, whether it is used,
// which a new plan is not, and the price list that made it.
type CreatedPlan struct {
	domain.Plan
	Prices    []domain.PlanPrice    `json:"prices"`
	Used      bool                  `json:"used"`
	PriceList *domain.PlanPriceList `json:"price_list"`
}

// CreatePlan makes a plan from the list key, in one transaction: the list's
// meters where the account lacks them, the plan with its prices, the plan's
// record of the list, the default role when asked, the list's provider
// costs, and the audit row. It refuses a code another plan has.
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
		// The error is returned unwrapped: it names the code itself, and a
		// 409 answers with the error's whole text.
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
	// The costs are the list's rates without the markup, so the margin
	// report has a cost for each direct Anthropic or OpenAI call.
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
	// Read back, so the answer carries the default role when it was given.
	if out.Plan, err = s.pricing.GetPlanTx(ctx, tx, created.ID); err != nil {
		return CreatedPlan{}, err
	}
	if err := tx.Commit(); err != nil {
		return CreatedPlan{}, err
	}
	return out, nil
}

// emitCreated writes the audit row of a plan made from a list. The row
// names the prices, meters and provider costs that came with the plan,
// because they get no rows of their own.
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

// meterTx returns the id of the account's meter with the list meter's event
// name, and creates the meter when there is none. It never changes a meter
// it finds, and the prices go on the plan, so plans already on that meter
// keep their prices.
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
