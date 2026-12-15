package invoice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// The invoice store queues every invoice.* webhook event on the transaction
// that writes its change (ADR-040), with the invoice as that transaction
// leaves it (ADR-131). The change and its event commit together or not at
// all, so a crash, a deploy or a cancelled request right after the commit
// cannot lose the event. An enqueue error fails the change.

// enqueueInvoiceEventTx queues eventType on tx, with inv and extra as its
// data. With no outbox wired (narrow tests) it queues nothing; the router
// always wires one, and webhook.MustWiredOutbox refuses to boot without it.
func (s *PostgresStore) enqueueInvoiceEventTx(ctx context.Context, tx *sql.Tx, tenantID, eventType string, inv domain.Invoice, extra map[string]any) error {
	if s.outbox == nil {
		return nil
	}
	if _, err := s.outbox.Enqueue(ctx, tx, tenantID, eventType, domain.InvoiceWebhookData(inv, extra)); err != nil {
		return fmt.Errorf("enqueue %s: %w", eventType, err)
	}
	return nil
}

// bornFinalizedTx is the last step of every invoice insert. It refuses a
// finalized, paid or uncollectible invoice whose tax is not ok (requireTaxOK),
// and queues invoice.finalized for a finalized one: a cycle close or a
// cancel's final invoice. A draft queues it when it is finalized
// (finalizedTx).
func (s *PostgresStore) bornFinalizedTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice) error {
	switch inv.Status {
	case domain.InvoiceFinalized, domain.InvoicePaid, domain.InvoiceUncollectible:
		if err := requireTaxOK(inv); err != nil {
			return err
		}
	}
	if inv.Status != domain.InvoiceFinalized {
		return nil
	}
	return s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventInvoiceFinalized, inv, nil)
}

// finalizedTx is the last step of every write that finalizes a draft. It
// refuses an invoice whose tax is not ok (requireTaxOK). Otherwise it gives
// the invoice a hosted-page token if it has none, queues invoice.finalized,
// and returns the row as tx leaves it.
//
// Pass inv as tx read it after updating the row: from then on tx holds the
// row lock a tax write needs (UpdateTaxAtomic), so inv's tax is final.
func (s *PostgresStore) finalizedTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice) (domain.Invoice, error) {
	if err := requireTaxOK(inv); err != nil {
		return domain.Invoice{}, err
	}
	inv, err := s.mintPublicTokenTx(ctx, tx, inv)
	if err != nil {
		return domain.Invoice{}, err
	}
	if err := s.enqueueInvoiceEventTx(ctx, tx, tenantID, domain.EventInvoiceFinalized, inv, nil); err != nil {
		return domain.Invoice{}, err
	}
	return inv, nil
}

// requireTaxOK refuses inv, with a 409, unless its tax is ok. Every write that
// finalizes a draft or inserts an invoice past draft calls it. Its code is
// "tax_" plus inv.TaxErrorCode ("tax_unknown" when empty), as a top-up answers
// for the same failures, so a client can tell "try later" from "fix it first".
// The message names the cause and what to do before finalizing again.
func requireTaxOK(inv domain.Invoice) error {
	if inv.TaxStatus == domain.InvoiceTaxOK {
		return nil
	}
	code := inv.TaxErrorCode
	if code == "" {
		code = "unknown"
	}
	return errs.InvalidState(taxRefusalMessage(code)).WithCode("tax_" + code)
}

// taxRefusalMessage is requireTaxOK's message for a tax error code.
func taxRefusalMessage(code string) string {
	const stays = " The invoice stays a draft; "
	switch tax.ErrorCode(code) {
	case tax.ErrCodeProviderOutage:
		return "Tax could not be calculated: the tax provider could not be reached." + stays + "finalize again once it is back."
	case tax.ErrCodeProviderAuth:
		return "Tax could not be calculated: the tax provider rejected the API key." + stays + "update the key in Settings, then finalize again."
	case tax.ErrCodeProviderNotConfigured:
		return "Tax could not be calculated: Stripe is not connected in this mode." + stays + "connect Stripe, or choose another tax provider in Settings, which changes both live and test; then finalize again."
	case tax.ErrCodeCustomerDataInvalid:
		return "Tax could not be calculated: the customer's address or tax ID is missing or invalid." + stays + "fix it, then finalize again."
	case tax.ErrCodeJurisdictionUnsupported:
		return "Tax could not be calculated: the tax provider cannot tax the customer's region." + stays + "register for tax there, then finalize again."
	default:
		return "Tax could not be calculated, for a reason Hardcount could not tell." + stays + "finalize again later. If it fails again, the invoice's notice shows the provider's answer."
	}
}

// mintPublicTokenTx stores a hosted-page token for inv on tx when it has
// none, and returns the row. A finalized invoice always has one, the rule
// createWithLineItemsInTx applies to an invoice born finalized. The write
// leaves updated_at alone: it is part of the finalize, which stamped it.
func (s *PostgresStore) mintPublicTokenTx(ctx context.Context, tx *sql.Tx, inv domain.Invoice) (domain.Invoice, error) {
	if inv.PublicToken != "" {
		return inv, nil
	}
	encToken, tokenHash := s.encodeToken(GeneratePublicToken())
	// The hash is the token's presence: an invoice whose token could not be
	// encrypted has a hash and no readable token, and keeps the token it has.
	var out domain.Invoice
	err := tx.QueryRowContext(ctx, `
		UPDATE invoices SET public_token_encrypted = $1, public_token_hash = $2
		WHERE id = $3 AND public_token_hash IS NULL
		RETURNING `+invCols,
		postgres.NullableString(encToken), tokenHash, inv.ID,
	).Scan(s.scanInvDest(&out)...)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return inv, nil
	case postgres.IsUniqueViolation(err):
		// 256 bits of entropy make a collision astronomically unlikely. If one
		// happens, fail rather than give this invoice another's URL.
		return domain.Invoice{}, fmt.Errorf("mint public token: collision: %w", err)
	case err != nil:
		return domain.Invoice{}, fmt.Errorf("mint public token: %w", err)
	}
	return out, nil
}
