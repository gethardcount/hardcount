package creditnote

import (
	"context"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// cnDecidedAt is the instant a caller bound, far from the machine's time, so
// a stamp read from the machine's clock instead shows.
var cnDecidedAt = time.Date(2027, 3, 4, 10, 0, 0, 0, time.UTC)

func cnAtDecidedTime() context.Context {
	return clock.WithEffectiveNow(postgres.WithLivemode(context.Background(), false), cnDecidedAt)
}

// cnSteppingClock is a server clock that moves a second each time it answers
// a read itself (no instant bound on ctx), and counts those reads.
type cnSteppingClock struct {
	at    time.Time
	reads int
}

func (c *cnSteppingClock) Now(ctx context.Context) time.Time {
	if t, ok := clock.EffectiveNow(ctx); ok {
		return t
	}
	c.reads++
	c.at = c.at.Add(time.Second)
	return c.at
}

// cnService builds the service every time row uses: inv behind it, a number
// generator, and clk as the server's clock when one is given (else the
// default, the machine's).
func cnService(store Store, inv domain.Invoice, clk clock.Clock) *Service {
	svc := NewService(store, &memInvoiceReader{invoices: map[string]domain.Invoice{inv.ID: inv}}, &fakeRefunder{})
	svc.SetNumberGenerator(&fakeCNNumbers{})
	svc.SetStripeRefundRecording(noStripeRefunds{}, nil, nil)
	if clk != nil {
		svc.SetClock(clk)
	}
	return svc
}
