package tax

import (
	"errors"
	"regexp"
	"strings"
)

// The kinds of tax ID whose format is checked, by Stripe's names for them. The
// short names gstin, vat and abn are accepted too (NormalizeTaxIDType).
const (
	TaxIDKindINGST = "in_gst" // India GSTIN — Stripe canonical
	TaxIDKindEUVAT = "eu_vat" // EU VAT — Stripe canonical
	TaxIDKindAUABN = "au_abn" // Australia ABN — Stripe canonical
)

// gstinPattern is the format of an Indian GSTIN, such as 27AAEPM1234C1Z5: 2
// digits for the state, the 10 characters of the PAN, 1 for the entity, a Z,
// and a check character. The check character is not verified.
var gstinPattern = regexp.MustCompile(`^[0-9]{2}[A-Z]{5}[0-9]{4}[A-Z]{1}[1-9A-Z]{1}Z[0-9A-Z]{1}$`)

// euVATPattern is the common form of an EU VAT number: the 2-letter country,
// then 2 to 12 letters or digits. Each country's own rules, and whether the
// number exists, are not checked.
var euVATPattern = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{2,12}$`)

var australianABNPattern = regexp.MustCompile(`^[0-9]{11}$`)

// NormalizeTaxIDType returns Stripe's name for a kind of tax ID, so only that
// is stored. A kind it does not know comes back in lower case and trimmed:
// Hardcount accepts kinds it has no check for.
func NormalizeTaxIDType(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case "gstin", "in_gstin", TaxIDKindINGST:
		return TaxIDKindINGST
	case "vat", TaxIDKindEUVAT:
		return TaxIDKindEUVAT
	case "abn", TaxIDKindAUABN:
		return TaxIDKindAUABN
	}
	return k
}

// ValidateTaxID checks a tax ID against the format of its kind, by Stripe's
// name or the short one. Case and spaces around it do not matter. A kind it
// does not know is accepted, and so is an empty value; a caller that requires
// one must check that.
func ValidateTaxID(kind, value string) error {
	value = strings.ToUpper(strings.TrimSpace(value))
	if value == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case TaxIDKindINGST, "gstin", "in_gstin":
		if !gstinPattern.MatchString(value) {
			return errors.New("must be a 15-character GSTIN, like 27AAEPM1234C1Z5")
		}
	case TaxIDKindEUVAT, "vat":
		if !euVATPattern.MatchString(value) {
			return errors.New("must be a 2-letter country code, then 2 to 12 letters or digits, like DE123456789")
		}
	case TaxIDKindAUABN, "abn":
		if !australianABNPattern.MatchString(value) {
			return errors.New("must be 11 digits, like 51824753556")
		}
	}
	return nil
}

// NormalizeTaxID returns a tax ID as it is stored: trimmed and in capitals.
func NormalizeTaxID(value string) string {
	v := strings.TrimSpace(value)
	return strings.ToUpper(v)
}
