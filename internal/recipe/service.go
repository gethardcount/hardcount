package recipe

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// PricingWriter is the narrow, transaction-aware part of pricing.Service
// that recipe.Service needs. It is defined here, so the recipe package owns
// no cross-domain state, and unit tests can exercise the package with
// fakes.
type PricingWriter interface {
	CreateMeterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.Meter) (domain.Meter, error)
	// GetMeterByEventNameTx reads a meter the install would adopt, on the
	// install's own transaction.
	GetMeterByEventNameTx(ctx context.Context, tx *sql.Tx, eventName string) (domain.Meter, error)
	// CreatePlanWithPricesTx creates a plan and its prices on tx, with the
	// checks POST /v1/plans runs.
	CreatePlanWithPricesTx(ctx context.Context, tx *sql.Tx, tenantID string, p domain.Plan, prices []domain.PlanPrice) (domain.Plan, []domain.PlanPrice, error)
	// PlanCodesTx returns the codes of the plans the install's own transaction
	// sees: its account's, in its mode.
	PlanCodesTx(ctx context.Context, tx *sql.Tx) ([]string, error)
	// MakeDefaultTx gives a plan created on tx the default role, and returns
	// the plan that lost it, nil when none had it.
	MakeDefaultTx(ctx context.Context, tx *sql.Tx, planID string) (*domain.Plan, error)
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

// AuditEmitter is the narrow in-transaction audit seam (ADR-090).
// Instantiate owns the coordinator transaction that spans every
// cross-domain write, so it writes the audit row on that same transaction.
// The installed objects and the record of what was installed then commit
// or roll back together.
type AuditEmitter interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// Service is the orchestrator for the recipes feature. It answers "list
// recipes", "preview", "instantiate" (idempotent apply) and the preview of
// a plan's update from its list. The entities a recipe creates (meters, plans
// and their prices) live in the pricing domain's store, and the provider
// costs it saves in the usage domain's. This service carries one
// transaction across those writes and the install record, so a recipe is
// either fully applied or not applied at all. A recipe creates only the
// catalog (ADR-130 §15), and saves the account's provider costs, which
// bill no one.
type Service struct {
	db          *postgres.DB
	store       Store
	registry    *Registry
	pricing     PricingWriter
	costs       CostWriter
	auditLogger AuditEmitter
}

// NewService wires the recipe service. registry must already be loaded
// with Load(). The constructor does no I/O.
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

// SetAuditLogger wires the in-transaction audit row for recipe apply
// (ADR-090). A nil emitter skips the row, so unit tests can drive the
// service with fakes. The composition root's audit.MustWired check turns a
// forgotten wiring line into a panic at boot, instead of installs that
// write no audit row.
func (s *Service) SetAuditLogger(a AuditEmitter) { s.auditLogger = a }

// RecipeListItem is one entry in the GET /v1/recipes response. It holds
// the canonical recipe metadata, the tenant's install state, and a summary
// of what the recipe creates. With the summary, the picker UI can show "1
// meter · 9 prices · monthly billing" without an extra preview call. The
// dashboard uses Instantiated to show an "Installed" badge in place of the
// "Install" button, because re-apply is an idempotent no-op and there is
// no uninstall (ADR-085).
type RecipeListItem struct {
	domain.Recipe
	Creates      RecipeCreates          `json:"creates"`
	Instantiated *domain.RecipeInstance `json:"instantiated,omitempty"`
}

// RecipeCreates counts, per role, the objects a recipe creates when it is
// installed. List and detail responses carry it, so the dashboard can show
// summary chips without calling preview. The counts follow the shape of
// domain.CreatedObjects, which lists IDs, reduced to integers for display.
type RecipeCreates struct {
	Meters int `json:"meters"`
	Plans  int `json:"plans"`
	Prices int `json:"prices"`
}

// countCreates derives a RecipeCreates summary from a parsed recipe.
func countCreates(r domain.Recipe) RecipeCreates {
	c := RecipeCreates{Meters: len(r.Meters), Plans: len(r.Plans)}
	for _, p := range r.Plans {
		c.Prices += len(p.Prices)
	}
	return c
}

// ListRecipes returns every recipe in the registry, tagged with this
// tenant's install state. Each one is rendered with its declared defaults,
// so no raw template syntax ("{{ .currency }}") leaks into the response. It
// makes one indexed read for each key a recipe answers to (its own and the
// ones it replaces), which is three for the one built-in recipe. Revisit it
// if the catalog grows past ~50.
func (s *Service) ListRecipes(ctx context.Context, tenantID string) ([]RecipeListItem, error) {
	recipes := s.registry.List()
	out := make([]RecipeListItem, 0, len(recipes))
	for _, r := range recipes {
		display, err := displayRecipe(r)
		if err != nil {
			return nil, fmt.Errorf("recipe %q: render defaults: %w", r.Key, err)
		}
		item := RecipeListItem{Recipe: display, Creates: countCreates(r)}
		// An install of a list this one replaces counts as its install.
		for _, key := range installKeys(r) {
			inst, err := s.store.GetByKey(ctx, tenantID, key)
			if errors.Is(err, errs.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			item.Instantiated = &inst
			break
		}
		out = append(out, item)
	}
	return out, nil
}

// RecipeDetail is the GET /v1/recipes/{key} response. It has the same
// fields as a list item, plus the long description and the full
// overridable_schema, which are already on the embedded domain.Recipe. It
// wraps domain.Recipe instead of returning it bare, so it can carry the
// creates summary. The dashboard's picker drawer then shows chips without
// a preview call.
type RecipeDetail struct {
	domain.Recipe
	Creates RecipeCreates `json:"creates"`
}

// GetRecipe returns a recipe rendered with its defaults, so the dashboard
// can fill the override form. It reads only the registry, with no
// database I/O.
func (s *Service) GetRecipe(key string) (RecipeDetail, error) {
	r, ok := s.registry.Get(key)
	if !ok {
		return RecipeDetail{}, errs.ErrNotFound
	}
	display, err := displayRecipe(r)
	if err != nil {
		return RecipeDetail{}, fmt.Errorf("recipe %q: render defaults: %w", key, err)
	}
	return RecipeDetail{Recipe: display, Creates: countCreates(r)}, nil
}

// displayRecipe renders a recipe with its declared defaults, for the
// read-only views (list and detail). It keeps the overridable schema, which
// renderRecipe strips because overrides are an input, so the dashboard's
// override form still has it. Instantiate and Preview never use it: they
// render with the caller's actual overrides.
func displayRecipe(r domain.Recipe) (domain.Recipe, error) {
	rendered, err := renderRecipe(r, nil)
	if err != nil {
		return domain.Recipe{}, err
	}
	rendered.Overridable = r.Overridable
	return rendered, nil
}

// ListInstances returns the recipe_instances rows for the tenant.
func (s *Service) ListInstances(ctx context.Context, tenantID string) ([]domain.RecipeInstance, error) {
	return s.store.List(ctx, tenantID)
}

// PreviewResult is the wire shape of POST /v1/recipes/{key}/preview.
// `objects` lists what an install creates: the meters, and each plan with
// its prices. `warnings` is a slot for non-fatal conditions. It is always
// empty today. The field stays in the response, so the contract is stable
// when a warning is added.
type PreviewResult struct {
	Key      string         `json:"key"`
	Version  string         `json:"version"`
	Objects  PreviewObjects `json:"objects"`
	Warnings []string       `json:"warnings"`
}

// PreviewObjects is what an install creates. Empty arrays are written (no
// `omitempty`), so the picker UI loops over them without null checks. An
// install reuses a meter that already exists with the same event_name, and
// the preview lists it either way.
type PreviewObjects struct {
	Meters []domain.RecipeMeter `json:"meters"`
	Plans  []domain.RecipePlan  `json:"plans"`
}

// Preview renders a recipe with the caller's providers and overrides, and
// returns the objects an install would create. It runs in memory, with no
// database writes and no transactions. It is cheap enough to call on every
// keystroke in the override form.
func (s *Service) Preview(_ context.Context, recipeKey string, providers []string, overrides map[string]any) (PreviewResult, error) {
	rendered, _, err := s.render(recipeKey, providers, overrides)
	if err != nil {
		return PreviewResult{}, err
	}
	return previewResultFrom(rendered), nil
}

// render looks up the recipe, keeps the providers named and renders it with
// the overrides. It also returns the recipe with those providers as listed:
// its prices at list rates.
func (s *Service) render(recipeKey string, providers []string, overrides map[string]any) (domain.Recipe, domain.Recipe, error) {
	r, ok := s.registry.Get(recipeKey)
	if !ok {
		return domain.Recipe{}, domain.Recipe{}, errs.ErrNotFound
	}
	chosen, err := chooseProviders(r, providers)
	if err != nil {
		return domain.Recipe{}, domain.Recipe{}, errs.Invalid("providers", err.Error())
	}
	rendered, err := renderRecipe(chosen, overrides)
	if err != nil {
		return domain.Recipe{}, domain.Recipe{}, errs.Invalid("overrides", err.Error())
	}
	return rendered, chosen, nil
}

// installKeys is the recipe's key, then the keys of the lists it replaces:
// an install under any of them is its install.
func installKeys(r domain.Recipe) []string {
	return append([]string{r.Key}, r.Replaces...)
}

// previewResultFrom converts a rendered domain.Recipe into the public
// preview wire shape. Slices default to non-nil, so the JSON encoder writes
// `[]` rather than `null`, and the picker UI maps them without checks.
func previewResultFrom(r domain.Recipe) PreviewResult {
	out := PreviewResult{
		Key:      r.Key,
		Version:  r.Version,
		Objects:  PreviewObjects{Meters: r.Meters, Plans: make([]domain.RecipePlan, 0, len(r.Plans))},
		Warnings: []string{},
	}
	if out.Objects.Meters == nil {
		out.Objects.Meters = []domain.RecipeMeter{}
	}
	for _, p := range r.Plans {
		if p.Prices == nil {
			p.Prices = []domain.RecipePrice{}
		}
		out.Objects.Plans = append(out.Objects.Plans, p)
	}
	return out
}

// InstantiateOptions holds the one-off options for Instantiate:
//   - CreatedBy is the ID of the API key or dashboard user that installed
//     the recipe, recorded on recipe_instances.created_by;
//   - DefaultForNewCustomers gives the recipe's plan the default role, taken
//     from the plan that has it;
//   - Providers names the provider blocks whose prices the plan takes; none
//     named takes them all.
type InstantiateOptions struct {
	CreatedBy              string
	DefaultForNewCustomers bool
	Providers              []string
}

// Instantiate applies a recipe for tenantID in one transaction, in this
// order: meters, each plan with its prices and its record, the default role
// when asked (with an audit row for the plan that lost it), the provider
// costs, the instance row, then the audit row. Any failure rolls back all
// of it, so partial state never reaches the tenant. It creates only the
// catalog (ADR-130 §15), and saves costs as saveListCostsTx does. Apply is an
// idempotent event (ADR-085). A second call on an installed recipe is a
// no-op that returns the existing instance. It never answers 409, and
// never creates a second plan.
func (s *Service) Instantiate(
	ctx context.Context,
	tenantID, recipeKey string,
	overrides map[string]any,
	opts InstantiateOptions,
) (domain.RecipeInstance, error) {
	rendered, r, err := s.render(recipeKey, opts.Providers, overrides)
	if err != nil {
		return domain.RecipeInstance{}, err
	}
	markup, err := markupChosen(r, overrides)
	if err != nil {
		return domain.RecipeInstance{}, errs.Invalid("overrides", err.Error())
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.RecipeInstance{}, err
	}
	defer postgres.Rollback(tx)

	// Idempotency: a recipe is an instantiation event, applied once. If the
	// badge (the install record) exists, apply is a no-op that returns the
	// existing instance unchanged. It writes no audit row, on purpose.
	// Nothing was installed on this call, so a row would record a change
	// that never happened. ADR-090 rules out that class of fabricated
	// record. The first apply's row is the true record.
	//
	// Everything the badge recorded is still present. Plans are ON DELETE
	// RESTRICT with no hard delete, and meters are shared reference data.
	// So there is nothing to create again, and a double submit never makes
	// a second plan: the badge is the idempotency gate. The badge is scoped
	// to the mode, like the objects it records. RLS partitions this read by
	// app.livemode, so a test-mode install never gates a live-mode one.
	// So a second install of this list is not installed again: the first
	// install is returned. An install of a list this one replaces counts as
	// its install too, and is returned the same way. A newer version of a
	// list reaches an installed plan through update-prices (ApplyUpdate),
	// never through a second install.
	for _, key := range installKeys(r) {
		existing, err := s.store.GetByKeyTx(ctx, tx, tenantID, key)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return domain.RecipeInstance{}, err
		}
		// Declare the no-op to the audit-coverage detector. This request is a
		// mutating POST that answers 201 having changed nothing. Without the
		// declaration, an observer at the transport cannot tell it from an
		// install that forgot its audit row. Every re-apply would then be
		// reported as an uncovered mutation.
		audit.MarkSkip(ctx)
		return existing, nil
	}

	objs := domain.CreatedObjects{}
	meterIDByKey, err := s.metersTx(ctx, tx, tenantID, rendered.Meters)
	if err != nil {
		return domain.RecipeInstance{}, err
	}
	for _, m := range rendered.Meters {
		objs.MeterIDs = append(objs.MeterIDs, meterIDByKey[m.EventName])
	}

	// Plan: create a fresh plan, and never adopt an existing plan by code
	// (ADR-085). The plan is created with its prices, so a silent $0 bill
	// from an unwired price cannot happen. There is also no question of
	// whether an existing plan matches. The operator owns the plan once it
	// exists. The recipe never reuses one, and changes another plan only to
	// take the default role from it (DefaultForNewCustomers). On a code
	// collision, with an earlier recipe's plan or another plan, the new plan
	// gets a unique code (`_2`, `_3`, …). The existing plan is never
	// renamed. The plan's currency is the recipe's, and its prices take it.
	codes, err := s.pricing.PlanCodesTx(ctx, tx)
	if err != nil {
		return domain.RecipeInstance{}, fmt.Errorf("read plan codes: %w", err)
	}
	takenCodes := make(map[string]bool, len(codes))
	for _, code := range codes {
		takenCodes[code] = true
	}
	for _, p := range rendered.Plans {
		p.Code = freePlanCode(p.Code, takenCodes)
		takenCodes[p.Code] = true
		created, prices, err := s.createPlanTx(ctx, tx, tenantID, recipeKey, rendered.Version, p, markup, meterIDByKey, opts.DefaultForNewCustomers)
		if err != nil {
			return domain.RecipeInstance{}, err
		}
		objs.PlanIDs = append(objs.PlanIDs, created.ID)
		for _, cp := range prices {
			objs.PriceIDs = append(objs.PriceIDs, cp.ID)
		}
	}

	// Costs: the list's rates without the markup, for the providers taken,
	// so the margin report has a cost for each direct Anthropic or OpenAI
	// call. A list holds one plan (parseRecipe).
	costIDs, markedCostIDs, err := s.saveListCostsTx(ctx, tx, tenantID, r.Plans[0].Prices)
	if err != nil {
		return domain.RecipeInstance{}, fmt.Errorf("provider costs: %w", err)
	}

	inst, err := s.store.CreateTx(ctx, tx, domain.RecipeInstance{
		TenantID:       tenantID,
		RecipeKey:      recipeKey,
		RecipeVersion:  rendered.Version,
		Overrides:      copyOverrides(r, overrides),
		CreatedObjects: objs,
		CreatedBy:      opts.CreatedBy,
	})
	if err != nil {
		return domain.RecipeInstance{}, err
	}

	// The audit row goes on the coordinator transaction (ADR-090), so the
	// installed objects and the record of what was installed commit or roll
	// back together. Only the path that installed something writes it. The
	// idempotent no-op above returns before here.
	if err := s.emitInstantiated(ctx, tx, rendered, inst, costIDs, markedCostIDs, opts.DefaultForNewCustomers); err != nil {
		return domain.RecipeInstance{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.RecipeInstance{}, err
	}
	return inst, nil
}

// PlanOptions holds the one-off options for CreatePlan:
//   - Providers names the provider blocks whose prices the plan takes; nil
//     takes them all, and an empty list is refused;
//   - DefaultForNewCustomers gives the plan the default role, taken from the
//     plan that has it.
type PlanOptions struct {
	Providers              []string
	DefaultForNewCustomers bool
}

// CreatedPlan is the POST /v1/recipes/{key}/plans answer, in the shape POST
// /v1/plans answers (PlanDetail): the plan, its prices, whether it is used,
// which a new plan is not, and the price list that made it.
type CreatedPlan struct {
	domain.Plan
	Prices    []domain.PlanPrice    `json:"prices"`
	Used      bool                  `json:"used"`
	PriceList *domain.PlanPriceList `json:"price_list"`
}

// CreatePlan makes one more plan from the list recipeKey, at the name, code,
// currency and markup the overrides choose, in one transaction: the meters,
// the plan with its prices and its record, the default role when asked,
// the list's provider costs as Instantiate saves them, and the audit rows:
// the plan's, and the row of a plan that lost the default role. It reads
// and writes no install record, so it works whether or not the list was
// installed. Instantiate picks a free code such as ai_api_pro_2; this
// refuses a taken code, because the person chose it.
func (s *Service) CreatePlan(ctx context.Context, tenantID, recipeKey string, overrides map[string]any, opts PlanOptions) (CreatedPlan, error) {
	if opts.Providers != nil && len(opts.Providers) == 0 {
		return CreatedPlan{}, errs.Invalid("providers", "name at least one provider, or leave providers out to take them all")
	}
	rendered, r, err := s.render(recipeKey, opts.Providers, overrides)
	if err != nil {
		return CreatedPlan{}, err
	}
	markup, err := markupChosen(r, overrides)
	if err != nil {
		return CreatedPlan{}, errs.Invalid("overrides", err.Error())
	}

	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return CreatedPlan{}, err
	}
	defer postgres.Rollback(tx)

	meterIDs, err := s.metersTx(ctx, tx, tenantID, rendered.Meters)
	if err != nil {
		return CreatedPlan{}, err
	}
	// A list holds one plan (parseRecipe).
	p := rendered.Plans[0]
	created, prices, err := s.createPlanTx(ctx, tx, tenantID, recipeKey, rendered.Version, p, markup, meterIDs, opts.DefaultForNewCustomers)
	if err != nil {
		return CreatedPlan{}, err
	}
	costIDs, markedCostIDs, err := s.saveListCostsTx(ctx, tx, tenantID, r.Plans[0].Prices)
	if err != nil {
		return CreatedPlan{}, fmt.Errorf("provider costs: %w", err)
	}
	list := &domain.PlanPriceList{Key: recipeKey, Version: rendered.Version, MarkupPercent: markup, Providers: planProviders(p)}
	if s.auditLogger != nil {
		priceIDs := make([]string, 0, len(prices))
		for _, cp := range prices {
			priceIDs = append(priceIDs, cp.ID)
		}
		meta := map[string]any{
			"recipe_key":     recipeKey,
			"recipe_version": rendered.Version,
			"markup_percent": markup.String(),
			"providers":      list.Providers,
			"price_ids":      priceIDs,
		}
		// A meter it made has no audit row of its own, as at install.
		meterIDList := make([]string, 0, len(rendered.Meters))
		for _, m := range rendered.Meters {
			meterIDList = append(meterIDList, meterIDs[m.EventName])
		}
		meta["meter_ids"] = meterIDList
		if len(costIDs) > 0 {
			meta["provider_cost_ids"] = costIDs
		}
		if len(markedCostIDs) > 0 {
			meta["marked_provider_cost_ids"] = markedCostIDs
		}
		if opts.DefaultForNewCustomers {
			meta["default_for_new_customers"] = true
		}
		if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionCreate,
			ResourceType:  "plan",
			ResourceID:    created.ID,
			ResourceLabel: created.Name,
			Metadata:      meta,
		}); err != nil {
			return CreatedPlan{}, fmt.Errorf("audit emission: %w", err)
		}
	}
	// Read back, so the answer carries the default role when it was given.
	plan, err := s.pricing.GetPlanTx(ctx, tx, created.ID)
	if err != nil {
		return CreatedPlan{}, err
	}
	if err := tx.Commit(); err != nil {
		return CreatedPlan{}, err
	}
	return CreatedPlan{Plan: plan, Prices: prices, PriceList: list}, nil
}

// metersTx returns the id of each of the list's meters, by event name. It
// adopts a meter that already has the event name. Adoption never changes
// the meter, and the prices go on the new plan (ADR-130 §15), so adopting a
// meter that other plans price changes none of their prices. No amount
// depends on its name or unit.
func (s *Service) metersTx(ctx context.Context, tx *sql.Tx, tenantID string, meters []domain.RecipeMeter) (map[string]string, error) {
	ids := make(map[string]string, len(meters))
	for _, m := range meters {
		id, err := s.meterTx(ctx, tx, tenantID, m)
		if err != nil {
			return nil, err
		}
		ids[m.EventName] = id
	}
	return ids, nil
}

// createPlanTx creates the rendered plan p under its code, with its prices
// and its record of the list, version, markup and providers, and gives it
// the default role when makeDefault is set. It returns the plan and its
// prices.
func (s *Service) createPlanTx(ctx context.Context, tx *sql.Tx, tenantID, recipeKey, version string, p domain.RecipePlan, markup decimal.Decimal, meterIDs map[string]string, makeDefault bool) (domain.Plan, []domain.PlanPrice, error) {
	planPrices := make([]domain.PlanPrice, 0, len(p.Prices))
	for _, rp := range p.Prices {
		planPrices = append(planPrices, domain.PlanPrice{
			MeterID:        meterIDs[rp.Meter],
			DimensionMatch: rp.DimensionMatch,
			PriceShape:     rp.PriceShape,
		})
	}
	created, createdPrices, err := s.pricing.CreatePlanWithPricesTx(ctx, tx, tenantID, domain.Plan{
		Code:     p.Code,
		Name:     p.Name,
		Currency: p.Currency,
		Status:   domain.PlanActive,
	}, planPrices)
	if err != nil {
		// The error is returned unwrapped: it names the code itself, and a
		// 409 answers with the error's whole text.
		return domain.Plan{}, nil, err
	}
	written := make(map[string]decimal.Decimal, len(createdPrices))
	for _, cp := range createdPrices {
		written[cp.ID] = cp.UnitAmountCents
	}
	if err := s.store.CreatePlanRecordTx(ctx, tx, domain.RecipePlanRecord{
		PlanID:        created.ID,
		TenantID:      tenantID,
		RecipeKey:     recipeKey,
		RecipeVersion: version,
		MarkupPercent: markup,
		Providers:     planProviders(p),
		WrittenRates:  written,
	}); err != nil {
		return domain.Plan{}, nil, fmt.Errorf("plan %q: record: %w", p.Code, err)
	}
	if makeDefault {
		lost, err := s.pricing.MakeDefaultTx(ctx, tx, created.ID)
		if err != nil {
			return domain.Plan{}, nil, fmt.Errorf("plan %q: default for new customers: %w", p.Code, err)
		}
		if err := s.emitLostDefault(ctx, tx, lost, created.ID); err != nil {
			return domain.Plan{}, nil, err
		}
	}
	return created, createdPrices, nil
}

// emitInstantiated writes the recipe-apply audit row on the coordinator
// transaction.
//
// The wire strings are frozen vocabulary: action "create" (an apply creates
// an install) and resource_type "recipe". resource_id is the recipe key,
// not the instance id. The operator surface addresses the key (GET
// /v1/recipes/{key}, the dashboard's install badge), so it is the id that
// leads to something a person can open. The instance id goes in metadata.
//
// Metadata answers "what did this recipe install?", which nothing else can
// answer once the operator starts editing the objects. It mirrors the
// instance row's created-object ids. Those ids include adopted meters
// (ADR-085), because apply reconnects to an existing meter instead of
// making a copy. So metadata holds the objects this apply wired, which
// answers the question an auditor asks. It also lists the provider costs
// the install saved, and apart from them those it only recorded as the
// list's: like its prices, they get no audit row of their own.
func (s *Service) emitInstantiated(ctx context.Context, tx *sql.Tx, rendered domain.Recipe, inst domain.RecipeInstance, costIDs, markedCostIDs []string, defaultForNewCustomers bool) error {
	if s.auditLogger == nil {
		return nil
	}
	objs := inst.CreatedObjects
	meta := map[string]any{
		"instance_id":    inst.ID,
		"recipe_key":     inst.RecipeKey,
		"recipe_version": inst.RecipeVersion,
	}
	if len(objs.PlanIDs) > 0 {
		meta["plan_ids"] = objs.PlanIDs
	}
	if len(objs.MeterIDs) > 0 {
		meta["meter_ids"] = objs.MeterIDs
	}
	if len(objs.PriceIDs) > 0 {
		meta["price_ids"] = objs.PriceIDs
	}
	if len(markedCostIDs) > 0 {
		meta["marked_provider_cost_ids"] = markedCostIDs
	}
	if len(costIDs) > 0 {
		meta["provider_cost_ids"] = costIDs
	}
	if defaultForNewCustomers {
		meta["default_for_new_customers"] = true
	}
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionCreate,
		ResourceType:  "recipe",
		ResourceID:    inst.RecipeKey,
		ResourceLabel: rendered.Name,
		Metadata:      meta,
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}

// meterTx returns the id of the account's meter with the list meter's event
// name, and creates the meter when there is none.
func (s *Service) meterTx(ctx context.Context, tx *sql.Tx, tenantID string, m domain.RecipeMeter) (string, error) {
	existing, err := s.pricing.GetMeterByEventNameTx(ctx, tx, m.EventName)
	if err == nil {
		return existing.ID, nil
	}
	if !errors.Is(err, errs.ErrNotFound) {
		return "", fmt.Errorf("meter %q: adoption check: %w", m.EventName, err)
	}
	created, err := s.pricing.CreateMeterTx(ctx, tx, tenantID, domain.Meter{EventName: m.EventName, Name: m.Name, Unit: m.Unit})
	if err != nil {
		return "", fmt.Errorf("meter %q: %w", m.EventName, err)
	}
	return created.ID, nil
}

// emitLostDefault writes the audit line of the plan that lost the default
// role to the recipe's plan, as PATCH /v1/plans/{id} writes it. lost is nil
// when no plan had the role.
func (s *Service) emitLostDefault(ctx context.Context, tx *sql.Tx, lost *domain.Plan, movedTo string) error {
	if s.auditLogger == nil || lost == nil {
		return nil
	}
	if err := s.auditLogger.LogInTx(ctx, tx, audit.Entry{
		Action:        domain.AuditActionUpdate,
		ResourceType:  "plan",
		ResourceID:    lost.ID,
		ResourceLabel: lost.Name,
		Metadata:      map[string]any{"default_for_new_customers": false, "default_moved_to": movedTo},
	}); err != nil {
		return fmt.Errorf("audit emission: %w", err)
	}
	return nil
}

// copyOverrides returns a defensive shallow copy of the caller's overrides
// map, so the recipe_instances row cannot be changed through the caller's
// reference after it is saved. A decimal choice is kept as the string of
// its number, such as "12.5" for 12.50 or " 12.50", so it reads back
// exactly and in one form: JSON read into a map gives a float64.
func copyOverrides(r domain.Recipe, in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	for _, ov := range r.Overridable {
		if v, sent := out[ov.Key]; sent && ov.Type == "decimal" {
			// The render already read it, so it reads.
			if d, err := overrideDecimal(ov.Key, v); err == nil {
				out[ov.Key] = d.String()
			}
		}
	}
	return out
}

// freePlanCode returns `desired` if no plan holds it, else the first free
// `<desired>_N` (N≥2). A recipe never adopts an existing plan by code. So a
// collision, with an earlier recipe's plan or another plan, is avoided by
// giving the new plan a unique code, never by renaming the existing plan
// (the Kubernetes generateName pattern). The plan's immutable id is its
// identity. The code is a display slug that no logic reads: subscriptions
// bind by plan id. A concurrent writer that takes the chosen code between
// the read of the codes and the INSERT trips the UNIQUE(tenant_id, code)
// constraint, and the whole transaction rolls back. That is a loud retry,
// never a silent duplicate.
func freePlanCode(desired string, taken map[string]bool) string {
	if !taken[desired] {
		return desired
	}
	for n := 2; ; n++ {
		c := fmt.Sprintf("%s_%d", desired, n)
		if !taken[c] {
			return c
		}
	}
}

// planProviders lists the providers a plan's prices name, in order. A
// recipe names each provider in one plan only, so each plan's record holds
// its own providers.
func planProviders(p domain.RecipePlan) []string {
	var out []string
	for _, price := range p.Prices {
		if !slices.Contains(out, price.Provider) {
			out = append(out, price.Provider)
		}
	}
	return out
}
