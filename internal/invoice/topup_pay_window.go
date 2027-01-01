package invoice

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// TopupPayRefusal returns the 409 topup_too_old for an unpaid top-up past its
// pay window (domain.Invoice.TopupTooOld), and nil for any other invoice.
func (s *Service) TopupPayRefusal(ctx context.Context, inv domain.Invoice) error {
	if inv.TopupTooOld(s.clock.Now(ctx)) {
		return domain.ErrTopupTooOld
	}
	return nil
}

// PaymentPageLive reports whether the invoice's payment page may still take
// the customer's money, or has taken it (PaymentPageReader).
func (s *Service) PaymentPageLive(ctx context.Context, tenantID, id string) (bool, error) {
	live, err := s.paymentPages.PaymentPagesLive(ctx, tenantID, []string{id})
	return live[id], err
}
