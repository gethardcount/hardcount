// Package litellm adapts LiteLLM Proxy's StandardLoggingPayload to
// Hardcount usage events. LiteLLM is the de-facto AI-API gateway for
// self-hosted LLM stacks (Anthropic / OpenAI / Bedrock / etc.) — this
// adapter is the wedge integration: drop a `generic_api` callback in
// LiteLLM, get per-call token + cost tracking in Hardcount out of the
// box. See docs/integrations/litellm.md + ADR-033.
package litellm

import (
	"encoding/json"
	"math"
	"strings"
)

// StandardLoggingPayload mirrors LiteLLM Proxy's per-call log shape:
// https://docs.litellm.ai/docs/proxy/logging_spec
//
// We deliberately accept the LiteLLM wire shape as-is rather than
// reshape it on the partner side. Operator just configures LiteLLM's
// generic_api callback at this endpoint with a Hardcount API key, and
// every completion lands in Hardcount without any glue code.
//
// Fields are a deliberate subset of LiteLLM's spec — only what the
// adapter actually consumes. LiteLLM's payload carries many more
// fields (prompts, responses, raw API params, etc.); accepting them
// in the wire shape but only using a subset keeps forward-compat
// when LiteLLM adds new fields.
type StandardLoggingPayload struct {
	// ID is LiteLLM's per-call identifier. Used as the idempotency
	// key prefix on every usage event derived from this payload.
	// Replays with the same id are silently deduped by the usage
	// store's UNIQUE (tenant_id, livemode, idempotency_key) — the
	// dedup scope is tenant-wide, so the mapper suffixes this id
	// with the token type to keep sibling events distinct.
	ID string `json:"id"`

	// CallType is LiteLLM's name for the operation: the proxy route type
	// ("acompletion", "anthropic_messages", "aresponses", ...) or the SDK
	// function name. A record bills on its token counts unless its call type
	// is on the skip list (nonTokenCallTypes: images, audio, moderation,
	// ...). A skipped record that carries tokens is logged and counted.
	CallType string `json:"call_type"`

	// Model is the resolved model name LiteLLM dispatched to
	// (e.g. "claude-3-5-sonnet-20241022", "gpt-4o-2024-08-06").
	// Stamped as a dimension on every emitted usage event so the
	// operator can break cost down by model in the dashboard.
	Model string `json:"model"`

	// CustomLLMProvider is LiteLLM's inferred upstream provider
	// — "anthropic", "openai", "bedrock", "vertex_ai", etc.
	// Stamped as a dimension; lets operators slice spend by
	// provider for procurement / multi-cloud cost attribution.
	CustomLLMProvider string `json:"custom_llm_provider"`

	// User is LiteLLM's caller identity, conventionally the
	// end-user identifier the partner passes to litellm.completion
	// (`user="..."`). We treat this as the Hardcount external_customer_id
	// — operators set their LiteLLM call's user= to the customer's
	// Hardcount external_id. Missing → that row is rejected with a per-row
	// entry in the response's errors[] (the batch still answers 200);
	// the adapter refuses to bill "anonymous" usage to "unknown customer".
	User string `json:"user"`

	// EndUser is where a real LiteLLM proxy puts the caller's `user=` value:
	// the logged record has no "user" field at all. User above is kept for
	// hand-built and older payloads; callerID picks whichever is set.
	EndUser string `json:"end_user"`

	// Usage carries the token counts the adapter maps to two
	// usage events (input + output). Embedding calls carry only
	// prompt_tokens; the output event is skipped when 0.
	Usage *Usage `json:"usage,omitempty"`

	// PromptTokens / CompletionTokens / TotalTokens are the token counts as a
	// real LiteLLM proxy sends them: top-level, with no "usage" object. The
	// full usage object, including cache counts, rides in
	// metadata.usage_object. tokenUsage resolves the three places.
	PromptTokens     int64 `json:"prompt_tokens,omitempty"`
	CompletionTokens int64 `json:"completion_tokens,omitempty"`
	TotalTokens      int64 `json:"total_tokens,omitempty"`

	// Status is "success" or "failure". LiteLLM sends a failed call (a 429,
	// a 5xx, a timeout) to the same callback. MapPayload skips every failure;
	// one that carries tokens or a cost is counted as skipped with tokens.
	Status string `json:"status,omitempty"`

	// CacheHit is true when LiteLLM answered from its own response cache
	// (not the provider's prompt cache). The record then carries the cached
	// response's full token counts, response_cost 0 and an id ending in
	// "_cache_hit<time>", and the provider charged nothing. MapPayload skips
	// it. Null and false both mean a call that reached the provider.
	CacheHit *bool `json:"cache_hit,omitempty"`

	// SavedCacheCost is what a cache hit would have cost had it reached the
	// provider. Decoded so the field is named here; it is never a cost.
	SavedCacheCost float64 `json:"saved_cache_cost,omitempty"`

	// ResponseCost is LiteLLM's pre-computed dollar cost for this
	// call (legacy single-field; cost_breakdown is the newer
	// per-component shape). NOTE (ADR-079 census correction): this is
	// accepted on the wire and stamped into the mapper's in-memory
	// metadata, but the ingest path DROPS it — usage_events has no
	// metadata column and IngestInput carries none, so it is never
	// persisted. It is also a WHOLE-CALL figure: a call maps to up to
	// five per-role events, so stamping it per event would multi-count
	// COGS. Hardcount's COGS comes from the operator's provider_cost_rates
	// table at ingest (ADR-079), or per role from CostBreakdown (never
	// from this field; see observedCostMicros).
	ResponseCost float64 `json:"response_cost,omitempty"`

	// CostBreakdown is LiteLLM's per-component cost split. Same
	// audit-only role as ResponseCost — informs the operator,
	// doesn't drive billing.
	CostBreakdown *CostBreakdown `json:"cost_breakdown,omitempty"`

	// StartTime / EndTime are unix-seconds floats (LiteLLM's
	// convention). EndTime is the event timestamp, else StartTime.
	// When both are zero the mapper leaves the timestamp empty and
	// the usage service stamps the request's instant. The event is
	// not dropped (see mapper.go).
	StartTime float64 `json:"startTime,omitempty"`
	EndTime   float64 `json:"endTime,omitempty"`

	// Metadata is a free-form map LiteLLM passes through from the
	// caller. team_id and request_tags are promoted into event
	// DIMENSIONS (the mapper's dims block); the rest is currently
	// dropped at ingest — usage_events has no metadata column
	// (ADR-079 census; an earlier version of this comment claimed
	// otherwise).
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Usage is LiteLLM's token-count subset (OpenAI-compatible shape).
//
// Prompt-cache fields (ADR-044 cache roles): LiteLLM normalizes every
// provider's cache accounting into this OpenAI-compatible shape. What the
// mapper relies on, checked against LiteLLM 1.83.9 and, for OpenAI's
// writes, 1.111.0:
//   - prompt_tokens INCLUDES cached (read) tokens, so the uncached input is
//     prompt_tokens − prompt_tokens_details.cached_tokens (additive-disjoint).
//   - cache_creation (write) tokens are ALSO in prompt_tokens for Anthropic
//     (llms/anthropic/chat/transformation.py adds them), and
//     prompt_tokens_details.cache_creation_token_details carries their 5m/1h
//     split (ephemeral_5m_input_tokens, ephemeral_1h_input_tokens), copied
//     from Anthropic's usage.cache_creation. The mapper splits them off the
//     input into cache_write_5m and cache_write_1h (see cacheWriteSplit).
//   - OpenAI counts its cache writes inside prompt_tokens too. From LiteLLM
//     1.111.0 a Responses API record carries them as cache_write_tokens,
//     split into ephemeral_30m_input_tokens and ephemeral_12h_input_tokens
//     (responses/utils.py, from OpenAI's ttl_30m_tokens and ttl_12h_tokens).
//     They become cache_write_30m and cache_write_12h. LiteLLM 1.83.9 and a
//     Chat Completions record have no split.
type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`

	// PromptTokensDetails carries the cache-read count, the cache-write count
	// and its split by lifetime: 5m and 1h for Anthropic, 30m and 12h for
	// OpenAI.
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`

	// CacheReadInputTokens / CacheCreationInputTokens are Anthropic's top-level
	// cache fields, surfaced verbatim by LiteLLM. CacheReadInputTokens mirrors
	// PromptTokensDetails.CachedTokens and CacheCreationInputTokens mirrors
	// PromptTokensDetails.CacheCreationTokens (we take the max of each pair).
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens,omitempty"`
}

// callerID is the customer reference on the record: the `user=` the caller
// passed to LiteLLM. A real proxy logs it as end_user (and again as
// metadata.user_api_key_end_user_id); hand-built payloads use user.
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

// tokenUsage is the record's token counts, from the first place that has
// them: an explicit usage object, then metadata.usage_object (what a real
// proxy sends, and the only place it carries cache counts), then the bare
// top-level counts. Nil when the record carries no counts at all.
func (p *StandardLoggingPayload) tokenUsage() *Usage {
	if p.Usage != nil {
		return p.Usage
	}
	if obj, ok := p.Metadata["usage_object"].(map[string]any); ok {
		// Round-trip through JSON so the nested details decode exactly as
		// they would on the top-level usage field.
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
	// CachedTokens is the subset of prompt_tokens served from cache (a cache
	// hit / read). prompt_tokens already includes these.
	CachedTokens int64 `json:"cached_tokens,omitempty"`
	// CacheCreationTokens is the subset of prompt_tokens written to the
	// provider's prompt cache. Mirrors cache_creation_input_tokens.
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
	// CacheWriteTokens is the same count under OpenAI's name, which LiteLLM
	// 1.111.0 keeps in step with cache_creation_tokens.
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	// CacheCreationTokenDetails splits CacheCreationTokens by cache lifetime.
	CacheCreationTokenDetails *CacheCreationTokenDetails `json:"cache_creation_token_details,omitempty"`
}

// CacheCreationTokenDetails is the cache-write tokens by lifetime:
// Anthropic's 5m and 1h, OpenAI's 30m and 12h. Each is null when the
// provider did not send it.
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

// Reasons a call's cache writes could not be split by lifetime. The mapper
// then bills them as input, as before the split existed, and counts the
// reason on hardcount_litellm_cache_write_unsplit_total.
const (
	// UnsplitNoSplit: the record has cache-write tokens but no split by
	// lifetime.
	UnsplitNoSplit = "no_split"
	// UnsplitSumMismatch: the split does not add up to the cache-write count.
	UnsplitSumMismatch = "sum_mismatch"
	// UnsplitNotInPrompt: the cache writes do not fit inside prompt_tokens
	// minus the cache reads, so prompt_tokens cannot include them.
	UnsplitNotInPrompt = "not_in_prompt"
	// UnsplitNoCount: the usage counts no cache writes, but LiteLLM priced
	// some (cost_breakdown.cache_creation_cost above zero). Seen on a bridged
	// /v1/responses record when a post_call guardrail is configured: the
	// Responses object LiteLLM logs drops the write count.
	UnsplitNoCount = "no_count"
)

// cacheWriteTokens is the cache-write count: the largest of the places
// LiteLLM reports it.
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

// cacheWriteSplit returns the call's cache writes by lifetime, each above
// zero, or a reason they cannot be split off the input. uncached is
// prompt_tokens minus the cache reads, which LiteLLM makes include the
// writes.
//
// It succeeds only when a split is present, no part is negative, and the
// parts add up to the cache-write count: a split that does not account for
// every write token would bill some of them at the wrong price. A call with
// no cache writes returns no writes and no reason.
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
			// A part below 0 or above what the total leaves is a bad split.
			// Checking before adding keeps the sum from overflowing.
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

// cachedReadTokens returns the cache-read token count, taking the max of the
// OpenAI-shape (prompt_tokens_details.cached_tokens) and Anthropic-shape
// (cache_read_input_tokens) fields — LiteLLM may populate either depending on
// provider/version, and they represent the same quantity.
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

// CostBreakdown is LiteLLM's per-component cost split (cents NOT
// supported upstream — dollars-as-float, per their wire). Hardcount
// stores the value verbatim on the usage event metadata; billing
// math runs through the operator's plan prices, not
// these floats.
type CostBreakdown struct {
	// InputCost is the cost of the whole prompt: fresh input, cache reads
	// and cache writes. LiteLLM's logging spec reports cache_read_cost and
	// cache_creation_cost "as a subset of input_cost".
	InputCost  float64 `json:"input_cost"`
	OutputCost float64 `json:"output_cost"`
	// CacheReadCost is the part of InputCost spent on cache reads. LiteLLM
	// leaves it out when it is zero or when it could not price cache reads,
	// so nil means "unknown", not "free".
	CacheReadCost *float64 `json:"cache_read_cost,omitempty"`
	// CacheCreationCost is LiteLLM's figure for the cache writes. LiteLLM
	// 1.83.9 computes it as every write token at the 5-minute rate
	// (cost_calculator.py), so it is the writes' real cost only when the call
	// has no 1-hour writes. Nil means "unknown", as for CacheReadCost.
	CacheCreationCost *float64 `json:"cache_creation_cost,omitempty"`
	ToolUsageCost     float64  `json:"tool_usage_cost,omitempty"`
	// AdditionalCosts holds LiteLLM's free-form extra charges, by name. It is
	// kept raw so an odd value never fails the record, and read only by
	// providerCostFactor.
	AdditionalCosts json.RawMessage `json:"additional_costs,omitempty"`
	// OriginalCost is the call's cost before LiteLLM's discount and margin.
	OriginalCost looseFloat `json:"original_cost,omitempty"`
	// DiscountPercent is the provider discount LiteLLM took off the call's
	// total (cost_discount_config): 0.2 for 20%. Absent or 0 means none.
	DiscountPercent looseFloat `json:"discount_percent,omitempty"`
	// MarginTotalAmount is what LiteLLM added on top of the discounted cost
	// (cost_margin_config): a reseller's fee, never a provider cost.
	MarginTotalAmount looseFloat `json:"margin_total_amount,omitempty"`
	// TotalCost is what LiteLLM charges for the call: OriginalCost less the
	// discount plus the margin, and in later versions other charges too.
	TotalCost float64 `json:"total_cost"`
}

// looseFloat is a number in a cost_breakdown field that only
// providerCostFactor reads. A value that is not a number decodes as NaN,
// which providerCostFactor treats as unusable: the call's events take the
// rate table, and the record is still accepted. A decode error would refuse
// the whole batch.
type looseFloat float64

func (f *looseFloat) UnmarshalJSON(b []byte) error {
	var v float64
	if err := json.Unmarshal(b, &v); err != nil {
		v = math.NaN()
	}
	*f = looseFloat(v)
	return nil
}

// SpendRequest is the wire shape POSTed to /v1/integrations/litellm/spend.
// Accepts either a single payload (LiteLLM's default callback shape)
// or a batch (some self-hosted setups buffer + flush). The handler
// normalizes both into a slice before mapping.
type SpendRequest struct {
	// Single is set when LiteLLM POSTs one call per request.
	// Single and Batch are mutually exclusive — the handler picks
	// whichever is non-empty.
	Single *StandardLoggingPayload `json:",inline,omitempty"`
	// Batch is set when LiteLLM (or a downstream buffer) sends
	// multiple calls per request.
	Batch []StandardLoggingPayload `json:"events,omitempty"`
}

// skipLabel reports whether the record is skipped for its kind, and the
// label it is counted under when it carries tokens: the call type when it is
// on the skip list, or "pass_through_endpoint:/vertex_ai/live" for Vertex AI
// Live audio.
func (p *StandardLoggingPayload) skipLabel() (string, bool) {
	if _, skip := nonTokenCallTypes[p.CallType]; skip {
		return p.CallType, true
	}
	if p.CallType == "pass_through_endpoint" && p.route() == vertexLiveRoute {
		return p.CallType + ":" + vertexLiveRoute, true
	}
	return "", false
}

// route is the proxy route the call came in on, from
// metadata.user_api_key_request_route, or "".
func (p *StandardLoggingPayload) route() string {
	r, _ := p.Metadata["user_api_key_request_route"].(string)
	return r
}

// hasHiddenCacheWrites reports whether LiteLLM priced cache writes
// (cost_breakdown.cache_creation_cost above zero). MapPayload asks only when
// the usage counts no writes.
func (p *StandardLoggingPayload) hasHiddenCacheWrites() bool {
	b := p.CostBreakdown
	return b != nil && b.CacheCreationCost != nil && *b.CacheCreationCost > 0 && !math.IsInf(*b.CacheCreationCost, 1)
}
