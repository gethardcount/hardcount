package creditnote

import (
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
)

// CompanyInfo is the seller's block, printed at the top left of the credit
// note.
type CompanyInfo struct {
	Name         string
	Email        string
	Phone        string
	AddressLine1 string
	AddressLine2 string
	City         string
	State        string
	PostalCode   string
	Country      string
	// TaxID is the seller's tax registration number, such as a VAT number or
	// GSTIN.
	TaxID string
	// SupportURL is the tenant's support link, printed at the foot. It is
	// branding, so it is always the current setting (ADR-109).
	SupportURL string
}

// BillToInfo is the buyer's block. A credit note lowers the tax the buyer may
// deduct, so it must say who the buyer is.
type BillToInfo struct {
	Name         string
	Email        string
	AddressLine1 string
	AddressLine2 string
	City         string
	State        string
	PostalCode   string
	Country      string
	// TaxID is the buyer's tax registration number, printed in the bill-to
	// block when present.
	TaxID string
}

// OriginalInvoiceInfo is what the note prints about its invoice. The number
// and date must be there, so a reader of the note can find the invoice.
type OriginalInvoiceInfo struct {
	Number   string
	IssuedAt *time.Time
	Currency string
	// BillingTimezone is the timezone of the invoice's billing dates. The
	// note's dates are printed in it, or in UTC when it is empty (ADR-077).
	BillingTimezone string
	// TaxCountry is the ISO 3166 code of the country the invoice's tax was
	// reported under. It picks the label of the tax row.
	TaxCountry string
	// TaxName is the label of the invoice's tax row, such as VAT, GST or Sales
	// Tax. The note uses the same one.
	TaxName string
	// TaxRate is the invoice's tax rate in percent, with up to 4 decimals. It
	// is printed beside the label, as in "VAT (20%)".
	TaxRate float64
	// ReverseCharge is the invoice's reverse-charge sentence
	// (pdfdoc.ReverseChargeSentence), or "" when its tax is not
	// reverse-charged. The note prints it and ExemptReason as its invoice
	// does, so the two match in the buyer's records.
	ReverseCharge string
	ExemptReason  string
}

// RenderPDF makes the PDF of a credit note and returns its bytes. It looks
// like the invoice's PDF, because customers keep the two together. It differs
// in these: the title, the number and date of the invoice in place of the
// billing period, the reason above the lines, and where the money went in
// place of the amount due.
func RenderPDF(
	cn domain.CreditNote,
	lineItems []domain.CreditNoteLineItem,
	orig OriginalInvoiceInfo,
	billTo BillToInfo,
	company CompanyInfo,
) ([]byte, error) {
	currency := cn.Currency
	if currency == "" {
		currency = orig.Currency
	}
	symbol := pdfdoc.CurrencySymbol(currency)

	// Print dates in the invoice's billing timezone, never in the server's.
	docLoc := domain.LoadLocationOrUTC(orig.BillingTimezone)

	// Every page after the first opens with "Credit note <number>
	// (continued)"; a voided note carries VOID behind every page.
	continued := "Credit note"
	if cn.CreditNoteNumber != "" {
		continued += " " + cn.CreditNoteNumber
	}
	continued += " (continued)"
	watermark := ""
	if cn.Status == domain.CreditNoteVoided {
		watermark = "VOID"
	}
	d, err := pdfdoc.New(watermark, continued)
	if err != nil {
		return nil, err
	}

	// ── Header ──
	// Only what the tenant entered: an unset company name prints no name.
	header := pdfdoc.Header{
		Label:        "CREDIT NOTE",
		SellerName:   strings.TrimSpace(company.Name),
		AddressLines: pdfdoc.AddressLines(company.AddressLine1, company.AddressLine2, company.City, company.State, company.PostalCode, company.Country),
		Contact:      pdfdoc.Contact(company.Email, company.Phone),
	}
	if company.TaxID != "" {
		header.TaxIDLine = "Tax ID: " + company.TaxID
	}
	d.DrawHeader(header)

	// ── Credit note details (left) + bill-to (right) ──
	rows := [][2]string{{"Number", cn.CreditNoteNumber}}
	if cn.IssuedAt != nil {
		rows = append(rows, [2]string{"Issued", cn.IssuedAt.In(docLoc).Format("January 2, 2006")})
	} else {
		rows = append(rows, [2]string{"Status", string(cn.Status)})
	}
	if orig.Number != "" {
		rows = append(rows, [2]string{"Original Invoice", orig.Number})
	}
	if orig.IssuedAt != nil {
		rows = append(rows, [2]string{"Invoice Date", orig.IssuedAt.In(docLoc).Format("January 2, 2006")})
	}
	rows = append(rows, [2]string{"Currency", strings.ToUpper(currency)})

	buyer := pdfdoc.BillToColumn{
		Name:    billTo.Name,
		Address: pdfdoc.AddressLines(billTo.AddressLine1, billTo.AddressLine2, billTo.City, billTo.State, billTo.PostalCode, billTo.Country),
	}
	if billTo.Email != "" {
		buyer.Lines = append(buyer.Lines, pdfdoc.BillToLine{Text: billTo.Email, Small: true})
	}
	if billTo.TaxID != "" {
		buyer.Lines = append(buyer.Lines, pdfdoc.BillToLine{Text: "Tax ID: " + billTo.TaxID, Small: true})
	}
	d.DrawDetailsAndBillTo(pdfdoc.Details{Title: "CREDIT NOTE DETAILS", ValueX: 100, Rows: rows}, buyer)

	// The reason goes above the lines, where a reader sees it first. It has no
	// length limit, so a long one breaks across pages line by line.
	if strings.TrimSpace(cn.Reason) != "" {
		d.Need(14 + 14)
		d.SetFont(true, 9)
		d.SetColor(100, 100, 100)
		d.Text(pdfdoc.Margin, d.Y, "REASON FOR CREDIT")
		d.Y += 14
		reasonLines := wrapText(cn.Reason, 90)
		for _, line := range reasonLines {
			d.Need(14)
			d.SetFont(false, 10)
			d.SetColor(40, 40, 40)
			d.Text(pdfdoc.Margin, d.Y, line)
			d.Y += 14
		}
		d.Y += 6
	}

	// ── Line items table ──
	tableRows := make([]pdfdoc.Row, len(lineItems))
	for i, item := range lineItems {
		tableRows[i] = pdfdoc.Row{
			Description: item.Description,
			Qty:         pdfdoc.FormatNumber(item.Quantity),
			UnitPrice:   pdfdoc.FormatCents(symbol, item.UnitAmountCents),
			Amount:      pdfdoc.FormatCents(symbol, item.AmountCents),
		}
	}
	d.DrawLineTable(tableRows)

	// ── Totals ──
	// Everything below the table (totals, settlement, legend, footer) goes
	// on one page, or continues on the next when taller than a page.
	d.Keep(func() {
		d.Separator()

		// The net row prints only when there is tax or a reverse charge.
		// The lines are gross (ADR-048) and add up to Credit Total, so on a
		// note with no tax this row would repeat it.
		if cn.TaxAmountCents > 0 || orig.ReverseCharge != "" {
			d.TotalsRow("Total excluding tax", pdfdoc.FormatCents(symbol, cn.SubtotalCents))
		}

		if cn.TaxAmountCents > 0 {
			taxLabel := "Tax"
			if orig.TaxName != "" {
				taxLabel = orig.TaxName
			}
			if orig.TaxRate > 0 {
				taxLabel = fmt.Sprintf("%s (%s%%)", taxLabel, pdfdoc.FormatTaxRate(orig.TaxRate))
			}
			if orig.TaxCountry != "" {
				taxLabel = fmt.Sprintf("%s [%s]", taxLabel, orig.TaxCountry)
			}
			d.TotalsRow(taxLabel, pdfdoc.FormatCents(symbol, cn.TaxAmountCents))
		} else if orig.ReverseCharge != "" {
			// Print the row though the tax is 0, so the reader sees that it is
			// meant.
			d.TotalsLine(pdfdoc.TotalsX, "Tax (reverse charge)", pdfdoc.FormatCents(symbol, 0), pdfdoc.Style{Size: 10, H: 16, Label: [3]uint8{80, 80, 80}, Value: [3]uint8{120, 120, 120}})
		}

		d.DrawTotal("Credit Total", pdfdoc.FormatCents(symbol, cn.TotalCents))

		// Say where the money went (settlementLines).
		settlement := settlementLines(cn, symbol)
		d.Need(8 + 14 + 12*float64(len(settlement)))
		d.Y += 8
		d.SetFont(true, 9)
		d.SetColor(100, 100, 100)
		d.Text(pdfdoc.Margin, d.Y, "SETTLEMENT")
		d.Y += 14
		d.SetFont(false, 9)
		d.SetColor(60, 60, 60)
		for _, line := range settlement {
			d.Text(pdfdoc.Margin, d.Y, line)
			d.Y += 12
		}

		// ── Compliance legend ──
		// The invoice's reverse-charge sentence and exempt reason, so the two
		// documents state the same treatment. The invoice's per-line
		// exemption sentences are not repeated: the note names its invoice.
		d.DrawLegend(pdfdoc.Legend{ReverseCharge: orig.ReverseCharge, ExemptReason: orig.ExemptReason})

		// ── Footer ──
		footer := pdfdoc.Footer{
			Status:     "This credit note reduces the taxable supply originally invoiced above. Retain for your records.",
			SupportURL: strings.TrimSpace(company.SupportURL),
			DocID:      cn.ID,
		}
		if cn.Status == domain.CreditNoteVoided {
			voidDate := "N/A"
			if cn.VoidedAt != nil {
				voidDate = cn.VoidedAt.In(docLoc).Format("January 2, 2006")
			}
			footer.Status, footer.Void = fmt.Sprintf("This credit note was voided on %s.", voidDate), true
		}
		d.DrawFooter(footer)
	})

	return d.Finish()
}

// settlementLines says where the note's money went: one line for each of the
// card refund, the credit balance and a return by another way that has an
// amount. A note can have more than one. The card line gives the refund's
// status, so a failed refund never reads as paid.
//
// When all three are 0, the note lowered what an unpaid invoice asked for.
// Only a note from an earlier version does that, or adds to the credit
// balance.
func settlementLines(cn domain.CreditNote, symbol string) []string {
	var lines []string
	if cn.RefundAmountCents > 0 {
		switch cn.RefundStatus {
		case domain.RefundSucceeded:
			lines = append(lines, fmt.Sprintf("Refunded %s to the original payment method.", pdfdoc.FormatCents(symbol, cn.RefundAmountCents)))
		case domain.RefundPending:
			lines = append(lines, fmt.Sprintf("%s refund is pending — please allow up to 10 business days.", pdfdoc.FormatCents(symbol, cn.RefundAmountCents)))
		case domain.RefundFailed:
			lines = append(lines,
				fmt.Sprintf("%s refund attempt failed.", pdfdoc.FormatCents(symbol, cn.RefundAmountCents)),
				"Please contact us about this refund.")
		default:
			// none or unknown: the refund was made, or Retry refund still has
			// to make it. The customer reads "scheduled" for both.
			lines = append(lines, fmt.Sprintf("Refund of %s scheduled to the original payment method.", pdfdoc.FormatCents(symbol, cn.RefundAmountCents)))
		}
	}
	if cn.CreditAmountCents > 0 {
		// Name the currency, because the credit pays only usage invoices in
		// the same one (ADR-129).
		ccy := strings.ToUpper(cn.Currency)
		lines = append(lines, fmt.Sprintf("%s added to your %s credit balance. Applied automatically to future usage invoices in %s.", pdfdoc.FormatCents(symbol, cn.CreditAmountCents), ccy, ccy))
	}
	if cn.OutOfBandAmountCents > 0 {
		how := "another way, outside this billing system."
		if cn.ReturnedByBank {
			how = "by your bank in a dispute."
		}
		lines = append(lines, pdfdoc.FormatCents(symbol, cn.OutOfBandAmountCents)+" returned to you "+how)
	}
	if len(lines) > 0 {
		return lines
	}
	return []string{fmt.Sprintf("%s applied to reduce the amount due on the original invoice.", pdfdoc.FormatCents(symbol, cn.TotalCents))}
}

// wrapText splits the reason into lines of at most maxChars characters,
// between words where it can.
func wrapText(text string, maxChars int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	current := words[0]
	for _, w := range words[1:] {
		if len([]rune(current))+1+len([]rune(w)) > maxChars {
			lines = append(lines, current)
			current = w
			continue
		}
		current += " " + w
	}
	lines = append(lines, current)
	return lines
}
