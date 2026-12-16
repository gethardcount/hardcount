package api

import (
	"context"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/email"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestActivityLines_SentEmails is the activity line standard's test for the
// customer's Sent emails card (ADR-128, PR 5 of its plan). The API carries a
// `line` on every row, in the same words the invoice's Activity card uses for
// the same email, with no Recorded time.
//
// The story: a one-off invoice is finalized with no Stripe connected, so the
// customer is emailed the invoice; the operator emails it again and records
// an offline payment.
func TestActivityLines_SentEmails(t *testing.T) {
	db := testutil.SetupTestDB(t)
	// A configured server queues the invoice email; no dispatcher runs in
	// the test, so the lines read "queued".
	t.Setenv("SMTP_HOST", "smtp.activity-lines.invalid")
	ts := httptest.NewServer(NewServer(db, clock.Real(), nil))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Activity Emails Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}

	customerID := flowStr(call("POST", "/v1/customers", flowReq{body: map[string]any{
		"external_id": "activity-lines-real", "display_name": "Activity lines real", "email": "billing@activity-lines.test",
	}}).want(t, 201, "create customer").body, "id")
	invoiceID := flowStr(call("POST", "/v1/invoices", flowReq{body: map[string]any{
		"customer_id": customerID,
		"line_items":  []map[string]any{{"description": "Activity lines real", "quantity": 1, "unit_amount_cents": 4900}},
	}}).want(t, 201, "create invoice").body, "id")
	call("POST", "/v1/invoices/"+invoiceID+"/finalize", flowReq{}).want(t, 200, "finalize")
	call("POST", "/v1/invoices/"+invoiceID+"/send", flowReq{body: map[string]any{"email": "billing@activity-lines.test"}}).want(t, 200, "email invoice")
	call("POST", "/v1/invoices/"+invoiceID+"/record-payment", flowReq{body: map[string]any{"note": "Wire 1042"}}).want(t, 200, "record payment")

	invoiceRows := flowList(call("GET", "/v1/invoices/"+invoiceID+"/payment-timeline", flowReq{}).want(t, 200, "invoice timeline").body, "events")
	emailRows := flowList(call("GET", "/v1/customers/"+customerID+"/sent-emails", flowReq{}).want(t, 200, "sent emails").body, "data")

	// The Sent emails card names the invoice, linked, and who it went to.
	emailLines := linesOf(t, emailRows)
	// No Stripe is connected, so finalizing emailed the customer the invoice
	// itself (ADR-060 amendment 2026-10-30); the second is the operator's.
	if got, want := summaries(normalizeLines(emailLines)), []string{
		"Invoice email queued | <number> · To billing@activity-lines.test",
		"Invoice email queued | <number> · To billing@activity-lines.test",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("Sent emails lines\n got: %q\nwant: %q", got, want)
	}
	for _, l := range emailLines {
		if link := firstLink(l); link == nil || link["kind"] != "invoice" || link["id"] != invoiceID {
			t.Errorf("Sent emails line %v: link %v, want the invoice %s", l["title"], link, invoiceID)
		}
	}
	// One email, one wording: a row on the Sent emails card says what the
	// invoice's Activity card says for the same email.
	onInvoice := map[string]map[string]any{}
	for _, e := range invoiceRows {
		if l, ok := e["line"].(map[string]any); ok {
			onInvoice[fmt.Sprint(e["id"])] = l
		}
	}
	compared := 0
	for _, e := range emailRows {
		il, ok := onInvoice["email:"+fmt.Sprint(e["id"])]
		if !ok {
			continue
		}
		compared++
		el, _ := e["line"].(map[string]any)
		for _, k := range []string{"kind", "title", "tone", "problem"} {
			if fmt.Sprint(el[k]) != fmt.Sprint(il[k]) {
				t.Errorf("email %v: %s is %v on Sent emails and %v on the invoice page", e["id"], k, el[k], il[k])
			}
		}
	}
	if compared != 2 {
		t.Errorf("%d emails could be matched with the invoice page; want both", compared)
	}
}

// TestActivityLines_SkippedEmailSaysWhy: the operator emails a top-up's
// link while email delivery is stalled (an SMTP outage, G6), then records
// the customer's wire, and when the dispatcher reaches the email it skips
// it, because the top-up is paid. Found live on the FLOW E walk, 2026-07-19,
// with an email that asked for a card. Both cards
// that show the email say why: the invoice's Activity card and the
// customer's Sent emails card each read the recorded skip reason through
// their own adapter, so a reason dropped by either one reads "already
// closed" here.
func TestActivityLines_SkippedEmailSaysWhy(t *testing.T) {
	db := testutil.SetupTestDB(t)
	t.Setenv("SMTP_HOST", "smtp.skipped-email.invalid")
	t.Setenv("HOSTED_INVOICE_BASE_URL", "https://billing.skipped-email.test")
	srv := NewServer(db, clock.Real(), nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Skipped Email Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	// A top-up's link is sent only where its page can take a card.
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_skipped_email", PublishableKey: "pk_test_skipped_email",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}

	customerID := flowStr(call("POST", "/v1/customers", flowReq{body: map[string]any{
		"external_id": "skipped-email", "display_name": "Skipped Email", "email": "billing@skipped-email.test",
	}}).want(t, 201, "create customer").body, "id")
	invoiceID := flowStr(call("POST", "/v1/invoices", flowReq{body: map[string]any{
		"customer_id": customerID,
		"line_items":  []map[string]any{{"description": "Prepaid credit", "quantity": 1, "unit_amount_cents": 4900, "commit_granted_cents": 5000}},
	}}).want(t, 201, "create top-up").body, "id")
	call("POST", "/v1/invoices/"+invoiceID+"/send", flowReq{body: map[string]any{"email": "billing@skipped-email.test"}}).want(t, 200, "email the top-up link")
	call("POST", "/v1/invoices/"+invoiceID+"/record-payment", flowReq{body: map[string]any{"note": "Wire 2051"}}).want(t, 200, "record payment")

	linkLine := func(rows []map[string]any) string {
		t.Helper()
		lines := normalizeLines(linesOf(t, rows))
		for _, l := range lines {
			if l["kind"] == "email.topup_offer" {
				return summaries([]map[string]any{l})[0]
			}
		}
		return ""
	}
	onInvoice := func() string {
		t.Helper()
		return linkLine(flowList(call("GET", "/v1/invoices/"+invoiceID+"/payment-timeline", flowReq{}).want(t, 200, "invoice timeline").body, "events"))
	}
	if got := onInvoice(); !strings.HasPrefix(got, "Top-up link queued") {
		t.Fatalf("before delivery resumes, the invoice card reads %q; want the top-up link queued", got)
	}

	// Delivery resumes: the dispatcher runs as cmd/hardcount runs it, behind
	// the leader lease, with the invoice store as its staleness check.
	ctx, cancel := context.WithCancel(context.Background())
	d := email.NewDispatcher(srv.EmailOutboxStore, srv.EmailSender, email.DispatcherConfig{Interval: 50 * time.Millisecond}, leader.New(db.Pool, nil))
	d.SetSettledChecker(srv.EmailSettledChecker)
	stopped := make(chan struct{})
	go func() { defer close(stopped); d.Start(ctx) }()
	got := onInvoice()
	for deadline := time.Now().Add(15 * time.Second); strings.HasPrefix(got, "Top-up link queued") && time.Now().Before(deadline); got = onInvoice() {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-stopped

	const want = "Top-up link not sent | The top-up was already paid"
	if !strings.HasPrefix(got, want) {
		t.Errorf("invoice Activity card: %q, want it to start %q", got, want)
	}
	sent := flowList(call("GET", "/v1/customers/"+customerID+"/sent-emails", flowReq{}).want(t, 200, "sent emails").body, "data")
	if got := linkLine(sent); !strings.HasPrefix(got, want) {
		t.Errorf("Sent emails card: %q, want it to start %q", got, want)
	}
}

// TestActivityLines_ReceiptWithNoSMTP: the test queues a receipt as a card
// payment's settle does on a server with no SMTP_HOST. The dispatcher marks
// it failed at its first send, and both endpoints that list it, the
// invoice's payment timeline and the customer's sent emails, say email
// sending is not set up. A retried receipt would read "queued" for about 52
// hours.
func TestActivityLines_ReceiptWithNoSMTP(t *testing.T) {
	db := testutil.SetupTestDB(t)
	t.Setenv("SMTP_HOST", "")
	srv := NewServer(db, clock.Real(), nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "No SMTP Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}
	customerID := flowStr(call("POST", "/v1/customers", flowReq{body: map[string]any{
		"external_id": "no-smtp", "display_name": "No SMTP", "email": "billing@no-smtp.test",
	}}).want(t, 201, "create customer").body, "id")
	invoiceID := flowStr(call("POST", "/v1/invoices", flowReq{body: map[string]any{
		"customer_id": customerID,
		"line_items":  []map[string]any{{"description": "No SMTP", "quantity": 1, "unit_amount_cents": 4900}},
	}}).want(t, 201, "create invoice").body, "id")
	number := flowStr(call("POST", "/v1/invoices/"+invoiceID+"/finalize", flowReq{}).want(t, 200, "finalize").body, "invoice_number")

	// Queue the receipt as a card payment's settle does, on its transaction
	// (payment/settlement.go).
	ctx := callerCtx(tenantID, false)
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer postgres.Rollback(tx)
	if err := email.NewOutboxSender(srv.EmailOutboxStore).SendPaymentReceiptTx(ctx, tx, tenantID,
		"billing@no-smtp.test", nil, "No SMTP", number, 4900, "USD", "", nil); err != nil {
		t.Fatalf("queue the receipt: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	receiptLine := func(rows []map[string]any) map[string]any {
		t.Helper()
		for _, l := range linesOf(t, rows) {
			if l["kind"] == "email.payment_receipt" {
				return l
			}
		}
		t.Fatal("no receipt line")
		return nil
	}

	runCtx, cancel := context.WithCancel(context.Background())
	d := email.NewDispatcher(srv.EmailOutboxStore, srv.EmailSender, email.DispatcherConfig{Interval: 50 * time.Millisecond}, leader.New(db.Pool, nil))
	stopped := make(chan struct{})
	go func() { defer close(stopped); d.Start(runCtx) }()
	failedOnce := `SELECT count(*) FROM email_outbox WHERE tenant_id = $1 AND email_type = 'payment_receipt' AND status = 'failed' AND attempts = 1`
	for deadline := time.Now().Add(15 * time.Second); flowCount(t, db, failedOnce, tenantID) == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-stopped
	if n := flowCount(t, db, failedOnce, tenantID); n != 1 {
		t.Fatalf("receipt rows failed at their first send: %d, want 1 (still queued and retried?)", n)
	}

	const title, problem = "Receipt email couldn't be sent", "Email sending is not set up on this server."
	for card, l := range map[string]map[string]any{
		"invoice Activity card": receiptLine(flowList(call("GET", "/v1/invoices/"+invoiceID+"/payment-timeline", flowReq{}).want(t, 200, "invoice timeline").body, "events")),
		"Sent emails card":      receiptLine(flowList(call("GET", "/v1/customers/"+customerID+"/sent-emails", flowReq{}).want(t, 200, "sent emails").body, "data")),
	} {
		if l["title"] != title || l["problem"] != problem {
			t.Errorf("%s: %q / %q, want %q / %q", card, l["title"], l["problem"], title, problem)
		}
	}
}

// firstLink is the first link part of a line's meta, or nil.
func firstLink(l map[string]any) map[string]any {
	detail, _ := l["detail"].([]any)
	for _, s := range detail {
		parts, _ := s.([]any)
		for _, p := range parts {
			if pm, ok := p.(map[string]any); ok {
				if link, ok := pm["link"].(map[string]any); ok {
					return link
				}
			}
		}
	}
	return nil
}
