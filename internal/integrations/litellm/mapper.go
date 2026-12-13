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

// EventNameTokens is the single canonical meter every provider mapper writes
// to (ADR-044). Token ROLE rides on the `token_type` dimension, NOT on the
// event name — so the ai_models price list (and the cost dashboard) sees one
// `tokens` meter grouped by {model, token_type}, and a new provider never
// re-opens a meter-shape mismatch.
const EventNameTokens = "tokens"

// Canonical token-role values for the `token_type` dimension (ADR-044). The
// vocabulary is shared by the recipes and every provider mapper. The LiteLLM
// mapper emits input, cache_read, output, and a cache_write_* type per
// cache lifetime: 5m and 1h for Anthropic, 30m and 12h for OpenAI.
const (
	TokenTypeInput         = "input"
	TokenTypeOutput        = "output"
	TokenTypeCacheRead     = "cache_read"
	TokenTypeCacheWrite5m  = "cache_write_5m"
	TokenTypeCacheWrite1h  = "cache_write_1h"
	TokenTypeCacheWrite30m = "cache_write_30m"
	TokenTypeCacheWrite12h = "cache_write_12h"
)

// keyRole is the ending of an event's key after the call id: its token
// type, except for OpenAI's writes, which end in write_30m and write_12h.
// Their token types are one character longer than cache_write_5m, so an id
// kept whole by keyPrefix could no longer fit; moving keyPrefix's limit
// instead would change the keys of calls already stored, and a resend of
// one would bill twice.
func keyRole(tokenType string) string {
	switch tokenType {
	case TokenTypeCacheWrite30m:
		return "write_30m"
	case TokenTypeCacheWrite12h:
		return "write_12h"
	}
	return tokenType
}

// nonTokenCallTypes are the LiteLLM call types Hardcount never bills as tokens:
// images, audio, realtime, moderation, rerank, search, OCR, video, batches,
// files, fine-tuning, assistants, vector stores, containers, evals, skills,
// MCP, A2A, response retrieval and management, and names that never label a
// model call. Exact strings. Any other call type, including one LiteLLM adds
// later, bills on its token counts; a model with no price then shows as
// unpriced usage, not a charge.
//
// The list is every "skip" row of testdata/litellm-1.83.9-call-types.tsv,
// the inventory of call_type strings found in the LiteLLM 1.83.9 wheel by
// testdata/list_call_types.py (the sources it reads are listed there);
// TestCallTypeInventory keeps the two equal. acreate and create are not on
// it: they name a vector-store create, which carries no tokens, and a Google
// Interactions create through the SDK, which does.
// A skipped record that carries tokens is logged and counted, so a call
// type that starts carrying usage is seen, not billed at a guessed price.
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

// billedByIDBefore are the call types Hardcount billed before 2026-10-22. Their
// keys are <id>:<role> whatever the id's length, so a record stored before
// then deduplicates if it is ever sent again (see keyPrefix).
var billedByIDBefore = map[string]struct{}{
	"completion": {}, "acompletion": {}, "chat": {}, "chat.completion": {},
	"embedding": {}, "aembedding": {}, "text_completion": {}, "atext_completion": {},
}

// vertexLiveRoute is the proxy route of Vertex AI Live, a WebSocket
// pass-through whose record adds text and audio tokens together under the
// call type pass_through_endpoint. Audio is priced unlike text, so those
// records are skipped like _arealtime (open decision D7).
const vertexLiveRoute = "/vertex_ai/live"

// maxKeyPrefix is the longest key prefix that leaves room for the longest
// role suffix (":cache_write_5m") within domain.MaxIdempotencyKeyLen.
const maxKeyPrefix = domain.MaxIdempotencyKeyLen - len(":"+TokenTypeCacheWrite5m)

// SkipReason says why a record maps to no events. The handler counts every
// skipped record in SpendResponse.Skipped.
type SkipReason string

const (
	// SkipNotTokenBearing: a call type on the skip list (nonTokenCallTypes),
	// or a Vertex AI Live record. Image generation, moderation, audio, ...
	SkipNotTokenBearing SkipReason = "not_token_bearing"
	// SkipFailure: LiteLLM reports the call failed (status "failure").
	// Hardcount bills no failed call. Most carry no tokens; one that carries
	// tokens or a cost, such as a stream cut off part-way, is counted and
	// logged as skipped with tokens.
	SkipFailure SkipReason = "failure"
	// SkipCacheHit: LiteLLM answered from its own response cache. The
	// provider charged nothing; LiteLLM's response_cost is 0.
	SkipCacheHit SkipReason = "cache_hit"
	// SkipNoTokens: the record carries no token counts.
	SkipNoTokens SkipReason = "no_tokens"
)

// Mapping is what MapPayload makes of one record: the call's events, or the
// reason it has none.
type Mapping struct {
	// Events are the call's usage events, one per present token role.
	Events []ExternalIngest
	// Legacy is the same call with its cache writes left inside the input
	// event: input = prompt − cache_read, no write events, and that input's
	// cost. Set only when the call has cache writes that Events splits off.
	// A resend of a call first stored that way must be stored that way
	// again, or the writes bill twice; the store decides which applies from
	// the row already under LegacyKey
	// (usage.PostgresStore.IngestCallResolvingHeld).
	//
	// This is not only the shape the mapper wrote before the cache-write
	// split (2026-10-22, and 2026-12-13 for OpenAI's writes). MapPayload
	// still writes it today for any record whose cache writes it cannot
	// split by lifetime (the len(writes) == 0 return below: Events is then
	// this same mapping). One call can arrive both ways: a record with flat
	// cache counts, such as one rebuilt by hand for a replay, and the full
	// record with the split. So the pair must stay even though no supported
	// database predates the split.
	// Removing it bills the writes twice on such a resend (checked
	// 2026-11-10: the hand-built record maps to [input, output], the full
	// one to [input, cache_write_5m, cache_write_1h, output], and Legacy of
	// the second equals the first).
	Legacy []ExternalIngest
	// LegacyKey is the call's input key, which Events and Legacy both
	// carry with different quantities. Set with Legacy.
	LegacyKey string
	// Skip is why Events is empty, when the record bills nothing for a
	// reason other than zero token counts.
	Skip SkipReason
}

// modelFamilies maps a normalized model id (lower-cased, provider-prefix
// stripped) to the canonical FAMILY token that the pricing recipes key their
// rules on (ADR-044: model normalization lives in the provider mapper, never
// the matcher). LiteLLM forwards the model string verbatim — a dated snapshot
// (claude-3-5-sonnet-20241022), a provider-prefixed string (azure/gpt-4o-mini),
// or a friendly alias — and the matcher does exact `properties @> dimension_match`
// (the industry-standard primitive: Orb/Lago/OpenMeter/Metronome all match
// exact strings, none family-match). So we canonicalize HERE: match the
// normalized id to a family, then emit the family on the `model` dimension
// (and the raw string on `model_raw` for audit).
//
// Entries are id → recipe-token. The id is in real (dashed) API form; the
// recipe token is whatever the list's price uses (note the anthropic block
// keys "claude-3.5-sonnet" with a DOT). Keep in sync with the ai_models
// list's `dimension_match.model` values.
//
// An id matches only exactly, or with a date or version ending
// (claudeSnapshot, openaiSnapshot). An unknown name, such as claude-opus-4-9
// or gpt-6.1-sol-healthcare, keeps its raw name and is not priced: it is
// never priced as another model. So every model with a price needs its own
// entry here, and order does not matter.
var modelFamilies = []modelFamily{
	// Current Anthropic lineup (pricing page checked 2026-11-23).
	{"claude-fable-5-2", "claude-fable-5.2"},
	{"claude-mythos-5-2", "claude-mythos-5.2"},
	{"claude-fable-5-1", "claude-fable-5.1"},
	{"claude-mythos-5-1", "claude-mythos-5.1"},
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
	// Legacy Anthropic families — proxies mid-migration still route
	// them; removing a detection prefix silently un-families live
	// traffic (the model dim falls back to the raw id and no recipe
	// rule matches). claude-3-7-sonnet is deliberately ABSENT: retired
	// 2026-02-19 with no published price, so a recipe rule for it would
	// carry an invented rate — its traffic keeps the raw id and surfaces
	// as unmatched usage on the operator card instead (post-#551 loud).
	{"claude-opus-4-1", "claude-opus-4.1"},
	// claude-opus-4-0 and claude-sonnet-4-0 are Anthropic's aliases for
	// Opus 4 and Sonnet 4. "-0" is not a snapshot ending, so each needs
	// its own entry.
	{"claude-opus-4-0", "claude-opus-4"},
	{"claude-opus-4", "claude-opus-4"},
	{"claude-sonnet-4-0", "claude-sonnet-4"},
	{"claude-sonnet-4", "claude-sonnet-4"},
	{"claude-3-5-sonnet", "claude-3.5-sonnet"},
	{"claude-3-5-haiku", "claude-3.5-haiku"},
	{"claude-3-opus", "claude-3-opus"},
	{"claude-3-sonnet", "claude-3-sonnet"},
	{"claude-3-haiku", "claude-3-haiku"},
	// OpenAI: models on OpenAI's pricing page, read 2026-12-13, then models
	// no longer on it. An OpenAI id matches only
	// exactly or with a date or version ending (openaiSnapshot), as a Claude
	// id does, so every model with a price needs its own entry.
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
// the token the recipes key their rules on.
type modelFamily struct {
	id, recipeToken string
}

// promptTiers lists, by recipe token, the models whose price depends on the
// prompt's length. Their events carry context_tier; other models' events
// never do, so no existing rule's match changes.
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

// openaiWriteFee lists, by recipe token, the OpenAI models that charge for
// cache writes: GPT-5.6 and later (prompt-caching guide, 2026-12-13).
// OpenAI bills the writes of its other models as input, so the mapper
// leaves them in the input event (writesAreInput).
var openaiWriteFee = map[string]bool{
	"gpt-6.3-astra": true, "gpt-6.2-astra": true, "gpt-6.2-sol": true, "gpt-6.1-sol": true,
	"gpt-6.1-terra": true, "gpt-6-astra": true, "gpt-6-sol": true, "gpt-6-luna": true,
	"gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
}

// writesAreInput reports whether a known family's cache writes bill as
// input: an OpenAI model without a cache-write fee. Claude models and
// unknown names split their writes.
func writesAreInput(f modelFamily, known bool) bool {
	return known && !strings.HasPrefix(f.id, "claude-") && !openaiWriteFee[f.recipeToken]
}

// promptTier is a model's two prices by prompt length. A prompt counts
// input, cache reads and cache writes (Anthropic's pricing page, "Long
// context pricing"; LiteLLM compares OpenAI's prompt_tokens, which holds
// all three). A long prompt puts every token of the call, output too, at
// the higher price, as both providers bill it.
type promptTier struct {
	// over: a prompt of more tokens than this takes the higher price.
	over int64
	// upTo and above are the context_tier values of the two tiers.
	upTo, above string
}

// The context_tier dimension: set on the events of a model whose price
// depends on the prompt's length.
const (
	DimContextTier      = "context_tier"
	ContextTierUpTo100k = "prompt_up_to_100k"
	ContextTierOver100k = "prompt_over_100k"
	ContextTierUpTo272k = "prompt_up_to_272k"
	ContextTierOver272k = "prompt_over_272k"
)

// providerPrefixes are stripped before family matching, repeatedly and in
// any order, until none is left. A LiteLLM spend log carries the routing
// provider and the route (bedrock/converse/...), the Bedrock model prefix
// (anthropic.) and a Bedrock cross-region prefix. The cross-region list is
// LiteLLM 1.83.9's own (llms/bedrock/common_utils.py). azure_ai/ is
// Microsoft Foundry, which Anthropic rates at its standard prices.
var providerPrefixes = []string{
	"bedrock/", "converse/", "invoke/", "vertex_ai/", "azure_ai/", "azure/",
	"openai/", "anthropic/", "anthropic.",
	"global.", "us-gov.", "us.", "eu.", "apac.", "jp.", "au.",
}

// bedrockThroughput is a Bedrock provisioned-throughput ending, such as the
// ":51k" of anthropic.claude-3-5-sonnet-20241022-v2:0:51k. LiteLLM drops it
// the same way.
var bedrockThroughput = regexp.MustCompile(`(:\d+):\d+k$`)

// openaiSnapshot is the ending an OpenAI id may carry and still be that
// model: none, a date (-2025-08-07, or -0125 on older models), or a version
// (-v2, as in text-embedding-ada-002-v2). Any other ending names another
// model, such as gpt-5-pro or gpt-4o-transcribe.
var openaiSnapshot = regexp.MustCompile(`^(?:-\d{4}-\d{2}-\d{2}|-\d{4}|-v\d+)?$`)

// claudeSnapshot is the ending a Claude id may carry and still be that model:
// none, a date (-20250929), a Bedrock version (-v1, -v1:0, -20250929-v1:0), a
// Google Cloud date or default (@20250805, @default, -v2@20241022), or the
// old API -latest alias.
var claudeSnapshot = regexp.MustCompile(`^(?:(?:-\d{8})?(?:-v\d+(?::\d+)?)?|(?:-v\d+)?@(?:\d{8}|default)|-latest)$`)

// normalizeModel lower-cases the raw model string and strips provider
// prefixes and a Bedrock throughput ending.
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

// matchesFamily reports whether the normalized id s belongs to family f:
// the family's id plus nothing or a snapshot ending (claudeSnapshot for a
// Claude family, openaiSnapshot for the others, all OpenAI's).
// So gpt-5-pro, a model with its own rates, is not priced as gpt-5.
func matchesFamily(f modelFamily, s string) bool {
	if !strings.HasPrefix(s, f.id) {
		return false
	}
	if strings.HasPrefix(f.id, "claude-") {
		return claudeSnapshot.MatchString(s[len(f.id):])
	}
	return openaiSnapshot.MatchString(s[len(f.id):])
}

// lookupFamily resolves a raw LiteLLM model string to its family, or false
// if no known family matches. At most one family can match a name, so the
// order of modelFamilies does not matter (TestLookupFamily_OneFamilyPerName).
func lookupFamily(raw string) (modelFamily, bool) {
	s := normalizeModel(raw)
	for _, f := range modelFamilies {
		if matchesFamily(f, s) {
			return f, true
		}
	}
	return modelFamily{}, false
}

// MapPayload converts a single LiteLLM StandardLoggingPayload into the
// call's usage events.
//
// Mapping (per ADR-044, superseding ADR-033's two-meter shape), all on the
// `tokens` meter with the role on the token_type dimension:
//
//	prompt − cache_read − cache writes → input
//	prompt_tokens_details.cached_tokens → cache_read
//	cache_creation_token_details.ephemeral_5m_input_tokens → cache_write_5m
//	cache_creation_token_details.ephemeral_1h_input_tokens → cache_write_1h
//	cache_creation_token_details.ephemeral_30m_input_tokens → cache_write_30m
//	cache_creation_token_details.ephemeral_12h_input_tokens → cache_write_12h
//	completion_tokens → output
//
// The checks run in this order, each before the next:
//   - status is "failure": skipped. A failed call bills nothing. If it
//     carries tokens or a cost, as a stream cut off part-way does, a WARN
//     and hardcount_litellm_skipped_with_tokens_total{call_type="failure"}
//     show it. Proxy-only errors carry the URL path as their
//     call type; they are failures, so this check must stay first.
//   - cache_hit is true (LiteLLM's response cache answered): skipped. Its
//     cost_breakdown holds what the call would have cost; the provider
//     charged nothing.
//   - call_type is on the skip list (image generation, moderation, ...), or
//     the record is Vertex AI Live audio: skipped. If it carries tokens, a
//     WARN names the call type and hardcount_litellm_skipped_with_tokens_total
//     counts it.
//   - no token counts: skipped, no events. Before the user check, so a
//     record with nothing to bill and no user is not an error.
//   - no user: ErrMissingUser. The adapter refuses to bill anonymous usage
//     to an unknown customer; operators set user="<external_customer_id>".
//   - no id: ErrMissingID
//
// Any call type not on the skip list bills on its token counts, including
// one LiteLLM adds later. That is the rule: skip only known non-token call
// types.
//
// ExternalIngest.ExternalCustomerID carries the EXTERNAL id; the handler
// resolves it to the internal customer_id once per call.
func MapPayload(p StandardLoggingPayload) (Mapping, error) {
	u := p.tokenUsage()
	hasTokens := u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0)
	if strings.EqualFold(strings.TrimSpace(p.Status), "failure") {
		if hasTokens || p.ResponseCost > 0 {
			p.countSkippedWithTokens(skipLabelFailure, u, "Hardcount does not bill a failed call, such as a stream cut off part-way")
		}
		return Mapping{Skip: SkipFailure}, nil
	}
	if p.CacheHit != nil && *p.CacheHit {
		return Mapping{Skip: SkipCacheHit}, nil
	}
	if label, skip := p.skipLabel(); skip {
		if hasTokens {
			p.countSkippedWithTokens(label, u, "Hardcount does not bill this call type")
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
	// The customer lookup fails on a NUL character on every resend.
	if err := usage.CheckNoNUL("user", user); err != nil {
		return Mapping{}, err
	}
	// Every event key is built from the call id. Without one, every id-less
	// call in a tenant would share the keys ":input", ":output" and
	// ":cache_read", and all but the first would be dropped as duplicates.
	if p.ID == "" {
		return Mapping{}, ErrMissingID
	}

	// Event timestamp: EndTime (when the call completed), else StartTime,
	// unix seconds to the sub-second. With neither it stays nil, and usage
	// dates the call at the request's instant.
	var ts *time.Time
	switch {
	case p.EndTime > 0:
		t := unixSecondsToTime(p.EndTime)
		ts = &t
	case p.StartTime > 0:
		t := unixSecondsToTime(p.StartTime)
		ts = &t
	}

	// Canonical model family on `model` (what recipe rules match), raw string
	// preserved on `model_raw` for audit/reconciliation (ADR-044 model
	// normalization in the mapper). An unknown model keeps its raw string on
	// `model` and is logged loudly — we never invent a family, which would
	// mis-price; it has no price until a rule for that name exists, and shows
	// as unpriced usage meanwhile.
	fam, known := lookupFamily(p.Model)
	modelDim := fam.recipeToken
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
	if tier, ok := promptTiers[fam.recipeToken]; known && ok {
		dims[DimContextTier] = tier.of(u)
	}
	// Forward useful operator-set metadata into dimensions, where a
	// price's dimension_match can name them. We promote `team_id` and `tags`
	// specifically because LiteLLM's spend page uses them as the
	// primary slice axes; everything else stays in the event's
	// metadata column for audit.
	if p.Metadata != nil {
		if v, ok := p.Metadata["team_id"]; ok {
			dims["team_id"] = v
		}
		// request_tags is list-typed on LiteLLM's wire ([]any after JSON
		// decode), but usage ingest accepts scalar dimension values only
		// (validateDimensions) — passing the array through rejected EVERY
		// token event on tagged calls, silently unbilling that traffic
		// (front-door audit 2026-07-05). Join to a stable comma-separated
		// string; scalars pass through unchanged.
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

	// One event per present role on the single `tokens` meter, role carried as
	// the `token_type` dimension (ADR-044). Roles are ADDITIVE-DISJOINT:
	// prompt_tokens INCLUDES cache-read tokens and, for Anthropic, cache-write
	// tokens, so the uncached input is the remainder. The mapper does this
	// split (the engine never does role math).
	cacheRead := u.cachedReadTokens()
	uncached := u.PromptTokens - cacheRead
	if uncached < 0 {
		// Malformed payload (cached > prompt). Don't emit a negative quantity;
		// fall back to billing the whole prompt as uncached input.
		uncached = u.PromptTokens
		cacheRead = 0
	}

	// Cache writes: each lifetime is its own role, priced by the list at
	// 1.25x (5m, 30m), 2x (1h) or 2.5x (12h) input. When the split cannot
	// be trusted the writes stay inside input (1.0x), the pre-split
	// mapping, and the fallback is counted where an operator can see it.
	// A model whose writes bill as input keeps them there, uncounted.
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
		// LiteLLM priced cache writes the usage does not count: the bridged
		// /v1/responses record a post_call guardrail makes the proxy log
		// (open decision D3). The writes are inside input, as before; this
		// makes that visible.
		reason = UnsplitNoCount
	}
	if reason != "" {
		cacheWriteUnsplit.WithLabelValues(metricProvider(p.CustomLLMProvider), reason).Inc()
		slog.Warn("litellm: cache-write tokens have no usable split by lifetime — billed as input tokens, below the provider's cache-write price (hardcount_litellm_cache_write_unsplit_total)",
			"reason", reason, "cache_creation_tokens", u.cacheWriteTokens(),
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
			Metadata:           buildEventMetadata(p, tokenType),
			ObservedCostMicros: cost,
		}
	}
	costs := roleCosts(p, cacheRead, writes)
	if reason == UnsplitNoCount {
		// LiteLLM's input_cost covers writes Hardcount cannot see or split, so
		// it is not the input event's cost; the rate table prices it.
		costs.legacyInput = nil
	}

	// mapping is the call's events with uncached input `input` and the
	// given writes.
	mapping := func(input int64, writes []cacheWrite, inputCost *int64) []ExternalIngest {
		out := make([]ExternalIngest, 0, 3+len(writes))
		// With writes split off, the input event is emitted even at 0: its
		// key is the claim that a replay of a pre-split record collides with.
		if input > 0 || len(writes) > 0 {
			out = append(out, ev(TokenTypeInput, input, inputCost))
		}
		if cacheRead > 0 {
			out = append(out, ev(TokenTypeCacheRead, cacheRead, costs.cacheRead))
		}
		for _, w := range writes {
			out = append(out, ev(w.tokenType, w.tokens, costs.write[w.tokenType]))
		}
		if u.CompletionTokens > 0 {
			out = append(out, ev(TokenTypeOutput, u.CompletionTokens, costs.output))
		}
		return out
	}

	if len(writes) == 0 {
		return Mapping{Events: mapping(uncached, nil, costs.legacyInput)}, nil
	}
	return Mapping{
		Events:    mapping(uncached-written, writes, costs.input),
		Legacy:    mapping(uncached, nil, costs.legacyInput),
		LegacyKey: prefix + ":" + TokenTypeInput,
	}, nil
}

// skipLabelFailure is the call_type label under which a failed call that
// carries tokens or a cost is counted in skippedWithTokens.
const skipLabelFailure = "failure"

// countSkippedWithTokens counts a skipped record that carries tokens or a
// cost in hardcount_litellm_skipped_with_tokens_total and logs a WARN, so
// usage Hardcount does not bill is seen. label must come from a bounded set:
// a skip-list key, the Live label or skipLabelFailure.
func (p *StandardLoggingPayload) countSkippedWithTokens(label string, u *Usage, why string) {
	skippedWithTokens.WithLabelValues(label).Inc()
	var prompt, completion int64
	if u != nil {
		prompt, completion = u.PromptTokens, u.CompletionTokens
	}
	slog.Warn("litellm: skipped a record that carries tokens; "+why+" (hardcount_litellm_skipped_with_tokens_total)",
		"call_type", p.CallType, "route", p.route(), "model", p.Model,
		"prompt_tokens", prompt, "completion_tokens", completion, "response_cost", p.ResponseCost, "litellm_id", p.ID)
}

// keyPrefix is what every event key of the record starts with, before
// ":<token_type>": LiteLLM's call id. It is also the request_id of the
// call's row in LiteLLM's own spend log (LiteLLM_SpendLogs, where it is the
// primary key), so a record rebuilt from that log for a replay
// (docs/ops/runbook/litellm-spend-gap.md) gets the keys of the record Hardcount
// already stored. Nothing else goes into the key: the spend log keeps times
// to the millisecond only, so a key with startTime in it billed every
// replayed call a second time.
//
// On a streamed /v1/messages or Gemini stream record LiteLLM 1.83.9 sets the
// id to the client's x-litellm-call-id header, so two calls that send the
// same header share an id. The second deduplicates, as it does in LiteLLM's
// own spend log (decision D6, 2026-10-23: never bill twice).
//
// For the call types first billed on 2026-10-22, an id that would push a key
// past 255 characters (a non-streamed /v1/responses id is 400+) is replaced
// by its SHA-256, so the hold path accepts the key and a resend or replay
// still deduplicates.
func (p *StandardLoggingPayload) keyPrefix() string {
	if _, before := billedByIDBefore[p.CallType]; before {
		return p.ID
	}
	if utf8.RuneCountInString(p.ID) > maxKeyPrefix {
		sum := sha256.Sum256([]byte(p.ID))
		return "sha256-" + hex.EncodeToString(sum[:])
	}
	return p.ID
}

// of is the context_tier value of a call with these token counts. The prompt
// is the larger of prompt_tokens and the cache reads plus writes: LiteLLM
// 1.83.9 counts the cache in prompt_tokens, and on a record that does not
// (see cacheWriteSplit), the cache alone still sets a floor. Either way the
// value is the smallest prompt the record allows, so a call is never put in
// the higher tier on a guess, and a long prompt is never billed at the lower
// price because of how the record counted it. Exactly `over` tokens is the
// lower tier ("up to 100,000"). LiteLLM puts an OpenAI call in the long
// tier on prompt_tokens > 272,000 (llm_cost_calc/utils.py, 1.83.9 and
// 1.111.0), the same line, so its cost and the price agree.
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

// dimsWithTokenType returns a copy of base with token_type set, so the two
// per-role events don't share (and overwrite) one dimensions map.
func dimsWithTokenType(base map[string]any, tokenType string) map[string]any {
	out := make(map[string]any, len(base)+1)
	for k, v := range base {
		out[k] = v
	}
	out["token_type"] = tokenType
	return out
}

// ErrMissingUser is returned by MapPayload when the LiteLLM payload
// has no `user` field set. Operators must configure their LiteLLM
// callers to pass user=<external_customer_id>; without it the
// adapter has no customer to attribute the spend to.
// ErrMissingID is returned by MapPayload when the payload has no call id,
// which every event key is built from. Real LiteLLM proxies always send one.
var ErrMissingID = fmt.Errorf("litellm: payload.id is required (each event's dedup key is built from it)")

var ErrMissingUser = fmt.Errorf("litellm: payload.user is required (set user=<external_customer_id> on the litellm call)")

// ExternalIngest is the adapter's intermediate shape — uses the
// EXTERNAL customer id and event name. The handler resolves these to
// internal IDs via the existing usage ingest path. Mirrors the
// existing usage.IngestRequest body shape so the resolver is shared.
type ExternalIngest struct {
	ExternalCustomerID string          `json:"external_customer_id"`
	EventName          string          `json:"event_name"`
	Quantity           decimal.Decimal `json:"quantity"`
	Dimensions         map[string]any  `json:"dimensions,omitempty"`
	IdempotencyKey     string          `json:"idempotency_key,omitempty"`
	Timestamp          *time.Time      `json:"timestamp,omitempty"`
	Metadata           map[string]any  `json:"metadata,omitempty"`
	// ObservedCostMicros is LiteLLM's OWN cost for this one half, in
	// micro-dollars — the ADR-079 D4 fast-follow, set only where D4 permits
	// (see observedCostMicros). nil means "fall to rate-table inference".
	ObservedCostMicros *int64 `json:"observed_cost_micros,omitempty"`
}

// buildEventMetadata composes the per-event metadata blob: LiteLLM's
// own metadata + a hardcount.* namespace for adapter-injected context
// (cost figures, source identifier). Operator can query usage events
// by metadata in the audit dashboard.
func buildEventMetadata(p StandardLoggingPayload, half string) map[string]any {
	out := map[string]any{
		"hardcount.source":     "litellm",
		"hardcount.litellm_id": p.ID,
		"hardcount.call_type":  p.CallType,
		"hardcount.token_half": half, // the token_type
	}
	if p.ResponseCost > 0 {
		out["hardcount.litellm_response_cost_usd"] = p.ResponseCost
	}
	if p.CostBreakdown != nil {
		// Surface the relevant half's cost. LiteLLM reports dollars-
		// as-float; we store verbatim so cost reconciliation against
		// the provider invoice is trivial.
		switch half {
		case "input":
			if p.CostBreakdown.InputCost > 0 {
				out["hardcount.litellm_cost_usd"] = p.CostBreakdown.InputCost
			}
		case "output":
			if p.CostBreakdown.OutputCost > 0 {
				out["hardcount.litellm_cost_usd"] = p.CostBreakdown.OutputCost
			}
		}
	}
	// Forward LiteLLM's own metadata under a namespaced key so it
	// doesn't collide with our hardcount.* keys. Operators can still
	// query by `metadata->litellm_metadata->>team_id` etc.
	if len(p.Metadata) > 0 {
		out["litellm_metadata"] = p.Metadata
	}
	return out
}

func unixSecondsToTime(secs float64) time.Time {
	whole := int64(secs)
	nanos := int64((secs - float64(whole)) * 1e9)
	return time.Unix(whole, nanos).UTC()
}

// callCosts is LiteLLM's own cost for each role of one call, in
// micro-dollars; nil means "fall back to the rate table" (see roleCosts).
type callCosts struct {
	// input is the fresh input's cost with the writes split off;
	// legacyInput is the input cost with the writes inside (the pre-split
	// mapping, and the fallback when the writes could not be split).
	input, legacyInput *int64
	cacheRead, output  *int64
	// write is the cost of the writes of each cache_write_* token type.
	write map[string]*int64
}

// roleCosts returns LiteLLM's own cost for the tokens of each event of one
// call, from cost_breakdown. cacheRead and writes are what the mapper split
// off the prompt (none when it did not split).
//
// It encodes ADR-079 D4, and every clause is load-bearing:
//
//   - Only CostBreakdown is eligible, and each event gets the cost of its own
//     tokens. A single call fans out to up to five events, so stamping any
//     whole-call figure on each would multi-count COGS.
//   - ResponseCost is a whole-call figure and is therefore NEVER used here,
//     however tempting it is as a fallback when CostBreakdown is absent.
//   - input_cost covers the whole prompt, cache reads and cache writes
//     included (LiteLLM's logging spec: cache_read_cost and
//     cache_creation_cost are "reported as a subset of input_cost"). So the
//     cache_read event gets cache_read_cost, the write event of a call that
//     wrote one lifetime other than 1h gets cache_creation_cost, and the
//     input event gets input_cost minus both.
//     Before 2026-10-14 the input event took all of input_cost while the
//     cache_read event was costed again from the rate table, which counted
//     cache reads twice.
//   - When cache reads happened but cache_read_cost is absent, input_cost
//     cannot be split, so both input-side events fall to the rate table. The
//     same holds for split-off writes without cache_creation_cost, and for
//     writes of two lifetimes, which cache_creation_cost adds together.
//   - With 1-hour writes, LiteLLM 1.83.9's figures are not the provider's
//     cost: cache_creation_cost prices every write at the 5-minute rate
//     (cost_calculator.py), and input_cost leaves the 1-hour writes out
//     (observed: 0.153 for 1,000 fresh + 40,000 5m + 60,000 1h tokens on
//     claude-sonnet-4-5, against 0.513). The input and write events then
//     fall to the rate table; a stamped figure would be a made-up COGS.
//     OpenAI's 30m and 12h writes come only from LiteLLM 1.111.0 or later,
//     which prices each lifetime at its own rate (calculate_cache_writing_cost),
//     so a call with writes of one of them is stamped.
//   - Non-finite or negative values are rejected rather than clamped. A NaN
//     would otherwise become a garbage int64 and silently corrupt margin;
//     falling back to the rate table is the honest answer.
//   - Zero is a real answer (a free/credited call), not "absent" — it is
//     stamped as 0 with source 'observed' rather than dropped, so the margin
//     card can tell "cost was zero" from "we don't know the cost".
//   - Each part is multiplied by providerCostFactor before it is rounded,
//     so a provider discount set in LiteLLM counts and LiteLLM's margin
//     does not. An event priced from the rate table takes no
//     discount: the table holds the operator's own costs.
//
// Dollars-float to micro-dollars uses ROUND HALF UP, matching the rate-table
// path's ROUND() in internal/usage/postgres.go so the two sources agree at
// the boundary. The input share is the difference of the rounded figures,
// so the events of one call add up to the rounded input_cost (times the
// factor).
func roleCosts(p StandardLoggingPayload, cacheRead int64, writes []cacheWrite) callCosts {
	b := p.CostBreakdown
	if b == nil {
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

	// The input cost with the writes inside: input_cost minus the reads.
	c.legacyInput = micros(b.InputCost)
	if c.legacyInput != nil && cacheRead > 0 {
		c.legacyInput = minus(c.legacyInput, c.cacheRead)
	}

	if len(writes) != 1 || writes[0].tokenType == TokenTypeCacheWrite1h || b.CacheCreationCost == nil {
		return c
	}
	w := micros(*b.CacheCreationCost)
	c.input = minus(c.legacyInput, w)
	if c.input != nil {
		c.write = map[string]*int64{writes[0].tokenType: w}
	}
	return c
}

// partsTolerance is how far apart, in dollars, two sums of LiteLLM's figures
// may be and still count as equal: a thousandth of the micro-dollar a stamp
// keeps. Float error on a sum of a few costs under $10,000 is below 1e-11.
const partsTolerance = 1e-9

// providerCostFactor returns the factor that turns LiteLLM's parts of a call
// into what the provider charged, after a discount set in LiteLLM
// (cost_discount_config). ok is false when the parts are not a provider
// cost; the call's events then take the rate table.
//
// LiteLLM takes the discount off the call's total, then adds its margin
// (cost_margin_config), a reseller's fee. So the factor is never
// total_cost / original_cost. With a discount or a margin, it checks what
// the parts add up to (input + output + tool + additional costs, as LiteLLM
// sums original_cost in 1.83.9 and 1.112.3):
//
//   - No discount and no margin: 1, unchecked, so such a record stamps as
//     it always has.
//   - original_cost: the parts are before the discount and the margin, as
//     LiteLLM logs a call it prices. → 1 − discount.
//   - total_cost, no margin: LiteLLM split its discounted total into them
//     (_adjusted_provider_billed_cost, from 1.109, for an upstream that
//     reports usage.cost). → 1.
//   - total_cost, with a margin: they hold the margin. → not usable.
//   - Anything else: → 1 without a discount, so other charges LiteLLM adds
//     to total_cost leave today's figures alone; not usable with one.
//   - A discount below 0 or above 1, or a field that is not a number:
//     → not usable.
func providerCostFactor(b *CostBreakdown) (float64, bool) {
	d, margin := float64(b.DiscountPercent), float64(b.MarginTotalAmount)
	if d == 0 && margin == 0 {
		return 1, true
	}
	if !(d >= 0 && d <= 1) || math.IsNaN(margin) || math.IsNaN(float64(b.OriginalCost)) {
		return 0, false
	}
	parts := b.InputCost + b.OutputCost + b.ToolUsageCost
	if len(b.AdditionalCosts) > 0 {
		var extra map[string]float64
		if err := json.Unmarshal(b.AdditionalCosts, &extra); err != nil {
			return 0, false
		}
		for _, v := range extra {
			parts += v
		}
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

// minus is a − b, or nil when either is unknown or b exceeds a (the figures
// do not nest, so neither is trustworthy).
func minus(a, b *int64) *int64 {
	if a == nil || b == nil || *b > *a {
		return nil
	}
	d := *a - *b
	return &d
}

// dollarsToMicros converts LiteLLM's dollars-as-float to micro-dollars,
// rounding half up, or returns nil for a value that is not a real cost.
func dollarsToMicros(dollars float64) *int64 {
	if math.IsNaN(dollars) || math.IsInf(dollars, 0) || dollars < 0 {
		return nil
	}
	micros := int64(math.Floor(dollars*1e6 + 0.5))
	return &micros
}
