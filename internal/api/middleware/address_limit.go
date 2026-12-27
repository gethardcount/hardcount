package middleware

import (
	"net/http"
	"time"

	"github.com/gethardcount/hardcount/internal/api/respond"
	"github.com/gethardcount/hardcount/internal/platform/ratelimit"
	"github.com/gethardcount/hardcount/internal/platform/request"
)

// addressLimit is how many requests a minute one client address may send to
// sign-in, first setup and the public pages. Fifty people behind one office address can
// each sign in, or open and pay an invoice (about four requests), in the same
// minute.
const addressLimit = 200

// LimitByAddress returns middleware that answers 429 to a client address over
// addressLimit. It slows guessing at passwords and at the tokens in links.
// Every route the returned middleware is mounted on shares one count.
//
// The address is the trusted one on the request's record, never an
// X-Forwarded-For value the client wrote.
func LimitByAddress() func(http.Handler) http.Handler {
	limiter := ratelimit.New(addressLimit, time.Minute)
	return func(next http.Handler) http.Handler {
		return AddressLimited{limiter: limiter, next: next}
	}
}

// AddressLimited counts each request against its client address.
// LimitByAddress makes it.
type AddressLimited struct {
	limiter *ratelimit.Limiter
	next    http.Handler
}

func (l AddressLimited) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if wait, ok := l.limiter.Allow(request.Of(r.Context()).ClientIP()); !ok {
		respond.RateLimited(w, r, wait, "too many requests — please retry after the rate limit resets")
		return
	}
	l.next.ServeHTTP(w, r)
}
