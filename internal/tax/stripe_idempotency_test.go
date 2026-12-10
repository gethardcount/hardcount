package tax

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/form"

	"github.com/gethardcount/hardcount/internal/domain"
)

// capturingBackend implements stripe.Backend and records the params + path of
// the single outbound Call so the test can assert the exact request SHAPE the
// SDK would put on the wire — without any network. It also sets a fake
// transaction id on the response so Reverse/Commit return cleanly.
type capturingBackend struct {
	method string
	path   string
	params stripe.ParamsContainer
}

func (b *capturingBackend) Call(method, path, _ string, params stripe.ParamsContainer, v stripe.LastResponseSetter) error {
	b.method, b.path, b.params = method, path, params
	if txn, ok := v.(*stripe.TaxTransaction); ok {
		txn.ID = "tax_txn_fake"
	}
	return nil
}

func (b *capturingBackend) CallStreaming(string, string, string, stripe.ParamsContainer, stripe.StreamingLastResponseSetter) error {
	return nil
}

func (b *capturingBackend) CallRaw(string, string, string, []byte, *stripe.Params, stripe.LastResponseSetter) error {
	return nil
}

func (b *capturingBackend) CallMultipart(string, string, string, string, *bytes.Buffer, *stripe.Params, stripe.LastResponseSetter) error {
	return nil
}

func (b *capturingBackend) SetMaxNetworkRetries(int64) {}

// staticClientResolver hands the same *stripe.Client to every ctx — enough for
// these unit tests, which only exercise param building, not per-tenant routing.
type staticClientResolver struct{ c *stripe.Client }

func (r staticClientResolver) ResolveCtx(context.Context) (*stripe.Client, error) { return r.c, nil }

// newCapturingProvider wires a StripeTaxProvider whose Stripe client routes
// every API call into the returned capturingBackend.
func newCapturingProvider() (*StripeTaxProvider, *capturingBackend) {
	be := &capturingBackend{}
	return providerOn(be), be
}

// providerOn wires a StripeTaxProvider whose Stripe client sends every call
// to be.
func providerOn(be stripe.Backend) *StripeTaxProvider {
	client := stripe.NewClient("sk_test_fake", stripe.WithBackends(&stripe.Backends{API: be, Connect: be, Uploads: be, MeterEvents: be}))
	return NewStripeTaxProvider(staticClientResolver{c: client})
}

// TestReverse_RequestShape pins the money-correctness ACI property for the
// credit-note tax-reversal path: a retried reversal must NOT create a second
// (double) reversal. That guarantee rests entirely on two request fields, both
// derived from the reversal Reference:
//
//   - Reference            = ref            (Stripe enforces account-wide uniqueness)
//   - IdempotencyKey header = "hardcount_tax_rev_" + ref
//
// (TestReverse_FlatRequestIsUnchanged pins the partial body, its negative
// flat_amount included). If a refactor silently drops the idempotency key,
// changes its prefix or sends the wrong reference, this test fails — closing the G1-class
// regression window where double tax-reversal could ship with CI green.
func TestReverse_RequestShape(t *testing.T) {
	t.Run("full reversal", func(t *testing.T) {
		p, be := newCapturingProvider()
		res, err := p.Reverse(context.Background(), ReversalRequest{
			OriginalTransactionID: "tax_txn_orig",
			Reference:             "cn_abc123",
			Mode:                  ReversalModeFull,
		})
		if err != nil {
			t.Fatalf("Reverse: unexpected error: %v", err)
		}
		if res == nil || res.TransactionID != "tax_txn_fake" {
			t.Fatalf("ReversalResult = %+v, want TransactionID=tax_txn_fake", res)
		}
		if be.path != "/v1/tax/transactions/create_reversal" {
			t.Errorf("path = %q, want /v1/tax/transactions/create_reversal", be.path)
		}
		params, ok := be.params.(*stripe.TaxTransactionCreateReversalParams)
		if !ok {
			t.Fatalf("captured params type = %T, want *stripe.TaxTransactionCreateReversalParams", be.params)
		}
		if got := stripe.StringValue(params.Reference); got != "cn_abc123" {
			t.Errorf("Reference = %q, want cn_abc123 (Stripe-side dedup key)", got)
		}
		if got := idemKey(params); got != "hardcount_tax_rev_cn_abc123" {
			t.Errorf("IdempotencyKey = %q, want hardcount_tax_rev_cn_abc123 (retry-dedup; prefix+ref must not drift)", got)
		}
		if got := stripe.StringValue(params.Mode); got != string(ReversalModeFull) {
			t.Errorf("Mode = %q, want full", got)
		}
		// Full reversals must NOT pin an amount — Stripe reverses the whole
		// original transaction. A stray FlatAmount would under/over-reverse tax.
		if params.FlatAmount != nil {
			t.Errorf("FlatAmount = %d, want nil for full reversal", *params.FlatAmount)
		}
	})

	t.Run("reference falls back to credit note id", func(t *testing.T) {
		p, be := newCapturingProvider()
		_, err := p.Reverse(context.Background(), ReversalRequest{
			OriginalTransactionID: "tax_txn_orig",
			CreditNoteID:          "cn_fallback",
			// Reference intentionally empty — must fall back to CreditNoteID
			// for BOTH the Reference field and the idempotency key, so the
			// legacy credit-note caller still dedups.
		})
		if err != nil {
			t.Fatalf("Reverse(fallback): unexpected error: %v", err)
		}
		params := be.params.(*stripe.TaxTransactionCreateReversalParams)
		if got := stripe.StringValue(params.Reference); got != "cn_fallback" {
			t.Errorf("Reference = %q, want cn_fallback (fallback to CreditNoteID)", got)
		}
		if got := idemKey(params); got != "hardcount_tax_rev_cn_fallback" {
			t.Errorf("IdempotencyKey = %q, want hardcount_tax_rev_cn_fallback (key must use the same ref)", got)
		}
	})
}

// TestCommit_RequestShape pins the money-correctness ACI property for the
// tax-commit path: a retried finalize/commit must NOT create a second (double)
// tax_transaction. That rests on:
//
//   - Reference            = invoiceID                (Stripe-side uniqueness)
//   - IdempotencyKey header = "hardcount_tax_commit_" + invoiceID
//
// On a within-window retry Stripe returns the cached original transaction id
// (lets the reconciler recover a commit whose local persist failed). If a
// refactor drops the key or sends the wrong reference, a duplicate
// tax_transaction could be created — double tax committed upstream with CI
// green. This test fails before that ships.
func TestCommit_RequestShape(t *testing.T) {
	p, be := newCapturingProvider()
	committed, err := p.Commit(context.Background(), "taxcalc_ref", "hc_inv_123")
	if err != nil {
		t.Fatalf("Commit: unexpected error: %v", err)
	}
	if committed.TransactionID != "tax_txn_fake" {
		t.Errorf("Commit returned id = %q, want tax_txn_fake", committed.TransactionID)
	}
	if be.path != "/v1/tax/transactions/create_from_calculation" {
		t.Errorf("path = %q, want /v1/tax/transactions/create_from_calculation", be.path)
	}
	params, ok := be.params.(*stripe.TaxTransactionCreateFromCalculationParams)
	if !ok {
		t.Fatalf("captured params type = %T, want *stripe.TaxTransactionCreateFromCalculationParams", be.params)
	}
	if got := stripe.StringValue(params.Calculation); got != "taxcalc_ref" {
		t.Errorf("Calculation = %q, want taxcalc_ref", got)
	}
	if got := stripe.StringValue(params.Reference); got != "hc_inv_123" {
		t.Errorf("Reference = %q, want hc_inv_123 (invoice-keyed Stripe dedup)", got)
	}
	if got := idemKey(params); got != "hardcount_tax_commit_hc_inv_123" {
		t.Errorf("IdempotencyKey = %q, want hardcount_tax_commit_hc_inv_123 (prefix+invoiceID must not drift)", got)
	}
}

// idemKey reads the request-level Idempotency-Key off any Stripe params struct
// (it lives on the embedded Params, sent as an HTTP header — form:"-").
func idemKey(p stripe.ParamsContainer) string {
	return stripe.StringValue(p.GetParams().IdempotencyKey)
}

var _ stripe.Backend = (*capturingBackend)(nil)

// scriptedBackend answers the commit with Stripe's refusal of a second
// transaction for one calculation, and a read of the transaction it names
// with that transaction.
type scriptedBackend struct {
	capturingBackend
	refusal   string // the commit's or reversal's error message
	reference string // the reference of the transaction a read returns
	reversal  string // with it, the read returns a reversal of this transaction
	readErr   error
	reads     []string
}

func (b *scriptedBackend) Call(method, path, _ string, _ stripe.ParamsContainer, v stripe.LastResponseSetter) error {
	if method == "POST" {
		return &stripe.Error{Type: stripe.ErrorTypeInvalidRequest, Param: "calculation", Msg: b.refusal, HTTPStatusCode: 400}
	}
	b.reads = append(b.reads, path)
	if b.readErr != nil {
		return b.readErr
	}
	if txn, ok := v.(*stripe.TaxTransaction); ok {
		txn.ID = "tax_first"
		txn.Reference = b.reference
		txn.Type = stripe.TaxTransactionTypeTransaction
		if b.reversal != "" {
			txn.Type = stripe.TaxTransactionTypeReversal
			txn.Reversal = &stripe.TaxTransactionReversal{OriginalTransaction: b.reversal}
		}
	}
	return nil
}

// A commit whose answer was lost is retried. Once Stripe has dropped the
// idempotency key (24 hours), the retry is refused: the transaction exists and
// Stripe never makes a second one for a calculation. The refusal names it
// (message verified in Stripe test mode, 2026-11-10). Commit reads it and
// returns its id when it is this invoice's. Before, the invoice failed in the
// commit sweep until its calculation expired and never got its transaction
// id, so a later void or credit note could not reverse the tax.
func TestCommit_AdoptsTheTransactionAnEarlierCommitMade(t *testing.T) {
	const refusal = "You already created tax transaction tax_first from tax calculation taxcalc_ref."
	for _, tc := range []struct {
		name      string
		refusal   string
		reference string
		readErr   error
		wantID    string
		wantReads int
	}{
		{"the named transaction is this invoice's: adopted", refusal, "hc_inv_123", nil, "tax_first", 1},
		{"it belongs to another reference: not adopted", refusal, "hc_inv_other", nil, "", 1},
		{"the read fails: not adopted", refusal, "hc_inv_123", &stripe.Error{Type: stripe.ErrorTypeAPI, HTTPStatusCode: 500}, "", 1},
		{"another invalid request: no read", "No such tax calculation: taxcalc_ref", "hc_inv_123", nil, "", 0},
		{"the refusal names another calculation: no read", "You already created tax transaction tax_first from tax calculation taxcalc_other.", "hc_inv_123", nil, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := &scriptedBackend{refusal: tc.refusal, reference: tc.reference, readErr: tc.readErr}
			committed, err := providerOn(be).Commit(context.Background(), "taxcalc_ref", "hc_inv_123")
			if id := committed.TransactionID; id != tc.wantID || (tc.wantID == "") != (err != nil) {
				t.Fatalf("Commit = (%q, %v), want id %q", id, err, tc.wantID)
			}
			if len(be.reads) != tc.wantReads {
				t.Fatalf("reads = %v, want %d", be.reads, tc.wantReads)
			}
			if tc.wantReads == 1 && be.reads[0] != "/v1/tax/transactions/tax_first" {
				t.Errorf("read path = %q, want the transaction the refusal names", be.reads[0])
			}
		})
	}
}

// A reversal whose reference is already taken is refused, and the refusal
// names the transaction that holds it (message seen in Stripe test mode,
// 2026-12-10). That is a reversal whose answer was lost and whose retry came
// after Stripe dropped the key, or one made by hand under the note's
// reference. Reverse reads it and adopts it only when it reverses the same
// transaction under the same reference. Before, the note failed on every try
// for good.
func TestReverse_AdoptsTheReversalThatHoldsItsReference(t *testing.T) {
	const refusal = "You have already created a tax transaction tax_first with the reference 'cn_1'. `reference` must be unique across all tax transactions."
	for _, tc := range []struct {
		name      string
		refusal   string
		reference string
		reversal  string
		wantID    string
		wantReads int
	}{
		{"a reversal of this transaction under this reference: adopted", refusal, "cn_1", "tax_txn_orig", "tax_first", 1},
		{"under another reference: not adopted", refusal, "cn_2", "tax_txn_orig", "", 1},
		{"a reversal of another transaction: not adopted", refusal, "cn_1", "tax_txn_other", "", 1},
		{"a sale, not a reversal: not adopted", refusal, "cn_1", "", "", 1},
		{"another refusal: no read", "The refund `amount_tax` ('363') is greater than the remaining unrefunded amount ('362') on line item 'tax_li_b'", "cn_1", "tax_txn_orig", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := &scriptedBackend{refusal: tc.refusal, reference: tc.reference, reversal: tc.reversal}
			res, err := providerOn(be).Reverse(context.Background(), ReversalRequest{
				OriginalTransactionID: "tax_txn_orig", Reference: "cn_1", CreditNoteID: "cn_1", Mode: ReversalModePartial, GrossAmountCents: 4499,
			})
			var got string
			if res != nil {
				got = res.TransactionID
			}
			if got != tc.wantID || (tc.wantID == "") != (err != nil) {
				t.Fatalf("Reverse = (%q, %v), want id %q", got, err, tc.wantID)
			}
			if len(be.reads) != tc.wantReads {
				t.Fatalf("reads = %v, want %d", be.reads, tc.wantReads)
			}
		})
	}
}

// reversalBody is the form body the SDK sends for a reversal. The
// idempotency key is a header, so it is not in it.
func reversalBody(t *testing.T, be *capturingBackend) string {
	t.Helper()
	params, ok := be.params.(*stripe.TaxTransactionCreateReversalParams)
	if !ok {
		t.Fatalf("captured params type = %T, want *stripe.TaxTransactionCreateReversalParams", be.params)
	}
	v := &form.Values{}
	form.AppendTo(v, params)
	return v.Encode()
}

// A note the mode rule sends flat, and a void's full reversal, send the
// request v0.13.0 sent, field for field (bodies read off its code).
func TestReverse_FlatRequestIsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		req  ReversalRequest
		want string
	}{
		{ReversalRequest{OriginalTransactionID: "tax_txn_orig", Reference: "cn_1", CreditNoteID: "cn_1", Mode: ReversalModePartial, GrossAmountCents: 4499},
			"flat_amount=-4499&mode=partial&original_transaction=tax_txn_orig&reference=cn_1"},
		{ReversalRequest{OriginalTransactionID: "tax_txn_orig", Reference: "cn_1", CreditNoteID: "cn_1", Mode: ReversalModeFull},
			"mode=full&original_transaction=tax_txn_orig&reference=cn_1"},
	} {
		p, be := newCapturingProvider()
		if _, err := p.Reverse(context.Background(), tc.req); err != nil {
			t.Fatalf("Reverse(%s): %v", tc.req.Mode, err)
		}
		if got := reversalBody(t, be); got != tc.want {
			t.Errorf("%s body = %s, want %s", tc.req.Mode, got, tc.want)
		}
	}
}

// A note with a split is reversed line by line: each line names the
// original line and gives back its amount and tax, negative.
func TestReverse_LinesRequest(t *testing.T) {
	req := ReversalRequest{
		OriginalTransactionID: "tax_txn_orig", Reference: "cn_1", Mode: ReversalModePartial,
		Lines: []ReversalLine{
			{OriginalLineID: "tax_li_a", Reference: "line_0", AmountCents: 1000, TaxCents: 89},
			{OriginalLineID: "tax_li_c", Reference: "line_2", AmountCents: 250, TaxCents: 0},
		},
	}
	p, be := newCapturingProvider()
	if _, err := p.Reverse(context.Background(), req); err != nil {
		t.Fatalf("Reverse: %v", err)
	}
	want := "line_items[0][amount]=-1000&line_items[0][amount_tax]=-89&line_items[0][original_line_item]=tax_li_a&line_items[0][reference]=line_0" +
		"&line_items[1][amount]=-250&line_items[1][amount_tax]=0&line_items[1][original_line_item]=tax_li_c&line_items[1][reference]=line_2" +
		"&mode=partial&original_transaction=tax_txn_orig&reference=cn_1"
	if got := reversalBody(t, be); got != want {
		t.Errorf("body = %s\nwant %s", got, want)
	}
	if got := idemKey(be.params); got != "hardcount_tax_rev_cn_1" {
		t.Errorf("IdempotencyKey = %q, want hardcount_tax_rev_cn_1", got)
	}

	req.Mode = ReversalModeFull
	if _, err := p.Reverse(context.Background(), req); err == nil {
		t.Error("Reverse(full, lines) = nil error, want a refusal: Stripe takes lines only on a partial reversal")
	}
}

// linesBackend answers the commit, then each read of the transaction's lines
// with the next page.
type linesBackend struct {
	capturingBackend
	pages   []string
	readErr error
	reads   []string
}

func (b *linesBackend) CallRaw(_, path, _ string, body []byte, _ *stripe.Params, v stripe.LastResponseSetter) error {
	b.reads = append(b.reads, path+"?"+string(body))
	if b.readErr != nil {
		return b.readErr
	}
	page := b.pages[0]
	b.pages = b.pages[1:]
	return json.Unmarshal([]byte(page), v)
}

// Commit returns the committed transaction's lines, every page of them, for
// a credit note's split. When they cannot be read the commit still succeeds,
// with no lines, and the invoice's notes are reversed as flat amounts.
func TestCommit_ReadsTheTransactionLines(t *testing.T) {
	be := &linesBackend{pages: []string{
		`{"data":[{"id":"tax_li_a","reference":"line_0","amount":1000,"amount_tax":89,"tax_behavior":"exclusive"}],"has_more":true}`,
		`{"data":[{"id":"tax_li_b","reference":"line_1","amount":1200,"amount_tax":100,"tax_behavior":"inclusive"}],"has_more":false}`,
	}}
	committed, err := providerOn(be).Commit(context.Background(), "taxcalc_ref", "hc_inv_123")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	want := []domain.TaxTransactionLine{
		{ID: "tax_li_a", Ref: "line_0", AmountCents: 1000, TaxCents: 89},
		{ID: "tax_li_b", Ref: "line_1", AmountCents: 1200, TaxCents: 100, Inclusive: true},
	}
	if committed.TransactionID != "tax_txn_fake" || !reflect.DeepEqual(committed.Lines, want) {
		t.Errorf("Commit = %+v, want tax_txn_fake with %+v", committed, want)
	}
	if len(be.reads) != 2 || !strings.HasPrefix(be.reads[0], "/v1/tax/transactions/tax_txn_fake/line_items?") || !strings.Contains(be.reads[1], "starting_after=tax_li_a") {
		t.Errorf("reads = %q, want two pages of tax_txn_fake's lines", be.reads)
	}

	be = &linesBackend{readErr: errors.New("connection reset")}
	committed, err = providerOn(be).Commit(context.Background(), "taxcalc_ref", "hc_inv_123")
	if err != nil || committed.TransactionID != "tax_txn_fake" || committed.Lines != nil {
		t.Errorf("Commit with a failed read = (%+v, %v), want tax_txn_fake with no lines", committed, err)
	}
}
