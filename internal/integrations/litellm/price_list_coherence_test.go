package litellm

import (
	"strings"
	"testing"
)

// noCachePublished lists model families whose provider publishes NO
// cached-input price (verified against the official model pages
// 2026-07-26): OpenAI's pro-tier reasoning models follow that pattern, and
// gpt-4-turbo / gpt-3.5-turbo predate prompt caching entirely. For these,
// a cache_read price in the price list would carry an invented rate — so the
// coherence requirement drops to input+output. If a provider starts publishing a
// cached price for one of these, remove it here and the test will demand
// the price in the price list.
var noCachePublished = map[string]bool{
	"gpt-4-turbo":   true,
	"gpt-3.5-turbo": true,
	"o1-pro":        true,
	"o3-pro":        true,
	"gpt-5.2-pro":   true,
	"gpt-5.4-pro":   true,
	"gpt-5.5-pro":   true,
}

// TestModelFamilies_EveryModelPricedByAList pins mapper↔price list coherence
// on BOTH axes: every model name the mapper can emit on the `model`
// dimension must have a price for every token_type the mapper can
// emit for it (input, output, cache_read, and the cache writes: 5m and 1h
// for Anthropic, 30m and 12h for OpenAI's GPT-5.6 and later) — or traffic
// on that (family, role)
// ingests fine and then silently doesn't bill at cycle close. The original version of this test checked
// only the model axis, which let a family with an input price but no output
// price pass while half its revenue leaked.
//
// A price with no token_type in its dimension_match (the embedding prices)
// is a wildcard: it matches any role, so it covers the family completely.
//
// Direction matters: every model the mapper emits must be in the price list.
// The reverse (the price list has a family the mapper doesn't detect, or a
// role it doesn't emit) is harmless — direct API ingest can still use it.
func TestModelFamilies_EveryModelPricedByAList(t *testing.T) {
	// listRoles reads a provider's prices into model → set of priced
	// "context_tier|token_type" pairs, with an empty part standing for a
	// price that does not name it (a wildcard on that dimension).
	doc := readListDoc(t)
	listRoles := func(provider string) map[string]map[string]bool {
		roles := map[string]map[string]bool{}
		for _, r := range doc.prices(provider) {
			m := r.DimensionMatch["model"]
			if m == "" {
				continue
			}
			if roles[m] == nil {
				roles[m] = map[string]bool{}
			}
			roles[m][r.DimensionMatch[DimContextTier]+"|"+r.DimensionMatch["token_type"]] = true
		}
		return roles
	}

	anthropic := listRoles("anthropic")
	openai := listRoles("openai")

	// The roles MapPayload can emit — keep in sync with the TokenType*
	// constants and the emission sites in mapper.go.
	mapperRoles := []string{TokenTypeInput, TokenTypeOutput, TokenTypeCacheRead}
	anthropicWriteRoles := []string{TokenTypeCacheWrite5m, TokenTypeCacheWrite1h}
	openaiWriteRoles := []string{TokenTypeCacheWrite30m, TokenTypeCacheWrite12h}

	for _, f := range modelFamilies {
		var roles map[string]map[string]bool
		var where string
		familyRoles := mapperRoles
		switch {
		case strings.HasPrefix(f.priceListModel, "claude-"):
			roles, where = anthropic, "ai_models.yaml's anthropic block"
			familyRoles = append(append([]string{}, mapperRoles...), anthropicWriteRoles...)
		case strings.HasPrefix(f.priceListModel, "gpt-"),
			strings.HasPrefix(f.priceListModel, "o1"),
			strings.HasPrefix(f.priceListModel, "o3"),
			strings.HasPrefix(f.priceListModel, "o4"),
			strings.HasPrefix(f.priceListModel, "text-embedding-"),
			f.priceListModel == "chat-latest":
			roles, where = openai, "ai_models.yaml's openai block"
			if openaiWriteFee[f.priceListModel] {
				familyRoles = append(append([]string{}, mapperRoles...), openaiWriteRoles...)
			}
		default:
			t.Errorf("model family %q has no price list in this test — extend the switch when adding a provider", f.priceListModel)
			continue
		}
		priced := roles[f.priceListModel]
		if len(priced) == 0 {
			t.Errorf("mapper emits model=%q (id %q) but %s has NO price for it — that traffic ingests and then silently doesn't bill at cycle close", f.priceListModel, f.id, where)
			continue
		}
		// A model priced by prompt length needs, for every role, a price
		// naming its higher tier, which takes a long prompt's events by
		// naming one label more, and a price for short prompts: one naming
		// the lower tier (Claude Haiku 5.5) or no tier (OpenAI's, kept as
		// they were before the tiers). Every other model's prices name no
		// tier.
		tier, tiered := promptTiers[f.priceListModel]
		for key := range priced {
			if named := strings.SplitN(key, "|", 2)[0]; !tiered && named != "" {
				t.Errorf("%s prices model=%q by %s=%q, but the mapper never sets %s for it, so that price never matches", where, f.priceListModel, DimContextTier, named, DimContextTier)
			}
		}
		if priced["|"] {
			continue // wildcard price (no token_type) covers every role
		}
		for _, role := range familyRoles {
			if role == TokenTypeCacheRead && noCachePublished[f.priceListModel] {
				continue
			}
			missing := func(tier string) {
				t.Errorf("mapper can emit (model=%q, %s=%q, token_type=%q) but %s has no price for it — that role's traffic silently doesn't bill at cycle close", f.priceListModel, DimContextTier, tier, role, where)
			}
			if !tiered {
				if !priced["|"+role] {
					missing("")
				}
				continue
			}
			if !priced[tier.upTo+"|"+role] && !priced["|"+role] {
				missing(tier.upTo)
			}
			if !priced[tier.above+"|"+role] {
				missing(tier.above)
			}
		}
	}
}
