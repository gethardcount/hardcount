package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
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

// An export whose read fails after the first rows ends the file with an
// EXPORT_INCOMPLETE record: its status is already 200, so the file is the
// only place a cut can show.
func TestExport_AFailedReadEndsTheFileWithTheMarker(t *testing.T) {
	h := &exportsHandler{auditLogger: okExportAuditor{}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/exports/customers.csv", nil)
	h.streamCSV(rec, req.WithContext(auth.WithTenantID(req.Context(), "t1")), csvExport{
		name: "customers", resourceType: "customer", columns: []string{"id", "email"},
		rows: func(_ context.Context, _ string, write func(cells ...string) error) error {
			if err := write("cus_1", "a@b.test"); err != nil {
				return err
			}
			return context.DeadlineExceeded
		},
	})

	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(lines) != 3 || lines[0] != "id,email" || lines[1] != "cus_1,a@b.test" || !strings.HasPrefix(lines[2], "EXPORT_INCOMPLETE,") {
		t.Errorf("want the header, the row and the marker, got:\n%s", rec.Body)
	}
}
