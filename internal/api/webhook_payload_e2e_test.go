package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenantstripe"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// The payload rule (ADR-131), checked over the real router and database:
// every outbox row Hardcount queues carries, under its family's resource key,
// the resource as the API returns it. Each check compares the event's
// resource with a GET of the same resource right after the action, field
// by field. A field that moved after the event was queued (a post-commit
// write such as the card stamp) must be named in moved, so the test says
// exactly which fields an event shows from before them.

// outboxEvent is one webhook_outbox row.
type outboxEvent struct {
	Type string
	Data map[string]any
}

// outboxEvents reads the tenant's queued webhook events, oldest first.
func outboxEvents(t *testing.T, db *postgres.DB, tenantID string) []outboxEvent {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer postgres.Rollback(tx)
	rows, err := tx.Query(`SELECT event_type, payload FROM webhook_outbox WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []outboxEvent
	for rows.Next() {
		var ev outboxEvent
		var raw []byte
		if err := rows.Scan(&ev.Type, &raw); err != nil {
			t.Fatalf("scan outbox row: %v", err)
		}
		if err := json.Unmarshal(raw, &ev.Data); err != nil {
			t.Fatalf("decode %s payload: %v", ev.Type, err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	return out
}

// webhookCursor hands out the events queued since the last call.
type webhookCursor struct {
	t        *testing.T
	db       *postgres.DB
	tenantID string
	seen     int
}

// next returns the events queued since the last call, by type. It fails
// when an event type it is asked for (want) did not arrive exactly once.
func (c *webhookCursor) next(what string, want ...string) map[string]outboxEvent {
	c.t.Helper()
	all := outboxEvents(c.t, c.db, c.tenantID)
	fresh := all[c.seen:]
	c.seen = len(all)
	byType := map[string]outboxEvent{}
	count := map[string]int{}
	for _, ev := range fresh {
		byType[ev.Type] = ev
		count[ev.Type]++
	}
	for _, w := range want {
		if count[w] != 1 {
			c.t.Fatalf("%s: %d %s events queued, want 1 (queued: %v)", what, count[w], w, count)
		}
	}
	return byType
}

// readTimeFields are the keys the API works out per read, which events
// leave out (domain.*WebhookData).
var readTimeFields = map[string][]string{
	domain.WebhookResourceInvoice:      {"attention", "billing_period_display"},
	domain.WebhookResourceSubscription: {"current_billing_period_display"},
}

// checkEventResource checks ev against the payload rule and compares its
// resource with api (the resource as a GET returned it). moved names the
// fields allowed to differ because a write after the event changed them;
// each must actually differ, so a stale entry fails too.
func checkEventResource(t *testing.T, what string, ev outboxEvent, api map[string]any, moved ...string) {
	t.Helper()
	if err := domain.CheckWebhookData(ev.Type, ev.Data); err != nil {
		t.Errorf("%s: %v", what, err)
		return
	}
	key := domain.WebhookEventResource(ev.Type)
	got, _ := ev.Data[key].(map[string]any)
	want := map[string]any{}
	for k, v := range api {
		want[k] = v
	}
	for _, k := range readTimeFields[key] {
		delete(want, k)
	}
	allowed := map[string]bool{}
	for _, k := range moved {
		allowed[k] = true
	}
	keys := map[string]bool{}
	for k := range got {
		keys[k] = true
	}
	for k := range want {
		keys[k] = true
	}
	var diffs []string
	differs := map[string]bool{}
	for k := range keys {
		if reflect.DeepEqual(got[k], want[k]) {
			continue
		}
		differs[k] = true
		if !allowed[k] {
			diffs = append(diffs, fmt.Sprintf("%s: event %v, API %v", k, got[k], want[k]))
		}
	}
	for _, k := range moved {
		if !differs[k] {
			diffs = append(diffs, fmt.Sprintf("%s: listed as moved after the event but equal (%v)", k, got[k]))
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		t.Errorf("%s: data.%s differs from the API's:\n  %s", what, key, strings.Join(diffs, "\n  "))
	}
}

// TestE2E_WebhookPayloads_InvoicePaymentPaymentMethod drives the invoice.*,
// payment.* and payment_method.* emitters through the API and Stripe's
// webhooks.
func TestE2E_WebhookPayloads_InvoicePaymentPaymentMethod(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real()))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Webhook Payload Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}
	events := &webhookCursor{t: t, db: db, tenantID: tenantID}

	customerID := flowStr(call("POST", "/v1/customers", flowReq{body: map[string]any{
		"external_id": "webhook-payload", "display_name": "Webhook Payload Customer", "email": "ap@payload.test",
	}}).want(t, 201, "create customer").body, "id")
	events.next("setup")

	getInvoice := func(id string) map[string]any {
		t.Helper()
		return flowObj(call("GET", "/v1/invoices/"+id, flowReq{}).want(t, 200, "get invoice").body, "invoice")
	}
	newInvoice := func(desc string, cents int64) string {
		t.Helper()
		id := flowStr(call("POST", "/v1/invoices", flowReq{body: map[string]any{
			"customer_id": customerID,
			"line_items":  []map[string]any{{"description": desc, "quantity": 1, "unit_amount_cents": cents}},
		}}).want(t, 201, "create invoice: "+desc).body, "id")
		call("POST", "/v1/invoices/"+id+"/finalize", flowReq{}).want(t, 200, "finalize: "+desc)
		got := events.next("finalize "+desc, domain.EventInvoiceFinalized)
		checkEventResource(t, "invoice.finalized "+desc, got[domain.EventInvoiceFinalized], getInvoice(id))
		return id
	}

	// An offline payment.
	idA := newInvoice("Offline payment", 12000)
	call("POST", "/v1/invoices/"+idA+"/record-payment", flowReq{body: map[string]any{"note": "Wire ref P-1"}}).want(t, 200, "record payment")
	got := events.next("record payment", domain.EventInvoicePaid, domain.EventInvoicePaymentRecorded)
	checkEventResource(t, "invoice.paid (offline)", got[domain.EventInvoicePaid], getInvoice(idA))
	checkEventResource(t, "invoice.payment_recorded", got[domain.EventInvoicePaymentRecorded], getInvoice(idA))
	if r := got[domain.EventInvoicePaymentRecorded].Data["recovered_from"]; r != "finalized" {
		t.Errorf("invoice.payment_recorded recovered_from = %v, want finalized", r)
	}

	// A void.
	idD := newInvoice("Voided", 3000)
	call("POST", "/v1/invoices/"+idD+"/void", flowReq{}).want(t, 200, "void")
	got = events.next("void", domain.EventInvoiceVoided)
	checkEventResource(t, "invoice.voided", got[domain.EventInvoiceVoided], getInvoice(idD))

	// An invoice written off on v0.12.0, then the money arrives offline.
	idE := newInvoice("Written off", 2500)
	tx, err := db.BeginTx(callerCtx(tenantID, false), postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE invoices SET status = 'uncollectible', uncollectible_at = now() WHERE id = $1`, idE); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	call("POST", "/v1/invoices/"+idE+"/record-payment", flowReq{body: map[string]any{"note": "Late wire"}}).want(t, 200, "record payment on a write-off")
	got = events.next("record payment on a write-off", domain.EventInvoicePaid, domain.EventInvoicePaymentRecorded)
	checkEventResource(t, "invoice.payment_recorded (write-off)", got[domain.EventInvoicePaymentRecorded], getInvoice(idE))
	if r := got[domain.EventInvoicePaymentRecorded].Data["recovered_from"]; r != "uncollectible" {
		t.Errorf("invoice.payment_recorded recovered_from = %v, want uncollectible", r)
	}

	// Stripe: a card payment, a second charge, a decline, a dispute, a card.
	if _, err := tenantstripe.NewStore(db).Upsert(callerCtx(tenantID, false), tenantstripe.UpsertInput{
		TenantID: tenantID, Livemode: false, SecretKey: "sk_test_webhook_payload", PublishableKey: "pk_test_webhook_payload",
	}); err != nil {
		t.Fatalf("connect stripe: %v", err)
	}
	const signingSecret = "whsec_webhook_payload"
	creds := call("PATCH", "/v1/settings/stripe/test/webhook", flowReq{body: map[string]any{"webhook_secret": signingSecret}}).want(t, 200, "set webhook secret").body
	endpoint := "/v1/webhooks/stripe/" + flowStr(creds, "id")
	installStripeStub(t)
	deliver := func(event map[string]any, what string) {
		t.Helper()
		payload, sig := signedStripeEvent(t, signingSecret, event)
		flowDo(t, ts, "POST", endpoint, flowReq{header: map[string]string{"Stripe-Signature": sig}, body: payload}).want(t, 200, what)
	}
	stripeEvent := func(eventID, eventType string, object map[string]any) map[string]any {
		return map[string]any{
			"id": eventID, "object": "event", "type": eventType, "created": time.Now().Unix(), "livemode": false,
			"data": map[string]any{"object": object},
		}
	}
	piObject := func(piID, invoiceID string, cents int64, fields map[string]any) map[string]any {
		obj := map[string]any{
			"id": piID, "object": "payment_intent", "amount": cents, "amount_received": cents, "currency": "usd",
			"customer": "cus_webhook_payload",
			"metadata": map[string]any{"hardcount_tenant_id": tenantID, "hardcount_invoice_id": invoiceID, "hardcount_customer_id": customerID},
		}
		for k, v := range fields {
			obj[k] = v
		}
		return obj
	}

	idB := newInvoice("Card payment", 4500)
	deliver(stripeEvent("evt_wp_b", "payment_intent.succeeded", piObject("pi_wp_b", idB, 4500, map[string]any{"status": "succeeded"})), "payment_intent.succeeded")
	got = events.next("card payment", domain.EventInvoicePaid, domain.EventPaymentSucceeded)
	// The card used is stamped on the invoice after the payment commits.
	checkEventResource(t, "invoice.paid (card)", got[domain.EventInvoicePaid], getInvoice(idB),
		"payment_card_brand", "payment_card_last4", "updated_at")
	checkEventResource(t, "payment.succeeded", got[domain.EventPaymentSucceeded], getInvoice(idB),
		"payment_card_brand", "payment_card_last4", "updated_at")

	deliver(stripeEvent("evt_wp_b2", "payment_intent.succeeded", piObject("pi_wp_b2", idB, 4500, map[string]any{"status": "succeeded"})), "second payment_intent.succeeded")
	got = events.next("second charge", domain.EventPaymentDuplicateCharge)
	dup := got[domain.EventPaymentDuplicateCharge]
	// The anomaly marker is written on the invoice after the event.
	checkEventResource(t, "payment.duplicate_charge", dup, getInvoice(idB),
		"payment_anomaly_kind", "payment_anomaly_payment_intent_id", "payment_anomaly_captured_cents", "updated_at")
	if dup.Data["incoming_payment_intent_id"] != "pi_wp_b2" || dup.Data["captured_cents"] != float64(4500) {
		t.Errorf("payment.duplicate_charge extras = %v / %v, want pi_wp_b2 / 4500", dup.Data["incoming_payment_intent_id"], dup.Data["captured_cents"])
	}
	// The invoice names the other charge, the one it recorded (docs/api/webhook-events.md).
	if pi := flowStr(dup.Data["invoice"].(map[string]any), "stripe_payment_intent_id"); pi != "pi_wp_b" {
		t.Errorf("payment.duplicate_charge invoice.stripe_payment_intent_id = %q, want pi_wp_b", pi)
	}

	// A charge for less than the invoice owed: the invoice is paid by it
	// and names it.
	idF := newInvoice("Short charge", 5000)
	deliver(stripeEvent("evt_wp_f", "payment_intent.succeeded", piObject("pi_wp_f", idF, 4000, map[string]any{"status": "succeeded"})), "short payment_intent.succeeded")
	got = events.next("short charge", domain.EventInvoicePaid, domain.EventPaymentSucceeded, domain.EventPaymentAmountMismatch)
	mis := got[domain.EventPaymentAmountMismatch]
	// The anomaly is recorded in the payment's transaction, so the event
	// carries it; only the card stamp comes after the commit.
	checkEventResource(t, "payment.amount_mismatch", mis, getInvoice(idF),
		"payment_card_brand", "payment_card_last4", "updated_at")
	checkEventResource(t, "invoice.paid (short charge)", got[domain.EventInvoicePaid], getInvoice(idF),
		"payment_card_brand", "payment_card_last4", "updated_at")
	if mis.Data["incoming_payment_intent_id"] != "pi_wp_f" || mis.Data["captured_cents"] != float64(4000) {
		t.Errorf("payment.amount_mismatch extras = %v / %v, want pi_wp_f / 4000", mis.Data["incoming_payment_intent_id"], mis.Data["captured_cents"])
	}
	if inv := mis.Data["invoice"].(map[string]any); flowStr(inv, "stripe_payment_intent_id") != "pi_wp_f" || inv["amount_paid_cents"] != float64(5000) {
		t.Errorf("payment.amount_mismatch invoice = PI %v, paid %v; want pi_wp_f and 5000 booked", inv["stripe_payment_intent_id"], inv["amount_paid_cents"])
	}

	// A charge in another currency: the event shows the invoice as it was
	// before Hardcount recorded the charge, then the payment settles as usual.
	idG := newInvoice("Other currency", 6000)
	before := getInvoice(idG)
	deliver(stripeEvent("evt_wp_g", "payment_intent.succeeded", piObject("pi_wp_g", idG, 6000, map[string]any{"status": "succeeded", "currency": "eur"})), "payment_intent.succeeded in EUR")
	got = events.next("other currency", domain.EventPaymentCurrencyMismatch, domain.EventInvoicePaid, domain.EventPaymentSucceeded)
	cur := got[domain.EventPaymentCurrencyMismatch]
	checkEventResource(t, "payment.currency_mismatch", cur, before)
	if cur.Data["incoming_payment_intent_id"] != "pi_wp_g" || cur.Data["captured_cents"] != float64(6000) {
		t.Errorf("payment.currency_mismatch extras = %v / %v, want pi_wp_g / 6000", cur.Data["incoming_payment_intent_id"], cur.Data["captured_cents"])
	}
	// The charge's currency, as Hardcount writes currencies (upper case), beside
	// the invoice's.
	if cur.Data["charge_currency"] != "EUR" || flowStr(cur.Data["invoice"].(map[string]any), "currency") != "USD" {
		t.Errorf("payment.currency_mismatch charge_currency = %v, invoice currency %v; want EUR and USD",
			cur.Data["charge_currency"], cur.Data["invoice"].(map[string]any)["currency"])
	}

	idC := newInvoice("Declined card", 7300)
	deliver(stripeEvent("evt_wp_c", "payment_intent.payment_failed", piObject("pi_wp_c", idC, 7300, map[string]any{
		"status": "requires_payment_method", "last_payment_error": map[string]any{"message": "Your card was declined."},
	})), "payment_intent.payment_failed")
	got = events.next("decline", domain.EventPaymentFailed)
	checkEventResource(t, "payment.failed", got[domain.EventPaymentFailed], getInvoice(idC))

	// A dispute on B's payment.
	opened := time.Now().Add(-time.Hour).Truncate(time.Second).UTC()
	deliver(stripeEvent("evt_wp_dispute", "charge.dispute.created", map[string]any{
		"id": "du_wp", "object": "dispute", "amount": 4500, "currency": "usd", "charge": "ch_wp",
		"payment_intent": "pi_wp_b", "reason": "fraudulent", "status": "needs_response", "created": opened.Unix(),
		"livemode": false, "metadata": map[string]any{}, "is_charge_refundable": false, "balance_transactions": []any{},
		"evidence_details": map[string]any{"due_by": opened.Add(7 * 24 * time.Hour).Unix(), "has_evidence": false, "past_due": false, "submission_count": 0},
	}), "charge.dispute.created")
	got = events.next("dispute", domain.EventPaymentDisputeOpened)
	opn := got[domain.EventPaymentDisputeOpened]
	checkEventResource(t, "payment.dispute_opened", opn, getInvoice(idB))
	disputes := flowList(call("GET", "/v1/invoices/"+idB+"/disputes", flowReq{}).want(t, 200, "list disputes").body, "data")
	if len(disputes) != 1 || !reflect.DeepEqual(opn.Data["dispute"], map[string]any(disputes[0])) {
		t.Errorf("payment.dispute_opened dispute = %v, want the API's %v", opn.Data["dispute"], disputes)
	}
	deliver(stripeEvent("evt_wp_dispute_closed", "charge.dispute.closed", map[string]any{
		"id": "du_wp", "object": "dispute", "amount": 4500, "currency": "usd", "charge": "ch_wp",
		"payment_intent": "pi_wp_b", "reason": "fraudulent", "status": "lost", "created": opened.Unix(),
		"livemode": false, "metadata": map[string]any{}, "is_charge_refundable": false, "balance_transactions": []any{},
		"evidence_details": map[string]any{"due_by": opened.Add(7 * 24 * time.Hour).Unix(), "has_evidence": false, "past_due": false, "submission_count": 0},
	}), "charge.dispute.closed")
	got = events.next("dispute closed", domain.EventPaymentDisputeClosed)
	cls := got[domain.EventPaymentDisputeClosed]
	checkEventResource(t, "payment.dispute_closed", cls, getInvoice(idB))
	disputes = flowList(call("GET", "/v1/invoices/"+idB+"/disputes", flowReq{}).want(t, 200, "list disputes").body, "data")
	if len(disputes) != 1 || !reflect.DeepEqual(cls.Data["dispute"], map[string]any(disputes[0])) || disputes[0]["status"] != "lost" {
		t.Errorf("payment.dispute_closed dispute = %v, want the API's lost dispute %v", cls.Data["dispute"], disputes)
	}

	// A Checkout that saved a card, the same card saved through a Hardcount
	// setup session, then a new card for it from another setup session.
	deliver(stripeEvent("evt_wp_cs", "checkout.session.completed", map[string]any{
		"id": "cs_wp", "object": "checkout.session", "mode": "setup", "status": "complete",
		"customer": "cus_webhook_payload", "metadata": map[string]any{"hardcount_tenant_id": tenantID, "hardcount_customer_id": customerID},
	}), "checkout.session.completed")
	got = events.next("checkout card", domain.EventPaymentMethodUpdated)
	upd := got[domain.EventPaymentMethodUpdated]
	pms := flowList(call("GET", "/v1/customers/"+customerID+"/payment-methods", flowReq{}).want(t, 200, "list payment methods").body, "data")
	if len(pms) != 1 {
		t.Fatalf("payment methods after the checkout: %v, want 1", pms)
	}
	checkEventResource(t, "payment_method.updated", upd, pms[0])
	if upd.Data["stripe_customer_id"] != "cus_webhook_payload" {
		t.Errorf("payment_method.updated stripe_customer_id = %v, want cus_webhook_payload", upd.Data["stripe_customer_id"])
	}

	// The Checkout saved it as the customer's first card, so the default: the
	// setup intent for it changes nothing and sends nothing.
	deliver(stripeEvent("evt_wp_seti", "setup_intent.succeeded", map[string]any{
		"id": "seti_wp", "object": "setup_intent", "status": "succeeded", "payment_method": "pm_flow",
		"customer": "cus_webhook_payload", "metadata": map[string]any{"hardcount_customer_id": customerID},
	}), "setup_intent.succeeded")
	if same := events.next("setup intent for the saved card"); len(same) != 0 {
		t.Errorf("a setup intent for the card already saved as the default queued %v, want nothing", same)
	}

	// Stripe makes a new PaymentMethod each time a card is saved, even the
	// same physical card: Hardcount replaces the old row with the new one.
	deliver(stripeEvent("evt_wp_seti_new", "setup_intent.succeeded", map[string]any{
		"id": "seti_wp_new", "object": "setup_intent", "status": "succeeded", "payment_method": "pm_flow_new",
		"customer": "cus_webhook_payload", "metadata": map[string]any{"hardcount_customer_id": customerID},
	}), "setup_intent.succeeded for a new card")
	got = events.next("setup intent", domain.EventPaymentMethodAttached)
	att := got[domain.EventPaymentMethodAttached]
	pms = flowList(call("GET", "/v1/customers/"+customerID+"/payment-methods", flowReq{}).want(t, 200, "list payment methods").body, "data")
	if len(pms) != 1 {
		t.Fatalf("payment methods: %v, want 1", pms)
	}
	checkEventResource(t, "payment_method.attached", att, pms[0])
	if att.Data["stripe_payment_method_id"] != "pm_flow_new" {
		t.Errorf("payment_method.attached stripe_payment_method_id = %v, want pm_flow_new", att.Data["stripe_payment_method_id"])
	}

	// A card saved for another product on the same Stripe account: Hardcount
	// does not know the customer, so the event is acknowledged and recorded,
	// and no card is saved. A 500 would make Stripe send it again for days.
	deliver(stripeEvent("evt_wp_seti_foreign", "setup_intent.succeeded", map[string]any{
		"id": "seti_wp_foreign", "object": "setup_intent", "status": "succeeded", "payment_method": "pm_other_product",
		"customer": "cus_other_product", "metadata": map[string]any{},
	}), "setup_intent.succeeded of another product")
	if got := events.next("another product's card"); len(got) != 0 {
		t.Errorf("another product's card queued %v, want nothing", got)
	}

	// The operator removes the card; then Stripe's events for it arrive late.
	// The card stays removed and is not in the API's list, so no
	// payment_method.* event names it.
	call("DELETE", "/v1/customers/"+customerID+"/payment-methods/"+flowStr(pms[0], "id"), flowReq{}).want(t, 200, "remove card")
	events.next("remove card")
	deliver(stripeEvent("evt_wp_seti_late", "setup_intent.succeeded", map[string]any{
		"id": "seti_wp_late", "object": "setup_intent", "status": "succeeded", "payment_method": "pm_flow_new",
		"customer": "cus_webhook_payload", "metadata": map[string]any{"hardcount_customer_id": customerID},
	}), "late setup_intent.succeeded")
	deliver(stripeEvent("evt_wp_cs_late", "checkout.session.completed", map[string]any{
		"id": "cs_wp_late", "object": "checkout.session", "mode": "setup", "status": "complete",
		"customer": "cus_webhook_payload", "metadata": map[string]any{"hardcount_tenant_id": tenantID, "hardcount_customer_id": customerID},
	}), "late checkout.session.completed")
	if late := events.next("late card events"); len(late) != 0 {
		t.Errorf("late events for a removed card queued %v, want none", late)
	}
	if pms = flowList(call("GET", "/v1/customers/"+customerID+"/payment-methods", flowReq{}).want(t, 200, "list payment methods").body, "data"); len(pms) != 0 {
		t.Errorf("payment methods after the late events: %v, want none", pms)
	}
	// Money for the voided invoice D.
	deliver(stripeEvent("evt_wp_d", "payment_intent.succeeded", piObject("pi_wp_d", idD, 3000, map[string]any{"status": "succeeded"})), "payment on a voided invoice")
	got = events.next("payment on a voided invoice", domain.EventPaymentReceivedOnVoidedInvoice)
	rov := got[domain.EventPaymentReceivedOnVoidedInvoice]
	checkEventResource(t, "payment.received_on_voided_invoice", rov, getInvoice(idD),
		"payment_anomaly_kind", "payment_anomaly_payment_intent_id", "payment_anomaly_captured_cents", "updated_at")
	if rov.Data["incoming_payment_intent_id"] != "pi_wp_d" || rov.Data["captured_cents"] != float64(3000) {
		t.Errorf("payment.received_on_voided_invoice extras = %v / %v, want pi_wp_d / 3000", rov.Data["incoming_payment_intent_id"], rov.Data["captured_cents"])
	}
	// D was never charged: no PaymentIntent, and not paid outside Hardcount
	// either. docs/api/webhook-events.md says so.
	if inv := rov.Data["invoice"].(map[string]any); inv["stripe_payment_intent_id"] != nil || inv["paid_out_of_band"] != false {
		t.Errorf("payment.received_on_voided_invoice invoice = PI %v, paid_out_of_band %v; want none and false", inv["stripe_payment_intent_id"], inv["paid_out_of_band"])
	}
}

// TestE2E_WebhookPayloads_Subscription drives every operator-side
// subscription.* emitter through the API.
func TestE2E_WebhookPayloads_Subscription(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ts := httptest.NewServer(NewServer(db, clock.Real()))
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Webhook Payload Subs Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}
	events := &webhookCursor{t: t, db: db, tenantID: tenantID}

	plan := func(code string) string {
		return flowStr(call("POST", "/v1/plans", flowReq{body: map[string]any{
			"code": code, "name": code, "currency": "USD",
		}}).want(t, 201, "create plan "+code).body, "id")
	}
	starter := plan("wp-starter")
	customerID := flowStr(call("POST", "/v1/customers", flowReq{body: map[string]any{
		"external_id": "wp-subs", "display_name": "Webhook Payload Subs",
	}}).want(t, 201, "create customer").body, "id")
	events.next("setup")

	getSub := func(id string) map[string]any {
		t.Helper()
		return call("GET", "/v1/subscriptions/"+id, flowReq{}).want(t, 200, "get subscription").body
	}
	// step makes one call and returns the one eventType event it queued.
	step := func(what, eventType string, method, path string, body any, status int) outboxEvent {
		t.Helper()
		call(method, path, flowReq{body: body}).want(t, status, what)
		return events.next(what, eventType)[eventType]
	}

	call("POST", "/v1/customers/"+customerID+"/plan", flowReq{body: map[string]any{"plan_id": starter}}).want(t, 200, "set plan")
	subID := flowStr(flowList(call("GET", "/v1/subscriptions?customer_id="+customerID+"&status=active", flowReq{}).want(t, 200, "list subscriptions").body, "data")[0], "id")
	base := "/v1/subscriptions/" + subID
	created, createdSub := events.next("create", domain.EventSubscriptionCreated)[domain.EventSubscriptionCreated], getSub(subID)
	checkEventResource(t, "subscription.created", created, createdSub)
	// A subscription and its event carry no billing_thresholds, and the two
	// threshold routes answer 404 and queue nothing.
	if v, ok := createdSub["billing_thresholds"]; ok {
		t.Errorf("GET subscription carries billing_thresholds: %v", v)
	}
	if v, ok := created.Data["subscription"].(map[string]any)["billing_thresholds"]; ok {
		t.Errorf("subscription.created carries billing_thresholds: %v", v)
	}
	call("PUT", base+"/billing-thresholds", flowReq{body: map[string]any{"amount_gte": 50000}}).want(t, 404, "set spend thresholds")
	call("DELETE", base+"/billing-thresholds", flowReq{}).want(t, 404, "clear spend thresholds")
	if extra := events.next("spend threshold routes"); len(extra) != 0 {
		t.Errorf("the spend threshold routes queued %v, want none", extra)
	}

	ev := step("cancel", domain.EventSubscriptionCanceled, "DELETE", "/v1/customers/"+customerID+"/plan", nil, 200)
	checkEventResource(t, "subscription.canceled", ev, getSub(subID))
	if ev.Data["canceled_by"] != "operator" {
		t.Errorf("subscription.canceled canceled_by = %v, want operator", ev.Data["canceled_by"])
	}
}

// TestE2E_WebhookPayloads_CreditBalance drives the credit.balance_*
// emitters: grants and adjustments for the settled balance, usage and the
// credit_warning job for the live figure.
func TestE2E_WebhookPayloads_CreditBalance(t *testing.T) {
	db := testutil.SetupTestDB(t)
	srv := NewServer(db, clock.Real())
	ts := httptest.NewServer(srv)
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Webhook Payload Credit Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, body any) flowResp {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body})
	}
	events := &webhookCursor{t: t, db: db, tenantID: tenantID}

	meter := flowStr(call("POST", "/v1/meters", map[string]any{"event_name": "wp_calls", "name": "Calls", "unit": "calls"}).want(t, 201, "create meter").body, "id")
	plan := flowStr(call("POST", "/v1/plans", map[string]any{
		"code": "wp-credit", "name": "WP credit", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meter, "unit_amount_cents": "1"}},
	}).want(t, 201, "create plan").body, "id")
	customerID := flowStr(call("POST", "/v1/customers", map[string]any{
		"external_id": "wp-credit", "display_name": "Webhook Payload Credit", "plan_id": plan,
	}).want(t, 201, "create customer").body, "id")
	// Only a dashboard session changes settings.
	flowDo(t, ts, "PUT", "/v1/settings", flowReq{
		cookie: flowSignIn(t, db, ts, tenantID),
		body:   map[string]any{"credit_balance_low_threshold_cents": 1000},
	}).want(t, 200, "set low threshold")
	events.next("setup")
	balance := func(currency string) map[string]any {
		t.Helper()
		for _, b := range flowList(call("GET", "/v1/credits/balance/"+customerID, nil).want(t, 200, "get balance").body, "data") {
			if flowStr(b, "currency") == currency {
				return b
			}
		}
		t.Fatalf("no %s balance", currency)
		return nil
	}

	call("POST", "/v1/credits/grant", map[string]any{
		"customer_id": customerID, "currency": "USD", "amount_cents": 5000, "description": "starter credit",
	}).want(t, 201, "grant")
	got := events.next("grant", domain.EventCreditBalanceRecovered)
	checkEventResource(t, "credit.balance_recovered", got[domain.EventCreditBalanceRecovered], balance("USD"))

	call("POST", "/v1/usage-events", map[string]any{
		"external_customer_id": "wp-credit", "event_name": "wp_calls", "quantity": 4500, "idempotency_key": "wp-use-1",
	}).want(t, 201, "report usage")
	// A deduction in the same window: usage still names the fall.
	call("POST", "/v1/credits/adjust", map[string]any{
		"customer_id": customerID, "currency": "USD", "amount_cents": -100, "description": "a cent or so",
	}).want(t, 201, "deduct")
	events.next("deduct")
	srv.CreditWarner.Run(testutil.AtRealTime())
	got = events.next("usage below the threshold", domain.EventCreditBalanceLow)
	low := got[domain.EventCreditBalanceLow]
	checkEventResource(t, "credit.balance_low", low, balance("USD"))
	live := flowList(call("GET", "/v1/credits/balance/"+customerID+"/live", nil).want(t, 200, "get live balance").body, "balances")
	if len(live) != 1 || !reflect.DeepEqual(low.Data["live_balance"], live[0]) || flowInt(live[0], "estimated_remaining_cents") != 400 {
		t.Errorf("credit.balance_low live_balance = %v, want the live read's entry %v, 400 left", low.Data["live_balance"], live)
	}
	if low.Data["threshold_cents"] != float64(1000) || low.Data["reason"] != "usage" {
		t.Errorf("credit.balance_low threshold_cents = %v, reason = %v; want 1000, usage", low.Data["threshold_cents"], low.Data["reason"])
	}

	call("POST", "/v1/credits/adjust", map[string]any{
		"customer_id": customerID, "currency": "USD", "amount_cents": -4900, "description": "all of it",
	}).want(t, 201, "adjust to zero")
	got = events.next("adjust to zero", domain.EventCreditBalanceDepleted)
	checkEventResource(t, "credit.balance_depleted", got[domain.EventCreditBalanceDepleted], balance("USD"))
}

// TestE2E_WebhookPayloads_Engine drives the engine's emitters: a cycle
// close.
func TestE2E_WebhookPayloads_Engine(t *testing.T) {
	db := testutil.SetupTestDB(t)
	start := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	wall := clock.NewFake(start)
	srv := NewServer(db, wall)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	tenantID := testutil.CreateTestTenant(t, db, "Webhook Payload Engine Co")
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, body any) flowResp {
		t.Helper()
		return flowDo(t, ts, method, path, flowReq{bearer: key, body: body})
	}
	events := &webhookCursor{t: t, db: db, tenantID: tenantID}

	meterID := flowStr(call("POST", "/v1/meters", map[string]any{
		"event_name": "wpe_calls", "name": "Calls", "unit": "calls",
	}).want(t, 201, "create meter").body, "id")
	planID := flowStr(call("POST", "/v1/plans", map[string]any{
		"code": "wpe-plan", "name": "wpe-plan", "currency": "USD",
		"prices": []map[string]any{{"meter_id": meterID, "unit_amount_cents": "1"}},
	}).want(t, 201, "create plan").body, "id")
	getInvoice := func(id string) map[string]any {
		t.Helper()
		return flowObj(call("GET", "/v1/invoices/"+id, nil).want(t, 200, "get invoice").body, "invoice")
	}
	events.next("setup")

	// A cycle close bills the first month's usage.
	customerID := flowStr(call("POST", "/v1/customers", map[string]any{
		"external_id": "wpe-sub", "display_name": "wpe-sub", "email": "wpe-sub@payload.test",
	}).want(t, 201, "create customer").body, "id")
	call("POST", "/v1/customers/"+customerID+"/plan", map[string]any{"plan_id": planID}).want(t, 200, "set plan")
	call("POST", "/v1/usage-events", map[string]any{
		"external_customer_id": "wpe-sub", "event_name": "wpe_calls", "quantity": 4900, "idempotency_key": "wpe-use-1",
	}).want(t, 201, "report usage")
	closeAt := start.AddDate(0, 1, 0).Add(time.Hour)
	tickAt(t, srv, wall, closeAt)
	got := events.next("cycle close", domain.EventSubscriptionCreated, domain.EventInvoiceFinalized)
	cycle := got[domain.EventInvoiceFinalized]
	checkEventResource(t, "invoice.finalized (cycle)", cycle, getInvoice(flowStr(cycle.Data["invoice"].(map[string]any), "id")))
}
