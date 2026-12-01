package middleware

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/run"
)

// A guarded request ends before its Idempotency-Key is called unresolved: its
// own limit, then records one after another. Five are more than any request
// makes after its run ended; the slack here is 4 minutes.
func TestRequestLimit_EndsBeforeTheOrphanAge(t *testing.T) {
	if longest := requestLimit + 5*run.RecordLimit; longest >= idempotencyOrphanAfter {
		t.Errorf("a guarded request can take %s, want under the orphan age %s", longest, idempotencyOrphanAfter)
	}
}
