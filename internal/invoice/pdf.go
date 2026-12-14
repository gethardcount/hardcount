package invoice

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
)

// CompanyInfo holds tenant company details for the PDF header.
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
	// BrandColor is a 7-char hex string (#rrggbb) applied to the company
	// name and a thin accent bar between header and body. Empty falls back
	// to the neutral palette — the exact palette existing PDFs used before
	// this field was introduced.
	BrandColor string
	// TaxID is the SUPPLIER's tax identifier printed in the invoice header
	// (GSTIN, EU VAT, ABN, etc.). Mandatory on Indian B2B invoices under
	// Rule 46 of the CGST Rules; widely expected on EU/AU invoices too.
	// Empty = no header line rendered (legacy behaviour preserved).
	TaxID string
	// SupportURL is the tenant's support link, printed at the foot of the
	// invoice. Branding: always the current setting (ADR-109).
	SupportURL string
	// Footer is the footer text the invoice prints under its totals: the
	// copy taken when it was issued, or the current setting on a draft
	// (BuildPDFContext).
	Footer string
	// TaxIDType is the canonical kind of TaxID: "gstin" / "in_gst" /
	// "in_gstin" for India, "vat" / "eu_vat" for EU, "abn" / "au_abn" for
	// Australia. Drives both the header label ("GSTIN: ..." vs "VAT: ...")
	// and the reverse-charge legend wording. Unknown/empty values fall back
	// to a generic "Tax ID:" label.
	TaxIDType string
}

// SupplierTaxIDTypeFromCountry infers a TaxIDType from the supplier's
// registered country when settings doesn't store the type explicitly. Used
// by handlers that build CompanyInfo from TenantSettings (which currently
// carries TaxID without a separate kind column). Returns the empty string
// for countries we don't have an opinion on — the PDF then prints a
// generic "Tax ID:" label rather than misrepresenting the scheme.
//
// Mapping is intentionally narrow: only India, Australia, and the EU/UK
// have unambiguous single-scheme codes. Multi-scheme countries (US: EIN
// vs SSN vs state IDs) require an explicit type from the operator and are
// left unmapped here.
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

// supplierTaxIDLabel maps a TaxIDType to the in-PDF label prefix. Unknown or
// empty kinds fall back to a generic "Tax ID" so the value still appears on
// the invoice without misrepresenting the scheme.
func supplierTaxIDLabel(taxIDType string) string {
	switch strings.ToLower(strings.TrimSpace(taxIDType)) {
	case "gstin", "in_gst", "in_gstin":
		return "GSTIN"
	case "vat", "eu_vat":
		return "VAT"
	case "abn", "au_abn":
		return "ABN"
	default:
		return "Tax ID"
	}
}

// reverseChargeLegend resolves the statutory disclosure text for a
// reverse-charge invoice. India GST (Rule 46(p), CGST §9(3)/9(4)) and EU
// VAT (Art. 196 of the VAT Directive) carry materially different mandated
// wording, so the legend branches on jurisdiction. Pure helper —
// unit-testable without rendering a PDF.
func reverseChargeLegend(inv domain.Invoice, supplier CompanyInfo, billTo BillToInfo, lineItems []domain.InvoiceLineItem) string {
	indian := isIndianContext(supplier, billTo.Country) ||
		lineItemsAreIndian(lineItems) ||
		strings.EqualFold(strings.TrimSpace(inv.TaxCountry), "IN")
	if indian {
		return "Tax payable on reverse charge basis: YES — recipient is liable to pay GST under section 9(3)/9(4) of the CGST Act."
	}
	return "Reverse charge — VAT to be accounted for by the recipient."
}

// lineItemsAreIndian reports whether any line item carries an Indian
// tax jurisdiction code. The tax engine stamps line-item TaxJurisdiction
// like "IN-MH" (state-coded) or "IN" — used as a fallback signal when
// neither supplier nor billing-country tells us the legend should be
// India-flavoured.
func lineItemsAreIndian(lineItems []domain.InvoiceLineItem) bool {
	for _, li := range lineItems {
		j := strings.ToUpper(strings.TrimSpace(li.TaxJurisdiction))
		if j == "IN" || strings.HasPrefix(j, "IN-") {
			return true
		}
	}
	return false
}

// isIndianContext returns true when the invoice is plausibly an Indian tax
// invoice — supplier registered in India, supplier carrying a GSTIN, or
// recipient billed to India. Drives the reverse-charge legend wording so
// Indian invoices use GST terminology and EU/other invoices keep the VAT
// Directive language they had before.
func isIndianContext(company CompanyInfo, customerCountry string) bool {
	if strings.EqualFold(company.Country, "IN") || strings.EqualFold(company.Country, "India") {
		return true
	}
	t := strings.ToLower(strings.TrimSpace(company.TaxIDType))
	if t == "gstin" || t == "in_gst" || t == "in_gstin" {
		return true
	}
	if strings.EqualFold(customerCountry, "IN") || strings.EqualFold(customerCountry, "India") {
		return true
	}
	return false
}

// parseBrandColor converts a #rrggbb string to RGB. Returns ok=false for
// anything malformed so callers can cleanly fall back to the default palette.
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

// CreditNoteInfo holds credit note data for the totals section.
type CreditNoteInfo struct {
	Number               string
	Reason               string
	Amount               int64
	RefundAmountCents    int64
	CreditAmountCents    int64
	OutOfBandAmountCents int64
	// TaxAmountCents is the note's tax, fixed when it was issued. Rendered
	// as a sub-fact under the CN row when > 0.
	TaxAmountCents int64
	RefundStatus   string
}

// cnChannelDescription builds the per-channel breakdown line for a
// post-payment credit note in the REFUNDS AND CREDITS section.
//
// A mixed-allocation CN reaches that list via its settled credit /
// out-of-band leg, so its card leg can be present in ANY refund state —
// a non-succeeded leg is annotated rather than printed bare, because
// "1,000.00 to card" on a customer-visible document asserts cash moved
// when refund_status says it didn't. Same rule as the dashboard
// waterfall's channelDescription; keep the two in step.
//
// ASCII-safe on purpose: the embedded Noto Sans subset covers Latin +
// currency symbols but NOT arrows (→, ↳), so the dashboard's arrow
// styling would render as missing-glyph boxes here.
func cnChannelDescription(cn CreditNoteInfo, symbol string) string {
	var channels []string
	if cn.RefundAmountCents > 0 {
		note := ""
		switch cn.RefundStatus {
		case string(domain.RefundSucceeded):
			// settled — no annotation
		case string(domain.RefundFailed):
			note = " (refund failed)"
		default:
			// pending, unknown (#965), or empty on legacy rows: not settled.
			// A customer document says "pending" for unknown on purpose:
			// the refund is either made or still to be made by the retry.
			note = " (refund pending)"
		}
		channels = append(channels, pdfdoc.FormatCents(symbol, cn.RefundAmountCents)+" to card"+note)
	}
	if cn.CreditAmountCents > 0 {
		channels = append(channels, pdfdoc.FormatCents(symbol, cn.CreditAmountCents)+" to credit")
	}
	if cn.OutOfBandAmountCents > 0 {
		channels = append(channels, pdfdoc.FormatCents(symbol, cn.OutOfBandAmountCents)+" returned another way")
	}
	return strings.Join(channels, " | ")
}

// BillToInfo holds the customer's billing address for the PDF.
type BillToInfo struct {
	Name         string
	Email        string
	AddressLine1 string
	AddressLine2 string
	City         string
	State        string
	PostalCode   string
	Country      string
	// TaxID is the buyer's VAT/GSTIN/ABN registration. Required on
	// legally compliant B2B invoices (EU VAT Directive Art. 226, India
	// GST) — the credit-note PDF already carried it; invoices drifted
	// without it.
	TaxID string
}

// buyerTaxID is the buyer's tax registration to print in the bill-to block.
// The invoice's own tax_id wins: it is the ID tax was calculated with, and it
// is frozen once the invoice leaves draft. Otherwise billTo.TaxID, which
// BuildPDFContext fills from the issued copy (ADR-109) on an issued invoice,
// or from the live profile on a draft or a pre-copy invoice. The copy took
// the same tax_id at issue, so the two sources cannot disagree.
func buyerTaxID(inv domain.Invoice, billTo BillToInfo) string {
	if id := strings.TrimSpace(inv.TaxID); id != "" {
		return id
	}
	return strings.TrimSpace(billTo.TaxID)
}

func RenderPDF(ctx context.Context, inv domain.Invoice, lineItems []domain.InvoiceLineItem, billTo BillToInfo, creditNotes []CreditNoteInfo, company ...CompanyInfo) ([]byte, error) {
	// Currency symbol is LOCAL to this render. It was a package-level
	// var mutated at the top of every call — two concurrent renders
	// (email + download, two operators, hosted + dashboard) with
	// different currencies raced, and an invoice could print with the
	// OTHER render's symbol on every money field. The shadowing
	// closures below keep the 19 call sites unchanged.
	symbol := pdfdoc.CurrencySymbol(inv.Currency)
	formatCents := func(c int64) string { return pdfdoc.FormatCents(symbol, c) }
	formatRate := func(v decimal.Decimal) string { return formatRateIn(symbol, v) }

	// Every page after the first opens with "Invoice <number> (continued)".
	continued := "Invoice"
	if inv.InvoiceNumber != "" {
		continued += " " + inv.InvoiceNumber
	}
	continued += " (continued)"
	d, err := pdfdoc.New(watermarkFor(inv.Status), continued)
	if err != nil {
		return nil, err
	}
	pdf := d.PDF()

	// ── Header ──
	// The seller block prints only what the tenant entered. It used to fall
	// back to "Velox" (the old product name), which put a made-up seller on a customer document; an
	// unset company name now prints no name at all, and the dashboard warns
	// the operator to fill in Settings → Business details.
	companyName := sellerName(company...)
	var companyAddrLines []string
	companyContact := ""
	var brandR, brandG, brandB uint8
	brandSet := false
	if len(company) > 0 {
		c := company[0]
		if c.AddressLine1 != "" {
			companyAddrLines = append(companyAddrLines, c.AddressLine1)
		}
		if c.AddressLine2 != "" {
			companyAddrLines = append(companyAddrLines, c.AddressLine2)
		}
		if cityLine := pdfdoc.CityStatePostal(c.City, c.State, c.PostalCode); cityLine != "" {
			companyAddrLines = append(companyAddrLines, cityLine)
		}
		if c.Country != "" {
			companyAddrLines = append(companyAddrLines, c.Country)
		}
		parts := []string{}
		if c.Email != "" {
			parts = append(parts, c.Email)
		}
		if c.Phone != "" {
			parts = append(parts, c.Phone)
		}
		if len(parts) > 0 {
			companyContact = strings.Join(parts, "  |  ")
		}
		if r, g, b, ok := parseBrandColor(c.BrandColor); ok {
			brandR, brandG, brandB = r, g, b
			brandSet = true
		}
	}

	d.SetFont(true, 18)
	if brandSet {
		d.SetColor(brandR, brandG, brandB)
	} else {
		d.SetColor(30, 30, 30)
	}
	if companyName != "" {
		d.Text(pdfdoc.Margin, d.Y, companyName)
	}

	d.SetFont(true, 18)
	d.SetColor(100, 100, 100)
	d.RightAlign(pdfdoc.Margin, d.Y, pdfdoc.ContentW, "INVOICE")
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

	// Supplier tax ID line. Mandatory header field on Indian B2B invoices
	// (Rule 46, CGST Rules) and widely expected on EU/AU invoices too.
	// Rendered in the same muted style as contact info so it reads as
	// header metadata, not a primary visual element.
	if len(company) > 0 && strings.TrimSpace(company[0].TaxID) != "" {
		d.SetFont(false, 8)
		d.SetColor(120, 120, 120)
		d.Text(pdfdoc.Margin, d.Y, supplierTaxIDLabel(company[0].TaxIDType)+": "+company[0].TaxID)
		d.Y += 11
	}

	// Thin accent bar under the header — visible branding without overwhelming
	// the document. Skipped when no brand color is set so existing tenants'
	// PDFs are byte-identical to their pre-0046 output.
	if brandSet {
		d.Y += 8
		pdf.SetFillColor(brandR, brandG, brandB)
		pdf.RectFromUpperLeftWithStyle(pdfdoc.Margin, d.Y, pdfdoc.ContentW, 2, "F")
		d.Y += 8
	} else {
		d.Y += 16
	}

	// ── Invoice Details (left) + Bill To (right) ──
	detailStartY := d.Y

	d.SetFont(true, 9)
	d.SetColor(100, 100, 100)
	d.Text(pdfdoc.Margin, d.Y, "INVOICE DETAILS")
	d.Y += 14

	detailRow := func(label, value string) {
		d.SetFont(false, 9)
		d.SetColor(100, 100, 100)
		d.Text(pdfdoc.Margin, d.Y, label)
		d.SetColor(40, 40, 40)
		d.Text(pdfdoc.Margin+70, d.Y, value)
		d.Y += 14
	}

	// Civil dates render in the invoice's own denormalized billing timezone (ADR-077),
	// falling back to UTC for legacy/ad-hoc invoices — NOT the raw process zone.
	// The document's Period row already uses this zone; the Issued/Due/Paid/Void
	// dates must match, or a non-UTC deployment prints a day-shifted calendar
	// date on a customer-retained financial document (ADR-075 audit).
	docLoc := domain.LoadLocationOrUTC(inv.BillingTimezone)

	// An unpaid top-up has no number until its payment issues it.
	if inv.InvoiceNumber != "" {
		detailRow("Number", inv.InvoiceNumber)
	}
	for _, row := range issueDateRows(inv, docLoc) {
		detailRow(row[0], row[1])
	}
	// Inclusive last-day period ("Jun 1 – Jun 30"), authored once via
	// domain.FormatInclusivePeriod (ADR-058 follow-up) and carried on
	// inv.BillingPeriodDisplay so every PDF (including the hosted page's and
	// portal's PDF downloads) and the dashboard show the identical string. The
	// hosted invoice page itself has no Period row. Empty for one-off /
	// no-period invoices → omit the row. Every caller reads the invoice
	// through Service, whose read decorator sets the field.
	if inv.BillingPeriodDisplay != "" {
		detailRow("Period", inv.BillingPeriodDisplay)
	}
	detailRow("Currency", strings.ToUpper(inv.Currency))

	leftBottom := d.Y

	// Bill To (right column)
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
	if id := buyerTaxID(inv, billTo); id != "" {
		// Buyer registration — same plain label the credit-note PDF
		// uses (the buyer supplies the id; guessing a jurisdiction
		// label from their country risks mislabeling it).
		d.Text(rightX, by, "Tax ID: "+id)
		by += 12
	}
	if billTo.Email != "" {
		d.SetFont(false, 8)
		d.SetColor(100, 100, 100)
		d.Text(rightX, by, billTo.Email)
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
	// descLineH to its row.
	descW := colX[1] - colX[0] - 8
	const descLineH = 12.0

	// descLines is a line item's description as it prints.
	descLines := func(item domain.InvoiceLineItem) []string {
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

	// Line items
	for _, item := range lineItems {
		lines := descLines(item)
		d.Need(rowHeight(len(lines)), true)
		d.SetFont(false, 9)
		d.SetColor(40, 40, 40)
		d.Text(colX[0], d.Y, lines[0])
		d.RightAlign(colX[1], d.Y, colX[2]-colX[1], formatQuantity(item))
		// Token lines quote per 1M on every provider rate card — mirror the
		// dashboard's convention (domain.MeterUnitDisplayScale) so the PDF,
		// the hosted page, and the operator UI all read the same number.
		unitPrice := formatRate(item.DisplayUnitAmountDecimal())
		if shift, per := domain.MeterUnitDisplayScale(item.MeterUnit); shift > 0 {
			// Compact label ("/ 1M", not "/ 1M tokens"): the unit word is
			// already in the description, and the full form overflows the
			// unit-price column into Qty on wide rows (seen on render).
			unitPrice = formatRate(item.DisplayUnitAmountDecimal().Shift(shift)) + " / " + strings.Fields(per)[0]
		}
		d.RightAlign(colX[2], d.Y, colX[3]-colX[2], unitPrice)
		d.RightAlign(colX[3], d.Y, colEnd-colX[3], formatCents(item.AmountCents))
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
	// Amounts right-align with the Amount column. A label starts at x and
	// stops totalsGap short of its amount, wrapping onto more lines when
	// longer, so no amount runs into its label however large (#1178).
	totalsX := 340.0
	totalsEnd := colEnd
	const totalsGap = 12.0

	// totalsLine draws one row of the totals block in the given font and
	// colors. y moves down rowH, and size+3 more for each extra label line.
	totalsLine := func(x float64, label, value string, bold bool, size int, rowH float64, labelRGB, valueRGB [3]uint8) {
		d.SetFont(bold, size)
		vw, _ := pdf.MeasureTextWidth(value)
		lines := d.Wrap(label, totalsEnd-totalsGap-vw-x)
		lineH := float64(size + 3)
		h := rowH + float64(len(lines)-1)*lineH
		d.Need(h, false)
		d.SetFont(bold, size) // a new page sets its own font
		d.SetColor(labelRGB[0], labelRGB[1], labelRGB[2])
		for i, line := range lines {
			d.Text(x, d.Y+float64(i)*lineH, line)
		}
		d.SetColor(valueRGB[0], valueRGB[1], valueRGB[2])
		d.RightAlign(x, d.Y, totalsEnd-x, value)
		d.Y += h
	}
	totalsRow := func(label string, amount string, bold bool, labelR, labelG, labelB, valR, valG, valB uint8) {
		totalsLine(totalsX, label, amount, bold, 10, 16, [3]uint8{labelR, labelG, labelB}, [3]uint8{valR, valG, valB})
	}
	green := [3]uint8{0, 128, 80}
	dark := [3]uint8{30, 30, 30}

	// Credit notes split by when they apply. A CN is "post-payment" if any
	// of the three channels is populated — refund-to-PM, credit-balance,
	// or out-of-band. Pre-payment CNs reduce the invoice subtotal
	// directly (unpaid-invoice path). Out-of-band-only CNs must NOT
	// be treated as pre-payment, otherwise they'd reduce the invoice
	// total even though the operator already handled the refund
	// externally.
	var prePaymentCNs, postPaymentCNs []CreditNoteInfo
	for _, cn := range creditNotes {
		if cn.RefundAmountCents > 0 || cn.CreditAmountCents > 0 || cn.OutOfBandAmountCents > 0 {
			postPaymentCNs = append(postPaymentCNs, cn)
			continue
		}
		prePaymentCNs = append(prePaymentCNs, cn)
	}

	// Everything below the table (totals, adjustments, legends, footer)
	// goes on the last page together, so Amount Due is never split from the
	// rows that make it up. Only a block taller than a page (dozens of
	// adjustments or tax rows) breaks inside, row by row.
	d.Keep(func() {
		// Separator
		d.Y += 4
		pdf.SetLineWidth(0.5)
		pdf.SetStrokeColor(200, 200, 200)
		d.HLine(pdfdoc.Margin, pdfdoc.Margin+pdfdoc.ContentW, d.Y)
		d.Y += 8

		totalsRow("Subtotal", formatCents(inv.SubtotalCents), false, 80, 80, 80, 40, 40, 40)

		if inv.DiscountCents > 0 {
			totalsRow("Discount", "-"+formatCents(inv.DiscountCents), false, 80, 80, 80, 40, 40, 40)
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
			totalsRow(taxLabel, formatCents(inv.TaxAmountCents), false, 80, 80, 80, 40, 40, 40)

			// Per-jurisdiction breakdown. Rendered indented under the aggregate
			// Tax row when lines span multiple jurisdictions (EU cross-state,
			// India CGST+SGST, US state+local). Single-jurisdiction invoices
			// skip this — the aggregate row already tells the whole story.
			jurisdictionAgg := aggregateTaxByJurisdiction(lineItems)
			if len(jurisdictionAgg) > 1 {
				gray := [3]uint8{120, 120, 120}
				for _, row := range jurisdictionAgg {
					totalsLine(totalsX+12, row.label, formatCents(row.amount), false, 8, 12, gray, gray)
				}
				d.Y += 4
			}

			// The buyer's tax ID is printed once, in the bill-to block (see
			// buyerTaxID). It used to be drawn here as well, 4pt below the tax
			// row's baseline at the same left edge, which put it on top of the
			// tax label (#164).
		} else if inv.TaxReverseCharge {
			// Even with zero-amount tax, surface the reverse-charge row so the
			// invoice reads as a deliberate tax treatment rather than a bug.
			totalsRow("Tax (reverse charge)", formatCents(0), false, 80, 80, 80, 120, 120, 120)
		}

		// Total line
		d.Need(18, false)
		pdf.SetStrokeColor(220, 220, 220)
		d.HLine(totalsX, totalsEnd, d.Y-4)
		d.Y += 2
		totalsRow("Total", formatCents(inv.TotalAmountCents), true, 30, 30, 30, 30, 30, 30)

		// Credit notes (pre-payment).
		for _, cn := range prePaymentCNs {
			label := cn.Number
			if cn.Reason != "" {
				r := []rune(cn.Reason)
				if len(r) > 20 {
					r = append(r[:17], []rune("...")...)
				}
				label += " - " + string(r)
			}
			totalsLine(totalsX, label, "-"+formatCents(cn.Amount), false, 8, 16, green, green)
		}

		if inv.Status == domain.InvoiceVoided {
			d.Need(24, false)
			pdf.SetStrokeColor(200, 200, 200)
			d.HLine(totalsX, totalsEnd, d.Y-4)
			d.Y += 4
			totalsLine(totalsX, "Amount Due", formatCents(0), true, 12, 20, dark, dark)
		} else {
			if inv.CreditsAppliedCents > 0 {
				totalsLine(totalsX, "Prepaid credits", "-"+formatCents(inv.CreditsAppliedCents), false, 9, 16, green, green)
			}

			if inv.AmountPaidCents > 0 {
				totalsRow("Amount Paid", "-"+formatCents(inv.AmountPaidCents), false, 80, 80, 80, 40, 40, 40)
			}

			d.Need(24, false)
			pdf.SetStrokeColor(200, 200, 200)
			d.HLine(totalsX, totalsEnd, d.Y-4)
			d.Y += 4
			totalsLine(totalsX, "Amount Due", formatCents(inv.AmountDueCents), true, 12, 20, dark, dark)
		}

		if inv.Status != domain.InvoiceVoided {
			// Post-payment credit notes, under "Refunds and credits": the
			// hosted invoice page's heading for the same notes
			// (hostedinvoice.toViewCreditNotes). A CN is "completed" when at least
			// one channel has settled — credit-balance and out-of-band
			// are immediate at issue time; the Stripe refund leg is
			// considered settled only on refund_status=succeeded so a
			// pending/failed refund doesn't render as if it landed.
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
			// Each adjustment stays on one page, and the heading stays with
			// the first.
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
					totalsLine(pdfdoc.Margin, fmt.Sprintf("%s - %s", cn.Number, reason), formatCents(cn.Amount), false, 8, 11, gray, gray)
					// Channel breakdown line — smaller, indented, matches
					// dashboard layout.
					d.SetFont(false, 7)
					d.SetColor(140, 140, 140)
					d.Text(pdfdoc.Margin+8, d.Y, channelDesc)
					d.Y += 10
					// The note's tax, and only that: how the operator
					// reported it to a tax provider is not the customer's
					// business. ASCII-safe, with no ↳: the Noto Sans subset
					// does not cover the Arrows block.
					if cn.TaxAmountCents > 0 {
						d.SetColor(160, 160, 160)
						d.Text(pdfdoc.Margin+12, d.Y, "Tax "+formatCents(cn.TaxAmountCents))
						d.Y += 10
					}
					d.Y += 2
				})
			}
		}

		// Tax treatment legend. Compliance-sensitive disclosure: reverse-charge
		// invoices must state who accounts for the tax, and exempt invoices
		// must carry the reason text (EU OSS, nonprofit certificate, etc.).
		// The per-line `taxability_reason` data persisted from Stripe Tax
		// (issue #4) lets us distinguish customer-exempt and product-exempt
		// lines from reverse-charge lines and append a separate legend; the
		// reverse-charge wording itself still comes from the calc-level
		// inv.TaxReverseCharge so issue #9's India/EU split is preserved
		// untouched.
		exemption := exemptionLegend(lineItems)
		if inv.TaxReverseCharge || inv.TaxExemptReason != "" || exemption != "" {
			d.Keep(func() {
				d.Y += 8
				d.SetFont(true, 8)
				d.SetColor(80, 80, 80)
				if inv.TaxReverseCharge {
					var supplier CompanyInfo
					if len(company) > 0 {
						supplier = company[0]
					}
					d.Text(pdfdoc.Margin, d.Y, reverseChargeLegend(inv, supplier, billTo, lineItems))
					d.Y += 12
				}
				if exemption != "" {
					// Small vertical gap above the per-line exemption legend when a
					// reverse-charge legend was just rendered, so the two read as
					// distinct disclosures rather than one wrapped paragraph.
					if inv.TaxReverseCharge {
						d.Y += 4
					}
					d.SetFont(false, 8)
					d.SetColor(100, 100, 100)
					for _, line := range strings.Split(exemption, "\n") {
						d.Text(pdfdoc.Margin, d.Y, line)
						d.Y += 12
					}
				}
				if inv.TaxExemptReason != "" {
					d.SetFont(false, 8)
					d.SetColor(100, 100, 100)
					d.Text(pdfdoc.Margin, d.Y, "Tax-exempt: "+inv.TaxExemptReason)
					d.Y += 12
				}
			})
		}

		// ── Footer ──
		// Kept on one page, after the totals.
		d.Keep(func() {
			d.Y += 16
			d.SetFont(false, 9)
			d.SetColor(120, 120, 120)
			if inv.Status == domain.InvoiceVoided {
				voidDate := "N/A"
				if inv.VoidedAt != nil {
					voidDate = inv.VoidedAt.In(docLoc).Format("January 2, 2006")
				}
				d.SetColor(200, 80, 80)
				d.Text(pdfdoc.Margin, d.Y, fmt.Sprintf("This invoice was voided on %s. No payment is due.", voidDate))
			} else if inv.Status == domain.InvoiceDraft {
				d.Text(pdfdoc.Margin, d.Y, "Draft preview. This invoice has not been issued and nothing is owed on it yet.")
			} else if inv.PaymentStatus == domain.PaymentSucceeded && inv.PaidAt != nil {
				d.Text(pdfdoc.Margin, d.Y, fmt.Sprintf("Paid on %s - Thank you!", inv.PaidAt.In(docLoc).Format("January 2, 2006")))
			} else {
				d.Text(pdfdoc.Margin, d.Y, paymentTermsLine(inv.Status, inv.NetPaymentTermDays))
			}

			if inv.Memo != "" {
				d.Y += 12
				d.SetFont(false, 9)
				d.SetColor(120, 120, 120)
				d.Text(pdfdoc.Margin, d.Y, inv.Memo)
			}

			// The tenant's footer (payment details, legal text) and support
			// link. Both may be long, so they wrap to the page width, and a
			// footer taller than the page breaks between its lines.
			var footerText, supportURL string
			if len(company) > 0 {
				footerText = strings.TrimSpace(company[0].Footer)
				supportURL = strings.TrimSpace(company[0].SupportURL)
			}
			d.SetFont(false, 8)
			d.SetColor(120, 120, 120)
			if footerText != "" {
				d.Y += 6
				for _, line := range d.Wrap(footerText, pdfdoc.ContentW) {
					d.Y += 11
					d.Need(11, false)
					d.Text(pdfdoc.Margin, d.Y, line)
				}
			}
			if supportURL != "" {
				d.Y += 6
				for _, line := range d.Wrap("Need help? "+supportURL, pdfdoc.ContentW) {
					d.Y += 11
					d.Need(11, false)
					d.Text(pdfdoc.Margin, d.Y, line)
				}
			}

			d.Y += 24
			d.Need(10, false)
			d.SetFont(false, 7)
			d.SetColor(170, 170, 170)
			generated := time.Now().UTC() //nolint:forbidigo // wall-clock: the footer says when the file was made, not an invoice date
			footer := fmt.Sprintf("Generated on %s  |  %s", generated.Format("Jan 2, 2006 15:04 UTC"), inv.ID)
			fw, _ := pdf.MeasureTextWidth(footer)
			d.Text((pdfdoc.PageW-fw)/2, d.Y, footer)
			d.Y += 10 // the 7pt line's height, so Keep measures the whole footer
		})
	})

	return d.Finish()
}

// watermarkFor is the large background word a document carries: VOID on a
// voided invoice, DRAFT on one not yet issued, none otherwise. A draft is
// a preview the customer does not owe on; without the mark a downloaded
// draft read as an issued invoice.
func watermarkFor(status domain.InvoiceStatus) string {
	switch status {
	case domain.InvoiceVoided:
		return "VOID"
	case domain.InvoiceDraft:
		return "DRAFT"
	}
	return ""
}

// sellerName is the seller name the PDF header prints: the tenant's company
// name, or "" when it is unset. Never a placeholder.
func sellerName(company ...CompanyInfo) string {
	if len(company) == 0 {
		return ""
	}
	return strings.TrimSpace(company[0].Name)
}

// issueDateRows are the date rows under "Number" in the details block. A
// draft has not been issued, so it prints "Draft — not issued" in place of
// an issue date. Its due row follows what finalize will do, the same rule
// the invoice page uses: an operator-composed draft gets its due date at
// finalize (Net N from then), so it prints the terms; an engine draft (a
// cycle invoice held as a draft) keeps the due date it was built with, so
// that date is printed. An engine draft with no due date prints the terms,
// as the page does (lib/invoiceDocument issueDates), rather than no due row.
func issueDateRows(inv domain.Invoice, loc *time.Location) [][2]string {
	if inv.Status == domain.InvoiceDraft {
		rows := [][2]string{{"Status", "Draft — not issued"}}
		if isOperatorComposed(inv) || inv.DueAt == nil {
			return append(rows, [2]string{"Due", draftDueTerms(inv.NetPaymentTermDays)})
		}
		return append(rows, [2]string{"Due Date", inv.DueAt.In(loc).Format("January 2, 2006")})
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

// draftDueTerms is the due row of a composed draft, worded as the invoice
// page words it.
func draftDueTerms(netDays int) string {
	if netDays == 0 {
		return "Due on receipt once finalized"
	}
	return fmt.Sprintf("Net %d from finalizing", netDays)
}

// formatRateIn renders a per-unit price carried as DECIMAL CENTS at full
// precision (e.g. 0.3 cents → "$0.003"), the Stripe unit_amount_decimal model
// — mirrors web-v2 formatRate. Unlike pdfdoc.FormatCents (whole cents) it never
// collapses a sub-cent rate to "$0.00"; it keeps a minimum of 2 fractional
// digits and trims trailing zeros beyond that. Only the per-unit column uses
// this; line amounts and totals stay whole cents. ADR-054.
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

// formatQuantity returns the line's quantity (ExactQuantity) for the Qty
// column: a whole number with thousands separators (1,500), a fraction as
// stored (1.5). A base-fee line shows its own quantity too, as on the
// dashboard and the hosted page, so its quantity × unit price is its amount.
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

// aggregateTaxByJurisdiction sums tax by (jurisdiction, rate_bp) across line
// items so the PDF can render a multi-row breakdown when the invoice spans
// more than one jurisdiction. Lines without a jurisdiction or without tax
// are ignored. Rows come in the order their key first appears. The
// sums are checked: when one does not fit int64 cents there is no breakdown
// (nil), and the PDF shows the invoice's tax total alone, never a wrapped row.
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

// paymentTermsLine is the footer line for an unpaid invoice. Net 0 reads "due
// on receipt", matching the dashboard's Terms label, not "within 0 days". A
// written-off invoice is past its terms and has no Pay button (ADR-110), so
// it asks the customer to contact the seller instead of naming a deadline. A
// top-up never prints it: it has no PDF until it is paid (DocumentRefusal).
func paymentTermsLine(status domain.InvoiceStatus, netDays int) string {
	if status == domain.InvoiceUncollectible {
		return "This invoice is closed for online payment. Please contact us to arrange payment."
	}
	if netDays == 0 {
		return "Payment due on receipt."
	}
	return fmt.Sprintf("Payment due within %d days of issue date.", netDays)
}
