package invoice

import (
	"context"

	"github.com/gethardcount/hardcount/internal/domain"
)

// TopupPayRefusal answers 409 topup_too_old for an unpaid top-up past its pay
// window (domain.Invoice.TopupTooOld), and nil for any other invoice. Record a
// payment asks it before it records, and the email of the payment link before
// it is queued (topupSendRefusal); Collect payment asks it after its claim
// refused the top-up (refusedClaim).
func (s *Service) TopupPayRefusal(ctx context.Context, inv domain.Invoice) error {
	if inv.TopupTooOld(s.clock.Now(ctx)) {
		return domain.ErrTopupTooOld
	}
	return nil
}

// PaymentPageLive reports whether a hosted payment for the invoice may still
// take, or has taken, the customer's money (PaymentPageReader). Unwired, it
// reports none.
func (s *Service) PaymentPageLive(ctx context.Context, tenantID, id string) (bool, error) {
	if s.paymentPages == nil {
		return false, nil
	}
	live, err := s.paymentPages.PaymentPagesLive(ctx, tenantID, []string{id})
	return live[id], err
}
