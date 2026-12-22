package api

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Refunds made in Stripe outside Hardcount (ADR-134), over the real router
// and database. Every refund event is a signed delivery to the tenant's
// Stripe webhook endpoint, checked with the endpoint's secret; Stripe itself
// is the stub (installStripeStub), which also counts the calls Hardcount
// makes there: a refund recorded from Stripe must make no refund call, and
// its tax reversal must make one.

const refundFlowSecret = "whsec_refund_flow"

// refundFlow is one tenant with Stripe connected in test mode, its webhook
// endpoint, and one customer.
type refundFlow struct {
	t          *testing.T
	db         *postgres.DB
	ts         *httptest.Server
	stub       *stripeStub
	tenantID   string
	key        string
	endpoint   string
	customerID string

	mu sync.Mutex
	// stripeRefunds are the refunds the stub's GET /v1/refunds/{id} returns:
	// those a test sets, and those the stub made.
	stripeRefunds map[string]string
	// madeRefunds counts the refunds Hardcount asked the stub to make.
	madeRefunds int
	// duringRefund runs inside the stub's POST /v1/refunds, while
	// Hardcount's refund call is "at Stripe", with the refund's id and form.
	duringRefund func(refundID string, form url.Values)
	// duringRead runs inside the stub's GET /v1/refunds/{id}, while
	// Hardcount reads a refund the operator links.
	duringRead func(refundID string)
	// refundStatus is the status the stub's POST /v1/refunds answers;
	// empty is succeeded.
	refundStatus string
}

func newRefundFlow(t *testing.T, db *postgres.DB, ts *httptest.Server, name string) *refundFlow {
	t.Helper()
	f := &refundFlow{t: t, db: db, ts: ts, stripeRefunds: map[string]string{}}
	f.tenantID = testutil.CreateTestTenant(t, db, name)
	f.key = createAPIKeyWithMode(t, db, f.tenantID, false)
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(f.tenantID, false), tenantstripe.UpsertInput{
		TenantID: f.tenantID, Livemode: false, SecretKey: "sk_test_refund_flow", PublishableKey: "pk_test_refund_flow",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	creds := f.call("PATCH", "/v1/settings/stripe/test/webhook", map[string]any{"webhook_secret": refundFlowSecret}).want(t, 200, "set webhook secret").body
	f.endpoint = "/v1/webhooks/stripe/" + flowStr(creds, "id")
	f.customerID = flowStr(f.call("POST", "/v1/customers", map[string]any{
		"external_id": "refund-flow-" + f.tenantID, "display_name": "Refund Flow Customer",
	}).want(t, 201, "create customer").body, "id")
	return f
}

// newRefundServer starts the server and the Stripe stub, which answers the
// refund and tax-reversal calls through the flows registered on it.
func newRefundServer(t *testing.T) (*postgres.DB, *httptest.Server, *stripeStub, func(*refundFlow)) {
	t.Helper()
	return newRefundServerOn(t, clock.Real())
}

// newRefundServerOn is newRefundServer with the server built on clk.
func newRefundServerOn(t *testing.T, clk clock.Clock) (*postgres.DB, *httptest.Server, *stripeStub, func(*refundFlow)) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clk, nil))
	t.Cleanup(ts.Close)
	stub := installStripeStub(t)
	var flows []*refundFlow
	var mu sync.Mutex
	stub.extra = func(call string, form url.Values) (int, string, bool) {
		mu.Lock()
		fs := append([]*refundFlow(nil), flows...)
		mu.Unlock()
		for _, f := range fs {
			if status, body, ok := f.answer(call, form); ok {
				return status, body, true
			}
		}
		return 0, "", false
	}
	register := func(f *refundFlow) {
		mu.Lock()
		defer mu.Unlock()
		f.stub = stub
		flows = append(flows, f)
	}
	return db, ts, stub, register
}

// answer is the stub's Stripe for refunds and tax reversals. The flows of
// one test share the stub, so the first flow answers.
func (f *refundFlow) answer(call string, form url.Values) (int, string, bool) {
	switch {
	case call == "POST /v1/refunds":
		f.mu.Lock()
		f.madeRefunds++
		id := fmt.Sprintf("re_hc_%s_%d", f.tenantID[len(f.tenantID)-6:], f.madeRefunds)
		during, status := f.duringRefund, f.refundStatus
		f.mu.Unlock()
		if during != nil {
			during(id, form)
		}
		if status == "" {
			status = "succeeded"
		}
		amount, _ := strconv.ParseInt(form.Get("amount"), 10, 64)
		body := refundJSON(id, form.Get("payment_intent"), amount, status,
			map[string]string{"hardcount_cn_id": form.Get("metadata[hardcount_cn_id]")})
		// As at Stripe, the refund made can be read back.
		f.mu.Lock()
		f.stripeRefunds[id] = body
		f.mu.Unlock()
		return 200, body, true
	case call == "GET /v1/refunds":
		// Retry refund looks for an earlier attempt of the note's refund.
		return 200, `{"object":"list","data":[],"has_more":false,"url":"/v1/refunds"}`, true
	case strings.HasPrefix(call, "GET /v1/refunds/"):
		id := strings.TrimPrefix(call, "GET /v1/refunds/")
		f.mu.Lock()
		body, ok := f.stripeRefunds[id]
		during := f.duringRead
		f.mu.Unlock()
		if during != nil {
			during(id)
		}
		if !ok {
			return 404, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such refund"}}`, true
		}
		return 200, body, true
	case call == "GET /v1/payment_intents/pi_hc_unheld":
		// A Hardcount payment of this tenant whose record has not reached
		// any invoice.
		return 200, fmt.Sprintf(`{"id":"pi_hc_unheld","object":"payment_intent","status":"succeeded","metadata":{"hardcount_invoice_id":"hc_inv_elsewhere","hardcount_tenant_id":%q}}`, f.tenantID), true
	case call == "GET /v1/payment_intents/pi_hc_other_tenant":
		// Another tenant's Hardcount payment, on a Stripe account the two
		// share.
		return 200, `{"id":"pi_hc_other_tenant","object":"payment_intent","status":"succeeded","metadata":{"hardcount_invoice_id":"hc_inv_other","hardcount_tenant_id":"hc_ten_other"}}`, true
	case call == "POST /v1/tax/transactions/create_reversal":
		return 200, fmt.Sprintf(`{"id":"tax_rev_%s","object":"tax.transaction","type":"reversal"}`, form.Get("reference")), true
	}
	return 0, "", false
}

// earlierFailedNote writes an earlier release's issued note numbered number
// on paid invoice invID, whose card refund of cents failed, and returns its id.
func (f *refundFlow) earlierFailedNote(invID, number string, cents int64) string {
	f.t.Helper()
	ctx := postgres.WithLivemode(f.t.Context(), false)
	return testutil.EarlierReleaseRefundNote(f.t, ctx, f.db, f.tenantID, invID, number, cents, domain.RefundFailed, "")
}

func refundJSON(id, pi string, amount int64, status string, md map[string]string) string {
	var mds []string
	for k, v := range md {
		if v != "" {
			mds = append(mds, fmt.Sprintf("%q:%q", k, v))
		}
	}
	return fmt.Sprintf(`{"id":%q,"object":"refund","amount":%d,"currency":"usd","status":%q,"payment_intent":%q,"charge":"ch_%s","created":%d,"metadata":{%s}}`,
		id, amount, status, pi, pi, time.Now().Unix(), strings.Join(mds, ","))
}

func (f *refundFlow) call(method, path string, body any) flowResp {
	f.t.Helper()
	return flowDo(f.t, f.ts, method, path, flowReq{bearer: f.key, body: body})
}

// deliver signs a Stripe event with the endpoint's secret and posts it to
// the tenant's webhook endpoint, returning the status.
func (f *refundFlow) deliver(event map[string]any) flowResp {
	f.t.Helper()
	payload, sig := signedStripeEvent(f.t, refundFlowSecret, event)
	return flowDo(f.t, f.ts, "POST", f.endpoint, flowReq{header: map[string]string{"Stripe-Signature": sig}, body: payload})
}

// paidInvoice creates and finalizes a one-line invoice of cents, adds tax
// to it when tax > 0, and pays it by card through payment_intent.succeeded.
//
// The tax is written to the row directly, as finalize under Stripe Tax
// would leave it (the tax, the committed transaction and the provider):
// asking the stub for a real tax calculation tests Stripe Tax, not refunds.
func (f *refundFlow) paidInvoice(suffix string, cents, tax int64) (invID, pi string) {
	f.t.Helper()
	invID = f.finalizedInvoice(suffix, cents, nil)
	total := cents
	if tax > 0 {
		total += tax
		f.exec(`UPDATE invoices SET tax_amount_cents = $2, total_amount_cents = $3, amount_due_cents = $3,
			tax_transaction_id = $4, tax_provider = 'stripe_tax' WHERE id = $1`, invID, tax, total, "tax_txn_"+suffix)
	}
	pi = "pi_" + suffix
	f.pay(invID, pi, total).want(f.t, 200, "payment_intent.succeeded "+pi)
	inv := f.invoice(invID)
	if flowStr(inv, "status") != "paid" || flowInt(inv, "amount_paid_cents") != total {
		f.t.Fatalf("invoice %s after its payment: status %s, paid %d, want paid %d", invID, flowStr(inv, "status"), flowInt(inv, "amount_paid_cents"), total)
	}
	return invID, pi
}

func (f *refundFlow) finalizedInvoice(suffix string, cents int64, line map[string]any) string {
	f.t.Helper()
	if line == nil {
		line = map[string]any{"description": "Service " + suffix, "quantity": 1, "unit_amount_cents": cents}
	}
	invID := flowStr(f.call("POST", "/v1/invoices", map[string]any{
		"customer_id": f.customerID, "line_items": []map[string]any{line},
	}).want(f.t, 201, "create invoice").body, "id")
	f.call("POST", "/v1/invoices/"+invID+"/finalize", nil).want(f.t, 200, "finalize")
	return invID
}

func (f *refundFlow) pay(invID, pi string, amount int64) flowResp {
	f.t.Helper()
	return f.deliver(map[string]any{
		"id": "evt_paid_" + pi, "object": "event", "type": "payment_intent.succeeded",
		"created": time.Now().Unix(), "livemode": false,
		"data": map[string]any{"object": map[string]any{
			"id": pi, "object": "payment_intent", "status": "succeeded", "amount": amount, "currency": "usd",
			"metadata": map[string]any{"hardcount_tenant_id": f.tenantID, "hardcount_invoice_id": invID, "hardcount_customer_id": f.customerID},
		}},
	})
}

// useStripeTax switches the tenant to Stripe Tax, so a credit note's tax
// reversal goes to the stub. Called after the test's invoices are finalized.
// Only a dashboard session changes settings.
func (f *refundFlow) useStripeTax() {
	f.t.Helper()
	flowDo(f.t, f.ts, "PUT", "/v1/settings", flowReq{
		cookie: flowSignIn(f.t, f.db, f.ts, f.tenantID),
		body:   map[string]any{"tax_provider": "stripe_tax"},
	}).want(f.t, 200, "use Stripe Tax")
}

// refundEvent is a refund webhook: data.object is a Stripe Refund, whose
// metadata is its own (empty for a refund made in the Stripe dashboard).
type refundSpec struct {
	id, pi, status, reason string
	amount                 int64
	created                time.Time
	md                     map[string]any
}

func refundEvent(eventID, eventType string, r refundSpec, at time.Time) map[string]any {
	md := r.md
	if md == nil {
		md = map[string]any{}
	}
	obj := map[string]any{
		"id": r.id, "object": "refund", "amount": r.amount, "currency": "usd", "status": r.status,
		"charge": "ch_" + r.pi, "payment_intent": r.pi, "created": r.created.Unix(), "metadata": md,
		"balance_transaction": "txn_" + r.id,
	}
	if r.reason != "" {
		obj["reason"] = r.reason
	} else {
		obj["reason"] = nil
	}
	if r.status == "failed" {
		obj["failure_reason"] = "expired_or_canceled_card"
	}
	return map[string]any{
		"id": eventID, "object": "event", "type": eventType, "created": at.Unix(), "livemode": false,
		"data": map[string]any{"object": obj},
	}
}

func (f *refundFlow) invoice(invID string) map[string]any {
	f.t.Helper()
	return flowObj(f.call("GET", "/v1/invoices/"+invID, nil).want(f.t, 200, "get invoice").body, "invoice")
}

func (f *refundFlow) notes(invID string) []map[string]any {
	f.t.Helper()
	return flowList(f.call("GET", "/v1/credit-notes?invoice_id="+invID, nil).want(f.t, 200, "list credit notes").body, "data")
}

func (f *refundFlow) refundRows(invID string) []map[string]any {
	f.t.Helper()
	return flowList(f.call("GET", "/v1/invoices/"+invID+"/stripe-refunds", nil).want(f.t, 200, "list stripe refunds").body, "data")
}

func (f *refundFlow) events(refundID string) int {
	f.t.Helper()
	return flowCount(f.t, f.db, `SELECT count(*) FROM webhook_outbox WHERE event_type = 'payment.refunded_in_stripe'
		AND payload->'refund'->>'stripe_refund_id' = $1`, refundID)
}

func (f *refundFlow) refundCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.madeRefunds
}

func (f *refundFlow) exec(query string, args ...any) {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.t.Context(), postgres.TxBypass, "")
	if err != nil {
		f.t.Fatalf("begin tx: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("exec (%s): %v", oneLineSQL(query), err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatalf("commit: %v", err)
	}
}

func oneLineSQL(q string) string { return strings.Join(strings.Fields(q), " ") }

func (f *refundFlow) timeline(invID string) []map[string]any {
	f.t.Helper()
	tl := f.call("GET", "/v1/invoices/"+invID+"/payment-timeline", nil).want(f.t, 200, "payment timeline")
	if deg, _ := tl.body["degraded"].([]any); len(deg) != 0 {
		f.t.Errorf("timeline degraded lanes: %v", deg)
	}
	return flowList(tl.body, "events")
}

// TestE2E_StripeRefund_RecordedAsCreditNote: a full refund of a paid invoice
// made in the Stripe dashboard becomes one issued credit note whose card
// refund is that refund. Hardcount calls nothing at Stripe for the refund,
// reverses the tax once, queues payment.refunded_in_stripe once, writes the
// audit rows, and leaves the invoice paid with no credit ledger entry. A
// Hardcount refund after it is refused up front.
func TestE2E_StripeRefund_RecordedAsCreditNote(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund recorded Co")
	register(f)
	invID, pi := f.paidInvoice("rf_full", 10000, 1000)
	f.useStripeTax()
	before := f.invoice(invID)

	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	res := f.deliver(refundEvent("evt_rf_full", "refund.created", refundSpec{
		id: "re_full", pi: pi, status: "succeeded", reason: "requested_by_customer", amount: 11000, created: created,
	}, created)).want(t, 200, "refund.created")
	if flowStr(res.body, "status") != "processed" {
		t.Fatalf("refund.created answered %s, want processed (not skipped for missing metadata)", res.raw)
	}

	notes := f.notes(invID)
	if len(notes) != 1 {
		t.Fatalf("credit notes: %d, want 1", len(notes))
	}
	cn := notes[0]
	cnID := flowStr(cn, "id")
	for field, want := range map[string]any{
		"status": "issued", "stripe_refund_id": "re_full", "refund_status": "succeeded",
		"reason": "Refunded in Stripe: requested by customer",
	} {
		if got := flowStr(cn, field); got != want {
			t.Errorf("credit note %s = %q, want %q", field, got, want)
		}
	}
	if cn["recorded_from_stripe"] != true {
		t.Errorf("recorded_from_stripe = %v, want true", cn["recorded_from_stripe"])
	}
	for field, want := range map[string]int64{
		"total_cents": 11000, "refund_amount_cents": 11000, "credit_amount_cents": 0,
		"out_of_band_amount_cents": 0, "tax_amount_cents": 1000, "subtotal_cents": 10000,
	} {
		if got := flowInt(cn, field); got != want {
			t.Errorf("credit note %s = %d, want %d", field, got, want)
		}
	}

	rows := f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "outcome") != "credit_note" || flowStr(rows[0], "credit_note_id") != cnID ||
		flowStr(rows[0], "status") != "succeeded" || flowInt(rows[0], "amount_cents") != 11000 || flowStr(rows[0], "currency") != "USD" {
		t.Errorf("refund rows = %v, want one credit_note row naming %s", rows, cnID)
	}
	if n := f.events("re_full"); n != 1 {
		t.Errorf("payment.refunded_in_stripe events: %d, want 1", n)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM webhook_outbox WHERE event_type = 'payment.refunded_in_stripe'
		AND payload->'invoice'->>'id' = $1 AND payload->'refund'->>'outcome' = 'credit_note'
		AND payload->'refund'->>'credit_note_id' = $2`, invID, cnID); n != 1 {
		t.Errorf("event payload with the invoice and the recorded refund: %d, want 1", n)
	}

	// No refund call at Stripe; one tax reversal, for this note's gross.
	if n := f.refundCalls(); n != 0 {
		t.Errorf("refund calls at Stripe: %d, want 0: the refund is already made", n)
	}
	if n := f.stub.count("POST /v1/tax/transactions/create_reversal"); n != 1 {
		t.Fatalf("tax reversals: %d, want 1", n)
	}
	form := f.stub.form("POST /v1/tax/transactions/create_reversal")
	if form.Get("original_transaction") != "tax_txn_rf_full" || form.Get("reference") != cnID || form.Get("flat_amount") != "-11000" {
		t.Errorf("tax reversal form = %v, want original tax_txn_rf_full, reference %s, flat_amount -11000", form, cnID)
	}
	if got := flowStr(f.call("GET", "/v1/credit-notes/"+cnID, nil).want(t, 200, "get credit note").body, "tax_transaction_id"); got != "tax_rev_"+cnID {
		t.Errorf("credit note tax_transaction_id = %q, want the reversal", got)
	}

	// The invoice is untouched: paid, nothing due, no notice; no credit
	// ledger entry.
	after := f.invoice(invID)
	for _, k := range []string{"status", "payment_status", "amount_paid_cents", "amount_due_cents", "total_amount_cents", "paid_at"} {
		if fmt.Sprint(after[k]) != fmt.Sprint(before[k]) {
			t.Errorf("invoice %s moved from %v to %v", k, before[k], after[k])
		}
	}
	if after["attention"] != nil {
		t.Errorf("attention = %v, want none: the books are right", after["attention"])
	}
	if n := flowCount(t, db, `SELECT count(*) FROM customer_credit_ledger WHERE customer_id = $1`, f.customerID); n != 0 {
		t.Errorf("credit ledger entries: %d, want 0", n)
	}

	// Audit: the note's create and issued rows say where it came from, and
	// the invoice carries the refund.
	if n := flowCount(t, db, `SELECT count(*) FROM audit_log WHERE resource_id = $1 AND action IN ('create', 'credit_note.issued')
		AND metadata->>'origin' = 'stripe_refund' AND metadata->>'stripe_refund_id' = 're_full'`, cnID); n != 2 {
		t.Errorf("credit note audit rows from the refund: %d, want 2", n)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM audit_log WHERE resource_type = 'invoice' AND resource_id = $1
		AND metadata->>'action' = 'refunded_in_stripe' AND metadata->>'outcome' = 'credit_note'`, invID); n != 1 {
		t.Errorf("invoice audit rows for the refund: %d, want 1", n)
	}

	// The timeline tells it once, as the note's row.
	var titles []string
	for _, e := range f.timeline(invID) {
		switch flowStr(e, "source") {
		case "credit_note":
			titles = append(titles, flowStr(e, "description"))
		case "stripe_refund":
			t.Errorf("timeline has a stripe_refund row %v for a refund its credit note records", e)
		}
	}
	if len(titles) != 1 || titles[0] != "Refunded in Stripe" {
		t.Errorf("timeline credit-note rows = %v, want one \"Refunded in Stripe\"", titles)
	}
}

// TestE2E_StripeRefund_RedeliveryAndConcurrentDeliveries: the same event
// twice and a later refund.updated for the same refund, all at once from
// three goroutines (two replicas and Stripe's redelivery), record one row,
// one credit note and one event. Then the crash point after the commit and
// before the dedup row: the event's dedup row is gone, the event is
// delivered again, and nothing changes.
func TestE2E_StripeRefund_RedeliveryAndConcurrentDeliveries(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund collision Co")
	register(f)
	invID, pi := f.paidInvoice("rf_race", 5000, 0)

	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	spec := refundSpec{id: "re_race", pi: pi, status: "pending", amount: 5000, created: created}
	createdEv := refundEvent("evt_rf_race_created", "refund.created", spec, created)
	spec.status = "succeeded"
	updatedEv := refundEvent("evt_rf_race_updated", "refund.updated", spec, created.Add(time.Second))

	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, 3)
	for i, ev := range []map[string]any{createdEv, createdEv, updatedEv} {
		payload, sig := signedStripeEvent(t, refundFlowSecret, ev)
		wg.Add(1)
		go func(i int, payload []byte, sig string) {
			defer wg.Done()
			<-start
			statuses[i] = flowDo(t, ts, "POST", f.endpoint, flowReq{header: map[string]string{"Stripe-Signature": sig}, body: payload}).status
		}(i, payload, sig)
	}
	close(start)
	wg.Wait()
	for i, s := range statuses {
		if s != 200 {
			t.Errorf("delivery %d answered %d, want 200: concurrent events for one refund serialize on the invoice", i, s)
		}
	}
	notes := f.notes(invID)
	rows := f.refundRows(invID)
	if len(notes) != 1 || len(rows) != 1 || f.events("re_race") != 1 {
		t.Fatalf("after concurrent deliveries: %d notes, %d rows, %d events; want 1 each", len(notes), len(rows), f.events("re_race"))
	}
	if got := flowStr(notes[0], "refund_status"); got != "succeeded" {
		t.Errorf("note refund_status = %q, want succeeded (the newer event)", got)
	}
	if got := flowStr(rows[0], "status"); got != "succeeded" {
		t.Errorf("row status = %q, want succeeded (the newer event)", got)
	}

	// Crash after the commit, before the dedup row: Stripe delivers the event
	// again and nothing changes.
	f.exec(`DELETE FROM stripe_webhook_events WHERE stripe_event_id = 'evt_rf_race_created'`)
	f.deliver(createdEv).want(t, 200, "redelivery after a lost dedup row")
	if len(f.notes(invID)) != 1 || len(f.refundRows(invID)) != 1 || f.events("re_race") != 1 {
		t.Errorf("the redelivery changed something: %d notes, %d rows, %d events", len(f.notes(invID)), len(f.refundRows(invID)), f.events("re_race"))
	}
	if got := flowStr(f.notes(invID)[0], "refund_status"); got != "succeeded" {
		t.Errorf("an older event regressed the note to %q", got)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM stripe_webhook_events WHERE stripe_event_id = 'evt_rf_race_created'`); n != 1 {
		t.Errorf("dedup rows for the redelivered event: %d, want 1", n)
	}
	if n := f.refundCalls(); n != 0 {
		t.Errorf("refund calls at Stripe: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_HardcountOwnRefundBeforeItsNoteIsSaved: Hardcount's
// own refund webhook arrives while Hardcount's refund call is still at
// Stripe, before the note's refund id is saved (the concurrent-resolver
// fake: the stub delivers it from inside the refund call). The refund is a
// retry of an earlier release's note whose card refund failed. Its
// hardcount_cn_id metadata marks it Hardcount's, so it is never recorded as
// a refund made in Stripe: the delivery asks for redelivery, and the
// redelivery after the id is saved lands on the note. One note, one refund.
func TestE2E_StripeRefund_HardcountOwnRefundBeforeItsNoteIsSaved(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund own Co")
	register(f)
	invID, pi := f.paidInvoice("rf_own", 5000, 0)
	cnID := f.earlierFailedNote(invID, "CN-RF-OWN", 2000)

	var inner flowResp
	var innerEvent map[string]any
	f.duringRefund = func(refundID string, form url.Values) {
		innerEvent = refundEvent("evt_rf_own", "refund.created", refundSpec{
			id: refundID, pi: pi, status: "succeeded", amount: 2000, created: time.Now(),
			md: map[string]any{"hardcount_cn_id": form.Get("metadata[hardcount_cn_id]")},
		}, time.Now())
		inner = f.deliver(innerEvent)
	}
	f.call("POST", "/v1/credit-notes/"+cnID+"/retry-refund", nil).want(t, 200, "retry refund")
	f.duringRefund = nil

	if inner.status != 500 {
		t.Errorf("Hardcount's own refund webhook before its note's id was saved answered %d, want 500 (redeliver)", inner.status)
	}
	if rows := f.refundRows(invID); len(rows) != 0 {
		t.Errorf("refund rows: %v, want none: a refund with hardcount_cn_id is never a refund made in Stripe", rows)
	}
	notes := f.notes(invID)
	if len(notes) != 1 || notes[0]["recorded_from_stripe"] != false {
		t.Fatalf("credit notes: %v, want the one Hardcount note", notes)
	}
	refundID := flowStr(notes[0], "stripe_refund_id")
	if refundID == "" || flowInt(notes[0], "refund_amount_cents") != 2000 {
		t.Fatalf("the Hardcount note holds refund %q of %d, want the stub's refund of 2000", refundID, flowInt(notes[0], "refund_amount_cents"))
	}

	f.deliver(innerEvent).want(t, 200, "redelivery once the note holds the id")
	if rows := f.refundRows(invID); len(rows) != 0 {
		t.Errorf("refund rows after the redelivery: %v, want none", rows)
	}
	if notes := f.notes(invID); len(notes) != 1 || flowStr(notes[0], "refund_status") != "succeeded" {
		t.Errorf("credit notes after the redelivery: %v, want the one note, succeeded", notes)
	}
	if n := f.refundCalls(); n != 1 {
		t.Errorf("refund calls at Stripe: %d, want 1", n)
	}
	if n := f.events(refundID); n != 0 {
		t.Errorf("payment.refunded_in_stripe events for Hardcount's own refund: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_PartialRefunds: two partial refunds of one charge are
// two notes, each checked against the caps as they then stand. The one that
// exhausts the invoice takes the tax residual, so the notes' tax adds up to
// the invoice's. A third refund beyond the payment is flagged, not recorded.
func TestE2E_StripeRefund_PartialRefunds(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund partial Co")
	register(f)
	invID, pi := f.paidInvoice("rf_part", 10000, 1000)
	f.useStripeTax()
	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()

	f.deliver(refundEvent("evt_rf_part_a", "refund.created", refundSpec{id: "re_part_a", pi: pi, status: "succeeded", amount: 3000, created: created}, created)).want(t, 200, "first partial")
	f.deliver(refundEvent("evt_rf_part_b", "refund.created", refundSpec{id: "re_part_b", pi: pi, status: "succeeded", amount: 8000, created: created.Add(time.Minute)}, created.Add(time.Minute))).want(t, 200, "second partial")

	taxByRefund := map[string]int64{}
	var total int64
	for _, cn := range f.notes(invID) {
		taxByRefund[flowStr(cn, "stripe_refund_id")] = flowInt(cn, "tax_amount_cents")
		total += flowInt(cn, "total_cents")
	}
	// 1000 × 3000 / 11000 = 272.7, truncated; the exhausting note takes the rest.
	if len(taxByRefund) != 2 || taxByRefund["re_part_a"] != 272 || taxByRefund["re_part_b"] != 728 || total != 11000 {
		t.Errorf("notes' tax by refund = %v, total %d; want re_part_a 272, re_part_b 728, total 11000", taxByRefund, total)
	}
	if n := f.stub.count("POST /v1/tax/transactions/create_reversal"); n != 2 {
		t.Errorf("tax reversals: %d, want 2", n)
	}

	f.deliver(refundEvent("evt_rf_part_c", "refund.created", refundSpec{id: "re_part_c", pi: pi, status: "succeeded", amount: 100, created: created.Add(2 * time.Minute)}, created.Add(2*time.Minute))).want(t, 200, "refund beyond the payment")
	if n := len(f.notes(invID)); n != 2 {
		t.Errorf("credit notes after a refund beyond the payment: %d, want 2", n)
	}
	var flagged map[string]any
	for _, r := range f.refundRows(invID) {
		if flowStr(r, "stripe_refund_id") == "re_part_c" {
			flagged = r
		}
	}
	if flowStr(flagged, "outcome") != "needs_review" || flowStr(flagged, "review_reason") != "exceeds_card_refundable" {
		t.Errorf("refund beyond the payment = %v, want needs_review exceeds_card_refundable", flagged)
	}
	if att := flowObj(f.invoice(invID), "attention"); flowStr(att, "reason") != "refunded_in_stripe" || flowStr(att, "severity") != "warning" {
		t.Errorf("attention = %v, want warning refunded_in_stripe", att)
	}
	if n := f.refundCalls(); n != 0 {
		t.Errorf("refund calls at Stripe: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_OverCreditedIsFlaggedAndDismissed: after $40 of a $100
// top-up's unused credit is refunded out of band, a $90 card refund in Stripe
// passes the card cap but not the creditable cap.
// It is flagged, never a partial note; the operator dismisses it with a note,
// which clears the notice.
func TestE2E_StripeRefund_OverCreditedIsFlaggedAndDismissed(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund over-credit Co")
	register(f)
	invID := flowStr(f.call("POST", "/v1/invoices", map[string]any{
		"customer_id": f.customerID,
		"line_items":  []map[string]any{{"description": "Prepaid credit", "quantity": 1, "unit_amount_cents": 10000, "commit_granted_cents": 10000}},
	}).want(t, 201, "create the top-up").body, "id")
	const pi = "pi_rf_over"
	f.pay(invID, pi, 10000).want(t, 200, "pay the top-up")
	f.call("POST", "/v1/invoices/"+invID+"/unused-credit/refund", map[string]any{
		"credit_cents": 4000, "refund_amount_cents": 0, "out_of_band_amount_cents": 4000, "reason": "goodwill",
	}).want(t, 201, "refund out of band")

	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	f.deliver(refundEvent("evt_rf_over", "refund.created", refundSpec{id: "re_over", pi: pi, status: "succeeded", amount: 9000, created: created}, created)).want(t, 200, "refund.created")
	if n := len(f.notes(invID)); n != 1 {
		t.Errorf("credit notes: %d, want 1 (the out-of-band refund only)", n)
	}
	rows := f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "outcome") != "needs_review" || flowStr(rows[0], "review_reason") != "exceeds_creditable" {
		t.Fatalf("refund rows = %v, want needs_review exceeds_creditable", rows)
	}
	att := flowObj(f.invoice(invID), "attention")
	if flowStr(att, "reason") != "refunded_in_stripe" || flowStr(att, "code") != "payment.refunded_in_stripe.exceeds_creditable" ||
		!strings.Contains(flowStr(att, "message"), "90.00") {
		t.Errorf("attention = %v, want the refunded_in_stripe notice naming the amount", att)
	}
	if n := f.events("re_over"); n != 1 {
		t.Errorf("payment.refunded_in_stripe events: %d, want 1 (sent when flagged)", n)
	}

	d := f.call("POST", "/v1/invoices/"+invID+"/stripe-refunds/re_over/dismiss", map[string]any{"note": "took the goodwill payment back by hand"}).want(t, 200, "dismiss")
	if flowStr(d.body, "outcome") != "dismissed" || flowStr(d.body, "dismissed_note") != "took the goodwill payment back by hand" || flowStr(d.body, "dismissed_at") == "" {
		t.Errorf("dismissed refund = %s", d.raw)
	}
	if att := f.invoice(invID)["attention"]; att != nil {
		t.Errorf("attention after the dismissal = %v, want none", att)
	}
	if r := f.call("POST", "/v1/invoices/"+invID+"/stripe-refunds/re_over/dismiss", map[string]any{"note": "again"}); r.status != 409 {
		t.Errorf("a second dismissal answered %d, want 409", r.status)
	}
	if r := f.call("POST", "/v1/invoices/"+invID+"/stripe-refunds/re_none/dismiss", map[string]any{"note": "x"}); r.status != 404 {
		t.Errorf("dismissing an unknown refund answered %d, want 404", r.status)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM audit_log WHERE resource_id = $1 AND metadata->>'action' = 'stripe_refund_dismissed'`, invID); n != 1 {
		t.Errorf("dismissal audit rows: %d, want 1", n)
	}
	var rowsSeen []string
	for _, e := range f.timeline(invID) {
		if flowStr(e, "source") == "stripe_refund" {
			rowsSeen = append(rowsSeen, flowStr(e, "description")+" / "+flowStr(e, "status"))
		}
	}
	if len(rowsSeen) != 1 || rowsSeen[0] != "Refunded in Stripe / neutral" {
		t.Errorf("timeline refund rows = %v, want one neutral \"Refunded in Stripe\"", rowsSeen)
	}
	if n := f.refundCalls(); n != 0 {
		t.Errorf("refund calls at Stripe: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_OtherPayment: a refund of the second charge on a paid
// invoice (the duplicate-charge anomaly's PaymentIntent) is recorded as a
// refund of another payment. No credit note: that money never paid the
// invoice, which stays as it was.
func TestE2E_StripeRefund_OtherPayment(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund other payment Co")
	register(f)
	invID, _ := f.paidInvoice("rf_other", 5000, 0)
	f.pay(invID, "pi_rf_other_dup", 5000).want(t, 200, "duplicate charge")
	before := f.invoice(invID)

	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	f.deliver(refundEvent("evt_rf_other", "refund.created", refundSpec{id: "re_other", pi: "pi_rf_other_dup", status: "succeeded", amount: 5000, created: created}, created)).want(t, 200, "refund of the duplicate")
	rows := f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "outcome") != "other_payment" || flowStr(rows[0], "review_reason") != "" {
		t.Fatalf("refund rows = %v, want one other_payment", rows)
	}
	if n := len(f.notes(invID)); n != 0 {
		t.Errorf("credit notes: %d, want 0", n)
	}
	after := f.invoice(invID)
	for _, k := range []string{"status", "payment_status", "amount_paid_cents", "stripe_payment_intent_id"} {
		if fmt.Sprint(after[k]) != fmt.Sprint(before[k]) {
			t.Errorf("invoice %s moved from %v to %v", k, before[k], after[k])
		}
	}
	found := false
	for _, e := range f.timeline(invID) {
		if flowStr(e, "source") == "stripe_refund" && flowStr(e, "description") == "Extra payment refunded in Stripe" {
			found = true
		}
	}
	if !found {
		t.Error("timeline has no \"Extra payment refunded in Stripe\" row")
	}
}

// TestE2E_StripeRefund_Ordering: a refund is recorded as a credit note only
// once it succeeded. refund.failed before refund.created records a refund
// that moved no money and no note, and the older created event changes
// nothing. A pending refund waits: canceled later, it gets no note and no tax
// reversal; succeeded later, one note; one first seen requiring action, then
// succeeded, one note. A recorded refund that fails later keeps its note,
// whose refund status goes to failed and shows in the refunds needing
// attention. Each refund sends one event, when its outcome is decided.
func TestE2E_StripeRefund_Ordering(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund ordering Co")
	register(f)
	invX, piX := f.paidInvoice("rf_ord_x", 5000, 0)
	invC, piC := f.paidInvoice("rf_ord_c", 10000, 1000)
	invS, piS := f.paidInvoice("rf_ord_s", 5000, 0)
	invA, piA := f.paidInvoice("rf_ord_a", 5000, 0)
	invF, piF := f.paidInvoice("rf_ord_f", 5000, 0)
	f.useStripeTax()
	created := time.Now().Add(-time.Hour).Truncate(time.Second).UTC()
	rowOf := func(invID string) map[string]any {
		t.Helper()
		rows := f.refundRows(invID)
		if len(rows) != 1 {
			t.Fatalf("refund rows on %s: %v, want 1", invID, rows)
		}
		return rows[0]
	}

	failed := refundSpec{id: "re_ord_x", pi: piX, status: "failed", amount: 5000, created: created}
	f.deliver(refundEvent("evt_ord_x_failed", "refund.failed", failed, created.Add(time.Minute))).want(t, 200, "refund.failed first")
	failed.status = "pending"
	f.deliver(refundEvent("evt_ord_x_created", "refund.created", failed, created)).want(t, 200, "older refund.created")
	if r := rowOf(invX); flowStr(r, "outcome") != "not_refunded" || flowStr(r, "status") != "failed" {
		t.Errorf("refund row = %v, want not_refunded, failed", r)
	}
	if n := len(f.notes(invX)); n != 0 {
		t.Errorf("credit notes: %d, want 0", n)
	}

	// Pending, then canceled in the Stripe dashboard: no document, no tax.
	canceled := refundSpec{id: "re_ord_c", pi: piC, status: "pending", amount: 11000, created: created}
	f.deliver(refundEvent("evt_ord_c_created", "refund.created", canceled, created)).want(t, 200, "pending refund")
	if r := rowOf(invC); flowStr(r, "outcome") != "awaiting" {
		t.Errorf("refund row = %v, want awaiting", r)
	}
	if n := len(f.notes(invC)); n != 0 || f.events("re_ord_c") != 0 {
		t.Errorf("a pending refund made %d notes and %d events, want none", n, f.events("re_ord_c"))
	}
	if att := f.invoice(invC)["attention"]; att != nil {
		t.Errorf("attention for a pending refund = %v, want none", att)
	}
	canceled.status = "canceled"
	f.deliver(refundEvent("evt_ord_c_canceled", "refund.updated", canceled, created.Add(time.Minute))).want(t, 200, "refund canceled")
	if r := rowOf(invC); flowStr(r, "outcome") != "not_refunded" || flowStr(r, "status") != "canceled" {
		t.Errorf("refund row = %v, want not_refunded, canceled", r)
	}
	if n := len(f.notes(invC)); n != 0 {
		t.Errorf("credit notes after the cancel: %d, want 0", n)
	}
	if n := f.stub.count("POST /v1/tax/transactions/create_reversal"); n != 0 {
		t.Errorf("tax reversals for a canceled refund: %d, want 0", n)
	}
	if n := f.events("re_ord_c"); n != 1 {
		t.Errorf("events for the canceled refund: %d, want 1 (when decided)", n)
	}

	// Pending, then succeeded: one note.
	ok := refundSpec{id: "re_ord_s", pi: piS, status: "pending", amount: 5000, created: created}
	f.deliver(refundEvent("evt_ord_s_created", "refund.created", ok, created)).want(t, 200, "pending refund")
	ok.status = "succeeded"
	f.deliver(refundEvent("evt_ord_s_updated", "refund.updated", ok, created.Add(time.Minute))).want(t, 200, "refund succeeded")
	if notes := f.notes(invS); len(notes) != 1 || flowStr(notes[0], "refund_status") != "succeeded" {
		t.Errorf("credit notes = %v, want one, succeeded", notes)
	}
	if r := rowOf(invS); flowStr(r, "outcome") != "credit_note" {
		t.Errorf("refund row = %v, want credit_note", r)
	}
	if n := f.events("re_ord_s"); n != 1 {
		t.Errorf("events: %d, want 1", n)
	}

	// Requires action, then succeeded: one note.
	act := refundSpec{id: "re_ord_a", pi: piA, status: "requires_action", amount: 5000, created: created}
	f.deliver(refundEvent("evt_ord_a_created", "refund.created", act, created)).want(t, 200, "refund needing action")
	if n := len(f.notes(invA)); n != 0 {
		t.Errorf("credit notes for a refund needing action: %d, want 0", n)
	}
	act.status = "succeeded"
	f.deliver(refundEvent("evt_ord_a_updated", "refund.updated", act, created.Add(time.Minute))).want(t, 200, "refund succeeded")
	if notes := f.notes(invA); len(notes) != 1 {
		t.Errorf("credit notes = %v, want one", notes)
	}

	// Recorded, then failed: the note stays, its refund failed.
	later := refundSpec{id: "re_ord_f", pi: piF, status: "succeeded", amount: 5000, created: created}
	f.deliver(refundEvent("evt_ord_f_created", "refund.created", later, created)).want(t, 200, "succeeded refund")
	notes := f.notes(invF)
	if len(notes) != 1 {
		t.Fatalf("credit notes = %v, want one", notes)
	}
	cnID := flowStr(notes[0], "id")
	later.status = "failed"
	f.deliver(refundEvent("evt_ord_f_failed", "refund.failed", later, created.Add(time.Hour))).want(t, 200, "refund.failed later")
	notes = f.notes(invF)
	if len(notes) != 1 || flowStr(notes[0], "refund_status") != "failed" || flowStr(notes[0], "status") != "issued" {
		t.Errorf("credit notes = %v, want the issued note with a failed refund", notes)
	}
	attention := flowList(f.call("GET", "/v1/credit-notes?refund_status=needs_attention", nil).want(t, 200, "refunds needing attention").body, "data")
	listed := false
	for _, cn := range attention {
		listed = listed || flowStr(cn, "id") == cnID
	}
	if !listed {
		t.Errorf("the note whose refund failed is not in the refunds needing attention")
	}
	if r := rowOf(invF); flowStr(r, "status") != "failed" || flowStr(r, "outcome") != "credit_note" {
		t.Errorf("refund row = %v, want the credit_note row, status failed", r)
	}
	if n := f.events("re_ord_f"); n != 1 {
		t.Errorf("events for the refund that later failed: %d, want 1 (a later change sends nothing)", n)
	}
}

// TestE2E_StripeRefund_FailedHardcountRefundReplacedInStripe: Hardcount's
// refund on an earlier release's note failed, and the operator refunds the
// same amount in the Stripe dashboard. The dashboard refund is flagged with
// the true reason (a note's refund failed), Retry refund on the note is
// refused so the customer is not refunded twice, and attaching the dashboard
// refund to the note settles it: one note, its refund succeeded, no tax
// reversed again.
func TestE2E_StripeRefund_FailedHardcountRefundReplacedInStripe(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund replaced Co")
	register(f)
	invID, pi := f.paidInvoice("rf_repl", 10000, 1000)
	f.useStripeTax()
	cnID := f.earlierFailedNote(invID, "CN-RF-REPL", 5500)

	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	f.deliver(refundEvent("evt_rf_repl", "refund.created", refundSpec{id: "re_repl", pi: pi, status: "succeeded", amount: 5500, created: created}, created)).want(t, 200, "dashboard refund")
	rows := f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "outcome") != "needs_review" || flowStr(rows[0], "review_reason") != "credit_note_refund_failed" {
		t.Fatalf("refund rows = %v, want needs_review credit_note_refund_failed", rows)
	}
	if n := len(f.notes(invID)); n != 1 {
		t.Errorf("credit notes: %d, want the one Hardcount note", n)
	}

	before := f.refundCalls()
	if r := f.call("POST", "/v1/credit-notes/"+cnID+"/retry-refund", nil); r.status != 409 || r.errCode() != "stripe_refund_unresolved" {
		t.Errorf("retry while the dashboard refund is unresolved answered %d %s, want 409 stripe_refund_unresolved", r.status, r.raw)
	}
	if n := f.refundCalls(); n != before {
		t.Errorf("refund calls at Stripe after the refused retry: %d, want %d", n, before)
	}

	f.mu.Lock()
	f.stripeRefunds["re_repl"] = refundJSON("re_repl", pi, 5500, "succeeded", nil)
	f.stripeRefunds["re_repl_short"] = refundJSON("re_repl_short", pi, 5000, "succeeded", nil)
	f.mu.Unlock()
	if r := f.call("POST", "/v1/credit-notes/"+cnID+"/attach-stripe-refund", map[string]any{"stripe_refund_id": "re_repl_short"}); r.status != 422 {
		t.Errorf("attaching a refund of another amount answered %d (%s), want 422", r.status, r.raw)
	}
	got := f.call("POST", "/v1/credit-notes/"+cnID+"/attach-stripe-refund", map[string]any{"stripe_refund_id": "re_repl"}).want(t, 200, "attach").body
	if flowStr(got, "stripe_refund_id") != "re_repl" || flowStr(got, "refund_status") != "succeeded" || got["recorded_from_stripe"] != true {
		t.Errorf("note after the attach = %v, want re_repl, succeeded, recorded_from_stripe", got)
	}
	if rows := f.refundRows(invID); len(rows) != 1 || flowStr(rows[0], "outcome") != "credit_note" || flowStr(rows[0], "credit_note_id") != cnID {
		t.Errorf("refund rows = %v, want the row recorded by %s", rows, cnID)
	}
	if n := len(f.notes(invID)); n != 1 {
		t.Errorf("credit notes after the attach: %d, want 1", n)
	}
	if n := f.stub.count("POST /v1/tax/transactions/create_reversal"); n != 0 {
		t.Errorf("tax reversals after the attach: %d, want 0", n)
	}
	if n := f.refundCalls(); n != before {
		t.Errorf("refund calls at Stripe after the attach: %d, want %d", n, before)
	}
	if r := f.call("POST", "/v1/credit-notes/"+cnID+"/retry-refund", nil); r.status != 409 {
		t.Errorf("retry after the attach answered %d, want 409 (the refund succeeded)", r.status)
	}
	if r := f.call("POST", "/v1/credit-notes/"+cnID+"/attach-stripe-refund", map[string]any{"stripe_refund_id": "re_repl"}); r.status != 409 {
		t.Errorf("a second attach answered %d, want 409", r.status)
	}
	if att := f.invoice(invID)["attention"]; att != nil {
		t.Errorf("attention after the attach = %v, want none", att)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM audit_log WHERE resource_id = $1 AND metadata->>'action' = 'stripe_refund_attached'`, cnID); n != 1 {
		t.Errorf("attach audit rows: %d, want 1", n)
	}
}

// TestE2E_StripeRefund_PartOfAFailedRefundReplacedInStripe: a note's card
// refund of 50.00 failed, and 30.00 then 5.00 were refunded in the Stripe
// dashboard. Both are flagged, and the notice counts them. Recording the
// 30.00 is refused, since the failed note still fills the invoice; the
// refusal names that note and the way that works, and that way works:
// dismiss the refunds, then mark the note's refund as returned another way.
func TestE2E_StripeRefund_PartOfAFailedRefundReplacedInStripe(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund part replaced Co")
	register(f)
	invID, pi := f.paidInvoice("rf_part", 5000, 0)
	cnID := f.earlierFailedNote(invID, "CN-RF-PART", 5000)

	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	f.deliver(refundEvent("evt_rf_part", "refund.created", refundSpec{id: "re_part", pi: pi, status: "succeeded", amount: 3000, created: created}, created)).want(t, 200, "30.00 refund")
	later := created.Add(time.Second)
	f.deliver(refundEvent("evt_rf_part_b", "refund.created", refundSpec{id: "re_part_b", pi: pi, status: "succeeded", amount: 500, created: later}, later)).want(t, 200, "5.00 refund")
	if msg := flowStr(flowObj(f.invoice(invID), "attention"), "message"); !strings.HasPrefix(msg, "2 refunds made in Stripe are not recorded here. The one of 5.00 USD was flagged because") {
		t.Errorf("notice = %q, want it to count both refunds and name the newest", msg)
	}

	f.mu.Lock()
	f.stripeRefunds["re_part"] = refundJSON("re_part", pi, 3000, "succeeded", nil)
	f.mu.Unlock()
	r := f.call("POST", "/v1/credit-notes", map[string]any{
		"invoice_id": invID, "stripe_refund_id": "re_part",
	})
	const way = "Credit note CN-RF-PART counts here although its card refund failed. If this refund replaces all of it, attach it to that credit note instead. If it replaces part of it, dismiss this refund, pay the customer the rest outside Stripe, then mark that credit note's refund as returned another way."
	if r.status != 422 || !strings.HasSuffix(r.errMessage(), way) {
		t.Errorf("recording the 30.00 answered %d %q, want 422 ending %q", r.status, r.errMessage(), way)
	}

	for _, id := range []string{"re_part", "re_part_b"} {
		f.call("POST", "/v1/invoices/"+invID+"/stripe-refunds/"+id+"/dismiss", map[string]any{"note": "replaced part of CN-RF-PART"}).want(t, 200, "dismiss "+id)
	}
	f.call("POST", "/v1/credit-notes/"+cnID+"/mark-returned-another-way", nil).want(t, 200, "mark returned another way")
	if att := f.invoice(invID)["attention"]; att != nil {
		t.Errorf("attention after the way out = %v, want none", att)
	}
	if n := f.refundCalls(); n != 0 {
		t.Errorf("refund calls at Stripe: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_LinkRacesFirstSighting: the operator links a refund
// Hardcount has no row for while its first refund.created arrives (the
// concurrent-resolver stub delivers it while the link reads the refund from
// Stripe). The webhook records it first; the link, under the same locks,
// finds the note holding it and is refused. One note.
func TestE2E_StripeRefund_LinkRacesFirstSighting(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund link race Co")
	register(f)
	invID, pi := f.paidInvoice("rf_race_link", 5000, 0)
	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	var inner flowResp
	f.mu.Lock()
	f.stripeRefunds["re_race_link"] = refundJSON("re_race_link", pi, 3000, "succeeded", nil)
	f.duringRead = func(refundID string) {
		if refundID != "re_race_link" {
			return
		}
		inner = f.deliver(refundEvent("evt_rf_race_link", "refund.created", refundSpec{id: refundID, pi: pi, status: "succeeded", amount: 3000, created: created}, created))
	}
	f.mu.Unlock()
	r := f.call("POST", "/v1/credit-notes", map[string]any{
		"invoice_id": invID, "stripe_refund_id": "re_race_link",
	})
	if inner.status != 200 {
		t.Errorf("the webhook during the link answered %d, want 200", inner.status)
	}
	if r.status != 409 {
		t.Errorf("the link after the webhook recorded the refund answered %d (%s), want 409", r.status, r.raw)
	}
	notes := f.notes(invID)
	if len(notes) != 1 || flowStr(notes[0], "stripe_refund_id") != "re_race_link" {
		t.Errorf("credit notes = %v, want the one the webhook recorded", notes)
	}
	if n := f.refundCalls(); n != 0 {
		t.Errorf("refund calls at Stripe: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_InvoiceNotPaidYet: a young refund of a payment on an
// invoice Hardcount has not marked paid asks Stripe to deliver it again; an
// old one is flagged. A refund of a payment no invoice holds, young or old, is
// acknowledged and recorded nowhere when Stripe says the payment is not
// Hardcount's, and redelivered when the payment carries Hardcount metadata.
func TestE2E_StripeRefund_InvoiceNotPaidYet(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund not paid Co")
	register(f)
	invID := f.finalizedInvoice("rf_unpaid", 5000, nil)
	const pi = "pi_rf_unpaid"
	f.deliver(map[string]any{
		"id": "evt_failed_" + pi, "object": "event", "type": "payment_intent.payment_failed",
		"created": time.Now().Unix(), "livemode": false,
		"data": map[string]any{"object": map[string]any{
			"id": pi, "object": "payment_intent", "status": "requires_payment_method", "amount": 5000, "currency": "usd",
			"last_payment_error": map[string]any{"message": "Your card was declined.", "type": "card_error", "code": "card_declined", "decline_code": "generic_decline"},
			"metadata":           map[string]any{"hardcount_tenant_id": f.tenantID, "hardcount_invoice_id": invID, "hardcount_customer_id": f.customerID},
		}},
	}).want(t, 200, "payment_intent.payment_failed")
	if got := flowStr(f.invoice(invID), "stripe_payment_intent_id"); got != pi {
		t.Fatalf("invoice holds payment %q, want %s", got, pi)
	}

	now := time.Now().Truncate(time.Second).UTC()
	young := refundEvent("evt_rf_unpaid_young", "refund.created", refundSpec{id: "re_unpaid_young", pi: pi, status: "succeeded", amount: 5000, created: now}, now)
	f.deliver(young).want(t, 500, "young refund on an unpaid invoice")
	if n := flowCount(t, db, `SELECT count(*) FROM stripe_webhook_events WHERE stripe_event_id = 'evt_rf_unpaid_young'`); n != 0 {
		t.Errorf("dedup rows for an event Stripe must redeliver: %d, want 0", n)
	}
	old := now.Add(-2 * time.Hour)
	f.deliver(refundEvent("evt_rf_unpaid_old", "refund.created", refundSpec{id: "re_unpaid_old", pi: pi, status: "succeeded", amount: 5000, created: old}, old)).want(t, 200, "old refund on an unpaid invoice")
	rows := f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "stripe_refund_id") != "re_unpaid_old" || flowStr(rows[0], "outcome") != "needs_review" ||
		flowStr(rows[0], "review_reason") != "invoice_not_paid" {
		t.Errorf("refund rows = %v, want one needs_review invoice_not_paid", rows)
	}
	if n := len(f.notes(invID)); n != 0 {
		t.Errorf("credit notes: %d, want 0", n)
	}

	f.deliver(refundEvent("evt_rf_foreign_young", "refund.created", refundSpec{id: "re_foreign_young", pi: "pi_not_hardcount", status: "succeeded", amount: 700, created: now}, now)).want(t, 200, "young refund of a payment made outside Hardcount")
	if n := flowCount(t, db, `SELECT count(*) FROM stripe_webhook_events WHERE stripe_event_id = 'evt_rf_foreign_young'`); n != 1 {
		t.Errorf("dedup rows for the refund of a payment made outside Hardcount: %d, want 1", n)
	}
	f.deliver(refundEvent("evt_rf_foreign_old", "refund.created", refundSpec{id: "re_foreign_old", pi: "pi_not_hardcount", status: "succeeded", amount: 700, created: old}, old)).want(t, 200, "old refund of a payment made outside Hardcount")
	// A refund of a Hardcount payment no invoice holds yet is not dropped:
	// Stripe is asked to send it again.
	f.deliver(refundEvent("evt_rf_unheld_young", "refund.created", refundSpec{id: "re_unheld_young", pi: "pi_hc_unheld", status: "succeeded", amount: 700, created: now}, now)).want(t, 500, "young refund of a Hardcount payment no invoice holds")
	f.deliver(refundEvent("evt_rf_unheld_old", "refund.created", refundSpec{id: "re_unheld_old", pi: "pi_hc_unheld", status: "succeeded", amount: 700, created: old}, old)).want(t, 500, "old refund of a Hardcount payment no invoice holds")
	if n := flowCount(t, db, `SELECT count(*) FROM stripe_webhook_events WHERE stripe_event_id IN ('evt_rf_unheld_young', 'evt_rf_unheld_old')`); n != 0 {
		t.Errorf("dedup rows for refunds Stripe must redeliver: %d, want 0", n)
	}
	// An old refund of another tenant's Hardcount payment, on a Stripe
	// account the two share, is that tenant's: acknowledged, not sent again
	// for three days.
	f.deliver(refundEvent("evt_rf_other_tenant", "refund.created", refundSpec{id: "re_other_tenant", pi: "pi_hc_other_tenant", status: "succeeded", amount: 700, created: old}, old)).want(t, 200, "old refund of another tenant's payment")
	if n := flowCount(t, db, `SELECT count(*) FROM stripe_webhook_events WHERE stripe_event_id = 'evt_rf_other_tenant'`); n != 1 {
		t.Errorf("dedup rows for another tenant's refund: %d, want 1", n)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM invoice_stripe_refunds WHERE stripe_refund_id LIKE 're_foreign_%' OR stripe_refund_id = 're_other_tenant'`); n != 0 {
		t.Errorf("rows for refunds of a payment no invoice holds: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_SeenLateThenLinked: a refund Hardcount first sees
// more than a day after it was made (only its refund.updated arrived) is
// flagged: the operator may already have recorded it. The operator then
// records it with a credit note that names it: no Stripe refund call, the
// row marked recorded, the notice gone. Linking it twice, linking a refund
// Hardcount made, or one of another payment is refused.
func TestE2E_StripeRefund_SeenLateThenLinked(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund late Co")
	register(f)
	invID, pi := f.paidInvoice("rf_late", 5000, 0)
	made := time.Now().Add(-72 * time.Hour).Truncate(time.Second).UTC()
	f.deliver(refundEvent("evt_rf_late_updated", "refund.updated", refundSpec{id: "re_late", pi: pi, status: "succeeded", amount: 4000, created: made}, made.Add(48*time.Hour))).want(t, 200, "late refund.updated")
	rows := f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "outcome") != "needs_review" || flowStr(rows[0], "review_reason") != "seen_late" {
		t.Fatalf("refund rows = %v, want needs_review seen_late", rows)
	}
	if n := len(f.notes(invID)); n != 0 {
		t.Errorf("credit notes: %d, want 0", n)
	}
	if att := flowObj(f.invoice(invID), "attention"); flowStr(att, "reason") != "refunded_in_stripe" {
		t.Errorf("attention = %v, want refunded_in_stripe", att)
	}

	f.mu.Lock()
	f.stripeRefunds["re_late"] = strings.Replace(refundJSON("re_late", pi, 4000, "succeeded", nil), "{", `{"reason":"requested_by_customer",`, 1)
	f.stripeRefunds["re_hc_made"] = refundJSON("re_hc_made", pi, 1000, "succeeded", map[string]string{"hardcount_cn_id": "hc_cn_elsewhere"})
	f.stripeRefunds["re_elsewhere"] = refundJSON("re_elsewhere", "pi_another", 1000, "succeeded", nil)
	f.mu.Unlock()
	link := func(refundID string) flowResp {
		return f.call("POST", "/v1/credit-notes", map[string]any{"invoice_id": invID, "stripe_refund_id": refundID, "reason": "  "})
	}
	cn := link("re_late").want(t, 201, "link the late refund").body
	if flowStr(cn, "status") != "issued" || flowStr(cn, "stripe_refund_id") != "re_late" || flowStr(cn, "refund_status") != "succeeded" ||
		cn["recorded_from_stripe"] != true || flowInt(cn, "refund_amount_cents") != 4000 || flowInt(cn, "total_cents") != 4000 ||
		flowStr(cn, "reason") != "Refunded in Stripe: requested by customer" {
		t.Errorf("linked note = %v, want issued, 40.00, re_late, succeeded, recorded_from_stripe, with Stripe's reason", cn)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM audit_log WHERE resource_id = $1 AND action IN ('create', 'credit_note.issued')
		AND metadata->>'origin' = 'stripe_refund_linked' AND metadata->>'stripe_refund_id' = 're_late'`, flowStr(cn, "id")); n != 2 {
		t.Errorf("audit rows naming the operator's link: %d, want 2", n)
	}
	if n := f.refundCalls(); n != 0 {
		t.Errorf("refund calls at Stripe: %d, want 0: the linked refund is already made", n)
	}
	rows = f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "outcome") != "credit_note" || flowStr(rows[0], "credit_note_id") != flowStr(cn, "id") ||
		flowStr(rows[0], "review_reason") != "seen_late" {
		t.Errorf("refund rows = %v, want the row recorded by %s", rows, flowStr(cn, "id"))
	}
	if att := f.invoice(invID)["attention"]; att != nil {
		t.Errorf("attention after the link = %v, want none", att)
	}

	if r := link("re_late"); r.status != 409 {
		t.Errorf("linking the same refund again answered %d (%s), want 409", r.status, r.raw)
	}
	if r := link("re_hc_made"); r.status != 422 {
		t.Errorf("linking a refund Hardcount made answered %d (%s), want 422", r.status, r.raw)
	}
	if r := link("re_elsewhere"); r.status != 422 {
		t.Errorf("linking a refund of another payment answered %d (%s), want 422", r.status, r.raw)
	}
	if n := len(f.notes(invID)); n != 1 {
		t.Errorf("credit notes: %d, want 1", n)
	}

	// A refund whose events never reached Hardcount has no row: it can be
	// linked once, and the note holding it is what refuses a second link.
	f.mu.Lock()
	f.stripeRefunds["re_norow"] = refundJSON("re_norow", pi, 500, "succeeded", nil)
	f.mu.Unlock()
	link("re_norow").want(t, 201, "link a refund Hardcount never heard of")
	if r := link("re_norow"); r.status != 409 {
		t.Errorf("linking a row-less refund again answered %d (%s), want 409", r.status, r.raw)
	}
	if n := len(f.notes(invID)); n != 2 {
		t.Errorf("credit notes after linking a row-less refund: %d, want 2", n)
	}
	if n := flowCount(t, db, `SELECT count(*) FROM invoice_stripe_refunds WHERE stripe_refund_id = 're_norow'`); n != 0 {
		t.Errorf("rows for a refund linked by hand: %d, want 0", n)
	}
}

// TestE2E_StripeRefund_OnATopupTakesBackItsCredit: through the webhook
// handler and the server's own wiring, a refund made in Stripe of a top-up's
// payment is recorded as on any invoice, one credit note for its amount whose
// card refund is that refund, and the note takes back the unused credit the
// amount paid for: 45.00 of a 90.00 top-up of 100.00 takes back 50.00. No
// notice: nothing is left for the operator.
func TestE2E_StripeRefund_OnATopupTakesBackItsCredit(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	f := newRefundFlow(t, db, ts, "Refund topup Co")
	register(f)
	invID := flowStr(f.call("POST", "/v1/invoices", map[string]any{
		"customer_id": f.customerID,
		"line_items":  []map[string]any{{"description": "Prepaid credit", "quantity": 1, "unit_amount_cents": 9000, "commit_granted_cents": 10000}},
	}).want(t, 201, "create the top-up").body, "id")
	const pi = "pi_rf_topup"
	f.pay(invID, pi, 9000).want(t, 200, "pay the top-up")
	if got := flowStr(f.invoice(invID), "status"); got != "paid" {
		t.Fatalf("top-up status %q, want paid", got)
	}
	created := time.Now().Add(-time.Minute).Truncate(time.Second).UTC()
	f.deliver(refundEvent("evt_rf_topup", "refund.created", refundSpec{id: "re_topup", pi: pi, status: "succeeded", amount: 4500, created: created}, created)).want(t, 200, "refund of the top-up")

	notes := f.notes(invID)
	if len(notes) != 1 {
		t.Fatalf("credit notes: %v, want one", notes)
	}
	cn := notes[0]
	if flowStr(cn, "status") != "issued" || flowInt(cn, "total_cents") != 4500 || flowInt(cn, "refund_amount_cents") != 4500 ||
		flowStr(cn, "stripe_refund_id") != "re_topup" || cn["recorded_from_stripe"] != true || flowInt(cn, "credit_taken_back_cents") != 5000 {
		t.Errorf("credit note = %v, want issued 4500 to the card, holding re_topup, taking back 5000 of credit", cn)
	}
	rows := f.refundRows(invID)
	if len(rows) != 1 || flowStr(rows[0], "outcome") != "credit_note" || flowStr(rows[0], "credit_note_id") != flowStr(cn, "id") {
		t.Errorf("refund rows = %v, want one recorded as %s", rows, flowStr(cn, "id"))
	}
	if att := f.invoice(invID)["attention"]; att != nil {
		t.Errorf("attention = %v, want none", att)
	}
	balance := flowList(f.call("GET", "/v1/credits/balance/"+f.customerID, nil).want(t, 200, "get balance").body, "data")
	if len(balance) != 1 || flowInt(balance[0], "balance_cents") != 5000 {
		t.Errorf("credit balance = %v, want 5000 left of 10000", balance)
	}
	if f.refundCalls() != 0 {
		t.Errorf("Hardcount called Stripe's refund %d times, want none: the refund was already made", f.refundCalls())
	}
}

// TestE2E_StripeRefund_TenantAndModeIsolation: another tenant's endpoint
// receiving the refund event cannot see the invoice, so records nothing; and
// the rows are fenced by the database itself, by tenant and by mode, for a
// query with no WHERE clause.
func TestE2E_StripeRefund_TenantAndModeIsolation(t *testing.T) {
	db, ts, _, register := newRefundServer(t)
	a := newRefundFlow(t, db, ts, "Refund isolation A")
	register(a)
	b := newRefundFlow(t, db, ts, "Refund isolation B")
	register(b)
	invID, pi := a.paidInvoice("rf_iso", 5000, 0)
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Second).UTC()
	ev := refundEvent("evt_rf_iso", "refund.created", refundSpec{id: "re_iso", pi: pi, status: "succeeded", amount: 5000, created: old}, old)

	b.deliver(ev).want(t, 200, "the event at the other tenant's endpoint")
	if n := flowCount(t, db, `SELECT count(*) FROM invoice_stripe_refunds WHERE stripe_refund_id = 're_iso'`); n != 0 {
		t.Fatalf("rows after the other tenant's delivery: %d, want 0", n)
	}
	a.deliver(ev).want(t, 200, "the event at the tenant's own endpoint")
	if rows := a.refundRows(invID); len(rows) != 1 {
		t.Fatalf("refund rows: %v, want 1", rows)
	}

	countAs := func(tenantID string, live bool) int {
		ctx := postgres.WithLivemode(t.Context(), live)
		tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer postgres.Rollback(tx)
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invoice_stripe_refunds`).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	if n := countAs(a.tenantID, false); n != 1 {
		t.Errorf("tenant A test mode sees %d rows, want 1", n)
	}
	if n := countAs(a.tenantID, true); n != 0 {
		t.Errorf("tenant A live mode sees %d rows, want 0", n)
	}
	if n := countAs(b.tenantID, false); n != 0 {
		t.Errorf("tenant B sees %d rows, want 0", n)
	}
}
