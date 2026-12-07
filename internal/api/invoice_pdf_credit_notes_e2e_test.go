package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
)

// The invoice PDF is a customer document, so it prints every issued credit
// note on the invoice. It used to read the newest 100 notes of any status (the
// Activity timeline's capped list) and keep the issued ones, so past 100
// notes, or with drafts among the newest, rows went missing and the printed
// rows stopped adding up to Amount Due (found in #1404's review).
//
// Over the real server and Postgres: 101 issued notes, the most a store page
// returns plus one, each an earlier release's note that lowered the unpaid
// invoice. Both the dashboard's PDF and the customer's hosted-page PDF must
// print all 101.
func TestE2E_InvoicePDF_PrintsEveryIssuedCreditNote(t *testing.T) {
	r := newLagRig(t)
	invID := r.closeFirstPeriod(3000)

	const issuedCount = 101
	issued := make([]string, 0, issuedCount)
	for i := range issuedCount {
		at := lagB.Add(2*time.Hour + time.Duration(i)*time.Second)
		ctx := clock.WithEffectiveNow(postgres.WithLivemode(t.Context(), true), at) // the rig's key is live
		num := fmt.Sprintf("CN-PDF-%04d", i+1)
		testutil.EarlierReleaseCreditNote(t, ctx, r.db, r.tenantID, invID, num, 10)
		issued = append(issued, num)
	}

	inv := r.invoice(invID)
	if got := flowInt(inv, "amount_due_cents"); got != 3000-issuedCount*10 {
		t.Fatalf("amount due = %dc, want %dc (3000c less the issued notes)", got, 3000-issuedCount*10)
	}

	code, dashboard := r.do(http.MethodGet, "/v1/invoices/"+invID+"/pdf", lagB.Add(3*time.Hour), nil)
	if code != http.StatusOK {
		t.Fatalf("dashboard PDF: status %d: %s", code, dashboard)
	}
	wantCreditNoteRows(t, "dashboard PDF", dashboard, issued)

	token := flowStr(inv, "public_token")
	if token == "" {
		t.Fatalf("invoice has no public_token: %v", inv)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/public/invoices/"+token+"/pdf", nil)
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("hosted PDF: status %d: %s", rec.Code, rec.Body.String())
	}
	wantCreditNoteRows(t, "hosted PDF", rec.Body.Bytes(), issued)
}

// wantCreditNoteRows checks that the PDF prints a row for each issued note. A
// row's label is "<number> - <reason>", cut short to fit its column.
func wantCreditNoteRows(t *testing.T, what string, pdfBytes []byte, issued []string) {
	t.Helper()
	pages := pdftest.Read(t, pdfBytes)
	printed := func(num string) bool {
		for _, p := range pages {
			for _, r := range p.Runs {
				if strings.HasPrefix(r.Text, num+" - ") {
					return true
				}
			}
		}
		return false
	}
	var missing []string
	for _, num := range issued {
		if !printed(num) {
			missing = append(missing, num)
		}
	}
	if len(missing) > 0 {
		t.Errorf("%s: %d of %d issued credit notes are not printed, e.g. %v", what, len(missing), len(issued), missing[:min(3, len(missing))])
	}
	if t.Failed() {
		t.Logf("%s: %d pages", what, len(pages))
	}
}
