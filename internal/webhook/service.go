// Package webhook sends events to the endpoints that a tenant registers. An
// event waits in webhook_outbox, is saved with a delivery for each endpoint,
// and is sent again after a failure.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/gethardcount/hardcount/internal/platform/leader"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/run"
	"github.com/gethardcount/hardcount/internal/platform/scheduler"
)

// maxRetries is how often a failed delivery is sent again. With the first
// attempt that makes 6 attempts.
const maxRetries = 5

// A lease keeps the retry worker off a delivery while someone sends it. There
// are two, because they cover different work:
//
//   - birthLeaseWindow covers the first attempt at a new delivery: one POST,
//     the reads around it and the mark. After a crash the retry worker takes
//     the delivery when it ends, so it is also how late such a delivery can
//     be.
//   - retryClaimLease covers a whole batch of retries. It is computed from the
//     batch size. If it were too short, a delivery could be claimed again
//     while it is being sent, and arrive twice.
//
// Recording a result replaces next_retry_at, so a lease never delays a planned
// retry.
const (
	birthLeaseWindow = 120 * time.Second

	// perRetryRowBudget limits one attempt, the first or a retry: the 10 s
	// POST and the reads around it.
	perRetryRowBudget = 13 * time.Second

	// retryConcurrency is how many retries are sent at once. Four keeps the
	// worker to a small share of the database connections, and a batch of ten
	// to 39 s at worst instead of 130 s.
	retryConcurrency = 4
	retryLeaseMargin = 60 * time.Second
)

func retryClaimLease(batch int) time.Duration {
	return time.Duration(batch)*perRetryRowBudget + retryLeaseMargin
}

// retryBackoffs is the wait before each retry: entry i is the wait after
// attempt i+1 fails.
var retryBackoffs = [maxRetries]time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	24 * time.Hour,
}

// deliveryGiveUpMargin is how long a delivery may stay pending after its last
// retry was due, before the worker gives it up (deliveryGiveUpAfter).
//
// A delivery that is still being retried must not be given up. It can run late
// by the jitter, the wait for a free worker, and any time the worker did not
// run. A day allows for a worker that stood still that long. Waiting costs
// little: one claim for each lease.
const deliveryGiveUpMargin = 24 * time.Hour

// deliveryGiveUpAfter returns the age at which a delivery that is still
// pending is given up: all the waits in retryBackoffs plus
// deliveryGiveUpMargin. It is then marked failed without being sent
// (giveUpDelivery).
//
// Without this limit, a delivery whose result is never recorded would be
// claimed again after every lease, without end. That happens when reading its
// endpoint or event keeps failing, or recording the result does. attempt_count
// cannot be the limit, because only a recorded result changes it.
//
// The doctor check webhook_delivery_pending_past_give_up states the same age
// in SQL. TestDoctorCheck_StatesTheDeliveryGiveUpAge fails when the two
// differ.
func deliveryGiveUpAfter() time.Duration {
	total := deliveryGiveUpMargin
	for _, wait := range retryBackoffs {
		total += wait
	}
	return total
}

// The error texts that the worker stores on a delivery. The API and the
// dashboard show them.
const (
	// deliveryPanicMessage is stored for an attempt that panicked. The panic
	// itself is only in the log.
	deliveryPanicMessage = "internal error during the delivery attempt"
	// deliveryGaveUpMessage is stored when a delivery is given up. "No final
	// outcome" is true whether no attempt was recorded or some failed.
	deliveryGaveUpMessage = "gave up: still pending past the whole retry schedule, with no final outcome recorded"
)

type Service struct {
	store       Store
	client      HTTPClient
	syncDeliver bool // When true, deliver synchronously (for tests)
	// allowLoopback accepts an endpoint on this machine (localhost, 127.x,
	// ::1), for development. Saving an endpoint and sending to it both read
	// this one flag. Otherwise an endpoint could be saved that is never
	// reached. In production it is off, because such a URL would let a tenant
	// send requests to the server itself.
	allowLoopback bool
}

// HTTPClient sends a request. Tests pass their own.
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// NewService returns the service. appEnv is config.Config.Env; only outside
// "production" may an endpoint be on this machine.
func NewService(store Store, client HTTPClient, appEnv string) *Service {
	allowLoopback := appEnv != "production"
	if client == nil {
		client = &http.Client{
			Timeout:   10 * time.Second,
			Transport: ssrfHardenedTransport(allowLoopback),
			// Do not follow a redirect; it counts as a failed delivery. After
			// a 301 or 302 the client would send a GET without the body, and a
			// 200 to that would mark the event as delivered.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &Service{store: store, client: client, allowLoopback: allowLoopback}
}

// ssrfHardenedTransport returns a transport that refuses to connect to private
// and internal addresses. Checking the URL when it is saved is not enough,
// because the host name may point elsewhere by the time of sending.
// dialControl decides, because it sees the address that is connected to.
//
// With HTTPS_PROXY set, the connection goes to the proxy. Then only the
// proxy's address is checked here, and the proxy looks up the endpoint's.
//
// Both dial hooks defer recoverDialHook, because they run outside the
// goroutine that sends the delivery.
func ssrfHardenedTransport(allowLoopback bool) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = func(ctx context.Context, network, addr string) (_ net.Conn, err error) {
		defer recoverDialHook(ctx, addr, &err)
		return ssrfSafeDialContext(ctx, network, addr, allowLoopback)
	}
	return t
}

// errDialHookPanicked is what a dial hook returns after a panic
// (recoverDialHook). It gives no detail, because the tenant sees a delivery's
// error.
var errDialHookPanicked = errors.New(deliveryPanicMessage)

// recoverDialHook turns a panic in a dial hook into errDialHookPanicked, in
// the hook's result err. The connection is then refused, and attemptDelivery
// counts a failed attempt.
//
// guardAttempt cannot catch such a panic, because net/http and net call the
// hooks on goroutines of their own. Without this, the panic would end the
// process.
//
// It also logs the panic. The stack exists only here, and the dialer drops one
// address's error when another address connects.
func recoverDialHook(ctx context.Context, address string, err *error) {
	r := recover()
	if r == nil {
		return
	}
	slog.ErrorContext(ctx, "webhook delivery attempt panicked in a dial hook; the connection is refused",
		"address", address,
		"panic", r,
		"stack", string(debug.Stack()),
	)
	*err = errDialHookPanicked
}

// ssrfSafeDialContext connects to addr after two checks. assertDialAddrAllowed
// looks up the host name and refuses it if any address is blocked. The dialer
// then does a lookup of its own, which may give another answer. So dialControl
// checks again, on the address that is connected to.
func ssrfSafeDialContext(ctx context.Context, network, addr string, allowLoopback bool) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if err := assertDialAddrAllowed(host, allowLoopback); err != nil {
		return nil, err
	}
	d := &net.Dialer{Timeout: 10 * time.Second, Control: dialControl(allowLoopback)}
	return d.DialContext(ctx, network, addr)
}

// dialControl returns the hook that the dialer calls for each address just
// before it connects. It refuses a blocked address, whatever the host name
// pointed to before, and one that does not parse. allowLoopback is as in
// assertDialAddrAllowed.
func dialControl(allowLoopback bool) func(network, address string, _ syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) (err error) {
		// Control is given no context.
		defer recoverDialHook(context.Background(), address, &err) //nolint:forbidigo // ctx-root: a log line in a dial hook, which is given no context
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("refusing to dial unparseable address %q: %w", address, err)
		}
		addr := ap.Addr()
		if allowLoopback && addr.IsLoopback() {
			return nil
		}
		if isBlockedIP(addr) {
			return fmt.Errorf("refusing to dial private/internal address %s", addr)
		}
		return nil
	}
}

// lookupIP looks up a host name for the checks here. It is a variable so that
// a test can give the check another answer than the dialer gets.
var lookupIP = net.LookupIP

// assertDialAddrAllowed returns an error if host, a name or an IP address,
// leads to a blocked address. One blocked address among several is enough,
// because the dialer might pick that one.
//
// With allowLoopback, this machine's own addresses are allowed. Other private
// addresses stay blocked, so a development server cannot reach into its
// network.
func assertDialAddrAllowed(host string, allowLoopback bool) error {
	if addr, err := netip.ParseAddr(host); err == nil {
		if allowLoopback && addr.IsLoopback() {
			return nil
		}
		if isBlockedIP(addr) {
			return fmt.Errorf("refusing to dial private/internal address %s", addr)
		}
		return nil
	}
	ips, err := lookupIP(host)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", host, err)
	}
	for _, ip := range ips {
		addr, _ := netip.AddrFromSlice(ip) // not an address: the zero Addr, which isBlockedIP refuses
		if allowLoopback && addr.IsLoopback() {
			continue
		}
		if isBlockedIP(addr) {
			return fmt.Errorf("refusing to dial private/internal address %s (resolved from %q)", ip, host)
		}
	}
	return nil
}

// isBlockedIP reports whether a webhook must not be sent to addr: a loopback,
// private, link-local, multicast or unspecified address, one in
// blockedPrefixes, or the zero Addr. An IPv6 address that carries an IPv4 one
// (::ffff:a.b.c.d, or in nat64Prefix) is judged by that.
//
// Every address check calls it, so saving an endpoint refuses the same
// addresses as sending to it.
func isBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	// Turn an IPv4 address written as IPv6 back into IPv4, and drop the zone.
	// The resolver returns the first form, and a prefix matches neither.
	addr = addr.Unmap().WithZone("")
	if nat64Prefix.Contains(addr) {
		b := addr.As16()
		addr = netip.AddrFrom4([4]byte(b[12:]))
	}
	if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() ||
		addr.IsPrivate() || addr.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// NewTestService returns a service that sends in the caller's goroutine, for
// tests.
func NewTestService(store Store, client HTTPClient) *Service {
	svc := NewService(store, client, "local")
	svc.syncDeliver = true
	return svc
}

// nat64Prefix is the range that NAT64 uses (RFC 6052). On an IPv6-only network
// an IPv4 host gets an address in it, whose last four bytes are the IPv4
// address.
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// blockedPrefixes are the reserved ranges that netip.Addr has no method for.
// The IPv6 ones are blocked whole: they can carry an IPv4 address in a form
// that isBlockedIP does not read, or are old local ranges.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this" network (RFC 1122)
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments (RFC 6890)
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking (RFC 2544)
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved (RFC 1112), with the broadcast address
	netip.MustParsePrefix("::/96"),           // IPv4-compatible (RFC 4291, deprecated)
	netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated (RFC 6145)
	netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64 (RFC 8215): its layout is the operator's
	netip.MustParsePrefix("fec0::/10"),       // site-local (RFC 3879, deprecated)
	netip.MustParsePrefix("2001::/32"),       // Teredo (RFC 4380)
	netip.MustParsePrefix("2002::/16"),       // 6to4 (RFC 3056)
}

// isLoopbackHost reports whether host is exactly "localhost" or a loopback IP
// address. A name like "localhost.evil.com" is not, and must use HTTPS.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateWebhookURL checks that an endpoint's URL uses HTTPS and leads to a
// public address. With allowLoopback, a URL on this machine is accepted, also
// with plain HTTP. Without it, such a URL is refused here, where the user sees
// why, because no delivery would reach it.
func validateWebhookURL(rawURL string, allowLoopback bool) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return errs.Invalid("url", "must be a valid URL")
	}
	host := parsed.Hostname()
	loopback := isLoopbackHost(host)

	if loopback {
		if !allowLoopback {
			return errs.Invalid("url", "can't be localhost on this server. Use a public https:// address")
		}
		if parsed.Scheme != "https" && parsed.Scheme != "http" {
			return errs.Invalid("url", "must be an http(s) URL")
		}
		return nil
	}
	if parsed.Scheme != "https" {
		return errs.Invalid("url", "must start with https://")
	}

	// Check every address of the host, as the dialer does when it sends.
	ips, err := lookupIP(host)
	if err != nil {
		return errs.Invalid("url", fmt.Sprintf("can't be reached: no address was found for %s", host))
	}
	for _, ip := range ips {
		addr, _ := netip.AddrFromSlice(ip) // not an address: the zero Addr, which isBlockedIP refuses
		if isBlockedIP(addr) {
			return errs.Invalid("url", fmt.Sprintf("points to a private network address (%s). Use a public address", ip))
		}
	}

	return nil
}

type CreateEndpointInput struct {
	URL         string   `json:"url"`
	Description string   `json:"description,omitempty"`
	Events      []string `json:"events"`
}

// validateEventNames refuses an event name that Hardcount never sends.
// Otherwise an endpoint with a mistyped name would silently get nothing. "*"
// means every event.
func validateEventNames(events []string) error {
	for _, e := range events {
		if e == "*" {
			continue
		}
		// "invoice.*" is valid if at least one event starts with "invoice.".
		if prefix, ok := strings.CutSuffix(e, ".*"); ok {
			matchesAny := false
			for known := range domain.KnownWebhookEventTypes {
				if strings.HasPrefix(known, prefix+".") {
					matchesAny = true
					break
				}
			}
			if matchesAny {
				continue
			}
		}
		if !domain.KnownWebhookEventTypes[e] {
			return errs.Invalid("events", fmt.Sprintf(
				"unknown event type %q — Hardcount never emits it, so this subscription would receive silence; see the event catalog in docs/api/webhook-events.md", e))
		}
	}
	return nil
}

// UpdateEndpointInput says what to change. A nil field stays as it is.
type UpdateEndpointInput struct {
	URL         *string   `json:"url,omitempty"`
	Description *string   `json:"description,omitempty"`
	Events      *[]string `json:"events,omitempty"`
	Active      *bool     `json:"active,omitempty"`
}

// UpdateEndpoint changes the URL, description, events or active flag. The
// signing secret stays the same.
func (s *Service) UpdateEndpoint(ctx context.Context, tenantID, id string, input UpdateEndpointInput) (domain.WebhookEndpoint, error) {
	ep, err := s.store.GetEndpoint(ctx, tenantID, id)
	if err != nil {
		return domain.WebhookEndpoint{}, err
	}
	if input.URL != nil {
		rawURL := strings.TrimSpace(*input.URL)
		if rawURL == "" {
			return domain.WebhookEndpoint{}, errs.Required("url")
		}
		if err := validateWebhookURL(rawURL, s.allowLoopback); err != nil {
			return domain.WebhookEndpoint{}, err
		}
		ep.URL = rawURL
	}
	if input.Description != nil {
		ep.Description = strings.TrimSpace(*input.Description)
	}
	if input.Events != nil {
		events := *input.Events
		if len(events) == 0 {
			events = []string{"*"}
		}
		if err := validateEventNames(events); err != nil {
			return domain.WebhookEndpoint{}, err
		}
		ep.Events = events
	}
	if input.Active != nil {
		ep.Active = *input.Active
	}
	return s.store.UpdateEndpoint(ctx, tenantID, ep)
}

type CreateEndpointResult struct {
	Endpoint domain.WebhookEndpoint `json:"endpoint"`
	Secret   string                 `json:"secret"` // Shown once
}

func (s *Service) CreateEndpoint(ctx context.Context, tenantID string, input CreateEndpointInput) (CreateEndpointResult, error) {
	rawURL := strings.TrimSpace(input.URL)
	if rawURL == "" {
		return CreateEndpointResult{}, errs.Required("url")
	}
	if err := validateWebhookURL(rawURL, s.allowLoopback); err != nil {
		return CreateEndpointResult{}, err
	}

	events := input.Events
	if len(events) == 0 {
		events = []string{"*"}
	}
	if err := validateEventNames(events); err != nil {
		return CreateEndpointResult{}, err
	}

	secretBytes := make([]byte, 24)
	rand.Read(secretBytes)
	secret := "whsec_" + hex.EncodeToString(secretBytes)

	ep, err := s.store.CreateEndpoint(ctx, tenantID, domain.WebhookEndpoint{
		URL:         rawURL,
		Description: strings.TrimSpace(input.Description),
		Secret:      secret,
		Events:      events,
		Active:      true,
	})
	if err != nil {
		return CreateEndpointResult{}, err
	}

	return CreateEndpointResult{Endpoint: ep, Secret: secret}, nil
}

// SecretRotationGracePeriod is how long the old secret stays valid after a
// rotation. It gives a team three days to deploy the new one. A leaked secret
// also stays usable that long.
const SecretRotationGracePeriod = 72 * time.Hour

// RotateSecret gives an endpoint a new signing secret and returns it with the
// end of the old one's time. Until then, events are signed with both secrets
// (buildSignatureHeader), so the receiver can change over without losing
// events. The new secret is returned only here.
func (s *Service) RotateSecret(ctx context.Context, tenantID, endpointID string) (RotateSecretResult, error) {
	secretBytes := make([]byte, 24)
	rand.Read(secretBytes)
	newSecret := "whsec_" + hex.EncodeToString(secretBytes)

	ep, err := s.store.RotateEndpointSecret(ctx, tenantID, endpointID, newSecret, SecretRotationGracePeriod)
	if err != nil {
		return RotateSecretResult{}, err
	}
	return RotateSecretResult{
		Secret:             newSecret,
		SecondaryValidTill: ep.SecondarySecretExpiresAt,
	}, nil
}

// RotateSecretResult is the new secret, and until when the old one is valid.
type RotateSecretResult struct {
	Secret             string     `json:"secret"`
	SecondaryValidTill *time.Time `json:"secondary_valid_until,omitempty"`
}

func (s *Service) ListEndpoints(ctx context.Context, tenantID string) ([]domain.WebhookEndpoint, error) {
	return s.store.ListEndpoints(ctx, tenantID)
}

func (s *Service) DeleteEndpoint(ctx context.Context, tenantID, id string) error {
	return s.store.DeleteEndpoint(ctx, tenantID, id)
}

// dispatchFromOutbox makes a webhook event from one outbox row, with a
// delivery for each endpoint that listens, and starts the first attempts. The
// event, its deliveries and the row's mark are saved together
// (CreateEventWithDeliveries). An empty outboxRowID marks no row.
//
// If the row is no longer pending, another claim saved its event or gave it
// up. Then nothing is written or sent, and the error wraps
// ErrOutboxRowNotPending.
//
// ListEndpoints returns only endpoints of ctx's mode, through row-level
// security. The check of ep.Livemode repeats that, so that a test event can
// never reach a live endpoint.
func (s *Service) dispatchFromOutbox(ctx context.Context, outboxRowID, tenantID, eventType string, payload map[string]any) error {
	endpoints, err := s.store.ListEndpoints(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("list endpoints: %w", err)
	}
	evLivemode, err := postgres.Livemode(ctx)
	if err != nil {
		return err
	}
	var matched []domain.WebhookEndpoint
	for _, ep := range endpoints {
		if !ep.Active || ep.Livemode != evLivemode || !matchesEvent(ep.Events, eventType) {
			continue
		}
		matched = append(matched, ep)
	}
	epIDs := make([]string, len(matched))
	for i, ep := range matched {
		epIDs[i] = ep.ID
	}

	event, deliveries, err := s.store.CreateEventWithDeliveries(ctx, tenantID, domain.WebhookEvent{
		EventType: eventType,
		Payload:   payload,
	}, epIDs, birthLeaseWindow, outboxRowID)
	if err != nil {
		return fmt.Errorf("create event: %w", err)
	}

	s.spawnAttempts(ctx, event, matched, deliveries)
	return nil
}

// spawnAttempts starts the first attempt at each new delivery, in a goroutine
// of its own. It runs on after the request or batch that made the event, and
// nothing waits for it. After a crash the retry worker takes the delivery when
// its lease ends. Tests run the attempts in the caller's goroutine.
func (s *Service) spawnAttempts(ctx context.Context, event domain.WebhookEvent, matched []domain.WebhookEndpoint, deliveries []domain.WebhookDelivery) {
	for i := range matched {
		ep, d := matched[i], deliveries[i]
		if s.syncDeliver {
			s.attemptDelivery(postgres.WithLivemode(ctx, event.Livemode), d, ep, event)
			continue
		}
		dCtx, cancel := run.Detach(postgres.WithLivemode(ctx, event.Livemode), perRetryRowBudget)
		go func() {
			defer cancel()
			s.guardAttempt(dCtx, d, func() { s.attemptDelivery(dCtx, d, ep, event) })
		}()
	}
}

// guardAttempt runs attempt, the work on one delivery, and turns a panic into
// a failed attempt. Without it, the panic would end the process, and with it
// the API and all background jobs. The dial hooks run on other goroutines and
// recover for themselves (recoverDialHook).
//
// The panic counts as an attempt (scheduleRetryOrFail), so the delivery ends
// as failed after its last retry. Otherwise it would be claimed and panic
// again after every lease.
//
// ctx must carry the delivery's mode, which recording the result needs. d is
// the delivery as it was claimed. If the attempt recorded its result before
// the panic, the second record is refused, because attempt_count has changed.
func (s *Service) guardAttempt(ctx context.Context, d domain.WebhookDelivery, attempt func()) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		// Take the stack here, while it still shows where the panic was.
		slog.ErrorContext(ctx, "webhook delivery attempt panicked; counting a failed attempt",
			"delivery_id", d.ID,
			"endpoint_id", d.WebhookEndpointID,
			"tenant_id", d.TenantID,
			"panic", r,
			"stack", string(debug.Stack()),
		)
		// Recording the attempt may panic too, if that is where the first
		// panic came from. The delivery then keeps its lease. If that happens
		// each time, it stays pending, and the doctor check
		// webhook_delivery_pending_past_give_up reports it.
		defer func() {
			if again := recover(); again != nil {
				slog.ErrorContext(ctx, "webhook delivery: counting the panicked attempt panicked too; the row keeps its lease",
					"delivery_id", d.ID,
					"tenant_id", d.TenantID,
					"panic", again,
					"stack", string(debug.Stack()),
				)
			}
		}()
		s.scheduleRetryOrFail(ctx, d, deliveryPanicMessage)
	}()
	attempt()
}

// markDelivery records the result of an attempt. Every result goes through it.
// expectedAttempts is the attempt_count that the caller read
// (Store.UpdateDelivery).
//
// It writes even when ctx has ended (run.Record), for example at shutdown. The
// request has been sent by then, and if a success were not recorded, it would
// be sent again. ctx's mode is kept (ADR-072).
func (s *Service) markDelivery(ctx context.Context, d domain.WebhookDelivery, expectedAttempts int) error {
	markCtx, cancel := run.Record(ctx)
	defer cancel()
	_, err := s.store.UpdateDelivery(markCtx, d.TenantID, d, expectedAttempts)
	return err
}

// scheduleRetryOrFail counts a failed attempt and plans the next one, or marks
// the delivery failed after the last.
func (s *Service) scheduleRetryOrFail(ctx context.Context, d domain.WebhookDelivery, errMsg string) {
	d.AttemptCount++
	d.ErrorMessage = errs.Clip(errMsg, 500)

	// Every wait in retryBackoffs has been used. At exactly maxRetries the
	// last one is still to come, so the comparison is > and not >=.
	if d.AttemptCount > maxRetries {
		now := time.Now().UTC()
		d.Status = domain.DeliveryFailed
		d.CompletedAt = &now
		d.NextRetryAt = nil
		// Count only a delivery that failed for good. Counting each failed
		// attempt would make the failure rate look worse than it is.
		recordWebhookDelivery("failed")
		slog.ErrorContext(ctx, "webhook delivery permanently failed",
			"delivery_id", d.ID,
			"endpoint_id", d.WebhookEndpointID,
			"attempts", d.AttemptCount,
			"error", errMsg,
		)
	} else {
		jitter := time.Duration(mrand.IntN(30)) * time.Second
		nextRetry := time.Now().UTC().Add(retryBackoffs[d.AttemptCount-1] + jitter)
		d.Status = domain.DeliveryPending
		d.NextRetryAt = &nextRetry
		slog.WarnContext(ctx, "webhook delivery scheduled for retry",
			"delivery_id", d.ID,
			"endpoint_id", d.WebhookEndpointID,
			"attempt", d.AttemptCount,
			"next_retry_at", nextRetry.Format(time.RFC3339),
			"error", errMsg,
		)
	}

	// The count before the ++ above is the one this attempt read.
	if err := s.markDelivery(ctx, d, d.AttemptCount-1); err != nil {
		slog.WarnContext(ctx, "webhook: retry/fail mark not applied", "delivery_id", d.ID, "error", err)
	}
}

// giveUpDelivery marks a delivery as failed, without sending it, because it is
// older than deliveryGiveUpAfter. attempt_count stays, since no attempt was
// made. The stored error keeps the last attempt's error, if there was one.
//
// The metric and the log line come after the mark, so a delivery that another
// worker finished first is not counted.
func (s *Service) giveUpDelivery(ctx context.Context, d domain.WebhookDelivery, age time.Duration) {
	now := time.Now().UTC()
	lastError := d.ErrorMessage
	d.Status = domain.DeliveryFailed
	d.ErrorMessage = deliveryGaveUpMessage
	if lastError != "" {
		d.ErrorMessage = errs.Clip(deliveryGaveUpMessage+" (last error: "+lastError+")", 500)
	}
	d.CompletedAt = &now
	d.NextRetryAt = nil
	if err := s.markDelivery(ctx, d, d.AttemptCount); err != nil {
		slog.WarnContext(ctx, "webhook: give-up mark not applied", "delivery_id", d.ID, "error", err)
		return
	}
	recordWebhookDelivery("failed")
	slog.ErrorContext(ctx, "webhook delivery given up: still pending past the whole retry schedule, with no final outcome recorded",
		"delivery_id", d.ID,
		"endpoint_id", d.WebhookEndpointID,
		"tenant_id", d.TenantID,
		"attempts", d.AttemptCount,
		"age", age.Round(time.Minute).String(),
		"give_up_after", deliveryGiveUpAfter().String(),
		"last_error", lastError,
	)
}

func matchesEvent(subscribed []string, eventType string) bool {
	for _, s := range subscribed {
		if s == "*" || s == eventType {
			return true
		}
		// "invoice.*" matches every event that starts with "invoice.".
		if strings.HasSuffix(s, ".*") {
			prefix := strings.TrimSuffix(s, ".*")
			if strings.HasPrefix(eventType, prefix+".") {
				return true
			}
		}
	}
	return false
}

func computeSignature(payload []byte, timestamp, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "." + string(payload)))
	return hex.EncodeToString(mac.Sum(nil))
}

// buildSignatureHeader returns the Hardcount-Signature header:
// "t=<ts>,v1=<sig>". While the old secret of a rotation is valid, a second v1=
// is added, signed with it. A receiver should accept the event if any v1=
// matches.
func buildSignatureHeader(timestamp string, body []byte, ep domain.WebhookEndpoint, now time.Time) string {
	primary := computeSignature(body, timestamp, ep.Secret)
	if ep.SecondarySecret == "" || ep.SecondarySecretExpiresAt == nil || !now.Before(*ep.SecondarySecretExpiresAt) {
		return fmt.Sprintf("t=%s,v1=%s", timestamp, primary)
	}
	secondary := computeSignature(body, timestamp, ep.SecondarySecret)
	return fmt.Sprintf("t=%s,v1=%s,v1=%s", timestamp, primary, secondary)
}

// ListEvents returns one page of a tenant's webhook events, newest first,
// and how many there are.
func (s *Service) ListEvents(ctx context.Context, tenantID string, limit, offset int) ([]domain.WebhookEvent, int, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.store.ListEvents(ctx, tenantID, limit, offset)
}

// EventDeliveryStatuses returns one status for each event, as
// Store.EventDeliveryStatuses does.
func (s *Service) EventDeliveryStatuses(ctx context.Context, tenantID string, eventIDs []string) (map[string]string, error) {
	return s.store.EventDeliveryStatuses(ctx, tenantID, eventIDs)
}

// GetEvent returns one event of the tenant.
func (s *Service) GetEvent(ctx context.Context, tenantID, id string) (domain.WebhookEvent, error) {
	return s.store.GetEvent(ctx, tenantID, id)
}

// ListDeliveries returns the deliveries of an event and of every replay of it.
func (s *Service) ListDeliveries(ctx context.Context, tenantID, eventID string) ([]domain.WebhookDelivery, error) {
	return s.store.ListDeliveries(ctx, tenantID, eventID)
}

// ReplayResult is the answer of POST /v1/webhook_events/{id}/replay.
type ReplayResult struct {
	// EventID is the new event.
	EventID string `json:"event_id"`
	// ReplayOf is the original event, also when a replay was replayed. The
	// dashboard shows all of them together.
	ReplayOf string `json:"replay_of"`
	// Status is always "queued": the event is saved, and is sent after the
	// response.
	Status string `json:"status"`
}

// Replay sends an event again, to every active endpoint that listens for it.
// It saves a copy with deliveries of its own, so the history of the original
// stays as it was. Each call makes another copy. The receiver gets the
// original's ID and time (attemptDelivery).
func (s *Service) Replay(ctx context.Context, tenantID, eventID string) (ReplayResult, error) {
	original, err := s.store.GetEvent(ctx, tenantID, eventID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return ReplayResult{}, fmt.Errorf("%w: webhook event", errs.ErrNotFound)
		}
		return ReplayResult{}, fmt.Errorf("get event: %w", err)
	}

	clone, err := s.store.CreateReplayEvent(ctx, tenantID, eventID)
	if err != nil {
		return ReplayResult{}, fmt.Errorf("create replay event: %w", err)
	}

	// Name the original, also when the event was itself a replay.
	rootID := eventID
	if clone.ReplayOfEventID != nil && *clone.ReplayOfEventID != "" {
		rootID = *clone.ReplayOfEventID
	}

	endpoints, err := s.store.ListEndpoints(ctx, tenantID)
	if err != nil {
		return ReplayResult{}, fmt.Errorf("list endpoints: %w", err)
	}
	var matched []domain.WebhookEndpoint
	for _, ep := range endpoints {
		if !ep.Active || ep.Livemode != clone.Livemode || !matchesEvent(ep.Events, clone.EventType) {
			continue
		}
		matched = append(matched, ep)
	}
	epIDs := make([]string, len(matched))
	for i, ep := range matched {
		epIDs[i] = ep.ID
	}
	// The copy is saved already. If the process stops before its deliveries
	// are, nothing is sent, and the operator has to replay again.
	deliveries, err := s.store.CreateDeliveriesForEvent(postgres.WithLivemode(ctx, clone.Livemode), tenantID, clone.ID, epIDs, birthLeaseWindow)
	if err != nil {
		return ReplayResult{}, fmt.Errorf("create replay deliveries: %w", err)
	}
	s.spawnAttempts(ctx, clone, matched, deliveries)

	slog.InfoContext(ctx, "webhook event replayed",
		"event_id", clone.ID,
		"replay_of", rootID,
		"event_type", clone.EventType,
	)
	_ = original // referenced for not-found semantics above
	status := "queued"
	if len(matched) == 0 {
		status = "no_matching_endpoints"
	}
	return ReplayResult{
		EventID:  clone.ID,
		ReplayOf: rootID,
		Status:   status,
	}, nil
}

// ListEndpointDeliveries returns one page of an endpoint's deliveries, the
// newest first, and how many there are.
func (s *Service) ListEndpointDeliveries(ctx context.Context, tenantID, endpointID string, limit, offset int) ([]domain.WebhookDelivery, int, error) {
	// Read the endpoint first. An unknown ID must be a 404, because an empty
	// list would look as if all were well.
	if _, err := s.store.GetEndpoint(ctx, tenantID, endpointID); err != nil {
		return nil, 0, err
	}
	return s.store.ListDeliveriesByEndpoint(ctx, tenantID, endpointID, limit, offset)
}

// GetEndpoint returns one webhook endpoint.
func (s *Service) GetEndpoint(ctx context.Context, tenantID, id string) (domain.WebhookEndpoint, error) {
	return s.store.GetEndpoint(ctx, tenantID, id)
}

// ReplayDeliveryResult is the answer to sending one delivery again.
type ReplayDeliveryResult struct {
	// EventID is the new event, a copy of the original.
	EventID string `json:"event_id"`
	// ReplayOf is the original event, also when a replay was replayed.
	ReplayOf string `json:"replay_of"`
	// DeliveryID is the new delivery.
	DeliveryID string `json:"delivery_id"`
	Status     string `json:"status"`
}

// ReplayDelivery sends one delivery's event again, to that delivery's endpoint
// only. Replay would send it also to endpoints that got it the first time. As
// there, a copy of the event is saved, and the old delivery stays as it was.
func (s *Service) ReplayDelivery(ctx context.Context, tenantID, endpointID, deliveryID string) (ReplayDeliveryResult, error) {
	d, err := s.store.GetDelivery(ctx, tenantID, deliveryID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return ReplayDeliveryResult{}, fmt.Errorf("%w: webhook delivery", errs.ErrNotFound)
		}
		return ReplayDeliveryResult{}, fmt.Errorf("get delivery: %w", err)
	}
	// The path names the endpoint too. A delivery of another endpoint is not
	// found.
	if d.WebhookEndpointID != endpointID {
		return ReplayDeliveryResult{}, fmt.Errorf("%w: webhook delivery", errs.ErrNotFound)
	}

	ep, err := s.store.GetEndpoint(ctx, tenantID, endpointID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return ReplayDeliveryResult{}, fmt.Errorf("%w: webhook endpoint", errs.ErrNotFound)
		}
		return ReplayDeliveryResult{}, fmt.Errorf("get endpoint: %w", err)
	}
	// Check before the copy is saved. Otherwise a refused replay would leave
	// an event without deliveries in the list.
	if !ep.Active {
		return ReplayDeliveryResult{}, errs.InvalidState("endpoint is paused — resume it before replaying deliveries")
	}
	// The mode needs no check. Row-level security hides the other mode's rows,
	// so one of the two reads above has answered 404 already.

	clone, err := s.store.CreateReplayEvent(ctx, tenantID, d.WebhookEventID)
	if err != nil {
		return ReplayDeliveryResult{}, fmt.Errorf("create replay event: %w", err)
	}
	rootID := d.WebhookEventID
	if clone.ReplayOfEventID != nil && *clone.ReplayOfEventID != "" {
		rootID = *clone.ReplayOfEventID
	}

	deliveries, err := s.store.CreateDeliveriesForEvent(postgres.WithLivemode(ctx, clone.Livemode), tenantID, clone.ID, []string{ep.ID}, birthLeaseWindow)
	if err != nil {
		return ReplayDeliveryResult{}, fmt.Errorf("create replay delivery: %w", err)
	}
	s.spawnAttempts(ctx, clone, []domain.WebhookEndpoint{ep}, deliveries)

	slog.InfoContext(ctx, "webhook delivery replayed",
		"delivery_id", d.ID,
		"new_delivery_id", deliveries[0].ID,
		"endpoint_id", ep.ID,
		"event_id", clone.ID,
		"replay_of", rootID,
	)
	return ReplayDeliveryResult{
		EventID:    clone.ID,
		ReplayOf:   rootID,
		DeliveryID: deliveries[0].ID,
		Status:     "queued",
	}, nil
}

// RetryPendingDeliveries sends the deliveries that are due for a retry.
func (s *Service) RetryPendingDeliveries(ctx context.Context) error {
	deliveries, err := s.store.ListPendingDeliveries(ctx, 10)
	if err != nil {
		return fmt.Errorf("list pending deliveries: %w", err)
	}
	if len(deliveries) == 0 {
		return nil
	}
	slog.InfoContext(ctx, "retrying webhook deliveries", "count", len(deliveries))

	// Send several at once. One after the other, a few endpoints that do not
	// answer would hold up every other tenant's retries.
	//
	// No more than retryConcurrency, because the worker shares the database
	// connections with the API. A delivery holds one only for its short
	// queries, not during the POST. The lease covers the time of the whole
	// batch (retryClaimLease).
	sem := make(chan struct{}, retryConcurrency)
	var wg sync.WaitGroup
	for _, d := range deliveries {
		wg.Add(1)
		sem <- struct{}{}
		go func(d domain.WebhookDelivery) {
			defer wg.Done()
			defer func() { <-sem }()
			// The batch holds deliveries of both modes, and the store needs
			// the right one. The time limit is what retryClaimLease is
			// computed from. Without it, a slow database could make an attempt
			// outlast the lease, and the delivery would be sent twice.
			rowCtx, rowCancel := context.WithTimeout(ctx, perRetryRowBudget)
			defer rowCancel()
			dCtx := postgres.WithLivemode(rowCtx, d.Livemode)
			s.guardAttempt(dCtx, d, func() { s.retryOne(dCtx, d) })
		}(d)
	}
	wg.Wait()
	return nil
}

// retryOne reads a claimed delivery's endpoint and event, and sends it. When a
// read fails, the delivery stays pending for a later batch and no attempt is
// counted. deliveryGiveUpAfter ends that.
//
// dCtx carries the delivery's mode and the time limit perRetryRowBudget.
func (s *Service) retryOne(dCtx context.Context, d domain.WebhookDelivery) {
	// Give up a delivery that is too old. Check before the reads below,
	// because a read that keeps failing is one way to get this old. created_at
	// comes from this process's clock too, not from the database's.
	if age := time.Since(d.CreatedAt); age > deliveryGiveUpAfter() {
		s.giveUpDelivery(dCtx, d, age)
		return
	}

	ep, err := s.store.GetEndpoint(dCtx, d.TenantID, d.WebhookEndpointID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// The endpoint was deleted, so the delivery can never succeed.
			// Mark it failed. Otherwise it would be claimed again after every
			// lease.
			now := time.Now().UTC()
			d.Status = domain.DeliveryFailed
			d.ErrorMessage = "endpoint deleted"
			d.CompletedAt = &now
			d.NextRetryAt = nil
			if err := s.markDelivery(dCtx, d, d.AttemptCount); err != nil {
				slog.WarnContext(dCtx, "webhook: endpoint-deleted mark not applied", "delivery_id", d.ID, "error", err)
			}
			slog.ErrorContext(dCtx, "endpoint not found for retry — delivery resolved failed", "delivery_id", d.ID, "endpoint_id", d.WebhookEndpointID)
			return
		}
		slog.ErrorContext(dCtx, "get endpoint for retry", "delivery_id", d.ID, "error", err)
		return
	}
	if !ep.Active {
		// The endpoint is paused, so the delivery fails.
		now := time.Now().UTC()
		d.Status = domain.DeliveryFailed
		d.ErrorMessage = "endpoint disabled"
		d.CompletedAt = &now
		d.NextRetryAt = nil
		if err := s.markDelivery(dCtx, d, d.AttemptCount); err != nil {
			slog.WarnContext(dCtx, "webhook: endpoint-disabled mark not applied", "delivery_id", d.ID, "error", err)
		}
		return
	}

	event, err := s.store.GetEvent(dCtx, d.TenantID, d.WebhookEventID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// The event is gone, so the delivery can never succeed.
			now := time.Now().UTC()
			d.Status = domain.DeliveryFailed
			d.ErrorMessage = "event not found"
			d.CompletedAt = &now
			d.NextRetryAt = nil
			if err := s.markDelivery(dCtx, d, d.AttemptCount); err != nil {
				slog.WarnContext(dCtx, "webhook: event-missing mark not applied", "delivery_id", d.ID, "error", err)
			}
			slog.ErrorContext(dCtx, "event not found for retry", "delivery_id", d.ID, "event_id", d.WebhookEventID)
			return
		}
		slog.ErrorContext(dCtx, "get event for retry", "delivery_id", d.ID, "event_id", d.WebhookEventID, "error", err)
		return
	}

	s.attemptDelivery(dCtx, d, ep, event)
}

// maxStoredResponseBytes is how much of an endpoint's answer is stored: the
// first 1 KB.
const maxStoredResponseBytes = 1024

// attemptDelivery sends one delivery and records the result.
func (s *Service) attemptDelivery(ctx context.Context, d domain.WebhookDelivery, ep domain.WebhookEndpoint, event domain.WebhookEvent) {
	// A replay goes out with the original's ID and time. A receiver that skips
	// events it has seen then skips it too (docs/webhooks.md).
	id, createdAt := event.ID, event.CreatedAt
	if event.ReplayOfEventID != nil {
		id, createdAt = *event.ReplayOfEventID, event.ReplayOfCreatedAt
	}
	body := map[string]any{
		"id":         id,
		"event_type": event.EventType,
		"created_at": createdAt.UTC().Format(time.RFC3339),
		"data":       event.Payload,
	}
	bodyBytes, _ := json.Marshal(body)

	now := time.Now().UTC()
	timestamp := fmt.Sprintf("%d", now.Unix())
	sigHeader := buildSignatureHeader(timestamp, bodyBytes, ep, now)

	req, err := http.NewRequestWithContext(ctx, "POST", ep.URL, bytes.NewReader(bodyBytes))
	if err != nil {
		s.scheduleRetryOrFail(ctx, d, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Hardcount-Signature", sigHeader)
	req.Header.Set("Hardcount-Event-Type", event.EventType)

	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			// The worker was stopped during the POST: a shutdown, or another
			// process became leader. The endpoint did not fail, so no attempt
			// is counted, and the event is sent again after the lease. Running
			// out of the time limit is a deadline, not a cancel, and is
			// counted below.
			slog.WarnContext(ctx, "webhook delivery attempt cut short by the end of its tick; not counted",
				"delivery_id", d.ID, "endpoint_id", ep.ID, "error", err)
			return
		}
		errMsg := err.Error()
		if errors.Is(err, errDialHookPanicked) {
			// A dial hook panicked and logged it (recoverDialHook). Store only
			// the fixed text, because err also holds the URL and the address.
			errMsg = deliveryPanicMessage
		}
		s.scheduleRetryOrFail(ctx, d, errMsg)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// Read a few bytes more than are stored, so that a character at the limit
	// arrives whole. errs.Clip then drops it. A character cut in half would be
	// stored as U+FFFD, which the endpoint never sent.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxStoredResponseBytes+utf8.UTFMax))

	d.HTTPStatusCode = resp.StatusCode
	d.ResponseBody = errs.Clip(string(respBody), maxStoredResponseBytes)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		now := time.Now().UTC()
		d.AttemptCount++
		d.Status = domain.DeliverySucceeded
		d.CompletedAt = &now
		d.NextRetryAt = nil
		// The count before the ++ above is the one this attempt read.
		if err := s.markDelivery(ctx, d, d.AttemptCount-1); err != nil {
			// For ErrStaleDeliveryMark, another worker has finished this
			// delivery. After any other error, the delivery stays pending, and
			// the endpoint gets the event a second time.
			slog.WarnContext(ctx, "webhook: success mark not applied", "delivery_id", d.ID, "error", err)
			return
		}
		recordWebhookDelivery("succeeded")
		slog.InfoContext(ctx, "webhook delivered",
			"delivery_id", d.ID,
			"endpoint_id", ep.ID,
			"event_type", event.EventType,
			"attempt", d.AttemptCount,
			"http_status", resp.StatusCode,
		)
	} else {
		s.scheduleRetryOrFail(ctx, d, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
}

// StartRetryWorker sends due retries at every interval until ctx ends, only on
// the leader (ADR-114). Two processes that run at once claim different
// deliveries (ListPendingDeliveries).
func (s *Service) StartRetryWorker(ctx context.Context, interval time.Duration, gate leader.Gate) {
	slog.InfoContext(ctx, "webhook retry worker started", "interval", interval.String())
	scheduler.Run(ctx, leader.RoleWebhookDelivery, interval, gate, func(ctx context.Context) {
		if err := s.RetryPendingDeliveries(ctx); err != nil {
			slog.ErrorContext(ctx, "webhook retry worker error", "error", err)
		}
	})
}
