package creditnote

import (
	"math/big"
	"sort"

	"github.com/gethardcount/hardcount/internal/domain"
)

// noteTax is the tax of a note: net plus tax is the note's total. lines is the
// split over the invoice's Stripe Tax lines, or nil when the tax is reversed
// as one flat amount (domain.CreditNote.TaxReversalMode).
type noteTax struct {
	net, tax int64
	lines    []domain.CreditNoteTaxLine
}

// splitNote works out the tax of a note of total on inv. When linesApply
// allows it, the note is split line by line, and its tax is what Stripe will
// record. Otherwise its tax is the invoice's share (splitNoteTax), and it is
// reversed as a flat amount. rec and existing, the notes already on the
// invoice, are read under its credit-note lock.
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
// of the invoice. It never does after a lost dispute's note: that note
// reversed no tax, so the tax left over is not this note's to take (ADR-080).
// A refund made in Stripe that no note holds is not counted, for the same
// reason.
func returnsTheRest(inv domain.Invoice, total int64, existing []domain.CreditNote) (bool, error) {
	existingTotal, _, err := noteSums(inv.ID, existing)
	if err != nil {
		return false, err
	}
	return total == inv.TotalAmountCents-existingTotal && !hasBankReturn(existing), nil
}

// linesApply reports whether a new note can be split line by line. Stripe's
// lines for the invoice must add up to its total and its tax, and every
// earlier note that reverses tax must have a split.
//
// A note without a split was reversed as a flat amount that Stripe split
// itself, so what each line has left at Stripe is not known. The invoice's
// later notes then stay flat for good. Voided notes count here too: only an
// earlier version left any, and it may have reversed tax for them.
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

// splitOverLines splits a note of total over the invoice's Stripe Tax lines,
// and returns the lines and their tax (ADR-143). It works with what each line
// has left after the earlier notes. A note that returns the rest takes exactly
// that.
//
// Any other note shares its total over the lines in proportion to what each
// has left. It then works out each line's tax in proportion to the line's
// share, and rounds the sum down (taxShares). So no line goes past what it has
// left, and each line's tax is within a cent of its exact share, as when
// Stripe splits a flat amount. A line that gets nothing is left out, because
// Stripe refuses a line of 0 with tax 0.
//
// ok is false when the earlier splits do not fit the lines, or the note does
// not fit what is left. The note is then flat.
//
// Example: lines of 60.00 (6.00 tax included) and 40.00 (tax exempt), nothing
// returned yet. A note of 50.00 takes 30.00 and 20.00. Its tax is 30.00 × 6.00
// ÷ 60.00 = 3.00 on the first line, and 0 on the exempt one.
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

// leftOnLines is the amount g, tax included, and the tax t that each line has
// left after the splits of the invoice's notes. ok is false when a split names
// a line the invoice does not have, or leaves a line below zero or with more
// tax than amount.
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

// shareByLargestRemainder shares total in proportion to weights. Each exact
// share is rounded down, and the cents still missing go to the shares with the
// largest remainders, so the sum is total. The products can pass int64, so
// they are big.Int.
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

// taxShares is the tax of each line for its share xs[i] of the note: x × t/g,
// rounded down. The note's tax is the sum of the exact taxes, rounded down,
// and the cents still missing go to the lines with the largest remainders. The
// remainders have different denominators, so they are compared as big.Rat.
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

// largestFirst returns the indexes 0 to n-1 ordered by cmp, largest first. Of
// two that tie, the earlier comes first.
func largestFirst(n int, cmp func(a, b int) int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return cmp(order[a], order[b]) > 0 })
	return order
}
