package domain

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// go test ./internal/domain -run TestWebhookPayloadGolden -update rewrites
// the goldens. Review the diff: every change is a change to a public
// contract.
var updateGolden = flag.Bool("update", false, "rewrite the webhook payload goldens")

var goldenAt = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) *time.Time {
	t := goldenAt.Add(d)
	return &t
}

// The fixed resources every golden is rendered from. They match what the
// code queues: a usage invoice that credit pays at a period close, and a
// top-up with its tax, paid by card or another way. Some set fields the API
// works out at read time (an invoice's attention, recovery_warning and
// billing_period_display, a subscription's current_billing_period_display)
// so the goldens show those are left out.

// goldenUsageInvoice is a period's usage invoice as the close finalizes it:
// untaxed, never charged to a card, and queued until credit pays it.
func goldenUsageInvoice() Invoice {
	return Invoice{
		ID:                   "hc_inv_golden",
		TenantID:             "hc_ten_golden",
		CustomerID:           "hc_cus_golden",
		SubscriptionID:       "hc_sub_golden",
		InvoiceNumber:        "HC-000042",
		Status:               InvoiceFinalized,
		PaymentStatus:        PaymentPending,
		Currency:             "USD",
		SubtotalCents:        573,
		TaxFacts:             TaxFacts{TaxStatus: InvoiceTaxOK},
		TotalAmountCents:     573,
		AmountDueCents:       573,
		BillingPeriodStart:   goldenAt.Add(-30 * 24 * time.Hour),
		BillingPeriodEnd:     goldenAt,
		BillingTimezone:      "UTC",
		BillingPeriodDisplay: "Sep 1, 2026 – Sep 30, 2026",
		IssuedAt:             at(0),
		DueAt:                at(30 * 24 * time.Hour),
		NetPaymentTermDays:   30,
		AutoChargePending:    true,
		BillingReason:        BillingReasonSubscriptionCycle,
		BillToSnapshot:       &DocumentBillTo{DisplayName: "ACME Corp", Email: "billing@acme.com"},
		PublicToken:          "hc_pinv_golden",
		Attention:            &Attention{Severity: "warning", Reason: "overdue", Message: "read-time only"},
		RecoveryWarning:      &PaymentBlock{Code: "read_time_only"},
		CreatedAt:            goldenAt,
		UpdatedAt:            goldenAt,
	}
}

// goldenUsageInvoicePaid is the same invoice once credit paid it.
func goldenUsageInvoicePaid() Invoice {
	inv := goldenUsageInvoice()
	inv.Status, inv.PaymentStatus = InvoicePaid, PaymentSucceeded
	inv.AmountDueCents, inv.CreditsAppliedCents = 0, 573
	inv.AutoChargePending = false
	inv.PaidAt = at(0)
	return inv
}

// goldenTopup is a top-up before it is paid: a draft with no number and no
// buyer details yet, its tax worked out when it was made.
func goldenTopup() Invoice {
	return Invoice{
		ID:            "hc_inv_golden_topup",
		TenantID:      "hc_ten_golden",
		CustomerID:    "hc_cus_golden",
		Status:        InvoiceDraft,
		PaymentStatus: PaymentPending,
		Currency:      "USD",
		SubtotalCents: 5000,
		TaxFacts: TaxFacts{
			TaxAmountCents: 412, TaxRate: 8.25, TaxName: "Sales tax",
			TaxProvider: "manual", TaxStatus: InvoiceTaxOK,
		},
		TotalAmountCents:   5412,
		AmountDueCents:     5412,
		BillingPeriodStart: goldenAt,
		BillingPeriodEnd:   goldenAt,
		BillingTimezone:    "UTC",
		BillingReason:      BillingReasonTopup,
		PublicToken:        "hc_pinv_golden_topup",
		CreatedAt:          goldenAt,
		UpdatedAt:          goldenAt,
	}
}

// goldenTopupVoided is the top-up withdrawn a minute after it was made.
func goldenTopupVoided() Invoice {
	inv := goldenTopup()
	inv.Status, inv.VoidedAt = InvoiceVoided, at(time.Minute)
	inv.UpdatedAt = goldenAt.Add(time.Minute)
	return inv
}

// goldenTopupPaid is the top-up once a payment numbered and paid it.
func goldenTopupPaid() Invoice {
	inv := goldenTopup()
	inv.InvoiceNumber = "HC-000043"
	inv.BillToSnapshot = &DocumentBillTo{DisplayName: "ACME Corp", Email: "billing@acme.com"}
	inv.Status, inv.PaymentStatus = InvoicePaid, PaymentSucceeded
	inv.AmountDueCents, inv.AmountPaidCents = 0, 5412
	inv.IssuedAt, inv.PaidAt = at(time.Minute), at(time.Minute)
	inv.UpdatedAt = goldenAt.Add(time.Minute)
	return inv
}

// goldenTopupPaidByCard is the top-up paid by card. With stamped, it also
// carries the card's brand and last 4 digits. Those are written after the
// payment commits: payment.succeeded and invoice.paid are queued before
// that, so they lack them, and later events have them.
func goldenTopupPaidByCard(stamped bool) Invoice {
	inv := goldenTopupPaid()
	inv.StripePaymentIntentID = "pi_golden"
	if stamped {
		inv.PaymentCardBrand, inv.PaymentCardLast4 = "visa", "4242"
	}
	return inv
}

func goldenSubscription() Subscription {
	return Subscription{
		ID:                          "hc_sub_golden",
		TenantID:                    "hc_ten_golden",
		Code:                        "acme-pro",
		DisplayName:                 "Acme Pro",
		CustomerID:                  "hc_cus_golden",
		PlanID:                      "hc_pln_pro",
		Status:                      SubscriptionActive,
		StartedAt:                   at(-30 * 24 * time.Hour),
		CurrentBillingPeriodStart:   at(0),
		CurrentBillingPeriodEnd:     at(31 * 24 * time.Hour),
		CurrentBillingPeriodDisplay: "read-time only",
		NextBillingAt:               at(31 * 24 * time.Hour),
		CreatedAt:                   goldenAt.Add(-30 * 24 * time.Hour),
		UpdatedAt:                   goldenAt,
	}
}

func goldenPaymentMethod() PaymentMethodView {
	return PaymentMethodView{
		ID: "hc_pm_golden", CustomerID: "hc_cus_golden", Type: "card", Chargeable: true,
		CardBrand: "visa", CardLast4: "4242", CardExpMo: 12, CardExpYr: 2030,
		IsDefault: true, CreatedAt: goldenAt,
	}
}

func goldenCreditBalance() CreditBalance {
	return CreditBalance{
		CustomerID: "hc_cus_golden", Currency: "USD", BalanceCents: 900,
		TotalGranted: 10000, TotalUsed: 8000, TotalExpired: 100, TotalRetired: 500, TotalDeducted: 500,
	}
}

func goldenDispute() InvoiceDispute {
	return InvoiceDispute{
		ID: "hc_dsp_golden", InvoiceID: "hc_inv_golden_topup", StripeDisputeID: "du_golden",
		StripeChargeID: "ch_golden", StripePaymentIntentID: "pi_golden", Status: DisputeStatus("needs_response"),
		Reason: "fraudulent", AmountCents: 5412, Currency: "USD", EvidenceDueBy: at(7 * 24 * time.Hour),
		OpenedAt: goldenAt, Livemode: false, CreatedAt: goldenAt, UpdatedAt: goldenAt,
	}
}

func goldenStripeRefund() InvoiceStripeRefund {
	return InvoiceStripeRefund{
		ID: "hc_srf_golden", InvoiceID: "hc_inv_golden_topup", StripeRefundID: "re_golden",
		StripePaymentIntentID: "pi_golden", StripeChargeID: "ch_golden", AmountCents: 4000, Currency: "USD",
		Status: StripeRefundSucceeded, Reason: "requested_by_customer", Outcome: StripeRefundRecordedAsCreditNote,
		CreditNoteID: "hc_cn_golden", RefundCreatedAt: goldenAt, LastEventAt: goldenAt, LastStripeEventID: "evt_golden",
		Livemode: false, CreatedAt: goldenAt, UpdatedAt: goldenAt,
	}
}

// goldenWebhookData renders one event type's data from the fixed resources,
// with the extras its emitter sets filled with fixed values.
func goldenWebhookData(t *testing.T, eventType string) map[string]any {
	t.Helper()
	card := goldenTopupPaidByCard(true)
	anomaly := map[string]any{"incoming_payment_intent_id": "pi_second", "captured_cents": int64(5412)}
	switch eventType {
	case EventInvoiceFinalized:
		return InvoiceWebhookData(goldenUsageInvoice(), nil)
	case EventInvoicePaid:
		return InvoiceWebhookData(goldenUsageInvoicePaid(), nil)
	case EventPaymentSucceeded:
		return InvoiceWebhookData(goldenTopupPaidByCard(false), nil)
	case EventPaymentFailed:
		inv := goldenTopup()
		inv.PaymentStatus, inv.StripePaymentIntentID, inv.LastPaymentError = PaymentFailed, "pi_golden", "Your card was declined."
		inv.UpdatedAt = goldenAt.Add(time.Minute)
		return InvoiceWebhookData(inv, nil)
	case EventInvoiceVoided:
		return InvoiceWebhookData(goldenTopupVoided(), nil)
	case EventInvoicePaymentRecorded:
		inv := goldenTopupPaid()
		inv.PaidOutOfBand = true
		return InvoiceWebhookData(inv, map[string]any{"recovered_from": string(InvoiceDraft)})
	case EventPaymentDuplicateCharge:
		return InvoiceWebhookData(card, anomaly)
	case EventPaymentAmountMismatch:
		// The charge was short. It still pays the invoice, and the same
		// write marks the shortfall on it, so the event carries the mark.
		inv := goldenTopupPaidByCard(false)
		inv.PaymentAnomalyKind, inv.PaymentAnomalyPaymentIntentID, inv.PaymentAnomalyCapturedCents = EventPaymentAmountMismatch, "pi_golden", 4412
		return InvoiceWebhookData(inv, map[string]any{"incoming_payment_intent_id": "pi_golden", "captured_cents": int64(4412)})
	case EventPaymentReceivedOnVoidedInvoice:
		return InvoiceWebhookData(goldenTopupVoided(), anomaly)
	case EventPaymentCurrencyMismatch:
		// The top-up as the charge finds it: the event is saved before the
		// payment is recorded, so the invoice is not paid yet.
		anomaly["charge_currency"] = "EUR"
		return InvoiceWebhookData(goldenTopup(), anomaly)
	case EventPaymentDisputeOpened:
		return InvoiceWebhookData(card, map[string]any{"dispute": goldenDispute()})
	case EventPaymentDisputeClosed:
		d := goldenDispute()
		d.Status, d.ClosedAt = DisputeStatus("won"), at(10*24*time.Hour)
		return InvoiceWebhookData(card, map[string]any{"dispute": d})
	case EventPaymentRefundedInStripe:
		return InvoiceWebhookData(card, map[string]any{"refund": goldenStripeRefund()})
	case EventPaymentMethodAttached:
		return PaymentMethodWebhookData(goldenPaymentMethod(), map[string]any{"stripe_payment_method_id": "pm_golden"})
	case EventPaymentMethodUpdated:
		return PaymentMethodWebhookData(goldenPaymentMethod(), map[string]any{"stripe_customer_id": "cus_golden"})
	case EventSubscriptionCreated:
		return SubscriptionWebhookData(goldenSubscription(), nil)
	case EventSubscriptionCanceled:
		return SubscriptionWebhookData(goldenSubscription(), map[string]any{"canceled_by": "operator"})
	case EventCreditBalanceRecovered:
		return CreditBalanceWebhookData(goldenCreditBalance(), nil)
	case EventCreditBalanceDepleted:
		return CreditBalanceWebhookData(goldenCreditBalance(), map[string]any{"reason": string(CreditBalanceUsage)})
	case EventCreditBalanceLow:
		// The settled balance is still above the threshold; the live figure is under it.
		b := goldenCreditBalance()
		b.BalanceCents, b.TotalUsed = 2000, 6900
		live := CreditLiveCurrency{Currency: "USD", BalanceCents: 2000, UnbilledUsageCents: 1200, EstimatedRemainingCents: 800}
		return CreditBalanceWebhookData(b, map[string]any{"live_balance": live, "reason": string(CreditBalanceUsage), "threshold_cents": int64(1000)})
	case EventCreditCommitRetired:
		return CreditBalanceWebhookData(goldenCreditBalance(), map[string]any{
			"grant_id": "hc_ccl_golden", "funding_invoice_id": "hc_inv_commit", "credit_note_id": "hc_cn_golden",
			"retired_cents": int64(500), "refunded_gross_cents": int64(500), "remaining_after_cents": int64(0),
		})
	case EventUsageUnpriced:
		return UnpricedUsageWebhookData(NewUnpricedUsageReport(goldenAt.Add(-time.Hour), goldenAt, []UnpricedUsageLine{{
			PlanID: "hc_pln_golden", MeterID: "hc_mtr_golden", Reason: UnpricedNoPrice,
			Labels:   map[string]any{"model": "gpt-5", "token_type": "input"},
			Quantity: decimal.RequireFromString("125000"), Events: 40, Customers: 3,
			FirstAt:           goldenAt.Add(-50 * time.Minute),
			ProviderCostCents: decimal.RequireFromString("15.625"), EventsWithoutCost: 2,
		}}))
	}
	t.Fatalf("no golden fixture for %s: add one", eventType)
	return nil
}

// TestWebhookPayloadGolden renders every catalog event's data from fixed
// resources and compares it with the checked-in golden, so any change to a
// payload is a visible diff. Each golden also passes CheckWebhookData.
func TestWebhookPayloadGolden(t *testing.T) {
	dir := filepath.Join("testdata", "webhook_payloads")
	if *updateGolden {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, eventType := range sortedKeys(KnownWebhookEventTypes) {
		t.Run(eventType, func(t *testing.T) {
			data := goldenWebhookData(t, eventType)
			if err := CheckWebhookData(eventType, data); err != nil {
				t.Fatalf("golden data breaks the payload rule: %v", err)
			}
			got, err := json.MarshalIndent(data, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join(dir, eventType+".json")
			if *updateGolden {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden (run with -update to create it): %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s data differs from %s (run with -update and review the diff)\n--- got\n%s", eventType, path, got)
			}
		})
	}
}

// TestWebhookPayloadGolden_NoStrayGoldens: a golden for an event the
// catalog no longer has would document a payload nobody sends.
func TestWebhookPayloadGolden_NoStrayGoldens(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("testdata", "webhook_payloads"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		eventType := name[:len(name)-len(filepath.Ext(name))]
		if !KnownWebhookEventTypes[eventType] {
			t.Errorf("golden %s is for %q, which is not in the catalog", name, eventType)
		}
	}
}

// TestWebhookData_LeavesOutReadTimeFields pins what the builders drop:
// fields the API works out per read describe the read, not the event.
func TestWebhookData_LeavesOutReadTimeFields(t *testing.T) {
	inv := InvoiceWebhookData(goldenUsageInvoicePaid(), nil)["invoice"].(map[string]any)
	for _, k := range []string{"attention", "recovery_warning", "billing_period_display"} {
		if _, ok := inv[k]; ok {
			t.Errorf("invoice resource carries read-time field %q", k)
		}
	}
	sub := SubscriptionWebhookData(goldenSubscription(), nil)["subscription"].(map[string]any)
	if _, ok := sub["current_billing_period_display"]; ok {
		t.Error("subscription resource carries current_billing_period_display")
	}
}

// TestWebhookData_KeepsLargeAmountsExact: amounts are json.Number in the
// built data, so a large cents figure does not pass through a float64.
func TestWebhookData_KeepsLargeAmountsExact(t *testing.T) {
	inv := goldenUsageInvoicePaid()
	inv.TotalAmountCents = 9_007_199_254_740_993 // 2^53 + 1: not exact as a float64
	data := InvoiceWebhookData(inv, nil)
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"total_amount_cents":9007199254740993`)) {
		t.Errorf("total_amount_cents lost precision: %s", raw)
	}
}

func TestWebhookEventCustomerID(t *testing.T) {
	cases := []struct {
		eventType string
		data      map[string]any
		want      string
	}{
		{EventInvoicePaid, InvoiceWebhookData(goldenUsageInvoicePaid(), nil), "hc_cus_golden"},
		{EventSubscriptionCreated, SubscriptionWebhookData(goldenSubscription(), nil), "hc_cus_golden"},
		// A customer.* event stored before migration 00275 names the customer by id.
		{"customer.email_bounced", map[string]any{"customer": map[string]any{"id": "hc_cus_golden"}, "reason": "x"}, "hc_cus_golden"},
		{EventPaymentMethodAttached, PaymentMethodWebhookData(goldenPaymentMethod(), nil), "hc_cus_golden"},
		// A dunning.* event stored before migration 00278 names it in its run.
		{"dunning.started", map[string]any{"dunning_run": map[string]any{"customer_id": "hc_cus_golden"}}, "hc_cus_golden"},
		{EventCreditBalanceLow, CreditBalanceWebhookData(goldenCreditBalance(), nil), "hc_cus_golden"},
		// An event stored before ADR-131 carried customer_id at the top.
		{EventInvoicePaid, map[string]any{"invoice_id": "hc_inv_old", "customer_id": "hc_cus_old"}, "hc_cus_old"},
		{EventInvoicePaid, map[string]any{}, ""},
	}
	for _, c := range cases {
		if got := WebhookEventCustomerID(c.eventType, c.data); got != c.want {
			t.Errorf("%s: customer id = %q, want %q", c.eventType, got, c.want)
		}
	}
}

func TestCheckWebhookData(t *testing.T) {
	if err := CheckWebhookData(EventInvoicePaid, InvoiceWebhookData(goldenUsageInvoicePaid(), nil)); err != nil {
		t.Errorf("valid data refused: %v", err)
	}
	old := map[string]any{"invoice_id": "hc_inv_1", "customer_id": "hc_cus_1", "amount_paid_cents": 100}
	if err := CheckWebhookData(EventInvoicePaid, old); err == nil {
		t.Error("the pre-ADR-131 flat payload passed the check")
	}
	stray := InvoiceWebhookData(goldenUsageInvoicePaid(), map[string]any{"currency": "USD"})
	if err := CheckWebhookData(EventInvoicePaid, stray); err == nil {
		t.Error("an unlisted extra key passed the check")
	}
	wrong := SubscriptionWebhookData(goldenSubscription(), nil)
	if err := CheckWebhookData(EventInvoicePaid, wrong); err == nil {
		t.Error("a subscription resource on an invoice event passed the check")
	}
}
