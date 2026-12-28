package pricelist

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
)

// pinnedCatalog maps "<key>@<version>" to the SHA-256 of that list's YAML
// bytes. A list's version string is its cache-buster for operators ("is
// this the list my plan was made from?") — but nothing structural forces a bump
// when the YAML moves, and the openai/anthropic catalogs each shipped
// content changes under an unmoved version before this guard existed
// (found by the 2026-07-26 price list review). Editing a list now fails
// this test until you EITHER bump the version and re-pin, or admit the
// content change under the same version is a bug.
//
// To update after a deliberate change: bump `version:` in the YAML, then
// replace the pin with the value from the test's failure message.
//
// Below, a recipe is what releases before 2026-12-23 called a price list.
// MAJOR bumps on 2026-08-05: ADR-112 replaced the dunning block's
// `final_action` key with `final_subscription_action` +
// `final_invoice_action`, and parseList REJECTS the old key by name. A
// recipe pinned at the previous version no longer parses, which is a
// breaking DSL change, not an edit.
// anthropic_style 6.0.0 on 2026-10-22: the new lineup's prices, Haiku 5.5's
// two prompt tiers (rules on context_tier), and Sonnet 5 at $2 / $10. A
// MAJOR bump because an install of 5.0.0 does not get these on re-apply.
// MAJOR bumps on 2026-10-23: the dunning block's max_retries
// and intervals_hours became one list, retry_days, and parseList refuses
// the old keys. The policy a recipe makes retries on the same days.
// Re-pinned under the same versions, unreleased, when only a comment changed.
// MAJOR bumps on 2026-10-24 (anthropic 8.0.0, openai 7.0.0): a meter is named by `event_name`, not `key`, and a pricing rule has
// no `aggregation_mode` (ADR-130 §2). parseList refuses both old keys, so
// a recipe at the previous version no longer parses. Prices are unchanged.
// MAJOR bumps on 2026-10-24 again (anthropic 9.0.0, openai 8.0.0): the price shapes take ADR-130 §3's names, mode per_unit
// and unit_amount_cents, and parseList refuses flat_amount_cents. Prices
// are unchanged.
// MAJOR bumps on 2026-10-26 (anthropic 10.0.0, openai 9.0.0): a recipe holds only meters and plans with their prices (ADR-130
// §15). rating_rules, pricing_rules, dunning and webhook are gone, and
// parseList refuses them. Prices are unchanged; an install no longer
// creates a dunning policy or a webhook endpoint.
// anthropic_style 11.0.0 on 2026-11-23: prices for Claude Fable 5.2 and
// Mythos 5.2. A MAJOR bump because an install of 10.0.0 does not get them on
// re-apply.
// anthropic_style 12.0.0 and openai_style 10.0.0 on 2026-12-01: a meter sums
// its events, so a recipe's meter has no `aggregation`, and parseList
// refuses one. Prices are unchanged.
// anthropic_style 13.0.0 and openai_style 11.0.0 on 2026-12-06: a plan has no
// base fee, so a recipe's plan has no `base_amount_cents`, and parseList
// refuses one. Prices are unchanged.
// anthropic_style 14.0.0 and openai_style 12.0.0 on 2026-12-06: a plan bills
// calendar months, so a recipe's plan has no `billing_interval`, and
// parseList refuses one. Prices are unchanged.
// anthropic_style 14.1.0 and openai_style 12.1.0 on 2026-12-06: the
// descriptions say every recipe takes a markup_percent. A MINOR bump: with
// no markup the prices are unchanged.
// anthropic_style 15.0.0 and openai_style 13.0.0 on 2026-12-07: every price
// bills per unit, so a recipe's price has no `mode`, and parseList refuses
// one. Prices are unchanged.
// ai_models 1.0.0 on 2026-12-08 replaces anthropic_style 15.0.0 and
// openai_style 13.0.0: one plan with a block of each provider's prices,
// their rates unchanged.
// ai_models 2.0.0 on 2026-12-13: OpenAI's pricing page of that day: the
// GPT-6 models, long-prompt prices over 272,000 tokens, cache writes on
// GPT-5.6 and later, two GPT-5.6 rates corrected, and seven models priced
// as gpt-5 or gpt-5.1 before. A MAJOR bump because an install of 1.0.0 does
// not get them on re-apply.
// ai_models 2.1.0 on 2026-12-23: the file holds the list alone. Its plan,
// choices (overridable) and replaced lists are gone, parseList refuses
// those keys, and the description says how to use the list now. A MINOR
// bump: no rate changed.
// ai_models 2.2.0 on 2026-12-28: prices for Claude Opus 5.6 and Sonnet 5.6.
// Not 3.0.0: the two older lists had that version, and a plan made from one
// keeps its version number, so its page would name a version it does not have.
var pinnedCatalog = map[string]string{
	"ai_models@2.2.0": "d5e05f563b64b6f069cb75876a27bcafbe11460defa551ad8c10e72474934304",
}

// TestPriceLists_VersionMovesWithContent asserts every embedded list's
// (version, content-hash) pair matches the pin above, in both directions:
// same version + different bytes = a content change hiding under a stale
// version; a version not in the pin map = a bump that forgot to re-pin.
func TestPriceLists_VersionMovesWithContent(t *testing.T) {
	entries, err := listFS.ReadDir("lists")
	if err != nil {
		t.Fatalf("read embedded lists dir: %v", err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		raw, err := listFS.ReadFile("lists/" + e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		rec, err := parseList(raw)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		sum := sha256.Sum256(raw)
		got := hex.EncodeToString(sum[:])
		pinKey := fmt.Sprintf("%s@%s", rec.Key, rec.Version)
		seen[pinKey] = true

		want, ok := pinnedCatalog[pinKey]
		if !ok {
			t.Errorf("%s: version %s has no pin — add %q: %q to pinnedCatalog (and make sure the version was bumped on purpose)",
				e.Name(), rec.Version, pinKey, got)
			continue
		}
		if want != got {
			t.Errorf("%s: content changed but version is still %s — bump `version:` and re-pin (new hash %s). A moved template under an unmoved version lies to operators about which rates their plan has.",
				e.Name(), rec.Version, got)
		}
	}
	for pinKey := range pinnedCatalog {
		if !seen[pinKey] {
			t.Errorf("pinnedCatalog entry %q matches no embedded list — prune the stale pin", pinKey)
		}
	}
}
