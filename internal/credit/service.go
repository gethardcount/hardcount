// Package credit keeps each customer's credit as a ledger of grants, usage,
// expiries and adjustments. A positive entry is a block of credit: usage
// invoices draw on it, and its consumed_cents says how much is gone.
package credit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// AuditTxLogger writes an audit row in the caller's tx, so a credit change and
// its audit row are saved together or not at all (ADR-090).
type AuditTxLogger interface {
	LogInTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// CustomerReader fetches a customer by id on a tenant- and mode-scoped
// transaction. Implemented by *customer.PostgresStore, wired in wire.go.
type CustomerReader interface {
	Get(ctx context.Context, tenantID, customerID string) (domain.Customer, error)
}

// LiveBalanceReader computes a customer's live balance: the balance, less what
// invoices still have to draw and the usage not yet billed. *billing.Engine
// implements it, because it must price usage the way the period close does. It
// is declared here so credit does not import billing.
type LiveBalanceReader interface {
	LiveCreditBalance(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, error)
}

type Service struct {
	store       Store
	auditLogger AuditTxLogger
	customers   CustomerReader
	live        LiveBalanceReader
}

// NewService builds the credit service. It reads the time from ctx: a
// request's instant, or the instant of the engine's work that reads a
// balance or draws one.
func NewService(store Store) *Service {
	return &Service{store: store}
}

// SetAuditLogger sets what writes the audit row of a grant or an adjustment.
// Without one, none is written.
func (s *Service) SetAuditLogger(a AuditTxLogger) { s.auditLogger = a }

// SetCustomerReader wires the customer read that Grant and Adjust run before
// writing. When unwired (narrow unit tests) the read is skipped.
func (s *Service) SetCustomerReader(r CustomerReader) { s.customers = r }

// grantCapMessage refuses more credit than domain.MaxCreditGrantCents at once.
// The field is in cents, so the message gives the limit in cents and in the
// currency's main unit.
const grantCapMessage = "cannot exceed 100000000 (1,000,000.00 in that currency)"

// requireCustomer returns a not-found error unless the customer exists in the
// caller's tenant and mode. Call it for a customer id that came from outside:
//
//   - a write would otherwise accept another tenant's customer. The ledger's
//     foreign key checks the id alone, and foreign keys ignore row-level
//     security;
//   - a read would otherwise answer 200 with zeros, because row-level security
//     hides that customer's entries.
func (s *Service) requireCustomer(ctx context.Context, tenantID, customerID string) error {
	if s.customers == nil {
		return nil
	}
	if _, err := s.customers.Get(ctx, tenantID, customerID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return errs.NotFound("customer")
		}
		return fmt.Errorf("get customer: %w", err)
	}
	return nil
}

type GrantInput struct {
	CustomerID string `json:"customer_id"`
	// Currency is the grant's ISO-4217 code (ADR-129). Required.
	Currency    string     `json:"currency"`
	AmountCents int64      `json:"amount_cents"`
	Description string     `json:"description"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`

	// GrantKind is empty, or 'promotional' for free credit, which is spent
	// before any other (ADR-078). 'commit' is refused here: only a top-up's
	// payment makes such a grant (GrantCommitForInvoiceTx).
	GrantKind domain.GrantKind `json:"grant_kind,omitempty"`
}

// normalizeCurrency validates a grant or adjustment currency the way every
// currency input is validated (domain.ValidateCurrency: required, on the
// allowlist, no zero-decimal code) and returns it uppercase (ADR-129).
func normalizeCurrency(currency string) (string, error) {
	c := strings.ToUpper(strings.TrimSpace(currency))
	if err := domain.ValidateCurrency(c); err != nil {
		return "", err
	}
	return c, nil
}

func (s *Service) Grant(ctx context.Context, tenantID string, input GrantInput) (domain.CreditLedgerEntry, error) {
	if input.CustomerID == "" {
		return domain.CreditLedgerEntry{}, errs.Required("customer_id")
	}
	currency, err := normalizeCurrency(input.Currency)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	if err := s.requireCustomer(ctx, tenantID, input.CustomerID); err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	if input.AmountCents <= 0 {
		return domain.CreditLedgerEntry{}, errs.Invalid("amount_cents", "must be greater than 0")
	}
	if input.AmountCents > domain.MaxCreditGrantCents {
		return domain.CreditLedgerEntry{}, errs.Invalid("amount_cents", grantCapMessage)
	}
	desc := strings.TrimSpace(input.Description)
	if desc == "" {
		return domain.CreditLedgerEntry{}, errs.Required("description")
	}
	if err := domain.MaxLen("description", desc, 500); err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	// A grant that has already expired is refused: it would raise the
	// balance until the next expiry sweep took it back, and the caller most
	// likely picked the wrong date. The compare is against the request's
	// instant.
	if input.ExpiresAt != nil && !input.ExpiresAt.After(clock.Now(ctx)) {
		return domain.CreditLedgerEntry{}, errs.Invalid("expires_at",
			"must be in the future — a grant that expires at or before now is dead on arrival")
	}
	// A commit made by hand would be reported as credit the customer paid for,
	// with no invoice behind it.
	switch input.GrantKind {
	case "", domain.GrantKindPromotional:
	default:
		return domain.CreditLedgerEntry{}, errs.Invalid("grant_kind",
			"must be empty or 'promotional' — commit grants are created when a top-up is paid")
	}

	return s.store.AppendEntryAudited(ctx, tenantID, domain.CreditLedgerEntry{
		CustomerID:  input.CustomerID,
		EntryType:   domain.CreditGrant,
		Currency:    currency,
		AmountCents: input.AmountCents,
		Description: desc,
		ExpiresAt:   input.ExpiresAt,
		GrantKind:   input.GrantKind,
	}, s.grantEmission(ctx))
}

// grantEmission returns the function that writes a grant's audit row. Keep the
// action, the resource type and the metadata keys: the dashboard's filters and
// badges look for them.
func (s *Service) grantEmission(ctx context.Context) func(tx *sql.Tx, out domain.CreditLedgerEntry) error {
	if s.auditLogger == nil {
		return nil
	}
	return func(tx *sql.Tx, out domain.CreditLedgerEntry) error {
		return s.auditLogger.LogInTx(ctx, tx, audit.Entry{
			Action:        domain.AuditActionGrant,
			ResourceType:  "credit",
			ResourceID:    out.ID,
			ResourceLabel: out.Description,
			Metadata:      grantAuditMetadata(out),
		})
	}
}

// grantAuditMetadata is the audit metadata of a grant or an adjustment. Keep
// the keys: the dashboard's audit log reads them, and shows the amount in
// currency.
func grantAuditMetadata(out domain.CreditLedgerEntry) map[string]any {
	return map[string]any{
		"customer_id":  out.CustomerID,
		"currency":     out.Currency,
		"amount_cents": out.AmountCents,
		"description":  out.Description,
	}
}

// GrantCommitForInvoiceTx adds the credit a paid top-up bought, in the
// transaction that records the payment, so neither is saved without the
// other. The credit never expires when expiresAt is nil.
//
// It does not check its inputs: they were checked when the invoice was made,
// and a payment that arrived must be recorded. A second grant for the same
// invoice breaks a unique index, which rolls the payment back.
func (s *Service) GrantCommitForInvoiceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID, invoiceNumber, currency string, amountCents int64, expiresAt *time.Time) (domain.CreditLedgerEntry, error) {
	desc := "Top-up"
	if invoiceNumber != "" {
		desc = fmt.Sprintf("Top-up — invoice %s", invoiceNumber)
	}
	return s.store.AppendEntryTx(ctx, tx, tenantID, domain.CreditLedgerEntry{
		CustomerID:      customerID,
		EntryType:       domain.CreditGrant,
		Currency:        currency,
		AmountCents:     amountCents,
		Description:     desc,
		InvoiceID:       invoiceID,
		ExpiresAt:       expiresAt,
		GrantKind:       domain.GrantKindCommit,
		SourceInvoiceID: invoiceID,
		CreatedAt:       clock.Now(ctx),
	})
}

// LockCustomerCreditTx takes the customer's credit lock on the caller's tx
// (Store.LockCustomerCreditTx). A top-up's payment takes it before it takes
// the tenant's next invoice number, the order every writer of both keeps.
func (s *Service) LockCustomerCreditTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string) error {
	return s.store.LockCustomerCreditTx(ctx, tx, tenantID, customerID)
}

// RevokeForTopupNoteTx is Store.RevokeForTopupNoteTx.
func (s *Service) RevokeForTopupNoteTx(ctx context.Context, tx *sql.Tx, tenantID string, revocation domain.TopupRevocation) error {
	return s.store.RevokeForTopupNoteTx(ctx, tx, tenantID, revocation)
}

// LockTopupGrantAndBalanceTx reads, on the caller's tx, the grant the top-up
// invoiceID funded and the customer's spendable balance in its currency,
// both at `at`, under the customer's credit lock. The figures stay as read
// until the tx commits, because every ledger writer takes that lock first.
// found=false when the invoice funded no grant.
func (s *Service) LockTopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (g domain.TopupGrant, spendableCents int64, found bool, err error) {
	st, found, err := s.store.LockCommitGrantTx(ctx, tx, tenantID, invoiceID, at)
	if err != nil || !found {
		return domain.TopupGrant{}, 0, found, err
	}
	spendable, err := s.store.GetSpendableBalanceTx(ctx, tx, tenantID, st.CustomerID, at)
	if err != nil {
		return domain.TopupGrant{}, 0, false, fmt.Errorf("read the spendable balance under the top-up's grant: %w", err)
	}
	return topupGrant(st), spendable[st.Currency], true, nil
}

// TopupGrantAndBalanceTx is LockTopupGrantAndBalanceTx read on tx with no
// lock, for display and the refund's preview
// (PostgresStore.ReadTopupGrantAndBalanceTx).
func (s *Service) TopupGrantAndBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, invoiceID string, at time.Time) (domain.TopupGrant, int64, bool, error) {
	st, spendable, found, err := s.store.ReadTopupGrantAndBalanceTx(ctx, tx, tenantID, invoiceID, at)
	if err != nil || !found {
		return domain.TopupGrant{}, 0, found, err
	}
	return topupGrant(st), spendable, true, nil
}

// topupGrant is the grant's state as a note on its top-up reads it.
func topupGrant(st commitGrantState) domain.TopupGrant {
	g := domain.TopupGrant{GrantID: st.GrantID, GrantedCents: st.AmountCents, RevokedByNotesCents: st.RevokedByNotesCents, PendingDrawInvoice: st.PendingDrawInvoice}
	if st.Live {
		g.LiveRemainingCents = st.Remaining()
	}
	return g
}

// ApplyToInvoice pays a usage invoice from the customer's credit, as of
// clock.Now(ctx), and returns the cents used (Store.ApplyToInvoiceAtomic).
func (s *Service) ApplyToInvoice(ctx context.Context, tenantID, customerID, invoiceID string, invoiceAmountCents int64, invoiceNumber ...string) (int64, error) {
	return s.ApplyToInvoiceAt(ctx, tenantID, customerID, invoiceID, invoiceAmountCents, time.Time{}, invoiceNumber...)
}

// ApplyToInvoiceAt is ApplyToInvoice as of `at`, which becomes the invoice's
// updated_at; zero means clock.Now(ctx). A grant that expired before `at` does
// not pay, except on the invoice of a period close or a cancel, which compares
// with its issued_at instead.
func (s *Service) ApplyToInvoiceAt(ctx context.Context, tenantID, customerID, invoiceID string, invoiceAmountCents int64, at time.Time, invoiceNumber ...string) (int64, error) {
	desc := fmt.Sprintf("Applied to invoice %s", invoiceID)
	if len(invoiceNumber) > 0 && invoiceNumber[0] != "" {
		desc = fmt.Sprintf("Applied to invoice %s", invoiceNumber[0])
	}
	return s.store.ApplyToInvoiceAtomic(ctx, tenantID, customerID, invoiceID, desc, invoiceAmountCents, at)
}

// ReverseForInvoiceTx gives back the credit a voided invoice used, on the
// void's tx, so an invoice is never voided with its credit still spent
// (ADR-132). Each part goes back to the block it was drawn from
// (ReturnCreditTx).
//
// The caller holds the invoice's row lock. Paying an invoice from credit takes
// that lock first, so no credit is drawn between the sum here and the return.
//
// An invoice's credit is given back once. A second call changes nothing and
// returns an error with the code credit_reversal_source_taken; the caller must
// fail too.
func (s *Service) ReverseForInvoiceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID, invoiceNumber string) (domain.CreditReturn, error) {
	// Take the customer's credit lock before the sum below, which decides the
	// amount returned: a ledger writer reads what it uses after the lock
	// (LockCustomerCreditTx). The void locked the invoice row first. So every
	// void of a customer's invoice takes the lock, credit or none.
	if err := s.store.LockCustomerCreditTx(ctx, tx, tenantID, customerID); err != nil {
		return domain.CreditReturn{}, err
	}
	sums, err := s.store.InvoiceCreditsTx(ctx, tx, tenantID, customerID, invoiceID)
	if err != nil {
		return domain.CreditReturn{}, fmt.Errorf("reverse credits for invoice %s: %w", invoiceID, err)
	}

	// The reversal hands the credit back in the currency it was drawn in
	// (ADR-129). The drain draws only in the invoice's currency, so every
	// usage row of one invoice shares it, and so do the credit notes that
	// returned part of it; two currencies mean the ledger is corrupt, and
	// handing back either would be a guess.
	var used *InvoiceCredits
	for i := range sums {
		if sums[i].UsedCents == 0 && sums[i].ReturnedCents == 0 {
			continue
		}
		if used != nil {
			return domain.CreditReturn{}, fmt.Errorf("reverse credits for invoice %s: its credit rows are in %s and %s; refusing to guess the currency to return", invoiceID, used.Currency, sums[i].Currency)
		}
		used = &sums[i]
	}
	if used == nil || used.UsedCents <= 0 {
		return domain.CreditReturn{}, nil // No credits were applied to this invoice
	}

	// Give back only what is still used. Credit notes of releases before
	// v0.13.0 may have given some of it back already, when the invoice was
	// unpaid. Every credit-note grant on an invoice that can be voided is of
	// that kind: the other kind was for a paid invoice, which cannot be
	// voided.
	totalUsed := used.UsedCents - used.ReturnedCents
	if totalUsed <= 0 {
		return domain.CreditReturn{}, nil // Credit notes already returned everything that was applied
	}

	desc := fmt.Sprintf("Reversed — invoice %s voided", invoiceNumber)
	if invoiceNumber == "" {
		desc = fmt.Sprintf("Reversed — invoice %s voided", invoiceID)
	}

	_, res, err := s.store.ReturnCreditTx(ctx, tx, tenantID, ReturnEntry{
		CustomerID:  customerID,
		InvoiceID:   invoiceID,
		Currency:    used.Currency,
		AmountCents: totalUsed,
		Description: desc,
		At:          clock.Now(ctx),
	})
	if err != nil {
		return domain.CreditReturn{}, err
	}
	return res, nil
}

// ExpireCredits writes off what is left of the grants past their expiry,
// except a grant an invoice may still draw on (ListExpiredGrants). It returns
// how many it expired and the errors. An error on one grant does not stop the
// others.
func (s *Service) ExpireCredits(ctx context.Context) (int, []error) {
	grants, err := s.store.ListExpiredGrants(ctx)
	if err != nil {
		return 0, []error{fmt.Errorf("list expired grants: %w", err)}
	}
	expired, rowErrs := s.processExpiry(ctx, grants, rowBudget)
	// Each counted expiry has committed (ExpireGrantAtomic's own
	// transaction).
	for i := 0; i < expired; i++ {
		recordCreditOperation("expiry")
	}
	return expired, rowErrs
}

// rowBudget bounds one grant of an expiry: its transaction, with the wait for
// the customer's credit lock. The sweep goes on with the next grant.
const rowBudget = 5 * time.Minute

// processExpiry expires each listed grant, each within limit. The list only
// names candidates: ExpireGrantAtomic reads what is left under the credit
// lock, and a grant with nothing left is not counted.
func (s *Service) processExpiry(ctx context.Context, grants []domain.CreditLedgerEntry, limit time.Duration) (int, []error) {
	var expired int
	var expiryErrs []error
	for _, g := range grants {
		rowCtx, cancel := run.Limit(ctx, limit)
		retired, err := s.store.ExpireGrantAtomic(rowCtx, g.TenantID, g.CustomerID, g.ID)
		cancel()
		if err != nil {
			expiryErrs = append(expiryErrs, fmt.Errorf("expire grant %s: %w", g.ID, err))
			continue
		}
		if retired > 0 {
			expired++
		}
	}
	return expired, expiryErrs
}

// GrantsResponse is a customer's credit blocks, and what is left of them in
// each currency. What is left is split by kind, because one total would mix
// free credit with credit the customer paid for.
type GrantsResponse struct {
	Grants              []GrantSummary      `json:"grants"`
	RemainingByCurrency []CurrencyRemaining `json:"remaining_by_currency"`
}

// CurrencyRemaining is what is left of the customer's credit in one currency:
//
//   - commit: paid for by a top-up;
//   - promotional: free;
//   - other: every other block, such as a grant with no kind or an added
//     adjustment. It is spent after promotional credit, like a commit.
type CurrencyRemaining struct {
	Currency                  string `json:"currency"`
	CommitRemainingCents      int64  `json:"commit_remaining_cents"`
	PromotionalRemainingCents int64  `json:"promotional_remaining_cents"`
	OtherRemainingCents       int64  `json:"other_remaining_cents"`
}

// ListGrants returns the customer's credit blocks and what is left in each
// currency. includeExhausted adds the blocks with nothing left.
func (s *Service) ListGrants(ctx context.Context, tenantID, customerID string, includeExhausted bool) (GrantsResponse, error) {
	if customerID == "" {
		return GrantsResponse{}, errs.Required("customer_id")
	}
	if err := s.requireCustomer(ctx, tenantID, customerID); err != nil {
		return GrantsResponse{}, err
	}
	grants, err := s.store.ListGrantSummaries(ctx, tenantID, customerID, includeExhausted)
	if err != nil {
		return GrantsResponse{}, err
	}
	resp := GrantsResponse{Grants: grants, RemainingByCurrency: []CurrencyRemaining{}}
	if resp.Grants == nil {
		resp.Grants = []GrantSummary{}
	}
	byCurrency := map[string]*CurrencyRemaining{}
	for _, g := range grants {
		if g.RemainingCents <= 0 {
			continue
		}
		r := byCurrency[g.Currency]
		if r == nil {
			r = &CurrencyRemaining{Currency: g.Currency}
			byCurrency[g.Currency] = r
		}
		var sum *int64
		switch g.GrantKind {
		case string(domain.GrantKindCommit):
			sum = &r.CommitRemainingCents
		case string(domain.GrantKindPromotional):
			sum = &r.PromotionalRemainingCents
		default:
			sum = &r.OtherRemainingCents
		}
		if *sum, err = domain.SumCents(*sum, g.RemainingCents); err != nil {
			return GrantsResponse{}, fmt.Errorf("remaining credit in %s: %w", g.Currency, err)
		}
	}
	for _, r := range byCurrency {
		resp.RemainingByCurrency = append(resp.RemainingByCurrency, *r)
	}
	sort.Slice(resp.RemainingByCurrency, func(i, j int) bool {
		return resp.RemainingByCurrency[i].Currency < resp.RemainingByCurrency[j].Currency
	})
	return resp, nil
}

// GetBalance returns the customer's balances, one per currency (ADR-129).
func (s *Service) GetBalance(ctx context.Context, tenantID, customerID string) ([]domain.CreditBalance, error) {
	if err := s.requireCustomer(ctx, tenantID, customerID); err != nil {
		return nil, err
	}
	return s.store.GetBalance(ctx, tenantID, customerID)
}

// SpendableCredit is, per currency, the credit a draw could use right now and
// what the customer's invoices still have to draw from it. "Now" is
// clock.Now(ctx), the instant bound on ctx, the same instant a draw would
// judge expiry at.
func (s *Service) SpendableCredit(ctx context.Context, tenantID, customerID string) (map[string]domain.SpendableCredit, error) {
	return s.store.GetSpendableCredit(ctx, tenantID, customerID, clock.Now(ctx))
}

// SetLiveBalanceReader wires the live figure behind LiveBalance.
func (s *Service) SetLiveBalanceReader(r LiveBalanceReader) { s.live = r }

// LiveBalance is the customer's credit right now: the balance, the usage not
// yet billed, and the estimate of what is left.
func (s *Service) LiveBalance(ctx context.Context, tenantID, customerID string) (domain.CreditLiveBalance, error) {
	if err := s.requireCustomer(ctx, tenantID, customerID); err != nil {
		return domain.CreditLiveBalance{}, err
	}
	return s.live.LiveCreditBalance(ctx, tenantID, customerID)
}

func (s *Service) ListBalances(ctx context.Context, tenantID string, filter domain.CreditBalanceFilter, limit, offset int) ([]domain.CreditBalance, int, error) {
	return s.store.ListBalances(ctx, tenantID, filter, limit, offset)
}

func (s *Service) ListEntries(ctx context.Context, filter ListFilter) ([]domain.CreditLedgerEntry, error) {
	if err := s.requireCustomer(ctx, filter.TenantID, filter.CustomerID); err != nil {
		return nil, err
	}
	return s.store.ListEntries(ctx, filter)
}

func (s *Service) CountEntries(ctx context.Context, filter ListFilter) (int, error) {
	return s.store.CountEntries(ctx, filter)
}

type AdjustInput struct {
	CustomerID string `json:"customer_id"`
	// Currency is the balance the adjustment changes (ADR-129). Required.
	Currency    string `json:"currency"`
	AmountCents int64  `json:"amount_cents"` // Positive or negative
	Description string `json:"description"`
}

func (s *Service) Adjust(ctx context.Context, tenantID string, input AdjustInput) (domain.CreditLedgerEntry, error) {
	if input.CustomerID == "" {
		return domain.CreditLedgerEntry{}, errs.Required("customer_id")
	}
	currency, err := normalizeCurrency(input.Currency)
	if err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	if err := s.requireCustomer(ctx, tenantID, input.CustomerID); err != nil {
		return domain.CreditLedgerEntry{}, err
	}
	if input.AmountCents == 0 {
		return domain.CreditLedgerEntry{}, errs.Invalid("amount_cents", "cannot be zero")
	}
	// Added credit has the same limit as a grant, against a mistyped amount. A
	// deduction needs none: the balance limits it.
	if input.AmountCents > domain.MaxCreditGrantCents {
		return domain.CreditLedgerEntry{}, errs.Invalid("amount_cents", grantCapMessage)
	}
	desc := strings.TrimSpace(input.Description)
	if desc == "" {
		return domain.CreditLedgerEntry{}, errs.Required("description")
	}

	var emit func(tx *sql.Tx, out domain.CreditLedgerEntry) error
	if s.auditLogger != nil {
		// Keep both names: the dashboard shows added credit and deductions
		// differently by them.
		action := "credit.adjustment"
		if input.AmountCents < 0 {
			action = "credit.deduction"
		}
		emit = func(tx *sql.Tx, out domain.CreditLedgerEntry) error {
			return s.auditLogger.LogInTx(ctx, tx, audit.Entry{
				Action:        action,
				ResourceType:  "credit",
				ResourceID:    out.ID,
				ResourceLabel: out.Description,
				Metadata:      grantAuditMetadata(out),
			})
		}
	}
	return s.store.AdjustAtomicAudited(ctx, tenantID, input.CustomerID, currency, desc, input.AmountCents, emit)
}
