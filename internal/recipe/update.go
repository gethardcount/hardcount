package recipe

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CostWriter is the part of the provider cost store the recipe service
// needs, on the caller's transaction: reading the account's costs, and
// saving the rate a price list gives one.
type CostWriter interface {
	// ProviderCostRatesTx returns the costs the transaction sees, each with
	// the rate a list last wrote for it.
	ProviderCostRatesTx(ctx context.Context, tx *sql.Tx) ([]domain.ProviderCostRate, error)
	// SaveListCostTx saves c as the cost and as the rate the list last
	// wrote, while the cost is still as read in before (nil: none), and
	// reports whether it did.
	SaveListCostTx(ctx context.Context, tx *sql.Tx, tenantID string, c domain.ProviderCostRate, before *domain.ProviderCostRate) (domain.ProviderCostRate, bool, error)
}

// The kinds of a line in the preview. A change is what updating the plan
// would write; a line left alone is only listed.
const (
	// kindAdd: the list has a price or cost the plan or account lacks.
	kindAdd = "add"
	// kindRate: the list's rate differs, and the rate now is the one the
	// list last wrote.
	kindRate = "rate"
	// kindEdited: a person changed the rate the list last wrote.
	kindEdited = "edited"
	// kindSetByHand: no rate the list wrote is on record for this price or
	// cost. A person set it, or an old plan's history did not show the
	// rate (migration 00288).
	kindSetByHand = "set_by_hand"
	// kindRemoved: a person removed this price.
	kindRemoved = "removed"
	// kindGoneFromList: the list wrote this price and no longer has it.
	kindGoneFromList = "gone_from_list"
	// kindProviderNotTaken: the price is the list's price of a provider not
	// taken.
	kindProviderNotTaken = "provider_not_taken"
	// kindTies: adding the list's price would tie with another price of the
	// plan (409 price_conflict on a hand add).
	kindTies = "ties"
)

// listCosts skips a price whose context_tier starts with longTierPrefix: a
// provider cost has no context_tier, so the price for short prompts, which
// most calls pay, stands for it. (OpenAI's short prices name no
// context_tier; Claude Haiku 5.5's name prompt_up_to_100k.)
const (
	contextTierLabel = "context_tier"
	longTierPrefix   = "prompt_over_"
)

// UpdatePreview is the answer of POST /v1/plans/{id}/update-prices/preview:
// what updating the plan from its price list would change, and what it
// leaves alone. Prices are compared at the markup; costs are the list's
// rates without it, in USD.
type UpdatePreview struct {
	PlanID string `json:"plan_id"`
	// From is the list and version the plan last took, as its record names
	// them: a plan made before ai_models names the list it was made from.
	From ListVersion `json:"from"`
	// To is the list the plan would take now.
	To                ListVersion     `json:"to"`
	MarkupPercentFrom decimal.Decimal `json:"markup_percent_from"`
	MarkupPercent     decimal.Decimal `json:"markup_percent"`
	ProvidersFrom     []string        `json:"providers_from"`
	Providers         []string        `json:"providers"`
	// Effective is when the price changes would count: now on a plan no
	// customer has used, next_period on a used one. An update applied on a
	// used plan with effective from_now answers from_now.
	Effective string       `json:"effective"`
	Prices    PriceUpdates `json:"prices"`
	Costs     CostUpdates  `json:"costs"`
	// UpToDate is true when updating would write nothing. It is false when
	// a line changes, when the list version, markup or providers are not
	// the plan's, or when a price or cost is at the list's rate with no
	// record that the list wrote it. No line shows the last case: updating
	// records it, so the next list change updates that price or cost.
	UpToDate bool `json:"up_to_date"`
	// Fingerprint is a hash of everything above: two previews with the same
	// fingerprint list the same lines.
	Fingerprint string `json:"fingerprint"`
}

// ListVersion names a price list at a version.
type ListVersion struct {
	Key     string `json:"key"`
	Version string `json:"version"`
}

// PriceUpdates are the plan's price lines: those updating the plan would
// write, and those it would leave alone.
type PriceUpdates struct {
	Changes   []PriceLine `json:"changes"`
	LeftAlone []PriceLine `json:"left_alone"`
}

// PriceLine is one price of the preview.
type PriceLine struct {
	Kind string `json:"kind"`
	// PriceID is the plan's price, empty for a price the plan never had.
	PriceID        string            `json:"price_id,omitempty"`
	MeterID        string            `json:"meter_id"`
	Provider       string            `json:"provider,omitempty"`
	DimensionMatch map[string]string `json:"dimension_match"`
	// UnitAmountCents is the plan's rate from now on, unset when it has
	// none.
	UnitAmountCents *decimal.Decimal `json:"unit_amount_cents,omitempty"`
	// ListUnitAmountCents is the list's rate at the markup, unset when the
	// list has no rate for this price.
	ListUnitAmountCents *decimal.Decimal `json:"list_unit_amount_cents,omitempty"`
	// TiesWith is the plan's price that a ties line would tie with.
	TiesWith string `json:"ties_with,omitempty"`
	// eventName is the event name of the list's meter, so an add on a meter
	// the account lacks can create it.
	eventName string
}

// CostUpdates are the account's provider cost lines: those updating the
// plan would write, and those it would leave alone.
type CostUpdates struct {
	Changes   []CostLine `json:"changes"`
	LeftAlone []CostLine `json:"left_alone"`
}

// CostLine is one provider cost of the preview, in US cents per token.
type CostLine struct {
	Kind      string `json:"kind"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	TokenType string `json:"token_type"`
	// UnitCostCents is the account's cost now, unset when it has none.
	UnitCostCents     *decimal.Decimal `json:"unit_cost_cents,omitempty"`
	ListUnitCostCents decimal.Decimal  `json:"list_unit_cost_cents"`
}

// UpdateOptions are a preview's choices. A choice left unset takes the plan's
// own, from its record.
type UpdateOptions struct {
	MarkupPercent *decimal.Decimal
	// Providers names the provider blocks to take; nil takes the plan's.
	Providers []string
}

// PreviewUpdate works out what updating the plan from its price list would
// change, and writes nothing.
func (s *Service) PreviewUpdate(ctx context.Context, tenantID, planID string, opts UpdateOptions) (UpdatePreview, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return UpdatePreview{}, err
	}
	defer postgres.Rollback(tx)
	u, err := s.planUpdateTx(ctx, tx, planID, opts)
	return u.preview, err
}

// planUpdate is an update worked out but not written: the preview a person
// sees, and what else writing it takes.
type planUpdate struct {
	preview UpdatePreview
	// record is the plan's record as read. list is the price list in this
	// release.
	record domain.RecipePlanRecord
	list   domain.Recipe
	// atListRate holds the prices to record, by price id: each is already
	// at the list's rate, but the record does not say the list wrote it.
	atListRate map[string]decimal.Decimal
	// costs are the provider costs to save.
	costs []costWrite
}

// planUpdateTx works the update out on the caller's transaction, and writes
// nothing.
func (s *Service) planUpdateTx(ctx context.Context, tx *sql.Tx, planID string, opts UpdateOptions) (planUpdate, error) {
	if _, err := s.pricing.GetPlanTx(ctx, tx, planID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return planUpdate{}, errs.NotFound("plan")
		}
		return planUpdate{}, err
	}
	rec, err := s.store.GetPlanRecordTx(ctx, tx, planID)
	if errors.Is(err, errs.ErrNotFound) {
		return planUpdate{}, errs.InvalidState("This plan was not made from a price list, so there is nothing to update it from. Change its prices on the plan's page.").WithCode(CodePlanNotFromPriceList)
	}
	if err != nil {
		return planUpdate{}, err
	}
	list, ok := s.registry.ListFor(rec.RecipeKey)
	if !ok {
		return planUpdate{}, errs.InvalidState(fmt.Sprintf("This plan was made from the price list %s, which this release no longer has.", rec.RecipeKey)).WithCode(CodePlanNotFromPriceList)
	}

	markup := rec.MarkupPercent
	if opts.MarkupPercent != nil {
		markup = *opts.MarkupPercent
	}
	if markup.IsNegative() || markup.GreaterThan(maxMarkupPercent) {
		return planUpdate{}, errs.Invalid(markupKey, fmt.Sprintf("must be from 0 to %s", maxMarkupPercent))
	}
	providers := rec.Providers
	if opts.Providers != nil {
		if len(opts.Providers) == 0 {
			return planUpdate{}, errs.Invalid("providers", "name at least one provider, or leave providers out to keep the plan's")
		}
		providers = opts.Providers
	}
	chosen, err := chooseProviders(list, providers)
	if err != nil {
		return planUpdate{}, errs.Invalid("providers", err.Error())
	}
	listPrices, err := markUp(chosen.Plans[0].Prices, markup)
	if err != nil {
		return planUpdate{}, errs.Invalid(markupKey, err.Error())
	}

	meterIDs := make(map[string]string, len(list.Meters))
	for _, m := range list.Meters {
		meter, err := s.pricing.GetMeterByEventNameTx(ctx, tx, m.EventName)
		if errors.Is(err, errs.ErrNotFound) {
			// The account lacks this meter: its prices match none of the
			// plan's, so each is an add.
			continue
		}
		if err != nil {
			return planUpdate{}, fmt.Errorf("meter %q of list %s: %w", m.EventName, list.Key, err)
		}
		meterIDs[m.EventName] = meter.ID
	}
	planPrices, err := s.pricing.LatestPricesTx(ctx, tx, planID)
	if err != nil {
		return planUpdate{}, err
	}
	used, err := s.pricing.PlanUsedTx(ctx, tx, planID)
	if err != nil {
		return planUpdate{}, err
	}
	costs, err := s.costs.ProviderCostRatesTx(ctx, tx)
	if err != nil {
		return planUpdate{}, err
	}

	prices, atListRate := priceUpdates(list.Plans[0].Prices, listPrices, meterIDs, planPrices, rec.WrittenRates)
	costLines, writes := costUpdates(listCosts(chosen.Plans[0].Prices), costs)
	preview := UpdatePreview{
		PlanID:            planID,
		From:              ListVersion{Key: rec.RecipeKey, Version: rec.RecipeVersion},
		To:                ListVersion{Key: list.Key, Version: list.Version},
		MarkupPercentFrom: rec.MarkupPercent,
		MarkupPercent:     markup,
		ProvidersFrom:     rec.Providers,
		Providers:         chosen.Providers,
		Effective:         "now",
		Prices:            prices,
		Costs:             costLines,
	}
	if used {
		preview.Effective = "next_period"
	}
	preview.UpToDate = preview.From == preview.To && preview.MarkupPercentFrom.Equal(preview.MarkupPercent) &&
		slices.Equal(preview.ProvidersFrom, preview.Providers) &&
		len(prices.Changes)+len(atListRate)+len(writes) == 0
	preview.Fingerprint, err = fingerprint(preview)
	if err != nil {
		return planUpdate{}, err
	}
	return planUpdate{preview: preview, record: rec, list: list, atListRate: atListRate, costs: writes}, nil
}

// CodePlanNotFromPriceList is the 409 code of a preview of a plan no price
// list made.
const CodePlanNotFromPriceList = "plan_not_from_price_list"

// priceUpdates sorts each price into a line of the preview, in this order:
// the list's prices in the list's order, then the prices the list wrote and
// no longer has. all is every price of the list, at list rates; taken is
// the prices of the providers taken, at the markup. A price the list has is
// matched to the plan's price of the same meter and labels. A price neither
// the list has nor the list wrote is not listed.
//
// A price at the list's rate has no line. If the record does not say the
// list wrote that rate, the price goes in atListRate, by price id, so the
// update can record it.
func priceUpdates(all, taken []domain.RecipePrice, meterIDs map[string]string, plan []domain.PlanPriceLatest, written map[string]decimal.Decimal) (out PriceUpdates, atListRate map[string]decimal.Decimal) {
	out = PriceUpdates{Changes: []PriceLine{}, LeftAlone: []PriceLine{}}
	atListRate = map[string]decimal.Decimal{}
	onPlan := make(map[string]domain.PlanPriceLatest, len(plan))
	for _, p := range plan {
		onPlan[identityKey(p.MeterID, p.DimensionMatch)] = p
	}
	takenRate := make(map[string]decimal.Decimal, len(taken))
	for _, lp := range taken {
		takenRate[identityKey(meterIDs[lp.Meter], lp.DimensionMatch)] = lp.UnitAmountCents
	}
	inList := make(map[string]bool, len(all))

	for _, lp := range all {
		key := identityKey(meterIDs[lp.Meter], lp.DimensionMatch)
		inList[key] = true
		line := PriceLine{MeterID: meterIDs[lp.Meter], Provider: lp.Provider, DimensionMatch: lp.DimensionMatch, eventName: lp.Meter}
		pp, has := onPlan[key]
		if has {
			line.PriceID = pp.ID
			if !pp.Removed {
				line.UnitAmountCents = ref(pp.UnitAmountCents)
			}
		}
		rate, isTaken := takenRate[key]
		if !isTaken {
			if has && !pp.Removed {
				line.Kind = kindProviderNotTaken
				out.LeftAlone = append(out.LeftAlone, line)
			}
			continue
		}
		line.ListUnitAmountCents = ref(rate)
		w, wrote := written[pp.ID]
		switch {
		case !has:
			if tie := tiesWith(plan, line.MeterID, lp.DimensionMatch); tie != "" {
				line.Kind, line.TiesWith = kindTies, tie
				out.LeftAlone = append(out.LeftAlone, line)
				continue
			}
			line.Kind = kindAdd
			out.Changes = append(out.Changes, line)
		case pp.Removed:
			line.Kind = kindRemoved
			out.LeftAlone = append(out.LeftAlone, line)
		case pp.UnitAmountCents.Equal(rate):
			if !wrote || !w.Equal(rate) {
				atListRate[pp.ID] = rate
			}
		case !wrote:
			line.Kind = kindSetByHand
			out.LeftAlone = append(out.LeftAlone, line)
		case !pp.UnitAmountCents.Equal(w):
			line.Kind = kindEdited
			out.LeftAlone = append(out.LeftAlone, line)
		default:
			line.Kind = kindRate
			out.Changes = append(out.Changes, line)
		}
	}

	for _, pp := range plan {
		if _, wrote := written[pp.ID]; !wrote || pp.Removed || inList[identityKey(pp.MeterID, pp.DimensionMatch)] {
			continue
		}
		out.LeftAlone = append(out.LeftAlone, PriceLine{
			Kind: kindGoneFromList, PriceID: pp.ID, MeterID: pp.MeterID,
			DimensionMatch: pp.DimensionMatch, UnitAmountCents: ref(pp.UnitAmountCents),
		})
	}
	return out, atListRate
}

// tiesWith returns the plan's price that takes part and would tie with a
// new price of these labels on the meter (domain.PricesTie), or "".
func tiesWith(plan []domain.PlanPriceLatest, meterID string, match map[string]string) string {
	for _, p := range plan {
		if !p.Removed && p.MeterID == meterID && domain.PricesTie(p.DimensionMatch, match) && !domain.SameMatch(p.DimensionMatch, match) {
			return p.ID
		}
	}
	return ""
}

// listCost is the provider cost a list's price stands for.
type listCost struct {
	provider, model, tokenType string
	rate                       decimal.Decimal
}

// listCosts returns the costs the prices stand for, in their order: the
// provider block, the model and token_type labels, and the list's rate
// without the markup.
//   - A price for long prompts stands for no cost (longTierPrefix).
//   - A price with no token_type (an embedding model's) stands for the
//     input cost: the LiteLLM mapper sends an embedding call's tokens as
//     input.
func listCosts(prices []domain.RecipePrice) []listCost {
	var out []listCost
	for _, p := range prices {
		if strings.HasPrefix(p.DimensionMatch[contextTierLabel], longTierPrefix) {
			continue
		}
		tokenType := p.DimensionMatch["token_type"]
		if tokenType == "" {
			tokenType = "input"
		}
		out = append(out, listCost{provider: p.Provider, model: p.DimensionMatch["model"], tokenType: tokenType, rate: p.UnitAmountCents})
	}
	return out
}

// costWrite is one cost to save at the list's rate.
type costWrite struct {
	cost domain.ProviderCostRate
	// before is the cost as read, nil when the account has none. Its rate
	// may already be the list's: saving it then only records the list as
	// the one that wrote it.
	before *domain.ProviderCostRate
}

// costUpdates sorts each of the list's costs into a line of the preview,
// against the account's costs. A cost is the list's when its rate is the one
// the list last wrote, or the list's rate now. Any other is a person's, and
// left alone.
//
// writes holds each cost to save, in the list's order: every change, and
// each cost at the list's rate that the list did not write, which has no
// line.
func costUpdates(list []listCost, have []domain.ProviderCostRate) (out CostUpdates, writes []costWrite) {
	out = CostUpdates{Changes: []CostLine{}, LeftAlone: []CostLine{}}
	byKey := make(map[[3]string]domain.ProviderCostRate, len(have))
	for _, c := range have {
		byKey[[3]string{c.Provider, c.Model, c.TokenType}] = c
	}
	for _, lc := range list {
		line := CostLine{Provider: lc.provider, Model: lc.model, TokenType: lc.tokenType, ListUnitCostCents: lc.rate}
		write := costWrite{cost: domain.ProviderCostRate{Provider: lc.provider, Model: lc.model, TokenType: lc.tokenType, UnitCostCents: lc.rate}}
		c, has := byKey[[3]string{lc.provider, lc.model, lc.tokenType}]
		if has {
			line.UnitCostCents = ref(c.UnitCostCents)
			write.before = &c
		}
		listWrote := c.ListUnitCostCents.Valid && c.UnitCostCents.Equal(c.ListUnitCostCents.Decimal)
		switch {
		case !has:
			line.Kind = kindAdd
			out.Changes = append(out.Changes, line)
			writes = append(writes, write)
		case c.UnitCostCents.Equal(lc.rate):
			if !listWrote {
				writes = append(writes, write)
			}
		case !c.ListUnitCostCents.Valid:
			line.Kind = kindSetByHand
			out.LeftAlone = append(out.LeftAlone, line)
		case !listWrote:
			line.Kind = kindEdited
			out.LeftAlone = append(out.LeftAlone, line)
		default:
			line.Kind = kindRate
			out.Changes = append(out.Changes, line)
			writes = append(writes, write)
		}
	}
	return out, writes
}

// saveNewPlanCostsTx saves the costs of a new plan's list prices on the
// caller's transaction, by the rule the update preview lists them with, so
// a person's cost is left alone. It returns the ids of the costs it saved.
// It refuses with 409 concurrent_change when a cost it would save changed
// after it read the costs.
func (s *Service) saveNewPlanCostsTx(ctx context.Context, tx *sql.Tx, tenantID string, prices []domain.RecipePrice) ([]string, error) {
	have, err := s.costs.ProviderCostRatesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	_, writes := costUpdates(listCosts(prices), have)
	saved, err := s.writeCostsTx(ctx, tx, tenantID, writes,
		errs.InvalidState("a provider cost changed while the plan was being made, so nothing was saved; send the request again").WithCode("concurrent_change"))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(saved))
	for _, c := range saved {
		ids = append(ids, c.ID)
	}
	return ids, nil
}

// writeCostsTx saves each cost on the caller's transaction and returns them
// as saved, in the same order. When a cost is no longer as read, it stops
// and returns the error the caller passed as changed. Every request writes
// costs in the list's order, so two requests cannot deadlock on them.
func (s *Service) writeCostsTx(ctx context.Context, tx *sql.Tx, tenantID string, writes []costWrite, changed error) ([]domain.ProviderCostRate, error) {
	out := make([]domain.ProviderCostRate, 0, len(writes))
	for _, w := range writes {
		saved, asRead, err := s.costs.SaveListCostTx(ctx, tx, tenantID, w.cost, w.before)
		if err != nil {
			return nil, err
		}
		if !asRead {
			return nil, changed
		}
		out = append(out, saved)
	}
	return out, nil
}

// identityKey is a price's identity on a plan: its meter and labels.
func identityKey(meterID string, match map[string]string) string {
	var b strings.Builder
	b.WriteString(meterID)
	for _, k := range slices.Sorted(maps.Keys(match)) {
		b.WriteString("\x00" + k + "\x00" + match[k])
	}
	return b.String()
}

// fingerprint hashes the preview without its fingerprint, with map keys in
// order, so the same preview always gives the same hash.
func fingerprint(preview UpdatePreview) (string, error) {
	preview.Fingerprint = ""
	b, err := json.Marshal(preview, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("fingerprint the preview: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func ref(d decimal.Decimal) *decimal.Decimal { return &d }
