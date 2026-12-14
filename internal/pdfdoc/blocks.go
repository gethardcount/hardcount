package pdfdoc

import "strings"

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
	d.RightAlign(Margin, d.Y, ContentW, h.Label)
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
		d.pdf.RectFromUpperLeftWithStyle(Margin, d.Y, ContentW, 2, "F")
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
