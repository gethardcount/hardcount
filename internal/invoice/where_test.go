package invoice

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// buildInvWhere is the SQL gate for every operator-facing invoice list
// filter. These are pure unit tests (no DB) on the generated WHERE
// string + positional args — same style as order_by_test.go.

func TestBuildInvWhere_Search(t *testing.T) {
	where, args := buildInvWhere(ListFilter{Search: "INV-2026", SearchCustomerIDs: []string{"cus_a", "cus_b"}})
	// The number on the pattern, or one of the customers matched by name or
	// email. The customers' encrypted columns are not in the SQL: an ILIKE
	// there compared ciphertext.
	for _, frag := range []string{"invoice_number ILIKE $1", "customer_id = ANY($2)"} {
		if !strings.Contains(where, frag) {
			t.Fatalf("search clause missing %q in %q", frag, where)
		}
	}
	for _, gone := range []string{"display_name", "email"} {
		if strings.Contains(where, gone) {
			t.Fatalf("search clause still reads customers.%s: %q", gone, where)
		}
	}
	if len(args) != 2 || args[0] != "%INV-2026%" {
		t.Fatalf("want [pattern ids], got %v", args)
	}
	if ids, ok := args[1].([]string); !ok || len(ids) != 2 || ids[0] != "cus_a" || ids[1] != "cus_b" {
		t.Fatalf("want the matched customer ids as the second arg, got %v", args[1])
	}
	// No customer matched: an empty array, so only the number can match.
	_, args = buildInvWhere(ListFilter{Search: "INV-2026"})
	if ids, ok := args[1].([]string); !ok || ids == nil || len(ids) != 0 {
		t.Fatalf("want an empty, non-nil id array with no matched customer, got %#v", args[1])
	}
}

func TestBuildInvWhere_SearchEscapesLikeMeta(t *testing.T) {
	// "100%" must match literally, not as a wildcard that matches
	// every invoice.
	_, args := buildInvWhere(ListFilter{Search: `100%_\`})
	want := `%100\%\_\\%`
	if len(args) != 2 || args[0] != want {
		t.Fatalf("want escaped pattern %q, got %v", want, args)
	}
}

func TestBuildInvWhere_CreatedRange(t *testing.T) {
	from := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 5, 31, 23, 59, 59, 0, time.UTC)
	where, args := buildInvWhere(ListFilter{CreatedFrom: from, CreatedTo: to})
	if !strings.Contains(where, "created_at >= $1") || !strings.Contains(where, "created_at <= $2") {
		t.Fatalf("want inclusive created_at range clauses, got %q", where)
	}
	if len(args) != 2 || args[0] != from || args[1] != to {
		t.Fatalf("want [from to] args, got %v", args)
	}
}

func TestBuildInvWhere_Overdue(t *testing.T) {
	where, args := buildInvWhere(ListFilter{Overdue: true})
	for _, frag := range []string{"status = $1", "due_at IS NOT NULL", "due_at < now()", "payment_status <> ALL($2::text[])"} {
		if !strings.Contains(where, frag) {
			t.Fatalf("overdue clause missing %q in %q", frag, where)
		}
	}
	// 'unknown' is excluded with 'processing': the clause means "not
	// mid-payment", and IsInFlight means processing or unknown. An invoice
	// whose charge is unresolved is not past-due and chaseable: its money may
	// already have left the customer's account.
	statuses, _ := args[len(args)-1].([]string)
	if len(args) != 2 || args[0] != "finalized" ||
		!slices.Equal(statuses, []string{"succeeded", "processing", "unknown"}) {
		t.Fatalf("want [finalized [succeeded processing unknown]] args, got %v", args)
	}
}

// Composition: every filter set at once must produce sequentially
// numbered placeholders matching the args slice ordering — an
// off-by-one here silently binds a filter to the wrong column value.
func TestBuildInvWhere_ComposedPlaceholderNumbering(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	where, args := buildInvWhere(ListFilter{
		CustomerID:    "cus_1",
		Status:        "finalized",
		PaymentStatus: "failed",
		Search:        "INV",
		CreatedFrom:   from,
		Overdue:       true,
		IDs:           []string{"inv_a", "inv_b"},
	})
	// 1 customer + 1 status + 1 payment_status + 2 search (pattern and
	// matched customers) + 1 from + 2 overdue (status and the payment
	// statuses) + 1 ids array = 9 args.
	if len(args) != 9 {
		t.Fatalf("want 9 args, got %d: %v", len(args), args)
	}
	// The highest placeholder must equal the arg count.
	if !strings.Contains(where, "id = ANY($9::text[])") || strings.Contains(where, "$10") {
		t.Fatalf("placeholder numbering does not end at the ids array, $9: %q", where)
	}
	if !strings.Contains(where, "customer_id = $1") {
		t.Fatalf("first clause should bind customer_id to $1: %q", where)
	}
}
