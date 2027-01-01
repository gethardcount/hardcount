// Package request keeps a record of each HTTP request, which every layer can
// read: its route, client address, caller, status and whether it is audited.
//
// A context cannot do this. What an inner layer adds to it, an outer one never
// sees, and the access log is outside authentication but must name the caller.
// So Begin makes one record for each request, the layers write to it, and Of
// reads it.
//
// Put a fact here when more than one layer reads it. What the code below needs
// to do its work stays in the context: the tenant, the mode and the time.
package request

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
)

// Route is the route a request matched: its method and pattern, which key
// the server's route table, and its path parameters. The Pattern is empty
// when the request matched no route.
type Route struct {
	Method  string
	Pattern string
	Params  *chi.Context
}

// Actor is who made a request, as the layer that authenticated it names
// them.
type Actor struct {
	// Type and ID name the caller as the audit log does (auth.Caller.Actor):
	// "user" and a user id, or "api_key" and a key id.
	Type string
	ID   string
	// TenantID is the caller's account.
	TenantID string
}

// Record is one request's record. The route and the client address are set
// at Begin and never change, so a goroutine the handler started may read
// them. The caller is written once (SetActor) and the status changes while
// the answer is written; both are for the request's own goroutine. The
// audit mark is atomic because a goroutine the handler started may write an
// audit row.
type Record struct {
	route    Route
	actor    Actor
	clientIP string
	writer   chimw.WrapResponseWriter
	// audited is true once the request has written an audit row or said that
	// it changed nothing (audit.MarkSkip).
	audited atomic.Bool
}

func (rec *Record) Route() Route { return rec.route }

// Actor is zero when nobody signed in.
func (rec *Record) Actor() Actor { return rec.actor }

// ClientIP is the client's address: the one mw.TrustedClientIP resolved,
// which honours X-Forwarded-For only from a configured trusted proxy, or the
// TCP peer when nothing was resolved. It is never empty.
func (rec *Record) ClientIP() string { return rec.clientIP }

// Audited reports whether the request has written its audit row or needs none
// (MarkAudited).
func (rec *Record) Audited() bool { return rec.audited.Load() }

// Status is the status the request was answered with, or 0 while nothing
// is written. Every layer reads it here, so no other layer wraps the writer
// to learn it.
func (rec *Record) Status() int { return rec.writer.Status() }

type ctxKey struct{}

// Begin returns the middleware that makes each request's record: its route,
// as route finds it, its client address, and the writer that records its
// status. The address is taken once, here, so Begin must be mounted below
// mw.TrustedClientIP; above it, every reader would get the TCP peer, one
// request count and one throttle key per proxy.
// TestRequestEdge_ClientIPReadsForwardingOnlyFromATrustedProxy checks it.
// The writer never buffers: its Write passes through, and chi's typed wrappers
// keep http.Flusher, http.Hijacker and io.ReaderFrom, so a streaming route
// (the CSV exports) still streams instead of collecting its answer in
// memory.
func Begin(route func(*http.Request) Route) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := chimw.NewWrapResponseWriter(w, r.ProtoMajor)
			rec := &Record{route: route(r), clientIP: clientIP(r), writer: ww}
			next.ServeHTTP(ww, r.WithContext(context.WithValue(r.Context(), ctxKey{}, rec)))
		})
	}
}

// Of returns the request's record. Every request has one, so without it the
// server is put together wrongly, and Of panics.
func Of(ctx context.Context) *Record {
	rec, ok := ctx.Value(ctxKey{}).(*Record)
	if !ok {
		const msg = "request: no record on the context: request.Begin must be mounted above every reader"
		slog.ErrorContext(ctx, msg)
		panic(msg)
	}
	return rec
}

// SetActor names the request's actor on its record.
func SetActor(ctx context.Context, a Actor) { Of(ctx).actor = a }

// MarkAudited notes that the request has its audit row or needs none. Only
// package audit may call it (internal/arch checks that). Without a request, as
// in a job, it does nothing.
func MarkAudited(ctx context.Context) {
	if rec, ok := ctx.Value(ctxKey{}).(*Record); ok {
		rec.audited.Store(true)
	}
}

// ClientIPIfAny is the request's client address, or "" with no record: a job
// or the CLI writes audit rows with no request, so no client. Only the audit
// package may call this (internal/arch holds it); inside a request use
// Of(ctx).ClientIP().
func ClientIPIfAny(ctx context.Context) string {
	if rec, ok := ctx.Value(ctxKey{}).(*Record); ok {
		return rec.clientIP
	}
	return ""
}

// clientIP is the address chi's ClientIPFrom* middleware resolved for r, or
// the TCP peer when it resolved none, so it is never empty. It never reads a
// forwarding header itself.
func clientIP(r *http.Request) string {
	if ip := chimw.GetClientIP(r.Context()); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
