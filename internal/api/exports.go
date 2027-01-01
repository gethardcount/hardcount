package api

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/api/timefilter"
	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/usage"
)

// The CSV exports, with which a tenant can take its data out.
//
// An export is one query in one transaction, and its rows are sent as they are
// read, so a large one does not fill the memory. The file then shows a single
// moment. Read page by page, rows that are added meanwhile would shift the
// others, and a usage event could be in the file twice.
//
// Each store has its own query for it (StreamForExport), because the file's
// columns must not change when a list's do.
//
// Three exports take from and to. Usage events require both, because there can
// be very many. The audit log takes date_from and date_to, like its list, so
// that the dashboard's filters fit both.
//
// Every export writes an audit row before it sends anything (auditExport). No
// other read does (ADR-090).

const (
	// exportTimeout is how long an export may run. Other routes get 30 s.
	exportTimeout = 5 * time.Minute

	// exportWriteGrace is how much longer than exportTimeout the connection
	// stays open for writing, so that an export that runs out of time can
	// still write its EXPORT_INCOMPLETE line.
	exportWriteGrace = 5 * time.Second

	// exportFlushRows is how many rows are sent at once.
	exportFlushRows = 100

	// usageExportMaxSpanDays is the longest range of one usage export, so that
	// it can finish within exportTimeout.
	usageExportMaxSpanDays = 366
)

// AuditLogger writes an audit row in a transaction of its own, because an
// export and a test email change nothing. It writes also when the client has
// gone. *audit.Logger implements it.
type AuditLogger interface {
	Log(ctx context.Context, tenantID, action, resourceType, resourceID, resourceLabel string, metadata map[string]any) error
}

// auditStreamer reads the whole audit log, for its export. *audit.Logger
// implements it.
type auditStreamer interface {
	Stream(ctx context.Context, tenantID string, filter audit.QueryFilter, fn func(domain.AuditEntry) error) error
}

type exportsHandler struct {
	customers   *customer.PostgresStore
	invoices    *invoice.PostgresStore
	usage       *usage.PostgresStore
	auditLogger AuditLogger
	auditLog    auditStreamer
}

func newExportsHandler(
	c *customer.PostgresStore,
	i *invoice.PostgresStore,
	u *usage.PostgresStore,
	auditLogger AuditLogger,
	auditLog auditStreamer,
) *exportsHandler {
	return &exportsHandler{
		customers:   c,
		invoices:    i,
		usage:       u,
		auditLogger: auditLogger,
		auditLog:    auditLog,
	}
}

func (h *exportsHandler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/customers.csv", h.exportCustomers)
	r.Get("/invoices.csv", h.exportInvoices)
	r.Get("/usage-events.csv", h.exportUsageEvents)
	r.Get("/audit-log.csv", h.exportAuditLog)
	return r
}

// parseDateRange reads from and to, as every other route does
// (timefilter.ParseRange). A missing one is the zero time.
func parseDateRange(r *http.Request) (from, to time.Time, err error) {
	return timefilter.ParseRange(r, "from", "to")
}

// exportFilename returns the name of the file, with the time in it. The audit
// row holds the same name, so a file found later can be traced to its export.
func exportFilename(stem string) string {
	// Use UTC, so that the name does not depend on a time zone.
	return fmt.Sprintf("%s-%s.csv", stem, time.Now().UTC().Format("20060102-150405")) //tz:ok
}

// writeCSVHeaders sets the headers of a CSV download and gives it more time to
// write (extendExportWriteDeadline).
func writeCSVHeaders(w http.ResponseWriter, r *http.Request, filename string) *csv.Writer {
	extendExportWriteDeadline(w, r)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename=%q`, filename))
	w.Header().Set("Cache-Control", "no-store")
	return csv.NewWriter(w)
}

// extendExportWriteDeadline lets this response write for exportTimeout +
// exportWriteGrace. Without it, the server would cut the file after its 35 s
// WriteTimeout. If the deadline cannot be set, that is logged, and a long
// export is cut.
func extendExportWriteDeadline(w http.ResponseWriter, r *http.Request) {
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(exportTimeout + exportWriteGrace)); err != nil {
		slog.WarnContext(r.Context(), "csv export: could not extend the write deadline — an export longer than the server's WriteTimeout will be cut off",
			"error", err)
	}
}

// auditExport writes the audit row of an export. Call it before the first byte
// is sent, and send nothing if it fails.
//
// In this order, the worst case is a row for an export that did not finish. In
// the other order, a crash could leave a file full of customer data with no
// row, and nobody could write it later.
//
// The row has no number of rows, because that is not known yet.
func (h *exportsHandler) auditExport(r *http.Request, tenantID, resourceType, filename string, filters map[string]any) error {
	return h.auditLogger.Log(r.Context(), tenantID, domain.AuditActionExport, resourceType, "", "",
		map[string]any{
			"format":   "csv",
			"filename": filename,
			"filters":  filters,
		})
}

// exportScope returns the export's filters for the audit row. Without a date
// it says "all", because a missing key could look like a mistake.
func exportScope(from, to time.Time) map[string]any {
	if from.IsZero() && to.IsZero() {
		return map[string]any{"date_range": "all"}
	}
	m := map[string]any{}
	if !from.IsZero() {
		m["from"] = from.UTC().Format(time.RFC3339)
	}
	if !to.IsZero() {
		m["to"] = to.UTC().Format(time.RFC3339)
	}
	return m
}

// csvSafe makes a text safe to open in a spreadsheet. Excel, Google Sheets and
// LibreOffice run a cell that starts with = + - @ TAB or CR as a formula. A
// quote in front makes it text. Use it for every column that someone outside
// can write, such as a name or an email.
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', 0x09, 0x0d:
		return "'" + s
	}
	return s
}

// flushAndContinue sends what has been written so far. Nothing between here
// and the connection may buffer the response, or the whole file would be held
// in memory (ADR-090).
func flushAndContinue(cw *csv.Writer, w http.ResponseWriter) error {
	cw.Flush()
	if err := cw.Error(); err != nil {
		return err
	}
	_ = http.NewResponseController(w).Flush() // a writer that cannot flush sends it all at the end
	return nil
}

// exportAbort ends a file that could not be finished with a line that starts
// with EXPORT_INCOMPLETE. The status was sent as 200 with the first row, so
// without this line the file would look complete. Whoever reads such a file
// must throw it away and export again. If the client has gone, the line is
// lost too, but then nobody reads the file.
func exportAbort(ctx context.Context, cw *csv.Writer, resource string, err error) {
	slog.ErrorContext(ctx, "csv export aborted mid-stream — emitted EXPORT_INCOMPLETE marker",
		"resource", resource, "error", err)
	_ = cw.Write([]string{"EXPORT_INCOMPLETE", "the export aborted before completion — discard this file and retry"})
	cw.Flush()
}

// exportAuditFailed answers 500 for an export whose audit row could not be
// written. Nothing has been sent yet.
func exportAuditFailed(w http.ResponseWriter, r *http.Request, resourceType string, err error) {
	slog.ErrorContext(r.Context(), "export REFUSED — its audit row could not be written (fail-closed)",
		"resource", resourceType, "error", err)
	respond.InternalError(w, r)
}

// timePtrCSV returns the time as text, or "" for nil.
func timePtrCSV(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// csvExport is one export.
type csvExport struct {
	name         string         // the download's name, without the timestamp
	resourceType string         // the audit row's resource type
	scope        map[string]any // the filters, for the audit row
	columns      []string
	// rows reads the tenant's rows and calls write once for each.
	rows func(ctx context.Context, tenantID string, write func(cells ...string) error) error
}

// streamCSV answers with e as a CSV file. It writes the audit row first and
// answers 500 without a file if that fails. If reading fails later, the file
// ends with EXPORT_INCOMPLETE (exportAbort).
func (h *exportsHandler) streamCSV(w http.ResponseWriter, r *http.Request, e csvExport) {
	tenantID := auth.TenantID(r.Context())
	if tenantID == "" {
		respond.Unauthorized(w, r, "missing tenant context")
		return
	}
	filename := exportFilename(e.name)
	if err := h.auditExport(r, tenantID, e.resourceType, filename, e.scope); err != nil {
		exportAuditFailed(w, r, e.resourceType, err)
		return
	}

	cw := writeCSVHeaders(w, r, filename)
	if err := cw.Write(e.columns); err != nil {
		return
	}
	n := 0
	err := e.rows(r.Context(), tenantID, func(cells ...string) error {
		if err := cw.Write(cells); err != nil {
			return err
		}
		n++
		if n%exportFlushRows == 0 {
			return flushAndContinue(cw, w)
		}
		return nil
	})
	if err != nil {
		exportAbort(r.Context(), cw, e.resourceType, err)
		return
	}
	// The flush in the loop sends only full batches; this sends the rest.
	_ = flushAndContinue(cw, w)
}

// ---- Customers ----

func (h *exportsHandler) exportCustomers(w http.ResponseWriter, r *http.Request) {
	from, to, err := parseDateRange(r)
	if err != nil {
		respond.FromError(w, r, err, "export")
		return
	}

	h.streamCSV(w, r, csvExport{
		name: "customers", resourceType: "customer", scope: exportScope(from, to),
		columns: []string{
			"id", "external_id", "display_name", "email", "status",
			"created_at", "updated_at",
		},
		rows: func(ctx context.Context, tenantID string, write func(cells ...string) error) error {
			return h.customers.StreamForExport(ctx, tenantID, from, to, func(c domain.Customer) error {
				return write(
					c.ID, csvSafe(c.ExternalID), csvSafe(c.DisplayName), csvSafe(c.Email),
					string(c.Status),
					c.CreatedAt.UTC().Format(time.RFC3339),
					c.UpdatedAt.UTC().Format(time.RFC3339),
				)
			})
		},
	})
}

// ---- Invoices ----

func (h *exportsHandler) exportInvoices(w http.ResponseWriter, r *http.Request) {
	from, to, err := parseDateRange(r)
	if err != nil {
		respond.FromError(w, r, err, "export")
		return
	}

	h.streamCSV(w, r, csvExport{
		name: "invoices", resourceType: "invoice", scope: exportScope(from, to),
		columns: []string{
			"id", "invoice_number", "customer_id", "subscription_id",
			"status", "payment_status", "currency",
			"subtotal_cents", "tax_amount_cents", "discount_cents",
			"total_amount_cents", "amount_due_cents", "amount_paid_cents",
			"credits_applied_cents",
			"billing_period_start", "billing_period_end",
			// An accountant needs these columns for an invoice that was
			// written off:
			//
			//   - uncollectible_at. An invoice that is paid after all has the
			//     status paid, and only this column shows that it was written
			//     off before.
			//   - tax_provider and tax_transaction_id. Hardcount does not give
			//     back the tax of an invoice that is written off, so the
			//     tenant may claim it (ADR-111).
			//   - tax_reversed_at. Older versions did give it back. Then the
			//     tenant must not claim it again.
			"tax_provider", "tax_transaction_id", "tax_reversed_at",
			"issued_at", "due_at", "paid_at", "voided_at", "uncollectible_at",
			"created_at",
		},
		rows: func(ctx context.Context, tenantID string, write func(cells ...string) error) error {
			return h.invoices.StreamForExport(ctx, tenantID, from, to, func(inv domain.Invoice) error {
				return write(
					inv.ID, csvSafe(inv.InvoiceNumber), inv.CustomerID, inv.SubscriptionID,
					string(inv.Status), string(inv.PaymentStatus), inv.Currency,
					strconv.FormatInt(inv.SubtotalCents, 10),
					strconv.FormatInt(inv.TaxAmountCents, 10),
					strconv.FormatInt(inv.DiscountCents, 10),
					strconv.FormatInt(inv.TotalAmountCents, 10),
					strconv.FormatInt(inv.AmountDueCents, 10),
					strconv.FormatInt(inv.AmountPaidCents, 10),
					strconv.FormatInt(inv.CreditsAppliedCents, 10),
					inv.BillingPeriodStart.UTC().Format(time.RFC3339),
					inv.BillingPeriodEnd.UTC().Format(time.RFC3339),
					csvSafe(inv.TaxProvider),
					csvSafe(inv.TaxTransactionID),
					timePtrCSV(inv.TaxReversedAt),
					timePtrCSV(inv.IssuedAt),
					timePtrCSV(inv.DueAt),
					timePtrCSV(inv.PaidAt),
					timePtrCSV(inv.VoidedAt),
					timePtrCSV(inv.UncollectibleAt),
					inv.CreatedAt.UTC().Format(time.RFC3339),
				)
			})
		},
	})
}

// ---- Usage events ----

// usageExportSpanTooLong reports whether the range is longer than
// usageExportMaxSpanDays. It allows two hours more, because days on which the
// clocks change are longer.
func usageExportSpanTooLong(from, to time.Time) bool {
	return to.Sub(from) > usageExportMaxSpanDays*24*time.Hour+2*time.Hour
}

func (h *exportsHandler) exportUsageEvents(w http.ResponseWriter, r *http.Request) {
	from, to, err := parseDateRange(r)
	if err != nil {
		respond.FromError(w, r, err, "export")
		return
	}
	// Require a range, because there can be very many events.
	if from.IsZero() || to.IsZero() {
		respond.BadRequest(w, r, "usage-events export requires `from` and `to` query params (RFC3339)")
		return
	}
	if usageExportSpanTooLong(from, to) {
		respond.BadRequest(w, r, fmt.Sprintf("date range exceeds %d days — split into multiple calls", usageExportMaxSpanDays))
		return
	}
	// Take the filters of GET /v1/usage-events, so that the file has the rows
	// that the page shows. Refuse a filter that cannot be read; without it,
	// the file would have all rows.
	q := r.URL.Query()
	dims, err := usage.ParseDimensionsParam(q.Get("dimensions"))
	if err != nil {
		respond.Validation(w, r, err.Error())
		return
	}
	exportFilter := usage.ExportFilter{CustomerID: q.Get("customer_id"), MeterID: q.Get("meter_id"), Dimensions: dims}

	scope := exportScope(from, to)
	if exportFilter.CustomerID != "" {
		scope["customer_id"] = exportFilter.CustomerID
	}
	if exportFilter.MeterID != "" {
		scope["meter_id"] = exportFilter.MeterID
	}
	if q.Get("dimensions") != "" {
		scope["dimensions"] = q.Get("dimensions")
	}
	// The provider_cost_* columns let a tenant compute its margin in its own
	// tools (ADR-079, ADR-130).
	h.streamCSV(w, r, csvExport{
		name: "usage-events", resourceType: "usage_event", scope: scope,
		columns: []string{
			"id", "customer_id", "meter_id",
			"quantity", "timestamp",
			"idempotency_key",
			"dimensions_json",
			"provider_cost_cents", "provider_cost_source",
		},
		rows: func(ctx context.Context, tenantID string, write func(cells ...string) error) error {
			return h.usage.StreamForExportFiltered(ctx, tenantID, from, to, exportFilter, func(ev domain.UsageEvent) error {
				dimsJSON := ""
				if len(ev.Dimensions) > 0 {
					if b, err := json.Marshal(ev.Dimensions); err == nil {
						dimsJSON = string(b)
					}
				}
				costCents := ""
				if ev.ProviderCostMicros != nil {
					costCents = domain.MicrosToCents(*ev.ProviderCostMicros).String()
				}
				return write(
					ev.ID, ev.CustomerID, ev.MeterID,
					ev.Quantity.String(),
					ev.Timestamp.UTC().Format(time.RFC3339),
					csvSafe(ev.IdempotencyKey),
					dimsJSON,
					costCents, ev.ProviderCostSource,
				)
			})
		},
	})
}

// ---- Audit log ----

// exportAuditLog sends the audit log as CSV. It has no limit, because a file
// that is cut short would look complete (audit.Logger.Stream).
//
// The export is in the audit log itself. Without a filter, its own row is the
// first in the file.
func (h *exportsHandler) exportAuditLog(w http.ResponseWriter, r *http.Request) {
	// Read the dates as the audit log's list does, so that both select the
	// same rows.
	dateFrom, dateTo, err := timefilter.ParseRange(r, "date_from", "date_to")
	if err != nil {
		respond.FromError(w, r, err, "export")
		return
	}
	q := r.URL.Query()
	filter := audit.QueryFilter{
		ResourceType: q.Get("resource_type"),
		ResourceID:   q.Get("resource_id"),
		Action:       q.Get("action"),
		ActorID:      q.Get("actor_id"),
		DateFrom:     dateFrom,
		DateTo:       dateTo,
	}

	scope := exportScope(dateFrom, dateTo)
	for k, v := range map[string]string{
		"resource_type": filter.ResourceType,
		"resource_id":   filter.ResourceID,
		"action":        filter.Action,
		"actor_id":      filter.ActorID,
	} {
		if v != "" {
			scope[k] = v
		}
	}

	h.streamCSV(w, r, csvExport{
		name: "audit-log", resourceType: "audit_log", scope: scope,
		columns: []string{
			"id", "created_at", "actor_type", "actor_id", "actor_name",
			"action", "resource_type", "resource_id", "resource_label",
			"ip_address", "request_id", "metadata_json",
		},
		rows: func(ctx context.Context, tenantID string, write func(cells ...string) error) error {
			return h.auditLog.Stream(ctx, tenantID, filter, func(e domain.AuditEntry) error {
				metaJSON := ""
				if len(e.Metadata) > 0 {
					if b, err := json.Marshal(e.Metadata); err == nil {
						metaJSON = string(b)
					}
				}
				// Use csvSafe for every column that is not an ID made by
				// Hardcount or one of a fixed set of words. That includes
				// request_id, because in rows from older versions the client
				// could choose it, and rows are never changed. It includes
				// ip_address too, where it changes nothing today.
				return write(
					e.ID,
					e.CreatedAt.UTC().Format(time.RFC3339),
					e.ActorType, e.ActorID, csvSafe(e.ActorName),
					e.Action, e.ResourceType, e.ResourceID, csvSafe(e.ResourceLabel),
					csvSafe(e.IPAddress), csvSafe(e.RequestID),
					csvSafe(metaJSON),
				)
			})
		},
	})
}
