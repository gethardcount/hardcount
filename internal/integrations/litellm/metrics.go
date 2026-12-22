package litellm

import "github.com/prometheus/client_golang/prometheus"

// cacheWriteUnsplit counts calls whose cache-write tokens could not be split
// by cache lifetime and were billed as input instead (the fallback in
// MapPayload). A rising count means cache writes are billed at the input
// price, below what the provider charges.
var cacheWriteUnsplit *prometheus.CounterVec

// skippedWithTokens counts records Hardcount skips although they carry
// tokens: calls of a type it does not bill (images, audio, realtime, batch
// results, A2A, ...), and failed calls that carry tokens or a cost, under
// call_type "failure". The label is a skip-list key, the Vertex AI Live label
// or "failure", never a free string from the payload, so it is bounded.
var skippedWithTokens *prometheus.CounterVec

// refusedCalls counts calls Hardcount refused inside a 200 (logRefused), by
// reason.
var refusedCalls *prometheus.CounterVec

// The reasons of refusedCalls.
const (
	refusedCustomerNotFound = "customer_not_found"
	refusedMeterNotFound    = "meter_not_found"
	refusedNoCustomer       = "no_customer"
	refusedInvalid          = "invalid"
)

func init() {
	refusedCalls = register(prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_litellm_refused_calls_total",
		Help: "LiteLLM calls Hardcount refused and did not store, in a batch it answered 200. reason: customer_not_found, meter_not_found, no_customer (the record names none) or invalid. A resend is counted again.",
	}, []string{"reason"}))
	// Each reason starts at 0: a series born at 1 has no earlier sample, so
	// increase() would miss the first refused call after a restart.
	for _, r := range []string{refusedCustomerNotFound, refusedMeterNotFound, refusedNoCustomer, refusedInvalid} {
		refusedCalls.WithLabelValues(r)
	}

	skippedWithTokens = register(prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_litellm_skipped_with_tokens_total",
		Help: "LiteLLM records Hardcount skipped that carry tokens: a call type it does not bill (call_type is LiteLLM's), or a failed call with tokens or a cost (call_type failure).",
	}, []string{"call_type"}))

	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_litellm_cache_write_unsplit_total",
		Help: "LiteLLM calls whose cache-write tokens had no usable 5m/1h split and were billed as input tokens. reason: no_split, sum_mismatch, not_in_prompt or no_count.",
	}, []string{"provider", "reason"})
	cacheWriteUnsplit = register(c)
}

// register registers c, or returns the collector already registered under
// its name.
func register(c *prometheus.CounterVec) *prometheus.CounterVec {
	if err := prometheus.DefaultRegisterer.Register(c); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			return are.ExistingCollector.(*prometheus.CounterVec)
		}
		panic(err)
	}
	return c
}

// metricProvider bounds the provider label: the value comes from the
// caller's payload, so an unknown one is folded into "other".
func metricProvider(p string) string {
	switch p {
	case "anthropic", "bedrock", "bedrock_converse", "vertex_ai", "vertex_ai_beta", "openai", "azure":
		return p
	default:
		return "other"
	}
}
