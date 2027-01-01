// Package audit writes the audit log, the record of who changed what, and
// serves it to the API and the dashboard.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/crypto"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/request"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/telemetry"
)

var auditWriteErrors *prometheus.CounterVec

// Why an audit write failed, as the metric's label. Whoever is on call must
// act differently on the two (docs/ops/runbook/audit-log-gaps.md).
const (
	// OutcomeRowLost means that the change was saved but its audit row was
	// not. Nothing writes it later.
	OutcomeRowLost = "row_lost"
	// OutcomeMutationRefused means that the row could not be written in the
	// change's transaction, so the change was not saved either. No row is
	// missing (ADR-090).
	OutcomeMutationRefused = "mutation_refused"
)

func init() {
	auditWriteErrors = telemetry.RegisterCounterVec(prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hardcount_audit_write_errors_total",
		// Do not add a tenant_id label. Every tenant with one failure would
		// then have a series for as long as the process runs. The error log
		// names the tenant.
		Help: "Failed audit log writes by outcome: row_lost (mutation committed, evidence did not — irrecoverable) or mutation_refused (in-tx write failed, business change rolled back with it).",
	}, []string{"outcome"}))
}

// Logger writes the audit log and reads it.
type Logger struct {
	db  *postgres.DB
	enc *crypto.Encryptor
}

func NewLogger(db *postgres.DB) *Logger {
	return &Logger{db: db}
}

// SetEncryptor sets the key that decrypts actor_name. The name is not in
// audit_log. It is read from the API key, the customer or the user, and a
// customer's name is encrypted. The other two are plain text, which Decrypt
// returns as it is.
func (l *Logger) SetEncryptor(enc *crypto.Encryptor) { l.enc = enc }

// decryptActorName decrypts the name of the one who acted. If that fails, it
// leaves the encrypted text and the row is still returned: a wrong key must
// not hide the whole log.
func (l *Logger) decryptActorName(e *domain.AuditEntry) {
	if l.enc == nil || e.ActorName == "" {
		return
	}
	if plain, err := l.enc.Decrypt(e.ActorName); err == nil {
		e.ActorName = plain
	}
}

// Log writes an audit row in a transaction of its own, after the change has
// committed. If it fails, the error is logged and counted, and the row is
// lost. Use LogInTx where there is a transaction.
//
// resourceLabel is the name that the audit page shows, such as an invoice
// number or a plan's code. Without one, the page shows the resource type.
func (l *Logger) Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error {
	// Write the row even when the client has gone, because the change is saved
	// already. The actor, the address and the request ID still come from ctx.
	writeCtx, cancel := run.Record(ctx)
	defer cancel()

	tx, err := l.db.BeginTx(writeCtx, postgres.TxTenant, tenantID)
	if err != nil {
		// The change is saved already, so this row is lost.
		auditWriteErrors.WithLabelValues(OutcomeRowLost).Inc()
		slog.ErrorContext(ctx, "audit: failed to begin transaction",
			"tenant_id", tenantID, "action", action,
			"resource_type", resourceType, "resource_id", resourceID,
			"error", err)
		return fmt.Errorf("audit log: begin tx: %w", err)
	}
	defer postgres.Rollback(tx)

	id := postgres.NewID("hc_aud")
	metaJSON, err := json.Marshal(metadata)
	if err != nil {
		// Write the row also when its metadata cannot be encoded, with the
		// error in its place. Most callers ignore Log's error, so a failed
		// insert would lose the row unseen.
		metaJSON, _ = json.Marshal(map[string]string{"marshal_error": err.Error()})
	}
	if metadata == nil {
		metaJSON = []byte("{}")
	}

	actorType, actorID := ResolveActor(ctx)

	ipAddress := request.ClientIPIfAny(ctx)
	requestID := chimw.GetReqID(ctx)

	// Use the real time, not the time in ctx, because the row says when someone
	// acted.
	_, err = tx.ExecContext(writeCtx, `
		INSERT INTO audit_log (id, tenant_id, actor_type, actor_id, action,
			resource_type, resource_id, resource_label, metadata, ip_address,
			request_id, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
	`, id, tenantID, actorType, actorID, action, resourceType, resourceID, resourceLabel, metaJSON,
		nullIfEmpty(ipAddress), nullIfEmpty(requestID), time.Now().UTC())
	if err != nil {
		auditWriteErrors.WithLabelValues(OutcomeRowLost).Inc()
		slog.ErrorContext(ctx, "audit: failed to insert entry",
			"tenant_id", tenantID, "action", action,
			"resource_type", resourceType, "resource_id", resourceID,
			"error", err)
		return fmt.Errorf("audit log: insert: %w", err)
	}

	if err := tx.Commit(); err != nil {
		auditWriteErrors.WithLabelValues(OutcomeRowLost).Inc()
		slog.ErrorContext(ctx, "audit: failed to commit entry",
			"tenant_id", tenantID, "action", action,
			"resource_type", resourceType, "resource_id", resourceID,
			"error", err)
		return fmt.Errorf("audit log: commit: %w", err)
	}

	// Tell the AuditCoverage detector that this request has its row, now that
	// it has committed.
	markEmitted(ctx)
	return nil
}

// Entry is what LogInTx writes. Never rename an Action or a ResourceType. The
// dashboard filters by them, and the rows written before keep the old name
// (ADR-090).
type Entry struct {
	Action        string
	ResourceType  string
	ResourceID    string
	ResourceLabel string
	Metadata      map[string]any
}

// LogInTxFields is LogInTx with the entry's fields as arguments, for a
// package that cannot import audit: auth, which audit imports for the actor.
func (l *Logger) LogInTxFields(ctx context.Context, tx *sql.Tx, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error {
	return l.LogInTx(ctx, tx, Entry{Action: action, ResourceType: resourceType, ResourceID: resourceID, ResourceLabel: resourceLabel, Metadata: metadata})
}

// LogInTx writes an audit row in the caller's transaction, so the change and
// its row are saved together or not at all (ADR-090). It fails only when the
// insert does. The caller must then return the error, so that its change is
// rolled back.
//
// The transaction must have app.tenant_id and app.livemode set, as a TxTenant
// has. A TxBypass must set them itself. The row's tenant and mode come from
// there.
//
// Nothing in an Entry may make the insert fail, or a mistake in the metadata
// would undo a payment. Metadata that cannot be encoded is stored as
// {"marshal_error": ...}. TestLogInTx_TotalityAndVocabulary writes a row with
// every domain.AuditAction* constant.
//
// It also tells the mw.AuditCoverage detector that the request has its row.
func (l *Logger) LogInTx(ctx context.Context, tx *sql.Tx, e Entry) error {
	metadata := e.Metadata
	metaJSON, err := json.Marshal(metadata)
	if err != nil {
		// Store the error instead of the metadata. Without any, the insert
		// would fail and undo the caller's change.
		metaJSON, _ = json.Marshal(map[string]string{"marshal_error": err.Error()})
	}
	if metadata == nil {
		metaJSON = []byte("{}")
	}

	actorType, actorID := ResolveActor(ctx)

	// created_at is the real time. The tenant comes from app.tenant_id. Where
	// an earlier transaction on the connection has set it, it reads as an
	// empty string and not as NULL. NULLIF turns that into NULL, so that NOT
	// NULL refuses a transaction without a tenant.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO audit_log (id, tenant_id, actor_type, actor_id, action,
			resource_type, resource_id, resource_label, metadata, ip_address,
			request_id, created_at)
		VALUES ($1, NULLIF(current_setting('app.tenant_id', true), ''), $2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
	`, postgres.NewID("hc_aud"), actorType, actorID, e.Action, e.ResourceType,
		e.ResourceID, e.ResourceLabel, metaJSON,
		nullIfEmpty(request.ClientIPIfAny(ctx)), nullIfEmpty(chimw.GetReqID(ctx)),
		time.Now().UTC())
	if err != nil {
		// The caller's change is rolled back, so no row is missing.
		auditWriteErrors.WithLabelValues(OutcomeMutationRefused).Inc()
		return fmt.Errorf("audit log (in-tx): insert: %w", err)
	}

	// Mark the request only now. If a caller ignored a failed insert, the
	// detector then reports it. It does not matter that the caller has not
	// committed yet: a change that is rolled back does not answer 2xx, and the
	// detector looks only at those.
	//
	// One case goes unseen: a route that forgot its own row, but runs another
	// change that writes one (ADR-090).
	markEmitted(ctx)
	return nil
}

// ResolveActor returns who acted, from ctx. It takes the first of these:
//
//   - customer: a customer on a public page (auth.WithCustomerActor).
//   - user or api_key: the caller (auth.Caller.Actor).
//   - system: nobody, as in a background job.
//
// A new kind must be added to every CHECK on actor_type (audit_log,
// email_outbox, invoice_charge_attempts) and to
// TestResolveActorKinds_MatchEveryActorCheck.
func ResolveActor(ctx context.Context) (actorType, actorID string) {
	if customerID := auth.CustomerActorID(ctx); customerID != "" {
		return "customer", customerID
	}
	if kind, id := auth.CallerOf(ctx).Actor(); kind != "" {
		return kind, id
	}
	return "system", "system"
}

// nullIfEmpty returns NULL for an empty text.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// buildListWhere returns the WHERE of the list and of its count. It names the
// tenant and the mode although row-level security limits the rows to them
// already. Without that, Postgres cannot use the index and reads the rows of
// all tenants. The result would be the same, only slow, so
// TestBuildListWhere_PinsPredicates checks it.
func buildListWhere(tenantID string, livemode bool, filter QueryFilter) (whereClause string, args []any, nextIdx int) {
	args = []any{tenantID, livemode}
	idx := 3
	where := " AND al.tenant_id = $1 AND al.livemode = $2"

	if filter.ResourceType != "" {
		where += andClause(&idx, "al.resource_type", &args, filter.ResourceType)
	}
	if filter.ResourceID != "" {
		where += andClause(&idx, "al.resource_id", &args, filter.ResourceID)
	}
	if filter.Action != "" {
		where += andClause(&idx, "al.action", &args, filter.Action)
	}
	if filter.ActorID != "" {
		where += andClause(&idx, "al.actor_id", &args, filter.ActorID)
	}
	if !filter.DateFrom.IsZero() {
		where += fmt.Sprintf(" AND al.created_at >= $%d", idx)
		args = append(args, filter.DateFrom)
		idx++
	}
	if !filter.DateTo.IsZero() {
		where += fmt.Sprintf(" AND al.created_at <= $%d", idx)
		args = append(args, filter.DateTo)
		idx++
	}

	return " WHERE " + where[5:], args, idx // strip leading " AND "
}

// Query returns one page of a tenant's audit rows and how many there are, up
// to CountCap.
func (l *Logger) Query(ctx context.Context, tenantID string, filter QueryFilter) ([]domain.AuditEntry, int, error) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return nil, 0, err
	}
	tx, err := l.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return nil, 0, err
	}
	defer postgres.Rollback(tx)

	// 50 rows for a caller that gives no limit. The handler always gives one.
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}

	whereClause, args, idx := buildListWhere(tenantID, livemode, filter)

	// Stop counting after CountCap+1 rows. CountCap says why.
	var total int
	countQuery := `SELECT COUNT(*) FROM (SELECT 1 FROM audit_log al` + whereClause +
		fmt.Sprintf(" LIMIT %d) capped", CountCap+1)
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := auditListSelect + whereClause + auditListOrder +
		fmt.Sprintf(" LIMIT $%d OFFSET $%d", idx, idx+1)
	args = append(args, limit, filter.Offset)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var entries []domain.AuditEntry
	for rows.Next() {
		e, err := scanAuditEntry(rows)
		if err != nil {
			return nil, 0, err
		}
		l.decryptActorName(&e)
		entries = append(entries, e)
	}
	return entries, total, rows.Err()
}

// auditListSelect is the SELECT of the list and of the CSV export, so both
// show the same.
//
// It reads two names from other tables, because the audit log does not store
// them:
//
//   - actor_name: the name of an API key or a customer, or a user's email.
//   - resource_label, for a row about a user: their email. Rows from older
//     versions can be about an emailed invitation, and then the address comes
//     from member_invitations. Nothing writes such rows any more.
//
// A row in audit_log can never be deleted. An email in it would stay after the
// person is erased. Read from the other table, it disappears when the person
// is deleted there.
// Rows from older versions may still hold a label, and then that is shown.
const auditListSelect = `SELECT al.id, al.tenant_id, al.actor_type, al.actor_id,
		COALESCE(NULLIF(k.name, ''), c.display_name, u.email::text, '') AS actor_name,
		al.action, al.resource_type, al.resource_id,
		COALESCE(NULLIF(al.resource_label,''), ru.email::text, ri.email, '') AS resource_label,
		al.metadata,
		COALESCE(al.ip_address,''), COALESCE(al.request_id,''), al.created_at
		FROM audit_log al
		LEFT JOIN api_keys k ON k.id = al.actor_id AND k.tenant_id = al.tenant_id
		LEFT JOIN customers c ON c.id = al.actor_id AND c.tenant_id = al.tenant_id AND al.actor_type = 'customer'
		LEFT JOIN users u ON u.id = al.actor_id AND al.actor_type = 'user'
		LEFT JOIN users ru ON ru.id = al.resource_id AND al.resource_type = 'user'
		LEFT JOIN member_invitations ri ON ri.id = al.resource_id AND al.resource_type = 'user'`

// auditListOrder puts the newest first. Rows of the same time are ordered by
// ID, so that pages do not overlap.
const auditListOrder = " ORDER BY al.created_at DESC, al.id DESC"

func scanAuditEntry(rows *sql.Rows) (domain.AuditEntry, error) {
	var e domain.AuditEntry
	var metaJSON []byte
	if err := rows.Scan(&e.ID, &e.TenantID, &e.ActorType, &e.ActorID, &e.ActorName,
		&e.Action, &e.ResourceType, &e.ResourceID, &e.ResourceLabel,
		&metaJSON, &e.IPAddress, &e.RequestID, &e.CreatedAt); err != nil {
		return domain.AuditEntry{}, err
	}
	_ = json.Unmarshal(metaJSON, &e.Metadata)
	return e, nil
}

// Stream passes every audit row that fits filter to fn, the newest first, in
// one transaction. The CSV export uses it (GET /v1/exports/audit-log.csv). It
// has no limit, because an auditor would take a file that is cut short for the
// whole log.
//
// The rows are passed on as Postgres sends them, so a large export does not
// fill the memory. An error from fn ends the export.
func (l *Logger) Stream(ctx context.Context, tenantID string, filter QueryFilter, fn func(domain.AuditEntry) error) error {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return err
	}
	tx, err := l.db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		return err
	}
	defer postgres.Rollback(tx)

	// An export is always the whole selection, whatever the caller sets.
	filter.Limit, filter.Offset = 0, 0

	whereClause, args, _ := buildListWhere(tenantID, livemode, filter)

	rows, err := tx.QueryContext(ctx, auditListSelect+whereClause+auditListOrder, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		e, err := scanAuditEntry(rows)
		if err != nil {
			return err
		}
		l.decryptActorName(&e)
		if err := fn(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

// CountCap is the highest total that the audit page counts to. Rows are never
// deleted, so an exact count would get slower for ever. From this number on,
// the dashboard shows "10,000+".
const CountCap = 10000

type QueryFilter struct {
	ResourceType string
	ResourceID   string
	Action       string
	ActorID      string
	// A zero DateFrom or DateTo leaves that end open.
	DateFrom time.Time
	DateTo   time.Time
	Limit    int
	Offset   int
}

func andClause(idx *int, col string, args *[]any, val string) string {
	clause := fmt.Sprintf(" AND %s = $%d", col, *idx)
	*args = append(*args, val)
	*idx++
	return clause
}
