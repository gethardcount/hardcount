package webhook_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// GET /v1/webhook-endpoints/events answers where each event's deliveries
// stand: any pending is pending, else any failed is failed, else delivered,
// and no_endpoints for an event no endpoint got. It names the event's customer.
func TestListEvents_DeliveryStatusAndCustomer(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 15*time.Second)
	defer cancel()

	tenantID := testutil.CreateTestTenant(t, db, "Webhook Status Rollup")
	store := webhook.NewPostgresStore(db)

	ep, err := store.CreateEndpoint(ctx, tenantID, domain.WebhookEndpoint{
		URL: "https://example.test/hook", Events: []string{"*"}, Active: true, Secret: "whsec_test",
	})
	if err != nil {
		t.Fatalf("create endpoint: %v", err)
	}

	mkEvent := func(name string) string {
		t.Helper()
		evt, err := store.CreateEvent(ctx, tenantID, domain.WebhookEvent{
			EventType: "invoice.finalized", Payload: map[string]any{"invoice": map[string]any{"customer_id": "hc_cus_" + name}},
		})
		if err != nil {
			t.Fatalf("create event %s: %v", name, err)
		}
		return evt.ID
	}
	mkDelivery := func(eventID string, status domain.DeliveryStatus) {
		t.Helper()
		if _, err := store.CreateDelivery(ctx, tenantID, domain.WebhookDelivery{
			WebhookEndpointID: ep.ID, WebhookEventID: eventID, Status: status,
		}); err != nil {
			t.Fatalf("create delivery: %v", err)
		}
	}

	allOK := mkEvent("all-succeeded")
	mkDelivery(allOK, domain.DeliverySucceeded)
	mkDelivery(allOK, domain.DeliverySucceeded)

	inFlight := mkEvent("one-still-pending")
	mkDelivery(inFlight, domain.DeliverySucceeded)
	mkDelivery(inFlight, domain.DeliveryPending)

	partialFail := mkEvent("failed-beside-success")
	mkDelivery(partialFail, domain.DeliverySucceeded)
	mkDelivery(partialFail, domain.DeliveryFailed)

	// Pending outranks failed: work is still in flight, so the event is not
	// yet a terminal failure.
	pendingBeatsFailed := mkEvent("pending-beside-failed")
	mkDelivery(pendingBeatsFailed, domain.DeliveryFailed)
	mkDelivery(pendingBeatsFailed, domain.DeliveryPending)

	noDeliveries := mkEvent("no-endpoint-matched")
	noCustomer, err := store.CreateEvent(ctx, tenantID, domain.WebhookEvent{EventType: "invoice.finalized", Payload: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(auth.WithTenantID(ctx, tenantID))
	webhook.NewHandler(webhook.NewService(store, nil, "local")).Routes().ServeHTTP(rec, req)
	var page struct {
		Data []struct {
			ID             string `json:"id"`
			CustomerID     string `json:"customer_id"`
			DeliveryStatus string `json:"delivery_status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	got := map[string]string{}
	for _, e := range page.Data {
		got[e.ID] = e.DeliveryStatus + " " + e.CustomerID
	}
	want := map[string]string{
		allOK:              "delivered hc_cus_all-succeeded",
		inFlight:           "pending hc_cus_one-still-pending",
		partialFail:        "failed hc_cus_failed-beside-success",
		pendingBeatsFailed: "pending hc_cus_pending-beside-failed",
		noDeliveries:       "no_endpoints hc_cus_no-endpoint-matched",
		noCustomer.ID:      "no_endpoints ",
	}
	if !maps.Equal(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
}
