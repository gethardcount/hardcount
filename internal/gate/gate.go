// Package gate answers whether a customer may be served. A gateway, such as a
// LiteLLM proxy, asks before each call. The rule is decided here, so a
// gateway needs none of its own.
//
// What is left of a customer's credit is slow to compute, because it counts
// the usage not yet invoiced. So the process keeps each customer's last
// figure and reads it again behind the asks. Figure means that amount
// throughout this package.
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
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/run"
)

// Every time and count here is a judgment, except maxIDLength.
const (
	// maxWait is the longest one ask takes, so the most it can slow a
	// gateway's call. Longer would give a fresh figure more often after a
	// change.
	maxWait = 2 * time.Second
	// maxAge is the oldest figure given, and how long a customer nobody asks
	// about is kept. A customer can go past zero by up to this long's usage.
	// A shorter age would answer 503 more often while the database is slow.
	maxAge = 5 * time.Minute
	// readLimit ends a slow read, which holds a connection and one of the
	// maxFigures slots. A customer whose read always takes longer is always
	// answered 503.
	readLimit = 30 * time.Second
	// After a read, wait refreshTimes times as long as it took before reading
	// the figure again, but at least refreshFloor and at most maxRefresh. So
	// one customer's reads use about a tenth of one connection's time at
	// most.
	//
	// maxRefresh leaves room for two reads of readLimit inside maxAge: the
	// one that gave the figure and the next one. So while reads succeed, a
	// new figure arrives before the old one is too old to give.
	refreshFloor = 5 * time.Second
	refreshTimes = 10
	maxRefresh   = maxAge - 2*readLimit
	// maxBackoff is the longest wait after a failed read. The wait starts at
	// refreshFloor and doubles. A customer whose reads keep failing takes a
	// slot once a minute at most, and is read within a minute of the database
	// recovering.
	maxBackoff = time.Minute
	// maxFigures is how many figures one process reads at once. It leaves
	// connections for other requests: a process has 20 by default
	// (DB_MAX_OPEN_CONNS), and the warning job uses up to 5 of its own.
	maxFigures = 5
	// maxReads is the most times one read reads the figure: once, and again
	// if the customer changed meanwhile. It stops a customer who keeps
	// changing from being read without end.
	maxReads = 3
	// maxIDLength is the longest external ID a customer can have, in
	// characters (customer.Service.Create checks it).
	maxIDLength = 255
)

// Reason is why a customer is served or refused.
type Reason string

const (
	CreditLeft       Reason = "credit_left"
	NotGated         Reason = "not_gated"
	CreditUsedUp     Reason = "credit_used_up"
	NoPlan           Reason = "no_plan"
	UnknownCustomer  Reason = "unknown_customer"
	ArchivedCustomer Reason = "archived_customer"
	NoCustomer       Reason = "no_customer"
)

// Decision is the answer to one ask. The figure's fields are null when the
// answer needs no figure.
type Decision struct {
	Serve              bool    `json:"serve"`
	Reason             Reason  `json:"reason"`
	ExternalCustomerID string  `json:"external_customer_id"`
	Currency           *string `json:"currency"`
	// EstimatedRemainingCents is what is left in Currency, never below zero.
	EstimatedRemainingCents *int64 `json:"estimated_remaining_cents"`
	// PastZeroCents is how far past zero the customer has gone, which their
	// next credit pays first. At most one of the two is above zero.
	PastZeroCents *int64     `json:"past_zero_cents"`
	ComputedAt    *time.Time `json:"computed_at"`
	AgeSeconds    *int       `json:"age_seconds"`
	// AskAgainSeconds is how long a gateway may keep this answer.
	AskAgainSeconds int `json:"ask_again_seconds"`
}

// Marks are what an answer depends on, besides usage and time. When any of
// them changes, the figure kept for the customer is read again.
type Marks struct {
	CustomerID string
	Archived   bool
	Gated      bool
	// Ledger is the newest entries of the customer's credit ledger, which only
	// grows.
	Ledger string
	// Subscriptions are the active ones, with their plans, periods and each
	// plan's latest from_now price change. Empty: none.
	Subscriptions string
	// Draws are the invoices still to draw on the customer's credit, with
	// their amounts due.
	Draws string
}

// needsFigure reports whether the answer depends on what is left.
func (m Marks) needsFigure() bool { return m.Gated && !m.Archived && m.Subscriptions != "" }

// MarksReader reads a customer's marks by the ID that usage names. It returns
// errs.ErrNotFound when there is no such customer. *PostgresStore implements
// it.
type MarksReader interface {
	Marks(ctx context.Context, tenantID, externalID string) (Marks, error)
}

// Figures reads what is left of a customer's credit, in the currency of their
// invoices. It returns false without an active subscription. *billing.Engine
// implements it.
type Figures interface {
	InvoicedCredit(ctx context.Context, tenantID, customerID string) (domain.CreditLiveCurrency, bool, error)
}

// Service answers asks. It keeps each customer's last figure in this
// process's memory. Every ask reads the customer's marks: what the answer
// depends on besides usage and time, such as ledger entries and
// subscriptions. If they have not changed since the figure was read, the ask
// gets that figure at once, and starts a read in the background when one is
// due.
type Service struct {
	marks   MarksReader
	figures Figures
	slots   chan struct{}

	mu    sync.Mutex
	held  map[key]*entry
	swept time.Time
}

// NewService returns a Service that keeps no figure yet.
func NewService(marks MarksReader, figures Figures) *Service {
	return &Service{marks: marks, figures: figures, slots: make(chan struct{}, maxFigures), held: map[key]*entry{}}
}

type key struct{ tenantID, customerID string }

// entry is what the process keeps for one customer whose answer needs a
// figure.
type entry struct {
	asked     time.Time
	last      *answer // nil until a read ends
	reading   *read   // nil when none is in flight; there is at most one
	readAfter time.Time
	// failures counts the failed reads in a row, and failed is the last of
	// them. It is not tried again before readAfter unless the marks change.
	failures int
	failed   *read
}

type answer struct {
	figure     domain.CreditLiveCurrency
	marks      Marks
	computedAt time.Time
	// readAt is when the read of the figure started, and due is when the next
	// one is due, both on this process's clock.
	readAt, due time.Time
}

type read struct {
	started time.Time
	marks   Marks
	done    chan struct{} // closed when answer and err are set
	answer  *answer
	took    time.Duration
	err     error
}

// Ask decides whether the customer may be served, within maxWait. Its error
// is errs.ErrUnavailable: the marks could not be read, or there is no figure
// younger than maxAge and none was read in time.
func (s *Service) Ask(ctx context.Context, tenantID, externalID string) (Decision, error) {
	externalID = strings.TrimSpace(externalID)
	if externalID == "" {
		return plain(externalID, false, NoCustomer), nil
	}
	if !utf8.ValidString(externalID) || utf8.RuneCountInString(externalID) > maxIDLength || strings.ContainsRune(externalID, 0) {
		return plain(externalID, false, UnknownCustomer), nil // no customer can have it
	}
	started := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	m, err := s.marks.Marks(waitCtx, tenantID, externalID)
	switch {
	case errors.Is(err, errs.ErrNotFound):
		return plain(externalID, false, UnknownCustomer), nil
	case err != nil:
		return Decision{}, unavailable(fmt.Errorf("read marks: %w", err))
	case m.Archived:
		return plain(externalID, false, ArchivedCustomer), nil
	case !m.Gated:
		return plain(externalID, true, NotGated), nil
	case m.Subscriptions == "":
		return plain(externalID, false, NoPlan), nil
	}
	k := key{tenantID, m.CustomerID}
	for {
		last, r := s.heldOrRead(ctx, k, externalID, m)
		if last != nil {
			return last.decision(externalID, time.Now()), nil
		}
		if r == nil {
			return s.older(k, externalID, errors.New("the last read failed, and the next is not due"))
		}
		select {
		case <-r.done:
		case <-waitCtx.Done():
			return s.older(k, externalID, fmt.Errorf("no figure within %s: %w", maxWait, waitCtx.Err()))
		}
		if r.err != nil {
			return s.older(k, externalID, r.err)
		}
		// Take this answer if it was read under the marks this ask read, or
		// if its read started after this ask did, so it saw at least as much.
		// A read that started earlier may have missed the change these marks
		// show: go round for a newer one.
		if r.answer.marks == m || !r.started.Before(started) {
			return r.answer.decision(externalID, time.Now()), nil
		}
	}
}

// plain is an answer that needs no figure.
func plain(externalID string, serve bool, reason Reason) Decision {
	return Decision{Serve: serve, Reason: reason, ExternalCustomerID: externalID, AskAgainSeconds: int(refreshFloor.Seconds())}
}

func unavailable(cause error) error {
	return errs.Unavailable("gate_unavailable", "no recent answer for this customer; ask again", cause)
}

// older answers with the last figure, although the customer has changed
// since, while it is younger than maxAge. Otherwise its error is
// errs.ErrUnavailable.
func (s *Service) older(k key, externalID string, cause error) (Decision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if e := s.held[k]; e != nil && e.last.young(now) {
		d := e.last.decision(externalID, now)
		d.AskAgainSeconds = 1
		return d, nil
	}
	return Decision{}, unavailable(cause)
}

// heldOrRead returns the customer's figure if it was read under m. If not, it
// returns the read to wait for, or nil when the last one failed and the next
// is not due. It starts a read when one is due.
func (s *Service) heldOrRead(ctx context.Context, k key, externalID string, m Marks) (*answer, *read) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.sweep(now)
	e := s.held[k]
	if e == nil {
		e = &entry{}
		s.held[k] = e
	}
	e.asked = now
	current := e.last.young(now) && e.last.marks == m
	due := !now.Before(e.readAfter)
	if !current && (e.failed == nil || e.failed.marks != m) {
		due = true
	}
	if e.reading == nil && due {
		e.reading = s.startRead(ctx, k, externalID, m, e)
	}
	if current {
		return e.last, nil
	}
	return nil, e.reading
}

// startRead reads the figure in the background under its own time limit, so a
// client that hangs up does not stop it and the next ask finds its figure.
func (s *Service) startRead(ctx context.Context, k key, externalID string, m Marks, e *entry) *read {
	r := &read{started: time.Now(), marks: m, done: make(chan struct{})}
	ctx, cancel := run.Detach(clock.WithoutInstant(ctx), readLimit)
	go func() {
		defer cancel()
		defer close(r.done)
		r.answer, r.took, r.err = s.read(ctx, k, externalID, m)
		if r.err != nil {
			slog.WarnContext(ctx, "gate: a customer's figure was not read", "tenant_id", k.tenantID, "customer_id", k.customerID, "error", r.err)
		}
		s.keep(e, r)
	}()
	return r
}

// keep stores the figure a read got, or how long to wait after its failure.
func (s *Service) keep(e *entry, r *read) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.reading = nil
	if r.err != nil {
		e.failed = r
		e.failures++
		e.readAfter = time.Now().Add(min(refreshFloor<<min(e.failures-1, 10), maxBackoff))
		return
	}
	e.failed, e.failures, e.last = nil, 0, r.answer
	e.readAfter = time.Now().Add(min(max(refreshFloor, refreshTimes*r.took), maxRefresh))
	e.last.due = e.readAfter
}

// sweep forgets the customers nobody asked about for maxAge.
func (s *Service) sweep(now time.Time) {
	if now.Sub(s.swept) < maxAge {
		return
	}
	s.swept = now
	for k, e := range s.held {
		if e.reading == nil && now.Sub(e.asked) >= maxAge {
			delete(s.held, k)
		}
	}
}

// read reads the figure, then the marks again. If they are no longer m, the
// customer changed while it read, such as a period that closed, and it starts
// over. took is how long the figure itself took.
//
// A panic becomes its error: a panic in a goroutine would stop the server.
func (s *Service) read(ctx context.Context, k key, externalID string, m Marks) (a *answer, took time.Duration, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "gate: a read panicked", "tenant_id", k.tenantID, "customer_id", k.customerID, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			err = fmt.Errorf("the read panicked: %v", p)
		}
	}()
	for range maxReads {
		readAt := time.Now()
		figure, took, err := s.readFigure(ctx, k)
		if err != nil {
			return nil, 0, err
		}
		after, err := s.marks.Marks(ctx, k.tenantID, externalID)
		if err != nil {
			return nil, 0, fmt.Errorf("read marks: %w", err)
		}
		if after == m {
			return &answer{figure: figure, marks: m, computedAt: clock.Now(ctx), readAt: readAt}, took, nil
		}
		if m = after; !m.needsFigure() {
			return nil, 0, errors.New("the customer needs no figure any more")
		}
	}
	return nil, 0, errors.New("the customer changed under every read")
}

func (s *Service) readFigure(ctx context.Context, k key) (domain.CreditLiveCurrency, time.Duration, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return domain.CreditLiveCurrency{}, 0, ctx.Err()
	}
	start := time.Now()
	// With no active subscription the figure is zero, and the marks say so.
	figure, _, err := s.figures.InvoicedCredit(ctx, k.tenantID, k.customerID)
	return figure, time.Since(start), err
}

// young reports whether the figure may be given. A nil answer may not.
func (a *answer) young(now time.Time) bool { return a != nil && now.Sub(a.readAt) < maxAge }

// decision turns the figure into an answer. A gateway may keep it until the
// next read is due, but no longer than refreshFloor, so that a change to the
// customer shows soon.
func (a *answer) decision(externalID string, now time.Time) Decision {
	figure, computedAt, age := a.figure, a.computedAt, int(now.Sub(a.readAt).Seconds())
	again := max(time.Second, min(refreshFloor, a.due.Sub(now)))
	d := plain(externalID, figure.EstimatedRemainingCents > 0, CreditUsedUp)
	if d.Serve {
		d.Reason = CreditLeft
	}
	d.Currency, d.EstimatedRemainingCents, d.PastZeroCents = &figure.Currency, &figure.EstimatedRemainingCents, &figure.PastZeroCents
	d.ComputedAt, d.AgeSeconds = &computedAt, &age
	d.AskAgainSeconds = int(again.Seconds())
	return d
}
