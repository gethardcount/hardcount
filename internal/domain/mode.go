package domain

// ModeName is "live" or "test": the word for a mode in API keys, metrics,
// logs and messages.
func ModeName(livemode bool) string {
	if livemode {
		return "live"
	}
	return "test"
}
