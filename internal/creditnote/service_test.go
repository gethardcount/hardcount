package creditnote

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

type memStore struct {
	// invoices, when set, lets issuing mark a note as owing its tax reversal
	// the way the real issue statement does (it reads the note's invoice).
	invoices  *memInvoiceReader
	notes     map[string]domain.CreditNote
	lineItems map[string][]domain.CreditNoteLineItem
	// setPendingCalls counts SetTaxReversalPending writes. The real store
	// bumps updated_at on every UPDATE, and the reversal scan's 24h window
	// keys on updated_at — so a write issued when the marker is ALREADY
	// false is not harmless: it refreshes the row's own eligibility and the
	// sweep never converges. This fake cannot model updated_at, so the
	// write count is the faithful stand-in.
	setPendingCalls int
	// setPendingErr, when set, makes SetTaxReversalPending fail — the
	// promote-write-fails path of the reversal sweep.
	setPendingErr error
}

func newMemStore() *memStore {
	return &memStore{
		notes:     make(map[string]domain.CreditNote),
		lineItems: make(map[string][]domain.CreditNoteLineItem),
	}
}

// insert stores cn as the real store's insert does.
func (m *memStore) insert(ctx context.Context, tenantID string, cn domain.CreditNote) (domain.CreditNote, error) {
	cn.ID = fmt.Sprintf("hc_cn_%d", len(m.notes)+1)
	cn.TenantID = tenantID
	// Mirrors the real Postgres store, which reads clock.Now(ctx): the
	// instant bound on ctx. A fake that hardcodes time.Now() would silently
	// pass a binding test that the real store would fail.
	cn.CreatedAt = clock.Now(ctx)
	cn.UpdatedAt = cn.CreatedAt
	m.notes[cn.ID] = cn
	return cn, nil
}

// CreateUnderInvoiceLockTxAudited mirrors the real store: emit fires once,
// with the CREATED row, only after a successful insert; an emit error fails
// the create. The double has no real tx and cannot roll back; real shared
// fate is pinned by the real-Postgres integration test.
func (m *memStore) CreateUnderInvoiceLockTxAudited(ctx context.Context, _ *sql.Tx, tenantID, invoiceID string, lines []domain.CreditNoteLineItem, build func(tx *sql.Tx, existing []domain.CreditNote) (domain.CreditNote, error), emit func(tx *sql.Tx, created domain.CreditNote) error) (domain.CreditNote, error) {
	created, err := m.createUnderInvoiceLock(ctx, tenantID, invoiceID, lines, build)
	if err != nil {
		return domain.CreditNote{}, err
	}
	if emit != nil {
		if err := emit(nil, created); err != nil {
			delete(m.notes, created.ID)
			delete(m.lineItems, created.ID)
			return domain.CreditNote{}, err
		}
	}
	return created, nil
}

func (m *memStore) createUnderInvoiceLock(ctx context.Context, tenantID, invoiceID string, lines []domain.CreditNoteLineItem, build func(tx *sql.Tx, existing []domain.CreditNote) (domain.CreditNote, error)) (domain.CreditNote, error) {
	var existing []domain.CreditNote
	for _, cn := range m.notes {
		if cn.TenantID == tenantID && cn.InvoiceID == invoiceID {
			existing = append(existing, cn)
		}
	}
	cn, err := build(nil, existing)
	if err != nil {
		return domain.CreditNote{}, err
	}
	created, err := m.insert(ctx, tenantID, cn)
	if err != nil {
		return domain.CreditNote{}, err
	}
	// Lines land with the header, mirroring the real store's single-tx write.
	for _, line := range lines {
		line.ID = fmt.Sprintf("hc_cnli_%d", len(m.lineItems[created.ID])+1)
		line.TenantID = tenantID
		line.CreditNoteID = created.ID
		m.lineItems[created.ID] = append(m.lineItems[created.ID], line)
	}
	return created, nil
}

// CreateUnderInvoiceLockDynamicTx mirrors the real store's dynamic-lines
// variant on the in-memory double (no real locks — the relief lock
// discipline is proven against real Postgres).
func (m *memStore) CreateUnderInvoiceLockDynamicTx(ctx context.Context, _ *sql.Tx, tenantID, invoiceID string, numbers NumberGenerator, build func(existing []domain.CreditNote) (domain.CreditNote, []domain.CreditNoteLineItem, error)) (domain.CreditNote, error) {
	var lines []domain.CreditNoteLineItem
	created, err := m.createUnderInvoiceLock(ctx, tenantID, invoiceID, nil, func(_ *sql.Tx, existing []domain.CreditNote) (domain.CreditNote, error) {
		cn, ls, err := build(existing)
		if err != nil {
			return cn, err
		}
		lines = ls
		cn.CreditNoteNumber, err = nextNumberTx(ctx, nil, tenantID, numbers)
		return cn, err
	})
	if err != nil {
		return domain.CreditNote{}, err
	}
	for _, line := range lines {
		line.ID = fmt.Sprintf("hc_cnli_%d", len(m.lineItems[created.ID])+1)
		line.TenantID = tenantID
		line.CreditNoteID = created.ID
		m.lineItems[created.ID] = append(m.lineItems[created.ID], line)
	}
	return created, nil
}

// InvoiceTaxRecordTx reads the record from the invoice reader, as the real
// store reads the invoice's row. The double stores no Stripe Tax lines, so
// its notes go flat; line mode is tested on Postgres.
func (m *memStore) InvoiceTaxRecordTx(_ context.Context, _ *sql.Tx, invoiceID string) (domain.InvoiceTaxRecord, error) {
	var rec domain.InvoiceTaxRecord
	if m.invoices != nil {
		inv := m.invoices.invoices[invoiceID]
		rec.Provider, rec.CalculationID, rec.TransactionID = inv.TaxProvider, inv.TaxCalculationID, inv.TaxTransactionID
	}
	return rec, nil
}

// CardRefundsTx sums the in-memory notes' card refunds by the one
// definition's first column; the double records no refunds made in Stripe.
func (m *memStore) CardRefundsTx(_ context.Context, _ *sql.Tx, invoiceID, _ string) (CardRefunds, error) {
	var out CardRefunds
	for _, cn := range m.notes {
		if cn.InvoiceID == invoiceID && cn.Status != domain.CreditNoteVoided {
			out.NotesCents += cn.RefundAmountCents
		}
	}
	return out, nil
}

func (m *memStore) Get(ctx context.Context, tenantID, id string) (domain.CreditNote, error) {
	// The real store's query is refused once ctx has ended (database/sql).
	if err := ctx.Err(); err != nil {
		return domain.CreditNote{}, err
	}
	cn, ok := m.notes[id]
	if !ok || cn.TenantID != tenantID {
		return domain.CreditNote{}, errs.ErrNotFound
	}
	return cn, nil
}

// Stats is not used by the service tests; the real query is tested against
// Postgres (stats_integration_test.go).
func (m *memStore) Count(ctx context.Context, filter ListFilter) (int, error) {
	f := filter
	f.Limit, f.Offset = 0, 0
	cns, err := m.List(ctx, f)
	return len(cns), err
}

func (m *memStore) Stats(_ context.Context, _ string) (Stats, error) {
	return Stats{}, nil
}

func (m *memStore) List(_ context.Context, filter ListFilter) ([]domain.CreditNote, error) {
	var result []domain.CreditNote
	for _, cn := range m.notes {
		if cn.TenantID != filter.TenantID {
			continue
		}
		if filter.InvoiceID != "" && cn.InvoiceID != filter.InvoiceID {
			continue
		}
		result = append(result, cn)
	}
	return result, nil
}

// ListIssuedByInvoice mirrors the store's filter over the double's notes.
func (m *memStore) ListIssuedByInvoice(_ context.Context, tenantID, invoiceID string) ([]domain.CreditNote, error) {
	var result []domain.CreditNote
	for _, cn := range m.notes {
		if cn.TenantID == tenantID && cn.InvoiceID == invoiceID && cn.Status == domain.CreditNoteIssued {
			result = append(result, cn)
		}
	}
	return result, nil
}

// InvoiceSums mirrors the store's filters over the double's notes. The
// filters themselves are checked against Postgres in
// invoice_sums_differential_integration_test.go.
func (m *memStore) InvoiceSums(_ context.Context, tenantID, invoiceID string) (InvoiceSums, error) {
	var sums InvoiceSums
	for _, cn := range m.notes {
		if cn.TenantID != tenantID || cn.InvoiceID != invoiceID {
			continue
		}
		if cn.Status == domain.CreditNoteIssued {
			sums.IssuedCents += cn.TotalCents
		}
	}
	return sums, nil
}

// NOTE: no UpdateStatus on the double — the unguarded status writer was deleted
// with the ADR-090 void emission; every status write is a CAS.

// transition is TransitionStatusTx's compare-and-swap.
func (m *memStore) transition(ctx context.Context, tenantID, id string, from, to domain.CreditNoteStatus) (bool, error) {
	cn, ok := m.notes[id]
	if !ok || cn.TenantID != tenantID {
		return false, errs.ErrNotFound
	}
	if cn.Status != from {
		return false, nil // lost the CAS — already transitioned
	}
	cn.Status = to
	now := clock.Now(ctx)
	if to == domain.CreditNoteIssued {
		cn.IssuedAt = &now
		// As the real issue statement: a note with an amount, on an invoice
		// Stripe Tax calculated or recorded (with or without tax), is marked
		// as owing its tax reversal. Tests that
		// depend on it hand the store their invoices (m.invoices).
		cn.TaxReversalPending = false
		if m.invoices != nil && cn.TotalCents > 0 {
			if inv, ok := m.invoices.invoices[cn.InvoiceID]; ok {
				cn.TaxReversalPending = inv.TaxProvider == "stripe_tax" &&
					(inv.TaxCalculationID != "" || inv.TaxTransactionID != "")
			}
		}
	}
	if to == domain.CreditNoteVoided {
		cn.VoidedAt = &now
	}
	m.notes[id] = cn
	return true, nil
}

func (m *memStore) UpdateRefundStatus(ctx context.Context, tenantID, id string, status domain.RefundStatus, stripeRefundID string) error {
	return m.UpdateRefundStatusAudited(ctx, tenantID, id, RefundStatusWrite{Status: status, StripeRefundID: stripeRefundID}, nil)
}

// UpdateRefundStatusAudited mirrors the REAL store's attempt-scoped write
// rules — identity and counter CAS, the answer's counter move, same-value
// no-op, same-identity regression guard with the ProviderRead bypass — not
// just its happy path. The fake-fidelity rule:
// a service test passing against a laxer fake would assert nothing about the
// paths that matter (retry_guard_integration_test.go pins the real SQL).
func (m *memStore) UpdateRefundStatusAudited(ctx context.Context, tenantID, id string, w RefundStatusWrite, emit func(tx *sql.Tx, updated domain.CreditNote, prior domain.RefundStatus, changed bool) error) error {
	if err := w.validate(); err != nil {
		return err
	}
	// The real store's BeginTx is refused once ctx has ended (database/sql).
	if err := ctx.Err(); err != nil {
		return err
	}
	cn, ok := m.notes[id]
	if !ok || cn.TenantID != tenantID {
		return errs.ErrNotFound
	}
	prior := cn.RefundStatus
	priorRefundID := cn.StripeRefundID
	priorUnknownKey := cn.RefundUnknownKey
	priorSeq := cn.RefundAttemptSeq
	skip, stale := false, false
	if cn.StripeRefundID != w.ExpectedPriorRefundID || cn.RefundAttemptSeq != w.ExpectedSeq ||
		(w.ExpectedStatus != "" && cn.RefundStatus != w.ExpectedStatus) {
		skip, stale = true, true // stale writer: identity, counter or status moved
	} else {
		newID := cn.StripeRefundID
		if w.StripeRefundID != "" {
			newID = w.StripeRefundID
		}
		sameIdentity := newID == cn.StripeRefundID
		if sameIdentity && ((w.Status == prior && !w.Answer) || (!w.ProviderRead && refundStatusRegression(prior, w.Status))) {
			skip = true
		}
	}
	if !skip {
		if w.Answer {
			cn.RefundAttemptSeq++
		}
		cn.RefundStatus = w.Status
		if w.StripeRefundID != "" {
			cn.StripeRefundID = w.StripeRefundID
		}
		cn.RefundUnknownKey = w.UnknownKey
		m.notes[id] = cn
	}
	changed := cn.RefundStatus != prior || cn.StripeRefundID != priorRefundID
	// Mirrors the real store: emit ALWAYS runs (with `changed`); the caller
	// decides whether the fact is audit-worthy.
	if emit != nil {
		if err := emit(nil, cn, prior, changed); err != nil {
			// roll the fake write back for shared-fate fidelity
			cn.RefundStatus = prior
			cn.StripeRefundID = priorRefundID
			cn.RefundUnknownKey = priorUnknownKey
			cn.RefundAttemptSeq = priorSeq
			m.notes[id] = cn
			return err
		}
	}
	if stale {
		return refundNotRecorded(ctx, id, w, cn.StripeRefundID)
	}
	return nil
}

// Audited fake mirrors the real store: emit fires only when the status
// actually flipped; a nil tx is fine for content-level unit tests.
func (m *memStore) ApplyRefundWebhookStatusAudited(ctx context.Context, tenantID, stripeRefundID string, status domain.RefundStatus, emit func(tx *sql.Tx, cn domain.CreditNote) error) error {
	var before domain.RefundStatus
	var match domain.CreditNote
	found := false
	for _, cn := range m.notes {
		if cn.TenantID == tenantID && cn.StripeRefundID == stripeRefundID {
			before, match, found = cn.RefundStatus, cn, true
			break
		}
	}
	if err := m.ApplyRefundWebhookStatus(ctx, tenantID, stripeRefundID, status); err != nil {
		return err
	}
	if emit != nil && found {
		for _, cn := range m.notes {
			if cn.TenantID == tenantID && cn.StripeRefundID == stripeRefundID && cn.RefundStatus != before {
				match.RefundStatus = cn.RefundStatus
				if err := emit(nil, match); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

func (m *memStore) ApplyRefundWebhookStatus(_ context.Context, tenantID, stripeRefundID string, status domain.RefundStatus) error {
	for id, cn := range m.notes {
		if cn.TenantID != tenantID || cn.StripeRefundID != stripeRefundID {
			continue
		}
		// failed-absorbing precedence (mirrors the ApplyRefundWebhookStatus SQL):
		// failed never changes; succeeded yields only to failed; pending yields to any terminal.
		// unknown is never moved by a webhook: its stored id is a dead refund.
		if cn.RefundStatus == domain.RefundFailed || cn.RefundStatus == domain.RefundUnknown {
			return nil
		}
		if cn.RefundStatus == domain.RefundSucceeded && status != domain.RefundFailed {
			return nil
		}
		cn.RefundStatus = status
		m.notes[id] = cn
		return nil
	}
	return errs.ErrNotFound
}

func (m *memStore) SetTaxTransaction(_ context.Context, tenantID, id, taxTransactionID string) error {
	cn, ok := m.notes[id]
	if !ok || cn.TenantID != tenantID {
		return errs.ErrNotFound
	}
	cn.TaxTransactionID = taxTransactionID
	cn.TaxReversalPending = false // one write, as in the real store
	cn.TaxReversalError, cn.TaxReversalNextTryAt = "", nil
	m.notes[id] = cn
	return nil
}

// timePasses makes every note's next reversal try due.
func (m *memStore) timePasses() {
	past := time.Now().Add(-time.Minute)
	for id, cn := range m.notes {
		if cn.TaxReversalNextTryAt != nil {
			cn.TaxReversalNextTryAt = &past
			m.notes[id] = cn
		}
	}
}

// RecordTaxReversalFailure writes only while the reversal is owed and not
// stored, as the real store's WHERE does.
func (m *memStore) RecordTaxReversalFailure(_ context.Context, tenantID, id, message string, next time.Time) error {
	cn, ok := m.notes[id]
	if ok && cn.TenantID == tenantID && cn.TaxReversalPending && cn.TaxTransactionID == "" {
		cn.TaxReversalError, cn.TaxReversalNextTryAt = message, &next
		m.notes[id] = cn
	}
	return nil
}

func (m *memStore) ListLineItems(_ context.Context, _, creditNoteID string) ([]domain.CreditNoteLineItem, error) {
	return m.lineItems[creditNoteID], nil
}

// LockInvoiceTx takes no lock: the in-memory double is single-threaded.
func (m *memStore) LockInvoiceTx(context.Context, *sql.Tx, string, string) error { return nil }

// The relief's card sum and the move of a failed refund are SQL rules,
// proven on the real store; the in-memory double holds neither.
func (m *memStore) StripeRefundedOutsideNotesTx(context.Context, *sql.Tx, string, string) (int64, error) {
	return 0, nil
}

// ClaimRefundForRetry mirrors the real store's CAS: status to unknown with
// key, while the status, refund id and counter are the ones read.
func (m *memStore) ClaimRefundForRetry(_ context.Context, tenantID, id, refundID string, status domain.RefundStatus, seq int64, key string) (bool, error) {
	cn, ok := m.notes[id]
	if !ok || cn.TenantID != tenantID || cn.Status != domain.CreditNoteIssued || cn.RefundStatus != status ||
		cn.RefundAmountCents <= 0 || cn.StripeRefundID != refundID || cn.RefundAttemptSeq != seq {
		return false, nil
	}
	cn.RefundStatus, cn.RefundUnknownKey = domain.RefundUnknown, key
	m.notes[id] = cn
	return true, nil
}

func (m *memStore) ReturnRefundAnotherWayTx(context.Context, *sql.Tx, string, int64) (bool, error) {
	return false, fmt.Errorf("memStore: returned another way is proven on the real store")
}

// BeginTx returns a nil *sql.Tx: the in-memory double has no real DB, so the
// coordinator-tx ATOMICITY is exercised by the real-Postgres test, not here.
// The *Tx methods below ignore the (nil) tx, mutating the map directly.
func (m *memStore) BeginTx(_ context.Context, _ string) (*sql.Tx, error) {
	return nil, nil
}

func (m *memStore) TransitionStatusTx(ctx context.Context, _ *sql.Tx, tenantID, id string, from, to domain.CreditNoteStatus, reverseTax bool) (bool, error) {
	won, err := m.transition(ctx, tenantID, id, from, to)
	if won && to == domain.CreditNoteIssued && !reverseTax {
		cn := m.notes[id]
		cn.TaxReversalPending = false
		m.notes[id] = cn
	}
	return won, err
}

func (m *memStore) SetTaxReversalPending(_ context.Context, tenantID, id string, pending bool) error {
	m.setPendingCalls++
	if m.setPendingErr != nil {
		return m.setPendingErr
	}
	cn, ok := m.notes[id]
	if !ok || cn.TenantID != tenantID {
		return errs.ErrNotFound
	}
	cn.TaxReversalPending = pending
	m.notes[id] = cn
	return nil
}

func (m *memStore) ListPendingCreditNoteTaxReversal(_ context.Context, _ int, _ bool) ([]domain.CreditNote, error) {
	var out []domain.CreditNote
	for _, cn := range m.notes {
		if cn.Status != domain.CreditNoteIssued {
			continue
		}
		// As the real store: marked, and the invoice has a tax transaction.
		// Tests that list hand the store their invoices (m.invoices).
		if !cn.TaxReversalPending || m.invoices == nil {
			continue
		}
		if cn.TaxReversalNextTryAt != nil && cn.TaxReversalNextTryAt.After(time.Now()) {
			continue // not due yet
		}
		if inv, ok := m.invoices.invoices[cn.InvoiceID]; ok && inv.TaxTransactionID != "" {
			out = append(out, cn)
		}
	}
	return out, nil
}

// fakeCNNumbers is the test NumberGenerator — the service now REQUIRES one
// (no synthesized fallback), matching the invoice-numbering contract.
type fakeCNNumbers struct {
	n   int
	err error
}

func (f *fakeCNNumbers) NextCreditNoteNumberTx(_ context.Context, _ *sql.Tx, _ string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.n++
	return fmt.Sprintf("CN-TEST-%04d", f.n), nil
}

type memInvoiceReader struct {
	invoices  map[string]domain.Invoice
	lineItems map[string][]domain.InvoiceLineItem
}

func (m *memInvoiceReader) Get(_ context.Context, tenantID, id string) (domain.Invoice, error) {
	inv, ok := m.invoices[id]
	if !ok || inv.TenantID != tenantID {
		return domain.Invoice{}, errs.ErrNotFound
	}
	return inv, nil
}

func (m *memInvoiceReader) ListLineItems(_ context.Context, _, invoiceID string) ([]domain.InvoiceLineItem, error) {
	return m.lineItems[invoiceID], nil
}

// GetTx and ListLineItemsTx ignore the tx: the in-memory double has one copy
// of each invoice.
func (m *memInvoiceReader) GetTx(ctx context.Context, _ *sql.Tx, tenantID, id string) (domain.Invoice, error) {
	return m.Get(ctx, tenantID, id)
}

func (m *memInvoiceReader) ListLineItemsTx(ctx context.Context, _ *sql.Tx, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error) {
	return m.ListLineItems(ctx, tenantID, invoiceID)
}

func (m *memInvoiceReader) LockForCreditNoteTx(ctx context.Context, _ *sql.Tx, tenantID, id string) (domain.Invoice, error) {
	return m.Get(ctx, tenantID, id)
}

func (m *memInvoiceReader) DisputesTx(context.Context, *sql.Tx, string, string) ([]domain.InvoiceDispute, error) {
	return nil, nil
}
