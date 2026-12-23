package litellm

import "github.com/prometheus/client_golang/prometheus"

// cacheWriteUnsplit counts calls whose cache writes could not be split by
// lifetime. They bill as input, below what the provider charges.
var cacheWriteUnsplit *prometheus.CounterVec

// skippedWithTokens counts calls that carry usage but are not billed: a call
// type in nonTokenCallTypes, Vertex AI Live audio, or a failed call. Its
// label is never a free string from the record, so the number of series is
// bounded.
var skippedWithTokens *prometheus.CounterVec

// refusedCalls counts calls Hardcount refused while it answered the batch
// 200, by reason (logRefused).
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
	// Start each reason at 0. Without this, the first refused call after a
	// restart would make a new series that starts at 1, and increase() would
	// miss it.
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

// metricProvider returns the provider as a metric label. The value comes from
// the caller's record, so an unknown one becomes "other" to keep the number
// of series bounded.
func metricProvider(p string) string {
	switch p {
	case "anthropic", "bedrock", "bedrock_converse", "vertex_ai", "vertex_ai_beta", "openai", "azure":
		return p
	default:
		return "other"
	}
}
