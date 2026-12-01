// Package config reads Hardcount's settings from the environment and checks
// them at start-up.
package config

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Config is the server's settings, as Load reads them from the environment.
type Config struct {
	Port    string
	Env     string // local, staging, production
	DB      DBConfig
	Migrate bool

	// RedisURL is REDIS_URL, and it is required in production. In
	// production, the general and hosted-invoice rate limiters fail closed
	// without Redis, and every request they cover gets a 429. A replica with
	// no Redis would start normally and serve its share (1/N) of traffic that
	// way. So production refuses to start without a reachable Redis
	// (validateFatal and cmd/hardcount/main.go). Elsewhere Redis is optional:
	// the limiters fail open, except the one on /v1/auth, which counts in the
	// process.
	RedisURL string
	// Server is what the API server reads (ServerFromEnv), checked here.
	Server Server

	// ShutdownDrainDelay is how long a replica keeps its listener open after
	// SIGTERM sets /health/ready to 503 'draining'. A load balancer that
	// follows health checks then stops routing to the replica before the
	// requests in flight are drained. Env SHUTDOWN_DRAIN_DELAY (a Go
	// duration). The default is 5s outside local and 0 in local. The delay
	// comes before the published 60s shutdown budget in two stages
	// (cmd/hardcount/main.go), so the worst case is this delay plus 60s.
	ShutdownDrainDelay time.Duration

	// InvoiceGracePeriod is how long after a billing period ends (or after a
	// mid-period scheduled cancel) the billing runs wait before they build
	// its invoice. Usage that arrives late but is stamped inside the period
	// is then billed (ADR-120). It delays every subscription's period-end
	// invoice, flat-fee ones included. Env INVOICE_GRACE_PERIOD (a Go
	// duration): the default is 1h and the range is 0 to 72h. 0 closes a
	// period as soon as it is due.
	InvoiceGracePeriod time.Duration

	// RateLimits are the HARDCOUNT_RATE_LIMIT_* request limits (internal/api).
	RateLimits RateLimits

	// BootstrapToken is HARDCOUNT_BOOTSTRAP_TOKEN, the token the HTTP
	// bootstrap route requires. validateFatal checks its length.
	BootstrapToken string
}

// RateLimits are the request limits the API enforces: per API key, per
// tenant for dashboard sessions, or per client address before sign-in. Each
// must be a whole number of 1 or more, and anything else stops start-up. A
// bad value does not fall back to the default, so the install never runs on
// a limit nobody chose.
type RateLimits struct {
	// GeneralPerMinute is HARDCOUNT_RATE_LIMIT_GENERAL_PER_MIN, default 1000:
	// the API and dashboard bucket, per API key, or per account and mode for
	// dashboard sessions. One dashboard page sends about 10 requests, so a
	// limit of 100 a minute would stop one operator after about 10 pages
	// (ADR-095, amendment of 2026-10-31).
	GeneralPerMinute int
	// AuthPerMinute is HARDCOUNT_RATE_LIMIT_AUTH_PER_MIN, default 100: the
	// per-address limit on /v1/auth (sign-in, password reset, invites) and
	// /v1/bootstrap, before anyone has signed in. Kept apart from the general
	// limit so raising that one never loosens sign-in.
	AuthPerMinute int
	// IngestPerSecond is HARDCOUNT_RATE_LIMIT_INGEST_PER_SEC, default 1000:
	// usage events and LiteLLM callbacks.
	IngestPerSecond int
	// GatePerSecond is HARDCOUNT_RATE_LIMIT_GATE_PER_SEC, default 200: GET
	// /v1/gate, which a gateway asks for each active customer every few
	// seconds.
	GatePerSecond int
}

// DefaultRateLimits are the limits when no HARDCOUNT_RATE_LIMIT_* is set.
func DefaultRateLimits() RateLimits {
	return RateLimits{GeneralPerMinute: 1000, AuthPerMinute: 100, IngestPerSecond: 1000, GatePerSecond: 200}
}

// DBConfig is the database connection and pool settings.
type DBConfig struct {
	URL string
	// AppURL is APP_DATABASE_URL: the least-privilege hardcount_app role
	// that the request path runs under, with RLS enforced. When set, it is
	// used exactly as given (ADR-073). When it is empty, local dev derives
	// hardcount_app:hardcount_app from URL, and in staging or production the
	// server refuses to start (see openAppPool in cmd/hardcount).
	AppURL          string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	PingTimeout     time.Duration
	QueryTimeout    time.Duration
}

// AppEnv is APP_ENV, trimmed and lower-cased, and "local" when unset. Load
// and the `hardcount migrate rollback` check read it through this one function,
// so both see the same environment. Nothing else reads APP_ENV: the server
// hands Config.Env to the code that depends on it.
func AppEnv() string {
	return strings.ToLower(strings.TrimSpace(envOr("APP_ENV", "local")))
}

// Load reads the settings from the environment. It logs each Validate
// warning, and returns an error for a value that must stop start-up.
func Load() (Config, error) {
	env := AppEnv()

	dbURL, err := loadDatabaseURL()
	if err != nil {
		return Config{}, err
	}

	db, err := loadDBConfig(dbURL)
	if err != nil {
		return Config{}, err
	}
	db.AppURL = strings.TrimSpace(os.Getenv("APP_DATABASE_URL"))
	if err := CheckDatabaseURL("APP_DATABASE_URL", db.AppURL); err != nil {
		return Config{}, err
	}

	migrateOnBoot, err := boolEnv("RUN_MIGRATIONS_ON_BOOT", false)
	if err != nil {
		return Config{}, err
	}
	rateLimits, err := loadRateLimits()
	if err != nil {
		return Config{}, err
	}

	cfg := Config{
		Port:           envOr("PORT", "8080"),
		Env:            env,
		Migrate:        migrateOnBoot,
		DB:             db,
		RedisURL:       strings.TrimSpace(os.Getenv("REDIS_URL")),
		Server:         ServerFromEnv(),
		RateLimits:     rateLimits,
		BootstrapToken: strings.TrimSpace(os.Getenv("HARDCOUNT_BOOTSTRAP_TOKEN")),
	}
	drain, err := loadShutdownDrainDelay(env)
	if err != nil {
		return Config{}, err
	}
	cfg.ShutdownDrainDelay = drain
	grace, err := loadInvoiceGracePeriod()
	if err != nil {
		return Config{}, err
	}
	cfg.InvoiceGracePeriod = grace

	if warnings := cfg.Validate(); len(warnings) > 0 {
		for _, w := range warnings {
			slog.Warn("config validation", "warning", w)
		}
	}

	if err := cfg.validateFatal(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// validateFatal returns an error for a misconfiguration that must not be
// tolerated at start-up. These are a strict subset of Validate's warnings:
// the cases where going on would risk silent data loss, a compliance
// violation or secret exposure.
func (c Config) validateFatal() error {
	encKey := c.Server.EncryptionKey

	// The production checks below, and everything the server hands Config.Env
	// to, test for exactly "production". A near-miss such as "prod" or
	// "production-eu" would pass them all and run with those checks off, so
	// it is refused. Any other unrecognised name keeps its Validate warning.
	if c.Env != "production" && strings.HasPrefix(c.Env, "prod") {
		return fmt.Errorf("APP_ENV=%q is not a recognized environment — did you mean \"production\"? Refusing to start because the production safety checks apply only when APP_ENV is exactly \"production\" (expected: local, staging, production)", c.Env)
	}

	if c.Env == "production" && encKey == "" {
		return fmt.Errorf("HARDCOUNT_ENCRYPTION_KEY is required in production — refusing to start with plaintext PII storage")
	}
	if c.Env == "production" && c.RedisURL == "" {
		return fmt.Errorf("REDIS_URL is required in production — the general and hosted-invoice rate limiters fail CLOSED without Redis, so every dashboard, export, bootstrap and hosted-invoice request would answer 429 while /health/ready reports ok; point REDIS_URL at a managed Redis (docs/settings.md)")
	}
	if c.Env == "production" && c.Server.TrustProxy == "" {
		return fmt.Errorf("TRUST_PROXY is required in production — behind a load balancer or ingress every request's client address is the balancer's, so the per-IP limits on the public pay pages (60/min) and on /v1/auth (100/min) become ONE bucket shared by every customer and operator of the install; set TRUST_PROXY to the balancer/ingress CIDR(s), or TRUST_PROXY=none if replicas accept client connections directly (docs/ops/high-availability.md)")
	}

	// A set TRUST_PROXY, CORS_ALLOWED_ORIGINS, HARDCOUNT_ENCRYPTION_KEY or
	// public address must mean what it says, in every environment.
	if err := c.Server.Check(); err != nil {
		return err
	}

	// Refuse an unknown SMTP_TLS, in every environment and with or without
	// SMTP_HOST. If an unknown value fell back to starttls behind a warning,
	// a value meant as implicit or none, such as tls, would fail every send,
	// and only that warning would say why.
	if _, err := ParseSMTPTLS(os.Getenv("SMTP_TLS")); err != nil {
		return fmt.Errorf("%w (docs/ops/email-setup.md)", err)
	}

	// LOG_LEVEL is read by the server before Load, to build its logger
	// (cmd/hardcount newLogger), and refused there too. Checked here so every
	// command that loads the config treats it alike.
	if _, err := ParseLogLevel(os.Getenv("LOG_LEVEL")); err != nil {
		return err
	}

	// The bootstrap token mints the owner login and the first live key. A
	// guessable one lets anyone take over the deployment before it is
	// bootstrapped. This check fails closed, as the encryption-key check
	// does (ADR-073).
	if c.Env != "local" && c.BootstrapToken != "" && len(c.BootstrapToken) < 16 {
		return fmt.Errorf("HARDCOUNT_BOOTSTRAP_TOKEN is %d chars — require at least 16 outside local dev (it authorizes owner-credential + live-key creation; generate with: openssl rand -hex 32)", len(c.BootstrapToken))
	}

	// Stripe credentials live per tenant in stripe_provider_credentials, so
	// there is nothing Stripe-related to validate at start-up. Webhook
	// signature secrets are resolved per endpoint id at request time.

	return nil
}

// publicAddressSettings are the settings that hold Hardcount's own public
// addresses: the dashboard, the customer pages and the API. internal/api
// and internal/email read them. Server.Check refuses a set one that is not a
// full http or https URL, and Validate warns on http:// in staging and
// production.
var publicAddressSettings = []string{
	"DASHBOARD_BASE_URL",
	"CUSTOMER_PORTAL_URL",
	"HOSTED_INVOICE_BASE_URL",
	"PAYMENT_UPDATE_URL",
	"PAYMENT_UPDATE_RETURN_URL",
	"HARDCOUNT_API_BASE_URL",
}

// Validate checks the config for common misconfigurations and returns a
// warning for each one it finds.
func (c Config) Validate() []string {
	var warnings []string

	if c.Server.EncryptionKey == "" && c.Env == "production" {
		warnings = append(warnings, "HARDCOUNT_ENCRYPTION_KEY is not set — customer PII will be stored in plaintext")
	}

	if c.Server.TrustProxy == "" && c.Env == "production" {
		warnings = append(warnings, "TRUST_PROXY is not set — in production every per-IP rate limit collapses into one bucket behind a balancer; boot refuses (set the ingress CIDR, or TRUST_PROXY=none)")
	}
	if c.RedisURL == "" && c.Env == "production" {
		warnings = append(warnings, "REDIS_URL is not set — in production the general and hosted-invoice rate limiters fail CLOSED (every covered request 429); boot refuses")
	}

	switch c.Env {
	case "local", "staging", "production":
	default:
		warnings = append(warnings, fmt.Sprintf("APP_ENV=%q is not a recognized environment (expected: local, staging, production)", c.Env))
	}

	// Staging and production always mark the sign-in cookie Secure
	// (session.DefaultCookieConfig), so they are meant to be served over
	// HTTPS (ADR-095 Phase 0(b)). An address setting that starts with
	// http:// says one is not. Hardcount cannot see the browser's scheme at
	// start-up, and these settings are what it can see.
	if c.Env == "production" || c.Env == "staging" {
		addresses := c.Server.publicAddresses()
		for _, name := range publicAddressSettings {
			u, err := neturl.Parse(addresses[name])
			if err == nil && strings.EqualFold(u.Scheme, "http") {
				warnings = append(warnings, fmt.Sprintf("%s is an http:// address, so Hardcount is served without TLS there. In %s the sign-in cookie is always Secure, and the pages at this address and the links to them are not encrypted. Serve Hardcount over HTTPS and set %s to its https:// address (docs/production-one-vm.md#3-add-https-with-caddy)", name, c.Env, name))
			}
		}
	}

	if port, err := strconv.Atoi(c.Port); err != nil || port < 1 || port > 65535 {
		warnings = append(warnings, fmt.Sprintf("PORT=%q is not a valid port number", c.Port))
	}

	if c.DB.MaxOpenConns < 1 {
		warnings = append(warnings, "DB_MAX_OPEN_CONNS must be at least 1")
	}
	if c.DB.MaxIdleConns > c.DB.MaxOpenConns {
		warnings = append(warnings, fmt.Sprintf("DB_MAX_IDLE_CONNS (%d) exceeds DB_MAX_OPEN_CONNS (%d) — idle conns will be capped", c.DB.MaxIdleConns, c.DB.MaxOpenConns))
	}
	if c.DB.QueryTimeout < 100*time.Millisecond {
		warnings = append(warnings, fmt.Sprintf("DB_QUERY_TIMEOUT_MS=%d is very low — queries may time out unnecessarily", c.DB.QueryTimeout.Milliseconds()))
	}

	return warnings
}

// LoadDBOnly loads just the database config, without validating Stripe,
// Redis and the rest.
func LoadDBOnly() (DBConfig, error) {
	dbURL, err := loadDatabaseURL()
	if err != nil {
		return DBConfig{}, err
	}
	return loadDBConfig(dbURL)
}

// loadDBConfig reads the DB_* pool settings shared by Load and LoadDBOnly.
// The first setting that is not an integer is returned as an error.
func loadDBConfig(dbURL string) (DBConfig, error) {
	var firstErr error
	n := func(key string, fallback int) int {
		v, err := intEnv(key, fallback)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return v
	}
	cfg := DBConfig{
		URL:             dbURL,
		MaxOpenConns:    n("DB_MAX_OPEN_CONNS", 20),
		MaxIdleConns:    n("DB_MAX_IDLE_CONNS", 5),
		ConnMaxLifetime: time.Duration(n("DB_CONN_MAX_LIFETIME_MIN", 30)) * time.Minute,
		ConnMaxIdleTime: time.Duration(n("DB_CONN_MAX_IDLE_TIME_SEC", 120)) * time.Second,
		PingTimeout:     time.Duration(n("DB_PING_TIMEOUT_SEC", 5)) * time.Second,
		QueryTimeout:    time.Duration(n("DB_QUERY_TIMEOUT_MS", 5000)) * time.Millisecond,
	}
	if firstErr != nil {
		return DBConfig{}, firstErr
	}
	return cfg, nil
}

// OpenPostgres opens a pool with cfg's limits and pings it within
// cfg.PingTimeout. When the ping fails, it closes the pool and returns the
// error.
func OpenPostgres(cfg DBConfig) (*sql.DB, error) {
	db, err := sql.Open("pgx", cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)

	ctx, cancel := context.WithTimeout(context.Background(), cfg.PingTimeout) //nolint:forbidigo // ctx-root: start-up, the first ping
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return db, nil
}

func loadDatabaseURL() (string, error) {
	host := strings.TrimSpace(os.Getenv("DB_HOST"))
	name := strings.TrimSpace(os.Getenv("DB_NAME"))
	user := strings.TrimSpace(os.Getenv("DB_USER"))
	pass := strings.TrimSpace(os.Getenv("DB_PASSWORD"))

	if host != "" || name != "" || user != "" || pass != "" {
		if host == "" || name == "" || user == "" || pass == "" {
			return "", fmt.Errorf("DB_HOST, DB_NAME, DB_USER, DB_PASSWORD are all required together")
		}
		port := envOr("DB_PORT", "5432")
		sslMode := envOr("DB_SSLMODE", "require")
		query := neturl.Values{}
		query.Set("sslmode", sslMode)
		return (&neturl.URL{
			Scheme:   "postgres",
			User:     neturl.UserPassword(user, pass),
			Host:     net.JoinHostPort(host, port),
			Path:     name,
			RawQuery: query.Encode(),
		}).String(), nil
	}

	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		return "", errors.New("DATABASE_URL or DB_HOST/DB_NAME/DB_USER/DB_PASSWORD required in the environment: the server does not read a .env file (make dev loads one)")
	}
	if err := CheckDatabaseURL("DATABASE_URL", dbURL); err != nil {
		return "", err
	}
	return dbURL, nil
}

// CheckDatabaseURL refuses a database URL with an unencoded @ in its user
// name or password. The driver reads such a URL the way psql does: the
// password ends at the first @, and the rest of it becomes the host name.
// The connection then fails with a host-name lookup error that prints that
// part of the password, and the server would log it on every start. The
// error names the setting and never holds the URL. A keyword/value string
// (host=... password=...) has no URL syntax, so it passes as is.
func CheckDatabaseURL(setting, dbURL string) error {
	rest, ok := strings.CutPrefix(dbURL, "postgres://")
	if !ok {
		rest, ok = strings.CutPrefix(dbURL, "postgresql://")
	}
	if !ok {
		return nil
	}
	// Like the driver, take the user name and password up to the first @
	// before any /, and the host and port after it up to a / or ?. A host
	// or port never holds an @, so one there comes from the user name or
	// password.
	at := strings.IndexAny(rest, "@/")
	if at < 0 || rest[at] != '@' {
		return nil
	}
	hostPort := rest[at+1:]
	if end := strings.IndexAny(hostPort, "/?"); end >= 0 {
		hostPort = hostPort[:end]
	}
	if strings.Contains(hostPort, "@") {
		return fmt.Errorf("%s has an unencoded @ in its user name or password. Percent-encode each @ there as %%40: the database driver would read the rest of the password as the host name", setting)
	}
	return nil
}

func envOr(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

// intEnv reads an integer setting: unset → fallback. A value that does not
// parse is a configuration error, not a silent default. Otherwise an
// operator who wrote DB_QUERY_TIMEOUT_MS=5s would run on a number they never
// set.
func intEnv(key string, fallback int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a whole number", key, v)
	}
	return n, nil
}

// ParseTrustProxy parses a TRUST_PROXY value: "none", or a comma-separated
// list of CIDRs and bare IPs (a bare IP is taken as /32, or /128 for IPv6).
// Blank entries are skipped. It is the one parser behind the boot check and
// the router's trusted-proxy list, so a value cannot pass the first and mean
// nothing to the second.
//
// The error names every entry that did not parse, or reports a value that
// names no address at all. The networks that did parse are returned with it.
func ParseTrustProxy(spec string) ([]*net.IPNet, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, "none") {
		return nil, nil // unset, or the explicit "no proxy in front"
	}
	var nets []*net.IPNet
	var invalid []string
	for _, raw := range strings.Split(spec, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		entry := raw
		if !strings.Contains(entry, "/") {
			if ip := net.ParseIP(entry); ip != nil {
				bits := 32
				if ip.To4() == nil {
					bits = 128
				}
				entry += "/" + strconv.Itoa(bits)
			}
		}
		_, n, err := net.ParseCIDR(entry)
		if err != nil {
			invalid = append(invalid, strconv.Quote(raw))
			continue
		}
		nets = append(nets, n)
	}
	if len(invalid) > 0 {
		return nets, fmt.Errorf("TRUST_PROXY has entries that are not an IP address or CIDR: %s", strings.Join(invalid, ", "))
	}
	if len(nets) == 0 {
		return nil, fmt.Errorf("TRUST_PROXY=%q names no proxy address", spec)
	}
	return nets, nil
}

// ParseCORSOrigins parses a CORS_ALLOWED_ORIGINS value: browser origins,
// comma-separated, such as https://billing.example.com, or a bare "*" on its
// own. Entries are trimmed and blank ones skipped. It is the one parser behind
// the boot check and the router, which hands the list to both CORS and the
// CSRF guard, so a value cannot pass the first and mean something else to
// the others.
//
// Four values are errors:
//   - A set value with no origin in it, such as spaces or a lone comma: it
//     would allow no origin, where unset allows the local dashboard's.
//   - An entry with a * inside it, such as https://*.example.com. Both
//     consumers match origins exactly, so it would allow nothing.
//   - An entry that is not an origin (isOrigin), such as app.example.com or
//     https://app.example.com/. No browser sends it, so it would allow nothing.
//   - "*" beside other origins. "*" allows every origin without the sign-in
//     cookie, which would stop a listed dashboard from signing in.
//
// The error names the entries; the usable entries are returned with it.
func ParseCORSOrigins(spec string) ([]string, error) {
	var origins, patterns, notOrigins []string
	wildcard := false
	for _, o := range strings.Split(spec, ",") {
		switch o = strings.TrimSpace(o); {
		case o == "":
		case o == "*":
			wildcard = true
		case strings.Contains(o, "*"):
			patterns = append(patterns, strconv.Quote(o))
		case !isOrigin(o):
			notOrigins = append(notOrigins, strconv.Quote(o))
		default:
			origins = append(origins, o)
		}
	}
	if len(patterns) > 0 {
		return origins, fmt.Errorf("CORS_ALLOWED_ORIGINS has entries with a * inside: %s. Hardcount matches origins exactly, so list each one in full, such as https://billing.example.com", strings.Join(patterns, ", "))
	}
	if len(notOrigins) > 0 {
		return origins, fmt.Errorf("CORS_ALLOWED_ORIGINS has entries that are not origins: %s. An origin is a scheme and a host, with an optional port and no path (not even a trailing /), query or fragment, such as https://billing.example.com", strings.Join(notOrigins, ", "))
	}
	if wildcard && len(origins) > 0 {
		return origins, fmt.Errorf("CORS_ALLOWED_ORIGINS has * beside other origins. * allows every origin without the sign-in cookie, so the listed ones could not sign in either: list only the origins, or set * on its own")
	}
	if wildcard {
		return []string{"*"}, nil
	}
	if spec != "" && len(origins) == 0 {
		return nil, fmt.Errorf("CORS_ALLOWED_ORIGINS=%q names no origin: list the origins, or leave it unset for the local dashboard's", spec)
	}
	return origins, nil
}

// isOrigin reports whether s is an origin by the rule Go's
// http.CrossOriginProtection.AddTrustedOrigin applies: a scheme and a host,
// with an optional port and no path, query or fragment. That is the form of
// a browser's Origin header, which CORS and the CSRF guard match exactly.
func isOrigin(s string) bool {
	u, err := neturl.Parse(s)
	return err == nil && u.Scheme != "" && u.Host != "" &&
		u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

// ParseSMTPTLS reads SMTP_TLS, the email transport: starttls (STARTTLS on
// port 587, the default when unset), implicit (TLS from the first byte, port
// 465) or none (plain text, refused at send in production), in any case.
// Anything else is an error. It is the one parser behind the boot check and
// the email sender, so a value cannot pass the first and mean something else
// to the second.
func ParseSMTPTLS(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case "":
		return "starttls", nil
	case "starttls", "implicit", "none":
		return mode, nil
	}
	return "", fmt.Errorf("SMTP_TLS=%q is not a transport: use starttls (the default, port 587), implicit (port 465) or none (plain text; refused in production)", strings.TrimSpace(raw))
}

// ParseLogLevel reads LOG_LEVEL: debug, info (the default when unset), warn
// (or warning) or error, in any case. Anything else is an error that names
// them, so an unknown level never means info without a word.
func ParseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, fmt.Errorf("LOG_LEVEL=%q is not a log level: use debug, info (the default), warn (or warning) or error", strings.TrimSpace(raw))
}

// boolEnv reads a true/false setting: unset → fallback. Any value other than
// true, false, yes, no, 1 or 0 is a configuration error, not the fallback:
// RUN_MIGRATIONS_ON_BOOT=ture would otherwise start without the upgrades.
func boolEnv(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	switch strings.ToLower(raw) {
	case "":
		return fallback, nil
	case "1", "true", "yes":
		return true, nil
	case "0", "false", "no":
		return false, nil
	default:
		return false, fmt.Errorf("%s=%q must be true or false", key, raw)
	}
}

// loadRateLimits reads HARDCOUNT_RATE_LIMIT_*: unset → DefaultRateLimits; a
// value that is not a whole number of 1 or more stops start-up.
func loadRateLimits() (RateLimits, error) {
	def := DefaultRateLimits()
	general, err := rateLimitEnv("HARDCOUNT_RATE_LIMIT_GENERAL_PER_MIN", def.GeneralPerMinute)
	if err != nil {
		return RateLimits{}, err
	}
	authPerMin, err := rateLimitEnv("HARDCOUNT_RATE_LIMIT_AUTH_PER_MIN", def.AuthPerMinute)
	if err != nil {
		return RateLimits{}, err
	}
	ingest, err := rateLimitEnv("HARDCOUNT_RATE_LIMIT_INGEST_PER_SEC", def.IngestPerSecond)
	if err != nil {
		return RateLimits{}, err
	}
	gate, err := rateLimitEnv("HARDCOUNT_RATE_LIMIT_GATE_PER_SEC", def.GatePerSecond)
	if err != nil {
		return RateLimits{}, err
	}
	return RateLimits{GeneralPerMinute: general, AuthPerMinute: authPerMin, IngestPerSecond: ingest, GatePerSecond: gate}, nil
}

func rateLimitEnv(key string, fallback int) (int, error) {
	n, err := intEnv(key, fallback)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s=%q must be a whole number of 1 or more; unset it for the default, %d", key, strings.TrimSpace(os.Getenv(key)), fallback)
	}
	return n, nil
}

// DefaultInvoiceGracePeriod and MaxInvoiceGracePeriod bound
// INVOICE_GRACE_PERIOD. 1h is Stripe's default finalization grace; 72h is
// Stripe's maximum (ADR-120).
const (
	DefaultInvoiceGracePeriod = time.Hour
	MaxInvoiceGracePeriod     = 72 * time.Hour
)

// loadInvoiceGracePeriod parses INVOICE_GRACE_PERIOD: unset → 1h; a Go
// duration from 0 to 72h. Anything else fails the boot: a typo must not
// silently bill on a timing the operator did not choose.
func loadInvoiceGracePeriod() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("INVOICE_GRACE_PERIOD"))
	if raw == "" {
		return DefaultInvoiceGracePeriod, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 || d > MaxInvoiceGracePeriod {
		return 0, fmt.Errorf("INVOICE_GRACE_PERIOD=%q must be a duration from 0 to 72h (e.g. 1h, 30m, 0)", raw)
	}
	return d, nil
}

// loadShutdownDrainDelay parses SHUTDOWN_DRAIN_DELAY: unset → 5s outside
// local (a health-check-driven balancer needs a few probe intervals to
// notice the 503), 0 in local (nothing to drain from). A value that does
// not parse is a configuration error, not a silent default.
func loadShutdownDrainDelay(env string) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("SHUTDOWN_DRAIN_DELAY"))
	if raw == "" {
		if env == "local" {
			return 0, nil
		}
		return 5 * time.Second, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("SHUTDOWN_DRAIN_DELAY=%q is not a valid non-negative duration (e.g. 5s)", raw)
	}
	return d, nil
}
