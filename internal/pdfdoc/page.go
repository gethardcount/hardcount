package pdfdoc

import (
	"bytes"
	"fmt"

	"github.com/signintech/gopdf"

	"github.com/gethardcount/hardcount/internal/pdffonts"
)

// The page: A4 in points, a 40pt margin, and a band at the foot that holds
// "Page N of M".
const (
	PageW       = 595.28
	PageH       = 841.89
	Margin      = 40.0
	ContentW    = PageW - Margin*2
	bottomLimit = PageH - 44 // content stops here; the page number sits below
)

// The line table: where its four columns start, and its header row's height.
var colX = [4]float64{Margin, Margin + 240, Margin + 320, Margin + 400}

const tableHeaderH = 22.0

// Doc is a PDF being drawn top to bottom. Y is where the next line goes, in
// points from the top of the page. Text never runs into the band at the foot
// of a page: Need starts a new page first, and every page after the first
// opens with the document's "(continued)" line.
type Doc struct {
	Y float64

	pdf       *gopdf.GoPdf
	pageTop   float64 // where content starts on the current page
	measuring bool    // Keep is working out a block's height: nothing is drawn
	wrapErr   error
	watermark string
	continued string
}

// New starts a one-page A4 document in the embedded fonts. watermark is
// drawn large behind every page ("" for none); continued opens every page
// after the first, such as "Invoice HC-0042 (continued)".
func New(watermark, continued string) (*Doc, error) {
	pdf := &gopdf.GoPdf{}
	pdf.Start(gopdf.Config{PageSize: *gopdf.PageSizeA4})
	pdf.AddPage()
	if err := pdffonts.RegisterNotoSans(pdf); err != nil {
		return nil, err
	}
	d := &Doc{pdf: pdf, watermark: watermark, continued: continued, Y: Margin, pageTop: Margin}
	d.drawWatermark()
	return d, nil
}

// PDF is the document being drawn, for the blocks still drawn outside Doc.
func (d *Doc) PDF() *gopdf.GoPdf { return d.pdf }

// SetFont sets the regular or bold face at size points.
func (d *Doc) SetFont(bold bool, size int) {
	name := pdffonts.FamilyRegular
	if bold {
		name = pdffonts.FamilyBold
	}
	_ = d.pdf.SetFont(name, "", size)
}

// SetColor sets the text color.
func (d *Doc) SetColor(r, g, b uint8) { d.pdf.SetTextColor(r, g, b) }

// Text draws s with its top-left corner at x, y.
func (d *Doc) Text(x, y float64, s string) {
	if d.measuring {
		return
	}
	d.pdf.SetXY(x, y)
	_ = d.pdf.Cell(nil, s)
}

// RightAlign draws s so that it ends at x+width.
func (d *Doc) RightAlign(x, y, width float64, s string) {
	if d.measuring {
		return
	}
	tw, _ := d.pdf.MeasureTextWidth(s)
	d.pdf.SetXY(x+width-tw, y)
	_ = d.pdf.Cell(nil, s)
}

// HLine draws a horizontal line from x1 to x2 at y.
func (d *Doc) HLine(x1, x2, y float64) {
	if d.measuring {
		return
	}
	d.pdf.Line(x1, y, x2, y)
}

// Wrap splits text into lines no wider than width in the current font. If
// it cannot, Finish fails the render rather than print a line that runs out
// of its column.
func (d *Doc) Wrap(text string, width float64) []string {
	lines, err := pdffonts.WrapText(d.pdf, text, width)
	if err != nil {
		if d.wrapErr == nil {
			d.wrapErr = err
		}
		return []string{text}
	}
	return lines
}

func (d *Doc) drawWatermark() {
	if d.watermark == "" {
		return
	}
	d.SetFont(true, 72)
	d.SetColor(230, 230, 230)
	d.Text(55, 400, d.watermark)
}

// NewPage starts a page with the watermark and the "(continued)" line, and
// the line table's header when withTableHeader.
func (d *Doc) NewPage(withTableHeader bool) {
	d.pdf.AddPage()
	d.drawWatermark()
	d.SetFont(false, 8)
	d.SetColor(150, 150, 150)
	d.Text(Margin, Margin, d.continued)
	d.Y = Margin + 20
	d.pageTop = d.Y
	if withTableHeader {
		d.tableHeader()
	}
}

// Need starts a new page when the next h points would cross the foot of
// this one. At the top of a page it does nothing: a block taller than a
// whole page then flows on from there.
func (d *Doc) Need(h float64, withTableHeader bool) {
	if d.measuring || d.Y+h <= bottomLimit || d.Y <= d.pageTop {
		return
	}
	d.NewPage(withTableHeader)
}

// Keep draws a block on one page: it measures the block with drawing
// switched off, starts a new page if the block does not fit in what is left
// of this one, then draws it. A block taller than a whole page then breaks
// inside, at its own Need calls.
func (d *Doc) Keep(draw func()) {
	if d.measuring {
		draw()
		return
	}
	start := d.Y
	d.measuring = true
	draw()
	d.measuring = false
	h := d.Y - start
	d.Y = start
	d.Need(h, false)
	draw()
}

// Finish numbers the pages and returns the file.
func (d *Doc) Finish() ([]byte, error) {
	if d.wrapErr != nil {
		return nil, fmt.Errorf("render pdf: %w", d.wrapErr)
	}
	if err := StampPageNumbers(d.pdf, Margin, ContentW, PageH-34); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if _, err := d.pdf.WriteTo(&buf); err != nil {
		return nil, fmt.Errorf("render pdf: %w", err)
	}
	return buf.Bytes(), nil
}

// tableHeader draws the line table's header row and moves Y below it.
func (d *Doc) tableHeader() {
	d.SetFont(true, 9)
	d.SetColor(80, 80, 80)
	d.pdf.SetFillColor(245, 245, 245)
	d.pdf.RectFromUpperLeftWithStyle(Margin, d.Y-2, ContentW, 20, "F")
	d.Text(colX[0], d.Y, "Description")
	d.RightAlign(colX[1], d.Y, colX[2]-colX[1], "Qty")
	d.RightAlign(colX[2], d.Y, colX[3]-colX[2], "Unit Price")
	d.RightAlign(colX[3], d.Y, Margin+ContentW-colX[3], "Amount")
	d.Y += tableHeaderH
}
