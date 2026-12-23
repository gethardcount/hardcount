package billing_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/testutil"
)

// spendResponses posts one /v1/responses record as LiteLLM 1.111.0 logs it:
// prompt_tokens holds the cache reads and writes, and the writes are split
// into 30-minute and 12-hour (responses/utils.py). It returns the answer.
func (rt *priceListTenant) spendResponses(id, model string, prompt, read, w30m, w12h, output int64) string {
	rt.t.Helper()
	body := fmt.Sprintf(`{
		"id":%q,"call_type":"aresponses","status":"success","model":%q,"custom_llm_provider":"openai",
		"end_user":"cus_fam","prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,
		"metadata":{"usage_object":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,
			"prompt_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d,"cache_creation_tokens":%d,
				"cache_creation_token_details":{"ephemeral_5m_input_tokens":null,"ephemeral_30m_input_tokens":%d,
					"ephemeral_1h_input_tokens":null,"ephemeral_12h_input_tokens":%d}}}},
		"endTime":%d}`,
		id, model, prompt, output, prompt+output, prompt, output, prompt+output,
		read, w30m+w12h, w30m+w12h, w30m, w12h, rt.periodStart.Add(15*24*time.Hour).Unix())
	req := httptest.NewRequest(http.MethodPost, "/spend", strings.NewReader(body)).WithContext(rt.authCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.handler.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		rt.t.Fatalf("/spend %s: status %d, body %s", id, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// checkLines compares the period's invoice with want, line by line.
func (rt *priceListTenant) checkLines(want map[string]int64) {
	rt.t.Helper()
	subtotal, lines := rt.close()
	var wantTotal int64
	for desc, cents := range want {
		wantTotal += cents
		if lines[desc] != cents {
			rt.t.Errorf("line %q = %d¢, want %d¢", desc, lines[desc], cents)
		}
	}
	if subtotal != wantTotal || len(lines) != len(want) {
		rt.t.Errorf("subtotal %d¢ over %d lines, want %d¢ over %d. Lines:%s", subtotal, len(lines), wantTotal, len(want), dumpLines(lines))
	}
}

// TestLiteLLM_OpenAILongPromptsAndCacheWrites: on a plan made from today's
// list, a GPT-5.6 Sol prompt of exactly 272,000 tokens bills every kind of
// token at the short rates, and one of 272,001 at the long rates (pricing
// page, 2026-12-13): input $5 / $10, cache read $0.50 / $1, 30-minute write
// $6.25 / $12.50, 12-hour write $12.50 / $25, output $30 / $45 per 1M. A
// name priced as gpt-5 before has its own price.
func TestLiteLLM_OpenAILongPromptsAndCacheWrites(t *testing.T) {
	db := testutil.SetupTestDB(t)
	rt := newPriceListTenantFor(t, db, "OpenAI Long Prompts Corp", []string{"openai"})
	rt.spendResponses("oa_short", "gpt-5.6-sol", 272_000, 100_000, 80_000, 40_000, 100_000)
	rt.spendResponses("oa_long", "openai/gpt-5.6-sol-2026-09-30", 272_001, 100_000, 80_000, 40_000, 100_000)
	rt.spendResponses("oa_codex", "gpt-5-codex", 1_000_000, 0, 0, 0, 0)
	rt.checkLines(map[string]int64{
		"Tokens (gpt-5.6-sol · input)":                              26,
		"Tokens (gpt-5.6-sol · cache_read)":                         5,
		"Tokens (gpt-5.6-sol · cache_write_30m)":                    50,
		"Tokens (gpt-5.6-sol · cache_write_12h)":                    50,
		"Tokens (gpt-5.6-sol · output)":                             300,
		"Tokens (prompt_over_272k · gpt-5.6-sol · input)":           52, // 52,001 tokens
		"Tokens (prompt_over_272k · gpt-5.6-sol · cache_read)":      10,
		"Tokens (prompt_over_272k · gpt-5.6-sol · cache_write_30m)": 100,
		"Tokens (prompt_over_272k · gpt-5.6-sol · cache_write_12h)": 100,
		"Tokens (prompt_over_272k · gpt-5.6-sol · output)":          450,
		"Tokens (gpt-5-codex · input)":                              125,
	})
}

// TestLiteLLM_OpenAIOnAPlanBeforeTheUpdate: a plan with v0.13.2's OpenAI
// prices, only {model, token_type}, between the upgrade and Update prices.
// A long prompt bills at that one rate, as before. The split cache writes
// and a name priced as gpt-5 before have no price, so they are not billed
// (the upgrade notes' exception).
func TestLiteLLM_OpenAIOnAPlanBeforeTheUpdate(t *testing.T) {
	db := testutil.SetupTestDB(t)
	rt := newPriceListTenant(t, db, "OpenAI Before Update Corp")
	for tokenType, cents := range map[string]string{"input": "0.0005", "cache_read": "0.00005", "output": "0.003"} {
		rt.priceRule(cents, map[string]string{"model": "gpt-5.6-sol", "token_type": tokenType})
	}
	rt.priceRule("0.000125", map[string]string{"model": "gpt-5", "token_type": "input"})
	rt.spendResponses("old_short", "gpt-5.6-sol", 272_000, 100_000, 80_000, 40_000, 100_000)
	rt.spendResponses("old_long", "gpt-5.6-sol", 272_001, 100_000, 80_000, 40_000, 100_000)
	rt.spendResponses("old_codex", "gpt-5-codex", 1_000_000, 0, 0, 0, 0)
	rt.checkLines(map[string]int64{
		"Tokens (gpt-5.6-sol · input)":      52, // 104,001 tokens at $5 / 1M
		"Tokens (gpt-5.6-sol · cache_read)": 10,
		"Tokens (gpt-5.6-sol · output)":     600,
	})
}
