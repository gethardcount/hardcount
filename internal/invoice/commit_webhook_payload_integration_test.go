package invoice_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// TestUnusedCreditRefund_WebhookCarriesTheBalance: credit.revoked
// queues the customer's balance in the grant's currency as GET
// /v1/credits/balance/{customer_id} lists it, after the revocation, with the
// revocation's own figures beside it (ADR-131). The depletion the revocation
// causes carries the same balance.
func TestUnusedCreditRefund_WebhookCarriesTheBalance(t *testing.T) {
	h, ctx := newCommitHarness(t, "Unused Credit Refund Webhook Payload")
	inv := h.createTopup(t, ctx, "USD", 9000, 10000)
	payOffline(t, h, ctx, inv.ID)
	drain(t, h, ctx, 4000, 1)

	cn, err := newUnusedCreditRefundCNService(h).RefundUnusedCredit(ctx, h.tenantID, creditnote.UnusedCreditRefundInput{
		InvoiceID: inv.ID, AllUnusedCredit: true, Reason: "customer churned",
	})
	if err != nil {
		t.Fatalf("refund: %v", err)
	}

	balances, err := h.creditSvc.GetBalance(ctx, h.tenantID, h.custID)
	if err != nil || len(balances) != 1 {
		t.Fatalf("balance = %+v, %v; want one USD balance", balances, err)
	}
	enc, _ := json.Marshal(balances[0])
	var want map[string]any
	if err := json.Unmarshal(enc, &want); err != nil {
		t.Fatal(err)
	}

	event := func(eventType string) map[string]any {
		t.Helper()
		tx, err := h.db.BeginTx(ctx, postgres.TxBypass, "")
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer postgres.Rollback(tx)
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT payload FROM webhook_outbox
			WHERE tenant_id = $1 AND event_type = $2 ORDER BY created_at DESC, id DESC LIMIT 1`, h.tenantID, eventType).Scan(&raw); err != nil {
			t.Fatalf("read %s: %v", eventType, err)
		}
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		if err := domain.CheckWebhookData(eventType, data); err != nil {
			t.Fatal(err)
		}
		if got := data[domain.WebhookResourceCreditBalance]; !reflect.DeepEqual(got, any(want)) {
			t.Errorf("%s: data.credit_balance differs from the API's:\n got %v\nwant %v", eventType, got, want)
		}
		return data
	}

	creditRevoked := event(domain.EventCreditRevoked)
	grant, ok := h.commitGrant(t, ctx, inv.ID)
	if !ok {
		t.Fatal("no commit grant")
	}
	for k, v := range map[string]any{
		"grant_id": grant.ID, "funding_invoice_id": inv.ID, "credit_note_id": cn.ID,
		"revoked_cents": float64(6000), "remaining_after_cents": float64(0),
	} {
		if creditRevoked[k] != v {
			t.Errorf("credit.revoked %s = %v, want %v", k, creditRevoked[k], v)
		}
	}
	if _, ok := creditRevoked["refunded_gross_cents"].(float64); !ok {
		t.Errorf("credit.revoked refunded_gross_cents = %v, want a number", creditRevoked["refunded_gross_cents"])
	}
	event(domain.EventCreditBalanceDepleted)
}
