package creditnote

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
)

// CompanyInfo holds the seller's registered-business details printed at
// the top-left of the credit note. Mirrors the invoice PDF's shape so the
// handler can populate both from a single settings lookup.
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
	// TaxID is the seller's VAT/GSTIN/EIN/ABN, required on legally
	// compliant credit notes (EU VAT Directive, UK VATA, India GST).
	TaxID string
	// SupportURL is the tenant's support link, printed at the foot of the
	// credit note. Branding: always the current setting (ADR-109).
	SupportURL string
}

// BillToInfo holds the buyer's address and tax id. Required on EU VAT
// credit notes, India GST credit notes, and strongly recommended
// everywhere else — the document reduces the buyer's deductible tax, so
// the buyer's identity must be unambiguous.
type BillToInfo struct {
	Name         string
	Email        string
	AddressLine1 string
	AddressLine2 string
	City         string
	State        string
	PostalCode   string
	Country      string
	// TaxID is the buyer's VAT/GSTIN registration. Printed under the
	// Bill-To block when present.
	TaxID string
}

// OriginalInvoiceInfo holds the minimal snapshot of the invoice this
// credit note references. A CN is always issued against a specific
// invoice, and the invoice number + date must appear on the CN to
// satisfy reverse-lookup audits (EU VAT Implementing Regulation Art. 226,
// India CGST Rule 53, etc.).
type OriginalInvoiceInfo struct {
	Number   string
	IssuedAt *time.Time
	Currency string
	// BillingTimezone is the original invoice's billing-calendar timezone
	// (ADR-077). The CN's Issued/Invoice-Date/Voided civil dates render in this
	// zone (falling back to UTC when empty), so a non-UTC deployment doesn't
	// print a day-shifted date on a customer-retained credit note (ADR-075).
	BillingTimezone string
	// TaxCountry is the ISO-3166 code the invoice's tax was reported
	// under. Used for the tax-row label when the CN doesn't carry a
	// per-line breakdown of its own.
	TaxCountry string
	// TaxName is the label the invoice used for its tax row (VAT, GST,
	// Sales Tax, ...). Preserved on the CN so the two documents read
	// as a pair.
	TaxName string
	// TaxRate is the invoice's aggregate tax rate in percent (4-decimal
	// precision). Shown parenthetically next to the tax label ("VAT (20%)").
	// ADR-042/043.
	TaxRate float64
	// ReverseCharge / ExemptReason surface the invoice's tax treatment
	// so the CN carries the same compliance legend. A CN issued
	// against a reverse-charge invoice must itself display the
	// reverse-charge note; otherwise the buyer's records will mismatch.
	ReverseCharge bool
	ExemptReason  string
}

// RenderPDF renders a standalone credit note PDF. The caller supplies the
// credit note header, its line items, the original invoice it references,
// a BillTo snapshot for the buyer, and a CompanyInfo snapshot for the
// seller. Returns the PDF bytes; no filesystem I/O.
//
// Layout mirrors the invoice PDF intentionally — customers receive the
// pair together and the visual parallel makes the relationship obvious.
// Key differences: "CREDIT NOTE" label, an "Original Invoice" reference
// block in place of the period, a "Reason" block above the line items,
// and a refund-destination footer instead of an "amount due" row.
func RenderPDF(
	ctx context.Context,
	cn domain.CreditNote,
	lineItems []domain.CreditNoteLineItem,
	orig OriginalInvoiceInfo,
	billTo BillToInfo,
	company CompanyInfo,
) ([]byte, error) {
	// Resolve the currency symbol once and thread it through the formatters.
	// Keeping this call-scoped (vs a package global) means concurrent
	// RenderPDF calls with different currencies don't stomp on each other.
	currency := cn.Currency
	if currency == "" {
		currency = orig.Currency
	}
	symbol := pdfdoc.CurrencySymbol(currency)

	// Civil dates render in the original invoice's billing timezone (ADR-077),
	// UTC when unknown — never the raw process zone (ADR-075 audit).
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
	pdf := d.PDF()

	// ── Header: company (left), "CREDIT NOTE" label (right) ──
	// Only what the tenant entered: an unset company name prints no name,
	// never a made-up "Hardcount" seller (same rule as the invoice PDF).
	companyName := strings.TrimSpace(company.Name)
	var companyAddrLines []string
	companyContact := ""
	{
		if company.AddressLine1 != "" {
			companyAddrLines = append(companyAddrLines, company.AddressLine1)
		}
		if company.AddressLine2 != "" {
			companyAddrLines = append(companyAddrLines, company.AddressLine2)
		}
		if cityLine := pdfdoc.CityStatePostal(company.City, company.State, company.PostalCode); cityLine != "" {
			companyAddrLines = append(companyAddrLines, cityLine)
		}
		if company.Country != "" {
			companyAddrLines = append(companyAddrLines, company.Country)
		}
		parts := []string{}
		if company.Email != "" {
			parts = append(parts, company.Email)
		}
		if company.Phone != "" {
			parts = append(parts, company.Phone)
		}
		if len(parts) > 0 {
			companyContact = strings.Join(parts, "  |  ")
		}
	}

	d.SetFont(true, 18)
	d.SetColor(30, 30, 30)
	if companyName != "" {
		d.Text(pdfdoc.Margin, d.Y, companyName)
	}

	d.SetFont(true, 18)
	d.SetColor(100, 100, 100)
	d.RightAlign(pdfdoc.Margin, d.Y, pdfdoc.ContentW, "CREDIT NOTE")
	d.Y += 24

	if len(companyAddrLines) > 0 {
		d.SetFont(false, 8)
		d.SetColor(100, 100, 100)
		for _, line := range companyAddrLines {
			d.Text(pdfdoc.Margin, d.Y, line)
			d.Y += 11
		}
	}
	if companyContact != "" {
		d.SetFont(false, 8)
		d.SetColor(120, 120, 120)
		d.Text(pdfdoc.Margin, d.Y, companyContact)
		d.Y += 11
	}
	if company.TaxID != "" {
		d.SetFont(false, 8)
		d.SetColor(120, 120, 120)
		d.Text(pdfdoc.Margin, d.Y, "Tax ID: "+company.TaxID)
		d.Y += 11
	}

	d.Y += 16

	// ── Credit Note Details (left) + Bill-To (right) ──
	detailStartY := d.Y

	d.SetFont(true, 9)
	d.SetColor(100, 100, 100)
	d.Text(pdfdoc.Margin, d.Y, "CREDIT NOTE DETAILS")
	d.Y += 14

	detailRow := func(label, value string) {
		d.SetFont(false, 9)
		d.SetColor(100, 100, 100)
		d.Text(pdfdoc.Margin, d.Y, label)
		d.SetColor(40, 40, 40)
		d.Text(pdfdoc.Margin+100, d.Y, value)
		d.Y += 14
	}

	detailRow("Number", cn.CreditNoteNumber)
	if cn.IssuedAt != nil {
		detailRow("Issued", cn.IssuedAt.In(docLoc).Format("January 2, 2006"))
	} else {
		detailRow("Status", string(cn.Status))
	}
	if orig.Number != "" {
		detailRow("Original Invoice", orig.Number)
	}
	if orig.IssuedAt != nil {
		detailRow("Invoice Date", orig.IssuedAt.In(docLoc).Format("January 2, 2006"))
	}
	detailRow("Currency", strings.ToUpper(currency))

	leftBottom := d.Y

	// Bill-To (right column)
	rightX := 340.0
	by := detailStartY

	d.SetFont(true, 9)
	d.SetColor(100, 100, 100)
	d.Text(rightX, by, "BILL TO")
	by += 14

	d.SetFont(true, 10)
	d.SetColor(40, 40, 40)
	d.Text(rightX, by, billTo.Name)
	by += 14

	d.SetFont(false, 9)
	d.SetColor(80, 80, 80)
	if billTo.AddressLine1 != "" {
		d.Text(rightX, by, billTo.AddressLine1)
		by += 12
	}
	if billTo.AddressLine2 != "" {
		d.Text(rightX, by, billTo.AddressLine2)
		by += 12
	}
	cityLine := pdfdoc.CityStatePostal(billTo.City, billTo.State, billTo.PostalCode)
	if cityLine != "" {
		d.Text(rightX, by, cityLine)
		by += 12
	}
	if billTo.Country != "" {
		d.Text(rightX, by, billTo.Country)
		by += 12
	}
	if billTo.Email != "" {
		d.SetFont(false, 8)
		d.SetColor(100, 100, 100)
		d.Text(rightX, by, billTo.Email)
		by += 12
	}
	if billTo.TaxID != "" {
		d.SetFont(false, 8)
		d.SetColor(100, 100, 100)
		d.Text(rightX, by, "Tax ID: "+billTo.TaxID)
		by += 12
	}

	if by > leftBottom {
		d.Y = by
	} else {
		d.Y = leftBottom
	}
	d.Y += 16

	// ── Line items table ──
	colX := []float64{pdfdoc.Margin, pdfdoc.Margin + 240, pdfdoc.Margin + 320, pdfdoc.Margin + 400}
	colEnd := pdfdoc.Margin + pdfdoc.ContentW
	// A description wraps inside its column, which stops a gap short of
	// the Qty column, and is never cut (#1228). Each extra line adds
	// descLineH to its row. Same as the invoice PDF.
	descW := colX[1] - colX[0] - 8
	const descLineH = 12.0

	// ── Reason block ──
	// Credit notes carry a mandatory reason on every jurisdiction's compliance
	// checklist (EU VAT Implementing Regulation Art. 226(a), India CGST Rule
	// 53(1A)(d)). Printed prominently above the line items so the customer and
	// auditor both see it without scrolling. The reason has no length limit,
	// so a long one breaks across pages line by line.
	if strings.TrimSpace(cn.Reason) != "" {
		d.Need(14+14, false)
		d.SetFont(true, 9)
		d.SetColor(100, 100, 100)
		d.Text(pdfdoc.Margin, d.Y, "REASON FOR CREDIT")
		d.Y += 14
		reasonLines := wrapText(cn.Reason, 90)
		for _, line := range reasonLines {
			d.Need(14, false)
			d.SetFont(false, 10)
			d.SetColor(40, 40, 40)
			d.Text(pdfdoc.Margin, d.Y, line)
			d.Y += 14
		}
		d.Y += 6
	}

	// descLines is a line's description as it prints.
	descLines := func(item domain.CreditNoteLineItem) []string {
		d.SetFont(false, 9)
		return d.Wrap(item.Description, descW)
	}
	// rowHeight is the height a row of n description lines needs on one
	// page. A row taller than a continued page holds under its table
	// header cannot stay on one page, so it needs only its first line's
	// room: it starts where it is and breaks between its lines.
	rowHeight := func(n int) float64 {
		h := 18 + float64(n-1)*descLineH
		if h > pdfdoc.BottomLimit-(pdfdoc.Margin+20+22) {
			return 18
		}
		return h
	}

	// Header row, kept with the first line item.
	firstRow := 18.0
	if len(lineItems) > 0 {
		firstRow = rowHeight(len(descLines(lineItems[0])))
	}
	d.Need(22+firstRow, false)
	d.TableHeader()

	for _, item := range lineItems {
		lines := descLines(item)
		d.Need(rowHeight(len(lines)), true)
		d.SetFont(false, 9)
		d.SetColor(40, 40, 40)
		d.Text(colX[0], d.Y, lines[0])
		d.RightAlign(colX[1], d.Y, colX[2]-colX[1], pdfdoc.FormatNumber(item.Quantity))
		d.RightAlign(colX[2], d.Y, colX[3]-colX[2], pdfdoc.FormatCents(symbol, item.UnitAmountCents))
		d.RightAlign(colX[3], d.Y, colEnd-colX[3], pdfdoc.FormatCents(symbol, item.AmountCents))
		for _, line := range lines[1:] {
			// Only a row taller than a page reaches the foot of one here.
			if d.Y+descLineH+18 > pdfdoc.BottomLimit {
				d.NewPage(true)
				d.SetFont(false, 9)
				d.SetColor(40, 40, 40)
			} else {
				d.Y += descLineH
			}
			d.Text(colX[0], d.Y, line)
		}
		d.Y += 18
	}

	// ── Totals ──
	// Amounts right-align with the Amount column. A label stops totalsGap
	// short of its amount and wraps onto more lines when longer, so no
	// amount runs into its label however large (#1178).
	totalsX := 340.0
	totalsEnd := colEnd
	const totalsGap = 12.0

	totalsRow := func(label string, amount string, bold bool, labelR, labelG, labelB, valR, valG, valB uint8) {
		d.SetFont(bold, 10)
		vw, _ := pdf.MeasureTextWidth(amount)
		lines := d.Wrap(label, totalsEnd-totalsGap-vw-totalsX)
		d.SetColor(labelR, labelG, labelB)
		for i, line := range lines {
			d.Text(totalsX, d.Y+float64(i)*13, line)
		}
		d.SetColor(valR, valG, valB)
		d.RightAlign(totalsX, d.Y, totalsEnd-totalsX, amount)
		d.Y += 16 + float64(len(lines)-1)*13
	}

	// Line amounts above are GROSS (tax-inclusive — ADR-048 anchors the
	// reversal on the gross the customer paid), so they sum to Credit Total,
	// not to this net figure. "Subtotal" implied sum-of-lines and made the
	// document look like it didn't add up ($110.00 line vs $100.00
	// "Subtotal"); label the net row for what it is instead — and only
	// render it when there IS tax to exclude (or a reverse-charge row to
	// explain). On a zero-tax CN net == gross, and printing the same figure
	// twice ("Total excluding tax" then "Credit Total") reads as a bug.
	//
	// Everything below the table (totals, settlement, legend, footer) goes
	// on one page. It is at most about 15 short rows, so it always fits.
	d.Keep(func() {
		d.Y += 4
		pdf.SetLineWidth(0.5)
		pdf.SetStrokeColor(200, 200, 200)
		d.HLine(pdfdoc.Margin, pdfdoc.Margin+pdfdoc.ContentW, d.Y)
		d.Y += 8

		if cn.TaxAmountCents > 0 || orig.ReverseCharge {
			totalsRow("Total excluding tax", pdfdoc.FormatCents(symbol, cn.SubtotalCents), false, 80, 80, 80, 40, 40, 40)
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
			totalsRow(taxLabel, pdfdoc.FormatCents(symbol, cn.TaxAmountCents), false, 80, 80, 80, 40, 40, 40)
		} else if orig.ReverseCharge {
			// Even with zero-amount tax, surface the reverse-charge row so
			// the CN reads as a deliberate treatment, not a bug.
			totalsRow("Tax (reverse charge)", pdfdoc.FormatCents(symbol, 0), false, 80, 80, 80, 120, 120, 120)
		}

		pdf.SetStrokeColor(220, 220, 220)
		d.HLine(totalsX, totalsEnd, d.Y-4)
		d.Y += 2
		totalsRow("Credit Total", pdfdoc.FormatCents(symbol, cn.TotalCents), true, 30, 30, 30, 30, 30, 30)

		// ── Refund destination ──
		// Tells the reader where the money went. Three cases map to the three
		// ways a CN settled (a note issued before credit notes stopped
		// adding to the balance or lowering an unpaid invoice may show the
		// last two):
		//   - refund_amount > 0:  Stripe refund back to the original payment
		//   - credit_amount > 0:  Added to the customer's prepaid balance
		//   - both zero:          Applied to an unpaid invoice's amount_due
		d.Y += 8
		d.SetFont(true, 9)
		d.SetColor(100, 100, 100)
		d.Text(pdfdoc.Margin, d.Y, "SETTLEMENT")
		d.Y += 14
		d.SetFont(false, 9)
		d.SetColor(60, 60, 60)
		for _, line := range settlementLines(cn, symbol) {
			d.Text(pdfdoc.Margin, d.Y, line)
			d.Y += 12
		}

		// ── Compliance legend ──
		// Mirrors the invoice's legend so the two documents carry matching
		// disclosures. Required for reverse-charge and exempt treatments; any
		// mismatch between the invoice and its credit note flags a compliance
		// error on the buyer's side.
		if orig.ReverseCharge || orig.ExemptReason != "" {
			d.Y += 8
			d.SetFont(true, 8)
			d.SetColor(80, 80, 80)
			if orig.ReverseCharge {
				d.Text(pdfdoc.Margin, d.Y, "Reverse charge — VAT to be accounted for by the recipient.")
				d.Y += 12
			}
			if orig.ExemptReason != "" {
				d.SetFont(false, 8)
				d.SetColor(100, 100, 100)
				d.Text(pdfdoc.Margin, d.Y, "Tax-exempt: "+orig.ExemptReason)
				d.Y += 12
			}
		}

		// ── Footer ──
		d.Y += 16
		d.SetFont(false, 9)
		d.SetColor(120, 120, 120)
		switch cn.Status {
		case domain.CreditNoteVoided:
			voidDate := "N/A"
			if cn.VoidedAt != nil {
				voidDate = cn.VoidedAt.In(docLoc).Format("January 2, 2006")
			}
			d.SetColor(200, 80, 80)
			d.Text(pdfdoc.Margin, d.Y, fmt.Sprintf("This credit note was voided on %s.", voidDate))
		default:
			d.Text(pdfdoc.Margin, d.Y, "This credit note reduces the taxable supply originally invoiced above. Retain for your records.")
		}

		if url := strings.TrimSpace(company.SupportURL); url != "" {
			d.SetFont(false, 8)
			d.SetColor(120, 120, 120)
			d.Y += 6
			for _, line := range d.Wrap("Need help? "+url, pdfdoc.ContentW) {
				d.Y += 11
				d.Text(pdfdoc.Margin, d.Y, line)
			}
		}

		d.Y += 24
		d.SetFont(false, 7)
		d.SetColor(170, 170, 170)
		generated := time.Now().UTC() //nolint:forbidigo // wall-clock: the footer says when the file was made, not a credit note date
		footer := fmt.Sprintf("Generated on %s  |  %s", generated.Format("Jan 2, 2006 15:04 UTC"), cn.ID)
		fw, _ := pdf.MeasureTextWidth(footer)
		d.Text((pdfdoc.PageW-fw)/2, d.Y, footer)
		d.Y += 10 // the 7pt line's height, so Keep measures the whole footer
	})

	return d.Finish()
}

// settlementLines describes where the credited amount went, one line per
// NONZERO channel — composed, not first-match: the old early-return shape
// made a mixed CN describe only its card leg (the credit/out-of-band money
// silently unexplained), and an out-of-band-only CN fell through to the
// "applied to reduce the amount due" fallback — false, since out-of-band
// means the money was handled entirely outside Hardcount and the invoice's
// amount due was never touched. The fallback is now reachable only by a
// true adjustment CN (all three channels zero). Refund copy stays explicit
// about status so a failed leg never reads as settled.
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
			// none, and unknown (#965): the refund is either made or still to
			// be made by Retry refund, so the customer reads "scheduled".
			lines = append(lines, fmt.Sprintf("Refund of %s scheduled to the original payment method.", pdfdoc.FormatCents(symbol, cn.RefundAmountCents)))
		}
	}
	if cn.CreditAmountCents > 0 {
		// The credit is in the invoice's currency and pays only usage
		// invoices in it (ADR-129, ADR-088), so the line names the currency.
		ccy := strings.ToUpper(cn.Currency)
		lines = append(lines, fmt.Sprintf("%s added to your %s credit balance. Applied automatically to future usage invoices in %s.", pdfdoc.FormatCents(symbol, cn.CreditAmountCents), ccy, ccy))
	}
	if cn.OutOfBandAmountCents > 0 {
		lines = append(lines, fmt.Sprintf("%s returned to you another way, outside this billing system.", pdfdoc.FormatCents(symbol, cn.OutOfBandAmountCents)))
	}
	if len(lines) > 0 {
		return lines
	}
	return []string{fmt.Sprintf("%s applied to reduce the amount due on the original invoice.", pdfdoc.FormatCents(symbol, cn.TotalCents))}
}

// wrapText splits a string into lines of at most maxChars runes, breaking
// on whitespace when possible. Used for the reason block so long
// free-text explanations don't run off the page.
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
