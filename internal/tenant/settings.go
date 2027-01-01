package tenant

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/logging"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

var invoicePrefixPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,20}$`)

var settingsPhonePattern = regexp.MustCompile(`^[\+\d\s\-\(\)]{7,20}$`)

// maxTopupCreditValidDays caps topup_credit_valid_days at ten years.
const maxTopupCreditValidDays = 3650

// minCustomerTopupCents is the least customer_topup_min_cents may be. The most
// is domain.MaxCreditGrantCents, the largest credit one top-up grants: a
// smallest purchase above it would refuse every purchase.
const minCustomerTopupCents = 50

// brandColorPattern accepts a color as #rrggbb in lower case only, the one
// form the PDF code reads. The dashboard converts before it saves; an API
// client must send this form.
var brandColorPattern = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// SettingsStore reads and writes each tenant's settings.
type SettingsStore struct {
	db *postgres.DB
}

func NewSettingsStore(db *postgres.DB) *SettingsStore {
	return &SettingsStore{db: db}
}

// DefaultSettings returns the settings of a tenant that has saved none.
// SettingsStore.Get returns them when there is no row. Keep the values
// RunBootstrap inserts equal to them.
func DefaultSettings(tenantID string) domain.TenantSettings {
	return domain.TenantSettings{
		TenantID:         tenantID,
		DefaultCurrency:  "USD",
		Timezone:         "UTC",
		InvoicePrefix:    "HC",
		CreditNotePrefix: "CN",
		NetPaymentTerms:  30,
		TaxProvider:      "manual",
	}
}

// settingsColumns is the column list every settings read returns, in the
// order scanSettings reads it.
const settingsColumns = `tenant_id, default_currency, timezone, invoice_prefix, credit_note_prefix,
	net_payment_terms, tax_provider, tax_rate, COALESCE(tax_name,''), tax_inclusive,
	COALESCE(default_product_tax_code,''),
	COALESCE(company_name,''),
	COALESCE(company_address_line1,''), COALESCE(company_address_line2,''),
	COALESCE(company_city,''), COALESCE(company_state,''),
	COALESCE(company_postal_code,''), COALESCE(company_country,''),
	COALESCE(company_email,''), COALESCE(company_phone,''), COALESCE(logo_url,''),
	COALESCE(brand_color,''),
	COALESCE(tax_id,''), COALESCE(support_url,''), COALESCE(invoice_footer,''),
	credit_balance_low_threshold_cents, topup_credit_valid_days, customer_topup_min_cents,
	created_at, updated_at`

func scanSettings(row *sql.Row) (domain.TenantSettings, error) {
	var ts domain.TenantSettings
	err := row.Scan(&ts.TenantID, &ts.DefaultCurrency, &ts.Timezone, &ts.InvoicePrefix, &ts.CreditNotePrefix,
		&ts.NetPaymentTerms, &ts.TaxProvider, &ts.TaxRate, &ts.TaxName, &ts.TaxInclusive,
		&ts.DefaultProductTaxCode,
		&ts.CompanyName,
		&ts.CompanyAddressLine1, &ts.CompanyAddressLine2,
		&ts.CompanyCity, &ts.CompanyState,
		&ts.CompanyPostalCode, &ts.CompanyCountry,
		&ts.CompanyEmail, &ts.CompanyPhone, &ts.LogoURL,
		&ts.BrandColor,
		&ts.TaxID, &ts.SupportURL, &ts.InvoiceFooter,
		&ts.CreditBalanceLowThresholdCents, &ts.TopupCreditValidDays, &ts.CustomerTopupMinCents,
		&ts.CreatedAt, &ts.UpdatedAt)
	return ts, err
}

func (s *SettingsStore) Get(ctx context.Context, tenantID string) (domain.TenantSettings, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.TenantSettings{}, err
	}
	defer postgres.Rollback(tx)

	ts, err := scanSettings(tx.QueryRowContext(ctx,
		`SELECT `+settingsColumns+` FROM tenant_settings WHERE tenant_id = $1`, tenantID))

	if err == sql.ErrNoRows {
		// No row means no settings were saved yet: answer with the defaults,
		// so no caller needs to handle a missing row.
		return DefaultSettings(tenantID), nil
	}
	if err != nil {
		return domain.TenantSettings{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.TenantSettings{}, err
	}
	return ts, nil
}

// Update changes the settings an operator sets, and is their only writer. In
// one transaction it locks the row, reads it, lets change edit the values and
// writes them back. So two saves at once cannot undo each other: the second
// waits, then reads what the first wrote. If change returns an error, nothing
// is saved.
//
// change runs while the lock is held, so it must only work in memory.
//
// A missing row is inserted first, so even the first save has a row to lock.
func (s *SettingsStore) Update(ctx context.Context, tenantID string, change func(*domain.TenantSettings) error) (domain.TenantSettings, error) {
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return domain.TenantSettings{}, err
	}
	defer postgres.Rollback(tx)

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tenant_settings (tenant_id) VALUES ($1) ON CONFLICT (tenant_id) DO NOTHING`, tenantID); err != nil {
		return domain.TenantSettings{}, err
	}
	ts, err := scanSettings(tx.QueryRowContext(ctx,
		`SELECT `+settingsColumns+` FROM tenant_settings WHERE tenant_id = $1 FOR UPDATE`, tenantID))
	if err != nil {
		return domain.TenantSettings{}, err
	}
	if err := change(&ts); err != nil {
		return domain.TenantSettings{}, err
	}

	// Do not write the invoice and credit note counters here. Only
	// NextInvoiceNumberTx and NextCreditNoteNumberTx change them.
	saved, err := scanSettings(tx.QueryRowContext(ctx, `
		UPDATE tenant_settings SET
			default_currency = $2, timezone = $3, invoice_prefix = $4, credit_note_prefix = $5,
			net_payment_terms = $6, tax_provider = $7, tax_rate = $8, tax_name = $9,
			tax_inclusive = $10, default_product_tax_code = $11,
			company_name = $12,
			company_address_line1 = $13, company_address_line2 = $14,
			company_city = $15, company_state = $16,
			company_postal_code = $17, company_country = $18,
			company_email = $19, company_phone = $20,
			logo_url = $21, brand_color = $22,
			tax_id = $23, support_url = $24, invoice_footer = $25,
			credit_balance_low_threshold_cents = $26, topup_credit_valid_days = $27,
			customer_topup_min_cents = $28, updated_at = $29
		WHERE tenant_id = $1
		RETURNING `+settingsColumns,
		tenantID, ts.DefaultCurrency, ts.Timezone, ts.InvoicePrefix, ts.CreditNotePrefix,
		ts.NetPaymentTerms, ts.TaxProvider, ts.TaxRate, ts.TaxName,
		ts.TaxInclusive, ts.DefaultProductTaxCode,
		postgres.NullableString(ts.CompanyName),
		postgres.NullableString(ts.CompanyAddressLine1), postgres.NullableString(ts.CompanyAddressLine2),
		postgres.NullableString(ts.CompanyCity), postgres.NullableString(ts.CompanyState),
		postgres.NullableString(ts.CompanyPostalCode), postgres.NullableString(ts.CompanyCountry),
		postgres.NullableString(ts.CompanyEmail), postgres.NullableString(ts.CompanyPhone),
		postgres.NullableString(ts.LogoURL), postgres.NullableString(ts.BrandColor),
		postgres.NullableString(ts.TaxID), postgres.NullableString(ts.SupportURL), postgres.NullableString(ts.InvoiceFooter),
		ts.CreditBalanceLowThresholdCents, ts.TopupCreditValidDays, ts.CustomerTopupMinCents, time.Now().UTC(),
	))
	if err != nil {
		return domain.TenantSettings{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.TenantSettings{}, err
	}
	return saved, nil
}

// NextInvoiceNumberTx takes the tenant's next invoice number on the caller's
// transaction, the one that inserts the invoice. If that rolls back, the
// number is free again, so there are no gaps. Every invoice takes its number
// here.
//
// Test and live mode count separately, so test invoices use up no live
// numbers.
//
// The row's lock makes callers wait for each other, so no number is given
// twice. A tenant with no settings row gets one. Its counter starts at 2,
// because the number returned is the counter less 1.
func (s *SettingsStore) NextInvoiceNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	return s.nextInvoiceNumberInTx(ctx, tx, tenantID)
}

func (s *SettingsStore) nextInvoiceNumberInTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	col := "invoice_next_seq_test"
	if livemode {
		col = "invoice_next_seq_live"
	}
	// The column name is one of the two above, never a caller's input.
	q := `
		INSERT INTO tenant_settings (tenant_id, ` + col + `)
		VALUES ($1, 2)
		ON CONFLICT (tenant_id) DO UPDATE
			SET ` + col + ` = tenant_settings.` + col + ` + 1
		RETURNING invoice_prefix, ` + col + ` - 1
	`

	var prefix string
	var seq int
	if err := tx.QueryRowContext(ctx, q, tenantID).Scan(&prefix, &seq); err != nil {
		return "", err
	}
	return strings.ToUpper(prefix) + "-" + padSeq(seq), nil
}

// NextInvoiceSequence returns the number the next invoice in ctx's mode would
// get, without taking it. The Settings page shows it beside the prefix. An
// invoice made meanwhile may take it.
func (s *SettingsStore) NextInvoiceSequence(ctx context.Context, tenantID string) (int, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	col := "invoice_next_seq_test"
	if livemode {
		col = "invoice_next_seq_live"
	}
	// col is one of the two fixed names above, never caller input.
	var seq int
	err = tx.QueryRowContext(ctx, `SELECT `+col+` FROM tenant_settings WHERE tenant_id = $1`, tenantID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	return seq, tx.Commit()
}

// NextCreditNoteNumberTx takes the next credit note number, by the rules of
// NextInvoiceNumberTx.
func (s *SettingsStore) NextCreditNoteNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	col := "credit_note_next_seq_test"
	if livemode {
		col = "credit_note_next_seq_live"
	}
	q := `
		INSERT INTO tenant_settings (tenant_id, ` + col + `)
		VALUES ($1, 2)
		ON CONFLICT (tenant_id) DO UPDATE
			SET ` + col + ` = tenant_settings.` + col + ` + 1
		RETURNING credit_note_prefix, ` + col + ` - 1
	`

	var prefix string
	var seq int
	if err := tx.QueryRowContext(ctx, q, tenantID).Scan(&prefix, &seq); err != nil {
		return "", err
	}
	return strings.ToUpper(prefix) + "-" + padSeq(seq), nil
}

func padSeq(n int) string {
	return padInt(n, 6)
}

func padInt(n, width int) string {
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	for len(s) < width {
		s = "0" + s
	}
	return s
}

// SettingsHandler serves GET and PUT /v1/settings.
type SettingsHandler struct {
	store       *SettingsStore
	auditLogger AuditLogger
}

// AuditLogger writes an audit row in a transaction of its own. *audit.Logger
// implements it.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

func NewSettingsHandler(store *SettingsStore) *SettingsHandler {
	return &SettingsHandler{store: store}
}

// SetAuditLogger sets what records a change of the settings, with each changed
// field before and after.
func (h *SettingsHandler) SetAuditLogger(a AuditLogger) { h.auditLogger = a }

// Routes serves GET and PUT /v1/settings. The settings are shared by test and
// live mode, so the API's route table lets only a dashboard session PUT them.
func (h *SettingsHandler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", h.get)
	r.Put("/", h.upsert)
	return r
}

func (h *SettingsHandler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	ts, err := h.store.Get(r.Context(), tenantID)
	if err != nil {
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "get settings", "error", err)
		respond.InternalError(w, r)
		return
	}

	seq, err := h.store.NextInvoiceSequence(r.Context(), tenantID)
	if err != nil {
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "read next invoice sequence", "error", err)
		respond.InternalError(w, r)
		return
	}
	respond.JSON(w, http.StatusOK, SettingsResponse{TenantSettings: ts, NextInvoiceSequence: seq})
}

// SettingsResponse is the answer of both routes: the settings, and the next
// invoice number. The number is not a field of domain.TenantSettings, so a PUT
// cannot send it, and the audit row does not show an invoice made meanwhile as
// a change of settings.
type SettingsResponse struct {
	domain.TenantSettings
	NextInvoiceSequence int `json:"next_invoice_sequence"`
}

func (h *SettingsHandler) upsert(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	// Read the body before the save locks the row, so a slow client does not
	// hold the lock.
	var body json.RawMessage
	if !respond.DecodeStrict(w, r, &body) {
		return
	}
	// Read the sequence before the save, so a failed read cannot answer a save
	// that worked with an error. The save does not change it.
	seq, err := h.store.NextInvoiceSequence(r.Context(), tenantID)
	if err != nil {
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "read next invoice sequence", "error", err)
		respond.InternalError(w, r)
		return
	}

	// Decode the body over the stored settings. A field left out keeps its
	// value, and a field sent is set, even to "" or 0. The row is locked from
	// the read to the write, so two saves at once each keep the fields the
	// other sent.
	var before domain.TenantSettings
	result, err := h.store.Update(r.Context(), tenantID, func(ts *domain.TenantSettings) error {
		before = *ts
		// Copy the pointer fields: decoding a number writes into the value
		// they point at. Without a copy, before would change too, and the
		// audit row would miss the change.
		if p := ts.CreditBalanceLowThresholdCents; p != nil {
			v := *p
			before.CreditBalanceLowThresholdCents = &v
		}
		if p := ts.TopupCreditValidDays; p != nil {
			v := *p
			before.TopupCreditValidDays = &v
		}
		if p := ts.CustomerTopupMinCents; p != nil {
			v := *p
			before.CustomerTopupMinCents = &v
		}
		if err := respond.DecodeValue(body, ts, respond.ReadOnly("tenant_id", "created_at", "updated_at")); err != nil {
			return err
		}
		if key := nullForAValue(body); key != "" {
			return errs.Invalid(key, "cannot be null")
		}
		return validateSettings(ts)
	})
	var bodyErr *respond.BodyError
	switch {
	case errors.As(err, &bodyErr):
		respond.WriteBodyError(w, r, err)
		return
	case errors.Is(err, errs.ErrValidation):
		respond.FromError(w, r, err, "tenant_settings")
		return
	case err != nil:
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "update settings", "error", err)
		respond.InternalError(w, r)
		return
	}

	// Record the fields that changed. When none did, call audit.MarkSkip, or
	// mw.AuditCoverage reports this PUT as a change without an audit row.
	if changed := diffSettings(before, result); len(changed) > 0 {
		// File the row in test mode, whatever mode the operator is viewing, as
		// for other account events such as a password reset. Both modes share
		// the settings, so their changes need one place. The live-mode audit
		// log does not show them.
		_ = h.auditLogger.Log(postgres.WithLivemode(r.Context(), false), tenantID, "update", "setting", "", "Settings", map[string]any{
			"action":  "settings_updated",
			"changed": changed,
		})
	} else {
		audit.MarkSkip(r.Context())
	}

	respond.JSON(w, http.StatusOK, SettingsResponse{TenantSettings: result, NextInvoiceSequence: seq})
}

// diffSettings returns {field: {"from": old, "to": new}} for every setting
// that differs, by its name in the API. It compares the JSON of the two, so a
// new setting needs no code here. It leaves out tenant_id and the row's own
// times.
func diffSettings(before, after domain.TenantSettings) map[string]any {
	norm := func(ts domain.TenantSettings) map[string]any {
		b, err := json.Marshal(ts)
		if err != nil {
			return map[string]any{}
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return map[string]any{}
		}
		delete(m, "tenant_id")
		delete(m, "created_at")
		delete(m, "updated_at")
		return m
	}
	bm, am := norm(before), norm(after)
	changed := map[string]any{}
	for k, av := range am {
		if !reflect.DeepEqual(bm[k], av) {
			changed[k] = map[string]any{"from": bm[k], "to": av}
		}
	}
	// A setting that was cleared is missing from the new JSON.
	for k, bv := range bm {
		if _, ok := am[k]; !ok {
			changed[k] = map[string]any{"from": bv, "to": nil}
		}
	}
	return changed
}

// nullForAValue returns a key of body that sends null for a setting that
// holds a value, such as tax_rate. The decode sets it to zero, and 0% tax is
// not what null says. A pointer may be null: the threshold, the validity and
// the smallest purchase clear on it.
func nullForAValue(body []byte) string {
	var top map[string]jsontext.Value
	if json.Unmarshal(body, &top) != nil {
		return ""
	}
	t := reflect.TypeFor[domain.TenantSettings]()
	for i := range t.NumField() {
		f := t.Field(i)
		switch f.Type.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface:
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if v, ok := top[name]; ok && v.Kind() == 'n' {
			return name
		}
	}
	return ""
}

// validateSettings checks the settings, and fills in or normalizes some of
// them. Its error names the field, so the dashboard can show it beside the
// input.
func validateSettings(ts *domain.TenantSettings) error {
	// Shown on invoices, credit notes and the hosted pages as the address to
	// contact, so it gets the same check as every other address.
	ts.CompanyEmail = strings.TrimSpace(ts.CompanyEmail)
	if ts.CompanyEmail != "" {
		addr, err := domain.ValidateEmail("company_email", ts.CompanyEmail)
		if err != nil {
			return err
		}
		ts.CompanyEmail = addr
	}
	if phone := strings.TrimSpace(ts.CompanyPhone); phone != "" {
		if !settingsPhonePattern.MatchString(phone) {
			return errs.Invalid("company_phone", "must be 7-20 characters and contain only digits, spaces, +, -, (, )")
		}
	}

	if ts.DefaultCurrency == "" {
		ts.DefaultCurrency = "USD"
	}
	if ts.Timezone == "" {
		ts.Timezone = "UTC"
	}
	if ts.InvoicePrefix == "" {
		ts.InvoicePrefix = "HC"
	}
	ts.CreditNotePrefix = strings.TrimSpace(ts.CreditNotePrefix)
	if ts.CreditNotePrefix == "" {
		ts.CreditNotePrefix = "CN"
	}
	// 0 is allowed: the invoice is due at once.
	if ts.NetPaymentTerms < 0 {
		return errs.Invalid("net_payment_terms", "cannot be negative (0 = due immediately)")
	}
	// This is the balance below which credit.balance_low is sent. Refuse 0 and
	// less. Null turns the event off. A balance of 0 has an event of its own,
	// credit.balance_depleted.
	if ts.CreditBalanceLowThresholdCents != nil && *ts.CreditBalanceLowThresholdCents <= 0 {
		return errs.Invalid("credit_balance_low_threshold_cents",
			"must be greater than 0 when set (send null to turn low-balance alerts off; depletion has its own event)")
	}
	// A top-up's credit expires this many days after it is paid. The maximum
	// keeps that date one Postgres can store, so a payment never fails on it.
	if d := ts.TopupCreditValidDays; d != nil && (*d < 1 || *d > maxTopupCreditValidDays) {
		return errs.Invalid("topup_credit_valid_days",
			fmt.Sprintf("must be between 1 and %d days; leave it unset for credit that never expires", maxTopupCreditValidDays))
	}
	// Refuse less than 50, Stripe's smallest charge in USD and EUR
	// (docs.stripe.com/currencies): no card could pay it. Some currencies have
	// a higher minimum. That is not checked here; Stripe refuses the payment.
	if m := ts.CustomerTopupMinCents; m != nil && (*m < minCustomerTopupCents || *m > domain.MaxCreditGrantCents) {
		return errs.Invalid("customer_topup_min_cents",
			fmt.Sprintf("must be from %d to %d; leave it unset to stop customers buying credit from their link", minCustomerTopupCents, domain.MaxCreditGrantCents))
	}

	// Store the currency in capitals. Queries compare it exactly, and "usd"
	// would match nothing.
	ts.DefaultCurrency = strings.ToUpper(strings.TrimSpace(ts.DefaultCurrency))
	if err := domain.ValidateCurrency(ts.DefaultCurrency); err != nil {
		return errs.Invalid("default_currency", err.Error())
	}
	// Refuse a time zone that cannot be loaded, because every billing date is
	// worked out in it (ADR-058). Refuse "Local" too: it loads, but means
	// whatever zone the server runs in.
	if ts.Timezone == "Local" {
		return errs.Invalid("timezone", "must be a fixed IANA zone name (e.g. 'America/New_York', 'UTC'), not 'Local'")
	}
	if _, err := time.LoadLocation(ts.Timezone); err != nil {
		return errs.Invalid("timezone", "must be a valid IANA zone name (e.g. 'America/New_York', 'Asia/Kolkata', 'UTC')")
	}
	// Limit the prefix to characters that are safe in a file name, a PDF and
	// an email, because every invoice number starts with it. Store it in
	// capitals, as numbers print it and as the Settings form requires.
	ts.InvoicePrefix = strings.ToUpper(strings.TrimSpace(ts.InvoicePrefix))
	if !invoicePrefixPattern.MatchString(ts.InvoicePrefix) {
		return errs.Invalid("invoice_prefix", "must be 1-20 characters: letters, digits, and hyphens only")
	}
	// Same rule for credit note numbers: they go into the same places.
	ts.CreditNotePrefix = strings.ToUpper(ts.CreditNotePrefix)
	if !invoicePrefixPattern.MatchString(ts.CreditNotePrefix) {
		return errs.Invalid("credit_note_prefix", "must be 1-20 characters: letters, digits, and hyphens only")
	}
	// Invoices and credit notes count separately, so one prefix for both
	// would give an invoice and a credit note the same number.
	if ts.CreditNotePrefix == ts.InvoicePrefix {
		return errs.Invalid("credit_note_prefix", "must differ from the invoice prefix")
	}
	if ts.NetPaymentTerms > 365 {
		return errs.Invalid("net_payment_terms", "cannot exceed 365 days")
	}
	if err := domain.MaxLen("company_name", ts.CompanyName, 255); err != nil {
		return err
	}
	// Refuse control characters. The name is the sender's name of every email,
	// and a line break there could add headers to the email. The email sender
	// encodes the name too.
	if strings.ContainsFunc(ts.CompanyName, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return errs.Invalid("company_name", "must not contain control characters or line breaks")
	}
	if err := domain.MaxLen("company_address_line1", ts.CompanyAddressLine1, 200); err != nil {
		return err
	}
	if err := domain.MaxLen("company_address_line2", ts.CompanyAddressLine2, 200); err != nil {
		return err
	}
	if err := domain.MaxLen("company_city", ts.CompanyCity, 100); err != nil {
		return err
	}
	if err := domain.MaxLen("company_state", ts.CompanyState, 100); err != nil {
		return err
	}
	if err := domain.MaxLen("company_postal_code", ts.CompanyPostalCode, 20); err != nil {
		return err
	}
	ts.CompanyCountry = strings.ToUpper(strings.TrimSpace(ts.CompanyCountry))
	if ts.CompanyCountry != "" && !iso3166Alpha2.MatchString(ts.CompanyCountry) {
		return errs.Invalid("company_country", "must be an ISO-3166 alpha-2 country code (e.g. 'IN', 'US')")
	}
	if err := domain.MaxLen("tax_id", ts.TaxID, 50); err != nil {
		return err
	}
	if url := strings.TrimSpace(ts.SupportURL); url != "" {
		if err := domain.MaxLen("support_url", url, 500); err != nil {
			return err
		}
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			return errs.Invalid("support_url", "must start with http:// or https://")
		}
	}
	ts.BrandColor = strings.ToLower(strings.TrimSpace(ts.BrandColor))
	if ts.BrandColor != "" && !brandColorPattern.MatchString(ts.BrandColor) {
		return errs.Invalid("brand_color", "must be a 7-character hex like #1f6feb")
	}
	if err := domain.MaxLen("invoice_footer", ts.InvoiceFooter, 1000); err != nil {
		return err
	}
	if ts.TaxProvider == "" {
		ts.TaxProvider = "manual"
	}
	switch ts.TaxProvider {
	case "none", "manual", "stripe_tax":
	default:
		return errs.Invalid("tax_provider", "must be 'none', 'manual', or 'stripe_tax'")
	}
	if ts.TaxRate < 0 || ts.TaxRate > 100 {
		return errs.Invalid("tax_rate", "must be from 0 to 100 (for 18.5% enter 18.5)")
	}
	ts.DefaultProductTaxCode = strings.TrimSpace(ts.DefaultProductTaxCode)
	if err := domain.ValidateStripeTaxCode("default_product_tax_code", ts.DefaultProductTaxCode); err != nil {
		return err
	}
	// With Stripe Tax and no tax code set, use Stripe's code for software as a
	// service, business use.
	if ts.TaxProvider == "stripe_tax" && ts.DefaultProductTaxCode == "" {
		ts.DefaultProductTaxCode = "txcd_10103001"
	}
	return nil
}

// iso3166Alpha2 matches two capital letters. It catches a typo in form, not a
// country that does not exist.
var iso3166Alpha2 = regexp.MustCompile(`^[A-Z]{2}$`)
