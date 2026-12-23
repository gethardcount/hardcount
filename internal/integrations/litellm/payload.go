// Package litellm turns the call log of a LiteLLM Proxy, a gateway in front
// of LLM providers, into Hardcount usage events. The proxy posts each batch
// of calls to this package's endpoint through its generic_api callback. See
// docs/integrations/litellm.md.
package litellm

import (
	"encoding/json"
	"math"
	"strings"
)

// StandardLoggingPayload is LiteLLM's log record of one call, with only the
// fields Hardcount reads (https://docs.litellm.ai/docs/proxy/logging_spec).
// Unknown fields are ignored, so a new LiteLLM version that adds one still
// works.
type StandardLoggingPayload struct {
	// ID is LiteLLM's id for the call. Each event's idempotency key starts
	// with it (keyPrefix), so a record sent again is not billed again.
	ID string `json:"id"`

	// CallType is LiteLLM's name for the operation, such as "acompletion" or
	// "anthropic_messages". A type in nonTokenCallTypes is not billed.
	CallType string `json:"call_type"`

	// Model is the model LiteLLM called, such as
	// "claude-3-5-sonnet-20241022". lookupFamily finds its name in the price
	// list.
	Model string `json:"model"`

	// CustomLLMProvider is the provider LiteLLM called, such as "anthropic"
	// or "bedrock". It becomes the provider dimension.
	CustomLLMProvider string `json:"custom_llm_provider"`

	// User is the customer's external id in Hardcount, which the caller
	// passes to LiteLLM as user=. Hand-built and older records have it here;
	// callerID also looks in the other places.
	User string `json:"user"`

	// EndUser is where a real LiteLLM proxy puts the same user= value.
	EndUser string `json:"end_user"`

	// Usage holds the token counts of a hand-built record. A real proxy sends
	// them in metadata.usage_object; tokenUsage looks in each place.
	Usage *Usage `json:"usage,omitempty"`

	// PromptTokens, CompletionTokens and TotalTokens are the counts a real
	// proxy sends at the top level. They do not say how many of the
	// prompt tokens were cache reads or writes.
	PromptTokens     int64 `json:"prompt_tokens,omitempty"`
	CompletionTokens int64 `json:"completion_tokens,omitempty"`
	TotalTokens      int64 `json:"total_tokens,omitempty"`

	// Status is "success" or "failure". LiteLLM logs a failed call through
	// the same callback.
	Status string `json:"status,omitempty"`

	// CacheHit is true when LiteLLM answered from its own response cache,
	// which is not the provider's prompt cache. The record still has the full
	// token counts, though the provider charged nothing. Null and false both
	// mean the call reached the provider.
	CacheHit *bool `json:"cache_hit,omitempty"`

	// SavedCacheCost is what a cache hit would have cost. It is never a cost.
	SavedCacheCost float64 `json:"saved_cache_cost,omitempty"`

	// ResponseCost is LiteLLM's cost for the whole call, in dollars. It is
	// logged, but it is never an event's cost: a call has several events, and
	// it would count once on each. roleCosts takes their costs from
	// CostBreakdown.
	ResponseCost float64 `json:"response_cost,omitempty"`

	// CostBreakdown is LiteLLM's cost for each part of the call. It gives the
	// events' provider cost (roleCosts), never what a customer is billed.
	CostBreakdown *CostBreakdown `json:"cost_breakdown,omitempty"`

	// StartTime and EndTime are unix seconds. callTime dates the call from
	// them.
	StartTime float64 `json:"startTime,omitempty"`
	EndTime   float64 `json:"endTime,omitempty"`

	// Metadata holds the caller's metadata and LiteLLM's own. Hardcount reads
	// the customer, the token counts, the request route, team_id and
	// request_tags from it, and stores nothing else.
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Usage is a call's token counts, in the OpenAI shape LiteLLM uses for every
// provider. Checked against LiteLLM 1.83.9, and 1.111.0 for OpenAI's cache
// writes:
//   - prompt_tokens includes the cache reads and the cache writes.
//   - The writes may be split by cache lifetime: 5m and 1h for Anthropic, 30m
//     and 12h for OpenAI. LiteLLM sends OpenAI's split from 1.111.0, and only
//     for the Responses API.
type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`

	// PromptTokensDetails holds the cache counts.
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`

	// CacheReadInputTokens and CacheCreationInputTokens are the same cache
	// counts under Anthropic's names. LiteLLM may fill either place, so
	// cachedReadTokens and cacheWriteTokens take the larger.
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens,omitempty"`
}

// callerID is the customer's external id: the user= value the caller passed
// to LiteLLM, from the first place that has it. "" when none does.
func (p *StandardLoggingPayload) callerID() string {
	for _, v := range []string{p.User, p.EndUser} {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	if s, ok := p.Metadata["user_api_key_end_user_id"].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// tokenUsage returns the call's token counts from the first place that has
// them: the usage object, metadata.usage_object, then the top-level counts. A
// real proxy sends the last two, and only usage_object has the cache counts.
// nil means the record has no counts.
func (p *StandardLoggingPayload) tokenUsage() *Usage {
	if p.Usage != nil {
		return p.Usage
	}
	if obj, ok := p.Metadata["usage_object"].(map[string]any); ok {
		// Encode and decode again, so it reads as the usage field would.
		if raw, err := json.Marshal(obj); err == nil {
			var u Usage
			if json.Unmarshal(raw, &u) == nil && (u.PromptTokens != 0 || u.CompletionTokens != 0) {
				return &u
			}
		}
	}
	if p.PromptTokens != 0 || p.CompletionTokens != 0 {
		return &Usage{PromptTokens: p.PromptTokens, CompletionTokens: p.CompletionTokens, TotalTokens: p.TotalTokens}
	}
	return nil
}

// PromptTokensDetails is the OpenAI-compatible breakdown of prompt tokens.
type PromptTokensDetails struct {
	// CachedTokens is how many prompt tokens were read from the provider's
	// prompt cache.
	CachedTokens int64 `json:"cached_tokens,omitempty"`
	// CacheCreationTokens is how many prompt tokens were written to that
	// cache.
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
	// CacheWriteTokens is the same count under OpenAI's name.
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	// CacheCreationTokenDetails splits CacheCreationTokens by cache lifetime.
	CacheCreationTokenDetails *CacheCreationTokenDetails `json:"cache_creation_token_details,omitempty"`
}

// CacheCreationTokenDetails is the cache writes by lifetime. A field is nil
// when the provider did not send it.
type CacheCreationTokenDetails struct {
	Ephemeral5mInputTokens  *int64 `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens  *int64 `json:"ephemeral_1h_input_tokens,omitempty"`
	Ephemeral30mInputTokens *int64 `json:"ephemeral_30m_input_tokens,omitempty"`
	Ephemeral12hInputTokens *int64 `json:"ephemeral_12h_input_tokens,omitempty"`
}

// lifetimeCount is one lifetime's write count and the token type its
// writes become.
type lifetimeCount struct {
	tokenType string
	n         *int64
}

// lifetimes returns each lifetime's count, in the order the mapper emits
// the writes.
func (d *CacheCreationTokenDetails) lifetimes() []lifetimeCount {
	return []lifetimeCount{
		{TokenTypeCacheWrite5m, d.Ephemeral5mInputTokens},
		{TokenTypeCacheWrite1h, d.Ephemeral1hInputTokens},
		{TokenTypeCacheWrite30m, d.Ephemeral30mInputTokens},
		{TokenTypeCacheWrite12h, d.Ephemeral12hInputTokens},
	}
}

// Why a call's cache writes could not be split by lifetime. MapPayload then
// bills them as input and counts the reason in
// hardcount_litellm_cache_write_unsplit_total.
const (
	// UnsplitNoSplit: the record counts cache writes but does not split them.
	UnsplitNoSplit = "no_split"
	// UnsplitSumMismatch: the split does not add up to the cache-write count.
	UnsplitSumMismatch = "sum_mismatch"
	// UnsplitNotInPrompt: the cache writes do not fit inside prompt_tokens
	// minus the cache reads, so prompt_tokens cannot include them.
	UnsplitNotInPrompt = "not_in_prompt"
	// UnsplitNoCount: the record counts no cache writes, but LiteLLM priced
	// some. Seen on a /v1/responses call when the proxy has a post_call
	// guardrail.
	UnsplitNoCount = "no_count"
)

// cacheWriteTokens is the cache-write count: the largest of the places
// LiteLLM reports it, and never below 0.
func (u *Usage) cacheWriteTokens() int64 {
	w := u.CacheCreationInputTokens
	if d := u.PromptTokensDetails; d != nil {
		w = max(w, d.CacheCreationTokens, d.CacheWriteTokens)
	}
	if w < 0 {
		return 0
	}
	return w
}

// cacheWrite is the cache writes of one lifetime: its token type and count.
type cacheWrite struct {
	tokenType string
	tokens    int64
}

// cacheWriteSplit returns the call's cache writes by lifetime, or the reason
// they cannot be split. The parts must add up to the cache-write count and
// fit in uncached, which is the prompt less the cache reads; otherwise some
// tokens would bill at the wrong price. A call with no cache writes returns
// neither.
func (u *Usage) cacheWriteSplit(uncached int64) (writes []cacheWrite, reason string) {
	total := u.cacheWriteTokens()
	var d *CacheCreationTokenDetails
	if u.PromptTokensDetails != nil {
		d = u.PromptTokensDetails.CacheCreationTokenDetails
	}
	var sum int64
	present, bad := false, false
	if d != nil {
		for _, l := range d.lifetimes() {
			if l.n == nil {
				continue
			}
			present = true
			// A negative part, or one larger than what is left of the total,
			// is a bad split. Check before adding, so the sum cannot
			// overflow.
			if *l.n < 0 || *l.n > total-sum {
				bad = true
				continue
			}
			sum += *l.n
			if *l.n > 0 {
				writes = append(writes, cacheWrite{l.tokenType, *l.n})
			}
		}
	}
	switch {
	case total == 0 && sum == 0 && !bad:
		return nil, ""
	case !present:
		return nil, UnsplitNoSplit
	case bad || sum != total:
		return nil, UnsplitSumMismatch
	case sum > uncached:
		return nil, UnsplitNotInPrompt
	}
	return writes, ""
}

// cachedReadTokens is the cache-read count: the larger of the two places
// LiteLLM reports it, and never below 0.
func (u *Usage) cachedReadTokens() int64 {
	read := u.CacheReadInputTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > read {
		read = u.PromptTokensDetails.CachedTokens
	}
	if read < 0 {
		return 0
	}
	return read
}

// CostBreakdown is LiteLLM's cost for each part of a call, in dollars. A nil
// cost is unknown, not free.
type CostBreakdown struct {
	// InputCost is the cost of the whole prompt, cache reads and writes
	// included.
	InputCost  float64 `json:"input_cost"`
	OutputCost float64 `json:"output_cost"`
	// CacheReadCost is the part of InputCost for cache reads. LiteLLM leaves
	// it out when it is zero or could not be priced.
	CacheReadCost *float64 `json:"cache_read_cost,omitempty"`
	// CacheCreationCost is LiteLLM's cost for all the cache writes. 1.83.9
	// prices every write at the 5-minute rate, so it is wrong for a call with
	// 1-hour writes.
	CacheCreationCost *float64 `json:"cache_creation_cost,omitempty"`
	ToolUsageCost     float64  `json:"tool_usage_cost,omitempty"`
	// AdditionalCosts holds other charges by name. It is kept raw, so an odd
	// value never refuses the record.
	AdditionalCosts json.RawMessage `json:"additional_costs,omitempty"`
	// OriginalCost is the call's cost before LiteLLM's discount and margin.
	OriginalCost looseFloat `json:"original_cost,omitempty"`
	// DiscountPercent is the discount LiteLLM took off the call's cost, as a
	// fraction: 0.2 is 20%.
	DiscountPercent looseFloat `json:"discount_percent,omitempty"`
	// MarginTotalAmount is the reseller's fee LiteLLM added. It is never a
	// provider cost.
	MarginTotalAmount looseFloat `json:"margin_total_amount,omitempty"`
	// TotalCost is OriginalCost less the discount plus the margin. Later
	// versions of LiteLLM add other charges too.
	TotalCost float64 `json:"total_cost"`
}

// looseFloat is a number that reads as NaN when the JSON holds something
// else. A decode error would refuse the whole batch. providerCostFactor
// treats NaN as not usable, so only the call's cost falls back to the
// provider_cost_rates table.
type looseFloat float64

func (f *looseFloat) UnmarshalJSON(b []byte) error {
	var v float64
	if err := json.Unmarshal(b, &v); err != nil {
		v = math.NaN()
	}
	*f = looseFloat(v)
	return nil
}

// skipLabel reports whether Hardcount skips this kind of call: a type in
// nonTokenCallTypes, or Vertex AI Live audio. The string is its label in
// hardcount_litellm_skipped_with_tokens_total.
func (p *StandardLoggingPayload) skipLabel() (string, bool) {
	if _, skip := nonTokenCallTypes[p.CallType]; skip {
		return p.CallType, true
	}
	if p.CallType == "pass_through_endpoint" && p.route() == vertexLiveRoute {
		return p.CallType + ":" + vertexLiveRoute, true
	}
	return "", false
}

// route is the proxy route the call came in on, or "".
func (p *StandardLoggingPayload) route() string {
	r, _ := p.Metadata["user_api_key_request_route"].(string)
	return r
}

// hasHiddenCacheWrites reports whether LiteLLM put a cost on cache writes.
// MapPayload asks when the token counts show none (UnsplitNoCount).
func (p *StandardLoggingPayload) hasHiddenCacheWrites() bool {
	b := p.CostBreakdown
	return b != nil && b.CacheCreationCost != nil && *b.CacheCreationCost > 0 && !math.IsInf(*b.CacheCreationCost, 1)
}
