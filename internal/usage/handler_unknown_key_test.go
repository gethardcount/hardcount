package usage

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// An unknown key on one event refuses the batch with the batch 422 the spec
// documents: code batch_rejected, and errors[] names that event's index
// beside every other failing event. Before, it was the plain error body
// with no errors[] and no index, so a pipeline could not tell which event
// to fix.
func TestUsageBatch_UnknownKeyNamesItsIndex(t *testing.T) {
	store := newMemStore()
	h := NewHandler(NewService(store), &stubCustomers{}, &stubMeters{})
	withKey := strings.Replace(quantityBody(`1`, "evt_u1"), `{`, `{"b9_typo":1,`, 1)
	body := "[" + strings.Join([]string{
		quantityBody(`1`, "evt_u0"),
		withKey,
		quantityBody(`true`, "evt_u2"),
	}, ",") + "]"
	rr := usageReq(t, h.batchIngest, body)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422; body %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		Errors   []string `json:"errors"`
		Ingested *int     `json:"ingested"`
		Total    int      `json:"total"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Error.Code != "batch_rejected" {
		t.Errorf("code = %q, want batch_rejected; body %s", resp.Error.Code, rr.Body.String())
	}
	if len(resp.Errors) != 2 || resp.Errors[0] != `event[1]: unknown field "b9_typo"` || !strings.HasPrefix(resp.Errors[1], "event[2]: quantity") {
		t.Errorf("errors = %q, want event[1] naming b9_typo and event[2] naming quantity", resp.Errors)
	}
	if resp.Ingested == nil || *resp.Ingested != 0 || resp.Total != 3 {
		t.Errorf("ingested %v total %d, want 0 and 3", resp.Ingested, resp.Total)
	}
	if len(store.events) != 0 {
		t.Errorf("%d events stored, want 0 (all-or-nothing)", len(store.events))
	}
}

// A batch body that is not one whole JSON value, such as a key sent twice or
// invalid UTF-8 in one event, is refused whole as any body is. One that is
// JSON but not an array keeps its own answer, and a null event is that
// event's failure.
func TestUsageBatch_MalformedBodies(t *testing.T) {
	h := NewHandler(NewService(newMemStore()), &stubCustomers{}, &stubMeters{})
	ok := quantityBody(`1`, "evt_d0")
	for _, c := range []struct{ body, code, param, msg string }{
		{"[" + ok + "," + strings.Replace(quantityBody(`1`, "evt_d1"), `{`, `{"quantity":2,`, 1) + "]", "invalid_request", "quantity", `duplicate key "quantity"`},
		{"[" + ok + "," + strings.Replace(quantityBody(`1`, "evt_d1"), `{`, "{\"bo\xffgus\":1,", 1) + "]", "invalid_request", "", "invalid JSON body"},
		{"[" + ok + "," + strings.Replace(quantityBody(`1`, "evt_d1"), `{`, `{"bogus":"\ud800",`, 1) + "]", "invalid_request", "", "invalid JSON body"},
		{`null`, "invalid_request", "", "expected JSON array of events"},
		{`[null]`, "batch_rejected", "", "event[0]: must be a JSON object, not null"},
	} {
		rr := usageReq(t, h.batchIngest, c.body)
		var resp struct {
			Error  struct{ Code, Param, Message string } `json:"error"`
			Errors []string                              `json:"errors"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		msg := resp.Error.Message
		if len(resp.Errors) > 0 {
			msg = resp.Errors[0]
		}
		if resp.Error.Code != c.code || resp.Error.Param != c.param || msg != c.msg {
			t.Errorf("%.60s: %d %s; want %s param %q %q", c.body, rr.Code, rr.Body.String(), c.code, c.param, c.msg)
		}
	}
}
