package pdfdoc

import (
	"fmt"
	"strings"
	"time"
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
	ValueX float64     // where the values start, right of the margin
	Rows   [][2]string // label, value
}

// BillTo is the right column under the header.
type BillTo struct {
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

// DrawParties draws det on the left and b on the right, both from the
// current Y, then moves Y below the taller column.
func (d *Doc) DrawParties(det Details, b BillTo) {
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
// cut (#1228).
func (d *Doc) DrawLineTable(rows []Row) {
	const (
		rowH      = 18.0 // a row with a one-line description
		descLineH = 12.0 // each further description line
	)
	descLines := func(r Row) []string {
		d.SetFont(false, 9)
		return d.wrap(r.Description, colX[1]-colX[0]-8)
	}
	// rowHeight is the height a row of n description lines needs on one
	// page. A row taller than a continued page holds under its table
	// header cannot stay on one page, so it needs only its first line's
	// room: it starts where it is and breaks between its lines.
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
	d.Need(tableHeaderH+first, false)
	d.tableHeader()

	for _, r := range rows {
		lines := descLines(r)
		d.Need(rowHeight(len(lines)), true)
		d.SetFont(false, 9)
		d.SetColor(40, 40, 40)
		d.Text(colX[0], d.Y, lines[0])
		d.rightAlign(colX[1], d.Y, colX[2]-colX[1], r.Qty)
		d.rightAlign(colX[2], d.Y, colX[3]-colX[2], r.UnitPrice)
		d.rightAlign(colX[3], d.Y, Margin+contentW-colX[3], r.Amount)
		for _, line := range lines[1:] {
			// Only a row taller than a page reaches the foot of one here.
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

// TotalsLine draws one row of the totals: label from x, value right-aligned
// to the Amount column. A label stops totalsGap short of its value and
// wraps, so no amount runs into its label however large (#1178). Y moves
// down h, and size+3 more for each extra label line.
func (d *Doc) TotalsLine(x float64, label, value string, bold bool, size int, h float64, labelRGB, valueRGB [3]uint8) {
	d.SetFont(bold, size)
	vw, _ := d.pdf.MeasureTextWidth(value)
	lines := d.wrap(label, totalsEnd-totalsGap-vw-x)
	lineH := float64(size + 3)
	h += float64(len(lines)-1) * lineH
	d.Need(h, false)
	d.SetFont(bold, size) // a new page sets its own font
	d.SetColor(labelRGB[0], labelRGB[1], labelRGB[2])
	for i, line := range lines {
		d.Text(x, d.Y+float64(i)*lineH, line)
	}
	d.SetColor(valueRGB[0], valueRGB[1], valueRGB[2])
	d.rightAlign(x, d.Y, totalsEnd-x, value)
	d.Y += h
}

// TotalsRow is a 10pt totals line at TotalsX.
func (d *Doc) TotalsRow(label, amount string, bold bool, labelR, labelG, labelB, valR, valG, valB uint8) {
	d.TotalsLine(TotalsX, label, amount, bold, 10, 16, [3]uint8{labelR, labelG, labelB}, [3]uint8{valR, valG, valB})
}

// TotalsRule draws a gray line across the totals column, just above Y.
func (d *Doc) TotalsRule(gray uint8) {
	d.pdf.SetStrokeColor(gray, gray, gray)
	d.hLine(TotalsX, totalsEnd, d.Y-4)
}

// TotalRow draws the document's total in bold under a rule.
func (d *Doc) TotalRow(label, amount string) {
	d.Need(18, false)
	d.TotalsRule(220)
	d.Y += 2
	d.TotalsRow(label, amount, true, 30, 30, 30, 30, 30, 30)
}

// Legend is the tax treatment a document states: who accounts for a
// reverse-charged tax, which lines are exempt, and why the customer is.
type Legend struct {
	ReverseCharge string   // the reverse-charge sentence, or ""
	Exemptions    []string // the lines' exemption sentences
	ExemptReason  string   // the customer's exemption, or ""
}

// DrawLegend draws l on one page, or nothing when l is empty.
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
			d.Text(Margin, d.Y, "Tax-exempt: "+l.ExemptReason)
			d.Y += 12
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
// footer text and support link, and when the file was made. The footer text
// and link wrap to the page width, and break between their lines when the
// footer is taller than a page.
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
			d.Y += 12
			d.SetColor(120, 120, 120)
			d.Text(Margin, d.Y, f.Memo)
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
				d.Need(11, false)
				d.Text(Margin, d.Y, line)
			}
		}

		d.Y += 24
		d.Need(10, false)
		d.SetFont(false, 7)
		d.SetColor(170, 170, 170)
		generated := time.Now().UTC() // wall-clock: the footer says when the file was made, not a document date
		line := fmt.Sprintf("Generated on %s  |  %s", generated.Format("Jan 2, 2006 15:04 UTC"), f.DocID)
		w, _ := d.pdf.MeasureTextWidth(line)
		d.Text((pageW-w)/2, d.Y, line)
		d.Y += 10 // the 7pt line's height, so Keep measures the whole footer
	})
}
