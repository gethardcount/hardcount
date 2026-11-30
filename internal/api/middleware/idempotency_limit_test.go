package middleware

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/run"
)

// A guarded request ends before its Idempotency-Key is called unresolved: its
// own limit, then the few records that may follow a run that used it up.
func TestRequestLimit_EndsBeforeTheOrphanAge(t *testing.T) {
	if longest := requestLimit + 5*run.RecordLimit; longest >= idempotencyOrphanAfter {
		t.Errorf("a guarded request can take %s, want under the orphan age %s", longest, idempotencyOrphanAfter)
	}
}
