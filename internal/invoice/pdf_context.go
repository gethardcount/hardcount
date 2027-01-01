package invoice

import (
	"context"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
)

// BuildPDFContext reads what an invoice's PDF prints beside the invoice and
// its lines: the buyer, the seller and the issued credit notes. The emailed,
// the downloaded and the hosted page's PDF all use it, so they print the same.
//
// An issued invoice prints its own copy of the buyer, the seller and the
// footer (pdfdoc.ReadParties). A draft, and an invoice issued before migration
// 0177, print them as they are now. Brand color and support link are always as
// they are now, because they are not part of what was issued.
//
// creditNotes is nil for a document that prints none. When they cannot be read
// it returns an error, because the PDF would look as if there were none. When
// the customer, the billing profile or the settings cannot be read, the PDF is
// made without what they would have given.
//
// inv must come from Service, which sets its BillingPeriodDisplay.
func BuildPDFContext(
	ctx context.Context,
	customers CustomerGetter,
	settings SettingsReader,
	creditNotes IssuedCreditNoteLister,
	tenantID string,
	inv domain.Invoice,
) (BillToInfo, CompanyInfo, []CreditNoteInfo, error) {
	p := pdfdoc.ReadParties(ctx, customers, settings, tenantID, inv.CustomerID, inv.BillToSnapshot, inv.SupplierSnapshot)
	bt := billToInfo(p.BillTo)
	var ci CompanyInfo
	if p.Supplier != nil {
		ci = companyInfo(*p.Supplier)
	}
	// An issued invoice prints the footer it was issued with, which is empty
	// on one from before footers were copied. A draft prints the current one.
	ci.Footer = inv.Footer
	if p.Settings != nil {
		if inv.Status == domain.InvoiceDraft {
			ci.Footer = p.Settings.InvoiceFooter
		}
		ci.BrandColor = p.Settings.BrandColor
		ci.SupportURL = p.Settings.SupportURL
	}

	var cnInfos []CreditNoteInfo
	if creditNotes != nil {
		notes, err := creditNotes.ListIssued(ctx, tenantID, inv.ID)
		if err != nil {
			return BillToInfo{}, CompanyInfo{}, nil, fmt.Errorf("read the invoice's credit notes: %w", err)
		}
		for _, cn := range notes {
			cnInfos = append(cnInfos, CreditNoteInfo{
				Number:               cn.CreditNoteNumber,
				Reason:               cn.Reason,
				Amount:               cn.TotalCents,
				RefundAmountCents:    cn.RefundAmountCents,
				CreditAmountCents:    cn.CreditAmountCents,
				OutOfBandAmountCents: cn.OutOfBandAmountCents,
				TaxAmountCents:       cn.TaxAmountCents,
				RefundStatus:         string(cn.RefundStatus),
				ReturnedByBank:       cn.ReturnedByBank,
			})
		}
	}

	return bt, ci, cnInfos, nil
}

// billToInfo turns the buyer's details into what the PDF prints.
func billToInfo(b domain.DocumentBillTo) BillToInfo {
	return BillToInfo{
		Name:         b.Name(),
		Email:        b.Email,
		AddressLine1: b.AddressLine1,
		AddressLine2: b.AddressLine2,
		City:         b.City,
		State:        b.State,
		PostalCode:   b.PostalCode,
		Country:      b.Country,
		TaxID:        b.TaxID,
	}
}

// companyInfo turns the seller's details into the PDF's header. The label of
// the tax ID follows the seller's country. That country is part of the copy,
// so the label stays the same on an issued invoice.
func companyInfo(s domain.DocumentSupplier) CompanyInfo {
	return CompanyInfo{
		Name:         s.Name,
		Email:        s.Email,
		Phone:        s.Phone,
		AddressLine1: s.AddressLine1,
		AddressLine2: s.AddressLine2,
		City:         s.City,
		State:        s.State,
		PostalCode:   s.PostalCode,
		Country:      s.Country,
		TaxID:        s.TaxID,
		TaxIDType:    SupplierTaxIDTypeFromCountry(s.Country),
	}
}
