package tax

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// CalculationRecord is a provider's answer, kept in tax_calculations. Stripe
// deletes its calculations after 90 days, and this row still shows how an
// invoice's tax was worked out. It also holds when the calculation expires
// (CalculationUsableUntilSQL).
type CalculationRecord struct {
	ID          string
	TenantID    string
	InvoiceID   string // empty on a top-up's row until its create links it (invoice.LinkTaxCalculationTx), and on an earlier release's row that migration 00314 could not link
	Provider    string // none | manual | stripe_tax
	ProviderRef string // e.g. Stripe tax_calculation id; empty for providers with no durable ref
	Request     []byte // JSONB
	Response    []byte // JSONB
}

// Store saves provider answers.
type Store interface {
	RecordCalculation(ctx context.Context, tx *sql.Tx, rec CalculationRecord) (string, error)
}

// PostgresStore keeps provider answers in tax_calculations. Record opens its
// own transaction; RecordCalculation writes on the caller's.
type PostgresStore struct {
	db *postgres.DB
}

func NewPostgresStore(db *postgres.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// RecordCalculation saves rec on tx and returns the row's ID. tx must be a
// TxTenant transaction of rec's tenant, or TxBypass. An empty request or
// response is saved as {}, because the columns are NOT NULL.
func (s *PostgresStore) RecordCalculation(ctx context.Context, tx *sql.Tx, rec CalculationRecord) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("tax: RecordCalculation requires a transaction")
	}
	if rec.TenantID == "" {
		return "", fmt.Errorf("tax: RecordCalculation requires tenant_id")
	}
	if rec.Provider == "" {
		return "", fmt.Errorf("tax: RecordCalculation requires provider")
	}

	reqPayload := rec.Request
	if len(reqPayload) == 0 {
		reqPayload = []byte(`{}`)
	}
	respPayload := rec.Response
	if len(respPayload) == 0 {
		respPayload = []byte(`{}`)
	}

	var invoiceID sql.NullString
	if rec.InvoiceID != "" {
		invoiceID = sql.NullString{String: rec.InvoiceID, Valid: true}
	}

	var id string
	err := tx.QueryRowContext(ctx, `
		INSERT INTO tax_calculations
			(tenant_id, invoice_id, provider, provider_ref, request, response)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id
	`, rec.TenantID, invoiceID, rec.Provider, rec.ProviderRef, reqPayload, respPayload).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("tax: insert tax_calculations: %w", err)
	}
	return id, nil
}

// Record saves an answer in a transaction of its own and returns the row's ID.
// invoiceID is empty for a top-up, which is not stored yet. The engine's
// TaxCalculationStore asks for it.
func (s *PostgresStore) Record(ctx context.Context, tenantID, invoiceID string, req Request, res *Result) (string, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return "", fmt.Errorf("tax: begin tx: %w", err)
	}
	defer postgres.Rollback(tx)

	id, err := s.RecordCalculation(ctx, tx, RecordFromResult(tenantID, invoiceID, req, res))
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("tax: commit tx: %w", err)
	}
	return id, nil
}

// CalculationFallbackLifetime is how long a calculation counts as usable when
// its saved answer has no expiry. Stripe always sends one, so this is rarely
// needed.
const CalculationFallbackLifetime = 24 * time.Hour

// CalculationUsableUntilSQL is when Stripe stops accepting the calculation in
// row c: the expires_at of its saved answer, 90 days after it was made, or
// CalculationFallbackLifetime after the row was saved when there is none.
//
// The check before a commit and the list of commits to try again both use it,
// so they agree. The check stops an hour earlier (billing's
// taxCalculationExpiryMargin).
//
// Only a number of 1 to 12 digits that does not start with 0 counts. Stripe's
// SDK writes a missing expires_at as 0, which would mean 1970, and every
// commit would be refused. A longer number would make the query fail for every
// tenant.
var CalculationUsableUntilSQL = fmt.Sprintf(`COALESCE(
	CASE WHEN c.response->>'expires_at' ~ '^[1-9][0-9]{0,11}$'
	     THEN to_timestamp((c.response->>'expires_at')::bigint) END,
	c.created_at + interval '%d seconds')`, int64(CalculationFallbackLifetime.Seconds()))

// LookupCalculationUsableUntil returns when the invoice's calculation
// providerRef stops being usable (CalculationUsableUntilSQL), or
// errs.ErrNotFound when it has no row.
//
// It reads the oldest matching row. On old data one calculation can have
// several, and without an expiry its age counts from the first: the newest
// would make an expired calculation look fresh.
func (s *PostgresStore) LookupCalculationUsableUntil(ctx context.Context, tenantID, invoiceID, providerRef string) (time.Time, error) {
	if providerRef == "" {
		return time.Time{}, errs.ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return time.Time{}, fmt.Errorf("tax: begin tx: %w", err)
	}
	defer postgres.Rollback(tx)

	var usableUntil time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT `+CalculationUsableUntilSQL+` FROM tax_calculations c
		WHERE c.tenant_id = $1 AND c.invoice_id = $2 AND c.provider_ref = $3
		ORDER BY c.created_at ASC
		LIMIT 1
	`, tenantID, invoiceID, providerRef).Scan(&usableUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, errs.ErrNotFound
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("tax: lookup calculation expiry: %w", err)
	}
	return usableUntil, nil
}

// RecordFromResult returns the row to save for res. The manual and none
// providers have no raw request and answer, so it writes req and res as JSON
// in their place.
func RecordFromResult(tenantID, invoiceID string, req Request, res *Result) CalculationRecord {
	reqRaw := res.RequestRaw
	if len(reqRaw) == 0 {
		reqRaw = marshalJSON(req)
	}
	respRaw := res.ResponseRaw
	if len(respRaw) == 0 {
		respRaw = marshalJSON(res)
	}
	return CalculationRecord{
		TenantID:    tenantID,
		InvoiceID:   invoiceID,
		Provider:    res.Provider,
		ProviderRef: res.CalculationID,
		Request:     reqRaw,
		Response:    respRaw,
	}
}

func marshalJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}
