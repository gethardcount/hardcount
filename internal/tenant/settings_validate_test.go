package tenant

import (
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// TestValidateSettings_CompanyNameControlChars covers the medium-severity
// audit finding: company_name flows into the From: display name of every
// outbound email, so a CR/LF in it was an email-header-injection vector.
// validateSettings now rejects control characters at write time.
func TestValidateSettings_CompanyNameControlChars(t *testing.T) {
	t.Run("clean name accepted", func(t *testing.T) {
		ts := &domain.TenantSettings{CompanyName: "Acme Inc"}
		if err := validateSettings(ts); err != nil {
			t.Fatalf("clean company_name rejected: %v", err)
		}
	})

	for name, val := range map[string]string{
		"CRLF":         "Acme\r\nBcc: victim@evil.com",
		"bare LF":      "Acme\nEvil",
		"bare CR":      "Acme\rEvil",
		"DEL":          "Acme\x7f",
		"null byte":    "Acme\x00",
		"vertical tab": "Acme\x0b",
	} {
		t.Run("rejected/"+name, func(t *testing.T) {
			ts := &domain.TenantSettings{CompanyName: val}
			err := validateSettings(ts)
			if err == nil {
				t.Fatalf("expected rejection for %q", val)
			}
			if !errors.Is(err, errs.ErrValidation) || errs.Field(err) != "company_name" {
				t.Errorf("expected company_name validation error, got %v", err)
			}
		})
	}
}

// The tax-rate refusal is shown under the Tax rate field, so it states the
// range in plain words (it used to end in "ADR-042/043.").
func TestValidateSettings_TaxRateReason(t *testing.T) {
	for _, rate := range []float64{-1, 100.0001, 118} {
		err := validateSettings(&domain.TenantSettings{TaxRate: rate})
		if errs.Field(err) != "tax_rate" || err.Error() != "must be from 0 to 100 (for 18.5% enter 18.5)" {
			t.Errorf("rate %v: got %v (field %q)", rate, err, errs.Field(err))
		}
	}
	for _, rate := range []float64{0, 18.5, 100} {
		if err := validateSettings(&domain.TenantSettings{TaxRate: rate}); errs.Field(err) == "tax_rate" {
			t.Errorf("rate %v refused: %v", rate, err)
		}
	}
}

// credit_note_prefix starts every credit note number, the same way
// invoice_prefix starts every invoice number. It was stored with a default of
// CN but no API field could set it (C2), so every tenant's notes read
// CN-000001. It gets the invoice prefix's check: the value goes into PDF file
// names and email subjects.
func TestValidateSettings_CreditNotePrefix(t *testing.T) {
	if got := DefaultSettings("t").CreditNotePrefix; got != "CN" {
		t.Errorf("default credit_note_prefix = %q, want CN", got)
	}

	ts := &domain.TenantSettings{CreditNotePrefix: ""}
	if err := validateSettings(ts); err != nil {
		t.Fatalf("empty prefix refused: %v", err)
	}
	if ts.CreditNotePrefix != "CN" {
		t.Errorf("empty prefix stored as %q, want the default CN", ts.CreditNotePrefix)
	}

	ts = &domain.TenantSettings{CreditNotePrefix: "  ACME-CN "}
	if err := validateSettings(ts); err != nil {
		t.Fatalf("valid prefix refused: %v", err)
	}
	if ts.CreditNotePrefix != "ACME-CN" {
		t.Errorf("prefix stored as %q, want it trimmed to ACME-CN", ts.CreditNotePrefix)
	}

	for _, bad := range []string{"ACME CN", "ACME/CN", "CN_1", "ABCDEFGHIJKLMNOPQRSTU"} {
		err := validateSettings(&domain.TenantSettings{CreditNotePrefix: bad})
		if !errors.Is(err, errs.ErrValidation) || errs.Field(err) != "credit_note_prefix" {
			t.Errorf("prefix %q: got %v (field %q), want a credit_note_prefix validation error", bad, err, errs.Field(err))
		}
	}
}

// Both prefixes are stored in capitals. Numbers were always printed in
// capitals (NextInvoiceNumberTx, NextCreditNoteNumberTx), and the Settings form
// shows and types them in capitals, but the API stored "acme-cn" as sent. The
// form then loaded a value its own check refused, so every Settings save failed
// on a field that looked right.
func TestValidateSettings_PrefixesStoredInCapitals(t *testing.T) {
	ts := &domain.TenantSettings{InvoicePrefix: "acme", CreditNotePrefix: "acme-cn"}
	if err := validateSettings(ts); err != nil {
		t.Fatalf("lowercase prefixes refused: %v", err)
	}
	if ts.InvoicePrefix != "ACME" || ts.CreditNotePrefix != "ACME-CN" {
		t.Errorf("stored invoice_prefix %q, credit_note_prefix %q; want ACME and ACME-CN", ts.InvoicePrefix, ts.CreditNotePrefix)
	}
}

// A credit note prefix equal to the invoice prefix makes HC-000040 both an
// invoice and a credit note: the two counts are separate, so the same number
// comes up in each. The check ignores case, because numbers are printed in
// capitals.
func TestValidateSettings_CreditNotePrefixDiffersFromInvoicePrefix(t *testing.T) {
	for _, tc := range []struct{ inv, cn string }{
		{"HC", "HC"},
		{"ACME", "acme"},
		{"", "HC"}, // an empty invoice prefix is the default HC
		{"CN", ""}, // an empty credit note prefix is the default CN
	} {
		err := validateSettings(&domain.TenantSettings{InvoicePrefix: tc.inv, CreditNotePrefix: tc.cn})
		if err == nil || errs.Field(err) != "credit_note_prefix" || err.Error() != "must differ from the invoice prefix" {
			t.Errorf("invoice %q, credit note %q: got %v (field %q), want a credit_note_prefix refusal", tc.inv, tc.cn, err, errs.Field(err))
		}
	}
	if err := validateSettings(&domain.TenantSettings{InvoicePrefix: "ACME", CreditNotePrefix: "ACME-CN"}); err != nil {
		t.Errorf("distinct prefixes refused: %v", err)
	}
}

// tax_on_failure has one value, block (ADR-041). The validator also took
// fallback_manual, which tenant_settings_tax_on_failure_check refuses, so
// sending it failed in the database instead of naming the field.
func TestValidateSettings_TaxOnFailureBlockOnly(t *testing.T) {
	for _, v := range []string{"fallback_manual", "allow", "Block"} {
		err := validateSettings(&domain.TenantSettings{TaxOnFailure: v})
		if !errors.Is(err, errs.ErrValidation) || errs.Field(err) != "tax_on_failure" {
			t.Errorf("%q: got %v (field %q), want a tax_on_failure validation error", v, err, errs.Field(err))
		}
	}
	for _, v := range []string{"block", ""} {
		ts := &domain.TenantSettings{TaxOnFailure: v}
		if err := validateSettings(ts); errs.Field(err) == "tax_on_failure" {
			t.Errorf("%q refused: %v", v, err)
		}
		if ts.TaxOnFailure != "block" {
			t.Errorf("%q stored as %q, want block", v, ts.TaxOnFailure)
		}
	}
}

// A null for a setting that holds a value is named; a pointer setting may be
// null, and clears.
func TestNullForAValue(t *testing.T) {
	for body, want := range map[string]string{
		`{"tax_rate":null}`:                            "tax_rate",
		`{"net_payment_terms":null}`:                   "net_payment_terms",
		`{"tax_inclusive":null}`:                       "tax_inclusive",
		`{"company_name":"A","default_currency":null}`: "default_currency",
		`{"credit_balance_low_threshold_cents":null,"topup_credit_valid_days":null}`: "",
		`{"tax_rate":0,"company_name":""}`:                                           "",
	} {
		if got := nullForAValue([]byte(body)); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}
