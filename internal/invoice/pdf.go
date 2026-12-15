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
	// The currency symbol is resolved per render, never kept in package
	// state, so concurrent renders in different currencies cannot mix
	// symbols.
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

	// ── Header ──
	// The seller block prints only what the tenant entered: an unset company
	// name prints no name, and the dashboard warns the operator to fill in
	// Settings → Business details.
	header := pdfdoc.Header{Label: "INVOICE", SellerName: sellerName(company...)}
	if len(company) > 0 {
		c := company[0]
		header.AddressLines = pdfdoc.AddressLines(c.AddressLine1, c.AddressLine2, c.City, c.State, c.PostalCode, c.Country)
		header.Contact = pdfdoc.Contact(c.Email, c.Phone)
		// The supplier's tax ID: mandatory on Indian B2B invoices (Rule 46,
		// CGST Rules) and expected on EU and AU invoices.
		if strings.TrimSpace(c.TaxID) != "" {
			header.TaxIDLine = supplierTaxIDLabel(c.TaxIDType) + ": " + c.TaxID
		}
		if r, g, b, ok := parseBrandColor(c.BrandColor); ok {
			header.Brand = &[3]uint8{r, g, b}
		}
	}
	d.DrawHeader(header)

	// ── Invoice details (left) + bill-to (right) ──
	// Civil dates render in the invoice's own billing timezone (ADR-077),
	// UTC for legacy and ad-hoc invoices, never the process zone: a non-UTC
	// deployment would otherwise print a day-shifted date (ADR-075 audit).
	docLoc := domain.LoadLocationOrUTC(inv.BillingTimezone)
	var rows [][2]string
	// An unpaid top-up has no number until its payment issues it.
	if inv.InvoiceNumber != "" {
		rows = append(rows, [2]string{"Number", inv.InvoiceNumber})
	}
	rows = append(rows, issueDateRows(inv, docLoc)...)
	// The inclusive period ("Jun 1 – Jun 30") from
	// domain.FormatInclusivePeriod, carried on inv.BillingPeriodDisplay so
	// every PDF and the dashboard print the same string (ADR-058). Every
	// caller reads the invoice through Service, whose read decorator sets
	// it; it is empty on an invoice with no period, which has no row.
	if inv.BillingPeriodDisplay != "" {
		rows = append(rows, [2]string{"Period", inv.BillingPeriodDisplay})
	}
	rows = append(rows, [2]string{"Currency", strings.ToUpper(inv.Currency)})

	buyer := pdfdoc.BillToColumn{
		Name:    billTo.Name,
		Address: pdfdoc.AddressLines(billTo.AddressLine1, billTo.AddressLine2, billTo.City, billTo.State, billTo.PostalCode, billTo.Country),
	}
	if id := buyerTaxID(inv, billTo); id != "" {
		// The same plain label the credit note uses: the buyer supplies the
		// ID, and a label guessed from their country could be wrong.
		buyer.Lines = append(buyer.Lines, pdfdoc.BillToLine{Text: "Tax ID: " + id})
	}
	if billTo.Email != "" {
		buyer.Lines = append(buyer.Lines, pdfdoc.BillToLine{Text: billTo.Email, Small: true})
	}
	d.DrawDetailsAndBillTo(pdfdoc.Details{Title: "INVOICE DETAILS", ValueX: 70, Rows: rows}, buyer)

	// ── Line items table ──
	tableRows := make([]pdfdoc.Row, len(lineItems))
	for i, item := range lineItems {
		// Token lines quote per 1M on every provider rate card, as the
		// dashboard does (domain.MeterUnitDisplayScale), so the PDF, the
		// hosted page and the operator UI read the same number.
		unitPrice := formatRate(item.DisplayUnitAmountDecimal())
		if shift, per := domain.MeterUnitDisplayScale(item.MeterUnit); shift > 0 {
			// "/ 1M", not "/ 1M tokens": the unit word is in the description,
			// and the long form runs out of the column into Qty.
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

	// ── Totals ──
	green := [3]uint8{0, 128, 80}
	dark := [3]uint8{30, 30, 30}
	amountDue := pdfdoc.Style{Bold: true, Size: 12, H: 20, Label: dark, Value: dark}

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

			// Per-jurisdiction breakdown. Rendered indented under the aggregate
			// Tax row when lines span multiple jurisdictions (EU cross-state,
			// India CGST+SGST, US state+local). Single-jurisdiction invoices
			// skip this — the aggregate row already tells the whole story.
			jurisdictionAgg := aggregateTaxByJurisdiction(lineItems)
			if len(jurisdictionAgg) > 1 {
				gray := [3]uint8{120, 120, 120}
				for _, row := range jurisdictionAgg {
					d.TotalsLine(pdfdoc.TotalsX+12, row.label, formatCents(row.amount), pdfdoc.Style{Size: 8, H: 12, Label: gray, Value: gray})
				}
				d.Y += 4
			}
		} else if inv.TaxReverseCharge {
			// Even with zero-amount tax, surface the reverse-charge row so the
			// invoice reads as a deliberate tax treatment rather than a bug.
			d.TotalsLine(pdfdoc.TotalsX, "Tax (reverse charge)", formatCents(0), pdfdoc.Style{Size: 10, H: 16, Label: [3]uint8{80, 80, 80}, Value: [3]uint8{120, 120, 120}})
		}

		d.DrawTotal("Total", formatCents(inv.TotalAmountCents))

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
					d.TotalsLine(pdfdoc.Margin, fmt.Sprintf("%s - %s", cn.Number, reason), formatCents(cn.Amount), pdfdoc.Style{Size: 8, H: 11, Label: gray, Value: gray})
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
		legend := pdfdoc.Legend{ExemptReason: inv.TaxExemptReason}
		if inv.TaxReverseCharge {
			var supplier CompanyInfo
			if len(company) > 0 {
				supplier = company[0]
			}
			legend.ReverseCharge = reverseChargeLegend(inv, supplier, billTo, lineItems)
		}
		if exemption := exemptionLegend(lineItems); exemption != "" {
			legend.Exemptions = strings.Split(exemption, "\n")
		}
		d.DrawLegend(legend)

		// ── Footer ──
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
		default:
			footer.Status = paymentTermsLine(inv.Status, inv.NetPaymentTermDays)
		}
		// The tenant's footer (payment details, legal text) and support link.
		if len(company) > 0 {
			footer.Text = strings.TrimSpace(company[0].Footer)
			footer.SupportURL = strings.TrimSpace(company[0].SupportURL)
		}
		d.DrawFooter(footer)
	})

	return d.Finish()
}

// watermarkFor is the large background word a document carries: VOID on a
// voided invoice, DRAFT on one not yet issued, none otherwise. A draft is
// a preview the customer does not owe on: the mark keeps a downloaded one
// from reading as an issued invoice.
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
//
// A voided invoice without the issue copy (BillToSnapshot) was voided as a
// draft, so it prints that in place of both dates: a draft has IssuedAt and
// DueAt from the moment it is made. The copy is the one stored fact that an
// invoice was issued; one issued before migration 0177 has none either.
func issueDateRows(inv domain.Invoice, loc *time.Location) [][2]string {
	if inv.Status == domain.InvoiceVoided && inv.BillToSnapshot == nil {
		return [][2]string{{"Status", "Voided before it was issued"}}
	}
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
