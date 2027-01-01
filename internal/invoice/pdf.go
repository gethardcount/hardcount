package invoice

import (
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
)

// CompanyInfo is the seller's details on the PDF.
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
	// BrandColor is the color (#rrggbb) of the seller's name and of the thin
	// bar under the header. Empty for the default colors.
	BrandColor string
	// TaxID is the seller's tax ID, such as a GSTIN or a VAT number. Empty
	// prints no line. Indian business invoices must have it.
	TaxID string
	// SupportURL is the tenant's support link, at the foot of the invoice. It
	// is always the current one (ADR-109).
	SupportURL string
	// Footer is the tenant's text under the totals (BuildPDFContext).
	Footer string
	// TaxIDType is the kind of TaxID, which decides its label: "gstin" for
	// India, "vat" for the EU and the UK, "abn" for Australia. Anything else
	// is "", with the label "Tax ID".
	TaxIDType string
}

// SupplierTaxIDTypeFromCountry returns the TaxIDType for the seller's country,
// because the settings do not store the kind. It returns "" for a country with
// more than one kind, such as the US, so the PDF names none wrongly.
func SupplierTaxIDTypeFromCountry(country string) string {
	c := strings.ToUpper(strings.TrimSpace(country))
	switch c {
	case "IN", "INDIA":
		return "gstin"
	case "AU", "AUSTRALIA":
		return "abn"
	case "AT", "BE", "BG", "HR", "CY", "CZ", "DK", "EE", "FI", "FR",
		"DE", "GR", "HU", "IE", "IT", "LV", "LT", "LU", "MT", "NL",
		"PL", "PT", "RO", "SK", "SI", "ES", "SE", "GB", "UK":
		return "vat"
	default:
		return ""
	}
}

// supplierTaxIDLabel returns the label of a tax ID, or "Tax ID" when its kind
// is not known.
func supplierTaxIDLabel(taxIDType string) string {
	switch taxIDType {
	case "gstin":
		return "GSTIN"
	case "vat":
		return "VAT"
	case "abn":
		return "ABN"
	default:
		return "Tax ID"
	}
}

// parseBrandColor turns #rrggbb into RGB. ok is false for anything else, and
// the PDF then uses the default colors.
func parseBrandColor(hex string) (r, g, b uint8, ok bool) {
	if len(hex) != 7 || hex[0] != '#' {
		return 0, 0, 0, false
	}
	parse := func(s string) (uint8, bool) {
		var v uint8
		for i := 0; i < len(s); i++ {
			c := s[i]
			var n uint8
			switch {
			case c >= '0' && c <= '9':
				n = c - '0'
			case c >= 'a' && c <= 'f':
				n = c - 'a' + 10
			case c >= 'A' && c <= 'F':
				n = c - 'A' + 10
			default:
				return 0, false
			}
			v = v<<4 | n
		}
		return v, true
	}
	rr, ok1 := parse(hex[1:3])
	gg, ok2 := parse(hex[3:5])
	bb, ok3 := parse(hex[5:7])
	if !ok1 || !ok2 || !ok3 {
		return 0, 0, 0, false
	}
	return rr, gg, bb, true
}

// CreditNoteInfo is what the PDF prints about a credit note.
type CreditNoteInfo struct {
	Number               string
	Reason               string
	Amount               int64
	RefundAmountCents    int64
	CreditAmountCents    int64
	OutOfBandAmountCents int64
	// TaxAmountCents is the note's tax. It gets a line of its own when it is
	// above 0.
	TaxAmountCents int64
	RefundStatus   string
	// ReturnedByBank is true when the customer's bank returned the money in a
	// dispute.
	ReturnedByBank bool
}

// cnChannelDescription says where the money of a credit note went, for the
// note's second line under "Refunds and credits".
//
// A note can be listed there although its card refund has not gone through,
// because another part of it has. The card part then says so, or the customer
// would read that they have the money. The dashboard has the same rule
// (channelDescription); keep the two the same.
//
// Use no arrows: the PDF's font does not have them.
func cnChannelDescription(cn CreditNoteInfo, symbol string) string {
	var channels []string
	if cn.RefundAmountCents > 0 {
		note := ""
		switch cn.RefundStatus {
		case string(domain.RefundSucceeded):
			// Refunded, so add nothing.
		case string(domain.RefundFailed):
			note = " (refund failed)"
		default:
			// Pending, unknown, or empty on an older note: not refunded yet.
			// An unknown refund is called pending too, because it was either
			// made or will be tried again.
			note = " (refund pending)"
		}
		channels = append(channels, pdfdoc.FormatCents(symbol, cn.RefundAmountCents)+" to card"+note)
	}
	if cn.CreditAmountCents > 0 {
		channels = append(channels, pdfdoc.FormatCents(symbol, cn.CreditAmountCents)+" to credit")
	}
	if cn.OutOfBandAmountCents > 0 {
		how := " returned another way"
		if cn.ReturnedByBank {
			how = " returned by your bank in a dispute"
		}
		channels = append(channels, pdfdoc.FormatCents(symbol, cn.OutOfBandAmountCents)+how)
	}
	return strings.Join(channels, " | ")
}

// BillToInfo is the buyer's details on the PDF.
type BillToInfo struct {
	Name         string
	Email        string
	AddressLine1 string
	AddressLine2 string
	City         string
	State        string
	PostalCode   string
	Country      string
	// TaxID is the buyer's tax ID, which business invoices need in the EU and
	// India.
	TaxID string
}

// buyerTaxID returns the buyer's tax ID to print. The invoice's own tax_id
// comes first, because the tax was worked out with it. Otherwise it is the one
// in billTo. On an issued invoice the two agree, because the copy took the
// invoice's.
func buyerTaxID(inv domain.Invoice, billTo BillToInfo) string {
	if id := strings.TrimSpace(inv.TaxID); id != "" {
		return id
	}
	return strings.TrimSpace(billTo.TaxID)
}

func RenderPDF(inv domain.Invoice, lineItems []domain.InvoiceLineItem, billTo BillToInfo, creditNotes []CreditNoteInfo, company ...CompanyInfo) ([]byte, error) {
	// Get the symbol for each PDF and keep it in no package variable, or PDFs
	// made at the same time could mix their currencies.
	symbol := pdfdoc.CurrencySymbol(inv.Currency)
	formatCents := func(c int64) string { return pdfdoc.FormatCents(symbol, c) }
	formatRate := func(v decimal.Decimal) string { return formatRateIn(symbol, v) }

	// Every page after the first begins with "Invoice <number> (continued)".
	continued := "Invoice"
	if inv.InvoiceNumber != "" {
		continued += " " + inv.InvoiceNumber
	}
	continued += " (continued)"
	d, err := pdfdoc.New(watermarkFor(inv.Status), continued)
	if err != nil {
		return nil, err
	}

	// The header prints only what the tenant entered. Without a company name
	// there is none, and the dashboard warns the operator.
	header := pdfdoc.Header{Label: "INVOICE", SellerName: sellerName(company...)}
	if len(company) > 0 {
		c := company[0]
		header.AddressLines = pdfdoc.AddressLines(c.AddressLine1, c.AddressLine2, c.City, c.State, c.PostalCode, c.Country)
		header.Contact = pdfdoc.Contact(c.Email, c.Phone)
		if strings.TrimSpace(c.TaxID) != "" {
			header.TaxIDLine = supplierTaxIDLabel(c.TaxIDType) + ": " + c.TaxID
		}
		if r, g, b, ok := parseBrandColor(c.BrandColor); ok {
			header.Brand = &[3]uint8{r, g, b}
		}
	}
	d.DrawHeader(header)

	// Dates are in the invoice's own zone (ADR-077), or UTC when it has none.
	// Never use the server's zone, which could print the wrong day.
	docLoc := domain.LoadLocationOrUTC(inv.BillingTimezone)
	var rows [][2]string
	if inv.InvoiceNumber != "" {
		rows = append(rows, [2]string{"Number", inv.InvoiceNumber})
	}
	rows = append(rows, issueDateRows(inv, docLoc)...)
	// The period as every page shows it (Service.periodDisplay). An invoice
	// without a period has no such row.
	if inv.BillingPeriodDisplay != "" {
		rows = append(rows, [2]string{"Period", inv.BillingPeriodDisplay})
	}
	rows = append(rows, [2]string{"Currency", strings.ToUpper(inv.Currency)})

	buyer := pdfdoc.BillToColumn{
		Name:    billTo.Name,
		Address: pdfdoc.AddressLines(billTo.AddressLine1, billTo.AddressLine2, billTo.City, billTo.State, billTo.PostalCode, billTo.Country),
	}
	if id := buyerTaxID(inv, billTo); id != "" {
		// Use the plain label. The buyer typed the ID, so a label chosen by
		// their country could be wrong.
		buyer.Lines = append(buyer.Lines, pdfdoc.BillToLine{Text: "Tax ID: " + id})
	}
	if billTo.Email != "" {
		buyer.Lines = append(buyer.Lines, pdfdoc.BillToLine{Text: billTo.Email, Small: true})
	}
	d.DrawDetailsAndBillTo(pdfdoc.Details{Title: "INVOICE DETAILS", ValueX: 70, Rows: rows}, buyer)

	tableRows := make([]pdfdoc.Row, len(lineItems))
	for i, item := range lineItems {
		// Show the price of tokens per million, as the dashboard and the
		// hosted page do (domain.MeterUnitDisplayScale).
		unitPrice := formatRate(item.DisplayUnitAmountDecimal())
		if shift, per := domain.MeterUnitDisplayScale(item.MeterUnit); shift > 0 {
			// Write "/ 1M" and not "/ 1M tokens", which does not fit in the
			// column. The description names the unit.
			unitPrice = formatRate(item.DisplayUnitAmountDecimal().Shift(shift)) + " / " + strings.Fields(per)[0]
		}
		tableRows[i] = pdfdoc.Row{
			Description: item.Description,
			Qty:         formatQuantity(item),
			UnitPrice:   unitPrice,
			Amount:      formatCents(item.AmountCents),
		}
	}
	d.DrawLineTable(tableRows)

	green := [3]uint8{0, 128, 80}
	dark := [3]uint8{30, 30, 30}
	amountDue := pdfdoc.Style{Bold: true, Size: 12, H: 20, Label: dark, Value: dark}

	// Split the credit notes. A note that returned money came after the
	// payment, and is listed under "Refunds and credits". The others lowered
	// what was owed before it, and are listed under the total. Only older
	// notes do that (ADR-038).
	//
	// The lists only show the notes. The total and the amount due come from
	// the invoice.
	var prePaymentCNs, postPaymentCNs []CreditNoteInfo
	for _, cn := range creditNotes {
		if cn.RefundAmountCents > 0 || cn.CreditAmountCents > 0 || cn.OutOfBandAmountCents > 0 {
			postPaymentCNs = append(postPaymentCNs, cn)
			continue
		}
		prePaymentCNs = append(prePaymentCNs, cn)
	}

	// Keep everything under the table on one page, so the amount due stands
	// with the rows that make it up. Only a part that is taller than a page is
	// split.
	d.Keep(func() {
		d.Separator()

		d.TotalsRow("Subtotal", formatCents(inv.SubtotalCents))

		if inv.DiscountCents > 0 {
			d.TotalsRow("Discount", "-"+formatCents(inv.DiscountCents))
		}

		if inv.TaxAmountCents > 0 {
			taxLabel := "Tax"
			if inv.TaxName != "" {
				taxLabel = inv.TaxName
			}
			if inv.TaxRate > 0 {
				taxLabel = fmt.Sprintf("%s (%s%%)", taxLabel, pdfdoc.FormatTaxRate(inv.TaxRate))
			}
			if inv.TaxCountry != "" {
				taxLabel = fmt.Sprintf("%s [%s]", taxLabel, inv.TaxCountry)
			}
			d.TotalsRow(taxLabel, formatCents(inv.TaxAmountCents))

			// Show the tax of each jurisdiction under the tax row, when there
			// is more than one.
			jurisdictionAgg := aggregateTaxByJurisdiction(lineItems)
			if len(jurisdictionAgg) > 1 {
				gray := [3]uint8{120, 120, 120}
				for _, row := range jurisdictionAgg {
					d.TotalsLine(pdfdoc.TotalsX+12, row.label, formatCents(row.amount), pdfdoc.Style{Size: 8, H: 12, Label: gray, Value: gray})
				}
				d.Y += 4
			}
		} else if inv.TaxReverseCharge {
			// Show this row although the tax is 0, so that it does not look
			// like a mistake.
			d.TotalsLine(pdfdoc.TotalsX, "Tax (reverse charge)", formatCents(0), pdfdoc.Style{Size: 10, H: 16, Label: [3]uint8{80, 80, 80}, Value: [3]uint8{120, 120, 120}})
		}

		d.DrawTotal("Total", formatCents(inv.TotalAmountCents))

		for _, cn := range prePaymentCNs {
			label := cn.Number
			if cn.Reason != "" {
				r := []rune(cn.Reason)
				if len(r) > 20 {
					r = append(r[:17], []rune("...")...)
				}
				label += " - " + string(r)
			}
			d.TotalsLine(pdfdoc.TotalsX, label, "-"+formatCents(cn.Amount), pdfdoc.Style{Size: 8, H: 16, Label: green, Value: green})
		}

		if inv.Status == domain.InvoiceVoided {
			d.Need(24)
			d.TotalsRule(200)
			d.Y += 4
			d.TotalsLine(pdfdoc.TotalsX, "Amount Due", formatCents(0), amountDue)
		} else {
			if inv.CreditsAppliedCents > 0 {
				d.TotalsLine(pdfdoc.TotalsX, "Prepaid credits", "-"+formatCents(inv.CreditsAppliedCents), pdfdoc.Style{Size: 9, H: 16, Label: green, Value: green})
			}

			if inv.AmountPaidCents > 0 {
				d.TotalsRow("Amount Paid", "-"+formatCents(inv.AmountPaidCents))
			}

			d.Need(24)
			d.TotalsRule(200)
			d.Y += 4
			d.TotalsLine(pdfdoc.TotalsX, "Amount Due", formatCents(inv.AmountDueCents), amountDue)
		}

		if inv.Status != domain.InvoiceVoided {
			// List a note once a part of it has reached the customer. Credit
			// and money returned outside Stripe count at once, and a card
			// refund when it has succeeded. The hosted page uses the same
			// heading (hostedinvoice.toViewCreditNotes).
			var completedCNs []CreditNoteInfo
			for _, cn := range postPaymentCNs {
				switch {
				case cn.CreditAmountCents > 0:
					completedCNs = append(completedCNs, cn)
				case cn.OutOfBandAmountCents > 0:
					completedCNs = append(completedCNs, cn)
				case cn.RefundAmountCents > 0 && cn.RefundStatus == string(domain.RefundSucceeded):
					completedCNs = append(completedCNs, cn)
				}
			}
			// Keep each note on one page, and the heading with the first.
			for i, cn := range completedCNs {
				d.Keep(func() {
					if i == 0 {
						d.Y += 8
						d.SetFont(false, 7)
						d.SetColor(150, 150, 150)
						d.Text(pdfdoc.Margin, d.Y, "REFUNDS AND CREDITS")
						d.Y += 12
					}
					channelDesc := cnChannelDescription(cn, symbol)
					reason := cn.Reason
					if len([]rune(reason)) > 40 {
						reason = string([]rune(reason)[:37]) + "..."
					}
					gray := [3]uint8{120, 120, 120}
					d.TotalsLine(pdfdoc.Margin, fmt.Sprintf("%s - %s", cn.Number, reason), formatCents(cn.Amount), pdfdoc.Style{Size: 8, H: 11, Label: gray, Value: gray})
					// Where the money went.
					d.SetFont(false, 7)
					d.SetColor(140, 140, 140)
					d.Text(pdfdoc.Margin+8, d.Y, channelDesc)
					d.Y += 10
					// The note's tax. How it was reported to a tax provider is
					// not the customer's business. Use no arrows here either.
					if cn.TaxAmountCents > 0 {
						d.SetColor(160, 160, 160)
						d.Text(pdfdoc.Margin+12, d.Y, "Tax "+formatCents(cn.TaxAmountCents))
						d.Y += 10
					}
					d.Y += 2
				})
			}
		}

		// Say why there is no tax. An invoice with reverse charge must say who
		// reports the tax, and an exempt one must give the reason.
		var supplierCountry string
		if len(company) > 0 {
			supplierCountry = company[0].Country
		}
		legend := pdfdoc.Legend{
			ReverseCharge: pdfdoc.ReverseChargeSentence(inv, supplierCountry, billTo.Country, lineItems),
			ExemptReason:  inv.TaxExemptReason,
		}
		if exemption := exemptionLegend(lineItems, inv.AwaitingCredit()); exemption != "" {
			legend.Exemptions = strings.Split(exemption, "\n")
		}
		d.DrawLegend(legend)

		footer := pdfdoc.Footer{Memo: inv.Memo, DocID: inv.ID}
		switch {
		case inv.Status == domain.InvoiceVoided:
			voidDate := "N/A"
			if inv.VoidedAt != nil {
				voidDate = inv.VoidedAt.In(docLoc).Format("January 2, 2006")
			}
			footer.Status, footer.Void = fmt.Sprintf("This invoice was voided on %s. No payment is due.", voidDate), true
		case inv.Status == domain.InvoiceDraft:
			footer.Status = "Draft preview. This invoice has not been issued and nothing is owed on it yet."
		case inv.PaymentStatus == domain.PaymentSucceeded && inv.PaidAt != nil:
			footer.Status = fmt.Sprintf("Paid on %s - Thank you!", inv.PaidAt.In(docLoc).Format("January 2, 2006"))
		case inv.AwaitingCredit():
			footer.Status = awaitingCreditStatus
		default:
			footer.Status = paymentTermsLine(inv.Status, inv.NetPaymentTermDays)
		}
		// The tenant's own footer and support link.
		if len(company) > 0 {
			footer.Text = strings.TrimSpace(company[0].Footer)
			footer.SupportURL = strings.TrimSpace(company[0].SupportURL)
		}
		d.DrawFooter(footer)
	})

	return d.Finish()
}

// watermarkFor returns the large word behind the text: VOID on a voided
// invoice, DRAFT on a draft, which would otherwise look like an issued
// invoice, and none on any other.
func watermarkFor(status domain.InvoiceStatus) string {
	switch status {
	case domain.InvoiceVoided:
		return "VOID"
	case domain.InvoiceDraft:
		return "DRAFT"
	}
	return ""
}

// sellerName returns the tenant's company name, or "" when it is not set.
func sellerName(company ...CompanyInfo) string {
	if len(company) == 0 {
		return ""
	}
	return strings.TrimSpace(company[0].Name)
}

// issueDateRows returns the rows with the invoice's dates. A draft says that
// it is not issued, and gives its payment terms in place of the due date. An
// invoice voided as a draft says "Never issued", because its dates are only
// the draft's. The dashboard uses the same words (lib/invoiceDocument
// issueDates).
func issueDateRows(inv domain.Invoice, loc *time.Location) [][2]string {
	if inv.VoidedBeforeIssue() {
		return [][2]string{{"Status", "Never issued"}}
	}
	if inv.Status == domain.InvoiceDraft {
		return [][2]string{{"Status", "Draft — not issued"}, {"Due", draftDueTerms(inv.NetPaymentTermDays)}}
	}
	var rows [][2]string
	if inv.IssuedAt != nil {
		rows = append(rows, [2]string{"Issued", inv.IssuedAt.In(loc).Format("January 2, 2006")})
	}
	if inv.DueAt != nil {
		rows = append(rows, [2]string{"Due Date", inv.DueAt.In(loc).Format("January 2, 2006")})
	}
	return rows
}

// draftDueTerms returns a draft's payment terms, in the dashboard's words.
func draftDueTerms(netDays int) string {
	if netDays == 0 {
		return "Due on receipt once finalized"
	}
	return fmt.Sprintf("Net %d from finalizing", netDays)
}

// formatRateIn shows a unit price in full, so 0.3 cents is "$0.003" and not
// "$0.00" (ADR-054). It has at least two digits after the point, and no zeros
// beyond those. web-v2's formatRate does the same. Amounts and totals are
// whole cents (pdfdoc.FormatCents).
func formatRateIn(symbol string, cents decimal.Decimal) string {
	dollars := cents.Shift(-2) // ÷100 exactly, no rounding
	neg := dollars.Sign() < 0
	abs := dollars.Abs()
	intPart := abs.Truncate(0)
	fracStr := ""
	if frac := abs.Sub(intPart); !frac.IsZero() {
		if fs := frac.String(); strings.ContainsRune(fs, '.') {
			fracStr = strings.TrimRight(strings.SplitN(fs, ".", 2)[1], "0")
		}
	}
	if len(fracStr) < 2 {
		fracStr += strings.Repeat("0", 2-len(fracStr))
	}
	sign := ""
	if neg && !abs.IsZero() {
		sign = "-"
	}
	return fmt.Sprintf("%s%s%s.%s", sign, symbol, pdfdoc.FormatNumber(intPart.IntPart()), fracStr)
}

// formatQuantity returns the line's quantity: a whole number with separators
// (1,500), a fraction as stored (1.5).
func formatQuantity(item domain.InvoiceLineItem) string {
	q := item.ExactQuantity()
	if q.IsInteger() {
		return pdfdoc.FormatNumber(q.IntPart())
	}
	return q.String()
}

type jurisdictionTaxRow struct {
	label  string
	amount int64
}

// aggregateTaxByJurisdiction sums the lines' tax by jurisdiction and rate, in
// the order they first appear. Lines without a jurisdiction or without tax are
// left out. It returns nil when a sum does not fit in an int64, and the PDF
// then shows only the total tax.
func aggregateTaxByJurisdiction(lineItems []domain.InvoiceLineItem) []jurisdictionTaxRow {
	type key struct {
		jurisdiction string
		rate         float64
	}
	agg := make(map[key]int64)
	order := make([]key, 0)
	for _, li := range lineItems {
		if li.TaxAmountCents == 0 || li.TaxJurisdiction == "" {
			continue
		}
		k := key{jurisdiction: li.TaxJurisdiction, rate: li.TaxRate}
		if _, seen := agg[k]; !seen {
			order = append(order, k)
		}
		sum, err := domain.SumCents(agg[k], li.TaxAmountCents)
		if err != nil {
			return nil
		}
		agg[k] = sum
	}
	rows := make([]jurisdictionTaxRow, 0, len(order))
	for _, k := range order {
		label := k.jurisdiction
		if k.rate > 0 {
			label = fmt.Sprintf("%s (%s%%)", label, pdfdoc.FormatTaxRate(k.rate))
		}
		rows = append(rows, jurisdictionTaxRow{label: label, amount: agg[k]})
	}
	return rows
}

// paymentTermsLine returns the footer's line about when to pay. With 0 days it
// says "due on receipt". A written-off invoice has no button to pay (ADR-110),
// so the line asks the customer to contact the seller.
func paymentTermsLine(status domain.InvoiceStatus, netDays int) string {
	if status == domain.InvoiceUncollectible {
		return "This invoice is closed for online payment. Please contact us to arrange payment."
	}
	if netDays == 0 {
		return "Payment due on receipt."
	}
	return fmt.Sprintf("Payment due within %d days of issue date.", netDays)
}
