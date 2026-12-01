package webhook_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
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
// The events are the account's in the caller's mode, newest first, and counted.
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

	// Another account's, and the account's own in live mode.
	for tenant, mode := range map[string]bool{testutil.CreateTestTenant(t, db, "Another"): false, tenantID: true} {
		other := postgres.WithLivemode(ctx, mode)
		ep, err := store.CreateEndpoint(other, tenant, domain.WebhookEndpoint{URL: "https://example.test/other", Events: []string{"*"}, Active: true, Secret: "whsec_test"})
		if err != nil {
			t.Fatal(err)
		}
		evt, err := store.CreateEvent(other, tenant, domain.WebhookEvent{EventType: "invoice.finalized", Payload: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateDelivery(other, tenant, domain.WebhookDelivery{WebhookEndpointID: ep.ID, WebhookEventID: evt.ID, Status: domain.DeliveryPending}); err != nil {
			t.Fatal(err)
		}
	}

	list := func(store webhook.Store, query string) (int, []string, int) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/events"+query, nil).WithContext(auth.WithTenantID(ctx, tenantID))
		webhook.NewHandler(webhook.NewService(store, nil, "local")).Routes().ServeHTTP(rec, req)
		var page struct {
			Data []struct {
				ID             string `json:"id"`
				CustomerID     string `json:"customer_id"`
				DeliveryStatus string `json:"delivery_status"`
			} `json:"data"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("%v: %s", err, rec.Body)
		}
		var rows []string
		for _, e := range page.Data {
			rows = append(rows, e.ID+" "+e.DeliveryStatus+" "+e.CustomerID)
		}
		return rec.Code, rows, page.Total
	}
	want := []string{
		noCustomer.ID + " no_endpoints ",
		noDeliveries + " no_endpoints hc_cus_no-endpoint-matched",
		pendingBeatsFailed + " pending hc_cus_pending-beside-failed",
		partialFail + " failed hc_cus_failed-beside-success",
		inFlight + " pending hc_cus_one-still-pending",
		allOK + " delivered hc_cus_all-succeeded",
	}
	if code, got, total := list(store, ""); code != http.StatusOK || !slices.Equal(got, want) || total != len(want) {
		t.Errorf("%d, %d events %q, want %q", code, total, got, want)
	}
	if code, got, total := list(store, "?limit=2&offset=3"); code != http.StatusOK || !slices.Equal(got, want[3:5]) || total != len(want) {
		t.Errorf("the page from 3: %d, %d events %q, want %q", code, total, got, want[3:5])
	}
	// A failed read of the statuses is an error, not an event nobody got.
	if code, got, _ := list(noStatuses{store}, ""); code != http.StatusInternalServerError || got != nil {
		t.Errorf("with no statuses read: %d %q, want 500", code, got)
	}
}

// noStatuses is the real store, but the statuses cannot be read.
type noStatuses struct{ *webhook.PostgresStore }

func (noStatuses) EventDeliveryStatuses(context.Context, string, []string) (map[string]string, error) {
	return nil, errors.New("read failed")
}
