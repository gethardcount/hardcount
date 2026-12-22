package payment

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

type fakeRefundUpdaterCall struct {
	refundID string
	status   domain.RefundStatus
}

type fakeRefundUpdater struct {
	calls []fakeRefundUpdaterCall
	err   error
}

func (f *fakeRefundUpdater) ApplyRefundWebhook(_ context.Context, _, refundID string, status domain.RefundStatus, _ string) error {
	f.calls = append(f.calls, fakeRefundUpdaterCall{refundID: refundID, status: status})
	return f.err
}

// TestHandleWebhook_RefundUpdated_AppliesStatus: a webhook for a refund
// Hardcount made re-parses the Refund object and applies the mapped status
// to the matching credit note.
func TestHandleWebhook_RefundUpdated_AppliesStatus(t *testing.T) {
	updater := &fakeRefundUpdater{}
	stripe := refundAdapter(updater, &fakeExternalRefunds{})

	raw := `{"data":{"object":{"id":"re_123","status":"failed","created":1000,"payment_intent":{"id":"pi_x"},"metadata":{"hardcount_cn_id":"hc_cn_1"}}}}`
	err := stripe.HandleWebhook(context.Background(), "t1", domain.StripeWebhookEvent{
		StripeEventID: "evt_re_1",
		EventType:     "refund.failed",
		Payload:       map[string]any{"raw": raw},
	})
	if err != nil {
		t.Fatalf("HandleWebhook: %v", err)
	}
	if len(updater.calls) != 1 {
		t.Fatalf("ApplyRefundWebhook calls: got %d, want 1", len(updater.calls))
	}
	if updater.calls[0].refundID != "re_123" || updater.calls[0].status != domain.RefundFailed {
		t.Errorf("got %+v, want {re_123 failed}", updater.calls[0])
	}
}

// TestHandleWebhook_RefundUpdated_ForeignRefundAcked: a refund on a charge
// with no PaymentIntent that no credit note holds (ErrNotFound) is
// acknowledged at once, young or not, after the lookup by refund id.
func TestHandleWebhook_RefundUpdated_ForeignRefundAcked(t *testing.T) {
	updater := &fakeRefundUpdater{err: errs.ErrNotFound}
	stripe := refundAdapter(updater, &fakeExternalRefunds{})

	raw := fmt.Sprintf(`{"data":{"object":{"id":"re_foreign","status":"succeeded","created":%d}}}`, time.Now().Unix())
	err := stripe.HandleWebhook(context.Background(), "t1", domain.StripeWebhookEvent{
		StripeEventID: "evt_re_2",
		EventType:     "refund.updated",
		Payload:       map[string]any{"raw": raw},
	})
	if err != nil {
		t.Errorf("foreign refund should be ack'd (nil error), got %v", err)
	}
	if len(updater.calls) != 1 || updater.calls[0].refundID != "re_foreign" {
		t.Errorf("status writer calls %+v, want one for re_foreign", updater.calls)
	}
}
