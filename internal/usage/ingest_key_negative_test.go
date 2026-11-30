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

// A negative quantity is a correction: it lowers what a customer is billed,
// so only a secret key or a dashboard session may send one (ADR-133: a
// usage-only key cannot move money). Any other caller, a usage-only key or a
// request with no caller, is refused: the single and batch doors answer 422
// naming quantity, and the LiteLLM door's write (IngestCall) refuses it the
// same way; LiteLLM's mapper never builds a negative.
func TestNegativeQuantity_OnlyASecretKeyOrASessionMaySendOne(t *testing.T) {
	for _, c := range []struct {
		name   string
		caller auth.Caller
		may    bool
	}{
		{"a usage-only key", auth.Caller{TenantID: "tnt_test", KeyID: "key_ingest", KeyType: auth.KeyTypeIngest}, false},
		{"no caller", auth.Caller{TenantID: "tnt_test"}, false},
		{"a secret key", auth.Caller{TenantID: "tnt_test", KeyID: "key_secret", KeyType: auth.KeyTypeSecret}, true},
		{"a dashboard session", auth.Caller{TenantID: "tnt_test", UserID: "usr_1"}, true},
	} {
		for _, door := range []string{"single", "batch"} {
			t.Run(c.name+"/"+door, func(t *testing.T) {
				store := newMemStore()
				h := NewHandler(NewService(store), &stubCustomers{}, &stubMeters{})
				fn, body := h.ingest, quantityBody(`-3`, "evt_neg_"+door)
				if door == "batch" {
					fn, body = h.batchIngest, "["+body+"]"
				}
				req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				rec := httptest.NewRecorder()
				fn(rec, req.WithContext(auth.WithCaller(testMode(), c.caller)))

				if c.may {
					if rec.Code != http.StatusCreated || len(store.events) != 1 {
						t.Errorf("%d %s with %d events stored, want 201 and 1", rec.Code, rec.Body.String(), len(store.events))
					}
					return
				}
				named := strings.Contains(rec.Body.String(), `"param":"quantity"`)
				if door == "batch" {
					named = strings.Contains(rec.Body.String(), `event[0]: quantity is negative`)
				}
				if rec.Code != http.StatusUnprocessableEntity || !named || len(store.events) != 0 {
					t.Errorf("%d %s with %d events stored, want 422 naming quantity and none", rec.Code, rec.Body.String(), len(store.events))
				}
			})
		}
		t.Run(c.name+"/litellm", func(t *testing.T) {
			svc := NewService(&heldMemStore{memStore: newMemStore()})
			_, err := svc.IngestCall(auth.WithCaller(testMode(), c.caller), "t1", CallInput{
				CustomerID: "cus_1", MeterID: "mtr_1", Events: []CallEvent{{Quantity: dec(-1), IdempotencyKey: "c:input"}},
			})
			var de *errs.DomainError
			refused := errors.Is(err, errs.ErrValidation) && errors.As(err, &de) && de.Field == "quantity"
			if c.may && err != nil || !c.may && !refused {
				t.Errorf("err %v; want nil for a caller that may send a correction, invalid on quantity otherwise", err)
			}
		})
	}
}
