package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A credit note says when its failed card refund was marked as returned
// another way, so a client can tell a marked refund from a plain one.
func TestCreditNote_ReturnedAnotherWayAtIsInTheJSON(t *testing.T) {
	at := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	b, err := json.Marshal(CreditNote{ReturnedAnotherWayAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"returned_another_way_at":"2026-11-29T10:00:00Z"`) {
		t.Errorf("JSON %s has no returned_another_way_at", b)
	}
	if b, _ := json.Marshal(CreditNote{}); strings.Contains(string(b), "returned_another_way_at") {
		t.Errorf("an unmarked note's JSON %s names returned_another_way_at", b)
	}
}
