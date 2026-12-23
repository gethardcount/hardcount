package litellm

import (
	"encoding/json"
	"math"
	"testing"
)

// payloadWithBreakdown builds a completion with an input and an output half
// (and a cache-read half when cacheRead > 0, with no cache_read_cost).
func payloadWithBreakdown(in, out float64, cacheRead int64) StandardLoggingPayload {
	p := StandardLoggingPayload{
		ID: "call_1", User: "cus_x", Model: "claude-3.5-sonnet",
		CallType: "completion",
		Usage: &Usage{
			PromptTokens: 1000, CompletionTokens: 200,
			PromptTokensDetails: &PromptTokensDetails{CachedTokens: cacheRead},
		},
		CostBreakdown: &CostBreakdown{
			InputCost: in, OutputCost: out, TotalCost: in + out,
		},
	}
	return p
}

func costOf(t *testing.T, evs []ExternalIngest, half string) *int64 {
	t.Helper()
	for _, e := range evs {
		if e.Dimensions["token_type"] == half {
			return e.ObservedCostMicros
		}
	}
	return nil
}

// TestObservedCost_PerHalfOnly is the money assertion behind ADR-079 D4.
// One LiteLLM call fans out to up to five usage events. Stamping a
// whole-call figure on each would multi-count COGS by up to 5x, which is
// precisely why phase 1 stamped nothing. Each half must carry only its own
// side's cost. The cached case is TestObservedCost_CachedCallCountsEachTokenOnce.
func TestObservedCost_PerHalfOnly(t *testing.T) {
	t.Parallel()
	evs, err := mapEvents(payloadWithBreakdown(0.012, 0.045, 0))
	if err != nil {
		t.Fatalf("map: %v", err)
	}

	in := costOf(t, evs, TokenTypeInput)
	if in == nil || *in != 12000 {
		t.Errorf("input half: got %v, want 12000 micros ($0.012)", in)
	}
	out := costOf(t, evs, TokenTypeOutput)
	if out == nil || *out != 45000 {
		t.Errorf("output half: got %v, want 45000 micros ($0.045)", out)
	}
	// And the total across halves must equal the call's total, not a multiple.
	var sum int64
	for _, e := range evs {
		if e.ObservedCostMicros != nil {
			sum += *e.ObservedCostMicros
		}
	}
	if sum != 57000 {
		t.Errorf("summed observed cost = %d micros, want 57000 ($0.057) — "+
			"a larger number means a whole-call figure leaked onto a half", sum)
	}
}

// TestObservedCost_ResponseCostNeverStamped: ResponseCost is a WHOLE-CALL
// figure. It is the obvious fallback when CostBreakdown is absent, and D4
// forbids it for exactly that reason.
func TestObservedCost_ResponseCostNeverStamped(t *testing.T) {
	t.Parallel()
	p := payloadWithBreakdown(0, 0, 0)
	p.CostBreakdown = nil
	p.ResponseCost = 0.057

	evs, err := mapEvents(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	for _, e := range evs {
		if e.ObservedCostMicros != nil {
			t.Errorf("%s: got %d, want nil — ResponseCost is whole-call and must "+
				"fall to rate-table inference, never be stamped per half",
				e.Dimensions["token_type"], *e.ObservedCostMicros)
		}
	}
}

// TestObservedCost_RejectsNonFinite: a NaN cast to int64 is garbage that
// would silently corrupt margin. Falling back to the table is the honest
// answer, so these must produce nil rather than a clamped number.
func TestObservedCost_RejectsNonFinite(t *testing.T) {
	t.Parallel()
	for name, v := range map[string]float64{
		"NaN":      math.NaN(),
		"+Inf":     math.Inf(1),
		"-Inf":     math.Inf(-1),
		"negative": -0.01,
	} {
		t.Run(name, func(t *testing.T) {
			evs, err := mapEvents(payloadWithBreakdown(v, 0.045, 0))
			if err != nil {
				t.Fatalf("map: %v", err)
			}
			if in := costOf(t, evs, TokenTypeInput); in != nil {
				t.Errorf("input half with %s cost: got %d, want nil", name, *in)
			}
			// The healthy half is unaffected — one bad number must not
			// discard the cost we do trust.
			if out := costOf(t, evs, TokenTypeOutput); out == nil || *out != 45000 {
				t.Errorf("output half: got %v, want 45000", out)
			}
		})
	}
}

// TestObservedCost_ZeroIsARealAnswer: a free or fully-credited call costs
// zero. That must be recorded as observed 0, not dropped — otherwise the
// margin card cannot tell "cost was zero" from "we don't know the cost".
func TestObservedCost_ZeroIsARealAnswer(t *testing.T) {
	t.Parallel()
	evs, err := mapEvents(payloadWithBreakdown(0, 0, 0))
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	// One switch, so the dereference sits on the branch where in is known
	// non-nil: staticcheck's SA5011 does not always count t.Fatal as an
	// exit and failed CI on the two-if form.
	switch in := costOf(t, evs, TokenTypeInput); {
	case in == nil:
		t.Fatal("input half: got nil, want an explicit 0 — zero cost is a fact, not an absence")
	case *in != 0:
		t.Errorf("input half: got %d, want 0", *in)
	}
}

// TestObservedCost_EmptyBreakdownIsUnknown: LiteLLM 1.112.0 gives a streamed
// Gemini call its cost in response_cost, and 0 in every part of the
// breakdown. Read as a free call, it made the margin too good. A call that
// was free, with a margin or without, keeps its 0.
// Mutation: drop breakdownMissing from roleCosts, and the output costs 0.
func TestObservedCost_EmptyBreakdownIsUnknown(t *testing.T) {
	t.Parallel()
	stream := proxyRecord(t, "1.112.0/generate-content-stream")
	if stream.ResponseCost == 0 || stream.CostBreakdown == nil {
		t.Fatalf("fixture: want a response_cost and a breakdown, got %v and %v", stream.ResponseCost, stream.CostBreakdown)
	}
	evs, err := mapEvents(stream)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	for _, e := range evs {
		if e.ObservedCostMicros != nil {
			t.Errorf("%s: cost %d, want none", e.Dimensions["token_type"], *e.ObservedCostMicros)
		}
	}

	free := stream
	free.ResponseCost = 0
	withMargin := stream
	b := *stream.CostBreakdown
	b.MarginTotalAmount, b.TotalCost = 0.0005, 0.0005
	withMargin.CostBreakdown, withMargin.ResponseCost = &b, 0.0005
	for name, p := range map[string]StandardLoggingPayload{"free": free, "free with a margin": withMargin} {
		evs, err := mapEvents(p)
		if err != nil {
			t.Fatalf("%s: map: %v", name, err)
		}
		if out := costOf(t, evs, TokenTypeOutput); out == nil || *out != 0 {
			t.Errorf("%s: output cost %v, want 0", name, out)
		}
	}
}

// TestObservedCost_RoundsHalfUp matches the rate-table path's ROUND() in
// internal/usage/postgres.go, so the two cost sources agree at the boundary
// instead of differing by a micro.
func TestObservedCost_RoundsHalfUp(t *testing.T) {
	t.Parallel()
	// 0.0000155 USD = 15.5 micros -> 16
	evs, err := mapEvents(payloadWithBreakdown(0.0000155, 0, 0))
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if in := costOf(t, evs, TokenTypeInput); in == nil || *in != 16 {
		t.Errorf("got %v, want 16 micros (15.5 rounds half UP)", in)
	}
}

// TestObservedCost_AbsentBreakdownFallsToTable pins the no-regression case:
// every pre-existing ingest path sends no CostBreakdown and must keep
// getting rate-table inference.
func TestObservedCost_AbsentBreakdownFallsToTable(t *testing.T) {
	t.Parallel()
	p := payloadWithBreakdown(0, 0, 0)
	p.CostBreakdown = nil

	evs, err := mapEvents(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if len(evs) == 0 {
		t.Fatal("expected events")
	}
	for _, e := range evs {
		if e.ObservedCostMicros != nil {
			t.Errorf("%s: got %d, want nil so the rate table stays in charge",
				e.Dimensions["token_type"], *e.ObservedCostMicros)
		}
	}
}

// cachedAnthropicCall is what LiteLLM 1.83.9 reports for one Anthropic call
// that read 5,000 tokens from the prompt cache and wrote 2,000 to it, with
// 1,000 fresh input tokens and 100 output tokens. The numbers were produced
// by LiteLLM's own cost code (completion_cost with a mocked Anthropic
// response, model claude-sonnet-4-5-20250929, captured from the
// standard_logging_object a callback receives):
//
//   - prompt_tokens is 8,000: LiteLLM adds both cache reads and cache writes
//     to it (llms/anthropic/chat/transformation.py).
//   - input_cost is 0.012 = 1,000 × $3/M + 5,000 × $0.30/M + 2,000 × $3.75/M.
//     LiteLLM's logging spec: cache_read_cost and cache_creation_cost are
//     "reported as a subset of input_cost".
func cachedAnthropicCall() StandardLoggingPayload {
	cacheRead := 0.0015
	return StandardLoggingPayload{
		ID: "chatcmpl-cache", EndUser: "cus_x", Model: "anthropic/claude-sonnet-4-5-20250929",
		CustomLLMProvider: "anthropic", CallType: "acompletion",
		PromptTokens: 8000, CompletionTokens: 100, TotalTokens: 8100,
		Metadata: map[string]any{"usage_object": map[string]any{
			"prompt_tokens": 8000, "completion_tokens": 100, "total_tokens": 8100,
			"prompt_tokens_details":       map[string]any{"cached_tokens": 5000, "cache_creation_tokens": 2000},
			"cache_read_input_tokens":     5000,
			"cache_creation_input_tokens": 2000,
		}},
		ResponseCost: 0.0135,
		CostBreakdown: &CostBreakdown{
			InputCost: 0.012, OutputCost: 0.0015, TotalCost: 0.0135,
			CacheReadCost: &cacheRead,
		},
	}
}

// TestObservedCost_CachedCallCountsEachTokenOnce is the margin bug the
// pre-launch check found. input_cost already holds the cache-read cost, and
// the cache_read event was costed again from the rate table, so cache reads
// were counted twice. Each event must carry the cost of its own tokens:
// input (1,000 fresh + 2,000 cache-write tokens) = input_cost − cache_read_cost,
// cache_read = cache_read_cost, and the three add up to LiteLLM's total.
// Mutation-verify: give the input event the whole input_cost again → red.
func TestObservedCost_CachedCallCountsEachTokenOnce(t *testing.T) {
	t.Parallel()
	evs, err := mapEvents(cachedAnthropicCall())
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]struct{ qty, micros int64 }{
		TokenTypeInput:     {3000, 10500},
		TokenTypeCacheRead: {5000, 1500},
		TokenTypeOutput:    {100, 1500},
	}
	if len(evs) != len(want) {
		t.Fatalf("got %d events, want %d", len(evs), len(want))
	}
	var sum int64
	for _, e := range evs {
		tt, _ := e.Dimensions["token_type"].(string)
		w := want[tt]
		if e.Quantity.IntPart() != w.qty {
			t.Errorf("%s quantity = %s, want %d", tt, e.Quantity, w.qty)
		}
		if e.ObservedCostMicros == nil {
			t.Errorf("%s cost = nil, want %d micros", tt, w.micros)
			continue
		}
		if *e.ObservedCostMicros != w.micros {
			t.Errorf("%s cost = %d, want %d micros", tt, *e.ObservedCostMicros, w.micros)
		}
		sum += *e.ObservedCostMicros
	}
	if sum != 13500 {
		t.Errorf("summed cost = %d micros, want 13500 (LiteLLM's total_cost $0.0135)", sum)
	}
}

// TestObservedCost_CacheReadWithoutItsCostFallsToTable: LiteLLM leaves
// cache_read_cost out when it cannot price cache reads (it reads only the
// Anthropic-style cache_read_input_tokens field, so an OpenAI call with
// prompt_tokens_details.cached_tokens has none) — yet input_cost still holds
// the cached tokens' cost. The input cost cannot be split, so both input
// halves fall to the rate table rather than one of them counting the
// cache reads twice. The output half is unaffected.
func TestObservedCost_CacheReadWithoutItsCostFallsToTable(t *testing.T) {
	t.Parallel()
	p := cachedAnthropicCall()
	p.CostBreakdown.CacheReadCost = nil
	evs, err := mapEvents(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if c := costOf(t, evs, TokenTypeInput); c != nil {
		t.Errorf("input cost = %d, want nil (input_cost includes cache reads it cannot separate)", *c)
	}
	if c := costOf(t, evs, TokenTypeCacheRead); c != nil {
		t.Errorf("cache_read cost = %d, want nil", *c)
	}
	if c := costOf(t, evs, TokenTypeOutput); c == nil || *c != 1500 {
		t.Errorf("output cost = %v, want 1500", c)
	}
}

// costsByRole is each event's observed cost, nil kept as nil.
func costsByRole(t *testing.T, evs []ExternalIngest) map[string]*int64 {
	t.Helper()
	out := map[string]*int64{}
	for tt, e := range byRole(t, evs) {
		out[tt] = e.ObservedCostMicros
	}
	return out
}

// TestObservedCost_CacheWriteSplit5m: for a call with 5-minute writes only,
// LiteLLM's cache_creation_cost is exactly the writes' cost and is part of
// input_cost, so the write event takes it and the input event takes the
// rest. The events add up to LiteLLM's total, and no token is costed twice.
// Mutation-verify: leave cache_creation_cost in the input cost → input
// 153000 and a sum of 313500.
func TestObservedCost_CacheWriteSplit5m(t *testing.T) {
	p := mockAnthropicRecord(t, "cache-write-5m")
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]int64{TokenTypeInput: 3000, TokenTypeCacheWrite5m: 150000, TokenTypeOutput: 7500}
	got := costsByRole(t, m.Events)
	var sum int64
	for tt, w := range want {
		if got[tt] == nil || *got[tt] != w {
			t.Errorf("%s cost = %v, want %d micros", tt, got[tt], w)
			continue
		}
		sum += *got[tt]
	}
	if len(got) != len(want) {
		t.Errorf("events %v, want exactly %v", got, want)
	}
	if sum != 160500 {
		t.Errorf("summed cost = %d micros, want 160500 (LiteLLM's total_cost)", sum)
	}
}

// TestObservedCost_CacheWrite1hFallsToTable: LiteLLM 1.83.9 prices every
// cache write at the 5-minute rate in cache_creation_cost (0.375 for 100,000
// writes here), and its input_cost leaves the 1-hour writes out (0.153), so
// with 1-hour writes neither figure is the provider's cost and the two do
// not even nest. The input and write events fall to the rate table; the
// output cost is unaffected.
func TestObservedCost_CacheWrite1hFallsToTable(t *testing.T) {
	p := mockAnthropicRecord(t, "cache-write-5m-1h")
	if p.CostBreakdown == nil || p.CostBreakdown.CacheCreationCost == nil || *p.CostBreakdown.CacheCreationCost <= p.CostBreakdown.InputCost {
		t.Fatalf("fixture no longer shows LiteLLM's cache_creation_cost above input_cost: %+v", p.CostBreakdown)
	}
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	got := costsByRole(t, m.Events)
	for _, tt := range []string{TokenTypeInput, TokenTypeCacheWrite5m, TokenTypeCacheWrite1h} {
		if c, ok := got[tt]; !ok || c != nil {
			t.Errorf("%s cost = %v (present %v), want nil: the rate table prices it", tt, c, ok)
		}
	}
	if c := got[TokenTypeOutput]; c == nil || *c != 7500 {
		t.Errorf("output cost = %v, want 7500", c)
	}

	// The same when the figures do nest: a model whose 1-hour rate LiteLLM
	// knows prices input_cost right (0.513), yet cache_creation_cost still
	// prices all 100,000 writes at the 5-minute rate (0.375). Subtracting it
	// would cost the input at 0.138 instead of 0.003.
	// Mutation-verify: drop the w1h > 0 condition in roleCosts → stamped.
	p.ID = "nested-1h"
	p.CostBreakdown.InputCost = 0.513
	m, err = MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	got = costsByRole(t, m.Events)
	for _, tt := range []string{TokenTypeInput, TokenTypeCacheWrite5m, TokenTypeCacheWrite1h} {
		if c, ok := got[tt]; !ok || c != nil {
			t.Errorf("nesting figures: %s cost = %v (present %v), want nil", tt, c, ok)
		}
	}
}

// Without cache_creation_cost, input_cost holds write costs it cannot
// separate, so input and the write event fall to the rate table rather
// than input counting the writes again.
func TestObservedCost_CacheWriteWithoutItsCostFallsToTable(t *testing.T) {
	p := mockAnthropicRecord(t, "cache-write-5m")
	p.CostBreakdown.CacheCreationCost = nil
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	got := costsByRole(t, m.Events)
	if c, ok := got[TokenTypeInput]; !ok || c != nil {
		t.Errorf("input cost = %v, want nil", c)
	}
	if c, ok := got[TokenTypeCacheWrite5m]; !ok || c != nil {
		t.Errorf("cache_write_5m cost = %v, want nil", c)
	}
}

// When cache_creation_cost exceeds input_cost (less the reads), the two
// figures do not nest, so neither is the provider's cost: the input event
// AND the 5-minute write event fall to the rate table. Stamping the write
// with LiteLLM's figure while the input is priced from the table would mix
// two sources that do not add up.
// Mutation-verify: drop the `c.input == nil → c.write5m = nil` guard in
// roleCosts → the write row keeps 150000.
func TestObservedCost_CacheWriteNotNestedFallsToTable(t *testing.T) {
	p := mockAnthropicRecord(t, "cache-write-5m")
	p.CostBreakdown.InputCost = 0.1 // below cache_creation_cost (0.15)
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	got := costsByRole(t, m.Events)
	for _, tt := range []string{TokenTypeInput, TokenTypeCacheWrite5m} {
		if c, ok := got[tt]; !ok || c != nil {
			t.Errorf("%s cost = %v (present %v), want nil: the rate table prices it", tt, c, ok)
		}
	}
	if c := got[TokenTypeOutput]; c == nil || *c != 7500 {
		t.Errorf("output cost = %v, want 7500", c)
	}
}

// TestObservedCost_DiscountCountsMarginDoesNot maps two records captured from
// LiteLLM 1.83.9's proxy (testdata/capture_mock_proxy.py, variants discount
// and discount-margin): one /v1/messages call with 1,000 fresh input, 5,000
// cache reads, 40,000 5-minute writes and 500 output tokens, with a 20%
// Anthropic discount, and in the second also a margin of 10% plus $0.0005.
// LiteLLM's parts are the undiscounted prices (their sum, 0.162, is
// original_cost), so each event takes its part times 0.8. Both records stamp
// the same, adding up to the discounted 0.1296 and not to the margin's
// total_cost of 0.14306.
// Mutation-verify: return 1 for parts that add up to original_cost in
// providerCostFactor → input 3000.
func TestObservedCost_DiscountCountsMarginDoesNot(t *testing.T) {
	want := map[string]int64{
		TokenTypeInput: 2400, TokenTypeCacheRead: 1200, TokenTypeCacheWrite5m: 120000, TokenTypeOutput: 6000,
	}
	for _, fixture := range []string{"messages-discount", "messages-discount-margin"} {
		t.Run(fixture, func(t *testing.T) {
			p := proxyRecord(t, fixture)
			if b := p.CostBreakdown; b == nil || b.DiscountPercent != 0.2 {
				t.Fatalf("fixture lost its 20%% discount: %+v", b)
			}
			m, err := MapPayload(p)
			if err != nil {
				t.Fatalf("map: %v", err)
			}
			got := costsByRole(t, m.Events)
			for tt, w := range want {
				if got[tt] == nil || *got[tt] != w {
					t.Errorf("%s cost = %v, want %d micros", tt, got[tt], w)
				}
			}
			if len(got) != len(want) {
				t.Errorf("events %v, want exactly %v", got, want)
			}
		})
	}

	// When the parts are not a provider cost, every event of the call takes
	// the rate table, the output too.
	p := proxyRecord(t, "messages-discount")
	p.CostBreakdown.DiscountPercent = 1.5
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	got := costsByRole(t, m.Events)
	if len(got) != len(want) {
		t.Fatalf("discount 1.5: events %v, want the four of %v", got, want)
	}
	for tt, c := range got {
		if c != nil {
			t.Errorf("discount 1.5: %s cost = %d, want nil: the rate table prices it", tt, *c)
		}
	}
}

// TestProviderCostFactor covers each case of providerCostFactor. The records
// whose parts add up to total_cost are constructed: LiteLLM's
// _adjusted_provider_billed_cost (1.109 and later) logs that shape, and no
// mocked upstream reached it, so no captured record has it.
// Mutation-verify: drop `margin == 0` from the total_cost case → "parts hold
// the margin" cases get 1; drop the range check → "above 1" gets -0.5; drop
// the unchecked return → "additional costs not numbers" with neither fails.
func TestProviderCostFactor(t *testing.T) {
	// Parts 0.1 + 0.05 = 0.15; 20% off is 0.12; a margin of 0.012 on that
	// makes 0.132, and of 0.015 on the full 0.15 makes 0.165.
	cases := []struct {
		name   string
		b      CostBreakdown
		want   float64
		wantOK bool
	}{
		{"no discount, no margin, parts not adding up", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.2, TotalCost: 0.3}, 1, true},
		{"no discount, no margin, additional costs not numbers", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, AdditionalCosts: json.RawMessage(`{"fee": "0.04"}`), TotalCost: 0.15}, 1, true},
		{"parts before the discount", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.15, DiscountPercent: 0.2, TotalCost: 0.12}, 0.8, true},
		{"just inside the tolerance", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.15 + 0.9e-9, DiscountPercent: 0.2, TotalCost: 0.12}, 0.8, true},
		{"just outside the tolerance", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.15 + 1.1e-9, DiscountPercent: 0.2, TotalCost: 0.12}, 0, false},
		{"tool and additional costs counted", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, ToolUsageCost: 0.01, AdditionalCosts: json.RawMessage(`{"azure_model_router_flat_cost": 0.04}`), OriginalCost: 0.2, DiscountPercent: 0.2, TotalCost: 0.16}, 0.8, true},
		{"additional costs not numbers", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, AdditionalCosts: json.RawMessage(`{"fee": "0.04"}`), OriginalCost: 0.15, DiscountPercent: 0.2, TotalCost: 0.12}, 0, false},
		{"a 100% discount", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.15, DiscountPercent: 1, TotalCost: 0}, 0, true},
		{"above 1", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.15, DiscountPercent: 1.5, TotalCost: -0.075}, 0, false},
		{"below 0", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.15, DiscountPercent: -0.2, TotalCost: 0.18}, 0, false},
		{"parts already discounted", CostBreakdown{InputCost: 0.08, OutputCost: 0.04, OriginalCost: 0.15, DiscountPercent: 0.2, TotalCost: 0.12}, 1, true},
		{"discount, parts hold the margin", CostBreakdown{InputCost: 0.088, OutputCost: 0.044, OriginalCost: 0.15, DiscountPercent: 0.2, MarginTotalAmount: 0.012, TotalCost: 0.132}, 0, false},
		{"discount, parts add up to neither", CostBreakdown{InputCost: 0.1, OutputCost: 0.01, OriginalCost: 0.15, DiscountPercent: 0.2, TotalCost: 0.12}, 0, false},
		{"margin, parts before it", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, OriginalCost: 0.15, MarginTotalAmount: 0.015, TotalCost: 0.165}, 1, true},
		{"margin, parts hold it", CostBreakdown{InputCost: 0.11, OutputCost: 0.055, OriginalCost: 0.15, MarginTotalAmount: 0.015, TotalCost: 0.165}, 0, false},
		{"margin, parts add up to neither", CostBreakdown{InputCost: 0.1, OutputCost: 0.05, AdditionalCosts: json.RawMessage(`{"failed_attempts_cost": 0.03}`), OriginalCost: 0.15, MarginTotalAmount: 0.015, TotalCost: 0.195}, 1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := providerCostFactor(&c.b)
			if ok != c.wantOK || (ok && math.Abs(got-c.want) > 1e-12) {
				t.Errorf("providerCostFactor = %v, %v; want %v, %v", got, ok, c.want, c.wantOK)
			}
		})
	}

	// A field that is not a number decodes, and makes the parts unusable.
	for _, field := range []string{"discount_percent", "margin_total_amount", "original_cost"} {
		var b CostBreakdown
		raw := `{"input_cost": 0.1, "output_cost": 0.05, "original_cost": 0.15, "margin_total_amount": 0.015, "total_cost": 0.165, "` + field + `": true}`
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			t.Fatalf("a non-number %s failed the record: %v", field, err)
		}
		if got, ok := providerCostFactor(&b); ok {
			t.Errorf("non-number %s: factor %v, want not usable", field, got)
		}
	}
}
