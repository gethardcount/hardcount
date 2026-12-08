package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// #1130: these 366 days in New York hold two autumn clock changes and one
// spring one, so they last 366 × 24 hours plus one hour, and the export
// refused them.
func TestUsageExportSpanTooLong_AllowsTheDaylightSavingHour(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2025, 11, 1, 0, 0, 0, 0, ny)
	to := time.Date(2026, 11, 1, 23, 59, 59, 0, ny) // 366 days, from and to included
	if usageExportSpanTooLong(from, to) {
		t.Errorf("366 days from %s to %s refused", from, to)
	}
	if !usageExportSpanTooLong(from, to.AddDate(0, 0, 1)) {
		t.Error("367 days allowed")
	}
}

// An export that fails mid-stream ends the file with an EXPORT_INCOMPLETE
// record: its status is already 200, so the file is the only place a cut can
// show.
func TestExportAbort_EndsTheFileWithAnIncompleteMarker(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := writeCSVHeaders(rec, httptest.NewRequest("GET", "/v1/exports/customers.csv", nil), "customers")
	_ = cw.Write([]string{"id", "email"})
	_ = cw.Write([]string{"cus_1", "a@b.test"})

	exportAbort(context.Background(), cw, "customers", context.DeadlineExceeded)

	body := rec.Body.String()
	if !strings.Contains(body, "EXPORT_INCOMPLETE") {
		t.Fatalf("aborted export missing the EXPORT_INCOMPLETE marker:\n%s", body)
	}
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if !strings.HasPrefix(lines[len(lines)-1], "EXPORT_INCOMPLETE") {
		t.Errorf("marker is not the final record:\n%s", body)
	}
}
