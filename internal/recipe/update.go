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
// needs, on the caller's transaction: the account's costs, and saving the
// rate a price list gives one.
type CostWriter interface {
	// ProviderCostRatesTx returns the costs the transaction sees, each with
	// the rate a list last wrote for it.
	ProviderCostRatesTx(ctx context.Context, tx *sql.Tx) ([]domain.ProviderCostRate, error)
	// SaveListCostTx writes a missing cost, or one that is still the
	// list's, and reports whether it wrote. It leaves a person's cost alone.
	SaveListCostTx(ctx context.Context, tx *sql.Tx, tenantID string, c domain.ProviderCostRate) (domain.ProviderCostRate, bool, error)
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

// The cost of a price that names context_tier is the price for prompts up
// to 100,000 tokens: a provider cost has no context_tier, so one of Claude
// Haiku 5.5's two prices stands for both, and this is the one most calls
// pay.
const (
	contextTierLabel = "context_tier"
	costContextTier  = "prompt_up_to_100k"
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
	// customer has used, next_period on a used one.
	Effective string       `json:"effective"`
	Prices    PriceUpdates `json:"prices"`
	Costs     CostUpdates  `json:"costs"`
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
	return s.previewUpdateTx(ctx, tx, planID, opts)
}

// previewUpdateTx is PreviewUpdate on the caller's transaction.
func (s *Service) previewUpdateTx(ctx context.Context, tx *sql.Tx, planID string, opts UpdateOptions) (UpdatePreview, error) {
	if _, err := s.pricing.GetPlanTx(ctx, tx, planID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return UpdatePreview{}, errs.NotFound("plan")
		}
		return UpdatePreview{}, err
	}
	rec, err := s.store.GetPlanRecordTx(ctx, tx, planID)
	if errors.Is(err, errs.ErrNotFound) {
		return UpdatePreview{}, errs.InvalidState("This plan was not made from a price list, so there is nothing to update it from. Change its prices on the plan's page.").WithCode(CodePlanNotFromPriceList)
	}
	if err != nil {
		return UpdatePreview{}, err
	}
	list, ok := s.registry.ListFor(rec.RecipeKey)
	if !ok {
		return UpdatePreview{}, errs.InvalidState(fmt.Sprintf("This plan was made from the price list %s, which this release no longer has.", rec.RecipeKey)).WithCode(CodePlanNotFromPriceList)
	}

	markup := rec.MarkupPercent
	if opts.MarkupPercent != nil {
		markup = *opts.MarkupPercent
	}
	if markup.IsNegative() || markup.GreaterThan(maxMarkupPercent) {
		return UpdatePreview{}, errs.Invalid(markupKey, fmt.Sprintf("must be from 0 to %s", maxMarkupPercent))
	}
	providers := rec.Providers
	if opts.Providers != nil {
		if len(opts.Providers) == 0 {
			return UpdatePreview{}, errs.Invalid("providers", "name at least one provider, or leave providers out to keep the plan's")
		}
		providers = opts.Providers
	}
	chosen, err := chooseProviders(list, providers)
	if err != nil {
		return UpdatePreview{}, errs.Invalid("providers", err.Error())
	}
	listPrices, err := markUp(chosen.Plans[0].Prices, markup)
	if err != nil {
		return UpdatePreview{}, errs.Invalid(markupKey, err.Error())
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
			return UpdatePreview{}, fmt.Errorf("meter %q of list %s: %w", m.EventName, list.Key, err)
		}
		meterIDs[m.EventName] = meter.ID
	}
	planPrices, err := s.pricing.LatestPricesTx(ctx, tx, planID)
	if err != nil {
		return UpdatePreview{}, err
	}
	used, err := s.pricing.PlanUsedTx(ctx, tx, planID)
	if err != nil {
		return UpdatePreview{}, err
	}
	costs, err := s.costs.ProviderCostRatesTx(ctx, tx)
	if err != nil {
		return UpdatePreview{}, err
	}

	preview := UpdatePreview{
		PlanID:            planID,
		From:              ListVersion{Key: rec.RecipeKey, Version: rec.RecipeVersion},
		To:                ListVersion{Key: list.Key, Version: list.Version},
		MarkupPercentFrom: rec.MarkupPercent,
		MarkupPercent:     markup,
		ProvidersFrom:     rec.Providers,
		Providers:         chosen.Providers,
		Effective:         "now",
		Prices:            priceUpdates(list.Plans[0].Prices, listPrices, meterIDs, planPrices, rec.WrittenRates),
		Costs:             costUpdates(listCosts(chosen.Plans[0].Prices), costs),
	}
	if used {
		preview.Effective = "next_period"
	}
	preview.Fingerprint, err = fingerprint(preview)
	if err != nil {
		return UpdatePreview{}, err
	}
	return preview, nil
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
func priceUpdates(all, taken []domain.RecipePrice, meterIDs map[string]string, plan []domain.PlanPriceLatest, written map[string]decimal.Decimal) PriceUpdates {
	out := PriceUpdates{Changes: []PriceLine{}, LeftAlone: []PriceLine{}}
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
		line := PriceLine{MeterID: meterIDs[lp.Meter], Provider: lp.Provider, DimensionMatch: lp.DimensionMatch}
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
			// Nothing differs.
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
	return out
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
//   - A price that names context_tier stands for the cost only for prompts
//     up to 100,000 tokens.
//   - A price with no token_type (an embedding model's) stands for the
//     input cost: the LiteLLM mapper sends an embedding call's tokens as
//     input.
func listCosts(prices []domain.RecipePrice) []listCost {
	var out []listCost
	for _, p := range prices {
		if tier, named := p.DimensionMatch[contextTierLabel]; named && tier != costContextTier {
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

// costUpdates sorts each of the list's costs into a line of the preview,
// against the account's costs. A cost is the list's when its rate equals
// the rate the list last wrote; any other is a person's, and left alone.
func costUpdates(list []listCost, have []domain.ProviderCostRate) CostUpdates {
	out := CostUpdates{Changes: []CostLine{}, LeftAlone: []CostLine{}}
	byKey := make(map[[3]string]domain.ProviderCostRate, len(have))
	for _, c := range have {
		byKey[[3]string{c.Provider, c.Model, c.TokenType}] = c
	}
	for _, lc := range list {
		line := CostLine{Provider: lc.provider, Model: lc.model, TokenType: lc.tokenType, ListUnitCostCents: lc.rate}
		c, has := byKey[[3]string{lc.provider, lc.model, lc.tokenType}]
		if has {
			line.UnitCostCents = ref(c.UnitCostCents)
		}
		switch {
		case !has:
			line.Kind = kindAdd
			out.Changes = append(out.Changes, line)
		case c.UnitCostCents.Equal(lc.rate):
			// Nothing differs.
		case !c.ListUnitCostCents.Valid:
			line.Kind = kindSetByHand
			out.LeftAlone = append(out.LeftAlone, line)
		case !c.UnitCostCents.Equal(c.ListUnitCostCents.Decimal):
			line.Kind = kindEdited
			out.LeftAlone = append(out.LeftAlone, line)
		default:
			line.Kind = kindRate
			out.Changes = append(out.Changes, line)
		}
	}
	return out
}

// saveListCostsTx saves the costs of the prices on the caller's
// transaction, by the rule the preview lists them with: a missing cost is
// added, a cost that is still the list's takes the list's rate, and a
// person's is left alone. It returns the ids of the costs it wrote.
func (s *Service) saveListCostsTx(ctx context.Context, tx *sql.Tx, tenantID string, prices []domain.RecipePrice) ([]string, error) {
	have, err := s.costs.ProviderCostRatesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, line := range costUpdates(listCosts(prices), have).Changes {
		saved, wrote, err := s.costs.SaveListCostTx(ctx, tx, tenantID, domain.ProviderCostRate{
			Provider: line.Provider, Model: line.Model, TokenType: line.TokenType, UnitCostCents: line.ListUnitCostCents,
		})
		if err != nil {
			return nil, err
		}
		if wrote {
			ids = append(ids, saved.ID)
		}
	}
	return ids, nil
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
