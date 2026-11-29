package usage

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/errs"
)

// A usage-only (ingest) key cannot send a negative quantity: a correction
// lowers what a customer is billed, and a usage-only key cannot move money
// (ADR-133). The single and batch doors answer 422 naming quantity, and the
// LiteLLM door's write (IngestCall) refuses it the same way; LiteLLM's mapper
// never builds a negative. A secret key may still send one.
func TestNegativeQuantity_RefusedForAnIngestKeyOnly(t *testing.T) {
	ingest := auth.Caller{TenantID: "tnt_test", KeyID: "key_ingest", KeyType: auth.KeyTypeIngest}
	secret := auth.Caller{TenantID: "tnt_test", KeyID: "key_secret", KeyType: auth.KeyTypeSecret}
	send := func(fn func(http.ResponseWriter, *http.Request), caller auth.Caller, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		rec := httptest.NewRecorder()
		fn(rec, req.WithContext(auth.WithCaller(testMode(), caller)))
		return rec
	}

	for _, door := range []string{"single", "batch"} {
		t.Run(door, func(t *testing.T) {
			store := newMemStore()
			h := NewHandler(NewService(store), &stubCustomers{}, &stubMeters{})
			fn, body := h.ingest, quantityBody(`-3`, "evt_neg_"+door)
			if door == "batch" {
				fn, body = h.batchIngest, "["+body+"]"
			}

			rec := send(fn, ingest, body)
			named := strings.Contains(rec.Body.String(), `"param":"quantity"`)
			if door == "batch" {
				named = strings.Contains(rec.Body.String(), `event[0]: quantity is negative`)
			}
			if rec.Code != http.StatusUnprocessableEntity || !named {
				t.Errorf("ingest key: %d %s, want 422 naming quantity", rec.Code, rec.Body.String())
			}
			if len(store.events) != 0 {
				t.Fatalf("ingest key: %d events stored, want 0", len(store.events))
			}

			if rec := send(fn, secret, body); rec.Code != http.StatusCreated {
				t.Errorf("secret key: %d %s, want 201", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("litellm", func(t *testing.T) {
		svc := NewService(&heldMemStore{memStore: newMemStore()})
		call := CallInput{CustomerID: "cus_1", MeterID: "mtr_1", Events: []CallEvent{{Quantity: dec(-1), IdempotencyKey: "c:input"}}}
		_, err := svc.IngestCall(auth.WithCaller(testMode(), ingest), "t1", call)
		var de *errs.DomainError
		if !errors.Is(err, errs.ErrValidation) || !errors.As(err, &de) || de.Field != "quantity" {
			t.Errorf("ingest key: err %v, want invalid on the field quantity", err)
		}
		if _, err := svc.IngestCall(auth.WithCaller(testMode(), secret), "t1", call); err != nil {
			t.Errorf("secret key: err %v, want nil", err)
		}
	})
}
