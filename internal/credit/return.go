package credit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
)

// A credit return gives back the credit an invoice used (ADR-132). Only a void
// makes one (ReverseForInvoiceTx). The credit goes back to the blocks it was
// drawn from, so it keeps their expiry and kind. The return is one grant row
// for the whole amount, with the voided invoice as its source. Its
// consumed_cents is the whole amount too: it raises the balance, and has
// nothing of its own left to spend.
//
// Releases before v0.13.0 also made returns when a credit note was issued on
// the invoice. Those rows stay, and a void counts them: what they returned
// (InvoiceCreditsTx) and to which blocks (invoiceRestoredTx).

// ReturnEntry is one return of the credit an invoice used.
type ReturnEntry struct {
	CustomerID string
	InvoiceID  string
	Currency   string
	// AmountCents is how much to give back. It is refused when the invoice has
	// less than that still to get back.
	AmountCents int64
	Description string
	// At is when the credit is returned; zero means clock.Now(ctx). The return
	// is dated at it, or just after the customer's latest entry when that is
	// later. That date decides which grants have expired.
	At time.Time
}

// usageDraw is one usage row of the invoice: how much credit it used, and from
// which blocks, in the order it drew on them.
type usageDraw struct {
	EntryID     string
	AmountCents int64
	Blocks      []drainedBlock
}

// restorePlan is how much of a return goes back to which block.
type restorePlan struct {
	// Legs are the parts of the return: each block and the cents that go back
	// to it, in the order they are restored.
	Legs []drainedBlock
	// OutstandingCents is what the invoice used and no earlier return has
	// given back. Legs add up to the amount asked for, or to this when it is
	// less.
	OutstandingCents int64
}

// planRestore decides which blocks a return of `amount` goes back to, last
// drawn on first: the invoice's usage rows newest first (draws comes in that
// order), and within a row its blocks from last to first.
//
// Earlier returns went back in the same order, so what they gave back
// (`restored`, per block) is the start of this walk, and is skipped. The walk
// goes on to the end after `amount` is placed, to add up OutstandingCents and
// to check every row.
//
// It refuses a usage row whose blocks do not add up to what the row used; a
// row that names no blocks adds up to 0. It also refuses earlier returns that
// gave a block back more than the invoice drew from it. Both mean the ledger
// is wrong, and placing the credit by a guess would hide that.
func planRestore(draws []usageDraw, restored map[string]int64, amount int64) (restorePlan, error) {
	var plan restorePlan
	skip := make(map[string]int64, len(restored))
	for id, c := range restored {
		if c < 0 {
			return restorePlan{}, fmt.Errorf("earlier returns restored %d to block %s", c, id)
		}
		skip[id] = c
	}
	left := amount
	perBlock := map[string]int64{}
	var order []string
	for _, d := range draws {
		var sum int64
		for _, b := range d.Blocks {
			if b.BlockID == "" || b.TakeCents <= 0 {
				return restorePlan{}, fmt.Errorf("usage row %s names a block %q with take %d", d.EntryID, b.BlockID, b.TakeCents)
			}
			var err error
			if sum, err = domain.SumCents(sum, b.TakeCents); err != nil {
				return restorePlan{}, fmt.Errorf("usage row %s: %w", d.EntryID, err)
			}
		}
		if sum != d.AmountCents {
			return restorePlan{}, fmt.Errorf("usage row %s drew %d but its blocks add up to %d", d.EntryID, d.AmountCents, sum)
		}
		for i := len(d.Blocks) - 1; i >= 0; i-- {
			b := d.Blocks[i]
			avail := b.TakeCents
			s := min(skip[b.BlockID], avail)
			skip[b.BlockID] -= s
			avail -= s
			var err error
			if plan.OutstandingCents, err = domain.SumCents(plan.OutstandingCents, avail); err != nil {
				return restorePlan{}, fmt.Errorf("usage row %s: %w", d.EntryID, err)
			}
			if left <= 0 || avail <= 0 {
				continue
			}
			take := min(avail, left)
			if _, seen := perBlock[b.BlockID]; !seen {
				order = append(order, b.BlockID)
			}
			perBlock[b.BlockID] += take
			left -= take
		}
	}
	for id, c := range skip {
		if c > 0 {
			return restorePlan{}, fmt.Errorf("earlier returns restored %d more to block %s than the invoice drew from it", c, id)
		}
	}
	for _, id := range order {
		plan.Legs = append(plan.Legs, drainedBlock{BlockID: id, TakeCents: perBlock[id]})
	}
	return plan, nil
}

// blockState is a source block as the return reads it under the customer's
// credit lock.
type blockState struct {
	ID            string
	EntryType     domain.CreditEntryType
	Currency      string
	AmountCents   int64
	ConsumedCents int64
	ExpiresAt     *time.Time
	// Held: an invoice may still draw on this grant, so the expiry sweep does
	// not write it off (domain.CreditDrawOwedSQL, ADR-071 §2).
	Held bool
	// Swept: the grant was written off already, so it has an expiry entry.
	Swept bool
}

// restoreAction is what happens to credit once it is back on its block.
type restoreAction int

const (
	// restoreLive: it can be used again.
	restoreLive restoreAction = iota
	// restoreThenExpire: the block is an expired grant, so the credit is
	// written off at once.
	restoreThenExpire
)

// classifyRestore decides whether credit given back to b can be used again, by
// the expiry sweep's rule (ADR-071 §2). It expires at once when b is a grant
// whose expires_at is before the return, unless an invoice may still draw on
// the grant (Held). A grant that was written off already (Swept) never gets
// usable credit back, Held or not.
func classifyRestore(b blockState, at time.Time) restoreAction {
	if b.EntryType == domain.CreditGrant && b.ExpiresAt != nil && b.ExpiresAt.Before(at) && (b.Swept || !b.Held) {
		return restoreThenExpire
	}
	return restoreLive
}

// ReturnCreditTx takes the customer's credit lock before it reads anything, so
// the blocks stay as read until tx ends. The caller, the void, already holds
// the invoice row: that order is the same everywhere.
//
// It writes, in this order:
//
//   - for each block, the expiry of what is left on it, when classifyRestore
//     says its credit expires and the sweep has not written it off yet; then
//     the credit put back on it;
//   - the return row;
//   - the expiry of the credit put back, where classifyRestore said so, dated
//     at the return.
//
// The balance events are queued once, for the net change.
func (s *PostgresStore) ReturnCreditTx(ctx context.Context, tx *sql.Tx, tenantID string, in ReturnEntry) (domain.CreditLedgerEntry, domain.CreditReturn, error) {
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	switch {
	case currency == "":
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("credit return for invoice %s has no currency", in.InvoiceID)
	case in.CustomerID == "" || in.InvoiceID == "":
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("credit return needs a customer and an invoice (customer %q, invoice %q)", in.CustomerID, in.InvoiceID)
	case in.AmountCents <= 0:
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("credit return for invoice %s: amount %d is not positive", in.InvoiceID, in.AmountCents)
	}
	at := in.At
	if at.IsZero() {
		at = clock.Now(ctx)
	}

	if err := s.LockCustomerCreditTx(ctx, tx, tenantID, in.CustomerID); err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}
	// Use one instant both to date the return and to judge which grants have
	// expired: after the customer's latest entry (entryDateTx). If grants were
	// judged at an earlier one, credit could go back to a grant as usable, and
	// the expiry sweep would then write it off with a date before the return.
	at, err := entryDateTx(ctx, tx, tenantID, in.CustomerID, at)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}

	row := domain.CreditLedgerEntry{
		CustomerID:              in.CustomerID,
		EntryType:               domain.CreditGrant,
		Currency:                currency,
		AmountCents:             in.AmountCents,
		Description:             in.Description,
		InvoiceID:               in.InvoiceID,
		SourceInvoiceReversalID: in.InvoiceID, // the voided invoice is the source
		CreatedAt:               at,
	}
	// One return per voided invoice (idx_credit_ledger_reversal_dedup). Check
	// before reading the draws: a second return would count the first as an
	// earlier return and fail on the amounts, with an error that hides the
	// cause.
	if err := refuseTakenSource(ctx, tx, tenantID, row); err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}

	before, err := currencyBalanceTx(ctx, tx, tenantID, in.CustomerID, currency)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}
	draws, err := invoiceDrawsTx(ctx, tx, tenantID, in.CustomerID, in.InvoiceID, currency)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}
	restored, err := invoiceRestoredTx(ctx, tx, tenantID, in.CustomerID, in.InvoiceID)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}
	plan, err := planRestore(draws, restored, in.AmountCents)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("credit return for invoice %s: %w", in.InvoiceID, err)
	}
	if in.AmountCents > plan.OutstandingCents {
		// Refuse to give back more than the invoice used and has not got back:
		// the rest has no block to go to.
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf(
			"credit return for invoice %s: %d to return, %d outstanding on the blocks it drew from; refusing to mint the difference",
			in.InvoiceID, in.AmountCents, plan.OutstandingCents)
	}

	ids := make([]string, len(plan.Legs))
	for i, l := range plan.Legs {
		ids[i] = l.BlockID
	}
	states, err := blockStatesTx(ctx, tx, tenantID, in.CustomerID, ids)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}
	for _, leg := range plan.Legs {
		b, ok := states[leg.BlockID]
		switch {
		case !ok:
			return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("credit return for invoice %s: block %s the invoice drew from is missing", in.InvoiceID, leg.BlockID)
		case b.Currency != currency:
			return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("credit return for invoice %s: block %s is in %s, the return in %s", in.InvoiceID, b.ID, b.Currency, currency)
		case b.AmountCents <= 0 || b.ConsumedCents < leg.TakeCents:
			return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("credit return for invoice %s: block %s has %d of %d consumed, less than the %d to restore", in.InvoiceID, b.ID, b.ConsumedCents, b.AmountCents, leg.TakeCents)
		}
	}
	if s.beforeRestore != nil {
		s.beforeRestore(ctx, tx)
	}

	result := domain.CreditReturn{ReturnedCents: in.AmountCents}
	type followUp struct {
		block  blockState
		take   int64
		action restoreAction
	}
	followUps := make([]followUp, 0, len(plan.Legs))
	for _, leg := range plan.Legs {
		b := states[leg.BlockID]
		action := classifyRestore(b, at)
		if action == restoreThenExpire && b.AmountCents > b.ConsumedCents {
			// Write off what is left on this grant, as the sweep would at its
			// next run. Otherwise the grant would have an expiry entry and
			// credit left.
			if _, _, err := s.expireGrantRemainderTx(ctx, tx, tenantID, in.CustomerID, b.ID, b.Currency, b.AmountCents-b.ConsumedCents, *b.ExpiresAt); err != nil {
				return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
			}
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE customer_credit_ledger
			SET consumed_cents = consumed_cents - $1
			WHERE tenant_id = $2 AND id = $3
		`, leg.TakeCents, tenantID, b.ID)
		if err != nil {
			return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("restore %d to block %s: %w", leg.TakeCents, b.ID, err)
		}
		if err := oneRowUpdated(res); err != nil {
			return domain.CreditLedgerEntry{}, domain.CreditReturn{}, fmt.Errorf("restore %d to block %s: %w", leg.TakeCents, b.ID, err)
		}
		followUps = append(followUps, followUp{block: b, take: leg.TakeCents, action: action})
	}

	row.ConsumedCents = in.AmountCents
	row.Metadata = map[string]any{"restored_blocks": plan.Legs, "restored_cents": in.AmountCents}
	out, _, err := s.insertEntryInTx(ctx, tx, tenantID, row)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}

	for _, f := range followUps {
		switch f.action {
		case restoreThenExpire:
			if _, _, err := s.expireGrantRemainderTx(ctx, tx, tenantID, in.CustomerID, f.block.ID, f.block.Currency, f.take, at); err != nil {
				return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
			}
			result.ExpiredOnReturnCents += f.take
		}
	}

	after, err := currencyBalanceTx(ctx, tx, tenantID, in.CustomerID, currency)
	if err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}
	// A return only raises the balance, unless the grant it lands on has
	// expired and its expiry takes more: then it fell by expiry.
	if err := s.emitBalanceCrossings(ctx, tx, tenantID, in.CustomerID, currency, before, after, domain.CreditBalanceExpiry); err != nil {
		return domain.CreditLedgerEntry{}, domain.CreditReturn{}, err
	}
	return out, result, nil
}

// refuseTakenSource refuses a second return for the voided invoice, with the
// error the INSERT would give. When the first return has another amount or
// currency, the error says that instead (checkSameSourceAmount).
func refuseTakenSource(ctx context.Context, tx *sql.Tx, tenantID string, row domain.CreditLedgerEntry) error {
	if err := checkSameSourceAmount(ctx, tx, tenantID, row); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM customer_credit_ledger WHERE tenant_id = $1 AND source_invoice_reversal_id = $2)`,
		tenantID, row.SourceInvoiceReversalID).Scan(&exists); err != nil {
		return fmt.Errorf("check invoice %s for a reversal: %w", row.SourceInvoiceReversalID, err)
	}
	if exists {
		return errs.AlreadyExists("invoice_reversal_source",
			"credit ledger reversal already exists for this invoice").WithCode("credit_reversal_source_taken")
	}
	return nil
}

func currencyBalanceTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, currency string) (int64, error) {
	var b int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount_cents), 0) FROM customer_credit_ledger WHERE tenant_id = $1 AND customer_id = $2 AND currency = $3`,
		tenantID, customerID, currency,
	).Scan(&b); err != nil {
		return 0, fmt.Errorf("read the %s credit balance: %w", currency, err)
	}
	return b, nil
}

// invoiceDrawsTx reads every usage row of the invoice, newest first (ids are
// xids, which sort by creation time), with no LIMIT. It refuses a row in
// another currency than the return's: an invoice uses credit only in its own
// currency.
func invoiceDrawsTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID, currency string) ([]usageDraw, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, currency, -amount_cents,
			CASE WHEN jsonb_typeof(metadata->'drained_blocks') = 'array' THEN metadata->'drained_blocks' END
		FROM customer_credit_ledger
		WHERE tenant_id = $1 AND customer_id = $2 AND invoice_id = $3 AND entry_type = $4
		ORDER BY id DESC
	`, tenantID, customerID, invoiceID, domain.CreditUsage)
	if err != nil {
		return nil, fmt.Errorf("read the draws on invoice %s: %w", invoiceID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []usageDraw
	for rows.Next() {
		var (
			d   usageDraw
			cur string
			raw []byte
		)
		if err := rows.Scan(&d.EntryID, &cur, &d.AmountCents, &raw); err != nil {
			return nil, fmt.Errorf("read the draws on invoice %s: %w", invoiceID, err)
		}
		if cur != currency {
			return nil, fmt.Errorf("invoice %s drew credit in %s, the return is in %s", invoiceID, cur, currency)
		}
		if raw != nil {
			if err := json.Unmarshal(raw, &d.Blocks); err != nil {
				return nil, fmt.Errorf("usage row %s: read drained_blocks: %w", d.EntryID, err)
			}
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the draws on invoice %s: %w", invoiceID, err)
	}
	return out, nil
}

// invoiceRestoredTx adds up, per block, what earlier returns on the invoice
// gave back (their restored_blocks).
func invoiceRestoredTx(ctx context.Context, tx *sql.Tx, tenantID, customerID, invoiceID string) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT r.value->>'block_id', SUM((r.value->>'take_cents')::bigint)::bigint
		FROM customer_credit_ledger e
		CROSS JOIN LATERAL jsonb_array_elements(
			CASE WHEN jsonb_typeof(e.metadata->'restored_blocks') = 'array'
			     THEN e.metadata->'restored_blocks' ELSE '[]'::jsonb END) AS r(value)
		WHERE e.tenant_id = $1 AND e.customer_id = $2 AND e.invoice_id = $3 AND e.entry_type = $4
		  AND (e.source_credit_note_id IS NOT NULL OR e.source_invoice_reversal_id IS NOT NULL)
		GROUP BY 1
	`, tenantID, customerID, invoiceID, domain.CreditGrant)
	if err != nil {
		return nil, fmt.Errorf("read earlier returns on invoice %s: %w", invoiceID, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var c int64
		if err := rows.Scan(&id, &c); err != nil {
			return nil, fmt.Errorf("read earlier returns on invoice %s: %w", invoiceID, err)
		}
		out[id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read earlier returns on invoice %s: %w", invoiceID, err)
	}
	return out, nil
}

// blockStatesTx reads the blocks the credit goes back to, under the customer's
// credit lock, with what classifyRestore needs: whether an invoice may still
// draw on the grant, and whether it was written off.
//
// domain.CreditDrawOwedSQL never counts the invoice the credit is given back
// for. invoice.PostgresStore.Void sets that invoice voided and clears its
// auto_charge_pending before it gives the credit back, and CreditDrawOwedSQL
// counts an invoice only while auto_charge_pending is set.
func blockStatesTx(ctx context.Context, tx *sql.Tx, tenantID, customerID string, ids []string) (map[string]blockState, error) {
	out := make(map[string]blockState, len(ids))
	rows, err := tx.QueryContext(ctx, `
		SELECT g.id, g.entry_type, g.currency, g.amount_cents, g.consumed_cents, g.expires_at,
			(g.expires_at IS NOT NULL AND `+domain.CreditDrawOwedSQL("g")+`),
			EXISTS (
				SELECT 1 FROM customer_credit_ledger e
				WHERE e.tenant_id = g.tenant_id AND e.customer_id = g.customer_id
				  AND e.entry_type = 'expiry' AND e.description = 'Expired grant ' || g.id)
		FROM customer_credit_ledger g
		WHERE g.tenant_id = $1 AND g.customer_id = $2 AND g.id = ANY($3::text[])
	`, tenantID, customerID, ids)
	if err != nil {
		return nil, fmt.Errorf("read the blocks to restore: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var b blockState
		if err := rows.Scan(&b.ID, (*string)(&b.EntryType), &b.Currency, &b.AmountCents, &b.ConsumedCents,
			&b.ExpiresAt, &b.Held, &b.Swept); err != nil {
			return nil, fmt.Errorf("read the blocks to restore: %w", err)
		}
		out[b.ID] = b
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the blocks to restore: %w", err)
	}
	return out, nil
}
