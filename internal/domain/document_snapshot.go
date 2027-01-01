package domain

import (
	"encoding/json"
	"fmt"
)

// DocumentBillTo is the buyer as an issued document prints them, copied when
// it is issued (ADR-109). A later change to the customer does not change the
// document. Documents from before migration 0177 have no copy.
//
// It has both names, and not only the one that is printed, so the way they are
// printed can change later.
type DocumentBillTo struct {
	DisplayName  string `json:"display_name"`
	LegalName    string `json:"legal_name,omitempty"`
	Email        string `json:"email,omitempty"`
	AddressLine1 string `json:"address_line1,omitempty"`
	AddressLine2 string `json:"address_line2,omitempty"`
	City         string `json:"city,omitempty"`
	State        string `json:"state,omitempty"`
	PostalCode   string `json:"postal_code,omitempty"`
	Country      string `json:"country,omitempty"`
	TaxID        string `json:"tax_id,omitempty"`
	TaxIDType    string `json:"tax_id_type,omitempty"`
}

// Name is the buyer name a document prints: the legal name when the billing
// profile has one, otherwise the customer's display name.
func (b DocumentBillTo) Name() string {
	if b.LegalName != "" {
		return b.LegalName
	}
	return b.DisplayName
}

// DocumentSupplier is what an issued document prints about its seller (the
// tenant's company), copied when the document is issued (ADR-109). Branding
// (logo, brand color, support URL) is not part of it and stays live.
type DocumentSupplier struct {
	Name         string `json:"name,omitempty"`
	Email        string `json:"email,omitempty"`
	Phone        string `json:"phone,omitempty"`
	AddressLine1 string `json:"address_line1,omitempty"`
	AddressLine2 string `json:"address_line2,omitempty"`
	City         string `json:"city,omitempty"`
	State        string `json:"state,omitempty"`
	PostalCode   string `json:"postal_code,omitempty"`
	Country      string `json:"country,omitempty"`
	TaxID        string `json:"tax_id,omitempty"`
}

// NewDocumentBillTo returns the buyer's details as they are now. bp is nil
// when the customer has no billing profile. A draft and the issued document
// both use it, so they print the same.
func NewDocumentBillTo(c Customer, bp *CustomerBillingProfile) DocumentBillTo {
	b := DocumentBillTo{DisplayName: c.DisplayName, Email: c.Email}
	if bp != nil {
		b.LegalName = bp.LegalName
		b.AddressLine1 = bp.AddressLine1
		b.AddressLine2 = bp.AddressLine2
		b.City = bp.City
		b.State = bp.State
		b.PostalCode = bp.PostalCode
		b.Country = bp.Country
		b.TaxID = bp.TaxID
		b.TaxIDType = bp.TaxIDType
	}
	return b
}

// NewDocumentSupplier builds the supplier block from live tenant settings.
func NewDocumentSupplier(ts TenantSettings) DocumentSupplier {
	return DocumentSupplier{
		Name:         ts.CompanyName,
		Email:        ts.CompanyEmail,
		Phone:        ts.CompanyPhone,
		AddressLine1: ts.CompanyAddressLine1,
		AddressLine2: ts.CompanyAddressLine2,
		City:         ts.CompanyCity,
		State:        ts.CompanyState,
		PostalCode:   ts.CompanyPostalCode,
		Country:      ts.CompanyCountry,
		TaxID:        ts.TaxID,
	}
}

// DocumentPartiesSQL reads the buyer's and the seller's details for the copy,
// in the transaction that issues the document. $1 is the customer's ID. Scan
// it with DocumentPartiesScanDest.
//
// Without a billing profile or settings the fields are empty. Without a
// customer there is no row, and issuing fails. The buyer's personal fields
// come back encrypted: call DocumentBillTo.Open on them.
const DocumentPartiesSQL = `
	SELECT c.display_name, COALESCE(c.email,''),
		COALESCE(bp.legal_name,''),
		COALESCE(bp.address_line1,''), COALESCE(bp.address_line2,''),
		COALESCE(bp.city,''), COALESCE(bp.state,''), COALESCE(bp.postal_code,''),
		COALESCE(bp.country,''), COALESCE(bp.tax_id,''), COALESCE(bp.tax_id_type,''),
		COALESCE(ts.company_name,''), COALESCE(ts.company_email,''), COALESCE(ts.company_phone,''),
		COALESCE(ts.company_address_line1,''), COALESCE(ts.company_address_line2,''),
		COALESCE(ts.company_city,''), COALESCE(ts.company_state,''), COALESCE(ts.company_postal_code,''),
		COALESCE(ts.company_country,''), COALESCE(ts.tax_id,'')
	FROM customers c
	LEFT JOIN customer_billing_profiles bp ON bp.customer_id = c.id AND bp.tenant_id = c.tenant_id
	LEFT JOIN tenant_settings ts ON ts.tenant_id = c.tenant_id
	WHERE c.id = $1`

// DocumentPartiesScanDest returns Scan destinations in DocumentPartiesSQL
// column order.
func DocumentPartiesScanDest(b *DocumentBillTo, s *DocumentSupplier) []any {
	return []any{
		&b.DisplayName, &b.Email,
		&b.LegalName,
		&b.AddressLine1, &b.AddressLine2,
		&b.City, &b.State, &b.PostalCode,
		&b.Country, &b.TaxID, &b.TaxIDType,
		&s.Name, &s.Email, &s.Phone,
		&s.AddressLine1, &s.AddressLine2,
		&s.City, &s.State, &s.PostalCode,
		&s.Country, &s.TaxID,
	}
}

// SnapshotScanner scans a JSONB column that may be NULL into *T. NULL leaves
// it nil, and the document then prints today's details. So never select the
// column through COALESCE.
//
// Open, when set, runs on the value first, so that a store can decrypt it.
type SnapshotScanner[T any] struct {
	Dst  **T
	Open func(T) (T, error)
}

// Scan implements sql.Scanner.
func (s SnapshotScanner[T]) Scan(src any) error {
	*s.Dst = nil
	var raw []byte
	switch v := src.(type) {
	case nil:
		return nil
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("document snapshot: unsupported column type %T", src)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("document snapshot: %w", err)
	}
	if s.Open != nil {
		opened, err := s.Open(out)
		if err != nil {
			return fmt.Errorf("document snapshot: %w", err)
		}
		out = opened
	}
	*s.Dst = &out
	return nil
}

// FieldCipher encrypts and decrypts one stored string. *crypto.Encryptor
// implements it. Without a key it changes nothing.
type FieldCipher interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(stored string) (string, error)
}

// Seal encrypts the bill-to fields the customer store encrypts at rest
// (display name, email, legal name, tax ID), so the issued copy holds no
// more plaintext PII than the rows it was copied from. Address fields stay
// plaintext, as they are on the billing profile.
func (b DocumentBillTo) Seal(c FieldCipher) (DocumentBillTo, error) {
	return b.mapPII(c.Encrypt)
}

// Open is the inverse of Seal. It also decrypts the raw customer and
// billing-profile columns DocumentPartiesSQL reads, which hold the same
// fields encrypted. A plaintext value passes through unchanged.
func (b DocumentBillTo) Open(c FieldCipher) (DocumentBillTo, error) {
	return b.mapPII(c.Decrypt)
}

func (b DocumentBillTo) mapPII(f func(string) (string, error)) (DocumentBillTo, error) {
	for _, field := range []struct {
		name string
		v    *string
	}{
		{"display_name", &b.DisplayName},
		{"email", &b.Email},
		{"legal_name", &b.LegalName},
		{"tax_id", &b.TaxID},
	} {
		out, err := f(*field.v)
		if err != nil {
			return DocumentBillTo{}, fmt.Errorf("bill-to %s: %w", field.name, err)
		}
		*field.v = out
	}
	return b, nil
}
