// Package gate answers whether a customer may be served: the read a gateway
// such as a LiteLLM proxy makes before each call. The rule is decided here, so
// a gateway holds none of its own (ADR-142).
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

const (
	// maxWait is how long one ask takes at most.
	maxWait = 2 * time.Second
	// maxAge is the oldest figure given.
	maxAge = 5 * time.Minute
	// readLimit ends one read of a figure.
	readLimit = 30 * time.Second
	// A held figure is read again after refreshTimes as long as its read took,
	// between refreshFloor and maxRefresh. So one customer's reads take at most
	// a tenth of one connection's time, and a read ends before the figure it
	// replaces is too old.
	refreshFloor = 5 * time.Second
	refreshTimes = 10
	maxRefresh   = maxAge - 2*readLimit
	// maxBackoff is the longest wait after a failed read. It starts at
	// refreshFloor and doubles.
	maxBackoff = time.Minute
	// maxFigures is how many figures are read at once, so that asking about
	// many customers leaves connections for the other requests.
	maxFigures = 5
	// maxReads is how often one read starts over because the customer changed
	// under it.
	maxReads = 3
	// maxIDBytes is the longest external ID a customer can have.
	maxIDBytes = 255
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

// Decision is the answer to one ask. The figure's fields are null when the
// answer needs no figure.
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

// Marks are what an answer depends on, besides usage and time. A held figure is
// read again when any of them changed.
type Marks struct {
	CustomerID string
	Archived   bool
	Gated      bool
	// Ledger is the newest entries of the customer's credit ledger, which only
	// grows.
	Ledger string
	// Subscriptions are the active ones, with their plans and periods. Empty:
	// none.
	Subscriptions string
	// Draws are the invoices still to draw on the customer's credit, with
	// their amounts due.
	Draws string
}

// needsFigure reports whether the answer depends on what is left.
func (m Marks) needsFigure() bool { return m.Gated && !m.Archived && m.Subscriptions != "" }

// MarksReader reads a customer's marks by the ID usage names: errs.ErrNotFound
// when there is no such customer. Implemented by *PostgresStore.
type MarksReader interface {
	Marks(ctx context.Context, tenantID, externalID string) (Marks, error)
}

// Figures reads what is left of a customer's credit, in the currency the
// customer is invoiced in. false: no active subscription. Implemented by
// *billing.Engine.
type Figures interface {
	InvoicedCredit(ctx context.Context, tenantID, customerID string) (domain.CreditLiveCurrency, bool, error)
}

// Service holds each customer's last figure in this process. Every ask reads
// the customer's marks. While they are those the figure was read under, an ask
// gets it at once, and starts a read behind it when one is due. After a pause an
// ask waits for the read that is due, because usage is no mark.
type Service struct {
	marks   MarksReader
	figures Figures
	slots   chan struct{}

	mu    sync.Mutex
	held  map[key]*entry
	swept time.Time
}

// NewService holds nothing yet.
func NewService(marks MarksReader, figures Figures) *Service {
	return &Service{marks: marks, figures: figures, slots: make(chan struct{}, maxFigures), held: map[key]*entry{}}
}

type key struct{ tenantID, customerID string }

// entry is what is held for one customer whose answer needs a figure.
type entry struct {
	asked     time.Time
	last      *answer // nil until a read ends
	reading   *read   // nil when none is in flight; there is at most one
	readAfter time.Time
	// failures counts the reads that failed in a row, and failed is the last
	// one, which is not tried again before readAfter unless the marks change.
	failures int
	failed   *read
}

type answer struct {
	figure     domain.CreditLiveCurrency
	marks      Marks
	computedAt time.Time
	// readAt is when the figure's read started, and due when the next one is,
	// on this process's clock.
	readAt, due time.Time
}

type read struct {
	started time.Time
	marks   Marks
	done    chan struct{} // closed when answer and err are set
	answer  *answer
	took    time.Duration
	err     error
	// afterPause makes every ask wait for this read, the held figure or not.
	afterPause bool
}

// Ask decides whether the customer may be served, within maxWait. Its error is
// errs.ErrUnavailable: the marks were not read, or no figure younger than maxAge
// is held and none was read in time.
func (s *Service) Ask(ctx context.Context, tenantID, externalID string) (Decision, error) {
	externalID = strings.TrimSpace(externalID)
	if externalID == "" {
		return plain(externalID, false, NoCustomer), nil
	}
	if len(externalID) > maxIDBytes || !utf8.ValidString(externalID) || strings.ContainsRune(externalID, 0) {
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
		return plain(externalID, false, NoSubscription), nil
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
		// A read from before this ask may not have seen what the marks say.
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

// older is the answer when no figure was read under the marks: the last one,
// while it is younger than maxAge.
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

// heldOrRead returns the held figure when it was read under m and no read after
// a pause is in flight, or else the read to wait for, nil while a failed one is
// not due again. It starts a read when one is due.
//
// A gateway that keeps calling asks again within refreshFloor + maxWait: it keeps
// an answer for the first at most, and an ask takes the second at most. No ask for
// longer is a pause. A customer who used up their credit before it is so refused
// at the first ask after it, and one who never pauses waits for no read.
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
	paused := now.Sub(e.asked) > refreshFloor+maxWait
	e.asked = now
	current := e.last.young(now) && e.last.marks == m
	due := !now.Before(e.readAfter)
	if !current && (e.failed == nil || e.failed.marks != m) {
		due = true
	}
	if e.reading == nil && due {
		e.reading = s.startRead(ctx, k, externalID, m, e)
	}
	if paused && e.reading != nil {
		e.reading.afterPause = true
	}
	if current && (e.reading == nil || !e.reading.afterPause) {
		return e.last, nil
	}
	return nil, e.reading
}

// startRead reads behind the ask, with a limit of its own: a client that hangs
// up does not stop it, and the next ask finds its figure.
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

// keep holds the read's figure, or the wait after its failure.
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

// read reads the figure, and the marks again after it. When they are other than
// m the customer changed under it, such as a period that closed between the
// figure's reads, and it starts over. took is the last figure's own time. A
// panic is its error: a goroutine's panic would stop the server.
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

// decision is the figure's answer. A gateway keeps it until the next read is due,
// at least a second and at most refreshFloor, because a change of the marks shows
// on the next ask.
func (a *answer) decision(externalID string, now time.Time) Decision {
	figure, computedAt, age := a.figure, a.computedAt, int(now.Sub(a.readAt).Seconds())
	again := max(time.Second, min(refreshFloor, a.due.Sub(now)))
	d := plain(externalID, figure.EstimatedRemainingCents > 0, CreditUsedUp)
	if d.Serve {
		d.Reason = CreditLeft
	}
	d.Currency, d.EstimatedRemainingCents, d.ComputedAt, d.AgeSeconds = &figure.Currency, &figure.EstimatedRemainingCents, &computedAt, &age
	d.AskAgainSeconds = int(again.Seconds())
	return d
}
