package litellm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/shopspring/decimal"
)

// EventNameTokens is the one meter every token event goes to. What kind of
// token it is (input, output, a cache read) is the event's token_type
// dimension, so a price list needs one meter with a price for each model and
// token_type.
const EventNameTokens = "tokens"

// The values of the token_type dimension: the kind of token an event counts.
// The price lists use the same values. A cache write has one per cache
// lifetime: 5m and 1h are Anthropic's, 30m and 12h are OpenAI's.
const (
	TokenTypeInput         = "input"
	TokenTypeOutput        = "output"
	TokenTypeCacheRead     = "cache_read"
	TokenTypeCacheWrite5m  = "cache_write_5m"
	TokenTypeCacheWrite1h  = "cache_write_1h"
	TokenTypeCacheWrite30m = "cache_write_30m"
	TokenTypeCacheWrite12h = "cache_write_12h"
)

// keyRole is the last part of an event's idempotency key, after the call id
// and a colon. It is the token type, except that OpenAI's cache writes are
// shortened to write_30m and write_12h: ":cache_write_30m" is 16 characters,
// and maxKeyPrefix leaves room for 15. Do not lower maxKeyPrefix instead:
// calls already stored would get new keys, and one sent again would bill
// twice.
func keyRole(tokenType string) string {
	switch tokenType {
	case TokenTypeCacheWrite30m:
		return "write_30m"
	case TokenTypeCacheWrite12h:
		return "write_12h"
	}
	return tokenType
}

// nonTokenCallTypes are the LiteLLM call types Hardcount never bills as
// tokens: images, audio, moderation, batches, files, and names that are not a
// model call. Any other call type bills on its token counts, including one
// LiteLLM adds later. If its model has no price, it shows as unpriced usage.
//
// The list is every "skip" row of testdata/litellm-1.83.9-call-types.tsv,
// which testdata/list_call_types.py makes from the LiteLLM 1.83.9 package.
// TestCallTypeInventory keeps the two equal. "create" and "acreate" are left
// out on purpose: a Google Interactions call uses them and carries tokens.
var nonTokenCallTypes = map[string]struct{}{
	"_arealtime": {}, "_emit_acquired_lock_event": {}, "_emit_new_item_added_to_queue_event": {},
	"_emit_released_lock_event": {}, "a_add_message": {}, "aadapter_generate_content": {}, "acancel": {},
	"acancel_batch": {}, "acancel_eval": {}, "acancel_fine_tuning_job": {}, "acancel_interaction": {},
	"acancel_responses": {}, "acancel_run": {}, "acreate_assistants": {}, "acreate_batch": {},
	"acreate_container": {}, "acreate_eval": {}, "acreate_file": {}, "acreate_fine_tuning_job": {},
	"acreate_realtime_client_secret": {}, "acreate_run": {}, "acreate_skill": {}, "acreate_thread": {},
	"acreate_video": {}, "add_litellm_data_to_request": {}, "add_message": {}, "adelete": {},
	"adelete_assistant": {}, "adelete_container": {}, "adelete_container_file": {}, "adelete_eval": {},
	"adelete_interaction": {}, "adelete_responses": {}, "adelete_run": {}, "adelete_skill": {},
	"afile_content": {}, "afile_delete": {}, "afile_list": {}, "afile_retrieve": {}, "aget": {},
	"aget_assistants": {}, "aget_eval": {}, "aget_interaction": {}, "aget_messages": {}, "aget_responses": {},
	"aget_run": {}, "aget_skill": {}, "aget_thread": {}, "aimage_edit": {}, "aimage_generation": {},
	"aimage_variation": {}, "aingest": {}, "aiplatform": {}, "alist": {}, "alist_batches": {},
	"alist_container_files": {}, "alist_containers": {}, "alist_evals": {}, "alist_files": {},
	"alist_fine_tuning_jobs": {}, "alist_input_items": {}, "alist_runs": {}, "alist_skills": {},
	"amoderation": {}, "aocr": {}, "aquery": {}, "arealtime_calls": {}, "arerank": {}, "aretrieve": {},
	"aretrieve_batch": {}, "aretrieve_container": {}, "aretrieve_container_file": {},
	"aretrieve_container_file_content": {}, "aretrieve_content": {}, "aretrieve_fine_tuning_job": {},
	"arun_thread": {}, "arun_thread_stream": {}, "asearch": {}, "asend_message": {},
	"asend_message_streaming": {}, "aspeech": {}, "async_endpoint_func": {},
	"async_get_available_deployment": {}, "atranscription": {}, "aupdate": {}, "aupdate_eval": {},
	"aupload_container_file": {}, "avector_store_create": {}, "avector_store_delete": {},
	"avector_store_file_content": {}, "avector_store_file_create": {}, "avector_store_file_delete": {},
	"avector_store_file_list": {}, "avector_store_file_retrieve": {}, "avector_store_file_update": {},
	"avector_store_list": {}, "avector_store_retrieve": {}, "avector_store_search": {},
	"avector_store_update": {}, "avideo_content": {}, "avideo_create_character": {}, "avideo_delete": {},
	"avideo_edit": {}, "avideo_extension": {}, "avideo_generation": {}, "avideo_get_character": {},
	"avideo_list": {}, "avideo_remix": {}, "avideo_retrieve": {}, "avideo_retrieve_job": {},
	"avideo_status": {}, "batch_retrieve": {}, "call_mcp_tool": {}, "cancel": {}, "cancel_batch": {},
	"cancel_eval": {}, "cancel_fine_tuning_job": {}, "cancel_interaction": {}, "cancel_responses": {},
	"cancel_run": {}, "connect": {}, "container_file_content": {}, "create_assistants": {},
	"create_batch": {}, "create_container": {}, "create_eval": {}, "create_file": {},
	"create_fine_tuning_job": {}, "create_run": {}, "create_skill": {}, "create_thread": {},
	"create_video": {}, "delete": {}, "delete_assistant": {}, "delete_container": {},
	"delete_container_file": {}, "delete_data": {}, "delete_eval": {}, "delete_interaction": {},
	"delete_responses": {}, "delete_run": {}, "delete_skill": {}, "disconnect": {}, "discovery": {},
	"endpoint_func": {}, "file_content": {}, "file_delete": {}, "file_list": {}, "file_retrieve": {},
	"get": {}, "get_assistants": {}, "get_data": {}, "get_eval": {}, "get_generic_data": {},
	"get_interaction": {}, "get_key_object": {}, "get_messages": {}, "get_responses": {}, "get_run": {},
	"get_skill": {}, "get_thread": {}, "health_check": {}, "image_edit": {}, "image_generation": {},
	"image_variation": {}, "ingest": {}, "insert_data": {}, "list": {}, "list_batches": {},
	"list_container_files": {}, "list_containers": {}, "list_evals": {}, "list_fine_tuning_jobs": {},
	"list_input_items": {}, "list_mcp_tools": {}, "list_runs": {}, "list_skills": {}, "moderation": {},
	"ocr": {}, "query": {}, "redis_async_ping": {}, "redis_sync_ping": {}, "rerank": {},
	"reset_budget_budget_table": {}, "reset_budget_endusers": {}, "reset_budget_keys": {},
	"reset_budget_teams": {}, "reset_budget_users": {}, "retrieve": {}, "retrieve_batch": {},
	"retrieve_container": {}, "retrieve_container_file": {}, "retrieve_container_file_content": {},
	"retrieve_content": {}, "retrieve_fine_tuning_job": {}, "run_thread": {}, "run_thread_stream": {},
	"search": {}, "send_message": {}, "speech": {}, "sync": {}, "transcription": {}, "update": {},
	"update_data": {}, "update_eval": {}, "update_spend": {}, "upload_container_file": {},
	"vector_store_create": {}, "vector_store_delete": {}, "vector_store_file_content": {},
	"vector_store_file_create": {}, "vector_store_file_delete": {}, "vector_store_file_list": {},
	"vector_store_file_retrieve": {}, "vector_store_file_update": {}, "vector_store_list": {},
	"vector_store_retrieve": {}, "vector_store_search": {}, "vector_store_update": {}, "video_content": {},
	"video_create_character": {}, "video_delete": {}, "video_edit": {}, "video_extension": {},
	"video_generation": {}, "video_get_character": {}, "video_list": {}, "video_remix": {},
	"video_retrieve": {}, "video_retrieve_job": {}, "video_status": {},
}

// billedByIDBefore are the call types whose keys hold an id of up to
// maxKeyPrefixBefore characters, not maxKeyPrefix. Calls are already stored
// under those keys, so a shorter limit would bill one again when it is sent
// again (see keyPrefix).
var billedByIDBefore = map[string]struct{}{
	"completion": {}, "acompletion": {}, "chat": {}, "chat.completion": {},
	"embedding": {}, "aembedding": {}, "text_completion": {}, "atext_completion": {},
}

// vertexLiveRoute is the proxy route of Vertex AI Live, a voice WebSocket.
// Its records add text and audio tokens together, and audio has its own
// price, so MapPayload skips them. Their call type, pass_through_endpoint,
// also covers calls that do bill, so the route tells them apart.
const vertexLiveRoute = "/vertex_ai/live"

// maxKeyPrefix is the longest call id that still fits in a key with the
// ending ":cache_write_5m". domain.MaxIdempotencyKeyLen is 255 characters.
const maxKeyPrefix = domain.MaxIdempotencyKeyLen - len(":"+TokenTypeCacheWrite5m)

// maxKeyPrefixBefore is the limit for the call types in billedByIDBefore: the
// longest id that fits in a key with the ending ":input". Do not lower it: a
// call already stored under its whole id would bill again when it is sent
// again.
const maxKeyPrefixBefore = domain.MaxIdempotencyKeyLen - len(":"+TokenTypeInput)

// SkipReason says why a record bills nothing. The handler counts every
// skipped record in SpendResponse.Skipped.
type SkipReason string

const (
	// SkipNotTokenBearing: the call type is in nonTokenCallTypes, or the call
	// is Vertex AI Live audio.
	SkipNotTokenBearing SkipReason = "not_token_bearing"
	// SkipFailure: the call failed. Hardcount bills no failed call. One that
	// carries tokens or a cost, such as a stream cut off part-way, is also
	// logged and counted.
	SkipFailure SkipReason = "failure"
	// SkipCacheHit: LiteLLM answered from its own response cache, so the
	// provider charged nothing.
	SkipCacheHit SkipReason = "cache_hit"
	// SkipNoTokens: the record carries no token counts.
	SkipNoTokens SkipReason = "no_tokens"
)

// Mapping is what MapPayload makes of one record: the call's events, or the
// reason it has none.
type Mapping struct {
	// Events are the call's usage events. The input event is first and always
	// there, at 0 when the whole prompt came from cache. Then comes one for
	// each other token type the call used.
	Events []ExternalIngest
	// Skip is why Events is empty. It is "" when there are events.
	Skip SkipReason
}

// modelFamilies maps a model id to the name the price lists use for that
// model. LiteLLM sends the id as the caller wrote it, such as
// claude-3-5-sonnet-20241022 or azure/gpt-4o-mini, but a price matches a
// model name exactly. So the mapper puts the price list's name on the event's
// model dimension, and keeps the id as sent on model_raw.
//
// Each name must be spelled as in ai_models.yaml: the id claude-3-5-sonnet
// has dashes, and the list's claude-3.5-sonnet has a dot.
//
// An id matches an entry exactly, or with a date or version after it
// (claudeSnapshot, openaiSnapshot). Any other id, such as claude-opus-4-9,
// keeps its own name and has no price: it is never priced as another model.
// So every model with a price needs its own entry. The order does not matter.
var modelFamilies = []modelFamily{
	// Current Anthropic lineup (pricing page checked 2026-12-28).
	{"claude-fable-5-2", "claude-fable-5.2"},
	{"claude-mythos-5-2", "claude-mythos-5.2"},
	{"claude-fable-5-1", "claude-fable-5.1"},
	{"claude-mythos-5-1", "claude-mythos-5.1"},
	{"claude-opus-5-6", "claude-opus-5.6"},
	{"claude-sonnet-5-6", "claude-sonnet-5.6"},
	{"claude-opus-5-5", "claude-opus-5.5"},
	{"claude-sonnet-5-5", "claude-sonnet-5.5"},
	{"claude-haiku-5-5", "claude-haiku-5.5"},
	// The 5 generation and the Opus 4.x line.
	{"claude-fable-5", "claude-fable-5"},
	{"claude-mythos-5", "claude-mythos-5"},
	{"claude-opus-5", "claude-opus-5"},
	{"claude-opus-4-8", "claude-opus-4.8"},
	{"claude-opus-4-7", "claude-opus-4.7"},
	{"claude-opus-4-6", "claude-opus-4.6"},
	{"claude-opus-4-5", "claude-opus-4.5"},
	{"claude-sonnet-5", "claude-sonnet-5"},
	{"claude-sonnet-4-6", "claude-sonnet-4.6"},
	{"claude-sonnet-4-5", "claude-sonnet-4.5"},
	{"claude-haiku-4-5", "claude-haiku-4.5"},
	// Older Anthropic models. Removing an entry stops its calls from being
	// billed: the event keeps the raw id, which no price matches.
	// claude-3-7-sonnet has no entry because Anthropic no longer publishes a
	// price for it. Its calls show as unpriced usage.
	{"claude-opus-4-1", "claude-opus-4.1"},
	// claude-opus-4-0 and claude-sonnet-4-0 are Anthropic's other names for
	// Opus 4 and Sonnet 4. "-0" is not a date or version, so each needs its
	// own entry.
	{"claude-opus-4-0", "claude-opus-4"},
	{"claude-opus-4", "claude-opus-4"},
	{"claude-sonnet-4-0", "claude-sonnet-4"},
	{"claude-sonnet-4", "claude-sonnet-4"},
	{"claude-3-5-sonnet", "claude-3.5-sonnet"},
	{"claude-3-5-haiku", "claude-3.5-haiku"},
	{"claude-3-opus", "claude-3-opus"},
	{"claude-3-sonnet", "claude-3-sonnet"},
	{"claude-3-haiku", "claude-3-haiku"},
	// OpenAI: models on its pricing page (read 2026-12-13), then models no
	// longer on it.
	{"gpt-6.3-astra", "gpt-6.3-astra"},
	{"gpt-6.2-astra", "gpt-6.2-astra"},
	{"gpt-6.2-sol", "gpt-6.2-sol"},
	{"gpt-6.1-sol", "gpt-6.1-sol"},
	{"gpt-6.1-terra", "gpt-6.1-terra"},
	{"gpt-6-astra", "gpt-6-astra"},
	{"gpt-6-sol", "gpt-6-sol"},
	{"gpt-6-luna", "gpt-6-luna"},
	{"gpt-5.6-sol", "gpt-5.6-sol"},
	{"gpt-5.6-terra", "gpt-5.6-terra"},
	{"gpt-5.6-luna", "gpt-5.6-luna"},
	{"gpt-5.5-pro", "gpt-5.5-pro"},
	{"gpt-5.5", "gpt-5.5"},
	{"gpt-5.4-mini", "gpt-5.4-mini"},
	{"gpt-5.4-nano", "gpt-5.4-nano"},
	{"gpt-5.4-pro", "gpt-5.4-pro"},
	{"gpt-5.4", "gpt-5.4"},
	{"gpt-5.3-codex", "gpt-5.3-codex"},
	{"gpt-5.2-pro", "gpt-5.2-pro"},
	{"gpt-5.2", "gpt-5.2"},
	{"chat-latest", "chat-latest"},
	// o-series reasoning models (legacy; per-model page prices).
	{"o1-mini", "o1-mini"},
	{"o1-pro", "o1-pro"},
	{"o1", "o1"},
	{"o3-mini", "o3-mini"},
	{"o3-pro", "o3-pro"},
	{"o3", "o3"},
	{"o4-mini", "o4-mini"},
	{"gpt-5-mini", "gpt-5-mini"},
	{"gpt-5-nano", "gpt-5-nano"},
	{"gpt-5.1", "gpt-5.1"},
	// Variants of gpt-5 and gpt-5.1, each priced under its own name.
	{"gpt-5-chat", "gpt-5-chat"},
	{"gpt-5-chat-latest", "gpt-5-chat-latest"},
	{"gpt-5-codex", "gpt-5-codex"},
	{"gpt-5.1-chat", "gpt-5.1-chat"},
	{"gpt-5.1-chat-latest", "gpt-5.1-chat-latest"},
	{"gpt-5.1-codex", "gpt-5.1-codex"},
	{"gpt-5.1-codex-max", "gpt-5.1-codex-max"},
	{"gpt-5.1-codex-mini", "gpt-5.1-codex-mini"},
	{"gpt-5", "gpt-5"},
	{"gpt-4.1-mini", "gpt-4.1-mini"},
	{"gpt-4.1-nano", "gpt-4.1-nano"},
	{"gpt-4.1", "gpt-4.1"},
	// Legacy OpenAI families.
	{"gpt-4o-mini", "gpt-4o-mini"},
	{"gpt-4o", "gpt-4o"},
	{"gpt-4-turbo", "gpt-4-turbo"},
	{"gpt-3.5-turbo", "gpt-3.5-turbo"},
	{"text-embedding-3-small", "text-embedding-3-small"},
	{"text-embedding-3-large", "text-embedding-3-large"},
	{"text-embedding-ada-002", "text-embedding-ada-002"},
}

// modelFamily is one entry of modelFamilies: the model's id in API form and
// the model name the price lists use for it.
type modelFamily struct {
	id, priceListModel string
}

// promptTiers holds the models that cost more for a long prompt, by their
// name in the price list. Only their events carry the context_tier dimension.
var promptTiers = map[string]promptTier{
	// Claude Haiku 5.5: prompts up to 100,000 tokens, and over.
	"claude-haiku-5.5": {over: 100_000, upTo: ContextTierUpTo100k, above: ContextTierOver100k},
	// OpenAI's models with long-context prices: prompts up to 272,000
	// tokens, and over (pricing page, 2026-12-13: "Short context: ≤272K
	// input tokens. Long context: >272K input tokens").
	"gpt-6.3-astra": openaiLong, "gpt-6.2-astra": openaiLong, "gpt-6.2-sol": openaiLong,
	"gpt-6.1-sol": openaiLong, "gpt-6.1-terra": openaiLong, "gpt-6-astra": openaiLong,
	"gpt-6-sol": openaiLong, "gpt-6-luna": openaiLong, "gpt-5.6-sol": openaiLong,
	"gpt-5.6-terra": openaiLong, "gpt-5.6-luna": openaiLong, "gpt-5.5": openaiLong,
	"gpt-5.5-pro": openaiLong, "gpt-5.4": openaiLong, "gpt-5.4-pro": openaiLong,
}

var openaiLong = promptTier{over: 272_000, upTo: ContextTierUpTo272k, above: ContextTierOver272k}

// openaiWriteFee holds the OpenAI models that charge for cache writes, by
// their name in the price list: GPT-5.6 and later (prompt-caching guide,
// 2026-12-13). OpenAI bills the other models' writes as input.
var openaiWriteFee = map[string]bool{
	"gpt-6.3-astra": true, "gpt-6.2-astra": true, "gpt-6.2-sol": true, "gpt-6.1-sol": true,
	"gpt-6.1-terra": true, "gpt-6-astra": true, "gpt-6-sol": true, "gpt-6-luna": true,
	"gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
}

// writesAreInput reports whether the model's cache writes bill as input: a
// known OpenAI model that charges no fee for them. A Claude model or an
// unknown one gets separate cache-write events.
func writesAreInput(f modelFamily, known bool) bool {
	return known && !strings.HasPrefix(f.id, "claude-") && !openaiWriteFee[f.priceListModel]
}

// promptTier says when a call takes a model's long-prompt price. The prompt's
// length counts input, cache reads and cache writes. A long prompt puts every
// token of the call at the higher price, output too, as both providers bill
// it.
type promptTier struct {
	// over is the longest prompt, in tokens, at the lower price.
	over int64
	// upTo and above are the context_tier values of the two tiers.
	upTo, above string
}

// The context_tier dimension and its values, on the events of a model in
// promptTiers.
const (
	DimContextTier      = "context_tier"
	ContextTierUpTo100k = "prompt_up_to_100k"
	ContextTierOver100k = "prompt_over_100k"
	ContextTierUpTo272k = "prompt_up_to_272k"
	ContextTierOver272k = "prompt_over_272k"
)

// providerPrefixes are what LiteLLM may put before a model id: the provider,
// the route (bedrock/converse/...) and the Bedrock region. normalizeModel
// removes them all, in any order. The regions are the ones LiteLLM 1.83.9
// lists (llms/bedrock/common_utils.py).
var providerPrefixes = []string{
	"bedrock/", "converse/", "invoke/", "vertex_ai/", "azure_ai/", "azure/",
	"openai/", "anthropic/", "anthropic.",
	"global.", "us-gov.", "us.", "eu.", "apac.", "jp.", "au.",
}

// bedrockThroughput is a Bedrock provisioned-throughput ending, such as the
// ":51k" of anthropic.claude-3-5-sonnet-20241022-v2:0:51k. LiteLLM drops it
// the same way.
var bedrockThroughput = regexp.MustCompile(`(:\d+):\d+k$`)

// openaiSnapshot is what may follow an OpenAI id that still names the same
// model: nothing, a date (-2025-08-07, or -0125 on older models) or a version
// (-v2). Any other ending is another model, such as gpt-5-pro.
var openaiSnapshot = regexp.MustCompile(`^(?:-\d{4}-\d{2}-\d{2}|-\d{4}|-v\d+)?$`)

// claudeSnapshot is what may follow a Claude id that still names the same
// model:
//   - nothing, or -latest;
//   - a date: -20250929;
//   - a Bedrock version, with or without a date: -v1, -v1:0, -20250929-v1:0;
//   - a Google Cloud date or default: @20250805, @default, -v2@20241022.
var claudeSnapshot = regexp.MustCompile(`^(?:(?:-\d{8})?(?:-v\d+(?::\d+)?)?|(?:-v\d+)?@(?:\d{8}|default)|-latest)$`)

// normalizeModel lower-cases a model string, and removes its provider
// prefixes and Bedrock throughput ending.
func normalizeModel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	for stripped := true; stripped; {
		stripped = false
		for _, p := range providerPrefixes {
			if strings.HasPrefix(s, p) {
				s, stripped = s[len(p):], true
				break
			}
		}
	}
	return bedrockThroughput.ReplaceAllString(s, "$1")
}

// matchesFamily reports whether s, an id from normalizeModel, is the model f:
// f's id alone, or with a date or version after it. So gpt-5-pro, which has
// its own price, is not priced as gpt-5.
func matchesFamily(f modelFamily, s string) bool {
	if !strings.HasPrefix(s, f.id) {
		return false
	}
	if strings.HasPrefix(f.id, "claude-") {
		return claudeSnapshot.MatchString(s[len(f.id):])
	}
	return openaiSnapshot.MatchString(s[len(f.id):])
}

// lookupFamily finds the modelFamilies entry for a model string as LiteLLM
// sent it, or returns false. At most one entry matches
// (TestLookupFamily_OneFamilyPerName).
func lookupFamily(raw string) (modelFamily, bool) {
	s := normalizeModel(raw)
	for _, f := range modelFamilies {
		if matchesFamily(f, s) {
			return f, true
		}
	}
	return modelFamily{}, false
}

// MapPayload turns one LiteLLM record into the call's usage events, all on
// the tokens meter, one for each token type:
//
//	prompt tokens − cache reads − cache writes → input
//	cache reads                                → cache_read
//	cache writes, by lifetime                  → cache_write_5m, _1h, _30m, _12h
//	completion tokens                          → output
//
// A record bills nothing in these cases, checked in this order:
//   - The call failed. This comes first because an error inside the proxy has
//     a URL path as its call type.
//   - LiteLLM answered from its own response cache.
//   - The call type is in nonTokenCallTypes, or it is Vertex AI Live audio.
//   - It has no token counts. This comes before the two errors below: a
//     record with nothing to bill needs no user.
//
// A failed call or a skipped call type that still carries tokens is logged
// and counted, so an operator can see what is not billed.
//
// It returns ErrMissingUser when the record names no customer and
// ErrMissingID when it has no call id. The events carry the customer's
// external id; the handler looks up the customer.
func MapPayload(p StandardLoggingPayload) (Mapping, error) {
	u := p.tokenUsage()
	hasTokens := u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0)
	if strings.EqualFold(strings.TrimSpace(p.Status), "failure") {
		if hasTokens || p.ResponseCost > 0 {
			p.countSkippedWithTokens(string(SkipFailure), u, "litellm: skipped a failed call that carries tokens or a cost; Hardcount bills no failed call (hardcount_litellm_skipped_with_tokens_total)")
		}
		return Mapping{Skip: SkipFailure}, nil
	}
	if p.CacheHit != nil && *p.CacheHit {
		return Mapping{Skip: SkipCacheHit}, nil
	}
	if label, skip := p.skipLabel(); skip {
		if hasTokens {
			p.countSkippedWithTokens(label, u, "litellm: skipped a record that carries tokens; Hardcount does not bill this call type (hardcount_litellm_skipped_with_tokens_total)")
		}
		return Mapping{Skip: SkipNotTokenBearing}, nil
	}
	if !hasTokens {
		return Mapping{Skip: SkipNoTokens}, nil
	}
	user := p.callerID()
	if user == "" {
		return Mapping{}, ErrMissingUser
	}
	// Postgres refuses a NUL character, so the customer lookup would fail on
	// every resend.
	if err := usage.CheckNoNUL("user", user); err != nil {
		return Mapping{}, err
	}
	// Every event's key starts with the call id. Without one, all such calls
	// of a tenant would share the same keys, and all but the first would be
	// dropped as duplicates.
	if p.ID == "" {
		return Mapping{}, ErrMissingID
	}

	ts := p.callTime()

	// Put the price list's name for the model on the model dimension. An
	// unknown model keeps the name LiteLLM sent: its usage has no price until
	// a plan has one for that name, which is safer than guessing a price.
	fam, known := lookupFamily(p.Model)
	modelDim := fam.priceListModel
	if !known {
		modelDim = p.Model
		slog.Warn("litellm: unknown model, kept under its raw name; its usage has no price until a plan has a price for that name (an unknown version is never priced as an older model)",
			"model", p.Model, "litellm_id", p.ID)
	}
	dims := map[string]any{
		"model":     modelDim,
		"model_raw": p.Model,
		"provider":  p.CustomLLMProvider,
	}
	if tier, ok := promptTiers[fam.priceListModel]; known && ok {
		dims[DimContextTier] = tier.of(u)
	}
	// Copy team_id and request_tags to dimensions, so a price can match on
	// them. The rest of the metadata is not stored.
	if p.Metadata != nil {
		if v, ok := p.Metadata["team_id"]; ok {
			dims["team_id"] = v
		}
		// request_tags is a list, and a dimension takes only a single value:
		// the whole call would be refused. So join the tags, sorted, into one
		// comma-separated string.
		if v, ok := p.Metadata["request_tags"]; ok {
			if tags, isList := v.([]any); isList {
				parts := make([]string, 0, len(tags))
				for _, tag := range tags {
					parts = append(parts, fmt.Sprintf("%v", tag))
				}
				sort.Strings(parts)
				dims["request_tags"] = strings.Join(parts, ",")
			} else {
				dims["request_tags"] = v
			}
		}
	}

	// Count each prompt token once. LiteLLM's prompt_tokens includes the
	// cache reads, and the cache writes too, so take them out to get the
	// fresh input. LiteLLM before 1.99.0 leaves the cache out of
	// prompt_tokens for some streamed Claude calls on Bedrock.
	cacheRead := u.cachedReadTokens()
	uncached := u.PromptTokens - cacheRead
	if uncached < 0 {
		// The prompt cannot include these reads. Bill the prompt without
		// them, and do not bill the reads. A negative prompt_tokens also gets
		// here, with no reads to report.
		if cacheRead > 0 {
			cacheReadNotInPrompt.WithLabelValues(metricProvider(p.CustomLLMProvider)).Inc()
			slog.Warn("litellm: cache reads do not fit in prompt_tokens; they are not billed (hardcount_litellm_cache_read_not_in_prompt_total)",
				"cache_read_tokens", cacheRead, "prompt_tokens", u.PromptTokens,
				"model", modelDim, "litellm_id", p.ID)
		}
		uncached = u.PromptTokens
		cacheRead = 0
	}

	// Give the cache writes of each lifetime their own event, because each
	// has its own price. When the record does not split them in a way that
	// adds up, they get no event, and reason says why. Those that
	// prompt_tokens includes stay in the input event, below the provider's
	// price. The others are not billed. Both are counted and logged.
	split := !writesAreInput(fam, known)
	var writes []cacheWrite
	var reason string
	if split {
		writes, reason = u.cacheWriteSplit(uncached)
	}
	var written int64
	for _, w := range writes {
		written += w.tokens
	}
	if split && reason == "" && written == 0 && p.hasHiddenCacheWrites() {
		// LiteLLM priced cache writes that the token counts leave out. They
		// stay in the input event too.
		reason = UnsplitNoCount
	}
	if reason != "" {
		cacheWriteUnsplit.WithLabelValues(metricProvider(p.CustomLLMProvider), reason).Inc()
		msg := "litellm: cache-write tokens have no usable split by lifetime; those in prompt_tokens are billed as input, below the provider's cache-write price (hardcount_litellm_cache_write_unsplit_total)"
		if u.cacheWriteTokens() > uncached {
			msg = "litellm: cache writes do not fit in prompt_tokens beside the cache reads; those outside it are not billed (hardcount_litellm_cache_write_unsplit_total)"
		}
		slog.Warn(msg,
			"reason", reason, "cache_creation_tokens", u.cacheWriteTokens(),
			"cache_read_tokens", cacheRead, "prompt_tokens", u.PromptTokens,
			"model", modelDim, "litellm_id", p.ID)
	}

	prefix := p.keyPrefix()
	ev := func(tokenType string, qty int64, cost *int64) ExternalIngest {
		return ExternalIngest{
			ExternalCustomerID: user,
			EventName:          EventNameTokens,
			Quantity:           decimal.NewFromInt(qty),
			Dimensions:         dimsWithTokenType(dims, tokenType),
			IdempotencyKey:     prefix + ":" + keyRole(tokenType),
			Timestamp:          ts,
			ObservedCostMicros: cost,
		}
	}
	costs := roleCosts(p, cacheRead, writes)
	if reason == UnsplitNoCount {
		// LiteLLM's input_cost includes the uncounted writes, so it is not
		// this event's cost. Leave it to the provider_cost_rates table.
		costs.input = nil
	}

	// Always send the input event, even at 0. Every record of a call has its
	// key, however the prompt is split, so usage.PostgresStore.IngestCall can
	// tell that a second record is the same call. A negative count is sent as
	// 0.
	events := make([]ExternalIngest, 0, 3+len(writes))
	events = append(events, ev(TokenTypeInput, max(uncached-written, 0), costs.input))
	if cacheRead > 0 {
		events = append(events, ev(TokenTypeCacheRead, cacheRead, costs.cacheRead))
	}
	for _, w := range writes {
		events = append(events, ev(w.tokenType, w.tokens, costs.write[w.tokenType]))
	}
	if u.CompletionTokens > 0 {
		events = append(events, ev(TokenTypeOutput, u.CompletionTokens, costs.output))
	}
	return Mapping{Events: events}, nil
}

// countSkippedWithTokens counts and logs a record that carries usage
// Hardcount does not bill. label becomes a metric label, so it must be one of
// a fixed set: a call type in nonTokenCallTypes, the Vertex AI Live label of
// skipLabel, or "failure".
func (p *StandardLoggingPayload) countSkippedWithTokens(label string, u *Usage, msg string) {
	skippedWithTokens.WithLabelValues(label).Inc()
	var prompt, completion int64
	if u != nil { // nil for a failed call that carries a cost and no tokens
		prompt, completion = u.PromptTokens, u.CompletionTokens
	}
	slog.Warn(msg,
		"call_type", p.CallType, "route", p.route(), "model", p.Model,
		"prompt_tokens", prompt, "completion_tokens", completion, "response_cost", p.ResponseCost, "litellm_id", p.ID)
}

// keyPrefix is the start of each event's idempotency key: LiteLLM's call id.
// The id is also the request_id in LiteLLM's own spend log, so a call
// replayed from that log (docs/ops/runbook/litellm-spend-gap.md) gets the
// keys it was first stored under and does not bill twice. Add nothing else to
// the key: startTime, for one, is rounded in that log, so a replayed call
// would get a new key.
//
// An id over the limit is replaced by its SHA-256; a non-streamed
// /v1/responses id is over 400 characters. The limit is maxKeyPrefix, which
// leaves room for every ending. The call types in billedByIDBefore keep the
// higher maxKeyPrefixBefore, because calls are already stored under those
// ids. It leaves room only for ":input", so a call with a longer id that also
// needs ":cache_write_5m" is refused.
//
// LiteLLM takes the id of an embedding call and of a streamed Gemini call
// from the client's x-litellm-call-id header, and 1.83.9 a streamed
// /v1/messages call's too. Two such calls with the same header share an id,
// and the second is not billed. LiteLLM's own log drops it too.
func (p *StandardLoggingPayload) keyPrefix() string {
	limit := maxKeyPrefix
	if _, before := billedByIDBefore[p.CallType]; before {
		limit = maxKeyPrefixBefore
	}
	if utf8.RuneCountInString(p.ID) > limit {
		sum := sha256.Sum256([]byte(p.ID))
		return "sha256-" + hex.EncodeToString(sum[:])
	}
	return p.ID
}

// of returns the context_tier value for a call with these token counts. A
// prompt of exactly t.over tokens is in the lower tier.
//
// The prompt's length is prompt_tokens, or cache reads plus writes if that is
// larger: some records leave the cache out of prompt_tokens. Either way it is
// the shortest prompt the record allows, so a call is never put in the higher
// tier on a guess.
func (t promptTier) of(u *Usage) string {
	prompt := u.PromptTokens
	if c := u.cachedReadTokens() + u.cacheWriteTokens(); c > prompt {
		prompt = c
	}
	if prompt > t.over {
		return t.above
	}
	return t.upTo
}

// dimsWithTokenType returns a copy of base with token_type set. Each event
// needs its own map.
func dimsWithTokenType(base map[string]any, tokenType string) map[string]any {
	out := make(map[string]any, len(base)+1)
	for k, v := range base {
		out[k] = v
	}
	out["token_type"] = tokenType
	return out
}

// ErrMissingID is MapPayload's error for a record with no call id. A real
// LiteLLM proxy always sends one.
var ErrMissingID = fmt.Errorf("litellm: payload.id is required (each event's dedup key is built from it)")

// ErrMissingUser is MapPayload's error for a record that names no customer.
// The caller of LiteLLM must pass user=<the customer's external id>.
var ErrMissingUser = fmt.Errorf("litellm: payload.user is required (set user=<external_customer_id> on the litellm call)")

// ExternalIngest is one event as MapPayload makes it. It names the customer
// by external id and the meter by event name; persist looks both up once for
// the call.
type ExternalIngest struct {
	ExternalCustomerID string          `json:"external_customer_id"`
	EventName          string          `json:"event_name"`
	Quantity           decimal.Decimal `json:"quantity"`
	Dimensions         map[string]any  `json:"dimensions,omitempty"`
	IdempotencyKey     string          `json:"idempotency_key,omitempty"`
	Timestamp          *time.Time      `json:"timestamp,omitempty"`
	// ObservedCostMicros is LiteLLM's cost for this event's tokens, in
	// micro-dollars. nil means the provider_cost_rates table prices them.
	ObservedCostMicros *int64 `json:"observed_cost_micros,omitempty"`
}

// callTime is when the call ended, or else when it started. It is nil when
// the record has neither, and usage then takes the time of the request.
func (p *StandardLoggingPayload) callTime() *time.Time {
	for _, secs := range []float64{p.EndTime, p.StartTime} {
		if secs > 0 {
			t := unixSecondsToTime(secs)
			return &t
		}
	}
	return nil
}

func unixSecondsToTime(secs float64) time.Time {
	whole := int64(secs)
	nanos := int64((secs - float64(whole)) * 1e9)
	return time.Unix(whole, nanos).UTC()
}

// callCosts is LiteLLM's cost for each event of a call, in micro-dollars. nil
// means the provider_cost_rates table prices the event.
type callCosts struct {
	// input includes the cache writes when they stayed in the input event.
	input             *int64
	cacheRead, output *int64
	// write holds the cost of each cache_write_* token type.
	write map[string]*int64
}

// roleCosts splits LiteLLM's cost_breakdown into a cost for each event of the
// call. An event gets a cost only when the breakdown gives the cost of its
// own tokens. Otherwise its cost is nil, and the provider_cost_rates table
// prices it. cacheRead and writes are the tokens MapPayload took out of the
// input.
//
//   - input_cost covers the whole prompt. The input event gets what is left
//     after the cache reads and the cache writes, or their cost would count
//     twice. If either part's cost is missing, the input event gets none.
//   - cache_creation_cost is one figure for all the writes, so it is used
//     only when they have one lifetime, and never for 1-hour writes: LiteLLM
//     1.83.9 prices those at the 5-minute rate and leaves them out of
//     input_cost.
//   - A cost of 0 is kept: the call was free. That is not the same as nil, an
//     unknown cost. But when every part is 0 and response_cost is not, no
//     event gets a cost: LiteLLM 1.112.0 logs a streamed Gemini call so.
//   - Each part is multiplied by providerCostFactor, so a discount set in
//     LiteLLM counts and LiteLLM's own margin does not.
//
// Amounts round half up, as the rate table's do (internal/usage/postgres.go).
// The input cost is the difference of rounded amounts, so the events add up
// to the rounded input_cost.
func roleCosts(p StandardLoggingPayload, cacheRead int64, writes []cacheWrite) callCosts {
	b := p.CostBreakdown
	if b == nil || breakdownMissing(b, p.ResponseCost) {
		return callCosts{}
	}
	scale, ok := providerCostFactor(b)
	if !ok {
		return callCosts{}
	}
	micros := func(dollars float64) *int64 { return dollarsToMicros(dollars * scale) }

	var c callCosts
	c.output = micros(b.OutputCost)
	if b.CacheReadCost != nil {
		c.cacheRead = micros(*b.CacheReadCost)
	}

	// input_cost less the cache reads: fresh input and cache writes.
	withWrites := micros(b.InputCost)
	if withWrites != nil && cacheRead > 0 {
		withWrites = minus(withWrites, c.cacheRead)
	}
	if len(writes) == 0 {
		c.input = withWrites
		return c
	}

	if len(writes) != 1 || writes[0].tokenType == TokenTypeCacheWrite1h || b.CacheCreationCost == nil {
		return c
	}
	w := micros(*b.CacheCreationCost)
	c.input = minus(withWrites, w)
	if c.input != nil {
		c.write = map[string]*int64{writes[0].tokenType: w}
	}
	return c
}

// breakdownMissing reports whether the call cost something but every part of
// its breakdown is 0, so the parts were never filled in. LiteLLM's own margin
// is in responseCost too, and is left out: a free call with a margin is free.
// A guardrail's cost is also in responseCost but not in the breakdown, so a
// free call with a paid guardrail reads as missing.
func breakdownMissing(b *CostBreakdown, responseCost float64) bool {
	zero := func(c *float64) bool { return c == nil || *c == 0 }
	parts, ok := partsSum(b)
	return ok && parts == 0 && b.InputCost == 0 && b.OutputCost == 0 &&
		zero(b.CacheReadCost) && zero(b.CacheCreationCost) &&
		responseCost-float64(b.MarginTotalAmount) > partsTolerance
}

// partsSum adds up the breakdown's parts. ok is false when additional_costs
// cannot be read.
func partsSum(b *CostBreakdown) (sum float64, ok bool) {
	sum = b.InputCost + b.OutputCost + b.ToolUsageCost
	if len(b.AdditionalCosts) > 0 {
		var extra map[string]float64
		if err := json.Unmarshal(b.AdditionalCosts, &extra); err != nil {
			return 0, false
		}
		for _, v := range extra {
			sum += v
		}
	}
	return sum, true
}

// partsTolerance is how far apart, in dollars, two sums may be and still
// count as equal. It is far below a micro-dollar, and far above the rounding
// error of adding a few floats.
const partsTolerance = 1e-9

// providerCostFactor returns what to multiply LiteLLM's cost parts by to get
// what the provider charged. ok is false when they cannot give that, and the
// provider_cost_rates table then prices the call's events.
//
// LiteLLM can take a discount off a call's cost (cost_discount_config) and
// add a margin, a reseller's fee (cost_margin_config). The parts it logs may
// be from before or after either one, so compare their sum with the two
// totals it logs:
//   - No discount and no margin: 1, with nothing to compare.
//   - A discount outside 0 to 1, or a field that is not a number: not usable.
//   - The sum is original_cost: the parts are from before both, so 1 −
//     discount.
//   - The sum is total_cost: the discount is already in them, so 1. With a
//     margin they hold that too: not usable.
//   - The sum is neither: 1 without a discount, not usable with one.
func providerCostFactor(b *CostBreakdown) (float64, bool) {
	d, margin := float64(b.DiscountPercent), float64(b.MarginTotalAmount)
	if d == 0 && margin == 0 {
		return 1, true
	}
	if !(d >= 0 && d <= 1) || math.IsNaN(margin) || math.IsNaN(float64(b.OriginalCost)) {
		return 0, false
	}
	parts, ok := partsSum(b)
	if !ok {
		return 0, false
	}
	near := func(x, y float64) bool { return math.Abs(x-y) <= partsTolerance }
	switch {
	case near(parts, float64(b.OriginalCost)):
		return 1 - d, true
	case near(parts, b.TotalCost):
		return 1, margin == 0
	case d == 0:
		return 1, true
	}
	return 0, false
}

// minus is a − b. It is nil when either is unknown, or when b is more than a:
// a part cannot cost more than the whole, so neither can be trusted.
func minus(a, b *int64) *int64 {
	if a == nil || b == nil || *b > *a {
		return nil
	}
	d := *a - *b
	return &d
}

// dollarsToMicros converts dollars to micro-dollars, rounding half up. It
// returns nil for a negative or non-finite value, which is not a cost.
func dollarsToMicros(dollars float64) *int64 {
	if math.IsNaN(dollars) || math.IsInf(dollars, 0) || dollars < 0 {
		return nil
	}
	micros := int64(math.Floor(dollars*1e6 + 0.5))
	return &micros
}
