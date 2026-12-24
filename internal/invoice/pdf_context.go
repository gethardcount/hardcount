package invoice

import (
	"context"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/pdfdoc"
)

// BuildPDFContext assembles everything RenderPDF needs beyond the
// invoice and its lines — bill-to (customer + billing profile), company
// header (tenant settings), and every issued credit note on the invoice — in
// ONE place. The emailed, dashboard-download, and hosted-page PDFs each
// hand-rolled this block and had drifted three ways: the emailed PDF
// carried no buyer address and no credit notes (an emailed invoice
// showed a different amount-due story than the downloaded one), and no
// invoice surface carried the buyer's tax ID at all (the credit-note
// PDF did — EU VAT/GST compliance needs it on invoices too).
//
// The bill-to and supplier blocks come from pdfdoc.ReadParties. A draft, or
// an invoice issued before migration 0177, has no copies, so it prints live
// rows. The footer is
// the invoice's own copy once issued and the current setting on a draft.
// Brand color, the support URL and the period timezone are read live either
// way: they are not part of the issued document's content.
//
// creditNotes is nil for a document that prints none. A failed read of the customer,
// the billing profile or the settings leaves that block thin. A failed read
// of the credit notes is an error: without them the PDF would print as if the
// invoice had none. inv comes from a Service read (GetWithLineItems or
// GetByPublicToken), which has already set BillingPeriodDisplay.
func BuildPDFContext(
	ctx context.Context,
	customers CustomerGetter,
	settings TenantSettingsReader,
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
	// The footer is issued content: an issued invoice prints the copy taken
	// at issue (inv.Footer, written by the issue stamp), which is empty for
	// an invoice issued before footers were copied. A draft prints the
	// current setting.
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

// billToInfo maps the bill-to block, issued copy or live, onto what the PDF
// prints.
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

// companyInfo maps the supplier block onto the PDF header. The tax-ID type is
// derived from the supplier country, which is itself part of the block, so
// the label is fixed on an issued invoice.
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
