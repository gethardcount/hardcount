package tax

import (
	"testing"
	"time"
)

// The wait grows with how long the fault has lasted: an eighth of the time
// since the document's last write, between one hour and twelve.
func TestNextTry(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		lastWrite time.Duration // before now
		want      time.Duration
	}{
		{"just failed", time.Minute, time.Hour},
		{"three hours old", 3 * time.Hour, time.Hour},
		{"two days old", 48 * time.Hour, 6 * time.Hour},
		{"a month old", 30 * 24 * time.Hour, 12 * time.Hour},
		{"a last write in the future (clock skew)", -time.Hour, time.Hour},
	} {
		if got := NextTry(now, now.Add(-tc.lastWrite)).Sub(now); got != tc.want {
			t.Errorf("%s: wait = %v, want %v", tc.name, got, tc.want)
		}
	}
}
