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

// maxRetries is how many times a failed delivery is retried after its
// initial attempt — one per slot in retryBackoffs. Total attempts =
// 1 initial + maxRetries (so 6 with the current ladder).
//
// Was named maxAttempts and compared with `>=`, which capped the delivery
// at maxAttempts TOTAL attempts and so left the final backoff slot
// (retryBackoffs[maxRetries-1] = 24h) permanently unreachable: a delivery
// gave up after attempt 5 / ~2.5h instead of running the full ~26.5h
// ladder the 24h tail implies.
const maxRetries = 5

// Two DIFFERENT leases protect two different intervals (P5 panel — one
// shared constant cannot serve both):
//
//   - birthLeaseWindow leases a freshly-created delivery row to its
//     in-process first-attempt goroutine: one HTTP attempt (10s client
//     timeout) + endpoint/event reads + the mark, with generous
//     headroom. The retry worker is the crash backstop — it picks the
//     row up at lease expiry, so crash-recovery latency for a money
//     webhook is bounded by this window plus one worker tick.
//   - retryClaimLease covers a whole CLAIMED RETRY BATCH: per-row cost
//     is the 10s HTTP timeout plus three per-row DB round-trips
//     (~13s budgeted), times the batch, plus margin. Derived from the
//     batch size, never hand-tuned — an undersized lease re-claims rows
//     under a live worker and double-POSTs. A row's mark runs after its
//     budget, on a limit of its own (run.Record); retryConcurrency rows at a
//     time, the lease covers both.
//
// A marked outcome always overwrites next_retry_at, so neither lease
// ever delays a legitimately-scheduled retry; they only bound crash
// recovery and cross-worker exclusion.
const (
	birthLeaseWindow = 120 * time.Second

	// perRetryRowBudget bounds one delivery attempt, a first one or a retry:
	// the 10s POST and the reads around it.
	perRetryRowBudget = 13 * time.Second

	// retryConcurrency bounds how many claimed deliveries are attempted at
	// once. Four keeps a background worker to a small share of the shared DB
	// pool (each row holds a connection only for two short queries, never
	// across its HTTP call) while cutting the worst-case tick from
	// 10x13s=130s to 3x13s=39s.
	retryConcurrency = 4
	retryLeaseMargin = 60 * time.Second
)

func retryClaimLease(batch int) time.Duration {
	return time.Duration(batch)*perRetryRowBudget + retryLeaseMargin
}

// retryBackoffs is the delay before each retry: slot i is the wait after
// the (i+1)-th attempt fails. All maxRetries slots are reachable — the
// final 24h slot fires after the 5th attempt, before the 6th and last.
var retryBackoffs = [maxRetries]time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	24 * time.Hour,
}

// deliveryGiveUpMargin is how long after the end of the retry ladder a
// delivery may still be pending before the retry worker gives it up (see
// deliveryGiveUpAfter).
//
// The margin keeps the bound off a delivery that is still on its ladder.
// Such a delivery makes its last attempt one ladder after its first, plus
// what each attempt adds: up to 30 seconds of jitter, the wait for a tick
// and a claim slot, and any time the worker was not running. In normal
// running that is minutes. A day also covers a worker that was stopped or
// backlogged for a day. A wide margin costs little: a row that never records
// an outcome takes one claim slot each claim lease until the bound.
const deliveryGiveUpMargin = 24 * time.Hour

// deliveryGiveUpAfter returns the age at which the retry worker gives up a
// delivery that is still pending: the whole retry ladder plus
// deliveryGiveUpMargin. A delivery older than that is marked failed at its
// next claim, without a POST (see giveUpDelivery).
//
// Only a mark moves attempt_count. A delivery that never reaches a mark
// would be claimed again at the end of every lease, for good: its endpoint
// or event read keeps failing, or its mark does. The age bounds that with
// state the row already has, and attempt_count keeps its meaning on the API,
// the attempts made.
//
// The ladder's length is summed from retryBackoffs, so a change to the
// schedule moves the bound with it. The doctor check
// webhook_delivery_pending_past_give_up states the same age in SQL, and
// TestDoctorCheck_StatesTheDeliveryGiveUpAge fails when the two differ.
func deliveryGiveUpAfter() time.Duration {
	total := deliveryGiveUpMargin
	for _, wait := range retryBackoffs {
		total += wait
	}
	return total
}

// Error texts the worker stores on a delivery, which the API and the
// dashboard show as the delivery's error.
const (
	// deliveryPanicMessage is stored for an attempt that panicked. The panic
	// value and its stack go to the log, not to the row.
	deliveryPanicMessage = "internal error during the delivery attempt"
	// deliveryGaveUpMessage is stored when the worker gives a delivery up at
	// deliveryGiveUpAfter. "No final outcome" is true for both rows that
	// reach the bound: one that never recorded an attempt, and one that
	// recorded failures and was then delayed past its last retry.
	deliveryGaveUpMessage = "gave up: still pending past the whole retry schedule, with no final outcome recorded"
)

type Service struct {
	store       Store
	client      HTTPClient
	bus         *EventBus
	syncDeliver bool // When true, deliver synchronously (for tests)
	// allowLoopback is the development exception to the SSRF posture:
	// loopback endpoint URLs (localhost / 127.x / ::1) are accepted at
	// create AND dialable at delivery. It must be one flag read by BOTH
	// layers — this shipped as two independent decisions once (the
	// validator allowed localhost "for local development" while the
	// egress-hardened dialer refused all loopback unconditionally), and
	// the result was an endpoint the operator could create but Hardcount
	// could never deliver to: every delivery sat pending with the refusal
	// visible only in the delivery detail. In production the exception is
	// OFF at both layers, because a tenant-supplied loopback URL is SSRF
	// against the deployment itself (hardcount's own :8080 included).
	allowLoopback bool
}

// HTTPClient is the interface for making HTTP requests (mockable in tests).
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// NewService builds the outbound webhook service. appEnv is
// config.Config.Env; in production the loopback exception is off.
func NewService(store Store, client HTTPClient, appEnv string) *Service {
	allowLoopback := appEnv != "production"
	if client == nil {
		client = &http.Client{
			Timeout:   10 * time.Second,
			Transport: ssrfHardenedTransport(allowLoopback),
			// A redirect is a failed delivery, as at Stripe: the 3xx is
			// recorded and retried. Following it sends a 301 or 302 on as
			// a GET with no body, and that URL's 200 would mark the event
			// delivered.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &Service{store: store, client: client, bus: NewEventBus(), allowLoopback: allowLoopback}
}

// ssrfHardenedTransport returns an http.Transport whose dialer refuses
// private/link-local/loopback/metadata addresses. validateWebhookURL only
// resolves at CreateEndpoint time, so a host that resolved publicly then can
// point at an internal address by the time delivery POSTs to the stored URL
// (DNS rebinding). The check that decides is dialControl, which runs on the
// IP the socket is about to connect to.
//
// The transport keeps the default proxy setting. With HTTPS_PROXY set the
// socket goes to the proxy, so the address checked is the proxy's and the
// webhook target is resolved by the proxy, outside this guard.
//
// Both dial hooks defer recoverDialHook, because neither runs on the
// goroutine that sends the delivery.
func ssrfHardenedTransport(allowLoopback bool) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = func(ctx context.Context, network, addr string) (_ net.Conn, err error) {
		defer recoverDialHook(ctx, addr, &err)
		return ssrfSafeDialContext(ctx, network, addr, allowLoopback)
	}
	return t
}

// errDialHookPanicked is the error a dial hook returns in place of a panic
// (see recoverDialHook). It says no more than deliveryPanicMessage, because
// a delivery's error is shown to the tenant.
var errDialHookPanicked = errors.New(deliveryPanicMessage)

// recoverDialHook is deferred by the delivery client's two dial hooks, with
// err pointing at the hook's error result. It turns a panic in the hook into
// errDialHookPanicked. The POST then fails, and attemptDelivery counts it as
// one failed attempt.
//
// guardAttempt cannot recover these panics. net/http calls the transport's
// DialContext on a goroutine of its own. net.Dialer calls Control on a
// further one when the host has both IPv4 and IPv6 addresses. A panic on
// either would end the process.
//
// The hook logs the panic and also returns an error. The stack exists only
// here, and the dialer drops one address's error when another address
// connects. An error from a hook also refuses the connection, so a hook that
// panicked lets no address through.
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

// ssrfSafeDialContext is the dial function wired into the delivery client.
// It checks addr twice. assertDialAddrAllowed resolves the host name and
// refuses when any answer is blocked. That lookup is separate from the one
// the dialer makes, so on its own it does not bind the connection: the two
// lookups can return different addresses. dialControl is the check that
// binds, because it sees the address being connected.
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

// dialControl returns a net.Dialer.Control hook. The dialer calls it after
// name resolution and before connect, once per address it tries, with the
// literal IP:port of that attempt. Refusing here means no connection is made
// to a blocked address whatever the host name resolved to earlier. An address
// that does not parse is refused. allowLoopback is the same development
// exception assertDialAddrAllowed applies.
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

// lookupIP is the resolver behind the host-name checks: create-time URL
// validation and the dial pre-check. It is a variable so a test can make the
// pre-check see a different answer than the dial does.
var lookupIP = net.LookupIP

// assertDialAddrAllowed resolves host (an IP literal or hostname) and returns
// an error if any resolved address is a blocked private/internal IP. A
// hostname that resolves to multiple addresses is rejected if ANY of them is
// blocked — a partially-poisoned DNS answer must not slip an internal hop
// through. It uses the same resolver and isBlockedIP predicate as
// validateWebhookURL, the create and update check.
//
// allowLoopback carves out exactly ONE class in development: an address whose
// every resolution is loopback. Private/link-local/metadata ranges stay
// blocked even in dev — the exception exists so a local receiver on
// 127.0.0.1 is reachable, not so a dev deployment can probe its LAN.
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

// isBlockedIP reports whether a webhook must not reach addr: a loopback,
// private, link-local, multicast or unspecified address, one in
// blockedPrefixes, or the zero Addr. An IPv4-mapped IPv6 address
// (::ffff:a.b.c.d), and an address in nat64Prefix, is judged as the IPv4
// address it carries.
//
// It is the only address predicate: create-time validation, the dial
// pre-check and dialControl all call it, and nothing else reads
// blockedPrefixes or nat64Prefix, so create refuses exactly what delivery
// refuses.
func isBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	// A prefix matches no IPv4-mapped address, the form a 16-byte net.IP
	// from the resolver converts to, and no address with a zone.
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

// EventBus exposes the in-memory pub/sub backing the SSE stream. The
// handler subscribes per-request; the service publishes frames from
// dispatchFromOutbox and the deliver path. Returns the same instance for the
// lifetime of the service so multiple handlers / cmd-side workers
// share one fan-out.
func (s *Service) EventBus() *EventBus { return s.bus }

// publishFrameForEventID looks up the event row and emits a status-
// transition frame to the SSE bus. Used from the failure paths where
// the caller has only the delivery (not the full event) in hand.
// Best-effort: a missed publish doesn't block delivery semantics.
func (s *Service) publishFrameForEventID(ctx context.Context, tenantID, eventID, status string, lastAttemptAt *time.Time) {
	if s.bus == nil || eventID == "" {
		return
	}
	ev, err := s.store.GetEvent(ctx, tenantID, eventID)
	if err != nil {
		return
	}
	s.bus.Publish(tenantID, FrameFromEvent(ev, status, lastAttemptAt))
}

// NewTestService creates a service with synchronous delivery (no goroutines).
func NewTestService(store Store, client HTTPClient) *Service {
	svc := NewService(store, client, "local")
	svc.syncDeliver = true
	return svc
}

// nat64Prefix is the NAT64 well-known prefix (RFC 6052). Behind DNS64 an
// IPv4-only receiver resolves into it, and the gateway delivers to the IPv4
// address in its last four bytes.
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// blockedPrefixes are the reserved ranges isBlockedIP refuses beyond those
// netip.Addr's own predicates name. The IPv6 ones carry or reach an IPv4
// address in a layout the guard cannot judge, or are deprecated local
// ranges, so they are refused whole.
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

// isLoopbackHost reports whether host names the local machine: the literal
// "localhost" or a loopback IP (127.0.0.0/8, ::1). Exact semantics matter —
// the previous check was strings.HasPrefix(host, "localhost"), which waved
// "localhost.evil.com" through the HTTPS requirement as plaintext HTTP to an
// arbitrary public host.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateWebhookURL checks that a webhook URL uses HTTPS and does not
// resolve to a private/internal IP address (SSRF protection). allowLoopback
// (development only) admits plain-http loopback URLs; it is the SAME flag the
// delivery dialer honors, so what create accepts, delivery can reach — and in
// production a loopback URL is refused HERE, loudly, instead of minting an
// endpoint whose every delivery would die in the dialer.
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

	// Resolve the host and judge every address with the dialer's own
	// predicate, so create refuses exactly what delivery would refuse.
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

// validateEventNames rejects subscriptions to event types the engine never
// emits. Pre-2026-07-05 any string was accepted and matchesEvent silently
// skipped unknown names — a subscriber to a Stripe-trained name (e.g.
// "invoice.payment_failed"; real name payment.failed) got silence forever,
// and Hardcount's own recipes shipped two such phantoms. "*" subscribes to
// everything.
func validateEventNames(events []string) error {
	for _, e := range events {
		if e == "*" {
			continue
		}
		// Prefix wildcards ("invoice.*") are a matchesEvent feature — valid
		// iff at least one emitted event carries the prefix.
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

// UpdateEndpointInput is the PATCH shape: nil = leave unchanged.
type UpdateEndpointInput struct {
	URL         *string   `json:"url,omitempty"`
	Description *string   `json:"description,omitempty"`
	Events      *[]string `json:"events,omitempty"`
	Active      *bool     `json:"active,omitempty"`
}

// UpdateEndpoint mutates url/description/events/active without rotating
// the signing secret (Stripe's update shape).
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

	// Generate signing secret. A short read from the entropy pool would yield a
	// low-entropy or partially-zeroed HMAC key that still validates downstream —
	// treat any rand.Read error as fatal to endpoint creation rather than
	// minting a compromised secret.
	secretBytes := make([]byte, 24)
	if _, err := rand.Read(secretBytes); err != nil {
		return CreateEndpointResult{}, fmt.Errorf("generate webhook secret: %w", err)
	}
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

// SecretRotationGracePeriod is how long a rotated-out secret keeps
// signing alongside its replacement. Hardcount uses 72h; Stripe's hosted
// equivalent caps at 24h
// (https://docs.stripe.com/webhooks/signature). The intentional
// deviation: self-hosted Hardcount deployments often have slower deploy
// cadences (manual rolls, no central CI fleet), so 24h would force a
// rushed cutover for tenants whose ops team checks the webhook
// receivers once a week. 72h covers a typical "find the change request
// → ship → verify" loop without the rushed-deploy footgun. Compromise
// case: a leaked secret stays usable for up to 72h after the operator
// rotates — bounded but not instant. Tighten to 24h if a tenant-
// configurable cap is justified by a real DP request.
const SecretRotationGracePeriod = 72 * time.Hour

// RotateSecret generates a new signing secret for an endpoint and returns it
// alongside the grace-period expiry. The previous secret stays valid for
// SecretRotationGracePeriod — dispatcher signs outbound events with BOTH
// secrets during the window (two v1= entries in Hardcount-Signature, Stripe
// multi-signature style) so receivers can stage a verifier update without
// breaking production traffic. After the window, only the new secret is
// used. The new secret is returned once to the caller (dashboard shows it,
// then it's no longer retrievable).
func (s *Service) RotateSecret(ctx context.Context, tenantID, endpointID string) (RotateSecretResult, error) {
	secretBytes := make([]byte, 24)
	if _, err := rand.Read(secretBytes); err != nil {
		return RotateSecretResult{}, fmt.Errorf("generate webhook secret: %w", err)
	}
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

// RotateSecretResult carries the new secret and the expiry of the
// grace-period sibling. Exposed on the handler response so the dashboard
// can show "old secret valid until <time>" copy.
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

// dispatchFromOutbox turns one webhook_outbox row into a webhook event with a
// delivery row for each matching endpoint, then starts the first attempts.
// Dispatcher.handle is its only production caller, so every event it makes
// comes from a committed outbox row. An empty outboxRowID marks no row.
//
// The event, its delivery rows and the outbox row's dispatched mark commit in
// one transaction (handler-owns-mark). With a separate mark, a crash between
// the two would re-run the row and send a second event with a new id, which a
// receiver cannot drop as a repeat.
//
// A call whose row is no longer pending writes nothing, publishes nothing and
// starts no attempt. It returns an error that wraps ErrOutboxRowNotPending.
// That happens when a second claim of the row wrote its event first, or gave
// the row up, while this call was still at work.
//
// The endpoints are read first, under the ctx's livemode, which RLS filters
// on. The ep.Livemode check below backs that up, so a test-mode event never
// reaches a live endpoint even on a path that skips RLS. Delivery rows are
// born leased (birthLeaseWindow): this process makes the first attempt, and
// after a crash the retry worker takes each row when its lease ends.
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

	// Publish a "pending" frame the moment the event commits — the
	// dashboard renders it immediately, then flips when the attempt
	// goroutine publishes the outcome frame.
	if s.bus != nil {
		s.bus.Publish(tenantID, FrameFromEvent(event, "pending", nil))
	}

	s.spawnAttempts(ctx, event, matched, deliveries)
	return nil
}

// spawnAttempts fires the first-attempt goroutines for freshly created
// (born-leased) delivery rows. A goroutine outlives the request or tick that
// made the event, in the event's mode, with a retry's limit; the sync path
// (tests) runs on the caller's ctx in that mode. Nothing waits for a
// goroutine: after a crash the retry worker takes the row when its birth
// lease ends.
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

// guardAttempt runs attempt, the work on one delivery, and turns a panic in
// it into one failed attempt. Both goroutines that send deliveries run under
// it: an event's first attempt, and each row of the retry worker. No caller
// can recover for them, so a panic there would end the process, and with it
// the API and every background job on this replica. The client's dial hooks
// run on goroutines that net/http and net start, outside this guard, and
// recover for themselves (see recoverDialHook).
//
// The panic is counted through scheduleRetryOrFail, like any failed attempt,
// so the delivery waits out the ladder and ends failed after the last one.
// Left uncounted, the row would be claimed at the end of its lease and panic
// again, every lease.
//
// ctx is the attempt's own context, in the row's mode: the mark needs the
// mode. d is the row as it was claimed. An attempt that marked the row and
// then panicked is not counted twice: the count check in the mark drops the
// second mark.
func (s *Service) guardAttempt(ctx context.Context, d domain.WebhookDelivery, attempt func()) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		// The stack is taken here, while the panicking frames are still on it.
		slog.ErrorContext(ctx, "webhook delivery attempt panicked; counting a failed attempt",
			"delivery_id", d.ID,
			"endpoint_id", d.WebhookEndpointID,
			"tenant_id", d.TenantID,
			"panic", r,
			"stack", string(debug.Stack()),
		)
		// Counting the attempt can panic too, when the panic came from the
		// mark itself. The row then keeps its count and its lease. If the
		// mark panics every time, the row stays pending, and the doctor
		// check webhook_delivery_pending_past_give_up reports it.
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
		s.scheduleRetryOrFail(ctx, d.TenantID, d, deliveryPanicMessage)
	}()
	attempt()
}

// markDelivery writes one delivery's outcome. Every delivery mark goes
// through it. expectedAttempts is the attempt_count the caller read (see
// Store.UpdateDelivery).
//
// The mark runs on a context detached from ctx (run.Record).
// A retry's ctx ends with its tick: at shutdown, when the leader lease is
// lost, or when the row's budget runs out. The work is done by then, and a
// 2xx left unrecorded is sent again at the end of the lease. The detached
// context keeps ctx's values, so the mark still runs in the row's mode.
// (See ADR-072, decision 3.)
func (s *Service) markDelivery(ctx context.Context, d domain.WebhookDelivery, expectedAttempts int) error {
	markCtx, cancel := run.Record(ctx)
	defer cancel()
	_, err := s.store.UpdateDelivery(markCtx, d.TenantID, d, expectedAttempts)
	return err
}

// scheduleRetryOrFail increments the attempt count and either schedules a retry
// with exponential backoff or marks the delivery as permanently failed.
func (s *Service) scheduleRetryOrFail(ctx context.Context, tenantID string, d domain.WebhookDelivery, errMsg string) {
	d.AttemptCount++
	d.ErrorMessage = errs.Clip(errMsg, 500)

	// Permanent fail once every retry slot is spent: after the
	// AttemptCount-th failure the next retry would read
	// retryBackoffs[AttemptCount-1], so when AttemptCount exceeds
	// maxRetries the ladder is exhausted (nothing left to wait on).
	// Using `>` here — not `>=` — is what makes the final 24h slot
	// reachable: AttemptCount==maxRetries still schedules the last retry.
	if d.AttemptCount > maxRetries {
		now := time.Now().UTC()
		d.Status = domain.DeliveryFailed
		d.CompletedAt = &now
		d.NextRetryAt = nil
		// Only count permanent failures — per-attempt retries are transient
		// and would drown the alert's success-rate denominator.
		recordWebhookDelivery("failed")
		// SSE: the dashboard row for this event flips to "failed".
		// Lookup-by-id rather than a struct passthrough so we re-read
		// the event_type/customer_id without bloating the delivery row.
		s.publishFrameForEventID(ctx, tenantID, d.WebhookEventID, "failed", &now)
		slog.Error("webhook delivery permanently failed",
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
		slog.Warn("webhook delivery scheduled for retry",
			"delivery_id", d.ID,
			"endpoint_id", d.WebhookEndpointID,
			"attempt", d.AttemptCount,
			"next_retry_at", nextRetry.Format(time.RFC3339),
			"error", errMsg,
		)
	}

	// expected = the count this attempt READ; the ++ above is ours to prove.
	if err := s.markDelivery(ctx, d, d.AttemptCount-1); err != nil {
		slog.Warn("webhook: retry/fail mark not applied", "delivery_id", d.ID, "error", err)
	}
}

// giveUpDelivery marks failed a delivery that is still pending past
// deliveryGiveUpAfter, without sending it. attempt_count is left as it is:
// it counts the attempts made, and giving up is not one. The stored error
// keeps the last attempt's error, when there was one.
//
// The metric, the dashboard frame and the log line follow the mark, so a
// mark that another worker beat counts nothing.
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
	s.publishFrameForEventID(ctx, d.TenantID, d.WebhookEventID, "failed", &now)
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
		// Prefix match: "invoice.*" matches "invoice.created"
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

// buildSignatureHeader produces the Hardcount-Signature header value.
//
// In steady state, it's a single-sig "t=<ts>,v1=<sig>". During a
// grace-period rotation (secondary secret populated and not yet
// expired), it emits two v1= entries — the same multi-signature format
// Stripe uses on Stripe-Signature. Receivers that follow the
// "verify ANY v1= matches" convention pass through the rotation without
// a production outage while their code deploys the new verifier.
//
// `now` is taken as a parameter (rather than called internally) so unit
// tests can exercise pre- and post-expiry branches deterministically.
func buildSignatureHeader(timestamp string, body []byte, ep domain.WebhookEndpoint, now time.Time) string {
	primary := computeSignature(body, timestamp, ep.Secret)
	if ep.SecondarySecret == "" || ep.SecondarySecretExpiresAt == nil || !now.Before(*ep.SecondarySecretExpiresAt) {
		return fmt.Sprintf("t=%s,v1=%s", timestamp, primary)
	}
	secondary := computeSignature(body, timestamp, ep.SecondarySecret)
	return fmt.Sprintf("t=%s,v1=%s,v1=%s", timestamp, primary, secondary)
}

// GetEndpointStats returns delivery success/failure stats per endpoint.
func (s *Service) GetEndpointStats(ctx context.Context, tenantID string) ([]EndpointStats, error) {
	return s.store.GetEndpointStats(ctx, tenantID)
}

// ListEvents returns one page of a tenant's webhook events, newest first,
// and how many there are.
func (s *Service) ListEvents(ctx context.Context, tenantID string, limit, offset int) ([]domain.WebhookEvent, int, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.store.ListEvents(ctx, tenantID, limit, offset)
}

// EventDeliveryStatuses rolls each event's deliveries up to one dashboard
// status — see the Store method for the precedence contract.
func (s *Service) EventDeliveryStatuses(ctx context.Context, tenantID string, eventIDs []string) (map[string]string, error) {
	return s.store.EventDeliveryStatuses(ctx, tenantID, eventIDs)
}

// GetEvent fetches a single event by id (tenant-scoped via RLS at the
// store layer). Surfaced for the SSE handler's deliveries-list path so
// it can resolve the replay root before walking the timeline.
func (s *Service) GetEvent(ctx context.Context, tenantID, id string) (domain.WebhookEvent, error) {
	return s.store.GetEvent(ctx, tenantID, id)
}

// ListDeliveries returns deliveries for a specific event.
func (s *Service) ListDeliveries(ctx context.Context, tenantID, eventID string) ([]domain.WebhookDelivery, error) {
	return s.store.ListDeliveries(ctx, tenantID, eventID)
}

// ReplayResult is the response shape for POST /v1/webhook_events/{id}/replay.
// Returned to the dashboard so the live tail can highlight the new row
// and the Toast confirms what the operator just queued.
type ReplayResult struct {
	// EventID is the freshly-minted webhook_events row that's been
	// queued for delivery. The dashboard's SSE tail will pick it up
	// within a tick.
	EventID string `json:"event_id"`
	// ReplayOf is the ID of the original event whose payload was
	// cloned. The dashboard groups the original + all replays under
	// this pivot so the Deliveries timeline shows the full audit
	// chain.
	ReplayOf string `json:"replay_of"`
	// Status is "queued" — the deliver fan-out runs asynchronously, so
	// at response time we can only confirm the clone landed and
	// matched at least one endpoint.
	Status string `json:"status"`
}

// Replay clones an existing webhook event into a fresh row (with
// replay_of_event_id pointing at the original) and dispatches it to
// every matching active endpoint. The clone's delivery rows are what get
// attempted, so the original's deliveries are never mutated — every
// replay produces a brand-new row in the timeline. A second replay of
// the same original event is therefore not idempotent in the DB-row
// sense (it creates another clone), but is idempotent in the audit-trail
// sense: the original delivery history is preserved and the operator
// sees N distinct replay attempts on the timeline. A receiver gets the
// root event again: every send carries its id and created_at
// (attemptDelivery).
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

	// Pivot ID: the audit chain points at the *root* original. If the
	// operator clicked Replay on a clone, the store's CreateReplayEvent
	// already collapsed that to root — surface that root in the
	// response so the dashboard groups consistently.
	rootID := eventID
	if clone.ReplayOfEventID != nil && *clone.ReplayOfEventID != "" {
		rootID = *clone.ReplayOfEventID
	}

	// Publish the immediate "pending" frame for the clone so the
	// dashboard shows the new row before the deliver fan-out lands.
	if s.bus != nil {
		s.bus.Publish(tenantID, FrameFromEvent(clone, "pending", nil))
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
	// Replay rows are born leased in one batch tx like Dispatch's (the
	// clone event itself committed in CreateReplayEvent — an operator
	// replay interrupted between the two just gets clicked again).
	deliveries, err := s.store.CreateDeliveriesForEvent(postgres.WithLivemode(ctx, clone.Livemode), tenantID, clone.ID, epIDs, birthLeaseWindow)
	if err != nil {
		return ReplayResult{}, fmt.Errorf("create replay deliveries: %w", err)
	}
	s.spawnAttempts(ctx, clone, matched, deliveries)

	slog.Info("webhook event replayed",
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

// ListEndpointDeliveries returns one endpoint plus its delivery history
// (newest first). The endpoint lookup runs first so a bad id 404s rather
// than returning an empty list that reads as "healthy receiver, no
// traffic".
func (s *Service) ListEndpointDeliveries(ctx context.Context, tenantID, endpointID string, limit, offset int) ([]domain.WebhookDelivery, int, error) {
	// The endpoint is read first so an unknown id is a 404, not an empty
	// history that looks healthy.
	if _, err := s.store.GetEndpoint(ctx, tenantID, endpointID); err != nil {
		return nil, 0, err
	}
	return s.store.ListDeliveriesByEndpoint(ctx, tenantID, endpointID, limit, offset)
}

// GetEndpoint returns one webhook endpoint.
func (s *Service) GetEndpoint(ctx context.Context, tenantID, id string) (domain.WebhookEndpoint, error) {
	return s.store.GetEndpoint(ctx, tenantID, id)
}

// ReplayDeliveryResult is the response for a single-receiver replay.
type ReplayDeliveryResult struct {
	// EventID is the freshly-minted replay clone (replay_of set), same
	// shape as an event-wide replay — the delivery timeline folds it
	// into the original's chain.
	EventID string `json:"event_id"`
	// ReplayOf is the root original event of the audit chain.
	ReplayOf string `json:"replay_of"`
	// DeliveryID is the new delivery row created for the target
	// endpoint — the drill-down highlights it on refetch.
	DeliveryID string `json:"delivery_id"`
	Status     string `json:"status"`
}

// ReplayDelivery re-sends one delivery's event to THAT delivery's
// endpoint only — the industry replay unit (Stripe "Resend"/"Retry now",
// GitHub "Redeliver", Svix per-attempt resend). Event-wide Replay fans
// the clone out to every matching endpoint, which re-delivers to
// receivers that already succeeded; this path exists so fixing ONE
// broken receiver doesn't spray duplicates at the healthy ones.
//
// Same audit chain as Replay: a clone event (replay_of = root original)
// plus a born-leased delivery row — the original delivery is history and
// is never mutated.
func (s *Service) ReplayDelivery(ctx context.Context, tenantID, endpointID, deliveryID string) (ReplayDeliveryResult, error) {
	d, err := s.store.GetDelivery(ctx, tenantID, deliveryID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return ReplayDeliveryResult{}, fmt.Errorf("%w: webhook delivery", errs.ErrNotFound)
		}
		return ReplayDeliveryResult{}, fmt.Errorf("get delivery: %w", err)
	}
	// The route carries both ids; a delivery reached under another
	// endpoint's path is treated as absent, not as a hint.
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
	// Guards run BEFORE the clone is minted: a rejected replay must leave
	// no event row behind (an orphan clone with zero deliveries would
	// surface as a phantom "no_endpoints" row in the live tail).
	if !ep.Active {
		return ReplayDeliveryResult{}, errs.InvalidState("endpoint is paused — resume it before replaying deliveries")
	}
	// No livemode guard here, deliberately: the tenant_isolation policy
	// scopes BOTH reads above by (tenant, livemode), so a cross-mode
	// delivery/endpoint pair is invisible together — one of the two
	// lookups already 404'd. The 404 IS the cross-partition failure.

	clone, err := s.store.CreateReplayEvent(ctx, tenantID, d.WebhookEventID)
	if err != nil {
		return ReplayDeliveryResult{}, fmt.Errorf("create replay event: %w", err)
	}
	rootID := d.WebhookEventID
	if clone.ReplayOfEventID != nil && *clone.ReplayOfEventID != "" {
		rootID = *clone.ReplayOfEventID
	}

	if s.bus != nil {
		s.bus.Publish(tenantID, FrameFromEvent(clone, "pending", nil))
	}

	deliveries, err := s.store.CreateDeliveriesForEvent(postgres.WithLivemode(ctx, clone.Livemode), tenantID, clone.ID, []string{ep.ID}, birthLeaseWindow)
	if err != nil {
		return ReplayDeliveryResult{}, fmt.Errorf("create replay delivery: %w", err)
	}
	s.spawnAttempts(ctx, clone, []domain.WebhookEndpoint{ep}, deliveries)

	slog.Info("webhook delivery replayed",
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

// RetryPendingDeliveries picks up deliveries due for retry and re-attempts them.
func (s *Service) RetryPendingDeliveries(ctx context.Context) error {
	deliveries, err := s.store.ListPendingDeliveries(ctx, 10)
	if err != nil {
		return fmt.Errorf("list pending deliveries: %w", err)
	}
	if len(deliveries) == 0 {
		return nil
	}
	slog.Info("retrying webhook deliveries", "count", len(deliveries))

	// Rows are attempted CONCURRENTLY, bounded by retryConcurrency. They are
	// independent (different endpoints, each already claimed by the lease) and
	// each spends nearly all of its budget inside one HTTP call. Sequentially
	// a batch cost the SUM of its slowest members: one tenant whose endpoint
	// is dead fills the batch and pushes the tick toward 10 x
	// perRetryRowBudget (~130s), with every other tenant's retries waiting
	// behind it — cross-tenant head-of-line blocking.
	//
	// Bounded, not unbounded: this is a background worker on the SHARED DB
	// pool (DB_MAX_OPEN_CONNS, default 20). A row holds a connection only for
	// its two short queries (endpoint + event read, outcome write), never
	// across the HTTP call, so retryConcurrency in flight costs a handful of
	// transient connections — while the wall-clock ceiling drops to
	// ceil(batch/retryConcurrency) rounds of a row and its mark, which the
	// claim lease (retryClaimLease) covers.
	sem := make(chan struct{}, retryConcurrency)
	var wg sync.WaitGroup
	for _, d := range deliveries {
		wg.Add(1)
		sem <- struct{}{}
		go func(d domain.WebhookDelivery) {
			defer wg.Done()
			defer func() { <-sem }()
			// ListPendingDeliveries runs in TxBypass (cross-tenant), so we tag
			// the per-delivery ctx with the row's livemode. Every downstream
			// store call opens its own TxTenant and needs this to route the
			// delivery back to the same mode partition. The per-row budget is
			// ENFORCED, not estimated (verifier catch): the retryClaimLease
			// arithmetic assumes ≤perRetryRowBudget per row, and the DB reads
			// in retryOne were otherwise unbounded — a degraded DB would break
			// the lease math and double-POST under a live worker.
			rowCtx, rowCancel := context.WithTimeout(ctx, perRetryRowBudget)
			defer rowCancel()
			dCtx := postgres.WithLivemode(rowCtx, d.Livemode)
			s.guardAttempt(dCtx, d, func() { s.retryOne(dCtx, d) })
		}(d)
	}
	wg.Wait()
	return nil
}

// retryOne runs one claimed delivery: resolve its endpoint and event, then
// attempt it. Every early return either resolves the row or deliberately
// leaves it for a later tick (see each branch). A row left for a later tick
// counts no attempt, and deliveryGiveUpAfter is what ends its claims.
//
// dCtx is the row's own context: the row's mode, under perRetryRowBudget.
// The budget keeps one endpoint from holding a concurrency slot longer than
// the lease arithmetic assumes.
func (s *Service) retryOne(dCtx context.Context, d domain.WebhookDelivery) {
	// Give up a delivery that is still pending past the whole ladder and its
	// margin. The check comes before the reads below, because a read that
	// keeps failing is one way a row gets this old. Both sides of the compare
	// are this process's clock: created_at is written from it.
	if age := time.Since(d.CreatedAt); age > deliveryGiveUpAfter() {
		s.giveUpDelivery(dCtx, d, age)
		return
	}

	ep, err := s.store.GetEndpoint(dCtx, d.TenantID, d.WebhookEndpointID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// Endpoint soft-deleted (GetEndpoint filters deleted_at):
			// the delivery can never succeed, and the !Active resolver
			// below is unreachable for it — without a terminal mark
			// here the row is re-claimed at every lease expiry forever,
			// occupying claim slots and spamming this log. Mirror of
			// the event-missing resolver just below (the skip branch
			// must also end the row's wait).
			now := time.Now().UTC()
			d.Status = domain.DeliveryFailed
			d.ErrorMessage = "endpoint deleted"
			d.CompletedAt = &now
			d.NextRetryAt = nil
			if err := s.markDelivery(dCtx, d, d.AttemptCount); err != nil {
				slog.Warn("webhook: endpoint-deleted mark not applied", "delivery_id", d.ID, "error", err)
			}
			slog.Error("endpoint not found for retry — delivery resolved failed", "delivery_id", d.ID, "endpoint_id", d.WebhookEndpointID)
			return
		}
		slog.Error("get endpoint for retry", "delivery_id", d.ID, "error", err)
		return
	}
	if !ep.Active {
		// Endpoint was disabled; mark delivery as failed.
		now := time.Now().UTC()
		d.Status = domain.DeliveryFailed
		d.ErrorMessage = "endpoint disabled"
		d.CompletedAt = &now
		d.NextRetryAt = nil
		if err := s.markDelivery(dCtx, d, d.AttemptCount); err != nil {
			slog.Warn("webhook: endpoint-disabled mark not applied", "delivery_id", d.ID, "error", err)
		}
		return
	}

	// Point-lookup the event directly. The previous ListEvents+scan
	// clamped to the newest ~100 rows, so older pending deliveries
	// (whose event had aged out of that window) were stranded forever.
	event, err := s.store.GetEvent(dCtx, d.TenantID, d.WebhookEventID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// Event genuinely deleted — the delivery can never succeed.
			// Mark it failed so it stops cycling through the retry pool.
			now := time.Now().UTC()
			d.Status = domain.DeliveryFailed
			d.ErrorMessage = "event not found"
			d.CompletedAt = &now
			d.NextRetryAt = nil
			if err := s.markDelivery(dCtx, d, d.AttemptCount); err != nil {
				slog.Warn("webhook: event-missing mark not applied", "delivery_id", d.ID, "error", err)
			}
			slog.Error("event not found for retry", "delivery_id", d.ID, "event_id", d.WebhookEventID)
			return
		}
		slog.Error("get event for retry", "delivery_id", d.ID, "event_id", d.WebhookEventID, "error", err)
		return
	}

	s.attemptDelivery(dCtx, d, ep, event)
}

// maxStoredResponseBytes is how much of a receiver's answer a delivery keeps
// in response_body: the first 1 KB, as text.
const maxStoredResponseBytes = 1024

// attemptDelivery POSTs one existing delivery row (first attempt from
// the Dispatch fan-out, or a claimed retry) and CAS-marks the outcome.
// Publishes the outcome frame to the SSE bus so the dashboard's live
// tail flips pending→succeeded/failed on BOTH paths (the retry path
// previously never updated the tail).
func (s *Service) attemptDelivery(ctx context.Context, d domain.WebhookDelivery, ep domain.WebhookEndpoint, event domain.WebhookEvent) {
	// A replay is the same event sent again, as at Stripe and Svix: it
	// goes out under the root event's id and created_at, so a receiver
	// that skips seen ids (docs/webhooks.md) skips it. The replay row's
	// own id is the dashboard's record of the resend.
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
		s.scheduleRetryOrFail(ctx, d.TenantID, d, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Hardcount-Signature", sigHeader)
	req.Header.Set("Hardcount-Event-Type", event.EventType)

	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			// The retry tick ended under the POST: a shutdown, or a lost
			// leader lease. That is not the receiver's failure, so no
			// attempt is counted. The row keeps its claim lease, and a retry
			// pass after the lease sends the event again. A row budget that
			// ran out is a deadline, not a cancel, and is counted below.
			slog.WarnContext(ctx, "webhook delivery attempt cut short by the end of its tick; not counted",
				"delivery_id", d.ID, "endpoint_id", ep.ID, "error", err)
			return
		}
		errMsg := err.Error()
		if errors.Is(err, errDialHookPanicked) {
			// A dial hook panicked and logged it (see recoverDialHook). Store
			// the text of a panicked attempt alone, as guardAttempt does:
			// err wraps it in the URL and the address.
			errMsg = deliveryPanicMessage
		}
		s.scheduleRetryOrFail(ctx, d.TenantID, d, errMsg)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// Read utf8.UTFMax bytes past the stored length, so that a character
	// across the 1 KB limit arrives whole and errs.Clip leaves it out. A
	// read that stops at exactly 1 KB can split that character. Clip turns
	// the part it read into a U+FFFD and keeps it when it fits, so the
	// stored answer would show a character the receiver never sent.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxStoredResponseBytes+utf8.UTFMax))

	d.HTTPStatusCode = resp.StatusCode
	d.ResponseBody = errs.Clip(string(respBody), maxStoredResponseBytes)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		now := time.Now().UTC()
		d.AttemptCount++
		d.Status = domain.DeliverySucceeded
		d.CompletedAt = &now
		d.NextRetryAt = nil
		// expected = the count this attempt READ; the ++ above is ours to prove.
		if err := s.markDelivery(ctx, d, d.AttemptCount-1); err != nil {
			// A stale mark (lease expired, a sibling already resolved the
			// row) is dropped by the CAS — logged, never applied. Any
			// other error is a real mark loss: the POST landed but the
			// row stays pending, so the receiver will see one duplicate
			// after the lease. Surfaced, not swallowed (P5).
			slog.Warn("webhook: success mark not applied", "delivery_id", d.ID, "error", err)
			return
		}
		recordWebhookDelivery("succeeded")
		if s.bus != nil {
			s.bus.Publish(d.TenantID, FrameFromEvent(event, string(domain.DeliverySucceeded), &now))
		}
		slog.Info("webhook delivered",
			"delivery_id", d.ID,
			"endpoint_id", ep.ID,
			"event_type", event.EventType,
			"attempt", d.AttemptCount,
			"http_status", resp.StatusCode,
		)
	} else {
		s.scheduleRetryOrFail(ctx, d.TenantID, d, fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
}

// StartRetryWorker runs the webhook_delivery role: a leader-gated loop
// (ADR-114) that retries pending deliveries on the given interval. Blocks
// until ctx is cancelled. The claim lease alone is a correct multi-replica
// guard; the gate makes its sizing non-critical and the fence in
// ListPendingDeliveries makes a superseded leader's claim return nothing.
func (s *Service) StartRetryWorker(ctx context.Context, interval time.Duration, gate leader.Gate) {
	slog.Info("webhook retry worker started", "interval", interval.String())
	scheduler.Run(ctx, leader.RoleWebhookDelivery, interval, gate, func(ctx context.Context) {
		if err := s.RetryPendingDeliveries(ctx); err != nil {
			slog.Error("webhook retry worker error", "error", err)
		}
	}, nil)
}
