// Package pdfdoc holds what the invoice and credit note PDFs share: the page
// they are drawn on (Doc) and its blocks (header, details and bill-to, line
// table, totals, legend, footer), the formatters, and ReadParties, which
// picks the bill-to and supplier blocks a document prints (ADR-109).
package pdfdoc

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// CustomerReader reads a customer and their billing profile.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, id string) (domain.Customer, error)
	GetBillingProfile(ctx context.Context, tenantID, customerID string) (domain.CustomerBillingProfile, error)
}

// SettingsReader reads the tenant's settings.
type SettingsReader interface {
	Get(ctx context.Context, tenantID string) (domain.TenantSettings, error)
}

// Parties are the bill-to and supplier blocks a document prints, with the
// tenant's current settings.
type Parties struct {
	BillTo domain.DocumentBillTo
	// Supplier is nil when the document has no copy and the settings could
	// not be read.
	Supplier *domain.DocumentSupplier
	// Settings are the tenant's current settings, nil if not read. They are
	// read even when both blocks are copies, so callers take branding from
	// them without a second read.
	Settings *domain.TenantSettings
}

// ReadParties returns a document's bill-to and supplier blocks. A non-nil
// billTo or supplier is the copy taken at issue and is returned unchanged, so
// a later edit does not reach an issued document. A nil one is built from
// live rows: the customer and billing profile for the bill-to, the tenant
// settings for the supplier. The settings are read on every call, copies or
// not, and returned in Settings.
//
// It returns no error: a nil reader is skipped, and a failed read leaves
// that block's fields empty. The customer id stands in for the name when the
// customer cannot be read.
func ReadParties(
	ctx context.Context,
	customers CustomerReader,
	settings SettingsReader,
	tenantID, customerID string,
	billTo *domain.DocumentBillTo,
	supplier *domain.DocumentSupplier,
) Parties {
	p := Parties{Supplier: supplier}
	if billTo != nil {
		p.BillTo = *billTo
	} else {
		cust := domain.Customer{DisplayName: customerID}
		var profile *domain.CustomerBillingProfile
		if customers != nil {
			if c, err := customers.Get(ctx, tenantID, customerID); err == nil {
				cust = c
			}
			if bp, err := customers.GetBillingProfile(ctx, tenantID, customerID); err == nil {
				profile = &bp
			}
		}
		p.BillTo = domain.NewDocumentBillTo(cust, profile)
	}
	if settings != nil {
		if ts, err := settings.Get(ctx, tenantID); err == nil {
			p.Settings = &ts
			if p.Supplier == nil {
				live := domain.NewDocumentSupplier(ts)
				p.Supplier = &live
			}
		}
	}
	return p
}
