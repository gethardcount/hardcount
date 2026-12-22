package creditnote

import (
	"math/big"
	"sort"

	"github.com/gethardcount/hardcount/internal/domain"
)

// noteTax is a note's tax as its build fixes it: net plus tax is the note's
// total. lines is its split over the invoice's Stripe Tax lines when it goes
// line by line, else nil (domain.CreditNote.TaxReversalMode).
type noteTax struct {
	net, tax int64
	lines    []domain.CreditNoteTaxLine
}

// splitNote works out the tax of a note of total on inv. rec is the
// invoice's tax record and existing the notes already on it, both read under
// its credit-note lock. The note goes line by line when linesApply says so,
// and its tax is then what Stripe will record. Otherwise the tax is the
// invoice's rate of the note (splitNoteTax) and its reversal is a flat
// amount.
func splitNote(inv domain.Invoice, rec domain.InvoiceTaxRecord, total int64, existing []domain.CreditNote) (noteTax, error) {
	rest, err := returnsTheRest(inv, total, existing)
	if err != nil {
		return noteTax{}, err
	}
	if total > 0 && linesApply(inv, rec, existing) {
		if lines, tax, ok := splitOverLines(rec.Lines, existing, total, rest); ok {
			return noteTax{net: total - tax, tax: tax, lines: lines}, nil
		}
	}
	net, tax, err := splitNoteTax(inv, total, existing, rest)
	return noteTax{net: net, tax: tax}, err
}

// returnsTheRest reports whether a note of total gives back all that is left
// of inv's sale. It never does after a lost dispute's note (ADR-080's
// 2026-12-09 amendment): that note reverses no tax, so the tax left over is
// not this note's to take. A refund made in Stripe that no note holds is not
// counted for the same reason: no note reversed its tax, so the note that
// returns everything else takes only its own share.
func returnsTheRest(inv domain.Invoice, total int64, existing []domain.CreditNote) (bool, error) {
	existingTotal, _, err := noteSums(inv.ID, existing)
	if err != nil {
		return false, err
	}
	return total == inv.TotalAmountCents-existingTotal && !hasBankReturn(existing), nil
}

// linesApply reports whether a new note on inv goes line by line. That needs
// the lines Stripe recorded for the invoice, adding up to its total and its
// tax, and a split on every earlier note that reverses tax. A note without
// one (issued before line mode, or by an older binary during an upgrade) was
// reversed as a flat amount that Stripe split itself, so what is left on each
// line at Stripe is not known here. Such an invoice stays flat for good.
// There is no void of a note since ADR-038's 2026-12-07 amendment, so a
// voided note is one an older version left, and it counts as one without a
// split.
func linesApply(inv domain.Invoice, rec domain.InvoiceTaxRecord, existing []domain.CreditNote) bool {
	if !rec.ReportedToStripeTax() || len(rec.Lines) == 0 {
		return false
	}
	var gross, tax int64
	for _, l := range rec.Lines {
		var err error
		if gross, err = domain.SumCents(gross, l.GrossCents()); err != nil {
			return false
		}
		if tax, err = domain.SumCents(tax, l.TaxCents); err != nil {
			return false
		}
	}
	if gross != inv.TotalAmountCents || tax != inv.TaxAmountCents {
		return false
	}
	for _, cn := range existing {
		if cn.TotalCents > 0 && !cn.ReturnedByBank && len(cn.TaxLines) == 0 {
			return false
		}
	}
	return true
}

// splitOverLines splits a note of total over the invoice's Stripe Tax lines
// and returns its lines and its tax (ADR-143). It works on what is left of
// each line after the earlier notes' splits. The note that returns the rest
// takes exactly what is left. Any other note shares its total over the lines
// in proportion to what is left of each, by largest remainder, then shares
// the tax the same way. For a line with gross g' and tax t' left and a share
// x of the note, its exact tax is x × t'/g'. The note's tax is the floor of
// the lines' exact taxes summed, and each line gets the floor of its own,
// plus one cent on the lines with the largest remainders. So no line goes past what is
// left of its amount, tax or net, and each line's tax is within a cent of
// proportional, as in Stripe's own flat split. Ties go to the earlier line.
// Lines that get nothing are left out: Stripe refuses a line of 0 with tax 0.
// ok is false when the earlier splits do not fit the lines or the note does
// not fit what is left; the note then goes flat.
//
// Example: lines of 60.00 (6.00 tax included) and 40.00 (tax exempt), nothing
// returned yet. A note of 50.00 shares 30.00 and 20.00. Its tax is
// floor(30.00 × 6.00 ÷ 60.00) = 3.00 on the first line and 0 on the exempt
// one: 3.00.
func splitOverLines(lines []domain.TaxTransactionLine, existing []domain.CreditNote, total int64, rest bool) (split []domain.CreditNoteTaxLine, tax int64, ok bool) {
	g, t, ok := leftOnLines(lines, existing)
	if !ok {
		return nil, 0, false
	}
	var left int64
	for _, gi := range g {
		left += gi // fits: each g[i] is at most its line's gross, and those sum to the invoice's total
	}
	xs, taxes := g, t
	switch {
	case rest && total != left:
		return nil, 0, false
	case !rest && total > left:
		return nil, 0, false
	case !rest:
		xs = shareByLargestRemainder(total, g)
		taxes = taxShares(xs, g, t)
	}
	for i, l := range lines {
		if xs[i] == 0 {
			continue
		}
		amount := xs[i]
		if !l.Inclusive {
			amount -= taxes[i]
		}
		split = append(split, domain.CreditNoteTaxLine{LineID: l.ID, LineRef: l.Ref, AmountCents: amount, TaxCents: taxes[i]})
		tax += taxes[i]
	}
	return split, tax, true
}

// leftOnLines is the gross g and tax t left on each line after every stored
// split on the invoice, in the lines' order. ok is false when a split names a
// line the invoice does not have, or leaves a line below zero or with more
// tax than gross.
func leftOnLines(lines []domain.TaxTransactionLine, existing []domain.CreditNote) (g, t []int64, ok bool) {
	at := make(map[string]int, len(lines))
	g, t = make([]int64, len(lines)), make([]int64, len(lines))
	for i, l := range lines {
		at[l.ID] = i
		g[i], t[i] = l.GrossCents(), l.TaxCents
	}
	for _, cn := range existing {
		for _, s := range cn.TaxLines {
			i, found := at[s.LineID]
			if !found {
				return nil, nil, false
			}
			gross := s.AmountCents
			if !lines[i].Inclusive {
				gross += s.TaxCents
			}
			g[i] -= gross
			t[i] -= s.TaxCents
		}
	}
	for i := range lines {
		if t[i] < 0 || t[i] > g[i] {
			return nil, nil, false
		}
	}
	return g, t, true
}

// shareByLargestRemainder shares total over weights in proportion to them:
// each share is the floor or the ceiling of its exact share, and they sum to
// total. The exact shares have one denominator, the weights' sum, so the
// remainders compare as integers. Products pass int64, so they are big.Int.
func shareByLargestRemainder(total int64, weights []int64) []int64 {
	sum := big.NewInt(0)
	for _, w := range weights {
		sum.Add(sum, big.NewInt(w))
	}
	shares := make([]int64, len(weights))
	if sum.Sign() == 0 {
		return shares
	}
	rems := make([]*big.Int, len(weights))
	given := int64(0)
	for i, w := range weights {
		q, r := new(big.Int).QuoRem(new(big.Int).Mul(big.NewInt(total), big.NewInt(w)), sum, new(big.Int))
		shares[i], rems[i] = q.Int64(), r
		given += shares[i]
	}
	for _, i := range largestFirst(len(weights), func(a, b int) int { return rems[a].Cmp(rems[b]) })[:total-given] {
		shares[i]++
	}
	return shares
}

// taxShares is each line's tax for its share xs[i] of the note: the floor of
// x × t/g, plus one cent on the lines with the largest remainders until the
// sum is the floor of the exact taxes' sum. The remainders have different
// denominators, so they compare as big.Rat.
func taxShares(xs, g, t []int64) []int64 {
	taxes := make([]int64, len(xs))
	fracs := make([]*big.Rat, len(xs))
	fracSum := new(big.Rat)
	for i := range xs {
		fracs[i] = new(big.Rat)
		if g[i] == 0 {
			continue
		}
		q, r := new(big.Int).QuoRem(new(big.Int).Mul(big.NewInt(xs[i]), big.NewInt(t[i])), big.NewInt(g[i]), new(big.Int))
		taxes[i] = q.Int64()
		fracs[i].SetFrac(r, big.NewInt(g[i]))
		fracSum.Add(fracSum, fracs[i])
	}
	extra := new(big.Int).Quo(fracSum.Num(), fracSum.Denom()).Int64()
	for _, i := range largestFirst(len(xs), func(a, b int) int { return fracs[a].Cmp(fracs[b]) })[:extra] {
		taxes[i]++
	}
	return taxes
}

// largestFirst is the indexes 0..n-1 by cmp, largest first; ties keep the
// earlier index first.
func largestFirst(n int, cmp func(a, b int) int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return cmp(order[a], order[b]) > 0 })
	return order
}
