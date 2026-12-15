package payment

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// The charge call's own decline is a report like the webhook's: it fires
// payment.failed and the customer email once per PaymentIntent, whichever
// arrives first, and with no webhook at all, so a decline whose webhook is
// lost still tells the customer.

func declineClient(pi string) *mockStripeClient {
	return &mockStripeClient{shouldFail: true, failErr: &PaymentError{
		Message: "Your card was declined.", PaymentIntentID: pi, Unknown: false,
	}}
}

func newDeclineStripe(client *mockStripeClient, invoices *mockInvoiceUpdater) (*Stripe, *recordingFailedEmail) {
	email := &recordingFailedEmail{}
	s := NewStripe(client, invoices, newMockWebhookStore(), nil)
	s.SetEmailPaymentFailed(email, staticCustomerEmail{})
	return s, email
}

func TestChargeDecline_NotifiesWithoutAWebhook(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	snapshot := pendingSnapshot()
	invoices.invoices["inv_1"] = snapshot
	s, email := newDeclineStripe(declineClient("pi_X"), invoices)

	if _, err := s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", snapshot, testHold, "cus_stripe", "pm_test"); err == nil {
		t.Fatal("a decline must return an error to the caller")
	}
	got := invoices.invoices["inv_1"]
	// The counter moves twice: the stamp before the confirm, then the decline.
	if got.PaymentStatus != domain.PaymentFailed || got.StripePaymentIntentID != "pi_X" || got.ChargeAttemptSeq != 2 {
		t.Fatalf("row %s/%q/seq %d, want failed/pi_X/seq 2", got.PaymentStatus, got.StripePaymentIntentID, got.ChargeAttemptSeq)
	}
	if invoices.failedEventEnqueues != 1 {
		t.Errorf("payment.failed enqueued %d times, want 1 — the decline must announce itself with no webhook", invoices.failedEventEnqueues)
	}
	if email.sends != 1 {
		t.Errorf("decline email sent %d times, want 1", email.sends)
	}
}

// The webhook that follows the charge call's report is the same PaymentIntent:
// it must not notify again.
func TestChargeDecline_ThenWebhook_NotifiesOnce(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	snapshot := pendingSnapshot()
	invoices.invoices["inv_1"] = snapshot
	s, email := newDeclineStripe(declineClient("pi_X"), invoices)

	_, _ = s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", snapshot, testHold, "cus_stripe", "pm_test")
	// The charge moves the counter twice: the stamp before the confirm, then
	// the decline.
	if got := invoices.invoices["inv_1"].ChargeAttemptSeq; got != 2 {
		t.Fatalf("seq %d after the charge's decline, want 2", got)
	}
	if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"],
		PaymentFailure{PaymentIntentID: "pi_X", Message: "Your card was declined."}, SourceWebhook); err != nil {
		t.Fatalf("webhook SettleFailed: %v", err)
	}
	if invoices.failedEventEnqueues != 1 || email.sends != 1 {
		t.Errorf("events=%d emails=%d after charge response + webhook, want 1 and 1", invoices.failedEventEnqueues, email.sends)
	}
	if got := invoices.invoices["inv_1"].ChargeAttemptSeq; got != 2 {
		t.Errorf("seq %d after the webhook re-reported the recorded decline, want 2 (a re-report must not bump it)", got)
	}
}

// The webhook got there first: the charge call finds the invoice already
// holding its PaymentIntent and does not notify again.
func TestChargeDecline_WebhookFirst_NotifiesOnce(t *testing.T) {
	invoices, snapshot, decline := declinedMidCharge(t)
	client := declineClient("pi_X")
	client.duringConfirm = func() { decline("pi_X") }
	s, email := newDeclineStripe(client, invoices)

	_, _ = s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", snapshot, testHold, "cus_stripe", "pm_test")
	if invoices.failedEventEnqueues != 1 {
		t.Errorf("payment.failed enqueued %d times in total, want 1 (the webhook's)", invoices.failedEventEnqueues)
	}
	if email.sends != 0 {
		t.Errorf("charge call sent %d decline emails after the webhook already notified, want 0", email.sends)
	}
	// Two writes moved the counter: the stamp, then the webhook's decline. The
	// charge's own report of the same decline adds nothing.
	if got := invoices.invoices["inv_1"]; got.StripePaymentIntentID != "pi_X" || got.ChargeAttemptSeq != 2 {
		t.Errorf("row %q/seq %d, want pi_X/seq 2", got.StripePaymentIntentID, got.ChargeAttemptSeq)
	}
}

// A failure with no PaymentIntent (the create itself failed — a merchant
// configuration error, a missing card) has nothing to report: it is stamped
// and the customer is not emailed about the merchant's setup.
func TestChargeFailure_NoPaymentIntent_StampedNotAnnounced(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	snapshot := pendingSnapshot()
	invoices.invoices["inv_1"] = snapshot
	client := &mockStripeClient{shouldFail: true, failErr: &PaymentError{Message: "stripe not configured for this mode", Unknown: false}}
	s, email := newDeclineStripe(client, invoices)

	_, _ = s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", snapshot, testHold, "cus_stripe", "pm_test")
	if got := invoices.invoices["inv_1"]; got.PaymentStatus != domain.PaymentFailed || got.ChargeAttemptSeq != 1 {
		t.Fatalf("row %s/seq %d, want failed/seq 1", got.PaymentStatus, got.ChargeAttemptSeq)
	}
	if invoices.failedEventEnqueues != 0 || email.sends != 0 {
		t.Errorf("events=%d emails=%d for a failure with no PaymentIntent, want 0 and 0", invoices.failedEventEnqueues, email.sends)
	}
}

// A void is refused while a charge hold is live, not once it has ended, so it
// can land during a charge that stalled past its hold. The decline is
// recorded, but the customer is not asked to pay an invoice that is no longer
// owed.
func TestChargeDecline_InvoiceVoidedDuringCall_NoEmail(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	snapshot := pendingSnapshot()
	invoices.invoices["inv_1"] = snapshot
	client := declineClient("pi_X")
	client.duringConfirm = func() {
		row := invoices.invoices["inv_1"]
		row.Status = domain.InvoiceVoided
		invoices.invoices["inv_1"] = row
	}
	s, email := newDeclineStripe(client, invoices)

	_, _ = s.ChargeInvoice(postgres.WithLivemode(context.Background(), true), "t1", snapshot, testHold, "cus_stripe", "pm_test")
	if got := invoices.invoices["inv_1"]; got.PaymentStatus != domain.PaymentFailed || got.StripePaymentIntentID != "pi_X" {
		t.Fatalf("row %s/%q, want the decline recorded on pi_X", got.PaymentStatus, got.StripePaymentIntentID)
	}
	if email.sends != 0 {
		t.Errorf("decline email sent %d times for a voided invoice, want 0", email.sends)
	}
}

// Gap #1: a late decline webhook for an OLDER attempt must not move an
// invoice that already holds a newer one — no relink, no seq bump, no notice.
func TestSettleFailed_StaleOlderAttempt_LeavesInvoiceAlone(t *testing.T) {
	for _, status := range []domain.InvoicePaymentStatus{domain.PaymentFailed, domain.PaymentProcessing, domain.PaymentUnknown} {
		t.Run(string(status), func(t *testing.T) {
			invoices := newMockInvoiceUpdater()
			invoices.invoices["inv_1"] = domain.Invoice{
				ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Status: domain.InvoiceFinalized,
				PaymentStatus: status, StripePaymentIntentID: "pi_B", ChargeAttemptSeq: 2,
			}
			invoices.failNotedPI["inv_1"] = "pi_B"
			s, email := newDeclineStripe(&mockStripeClient{}, invoices)

			if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"],
				PaymentFailure{PaymentIntentID: "pi_A", Message: "late decline"}, SourceWebhook); err != nil {
				t.Fatalf("SettleFailed: %v", err)
			}
			got := invoices.invoices["inv_1"]
			if got.PaymentStatus != status || got.StripePaymentIntentID != "pi_B" || got.ChargeAttemptSeq != 2 {
				t.Errorf("row %s/%q/seq %d, want %s/pi_B/seq 2 untouched", got.PaymentStatus, got.StripePaymentIntentID, got.ChargeAttemptSeq, status)
			}
			if invoices.failedEventEnqueues != 0 || email.sends != 0 {
				t.Errorf("events=%d emails=%d for a stale attempt, want 0/0", invoices.failedEventEnqueues, email.sends)
			}
			if invoices.unrecordedFailures != 1 {
				t.Errorf("unrecorded reports %d, want 1", invoices.unrecordedFailures)
			}
		})
	}
}

// A decline on the hosted Checkout page is an attempt Hardcount never waits on:
// it lands on its attempt row only, whatever the invoice's state.
func TestSettleFailed_HostedAttempt_NeverMovesInvoice(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentPending,
	}
	s, email := newDeclineStripe(&mockStripeClient{}, invoices)

	if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"],
		PaymentFailure{PaymentIntentID: "pi_H", Message: "declined", Purpose: PurposeHostedInvoicePay}, SourceWebhook); err != nil {
		t.Fatalf("SettleFailed: %v", err)
	}
	got := invoices.invoices["inv_1"]
	if got.PaymentStatus != domain.PaymentPending || got.StripePaymentIntentID != "" || got.ChargeAttemptSeq != 0 {
		t.Errorf("hosted decline moved the invoice: %s/%q/seq %d", got.PaymentStatus, got.StripePaymentIntentID, got.ChargeAttemptSeq)
	}
	if invoices.failedEventEnqueues != 0 || email.sends != 0 {
		t.Errorf("events=%d emails=%d for a hosted decline, want 0/0", invoices.failedEventEnqueues, email.sends)
	}
}

// The charge call writes its attempt row before reporting the decline: the
// report's in-tx upsert inserts a missing row as 'external', and nothing
// corrects the trigger afterwards.
func TestChargeDecline_AttemptRowCarriesItsTrigger(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	snapshot := pendingSnapshot()
	invoices.invoices["inv_1"] = snapshot
	s, _ := newDeclineStripe(declineClient("pi_X"), invoices)

	_, _ = s.ChargeInvoiceNow(postgres.WithLivemode(context.Background(), true), "t1", snapshot, testHold, "cus_stripe", "pm_test")
	if got := invoices.attemptTrigger["pi_X"]; got != domain.ChargeTriggerChargeNow {
		t.Fatalf("attempt trigger %q, want %q — the attempt row was written after the report", got, domain.ChargeTriggerChargeNow)
	}
}

// The charge call's own report of its decline was lost (a DB blip, a crash
// after Stripe answered), so the invoice still holds the previous attempt.
// Its attempt row was written first, and it is Hardcount's newest: the webhook
// records it, which rotates the seq and sends the notice the charge call never
// sent.
func TestSettleFailed_LostChargeReport_WebhookRecordsTheNewestAttempt(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentFailed, StripePaymentIntentID: "pi_A", ChargeAttemptSeq: 2,
	}
	invoices.failNotedPI["inv_1"] = "pi_A"
	invoices.chargeAttempts = []domain.InvoiceChargeAttempt{
		{InvoiceID: "inv_1", StripePaymentIntentID: "pi_A", Trigger: domain.ChargeTriggerAutoCharge},
		{InvoiceID: "inv_1", StripePaymentIntentID: "pi_B", Trigger: domain.ChargeTriggerAutoCharge},
	}
	s, email := newDeclineStripe(&mockStripeClient{}, invoices)

	if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"],
		PaymentFailure{PaymentIntentID: "pi_B", Message: "declined"}, SourceWebhook); err != nil {
		t.Fatalf("SettleFailed: %v", err)
	}
	got := invoices.invoices["inv_1"]
	if got.StripePaymentIntentID != "pi_B" || got.ChargeAttemptSeq != 3 {
		t.Fatalf("row %q/seq %d, want pi_B/seq 3 — the newest attempt's decline must be recorded", got.StripePaymentIntentID, got.ChargeAttemptSeq)
	}
	if invoices.failedEventEnqueues != 1 || email.sends != 1 {
		t.Errorf("events=%d emails=%d, want 1 and 1", invoices.failedEventEnqueues, email.sends)
	}
}

// An invoice that holds a hosted Checkout attempt waits on it, so its
// failure must record.
func TestSettleFailed_HostedAttemptTheInvoiceHolds_Records(t *testing.T) {
	invoices := newMockInvoiceUpdater()
	invoices.invoices["inv_1"] = domain.Invoice{
		ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Status: domain.InvoiceFinalized,
		PaymentStatus: domain.PaymentProcessing, StripePaymentIntentID: "pi_H", ChargeAttemptSeq: 4,
	}
	s, _ := newDeclineStripe(&mockStripeClient{}, invoices)

	if err := s.SettleFailed(context.Background(), "t1", invoices.invoices["inv_1"],
		PaymentFailure{PaymentIntentID: "pi_H", Message: "authentication abandoned", Purpose: PurposeHostedInvoicePay}, SourceReconciler); err != nil {
		t.Fatalf("SettleFailed: %v", err)
	}
	if got := invoices.invoices["inv_1"]; got.PaymentStatus != domain.PaymentFailed {
		t.Fatalf("payment_status %q, want failed — the invoice was waiting on this attempt", got.PaymentStatus)
	}
}
