// Package gate answers whether a customer may be served: the read a gateway
// such as a LiteLLM proxy makes before each call. The rule is decided here, so
// a gateway holds none of its own.
package gate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

const (
	// refreshFloor and refreshTimes say when a held answer is read again: after
	// refreshTimes as long as its read took, and at least refreshFloor. So the
	// reads of one customer take at most a tenth of one connection's time.
	refreshFloor = 5 * time.Second
	refreshTimes = 10
	// maxAge is the oldest answer given.
	maxAge = 5 * time.Minute
	// readLimit ends one read. A read this long is next due at maxAge.
	readLimit = maxAge / refreshTimes
	// maxWait is how long an ask waits for a read when no answer is held.
	maxWait = 2 * time.Second
	// maxFigures is how many figures are read at once, so that asking about
	// many customers leaves connections for the other requests.
	maxFigures = 5
)

// Reason is why a customer is served or refused.
type Reason string

const (
	CreditLeft       Reason = "credit_left"
	NotGated         Reason = "not_gated"
	CreditUsedUp     Reason = "credit_used_up"
	NoSubscription   Reason = "no_subscription"
	UnknownCustomer  Reason = "unknown_customer"
	ArchivedCustomer Reason = "archived_customer"
	NoCustomer       Reason = "no_customer"
)

// Decision is the answer to one ask. The figure's fields are null when no
// figure was read.
type Decision struct {
	Serve              bool    `json:"serve"`
	Reason             Reason  `json:"reason"`
	ExternalCustomerID string  `json:"external_customer_id"`
	Currency           *string `json:"currency"`
	// EstimatedRemainingCents is what is left in Currency, never below zero.
	EstimatedRemainingCents *int64     `json:"estimated_remaining_cents"`
	ComputedAt              *time.Time `json:"computed_at"`
	AgeSeconds              *int       `json:"age_seconds"`
	// AskAgainSeconds is how long a gateway may keep this answer.
	AskAgainSeconds int `json:"ask_again_seconds"`
}

// Customers reads a customer by the ID usage names. Implemented by
// *customer.PostgresStore, the read usage ingest makes.
type Customers interface {
	GetByExternalID(ctx context.Context, tenantID, externalID string) (domain.Customer, error)
}

// Figures reads what is left of a customer's credit, in the currency the
// customer is invoiced in. false: no active subscription. Implemented by
// *billing.Engine.
type Figures interface {
	InvoicedCredit(ctx context.Context, tenantID, customerID string) (domain.CreditLiveCurrency, bool, error)
}

// Service holds each customer's last answer in this process. An ask gets the
// held answer at once, and starts a read behind it when it is due.
type Service struct {
	customers Customers
	figures   Figures
	slots     chan struct{}

	mu    sync.Mutex
	held  map[key]*entry
	swept time.Time
}

func NewService(customers Customers, figures Figures) *Service {
	return &Service{
		customers: customers, figures: figures,
		slots: make(chan struct{}, maxFigures),
		held:  map[key]*entry{},
	}
}

type key struct {
	tenantID   string
	livemode   bool
	externalID string
}

// entry is what is held for one customer.
type entry struct {
	customerID string  // empty until the first read finds the customer
	last       *answer // nil until a read ends, and after a Drop
	reading    *read   // nil when none is in flight
	readAfter  time.Time
}

type answer struct {
	serve      bool
	reason     Reason
	figure     *domain.CreditLiveCurrency
	computedAt time.Time
	// readAt is when the read started, on this process's clock.
	readAt  time.Time
	refresh time.Duration
}

type read struct {
	done   chan struct{} // closed when answer and err are set
	answer answer
	err    error
}

// Ask decides whether the customer may be served. Its error is an
// errs.ErrUnavailable: no answer younger than maxAge is held, and the read
// failed or is still going on after maxWait.
func (s *Service) Ask(ctx context.Context, tenantID, externalID string) (Decision, error) {
	externalID = strings.TrimSpace(externalID)
	if externalID == "" {
		return Decision{Reason: NoCustomer, AskAgainSeconds: int(refreshFloor.Seconds())}, nil
	}
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		return Decision{}, err
	}
	last, r := s.heldOrRead(ctx, key{tenantID, livemode, externalID})
	if last != nil {
		return last.decision(externalID), nil
	}
	select {
	case <-r.done:
		if r.err != nil {
			return Decision{}, unavailable(r.err)
		}
		return r.answer.decision(externalID), nil
	case <-time.After(maxWait):
		return Decision{}, unavailable(fmt.Errorf("the read took over %s", maxWait))
	case <-ctx.Done():
		return Decision{}, unavailable(ctx.Err())
	}
}

func unavailable(cause error) error {
	return errs.Unavailable("gate_unavailable", "no recent answer for this customer; ask again", cause)
}

// heldOrRead returns the held answer, or else the read to wait for. It starts
// a read when one is due.
func (s *Service) heldOrRead(ctx context.Context, k key) (*answer, *read) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	e := s.held[k]
	if e == nil {
		s.sweep(now)
		e = &entry{}
		s.held[k] = e
	}
	last := e.last
	if last != nil && now.Sub(last.readAt) >= maxAge {
		last = nil
	}
	if e.reading == nil && (last == nil || !now.Before(e.readAfter)) {
		e.reading = s.startRead(ctx, k, e)
	}
	return last, e.reading
}

// startRead reads behind the ask, with a limit of its own: a client that hangs
// up does not stop it, and the next ask finds its answer.
func (s *Service) startRead(ctx context.Context, k key, e *entry) *read {
	r := &read{done: make(chan struct{})}
	ctx, cancel := run.Detach(ctx, readLimit)
	go func() {
		defer cancel()
		defer close(r.done)
		r.answer, r.err = s.decide(ctx, k, e)
		if r.err != nil {
			slog.WarnContext(ctx, "gate: a customer's figure was not read", "tenant_id", k.tenantID, "error", r.err)
		}
		s.keep(k, e, r)
	}()
	return r
}

// keep holds the read's answer, unless a Drop came meanwhile: what the read saw
// may be from before the change. An unknown customer is not held, so made-up
// IDs take no memory and a customer just created is found at once.
func (s *Service) keep(k key, e *entry, r *read) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.reading != r {
		return
	}
	e.reading = nil
	switch {
	case r.err != nil:
		e.readAfter = time.Now().Add(refreshFloor)
	case r.answer.reason == UnknownCustomer:
		delete(s.held, k)
	default:
		e.last = &r.answer
		e.readAfter = time.Now().Add(r.answer.refresh)
	}
}

// sweep forgets the customers nobody asked about for maxAge.
func (s *Service) sweep(now time.Time) {
	if now.Sub(s.swept) < maxAge {
		return
	}
	s.swept = now
	for k, e := range s.held {
		if e.reading == nil && (e.last == nil || now.Sub(e.last.readAt) >= maxAge) {
			delete(s.held, k)
		}
	}
}

// Drop forgets a customer's answer, after a commit that changed their credit,
// their status or whether they are gated. The next ask reads it anew. Another
// replica keeps its answer until it is due.
func (s *Service) Drop(ctx context.Context, tenantID, customerID string) {
	livemode, err := postgres.Livemode(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "gate: an answer was not dropped", "tenant_id", tenantID, "customer_id", customerID, "error", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.held {
		// No customerID yet: the first read is still looking the customer up.
		if k.tenantID == tenantID && k.livemode == livemode && (e.customerID == customerID || e.customerID == "") {
			e.last, e.reading = nil, nil
		}
	}
}

// decide reads the customer, and their figure when they are gated. A panic is
// its error: a goroutine's panic would stop the server.
func (s *Service) decide(ctx context.Context, k key, e *entry) (a answer, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "gate: a read panicked", "tenant_id", k.tenantID, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			err = fmt.Errorf("the read panicked: %v", p)
		}
	}()
	a = answer{readAt: time.Now(), refresh: refreshFloor}
	cust, err := s.customers.GetByExternalID(ctx, k.tenantID, k.externalID)
	if errors.Is(err, errs.ErrNotFound) {
		a.reason = UnknownCustomer
		return a, nil
	}
	if err != nil {
		return answer{}, fmt.Errorf("read customer: %w", err)
	}
	s.mu.Lock()
	e.customerID = cust.ID
	s.mu.Unlock()
	switch {
	case cust.Status == domain.CustomerStatusArchived:
		a.reason = ArchivedCustomer
		return a, nil
	case !cust.StopWhenCreditRunsOut:
		a.serve, a.reason = true, NotGated
		return a, nil
	}
	return s.readFigure(ctx, k, cust.ID, a)
}

func (s *Service) readFigure(ctx context.Context, k key, customerID string, a answer) (answer, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return answer{}, ctx.Err()
	}
	start := time.Now()
	figure, ok, err := s.figures.InvoicedCredit(ctx, k.tenantID, customerID)
	if err != nil {
		return answer{}, err
	}
	a.refresh = max(refreshFloor, refreshTimes*time.Since(start))
	switch {
	case !ok:
		a.reason = NoSubscription
		return a, nil
	case figure.EstimatedRemainingCents > 0:
		a.serve, a.reason = true, CreditLeft
	default:
		a.reason = CreditUsedUp
	}
	a.figure, a.computedAt = &figure, clock.Now(ctx)
	return a, nil
}

func (a *answer) decision(externalID string) Decision {
	d := Decision{
		Serve: a.serve, Reason: a.reason, ExternalCustomerID: externalID,
		AskAgainSeconds: int(a.refresh.Seconds()),
	}
	if a.figure != nil {
		age := int(time.Since(a.readAt).Seconds())
		d.Currency, d.EstimatedRemainingCents = &a.figure.Currency, &a.figure.EstimatedRemainingCents
		d.ComputedAt, d.AgeSeconds = &a.computedAt, &age
	}
	return d
}
