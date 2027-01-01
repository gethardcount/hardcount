// Package pdffonts holds the fonts of the invoice and credit note PDFs. They
// are part of the compiled program, so a PDF looks the same on any machine.
//
// The font is a part of Noto Sans. It has:
//
//   - Latin (basic and extended), Greek, Cyrillic and IPA;
//   - currency symbols such as $, €, £, ₹, ¥, ₩, ₱ and ₫;
//   - basic punctuation, with the en and em dash, the bullet (•) and the
//     middle dot (·).
//
// It does not have:
//
//   - arrows (→, ↳) and check marks (✓, ✗);
//   - Devanagari, Arabic, Hebrew, Thai, Chinese, Japanese and Korean;
//   - the baht sign (฿), which is in the Thai block, so an amount in THB
//     prints as "THB 1,234.00".
//
// A missing character prints as a box. So the text that Hardcount itself
// prints must keep to what the font has: "to" and not "→". A customer's name
// or a memo in one of those scripts does print as boxes. To support them,
// replace the font with the full Noto Sans family, which has a file for each
// script; the one for Chinese, Japanese and Korean alone is 16 MB.
package pdffonts

import (
	_ "embed"
	"fmt"

	"github.com/signintech/gopdf"
)

//go:embed NotoSans-Regular.ttf
var regularTTF []byte

//go:embed NotoSans-Bold.ttf
var boldTTF []byte

// The names of the two faces, for SetFont.
const (
	FamilyRegular = "noto"
	FamilyBold    = "noto-bold"
)

// RegisterNotoSans loads the regular and bold faces into pdf. Call it once for
// each document, right after Start.
func RegisterNotoSans(pdf *gopdf.GoPdf) error {
	if err := pdf.AddTTFFontData(FamilyRegular, regularTTF); err != nil {
		return fmt.Errorf("load regular font: %w", err)
	}
	if err := pdf.AddTTFFontData(FamilyBold, boldTTF); err != nil {
		return fmt.Errorf("load bold font: %w", err)
	}
	return nil
}
