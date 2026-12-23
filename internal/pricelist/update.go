package pricelist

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

// CostWriter is the part of the provider cost store this package needs, on
// the caller's transaction.
type CostWriter interface {
	// ProviderCostRatesTx returns the account's costs, each with the rate a
	// list last wrote for it.
	ProviderCostRatesTx(ctx context.Context, tx *sql.Tx) ([]domain.ProviderCostRate, error)
	// SaveListCostTx saves c, and records its rate as written by the list. It
	// returns false, with nothing saved, when the cost is no longer as read
	// in before (nil: there was none).
	SaveListCostTx(ctx context.Context, tx *sql.Tx, tenantID string, c domain.ProviderCostRate, before *domain.ProviderCostRate) (domain.ProviderCostRate, bool, error)
}

// The kinds of a line in the preview. An add or a rate line is a change the
// update writes. Every other kind is only listed.
const (
	// kindAdd: the list has a price or cost the plan or account lacks.
	kindAdd = "add"
	// kindRate: the list's rate differs, and nobody has changed the rate the
	// list last wrote.
	kindRate = "rate"
	// kindEdited: a person changed the rate the list last wrote.
	kindEdited = "edited"
	// kindSetByHand: there is no record that the list wrote this price or
	// cost. A person set it, or the plan is older than the record and its
	// history did not show who set the rate (migration 00288).
	kindSetByHand = "set_by_hand"
	// kindRemoved: a person removed this price.
	kindRemoved = "removed"
	// kindGoneFromList: the list wrote this price and no longer has it.
	kindGoneFromList = "gone_from_list"
	// kindProviderNotTaken: the price is of a provider that is not taken.
	kindProviderNotTaken = "provider_not_taken"
	// kindTies: the list's price would tie with another price of the plan, so
	// adding it would be refused (409 price_conflict).
	kindTies = "ties"
)

// Some models cost more above a prompt size, and their prices differ by
// context_tier. A provider cost has no such label, so listCosts skips the
// prices whose tier starts with longTierPrefix. The price for shorter
// prompts, which most calls pay, stands for the cost.
const (
	contextTierLabel = "context_tier"
	longTierPrefix   = "prompt_over_"
)

// UpdatePreview is the answer of POST /v1/plans/{id}/update-prices/preview:
// what an update from the price list would change, and what it would leave
// alone. Prices include the markup. Costs are the list's rates without it, in
// USD.
type UpdatePreview struct {
	PlanID string `json:"plan_id"`
	// From is the list and version the plan has now.
	From ListVersion `json:"from"`
	// To is the list and version the update would give it.
	To                ListVersion     `json:"to"`
	MarkupPercentFrom decimal.Decimal `json:"markup_percent_from"`
	MarkupPercent     decimal.Decimal `json:"markup_percent"`
	ProvidersFrom     []string        `json:"providers_from"`
	Providers         []string        `json:"providers"`
	// Effective is when the price changes apply: "now" on a never-used plan,
	// "next_period" on a used one. An update applied to a used plan with
	// from_now answers "from_now".
	Effective string       `json:"effective"`
	Prices    PriceUpdates `json:"prices"`
	Costs     CostUpdates  `json:"costs"`
	// UpToDate is true when an update would write nothing. It can be false
	// with no line to show: a price or cost may already be at the list's rate
	// without a record that the list wrote it. The update records that, so
	// the next list change updates it.
	UpToDate bool `json:"up_to_date"`
	// Fingerprint is a hash of everything above. ApplyUpdate takes it, to
	// apply only what the person saw.
	Fingerprint string `json:"fingerprint"`
}

// ListVersion names a price list at a version.
type ListVersion struct {
	Key     string `json:"key"`
	Version string `json:"version"`
}

// PriceUpdates are the price lines: those the update would write, and those
// it would leave alone.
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
	// UnitAmountCents is the plan's rate in the price's latest version, or
	// nil when it has none.
	UnitAmountCents *decimal.Decimal `json:"unit_amount_cents,omitempty"`
	// ListUnitAmountCents is the list's rate with the markup, or nil when the
	// list has none for this price.
	ListUnitAmountCents *decimal.Decimal `json:"list_unit_amount_cents,omitempty"`
	// TiesWith is the plan's price that a ties line would tie with.
	TiesWith string `json:"ties_with,omitempty"`
	// eventName is the meter's event name, so an update can create a meter
	// the account lacks.
	eventName string
}

// CostUpdates are the provider cost lines: those the update would write, and
// those it would leave alone.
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
	// UnitCostCents is the account's cost now, or nil when it has none.
	UnitCostCents     *decimal.Decimal `json:"unit_cost_cents,omitempty"`
	ListUnitCostCents decimal.Decimal  `json:"list_unit_cost_cents"`
}

// UpdateOptions are the choices of an update. One left nil takes the value
// the plan has now.
type UpdateOptions struct {
	MarkupPercent *decimal.Decimal
	Providers     []string
}

// PreviewUpdate returns what updating the plan from its price list would
// change. It writes nothing.
func (s *Service) PreviewUpdate(ctx context.Context, tenantID, planID string, opts UpdateOptions) (UpdatePreview, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return UpdatePreview{}, err
	}
	defer postgres.Rollback(tx)
	u, err := s.planUpdateTx(ctx, tx, planID, opts)
	return u.preview, err
}

// planUpdate is an update worked out and not yet written.
type planUpdate struct {
	preview UpdatePreview
	// record is the plan's record as read, and list is the price list it
	// follows.
	record domain.PlanPriceListRecord
	list   domain.PriceList
	// atListRate holds the prices, by ID, that are already at the list's rate
	// without a record that the list wrote them. The update records them.
	atListRate map[string]decimal.Decimal
	// costs are the provider costs to save.
	costs []costWrite
}

// planUpdateTx works out the update on the caller's transaction. It writes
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
	list, ok := s.registry.Get(rec.ListKey)
	if !ok {
		return planUpdate{}, errs.InvalidState(fmt.Sprintf("This plan was made from the price list %s, which this release no longer has.", rec.ListKey)).WithCode(CodePlanNotFromPriceList)
	}

	markup := rec.MarkupPercent
	if opts.MarkupPercent != nil {
		markup = *opts.MarkupPercent
	}
	providers := rec.Providers
	if opts.Providers != nil {
		providers = opts.Providers
	}
	taken, listPrices, err := takeFromList(list, providers, markup)
	if err != nil {
		return planUpdate{}, err
	}

	meterIDs := make(map[string]string, len(list.Meters))
	for _, m := range list.Meters {
		meter, err := s.pricing.GetMeterByEventNameTx(ctx, tx, m.EventName)
		if errors.Is(err, errs.ErrNotFound) {
			// The account lacks this meter, so its prices are all adds.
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

	prices, atListRate := priceUpdates(list.Prices, listPrices, meterIDs, planPrices, rec.WrittenRates)
	costLines, writes := costUpdates(listCosts(taken.Prices), costs)
	preview := UpdatePreview{
		PlanID:            planID,
		From:              ListVersion{Key: rec.ListKey, Version: rec.ListVersion},
		To:                ListVersion{Key: list.Key, Version: list.Version},
		MarkupPercentFrom: rec.MarkupPercent,
		MarkupPercent:     markup,
		ProvidersFrom:     rec.Providers,
		Providers:         taken.Providers,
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

// CodePlanNotFromPriceList is the 409 code for a plan that no price list
// made, or whose list this release no longer has.
const CodePlanNotFromPriceList = "plan_not_from_price_list"

// priceUpdates compares the list's prices with the plan's, matched by meter
// and labels, and returns the preview's lines: first the list's prices, then
// the plan's prices that the list wrote but no longer has.
//   - all: every price of the list.
//   - taken: the chosen providers' prices, with the markup.
//   - written: the rate the list last wrote for each price, by ID.
//
// Two kinds of price get no line: one a person added that the list does not
// have, and one already at the list's rate. atListRate holds those of the
// second kind that written lacks or has at another rate, so the update can
// record that rate as the list's.
func priceUpdates(all, taken []domain.PriceListPrice, meterIDs map[string]string, plan []domain.PlanPriceLatest, written map[string]decimal.Decimal) (out PriceUpdates, atListRate map[string]decimal.Decimal) {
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

// tiesWith returns the ID of the plan's price that a new price with these
// labels would tie with (domain.PricesTie), or "".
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

// listCosts returns the provider costs the prices stand for, in their order.
//   - A price for long prompts stands for no cost (longTierPrefix).
//   - A price without a token_type, such as an embedding model's, is the
//     input cost: the LiteLLM adapter sends an embedding call's tokens as
//     input.
func listCosts(prices []domain.PriceListPrice) []listCost {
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
	// before is the cost as read, or nil when the account has none. Its rate
	// may already be the list's; saving it then only records that the list
	// wrote it.
	before *domain.ProviderCostRate
}

// costUpdates compares the list's costs with the account's and returns the
// lines of the preview, and the costs to save. An update changes a cost only
// when its rate is still the one the list last wrote. Any other rate was set
// by a person and is left alone.
//
// writes also has each cost that is already at the list's rate without a
// record that the list wrote it. Such a cost has no line.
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

// saveNewPlanCostsTx saves the provider costs of a new plan's list prices,
// and returns the IDs of those it saved. It leaves a cost a person set alone
// (costUpdates). It returns 409 concurrent_change when a cost changed after
// it was read.
func (s *Service) saveNewPlanCostsTx(ctx context.Context, tx *sql.Tx, tenantID string, prices []domain.PriceListPrice) ([]string, error) {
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

// writeCostsTx saves each cost and returns them as saved, in the same order.
// It returns the error changed when a cost is no longer as it was read. Every
// request saves costs in the list's order, so two of them cannot deadlock.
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

// identityKey joins what makes a price unique on a plan: its meter and
// labels.
func identityKey(meterID string, match map[string]string) string {
	var b strings.Builder
	b.WriteString(meterID)
	for _, k := range slices.Sorted(maps.Keys(match)) {
		b.WriteString("\x00" + k + "\x00" + match[k])
	}
	return b.String()
}

// fingerprint hashes the preview, with map keys in order, so the same preview
// always gives the same hash.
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
