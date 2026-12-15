package pdfdoc

import (
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// Header is the top of the first page: the seller on the left, the
// document's label on the right.
type Header struct {
	Label        string // "INVOICE", "CREDIT NOTE"
	SellerName   string // "" prints no name
	AddressLines []string
	Contact      string // email and phone on one line, or ""
	TaxIDLine    string // such as "VAT: IE1234567T", or ""
	// Brand colors the seller's name and adds a thin bar under the header;
	// nil for neither.
	Brand *[3]uint8
}

// DrawHeader draws h and moves Y below it.
func (d *Doc) DrawHeader(h Header) {
	d.SetFont(true, 18)
	if h.Brand != nil {
		d.SetColor(h.Brand[0], h.Brand[1], h.Brand[2])
	} else {
		d.SetColor(30, 30, 30)
	}
	if h.SellerName != "" {
		d.Text(Margin, d.Y, h.SellerName)
	}
	d.SetColor(100, 100, 100)
	d.rightAlign(Margin, d.Y, contentW, h.Label)
	d.Y += 24

	d.SetFont(false, 8)
	d.SetColor(100, 100, 100)
	for _, line := range h.AddressLines {
		d.Text(Margin, d.Y, line)
		d.Y += 11
	}
	d.SetColor(120, 120, 120)
	for _, line := range []string{h.Contact, h.TaxIDLine} {
		if line != "" {
			d.Text(Margin, d.Y, line)
			d.Y += 11
		}
	}
	if h.Brand != nil {
		d.Y += 8
		d.pdf.SetFillColor(h.Brand[0], h.Brand[1], h.Brand[2])
		d.pdf.RectFromUpperLeftWithStyle(Margin, d.Y, contentW, 2, "F")
		d.Y += 8
	} else {
		d.Y += 16
	}
}

// AddressLines returns an address as it prints: each part on its own line,
// city, state and postal code on one, empty parts left out.
func AddressLines(line1, line2, city, state, postal, country string) []string {
	var lines []string
	for _, l := range []string{line1, line2, CityStatePostal(city, state, postal), country} {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// Contact joins an email and a phone number into one line, or "" for
// neither.
func Contact(email, phone string) string {
	var parts []string
	for _, p := range []string{email, phone} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "  |  ")
}

// Details is the left column under the header: a title, then label and
// value rows.
type Details struct {
	Title  string      // such as "INVOICE DETAILS"
	ValueX float64     // where the values start, from the left margin
	Rows   [][2]string // label, value
}

// BillToColumn is the right column under the header.
type BillToColumn struct {
	Name    string
	Address []string
	// Lines follow the address, such as the email and tax ID, in each
	// document's own order.
	Lines []BillToLine
}

// BillToLine is a line of the bill-to column after the address. A small
// line prints in the email's smaller, lighter style.
type BillToLine struct {
	Text  string
	Small bool
}

// DrawDetailsAndBillTo draws det on the left and b on the right, both from
// the current Y, then moves Y below the taller column.
func (d *Doc) DrawDetailsAndBillTo(det Details, b BillToColumn) {
	top := d.Y
	d.SetFont(true, 9)
	d.SetColor(100, 100, 100)
	d.Text(Margin, d.Y, det.Title)
	d.Y += 14
	for _, row := range det.Rows {
		d.SetFont(false, 9)
		d.SetColor(100, 100, 100)
		d.Text(Margin, d.Y, row[0])
		d.SetColor(40, 40, 40)
		d.Text(Margin+det.ValueX, d.Y, row[1])
		d.Y += 14
	}

	const x = 340.0
	by := top
	d.SetFont(true, 9)
	d.SetColor(100, 100, 100)
	d.Text(x, by, "BILL TO")
	by += 14
	d.SetFont(true, 10)
	d.SetColor(40, 40, 40)
	d.Text(x, by, b.Name)
	by += 14
	d.SetFont(false, 9)
	d.SetColor(80, 80, 80)
	for _, line := range b.Address {
		d.Text(x, by, line)
		by += 12
	}
	for _, l := range b.Lines {
		if l.Small {
			d.SetFont(false, 8)
			d.SetColor(100, 100, 100)
		} else {
			d.SetFont(false, 9)
			d.SetColor(80, 80, 80)
		}
		d.Text(x, by, l.Text)
		by += 12
	}

	d.Y = max(d.Y, by) + 16
}

// Row is one line of the line table as it prints.
type Row struct {
	Description, Qty, UnitPrice, Amount string
}

// DrawLineTable draws the table's header and rows. The header stays with
// the first row, and every page that carries more rows repeats it. A
// description wraps inside its column, a gap short of Qty, and is never
// cut.
func (d *Doc) DrawLineTable(rows []Row) {
	const (
		rowH      = 18.0 // a row with a one-line description
		descLineH = 12.0 // each further description line
	)
	descLines := func(r Row) []string {
		d.SetFont(false, 9)
		return d.wrap(r.Description, colX[1]-colX[0]-8)
	}
	// rowHeight is the room a row of n description lines asks for before
	// it starts. A row too tall for an empty continued page asks only for
	// its first line's room, and breaks between its lines.
	rowHeight := func(n int) float64 {
		h := rowH + float64(n-1)*descLineH
		if h > bottomLimit-(Margin+20+tableHeaderH) {
			return rowH
		}
		return h
	}

	first := rowH
	if len(rows) > 0 {
		first = rowHeight(len(descLines(rows[0])))
	}
	d.Need(tableHeaderH + first)
	d.tableHeader()

	for _, r := range rows {
		lines := descLines(r)
		d.need(rowHeight(len(lines)), true)
		d.SetFont(false, 9)
		d.SetColor(40, 40, 40)
		d.Text(colX[0], d.Y, lines[0])
		d.rightAlign(colX[1], d.Y, colX[2]-colX[1], r.Qty)
		d.rightAlign(colX[2], d.Y, colX[3]-colX[2], r.UnitPrice)
		d.rightAlign(colX[3], d.Y, Margin+contentW-colX[3], r.Amount)
		for _, line := range lines[1:] {
			// A new page when the next line would cross the foot: only a
			// row taller than a page gets here.
			if d.Y+descLineH+rowH > bottomLimit {
				d.newPage(true)
				d.SetFont(false, 9)
				d.SetColor(40, 40, 40)
			} else {
				d.Y += descLineH
			}
			d.Text(colX[0], d.Y, line)
		}
		d.Y += rowH
	}
}

// The totals block right-aligns with the line table's Amount column.
const (
	TotalsX   = 340.0
	totalsEnd = Margin + contentW
	totalsGap = 12.0 // a totals label stops this short of its amount
)

// Separator draws the full-width line that opens the totals.
func (d *Doc) Separator() {
	d.Y += 4
	d.pdf.SetLineWidth(0.5)
	d.pdf.SetStrokeColor(200, 200, 200)
	d.hLine(Margin, Margin+contentW, d.Y)
	d.Y += 8
}

// Style is how a totals line prints: its face and size, the height of its
// first line, and the colors of its label and value.
type Style struct {
	Bold         bool
	Size         int
	H            float64
	Label, Value [3]uint8
}

// rowStyle is a plain totals row.
var rowStyle = Style{Size: 10, H: 16, Label: [3]uint8{80, 80, 80}, Value: [3]uint8{40, 40, 40}}

// TotalsLine draws one line of the totals: the label from x, the value
// right-aligned to the Amount column. The label wraps 12pt short of the
// value, so no amount runs into it. The line starts a new page first when
// it does not fit; a label taller than a page is not broken. Y moves down
// s.H, plus s.Size+3 for each extra label line.
func (d *Doc) TotalsLine(x float64, label, value string, s Style) {
	d.SetFont(s.Bold, s.Size)
	vw, _ := d.pdf.MeasureTextWidth(value)
	lines := d.wrap(label, totalsEnd-totalsGap-vw-x)
	lineH := float64(s.Size + 3)
	h := s.H + float64(len(lines)-1)*lineH
	d.Need(h)
	d.SetFont(s.Bold, s.Size) // a new page sets its own font
	d.SetColor(s.Label[0], s.Label[1], s.Label[2])
	for i, line := range lines {
		d.Text(x, d.Y+float64(i)*lineH, line)
	}
	d.SetColor(s.Value[0], s.Value[1], s.Value[2])
	d.rightAlign(x, d.Y, totalsEnd-x, value)
	d.Y += h
}

// TotalsRow draws a plain 10pt totals line at TotalsX.
func (d *Doc) TotalsRow(label, amount string) {
	d.TotalsLine(TotalsX, label, amount, rowStyle)
}

// TotalsRule draws a gray line across the totals column, just above Y, at
// the line width Separator set.
func (d *Doc) TotalsRule(gray uint8) {
	d.pdf.SetStrokeColor(gray, gray, gray)
	d.hLine(TotalsX, totalsEnd, d.Y-4)
}

// DrawTotal draws the document's total in bold under a rule.
func (d *Doc) DrawTotal(label, amount string) {
	d.Need(18)
	d.TotalsRule(220)
	d.Y += 2
	dark := [3]uint8{30, 30, 30}
	d.TotalsLine(TotalsX, label, amount, Style{Bold: true, Size: 10, H: 16, Label: dark, Value: dark})
}

// Legend is the tax treatment a document states: who accounts for a
// reverse-charged tax, which lines are exempt, and why the customer is
// exempt.
type Legend struct {
	ReverseCharge string   // the reverse-charge sentence, or ""
	Exemptions    []string // the lines' exemption sentences
	ExemptReason  string   // the customer's exemption, or ""
}

// ReverseChargeSentence is the reverse-charge sentence of inv, or "" when its
// tax is not reverse-charged. The invoice and each of its credit notes print
// it, both from the invoice's facts, so the two documents state the same
// treatment. supplierCountry and buyerCountry are the countries of the
// invoice's parties (ReadParties); lines are the invoice's lines.
//
// India's GST (Rule 46(p), CGST §9(3)/9(4)) and EU VAT (Art. 196 of the VAT
// Directive) require different words. The GST sentence is printed when the
// seller or the buyer is in India, the tax was reported under India, or a
// line was taxed in an Indian jurisdiction ("IN" or "IN-<state>").
func ReverseChargeSentence(inv domain.Invoice, supplierCountry, buyerCountry string, lines []domain.InvoiceLineItem) string {
	if !inv.TaxReverseCharge {
		return ""
	}
	indian := isIndia(supplierCountry) || isIndia(buyerCountry) || isIndia(inv.TaxCountry)
	for _, li := range lines {
		j := strings.ToUpper(strings.TrimSpace(li.TaxJurisdiction))
		indian = indian || j == "IN" || strings.HasPrefix(j, "IN-")
	}
	if indian {
		return "Tax payable on reverse charge basis: YES — recipient is liable to pay GST under section 9(3)/9(4) of the CGST Act."
	}
	return "Reverse charge — VAT to be accounted for by the recipient."
}

func isIndia(country string) bool {
	c := strings.ToUpper(strings.TrimSpace(country))
	return c == "IN" || c == "INDIA"
}

// DrawLegend draws l on one page, or nothing when l is empty. The exempt
// reason wraps to the page width, and a newline in it starts a new line. A
// legend taller than a page breaks between the reason's lines.
func (d *Doc) DrawLegend(l Legend) {
	if l.ReverseCharge == "" && len(l.Exemptions) == 0 && l.ExemptReason == "" {
		return
	}
	d.Keep(func() {
		d.Y += 8
		d.SetFont(true, 8)
		d.SetColor(80, 80, 80)
		if l.ReverseCharge != "" {
			d.Text(Margin, d.Y, l.ReverseCharge)
			d.Y += 12
		}
		d.SetFont(false, 8)
		d.SetColor(100, 100, 100)
		if len(l.Exemptions) > 0 {
			// A gap after the reverse-charge sentence, so the two read as
			// two statements and not one wrapped paragraph.
			if l.ReverseCharge != "" {
				d.Y += 4
			}
			for _, line := range l.Exemptions {
				d.Text(Margin, d.Y, line)
				d.Y += 12
			}
		}
		if l.ExemptReason != "" {
			for _, line := range d.wrap("Tax-exempt: "+l.ExemptReason, contentW) {
				// Need may start a page, whose "(continued)" line leaves
				// another font and color set.
				d.Need(12)
				d.SetFont(false, 8)
				d.SetColor(100, 100, 100)
				d.Text(Margin, d.Y, line)
				d.Y += 12
			}
		}
	})
}

// Footer is the end of a document.
type Footer struct {
	Status     string // what the document's state means for the reader
	Void       bool   // prints Status in red
	Memo       string // the operator's note, or ""
	Text       string // the tenant's footer text, or ""
	SupportURL string // or ""
	DocID      string // printed after the time the file was made
}

// DrawFooter draws f on one page: the status line, the memo, the tenant's
// footer text and support link, and when the file was made. The memo, the
// footer text and the link wrap to the page width, and a newline in them
// starts a new line. A footer taller than a page breaks between these lines.
func (d *Doc) DrawFooter(f Footer) {
	d.Keep(func() {
		d.Y += 16
		d.SetFont(false, 9)
		d.SetColor(120, 120, 120)
		if f.Void {
			d.SetColor(200, 80, 80)
		}
		d.Text(Margin, d.Y, f.Status)

		if f.Memo != "" {
			for _, line := range d.wrap(f.Memo, contentW) {
				d.Y += 12
				// Need may start a page, whose "(continued)" line leaves
				// another font and color set.
				d.Need(12)
				d.SetFont(false, 9)
				d.SetColor(120, 120, 120)
				d.Text(Margin, d.Y, line)
			}
		}

		d.SetFont(false, 8)
		d.SetColor(120, 120, 120)
		var blocks []string
		if f.Text != "" {
			blocks = append(blocks, f.Text)
		}
		if f.SupportURL != "" {
			blocks = append(blocks, "Need help? "+f.SupportURL)
		}
		for _, block := range blocks {
			d.Y += 6
			for _, line := range d.wrap(block, contentW) {
				d.Y += 11
				d.Need(11)
				d.Text(Margin, d.Y, line)
			}
		}

		d.Y += 24
		d.Need(10)
		d.SetFont(false, 7)
		d.SetColor(170, 170, 170)
		generated := time.Now().UTC() //nolint:forbidigo // wall-clock: the footer says when the file was made, not a document date
		line := fmt.Sprintf("Generated on %s  |  %s", generated.Format("Jan 2, 2006 15:04 UTC"), f.DocID)
		w, _ := d.pdf.MeasureTextWidth(line)
		d.Text((pageW-w)/2, d.Y, line)
		d.Y += 10 // the 7pt line's height, so Keep measures the whole footer
	})
}
