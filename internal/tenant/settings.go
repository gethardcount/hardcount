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

// brandColorPattern accepts the lowercase 7-char hex form (#rrggbb). Short
// form (#rgb), uppercase, and alpha (#rrggbbaa) are rejected so we keep the
// downstream PDF parser trivially simple (3×hex pairs). UI normalizes on
// save; API clients must pre-normalize.
var brandColorPattern = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// SettingsStore handles tenant settings CRUD.
type SettingsStore struct {
	db *postgres.DB
}

func NewSettingsStore(db *postgres.DB) *SettingsStore {
	return &SettingsStore{db: db}
}

// ListTenantIDs enumerates every tenant. Used by background schedulers
// (dunning sweep, approaching-due reminders) that must iterate all tenants
// and cannot carry a per-tenant context. The tenants table itself has no
// RLS, so this query runs on the bare pool without a transaction.
func (s *SettingsStore) ListTenantIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.Pool.QueryContext(ctx, `SELECT id FROM tenants`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DefaultSettings returns a fresh TenantSettings populated with
// Hardcount defaults. Single source of truth for "what does an
// uninitialized tenant look like" — used by SettingsStore.Get
// when no row exists yet AND by bootstrap when seeding a new
// tenant. Pulling this here means the engine path and the API
// handler path produce identical defaults; pre-fix only the API
// handler synthesized them (line 333), so the engine path saw
// ErrNotFound and silently zero-taxed instead.
func DefaultSettings(tenantID string) domain.TenantSettings {
	return domain.TenantSettings{
		TenantID:         tenantID,
		DefaultCurrency:  "USD",
		Timezone:         "UTC",
		InvoicePrefix:    "HC",
		CreditNotePrefix: "CN",
		NetPaymentTerms:  30,
		TaxProvider:      "manual",
		TaxOnFailure:     "block",
	}
}

// settingsColumns is the column list every settings read returns, in the
// order scanSettings reads it.
const settingsColumns = `tenant_id, default_currency, timezone, invoice_prefix, credit_note_prefix,
	net_payment_terms, tax_provider, tax_rate, COALESCE(tax_name,''), tax_inclusive,
	COALESCE(default_product_tax_code,''), tax_on_failure,
	COALESCE(company_name,''),
	COALESCE(company_address_line1,''), COALESCE(company_address_line2,''),
	COALESCE(company_city,''), COALESCE(company_state,''),
	COALESCE(company_postal_code,''), COALESCE(company_country,''),
	COALESCE(company_email,''), COALESCE(company_phone,''), COALESCE(logo_url,''),
	COALESCE(brand_color,''),
	COALESCE(tax_id,''), COALESCE(support_url,''), COALESCE(invoice_footer,''),
	credit_balance_low_threshold_cents, topup_credit_valid_days, created_at, updated_at`

func scanSettings(row *sql.Row) (domain.TenantSettings, error) {
	var ts domain.TenantSettings
	err := row.Scan(&ts.TenantID, &ts.DefaultCurrency, &ts.Timezone, &ts.InvoicePrefix, &ts.CreditNotePrefix,
		&ts.NetPaymentTerms, &ts.TaxProvider, &ts.TaxRate, &ts.TaxName, &ts.TaxInclusive,
		&ts.DefaultProductTaxCode, &ts.TaxOnFailure,
		&ts.CompanyName,
		&ts.CompanyAddressLine1, &ts.CompanyAddressLine2,
		&ts.CompanyCity, &ts.CompanyState,
		&ts.CompanyPostalCode, &ts.CompanyCountry,
		&ts.CompanyEmail, &ts.CompanyPhone, &ts.LogoURL,
		&ts.BrandColor,
		&ts.TaxID, &ts.SupportURL, &ts.InvoiceFooter,
		&ts.CreditBalanceLowThresholdCents, &ts.TopupCreditValidDays, &ts.CreatedAt, &ts.UpdatedAt)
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
		// Synthesize Hardcount defaults so callers don't have to handle
		// the missing-row case. Mirrors the API handler's behavior;
		// the engine path previously fell through to silent zero-tax
		// when ErrNotFound bubbled up. Now Get always returns a
		// usable struct unless something more serious broke.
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

// Update is the only writer of the settings an operator sets. In one
// transaction it locks the settings row, reads it, lets change edit the
// values and writes them back. A save that runs at the same time waits for
// the lock and then reads what this one wrote, so it cannot write back a
// value it read before this save changed it. change runs while the lock is
// held, so it does only work in memory. If it returns an error, nothing is
// saved and Update returns that error.
//
// Get reads a missing row as the defaults. Update first inserts the row with
// the column defaults when it is missing, so even a first save has a row to
// lock, and two first saves wait for each other.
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

	// The invoice and credit note counters are not set here:
	// NextInvoiceNumberTx and NextCreditNoteNumberTx own them.
	saved, err := scanSettings(tx.QueryRowContext(ctx, `
		UPDATE tenant_settings SET
			default_currency = $2, timezone = $3, invoice_prefix = $4, credit_note_prefix = $5,
			net_payment_terms = $6, tax_provider = $7, tax_rate = $8, tax_name = $9,
			tax_inclusive = $10, default_product_tax_code = $11, tax_on_failure = $12,
			company_name = $13,
			company_address_line1 = $14, company_address_line2 = $15,
			company_city = $16, company_state = $17,
			company_postal_code = $18, company_country = $19,
			company_email = $20, company_phone = $21,
			logo_url = $22, brand_color = $23,
			tax_id = $24, support_url = $25, invoice_footer = $26,
			credit_balance_low_threshold_cents = $27, topup_credit_valid_days = $28, updated_at = $29
		WHERE tenant_id = $1
		RETURNING `+settingsColumns,
		tenantID, ts.DefaultCurrency, ts.Timezone, ts.InvoicePrefix, ts.CreditNotePrefix,
		ts.NetPaymentTerms, ts.TaxProvider, ts.TaxRate, ts.TaxName,
		ts.TaxInclusive, ts.DefaultProductTaxCode, ts.TaxOnFailure,
		postgres.NullableString(ts.CompanyName),
		postgres.NullableString(ts.CompanyAddressLine1), postgres.NullableString(ts.CompanyAddressLine2),
		postgres.NullableString(ts.CompanyCity), postgres.NullableString(ts.CompanyState),
		postgres.NullableString(ts.CompanyPostalCode), postgres.NullableString(ts.CompanyCountry),
		postgres.NullableString(ts.CompanyEmail), postgres.NullableString(ts.CompanyPhone),
		postgres.NullableString(ts.LogoURL), postgres.NullableString(ts.BrandColor),
		postgres.NullableString(ts.TaxID), postgres.NullableString(ts.SupportURL), postgres.NullableString(ts.InvoiceFooter),
		ts.CreditBalanceLowThresholdCents, ts.TopupCreditValidDays, time.Now().UTC(),
	))
	if err != nil {
		return domain.TenantSettings{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.TenantSettings{}, err
	}
	return saved, nil
}

// NextInvoiceNumberTx allocates the next invoice number for a tenant on the
// caller's transaction, in the mode carried on ctx (postgres.WithLivemode),
// so the number and the invoice commit together: a rolled-back insert
// returns the number and leaves no gap. Every invoice writer takes
// its number this way. Test mode and live mode each have their own monotonic
// sequence, Stripe-style, so test exploration doesn't burn numbers that
// should have belonged to live invoices.
//
// The UPSERT form lazily initializes tenant_settings on first call, so a
// freshly bootstrapped tenant (a tenants row but no tenant_settings row) gets
// HC-000001, HC-000002, ... without operators touching the settings endpoint
// first. Concurrent callers serialize on the row lock, so no number is handed
// out twice within a mode. The INSERT seeds the active mode's column to 2 so
// RETURNING (seq - 1) yields 1 for the first invoice, and the pre-increment
// value on every later UPDATE.
func (s *SettingsStore) NextInvoiceNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	return s.nextInvoiceNumberInTx(ctx, tx, tenantID)
}

func (s *SettingsStore) nextInvoiceNumberInTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	col := "invoice_next_seq_test"
	if live {
		col = "invoice_next_seq_live"
	}
	// SQL is built from a fixed allow-list of column names above —
	// no caller-controlled interpolation.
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

// NextInvoiceSequence returns the sequence number the next invoice in the
// ctx mode gets, without allocating it: what the dashboard's prefix preview
// shows. A tenant with no settings row has issued nothing, so its next number
// is 1 (the column default). Read-only, so a concurrent allocation can make it
// stale by the time it is shown; it is a preview, not a reservation.
func (s *SettingsStore) NextInvoiceSequence(ctx context.Context, tenantID string) (int, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return 0, err
	}
	defer postgres.Rollback(tx)
	col := "invoice_next_seq_test"
	if live {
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

// NextCreditNoteNumberTx allocates the next credit note number in the mode
// carried on ctx, on the CALLER's transaction — the one that inserts the
// credit note. A rolled-back create (a failed cancel, a refused swap) rolls
// the number back with it, so the sequence stays gap-free, the same contract
// NextInvoiceNumberTx keeps for invoices. Same per-mode-column rationale as
// NextInvoiceNumberTx above.
func (s *SettingsStore) NextCreditNoteNumberTx(ctx context.Context, tx *sql.Tx, tenantID string) (string, error) {
	live, err := postgres.Livemode(ctx)
	if err != nil {
		return "", err
	}
	col := "credit_note_next_seq_test"
	if live {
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

// SettingsHandler handles HTTP for tenant settings.
type SettingsHandler struct {
	store       *SettingsStore
	auditLogger SettingsAuditRecorder
}

// SettingsAuditRecorder is the narrow audit surface the settings handler
// needs — declared here so internal/tenant stays decoupled from
// internal/audit. Production wires *audit.Logger via SetAuditLogger in
// wire.go. Optional: nil = NO audit row at all. There is no longer a fallback:
// the generic middleware catch-all that used to record "a PUT happened" was
// deleted (ADR-090), and its replacement is a PURE OBSERVER that reports an
// uncovered mutation rather than writing one. A nil recorder here means the
// settings change is simply not audited — which is why the boot gate
// (audit.MustWired) exists to make sure it is never nil in production.
type SettingsAuditRecorder interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

func NewSettingsHandler(store *SettingsStore) *SettingsHandler {
	return &SettingsHandler{store: store}
}

// SetAuditLogger wires the audit recorder used to log settings changes with
// field-level before/after detail. Settings carry compliance-sensitive knobs
// (default_currency, timezone, net terms, tax config) — before this, a
// settings change produced only the catch-all row with
// metadata={"path":"/v1/settings"} and no record of WHAT changed.
func (h *SettingsHandler) SetAuditLogger(a SettingsAuditRecorder) { h.auditLogger = a }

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

	// Get now synthesizes defaults on miss internally — the
	// ErrNotFound branch that used to live here became unreachable.
	// Any error coming back from Get is a real DB or scan failure.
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
	respond.JSON(w, r, http.StatusOK, SettingsResponse{TenantSettings: ts, NextInvoiceSequence: seq})
}

// SettingsResponse is the settings body both routes return: the stored
// settings plus next_invoice_sequence, which is per mode and not a setting.
// It stays out of domain.TenantSettings so the PUT body cannot carry it and
// the audit diff never reports an invoice issued between the read and the
// save as a settings change.
type SettingsResponse struct {
	domain.TenantSettings
	NextInvoiceSequence int `json:"next_invoice_sequence"`
}

func (h *SettingsHandler) upsert(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.TenantID(r.Context())

	// The body is read before the save locks the settings row, so a slow
	// client never holds the lock.
	var body json.RawMessage
	if !respond.DecodeStrict(w, r, &body) {
		return
	}
	// Read before the write, so a failed read cannot turn a committed save
	// into an error response. The save does not change the sequence.
	seq, err := h.store.NextInvoiceSequence(r.Context(), tenantID)
	if err != nil {
		slog.Log(r.Context(), logging.ErrorLevel(r.Context(), err), "read next invoice sequence", "error", err)
		respond.InternalError(w, r)
		return
	}

	// Merge: the body is decoded over the stored settings, so a field it
	// leaves out keeps its stored value, and a field it sends is set, even to
	// "" or 0. Update holds the row lock from that read to the write, so two
	// saves at once each keep the fields the other sends. The locked row is
	// the audit diff's "before".
	var before domain.TenantSettings
	result, err := h.store.Update(r.Context(), tenantID, func(ts *domain.TenantSettings) error {
		before = *ts
		// The threshold and the validity are pointers, and decoding a number
		// into a non-nil pointer writes into the value it points at. before
		// gets its own copy, or it would read the new value and the diff would
		// miss the change.
		if p := ts.CreditBalanceLowThresholdCents; p != nil {
			v := *p
			before.CreditBalanceLowThresholdCents = &v
		}
		if p := ts.TopupCreditValidDays; p != nil {
			v := *p
			before.TopupCreditValidDays = &v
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

	// Field-level change audit. Diff computed over the JSON field names so new
	// settings fields are covered automatically.
	//
	// A save that changed no field mutated nothing an operator could later be
	// asked about, so it records nothing — and says so (MarkSkip), rather than
	// leaving a 200-with-no-row that the audit-coverage detector must read as a
	// lost audit row. (The deleted catch-all used to record every no-op save as a
	// generic "update setting" with an empty resource_id.)
	if h.auditLogger != nil {
		if changed := diffSettings(before, result); len(changed) > 0 {
			// Settings are ACCOUNT-PLANE: one set per tenant, not one per mode. The
			// row is therefore filed in the canonical (test) partition rather than
			// wherever the operator's Test/Live toggle happened to be pointing —
			// otherwise the same action lands in a different partition depending on
			// an unrelated UI switch, and "who changed this?" has no reliable
			// answer. Members and auth events do the same.
			//
			// Accepted loss, stated rather than glossed: an operator viewing the
			// audit log in LIVE mode does not see these rows. Closing that needs a
			// mode-neutral read path, and the obvious shape (an OR arm on livemode)
			// is exactly what defeated every audit index before migration 0147 —
			// so it needs a column, not a predicate. Trigger: an operator who
			// cannot find a settings change they know they made.
			_ = h.auditLogger.Log(postgres.WithLivemode(r.Context(), false), tenantID, "update", "setting", "", "Settings", map[string]any{
				"action":  "settings_updated",
				"changed": changed,
			})
		} else {
			audit.MarkSkip(r.Context())
		}
	}

	respond.JSON(w, r, http.StatusOK, SettingsResponse{TenantSettings: result, NextInvoiceSequence: seq})
}

// diffSettings returns {json_field: {"from": old, "to": new}} for every field
// that differs between two settings snapshots, keyed by the wire (JSON) field
// names so the audit row matches the API vocabulary and new struct fields are
// picked up without touching this code. tenant_id and the row timestamps are
// excluded — they're identity/bookkeeping, not operator-changed configuration.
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
	// Fields present before but omitted after (omitempty: value cleared).
	for k, bv := range bm {
		if _, ok := am[k]; !ok {
			changed[k] = map[string]any{"from": bv, "to": nil}
		}
	}
	return changed
}

// nullForAValue returns a key of body that sends null for a setting that
// holds a value, such as tax_rate. The decode sets it to zero, and 0% tax is
// not what null says. A pointer may be null: the threshold and the validity
// clear on it.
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

// validateSettings validates + applies defaults to a settings struct, returning
// a DomainError keyed to the offending field on failure. Structured as field
// errors so respond.FromError can route each message to the right input in the
// UI.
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
	// Net 0 (due immediately) is a legal, industry-standard term — the
	// old `<= 0 → 30` coercion made it inexpressible. Only negatives
	// are invalid.
	if ts.NetPaymentTerms < 0 {
		return errs.Invalid("net_payment_terms", "cannot be negative (0 = due immediately)")
	}
	// credit.balance_low threshold (ADR-078): must be a positive amount
	// when set. Explicit null clears it (low alerts off); 0 or negative is
	// operator confusion — depleted (balance reaches 0) is its own event.
	if ts.CreditBalanceLowThresholdCents != nil && *ts.CreditBalanceLowThresholdCents <= 0 {
		return errs.Invalid("credit_balance_low_threshold_cents",
			"must be greater than 0 when set (send null to turn low-balance alerts off; depletion has its own event)")
	}
	// A top-up's grant expires this many days after its payment. The cap
	// keeps that instant one Postgres can store, so a payment never fails on it.
	if d := ts.TopupCreditValidDays; d != nil && (*d < 1 || *d > maxTopupCreditValidDays) {
		return errs.Invalid("topup_credit_valid_days",
			fmt.Sprintf("must be between 1 and %d days; leave it unset for credit that never expires", maxTopupCreditValidDays))
	}

	// Canonical UPPERCASE before persisting — ValidateCurrency accepts
	// any case, and a stored "usd" breaks every currency equality
	// filter downstream (analytics, dunning; bitten once already).
	ts.DefaultCurrency = strings.ToUpper(strings.TrimSpace(ts.DefaultCurrency))
	if err := domain.ValidateCurrency(ts.DefaultCurrency); err != nil {
		return errs.Invalid("default_currency", err.Error())
	}
	// The tenant timezone anchors ALL billing date math (ADR-058); an
	// unloadable IANA name previously saved fine and then failed at
	// cycle close, far from the operator's edit. "Local" loads but is
	// whatever the host happens to run in — not a fixed zone.
	if ts.Timezone == "Local" {
		return errs.Invalid("timezone", "must be a fixed IANA zone name (e.g. 'America/New_York', 'UTC'), not 'Local'")
	}
	if _, err := time.LoadLocation(ts.Timezone); err != nil {
		return errs.Invalid("timezone", "must be a valid IANA zone name (e.g. 'America/New_York', 'Asia/Kolkata', 'UTC')")
	}
	// The prefix flows verbatim into invoice numbers (INV filenames,
	// PDF headers, emails) — control chars, slashes, or spaces there
	// corrupt Content-Disposition filenames and number parsing.
	// Stored in capitals: numbers print it in capitals, and the Settings
	// form refuses a lowercase value, so a stored "acme" blocked every save.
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
	if len(ts.CompanyName) > 255 {
		return errs.Invalid("company_name", "must be at most 255 characters")
	}
	// company_name flows into the From: display name of every outbound email.
	// Control characters (CR/LF in particular) have no legitimate place in a
	// company name and are the classic email-header-injection vector — reject
	// at write time so the operator gets a clear error, on top of the
	// RFC-2047 encoding the sender applies at the wire boundary.
	if strings.ContainsFunc(ts.CompanyName, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return errs.Invalid("company_name", "must not contain control characters or line breaks")
	}
	if len(ts.CompanyAddressLine1) > 200 {
		return errs.Invalid("company_address_line1", "must be at most 200 characters")
	}
	if len(ts.CompanyAddressLine2) > 200 {
		return errs.Invalid("company_address_line2", "must be at most 200 characters")
	}
	if len(ts.CompanyCity) > 100 {
		return errs.Invalid("company_city", "must be at most 100 characters")
	}
	if len(ts.CompanyState) > 100 {
		return errs.Invalid("company_state", "must be at most 100 characters")
	}
	if len(ts.CompanyPostalCode) > 20 {
		return errs.Invalid("company_postal_code", "must be at most 20 characters")
	}
	ts.CompanyCountry = strings.ToUpper(strings.TrimSpace(ts.CompanyCountry))
	if ts.CompanyCountry != "" && !iso3166Alpha2.MatchString(ts.CompanyCountry) {
		return errs.Invalid("company_country", "must be an ISO-3166 alpha-2 country code (e.g. 'IN', 'US')")
	}
	if len(ts.TaxID) > 50 {
		return errs.Invalid("tax_id", "must be at most 50 characters")
	}
	if url := strings.TrimSpace(ts.SupportURL); url != "" {
		if len(url) > 500 {
			return errs.Invalid("support_url", "must be at most 500 characters")
		}
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			return errs.Invalid("support_url", "must start with http:// or https://")
		}
	}
	ts.BrandColor = strings.ToLower(strings.TrimSpace(ts.BrandColor))
	if ts.BrandColor != "" && !brandColorPattern.MatchString(ts.BrandColor) {
		return errs.Invalid("brand_color", "must be a 7-character hex like #1f6feb")
	}
	if len(ts.InvoiceFooter) > 1000 {
		return errs.Invalid("invoice_footer", "must be at most 1000 characters")
	}
	if ts.TaxProvider == "" {
		ts.TaxProvider = "manual"
	}
	switch ts.TaxProvider {
	case "none", "manual", "stripe_tax":
	default:
		return errs.Invalid("tax_provider", "must be 'none', 'manual', or 'stripe_tax'")
	}
	if ts.TaxOnFailure == "" {
		ts.TaxOnFailure = "block"
	}
	// 'block' is the only value (ADR-041 removed 'fallback_manual'); the
	// tenant_settings_tax_on_failure_check CHECK refuses anything else, so
	// accepting more here turned a 422 into a database error.
	if ts.TaxOnFailure != "block" {
		return errs.Invalid("tax_on_failure", "must be 'block'")
	}
	if ts.TaxRate < 0 || ts.TaxRate > 100 {
		return errs.Invalid("tax_rate", "must be from 0 to 100 (for 18.5% enter 18.5)")
	}
	ts.DefaultProductTaxCode = strings.TrimSpace(ts.DefaultProductTaxCode)
	if err := domain.ValidateStripeTaxCode("default_product_tax_code", ts.DefaultProductTaxCode); err != nil {
		return err
	}
	// Seed a sensible default SaaS tax code when stripe_tax is selected and
	// the tenant has not set their own. txcd_10103001 is Stripe's
	// "Software as a Service (SaaS) – business use" classification — the
	// right starting point for the overwhelming majority of Hardcount tenants.
	if ts.TaxProvider == "stripe_tax" && ts.DefaultProductTaxCode == "" {
		ts.DefaultProductTaxCode = "txcd_10103001"
	}
	return nil
}

// iso3166Alpha2 matches an uppercase 2-letter country code. Full validation
// against the registered list would require a dep we don't need at tenant
// setup time — format check is sufficient to catch typos.
var iso3166Alpha2 = regexp.MustCompile(`^[A-Z]{2}$`)
