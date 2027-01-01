package middleware

import (
	"context"
	"net/http"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/rs/xid"
)

// requestIDPrefix marks an ID that the server made. In audit rows from older
// versions, the client may have chosen it.
const requestIDPrefix = "req_"

// RequestID gives every request a new ID, "req_" and an xid. It never takes
// one from the client, because the ID is on the audit rows and log lines, and
// a client could fake it. The client finds its ID in the Hardcount-Request-Id
// header, which every answer has.
//
// The ID is stored where chi keeps it, so chimw.GetReqID returns it.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := requestIDPrefix + xid.New().String()
		ctx := context.WithValue(r.Context(), chimw.RequestIDKey, id)
		w.Header().Set("Hardcount-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
