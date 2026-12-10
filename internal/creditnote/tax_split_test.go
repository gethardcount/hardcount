package creditnote

import (
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/tax"
)

// excl and incl are invoice tax lines as Stripe records them: an exclusive
// line's amount is its net, an inclusive line's its gross.
func excl(id string, net, tax int64) domain.TaxTransactionLine {
	return domain.TaxTransactionLine{ID: id, Ref: "ref_" + id, AmountCents: net, TaxCents: tax}
}

func incl(id string, gross, tax int64) domain.TaxTransactionLine {
	return domain.TaxTransactionLine{ID: id, Ref: "ref_" + id, AmountCents: gross, TaxCents: tax, Inclusive: true}
}

// lineInvoice is a Stripe Tax invoice with these lines committed and stored,
// its total and tax their sums.
func lineInvoice(lines ...domain.TaxTransactionLine) (domain.Invoice, domain.InvoiceTaxRecord) {
	inv := domain.Invoice{ID: "inv_1"}
	for _, l := range lines {
		inv.TotalAmountCents += l.GrossCents()
		inv.TaxAmountCents += l.TaxCents
	}
	return inv, domain.InvoiceTaxRecord{Provider: "stripe_tax", CalculationID: "taxcalc_1", TransactionID: "tax_1", Lines: lines}
}

// issueOn splits a note of total on inv and returns it as issued, added to
// existing.
func issueOn(t *testing.T, inv domain.Invoice, rec domain.InvoiceTaxRecord, existing []domain.CreditNote, total int64) ([]domain.CreditNote, noteTax) {
	t.Helper()
	got, err := splitNote(inv, rec, total, existing)
	if err != nil {
		t.Fatalf("splitNote(%d): %v", total, err)
	}
	cn := domain.CreditNote{Status: domain.CreditNoteIssued, TotalCents: total, SubtotalCents: got.net, TaxAmountCents: got.tax, TaxLines: got.lines}
	return append(existing, cn), got
}

// One case worked by hand for each way a note's tax compares with the flat
// split before line mode (floor of the invoice's tax ratio; the rest takes
// what is left). Each new figure is the one Stripe records.
func TestSplitNote_ComparedWithTheFlatSplit(t *testing.T) {
	t.Run("first note on a one-line invoice: the same as before", func(t *testing.T) {
		// Tax-inclusive: 54.13 with 4.13 tax. 10.00 × 413/5413 = 76.30, so 76,
		// as floor(413 × 1000 / 5413) = 76 before. Stripe's amount is the gross.
		inv, rec := lineInvoice(incl("a", 5413, 413))
		_, got := issueOn(t, inv, rec, nil, 1000)
		want := []domain.CreditNoteTaxLine{{LineID: "a", LineRef: "ref_a", AmountCents: 1000, TaxCents: 76}}
		if got.tax != 76 || !reflect.DeepEqual(got.lines, want) {
			t.Errorf("got %+v, want tax 76 on %+v", got, want)
		}
	})

	t.Run("later partial note on a one-line invoice: the cents the flat split put off to the last note", func(t *testing.T) {
		// 10.00 with 0.99 tax. The first 0.10: 0.10 × 99/1000 = 0.99, so 0.
		// The second: 9.90 is left with 0.99 tax, 0.10 × 99/990 = 1 exactly,
		// so 1. The flat split gave floor(99 × 10 / 1000) = 0 again.
		inv, rec := lineInvoice(excl("a", 901, 99))
		notes, first := issueOn(t, inv, rec, nil, 10)
		_, second := issueOn(t, inv, rec, notes, 10)
		if first.tax != 0 || second.tax != 1 || second.lines[0].AmountCents != 9 {
			t.Errorf("taxes %d then %d (second %+v), want 0 then 1 on a net of 9", first.tax, second.tax, second.lines)
		}
	})

	t.Run("many lines: a cent under the flat split", func(t *testing.T) {
		// Lines of 10.80 (0.80 tax) and 5.45 (0.45 tax). 0.13 shares as 8.64
		// and 4.36, so 9 and 4 by largest remainder. Tax 9 × 80/1080 = 0.667
		// and 4 × 45/545 = 0.330: the sum 0.997 floors to 0. The flat split gave
		// floor(125 × 13 / 1625) = 1.
		inv, rec := lineInvoice(excl("a", 1000, 80), excl("b", 500, 45))
		_, got := issueOn(t, inv, rec, nil, 13)
		want := []domain.CreditNoteTaxLine{{LineID: "a", LineRef: "ref_a", AmountCents: 9}, {LineID: "b", LineRef: "ref_b", AmountCents: 4}}
		if got.tax != 0 || !reflect.DeepEqual(got.lines, want) {
			t.Errorf("got %+v, want no tax on %+v", got, want)
		}
	})

	t.Run("many lines: a cent over the flat split", func(t *testing.T) {
		// Lines of 11.00 (1.00 tax), 3.30 (0.30 tax) and 5.00 (no tax). 0.29
		// shares as 16.53, 4.96 and 7.51, so 17, 5 and 7. Tax 17/11 = 1.545 and
		// 5/11 = 0.455 sum to 2 exactly: 1 and 0 by floor, and the extra cent
		// to the larger remainder, the first line. The flat split gave
		// floor(130 × 29 / 1930) = 1.
		inv, rec := lineInvoice(excl("a", 1000, 100), excl("b", 300, 30), excl("c", 500, 0))
		_, got := issueOn(t, inv, rec, nil, 29)
		want := []domain.CreditNoteTaxLine{
			{LineID: "a", LineRef: "ref_a", AmountCents: 15, TaxCents: 2},
			{LineID: "b", LineRef: "ref_b", AmountCents: 5},
			{LineID: "c", LineRef: "ref_c", AmountCents: 7},
		}
		if got.tax != 2 || !reflect.DeepEqual(got.lines, want) {
			t.Errorf("got %+v, want tax 2 on %+v", got, want)
		}
	})

	t.Run("the note that returns the rest: what is left on each line", func(t *testing.T) {
		// After the 0.13 above (9 and 4, no tax), 16.12 is left: 10.71 with
		// 0.80 tax and 5.41 with 0.45. The tax is 1.25, all the invoice's, as
		// 125 − 0 was before.
		inv, rec := lineInvoice(excl("a", 1000, 80), excl("b", 500, 45))
		notes, _ := issueOn(t, inv, rec, nil, 13)
		_, got := issueOn(t, inv, rec, notes, 1612)
		want := []domain.CreditNoteTaxLine{{LineID: "a", LineRef: "ref_a", AmountCents: 991, TaxCents: 80}, {LineID: "b", LineRef: "ref_b", AmountCents: 496, TaxCents: 45}}
		if got.tax != 125 || !reflect.DeepEqual(got.lines, want) {
			t.Errorf("got %+v, want tax 125 on %+v", got, want)
		}
	})
}

// A note goes line by line only when the invoice's Stripe Tax lines are
// stored and add up to it, and every earlier note that reverses tax has a
// split. Otherwise it is split as before, and its reversal is the flat
// request every note sent before line mode, field for field.
func TestSplitNote_WhichNotesGoLineByLine(t *testing.T) {
	inv, rec := lineInvoice(excl("a", 1000, 80), excl("b", 500, 45))
	withSplit := domain.CreditNote{Status: domain.CreditNoteIssued, TotalCents: 13, SubtotalCents: 13,
		TaxLines: []domain.CreditNoteTaxLine{{LineID: "a", LineRef: "ref_a", AmountCents: 9}, {LineID: "b", LineRef: "ref_b", AmountCents: 4}}}
	flatNote := domain.CreditNote{Status: domain.CreditNoteIssued, TotalCents: 13, SubtotalCents: 12, TaxAmountCents: 1}
	byBank := domain.CreditNote{Status: domain.CreditNoteIssued, TotalCents: 100, SubtotalCents: 100, ReturnedByBank: true}
	without := func(change func(*domain.InvoiceTaxRecord)) domain.InvoiceTaxRecord {
		r := rec
		change(&r)
		return r
	}
	for _, tc := range []struct {
		name      string
		rec       domain.InvoiceTaxRecord
		existing  []domain.CreditNote
		wantLines bool
	}{
		{"lines stored, no earlier note", rec, nil, true},
		{"every earlier note has a split", rec, []domain.CreditNote{withSplit}, true},
		{"a lost dispute's note reverses no tax, so it needs none", rec, []domain.CreditNote{byBank}, true},
		{"committed before the upgrade: no lines stored", without(func(r *domain.InvoiceTaxRecord) { r.Lines = nil }), nil, false},
		{"the commit is still pending", without(func(r *domain.InvoiceTaxRecord) { r.TransactionID, r.Lines = "", nil }), nil, false},
		{"the lines do not add up to the invoice", without(func(r *domain.InvoiceTaxRecord) { r.Lines = r.Lines[:1] }), nil, false},
		{"not reported to Stripe Tax", without(func(r *domain.InvoiceTaxRecord) { r.Provider = "manual" }), nil, false},
		{"an earlier note without a split", rec, []domain.CreditNote{flatNote}, false},
		{"an earlier split names a line the invoice lacks", rec, []domain.CreditNote{{Status: domain.CreditNoteIssued, TotalCents: 13,
			TaxLines: []domain.CreditNoteTaxLine{{LineID: "z", AmountCents: 13}}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := splitNote(inv, tc.rec, 400, tc.existing)
			if err != nil {
				t.Fatalf("splitNote: %v", err)
			}
			if (got.lines != nil) != tc.wantLines {
				t.Fatalf("lines = %+v, want line by line: %v", got.lines, tc.wantLines)
			}
			if tc.wantLines {
				return
			}
			rest, _ := returnsTheRest(inv, 400, tc.existing)
			net, flatTax, _ := splitNoteTax(inv, 400, tc.existing, rest)
			if got.net != net || got.tax != flatTax {
				t.Errorf("got %+v, want the flat split %d + %d", got, net, flatTax)
			}
			cn := domain.CreditNote{ID: "cn_1", InvoiceID: inv.ID, TotalCents: 400, TaxLines: got.lines}
			flatRequest := tax.ReversalRequest{OriginalTransactionID: "tax_1", CreditNoteID: "cn_1", InvoiceID: inv.ID, Mode: tax.ReversalModePartial, GrossAmountCents: 400}
			if req := reversalFor(cn, "tax_1"); !reflect.DeepEqual(req, flatRequest) {
				t.Errorf("reversal = %+v, want the flat request %+v", req, flatRequest)
			}
		})
	}
	// 1612 is the rest of the invoice's 1625 after a note of 13, but that
	// note's split adds up to 12, so 1613 is left on the lines.
	t.Run("the rest, when an earlier split does not add up to its note", func(t *testing.T) {
		earlier := []domain.CreditNote{{Status: domain.CreditNoteIssued, TotalCents: 13,
			TaxLines: []domain.CreditNoteTaxLine{{LineID: "a", AmountCents: 8}, {LineID: "b", AmountCents: 4}}}}
		if got, err := splitNote(inv, rec, 1612, earlier); err != nil || got.lines != nil {
			t.Fatalf("splitNote = %+v, %v; want a flat note", got, err)
		}
	})
}

// Over random invoices (1 to 20 lines, exclusive and inclusive, lines with no
// tax, a cent to int64 scale) and runs of notes, every note in line mode sums
// exactly, stays within what is left on each line, keeps each line's tax
// within a cent of proportional and sends no empty line; its reversal sends
// its split. A run that ends with the rest closes every line and gives back
// all the invoice's tax. After a lost dispute's note, no note takes the rest.
func TestSplitNote_Property(t *testing.T) {
	rng := rand.New(rand.NewPCG(143, 2026))
	for run := range 3000 {
		lines := randomLines(rng)
		inv, rec := lineInvoice(lines...)
		if inv.TotalAmountCents == 0 {
			continue
		}
		var notes []domain.CreditNote
		disputed := false
		for k := 0; ; k++ {
			left := inv.TotalAmountCents
			for _, cn := range notes {
				left -= cn.TotalCents
			}
			if left == 0 {
				break
			}
			total := left // the rest, or the last note after a dispute
			if k < 6 && left > 1 && rng.IntN(4) > 0 {
				total = partOf(rng, left, len(lines))
			}
			if !disputed && total < left && rng.IntN(8) == 0 {
				notes = append(notes, domain.CreditNote{Status: domain.CreditNoteIssued, TotalCents: total, SubtotalCents: total, ReturnedByBank: true})
				disputed = true
				continue
			}
			before := notes
			var got noteTax
			notes, got = issueOn(t, inv, rec, notes, total)
			ctx := fmt.Sprintf("run %d note %d (total %d of %d left)", run, k, total, left)
			if got.lines == nil {
				t.Fatalf("%s: went flat, want line by line", ctx)
			}
			checkNoteSplit(t, ctx, lines, before, total, got)
		}
		if disputed {
			continue
		}
		g, tl, _ := leftOnLines(lines, notes)
		var noteTaxes int64
		for _, cn := range notes {
			noteTaxes += cn.TaxAmountCents
		}
		for i := range lines {
			if g[i] != 0 || tl[i] != 0 {
				t.Fatalf("run %d: line %d not closed: %d gross, %d tax left", run, i, g[i], tl[i])
			}
		}
		if noteTaxes != inv.TaxAmountCents {
			t.Fatalf("run %d: notes' tax %d, invoice's %d", run, noteTaxes, inv.TaxAmountCents)
		}
	}
}

func checkNoteSplit(t *testing.T, ctx string, lines []domain.TaxTransactionLine, before []domain.CreditNote, total int64, got noteTax) {
	t.Helper()
	g, tl, ok := leftOnLines(lines, before)
	if !ok {
		t.Fatalf("%s: earlier splits do not fit the lines", ctx)
	}
	byID := map[string]int{}
	for i, l := range lines {
		byID[l.ID] = i
	}
	var gross, taxSum int64
	for _, s := range got.lines {
		i := byID[s.LineID]
		x := s.AmountCents
		if !lines[i].Inclusive {
			x += s.TaxCents
		}
		switch {
		case x <= 0:
			t.Fatalf("%s: empty line sent: %+v", ctx, s)
		case x > g[i] || s.TaxCents < 0 || s.TaxCents > tl[i] || x-s.TaxCents > g[i]-tl[i]:
			t.Fatalf("%s: line %d past what is left (%d gross, %d tax): %+v", ctx, i, g[i], tl[i], s)
		}
		// |tax − x·t'/g'| < 1
		exact := new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(x), big.NewInt(tl[i])), big.NewInt(g[i]))
		diff := new(big.Rat).Sub(new(big.Rat).SetInt64(s.TaxCents), exact)
		if diff.Abs(diff).Cmp(big.NewRat(1, 1)) >= 0 {
			t.Fatalf("%s: line %d tax %d not within a cent of %s", ctx, i, s.TaxCents, exact.FloatString(3))
		}
		gross += x
		taxSum += s.TaxCents
	}
	if gross != total || taxSum != got.tax || got.net+got.tax != total {
		t.Fatalf("%s: lines sum to %d gross and %d tax, note %d net + %d tax of %d", ctx, gross, taxSum, got.net, got.tax, total)
	}
	req := reversalFor(domain.CreditNote{TaxLines: got.lines}, "tax_1")
	if len(req.Lines) != len(got.lines) {
		t.Fatalf("%s: reversal sends %d lines, split has %d", ctx, len(req.Lines), len(got.lines))
	}
	for i, l := range req.Lines {
		s := got.lines[i]
		if l.OriginalLineID != s.LineID || l.Reference != s.LineRef || l.AmountCents != s.AmountCents || l.TaxCents != s.TaxCents {
			t.Fatalf("%s: reversal line %+v, split %+v", ctx, l, s)
		}
	}
}

// randomLines is 1 to 20 lines at one scale, from cents to int64's: some
// inclusive, some with no tax, some empty, at 7.25 to 20 %.
func randomLines(rng *rand.Rand) []domain.TaxTransactionLine {
	n := 1 + rng.IntN(20)
	scale := int64(math.Pow10(rng.IntN(18))) // up to 10^17 a line, so 20 lines fit int64
	lines := make([]domain.TaxTransactionLine, n)
	for i := range lines {
		net := rng.Int64N(scale + 1)
		rate := 725 + rng.Int64N(1276) // basis points
		tax := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(net), big.NewInt(rate)), big.NewInt(10000)).Int64()
		if rng.IntN(5) == 0 {
			tax = 0
		}
		id := fmt.Sprintf("tax_li_%d", i)
		if rng.IntN(3) == 0 {
			lines[i] = incl(id, net+tax, tax)
		} else {
			lines[i] = excl(id, net, tax)
		}
	}
	return lines
}

// partOf is a note's total below left: often tiny (fewer cents than lines),
// otherwise anywhere.
func partOf(rng *rand.Rand, left int64, nLines int) int64 {
	if rng.IntN(5) == 0 {
		return 1 + rng.Int64N(min(left-1, int64(nLines)))
	}
	return 1 + rng.Int64N(left-1)
}
