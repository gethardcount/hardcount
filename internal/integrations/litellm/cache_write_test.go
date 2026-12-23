package litellm

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	promtest "github.com/prometheus/client_golang/prometheus/testutil"
)

// The litellm-1.83.9-mock-anthropic-*.json records were built by LiteLLM
// 1.83.9's own code against a mock Anthropic endpoint (see
// testdata/capture_mock_anthropic.py): LiteLLM's transformation, cost
// calculation and logging produced them; only the upstream HTTP response is
// mocked. They are not captures from Anthropic itself.
func mockAnthropicRecord(t *testing.T, name string) StandardLoggingPayload {
	t.Helper()
	raw, err := os.ReadFile("testdata/litellm-1.83.9-mock-anthropic-" + name + ".json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var p StandardLoggingPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return p
}

// byRole indexes a call's events by token_type.
func byRole(t *testing.T, evs []ExternalIngest) map[string]ExternalIngest {
	t.Helper()
	out := map[string]ExternalIngest{}
	for _, e := range evs {
		tt, _ := e.Dimensions["token_type"].(string)
		if _, dup := out[tt]; dup {
			t.Fatalf("two events with token_type %q", tt)
		}
		out[tt] = e
	}
	return out
}

func quantities(t *testing.T, evs []ExternalIngest) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for tt, e := range byRole(t, evs) {
		out[tt] = e.Quantity.IntPart()
	}
	return out
}

func sameQuantities(got, want map[string]int64) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			return false
		}
	}
	return true
}

// TestMapPayload_CacheWriteSplit is the flag-2 call: LiteLLM 1.83.9 sends
// prompt_tokens 101,000 for 1,000 fresh input tokens, 40,000 5-minute cache
// writes and 60,000 1-hour cache writes, with the split in
// metadata.usage_object.prompt_tokens_details.cache_creation_token_details.
// Each write lifetime becomes its own event, priced by the price list at 1.25x
// and 2x input, and the input event keeps only the fresh tokens.
// Before the fix the call billed input 101,000 at 1.0x: $0.3105 for a call
// Anthropic charges $0.5205.
// Mutation-verify: drop the write subtraction from input → input 101000.
func TestMapPayload_CacheWriteSplit(t *testing.T) {
	p := mockAnthropicRecord(t, "cache-write-5m-1h")
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]int64{TokenTypeInput: 1000, TokenTypeCacheWrite5m: 40000, TokenTypeCacheWrite1h: 60000, TokenTypeOutput: 500}
	if got := quantities(t, m.Events); !sameQuantities(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for tt, e := range byRole(t, m.Events) {
		if e.IdempotencyKey != p.ID+":"+tt {
			t.Errorf("%s key = %q, want %q", tt, e.IdempotencyKey, p.ID+":"+tt)
		}
		if e.Dimensions["model"] != "claude-sonnet-4.5" {
			t.Errorf("%s model = %v", tt, e.Dimensions["model"])
		}
	}
}

// Cache reads and cache writes split off the same prompt: every token is in
// exactly one event.
func TestMapPayload_CacheWriteSplitWithCacheRead(t *testing.T) {
	five, one := int64(1000), int64(2000)
	p := StandardLoggingPayload{
		ID: "rw1", CallType: "acompletion", EndUser: "cus_x", Model: "anthropic/claude-sonnet-4-5-20250929", CustomLLMProvider: "anthropic",
		Usage: &Usage{
			PromptTokens: 10000, CompletionTokens: 50, CacheReadInputTokens: 2000, CacheCreationInputTokens: 3000,
			PromptTokensDetails: &PromptTokensDetails{CachedTokens: 2000, CacheCreationTokens: 3000,
				CacheCreationTokenDetails: &CacheCreationTokenDetails{Ephemeral5mInputTokens: &five, Ephemeral1hInputTokens: &one}},
		},
	}
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]int64{TokenTypeInput: 5000, TokenTypeCacheRead: 2000, TokenTypeCacheWrite5m: 1000, TokenTypeCacheWrite1h: 2000, TokenTypeOutput: 50}
	if got := quantities(t, m.Events); !sameQuantities(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// Every call has an input event, whose key all records of the call share, even
// when no token of its prompt was fresh. A malformed negative prompt counts as
// 0: written as it is, a key that may only send usage would lose the whole
// call, and any other key would store a correction nobody sent.
// Mutation-verify: emit the input event only above 0 → the first two cases
// lose it; drop max(…, 0) → input -40.
func TestMapPayload_InputEventIsAlwaysThere(t *testing.T) {
	five := int64(3000)
	for name, tc := range map[string]struct {
		usage Usage
		want  map[string]int64
	}{
		"the prompt is all cache writes": {
			Usage{PromptTokens: 3000, CompletionTokens: 5, CacheCreationInputTokens: 3000,
				PromptTokensDetails: &PromptTokensDetails{CacheCreationTokenDetails: &CacheCreationTokenDetails{Ephemeral5mInputTokens: &five}}},
			map[string]int64{TokenTypeInput: 0, TokenTypeCacheWrite5m: 3000, TokenTypeOutput: 5},
		},
		"the prompt is all cache reads": {
			Usage{PromptTokens: 3000, CompletionTokens: 5, CacheReadInputTokens: 3000},
			map[string]int64{TokenTypeInput: 0, TokenTypeCacheRead: 3000, TokenTypeOutput: 5},
		},
		"a negative prompt": {
			Usage{PromptTokens: -40, CompletionTokens: 5},
			map[string]int64{TokenTypeInput: 0, TokenTypeOutput: 5},
		},
	} {
		u := tc.usage
		m, err := MapPayload(StandardLoggingPayload{
			ID: "rw0", CallType: "acompletion", EndUser: "cus_x", Model: "claude-sonnet-4-5", CustomLLMProvider: "anthropic", Usage: &u,
		})
		if err != nil {
			t.Fatalf("%s: map: %v", name, err)
		}
		if got := quantities(t, m.Events); !sameQuantities(got, tc.want) || m.Events[0].IdempotencyKey != "rw0:input" {
			t.Errorf("%s: events = %v, first key %q; want %v, rw0:input first", name, got, m.Events[0].IdempotencyKey, tc.want)
		}
	}
}

// When the split cannot be trusted the call is mapped as before the split
// existed, so no write token is billed at the wrong lifetime's price, and
// the fallback is counted where an operator can see it, not only in a log.
// Mutation-verify: drop the sum check in cacheWriteSplit → sum_mismatch
// splits; stop incrementing the counter → the counter assertions fail.
func TestMapPayload_CacheWriteFallback(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	cases := []struct {
		name   string
		usage  Usage
		reason string
		want   map[string]int64
		openai bool // a GPT-5.6 Sol call, not a Claude one
	}{
		{
			name:   "no split",
			usage:  Usage{PromptTokens: 7296, CompletionTokens: 400, CacheCreationInputTokens: 7277},
			reason: UnsplitNoSplit,
			want:   map[string]int64{TokenTypeInput: 7296, TokenTypeOutput: 400},
		},
		{
			name: "split does not add up",
			usage: Usage{PromptTokens: 101000, CompletionTokens: 500, CacheCreationInputTokens: 100000,
				PromptTokensDetails: &PromptTokensDetails{CacheCreationTokens: 100000, CacheCreationTokenDetails: &CacheCreationTokenDetails{Ephemeral5mInputTokens: i64(30000), Ephemeral1hInputTokens: i64(60000)}}},
			reason: UnsplitSumMismatch,
			want:   map[string]int64{TokenTypeInput: 101000, TokenTypeOutput: 500},
		},
		{
			// The parts add up and fit in the prompt, but one is negative:
			// splitting would bill 10 more tokens at the 1-hour price than
			// were written. Mutation-verify: drop the negative-part check
			// in cacheWriteSplit → a 100,010-token 1h row.
			name: "a negative part",
			usage: Usage{PromptTokens: 101000, CompletionTokens: 500, CacheCreationInputTokens: 100000,
				PromptTokensDetails: &PromptTokensDetails{CacheCreationTokens: 100000, CacheCreationTokenDetails: &CacheCreationTokenDetails{Ephemeral5mInputTokens: i64(-10), Ephemeral1hInputTokens: i64(100010)}}},
			reason: UnsplitSumMismatch,
			want:   map[string]int64{TokenTypeInput: 101000, TokenTypeOutput: 500},
		},
		{
			// Parts that overflow int64 and wrap to the total. Mutation-verify:
			// add each part unchecked in cacheWriteSplit → two rows of
			// 9.2e18 tokens.
			name: "parts that overflow",
			usage: Usage{PromptTokens: 10, CompletionTokens: 5, CacheCreationInputTokens: 1,
				PromptTokensDetails: &PromptTokensDetails{CacheCreationTokens: 1, CacheCreationTokenDetails: &CacheCreationTokenDetails{
					Ephemeral5mInputTokens: i64(math.MaxInt64), Ephemeral1hInputTokens: i64(math.MaxInt64), Ephemeral30mInputTokens: i64(3)}}},
			reason: UnsplitSumMismatch,
			want:   map[string]int64{TokenTypeInput: 10, TokenTypeOutput: 5},
		},
		{
			// LiteLLM 1.83.9 and Chat Completions count OpenAI's writes with
			// no lifetime.
			name:   "OpenAI writes with no lifetime",
			usage:  Usage{PromptTokens: 12_000, CompletionTokens: 500, PromptTokensDetails: &PromptTokensDetails{CachedTokens: 4_000, CacheWriteTokens: 7_000}},
			reason: UnsplitNoSplit,
			want:   map[string]int64{TokenTypeInput: 8_000, TokenTypeCacheRead: 4_000, TokenTypeOutput: 500},
			openai: true,
		},
		{
			name: "writes not inside prompt_tokens",
			usage: Usage{PromptTokens: 19, CompletionTokens: 400, CacheCreationInputTokens: 7277,
				PromptTokensDetails: &PromptTokensDetails{CacheCreationTokenDetails: &CacheCreationTokenDetails{Ephemeral5mInputTokens: i64(7277), Ephemeral1hInputTokens: i64(0)}}},
			reason: UnsplitNotInPrompt,
			want:   map[string]int64{TokenTypeInput: 19, TokenTypeOutput: 400},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := tc.usage
			p := StandardLoggingPayload{ID: "fb-" + strings.ReplaceAll(tc.name, " ", "-"), CallType: "completion", User: "cus_x",
				Model: "claude-3-5-sonnet-20241022", CustomLLMProvider: "anthropic", Usage: &u}
			if tc.openai {
				p.Model, p.CustomLLMProvider = "gpt-5.6-sol", "openai"
			}
			before := promtest.ToFloat64(cacheWriteUnsplit.WithLabelValues(p.CustomLLMProvider, tc.reason))
			m, err := MapPayload(p)
			if err != nil {
				t.Fatalf("map: %v", err)
			}
			if got := quantities(t, m.Events); !sameQuantities(got, tc.want) {
				t.Fatalf("events = %v, want %v (any writes in prompt_tokens inside the input)", got, tc.want)
			}
			if d := promtest.ToFloat64(cacheWriteUnsplit.WithLabelValues(p.CustomLLMProvider, tc.reason)) - before; d != 1 {
				t.Fatalf("hardcount_litellm_cache_write_unsplit_total{%s,%s} moved by %v, want 1", p.CustomLLMProvider, tc.reason, d)
			}
		})
	}
}

// Cache reads that prompt_tokens cannot include are not billed: the whole
// prompt bills as input. Each such call is counted, so an operator can see it.
// Mutation: stop incrementing the counter, and it moves by 0.
func TestMapPayload_CacheReadNotInPrompt(t *testing.T) {
	// A streamed /v1/messages call to Claude on Bedrock, from LiteLLM 1.83.9.
	p := StandardLoggingPayload{ID: "rp", CallType: "anthropic_messages", User: "cus_x",
		Model: "anthropic.claude-sonnet-4-5-20250929-v1:0", CustomLLMProvider: "bedrock",
		Usage: &Usage{PromptTokens: 19, CompletionTokens: 400, CacheReadInputTokens: 5000}}
	count := func() float64 { return promtest.ToFloat64(cacheReadNotInPrompt.WithLabelValues("bedrock")) }
	before := count()
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	want := map[string]int64{TokenTypeInput: 19, TokenTypeOutput: 400}
	if got := quantities(t, m.Events); !sameQuantities(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if d := count() - before; d != 1 {
		t.Errorf("hardcount_litellm_cache_read_not_in_prompt_total{bedrock} moved by %v, want 1", d)
	}
}

func TestMetricProvider_UnknownIsOther(t *testing.T) {
	if metricProvider("evil-é-provider") != "other" {
		t.Fatal("an unknown provider must fold into other")
	}
}

// A LiteLLM response-cache hit reached no provider: it carries the cached
// response's token counts and cost_breakdown's would-have-been cost, and
// LiteLLM's own response_cost is 0. It maps to no events, so nothing is
// billed and no COGS is recorded.
// Mutation-verify: remove the cache_hit check → events with observed cost.
func TestMapPayload_CacheHitSkipped(t *testing.T) {
	p := mockAnthropicRecord(t, "cache-hit")
	if p.CacheHit == nil || !*p.CacheHit || p.CostBreakdown == nil || p.CostBreakdown.TotalCost == 0 {
		t.Fatalf("fixture is not a cache hit with a cost_breakdown: %+v", p)
	}
	m, err := MapPayload(p)
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if len(m.Events) != 0 || m.Skip != SkipCacheHit {
		t.Fatalf("cache hit mapped to %d events (skip %q), want none and SkipCacheHit", len(m.Events), m.Skip)
	}

	// cache_hit null (the split fixture) or false is a real call.
	no := false
	p.CacheHit = &no
	p.ID = "not-a-hit"
	if m, err := MapPayload(p); err != nil || len(m.Events) != 2 || m.Skip != "" {
		t.Fatalf("cache_hit=false: %d events, skip %q, err %v; want input and output", len(m.Events), m.Skip, err)
	}
}

// A failed call is skipped because LiteLLM says it failed, not because its
// token counts happen to be zero, and before the user check, so a failed
// call with no user is skipped, not refused. One that carries tokens or a
// cost, as a stream cut off part-way does, is counted under
// skipped_with_tokens{call_type="failure"}; one with neither is not.
// Mutation-verify: remove the status check → the token-carrying failure
// bills 2 events; move it after the user check → ErrMissingUser; drop the
// count → the counter does not move.
func TestMapPayload_FailureSkipped(t *testing.T) {
	counter := func() float64 { return promtest.ToFloat64(skippedWithTokens.WithLabelValues(string(SkipFailure))) }
	p := mockAnthropicRecord(t, "failure")
	if p.Status != "failure" {
		t.Fatalf("fixture status = %q", p.Status)
	}
	before := counter()
	m, err := MapPayload(p)
	if err != nil || len(m.Events) != 0 || m.Skip != SkipFailure || counter() != before {
		t.Fatalf("failure record: %d events, skip %q, err %v, counter moved %v; want none, SkipFailure, no move", len(m.Events), m.Skip, err, counter()-before)
	}

	withTokens := p
	withTokens.Status = "FAILURE"
	withTokens.PromptTokens, withTokens.CompletionTokens = 1000, 500
	withTokens.Metadata = nil
	before = counter()
	if m, err := MapPayload(withTokens); err != nil || len(m.Events) != 0 || m.Skip != SkipFailure || counter()-before != 1 {
		t.Fatalf("failure carrying 1000/500 tokens: %d events, skip %q, err %v, counter moved %v; want none and 1", len(m.Events), m.Skip, err, counter()-before)
	}

	withCost := p
	withCost.ResponseCost = 0.000006
	before = counter()
	if m, err := MapPayload(withCost); err != nil || m.Skip != SkipFailure || counter()-before != 1 {
		t.Fatalf("failure with a cost and no tokens: skip %q, err %v, counter moved %v; want SkipFailure and 1", m.Skip, err, counter()-before)
	}

	anon := withTokens
	anon.User, anon.EndUser = "", ""
	if m, err := MapPayload(anon); err != nil || m.Skip != SkipFailure {
		t.Fatalf("failure with no user: skip %q, err %v; want SkipFailure and no error", m.Skip, err)
	}
}
