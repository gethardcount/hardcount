// Package telemetry holds ContextHandler, which adds the request and tenant
// IDs to log records, and RegisterCounterVec, which registers a Prometheus
// counter.
package telemetry

import (
	"context"
	"log/slog"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/gethardcount/hardcount/internal/auth"
)

// ContextHandler wraps a slog.Handler and adds request_id and tenant_id from
// the call's ctx to every record. Callers must use the slog methods that end
// in Context (InfoContext, ErrorContext and so on) for these attributes to
// appear. A bare slog.Error("msg") has no ctx to read from.
//
// So a call site need not add them, and an operator can search the logs for
// the id in a Hardcount-Request-Id response header to find the lines that
// request logged with its ctx.
type ContextHandler struct {
	slog.Handler
}

// NewContextHandler wraps h, so records from the slog methods that end in
// Context carry request_id and tenant_id attrs when ctx has them.
func NewContextHandler(h slog.Handler) *ContextHandler {
	return &ContextHandler{Handler: h}
}

// Handle adds request_id (set by the chi middleware) and tenant_id (set by the
// auth middleware) from ctx to the record, then passes it on. A tenant_id the
// call gave itself stays, and ctx's is not added: the ctx of a job that
// covers every tenant has none, so its calls name one.
func (h *ContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx != nil {
		if reqID := chimw.GetReqID(ctx); reqID != "" {
			r.AddAttrs(slog.String("request_id", reqID))
		}
		if tenantID := auth.TenantID(ctx); tenantID != "" && !hasAttr(r, "tenant_id") {
			r.AddAttrs(slog.String("tenant_id", tenantID))
		}
	}
	return h.Handler.Handle(ctx, r)
}

func hasAttr(r slog.Record, key string) bool {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		found = a.Key == key
		return !found
	})
	return found
}

// WithAttrs returns a new ContextHandler whose wrapped handler has the given
// attrs attached. Required for slog.Logger.With to keep working.
func (h *ContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &ContextHandler{Handler: h.Handler.WithAttrs(attrs)}
}

// WithGroup returns a new ContextHandler whose wrapped handler has the given
// group name attached. Required for slog.Logger.WithGroup to keep working.
func (h *ContextHandler) WithGroup(name string) slog.Handler {
	return &ContextHandler{Handler: h.Handler.WithGroup(name)}
}
