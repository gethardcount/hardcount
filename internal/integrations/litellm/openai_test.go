package litellm

import (
	"testing"

	promtest "github.com/prometheus/client_golang/prometheus/testutil"
)

// openaiCall is a GPT-5.6 Sol Responses call as LiteLLM 1.111.0 logs it:
// prompt_tokens holds the cache reads and the cache writes, and the writes
// are split by lifetime (responses/utils.py). w30m and w12h are nil for a
// record without the split.
func openaiCall(id string, prompt, read int64, w30m, w12h *int64, out int64) StandardLoggingPayload {
	u := &Usage{PromptTokens: prompt, CompletionTokens: out, PromptTokensDetails: &PromptTokensDetails{CachedTokens: read}}
	var writes int64
	for _, w := range []*int64{w30m, w12h} {
		if w != nil {
			writes += *w
		}
	}
	if writes > 0 {
		u.PromptTokensDetails.CacheWriteTokens = writes
		u.PromptTokensDetails.CacheCreationTokens = writes
	}
	if w30m != nil || w12h != nil {
		u.PromptTokensDetails.CacheCreationTokenDetails = &CacheCreationTokenDetails{
			Ephemeral30mInputTokens: w30m, Ephemeral12hInputTokens: w12h,
		}
	}
	return StandardLoggingPayload{
		ID: id, CallType: "aresponses", User: "cus_x",
		Model: "gpt-5.6-sol", CustomLLMProvider: "openai", Usage: u,
	}
}

func ptr(n int64) *int64 { return &n }

// TestMapPayload_OpenAICacheWrites: the prompt-caching guide's example, 12,000
// input tokens of which 4,000 are cache reads and 7,000 writes (3,000 for 30
// minutes, 4,000 for 12 hours). Each lifetime is its own event, the input
// keeps the 1,000 fresh tokens, and the pre-split mapping keeps the writes
// inside input, so a call stored before the upgrade is not billed twice.
func TestMapPayload_OpenAICacheWrites(t *testing.T) {
	m, err := MapPayload(openaiCall("resp_1", 12_000, 4_000, ptr(3_000), ptr(4_000), 500))
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]int64{TokenTypeInput: 1_000, TokenTypeCacheRead: 4_000, TokenTypeCacheWrite30m: 3_000, TokenTypeCacheWrite12h: 4_000, TokenTypeOutput: 500}
	if got := quantities(t, m.Events); !sameQuantities(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	legacy := map[string]int64{TokenTypeInput: 8_000, TokenTypeCacheRead: 4_000, TokenTypeOutput: 500}
	if got := quantities(t, m.Legacy); !sameQuantities(got, legacy) || m.LegacyKey != "resp_1:input" {
		t.Errorf("legacy = %v under %q, want %v under resp_1:input", got, m.LegacyKey, legacy)
	}
	// The write rows' keys end in write_30m and write_12h (keyRole).
	roles := byRole(t, m.Events)
	for tt, key := range map[string]string{TokenTypeCacheWrite30m: "resp_1:write_30m", TokenTypeCacheWrite12h: "resp_1:write_12h"} {
		if got := roles[tt].IdempotencyKey; got != key {
			t.Errorf("%s key = %q, want %q", tt, got, key)
		}
	}
}

// TestMapPayload_OpenAIWritesWithoutFee: OpenAI bills the cache writes of a
// model before GPT-5.6 as input, so they stay in the input event, and no
// fallback is counted. Mutation-verify: split every OpenAI model's writes
// → a cache_write_30m row that no price bills.
func TestMapPayload_OpenAIWritesWithoutFee(t *testing.T) {
	p := openaiCall("resp_4", 12_000, 4_000, ptr(3_000), nil, 500)
	p.Model = "gpt-5.5"
	unsplit := func() (n float64) {
		for _, r := range []string{UnsplitNoSplit, UnsplitSumMismatch, UnsplitNotInPrompt, UnsplitNoCount} {
			n += promtest.ToFloat64(cacheWriteUnsplit.WithLabelValues("openai", r))
		}
		return n
	}
	before := unsplit()
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]int64{TokenTypeInput: 8_000, TokenTypeCacheRead: 4_000, TokenTypeOutput: 500}
	if got := quantities(t, m.Events); !sameQuantities(got, want) || m.Legacy != nil {
		t.Errorf("events = %v (legacy %v), want %v and no legacy", got, m.Legacy, want)
	}
	if d := unsplit() - before; d != 0 {
		t.Errorf("hardcount_litellm_cache_write_unsplit_total{openai} moved by %v, want 0", d)
	}
}

// TestObservedCost_OpenAIWrites: LiteLLM 1.111.0 prices each lifetime at its
// own rate, and input_cost holds the reads and the writes. Writes of one
// lifetime take cache_creation_cost and the input the rest; writes of two
// lifetimes cannot be told apart in it, so they and the input fall to the
// rate table.
func TestObservedCost_OpenAIWrites(t *testing.T) {
	// $5 / 1M input, $0.50 cache read, $6.25 30-minute write, $30 output.
	breakdown := func(write float64) *CostBreakdown {
		read := 0.002
		return &CostBreakdown{InputCost: 0.005 + read + write, OutputCost: 0.015, CacheReadCost: &read, CacheCreationCost: &write}
	}
	p := openaiCall("resp_2", 8_000, 4_000, ptr(3_000), nil, 500)
	p.CostBreakdown = breakdown(0.01875)
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]int64{TokenTypeInput: 5_000, TokenTypeCacheRead: 2_000, TokenTypeCacheWrite30m: 18_750, TokenTypeOutput: 15_000}
	got := costsByRole(t, m.Events)
	for tt, w := range want {
		if got[tt] == nil || *got[tt] != w {
			t.Errorf("one lifetime: %s cost = %v, want %d micros", tt, got[tt], w)
		}
	}

	p = openaiCall("resp_3", 12_000, 4_000, ptr(3_000), ptr(4_000), 500)
	p.CostBreakdown = breakdown(0.06875)
	if m, err = MapPayload(p); err != nil {
		t.Fatalf("map: %v", err)
	}
	got = costsByRole(t, m.Events)
	for _, tt := range []string{TokenTypeInput, TokenTypeCacheWrite30m, TokenTypeCacheWrite12h} {
		if got[tt] != nil {
			t.Errorf("two lifetimes: %s cost = %d, want none (the rate table prices it)", tt, *got[tt])
		}
	}
	if got[TokenTypeCacheRead] == nil || *got[TokenTypeCacheRead] != 2_000 {
		t.Errorf("two lifetimes: cache_read cost = %v, want 2000", got[TokenTypeCacheRead])
	}
}

// TestMapPayload_OpenAIContextTier: a prompt over 272,000 tokens puts every
// event of the call in the long tier, the line LiteLLM draws
// (prompt_tokens > 272,000, reads and writes included). A model without
// long prices gets no context_tier.
func TestMapPayload_OpenAIContextTier(t *testing.T) {
	cases := []struct {
		name, model  string
		prompt, read int64
		w30m         *int64
		want         string
	}{
		{"exactly 272,000", "gpt-5.6-sol", 272_000, 0, nil, ContextTierUpTo272k},
		{"272,001", "gpt-5.6-sol", 272_001, 0, nil, ContextTierOver272k},
		{"prompt over the line, fresh input under", "gpt-5.6-sol", 272_001, 200_000, ptr(72_000), ContextTierOver272k},
		{"GPT-6", "gpt-6.2-sol-2026-11-20", 300_000, 0, nil, ContextTierOver272k},
		{"no long prices", "gpt-5.2", 300_000, 0, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := openaiCall("r", tc.prompt, tc.read, tc.w30m, nil, 500)
			p.Model = tc.model
			m, err := MapPayload(p)
			if err != nil {
				t.Fatalf("map: %v", err)
			}
			for _, e := range m.Events {
				if got, _ := e.Dimensions[DimContextTier].(string); got != tc.want {
					t.Errorf("%s: context_tier = %q, want %q", e.Dimensions["token_type"], got, tc.want)
				}
			}
		})
	}
}
