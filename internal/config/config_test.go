package config

import (
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoad_Defaults(t *testing.T) {
	// Explicitly control env to avoid .env file interference via Makefile
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("PORT", "")
	t.Setenv("APP_ENV", "")
	t.Setenv("RUN_MIGRATIONS_ON_BOOT", "")
	t.Setenv("DB_MAX_OPEN_CONNS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Port != "8080" {
		t.Errorf("port: got %q, want 8080", cfg.Port)
	}
	if cfg.Env != "local" {
		t.Errorf("env: got %q, want local", cfg.Env)
	}
	if cfg.Migrate != false {
		t.Error("migrate should default to false")
	}
	if cfg.DB.MaxOpenConns != 20 {
		t.Errorf("max_open_conns: got %d, want 20", cfg.DB.MaxOpenConns)
	}
}

func TestLoad_MissingDatabaseURL(t *testing.T) {
	_ = os.Unsetenv("DATABASE_URL")
	_ = os.Unsetenv("DB_HOST")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error when DATABASE_URL is missing")
	}
}

func TestLoad_CustomPort(t *testing.T) {
	_ = os.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	_ = os.Setenv("PORT", "3000")
	defer func() { _ = os.Unsetenv("DATABASE_URL") }()
	defer func() { _ = os.Unsetenv("PORT") }()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Port != "3000" {
		t.Errorf("port: got %q, want 3000", cfg.Port)
	}
}

func TestValidate_ProductionWarnsMissingRedis(t *testing.T) {
	cfg := Config{
		Server: ServerFromEnv(),
		Port:   "8080",
		Env:    "production",
		DB:     DBConfig{MaxOpenConns: 20, MaxIdleConns: 5, QueryTimeout: 5 * time.Second},
	}
	warnings := cfg.Validate()
	var found bool
	for _, w := range warnings {
		if w == "REDIS_URL is not set — in production the general and hosted-invoice rate limiters fail CLOSED (every covered request 429); boot refuses" {
			found = true
		}
	}
	if !found {
		t.Error("expected warning about missing REDIS_URL in production")
	}
}

func TestValidate_ValidConfig(t *testing.T) {
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	for _, name := range publicAddressSettings {
		t.Setenv(name, "https://billing.example.com")
	}

	cfg := Config{
		Port:     "8080",
		Env:      "production",
		RedisURL: "redis://localhost:6379",
		Server:   envServer("none"),
		DB:       DBConfig{MaxOpenConns: 20, MaxIdleConns: 5, QueryTimeout: 5 * time.Second},
	}
	warnings := cfg.Validate()
	if len(warnings) > 0 {
		t.Errorf("expected no warnings for valid config, got: %v", warnings)
	}
}

func TestValidate_EncryptionKeyWarnings(t *testing.T) {
	_ = os.Unsetenv("HARDCOUNT_ENCRYPTION_KEY")
	cfg := Config{
		Server: ServerFromEnv(),
		Env:    "production", Port: "8080",
		RedisURL: "redis://localhost:6379",
		DB:       DBConfig{MaxOpenConns: 20, MaxIdleConns: 5, QueryTimeout: 5 * time.Second},
	}
	warnings := cfg.Validate()
	found := false
	for _, w := range warnings {
		if w == "HARDCOUNT_ENCRYPTION_KEY is not set — customer PII will be stored in plaintext" {
			found = true
		}
	}
	if !found {
		t.Error("expected warning about missing encryption key in production")
	}

	localCfg := Config{
		Server: ServerFromEnv(),
		Env:    "local", Port: "8080",
		DB: DBConfig{MaxOpenConns: 20, MaxIdleConns: 5, QueryTimeout: 5 * time.Second},
	}
	warnings = localCfg.Validate()
	for _, w := range warnings {
		if w == "HARDCOUNT_ENCRYPTION_KEY is not set — customer PII will be stored in plaintext" {
			t.Error("should not warn about missing encryption key in local env")
		}
	}
}

func TestValidate_DBPoolSanity(t *testing.T) {
	cfg := Config{
		Server: ServerFromEnv(),
		Port:   "8080",
		Env:    "local",
		DB:     DBConfig{MaxOpenConns: 5, MaxIdleConns: 10, QueryTimeout: 5 * time.Second},
	}
	warnings := cfg.Validate()
	found := false
	for _, w := range warnings {
		if w == "DB_MAX_IDLE_CONNS (10) exceeds DB_MAX_OPEN_CONNS (5) — idle conns will be capped" {
			found = true
		}
	}
	if !found {
		t.Error("expected warning about idle > open conns")
	}
}

func TestLoad_ProductionRequiresEncryptionKey(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "production")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", "")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error when HARDCOUNT_ENCRYPTION_KEY is missing in production")
	}
	if !strings.Contains(err.Error(), "HARDCOUNT_ENCRYPTION_KEY") {
		t.Errorf("error should mention encryption key, got: %v", err)
	}
}

// A set HARDCOUNT_ENCRYPTION_KEY that is not 64 hex characters stops
// start-up outside production too: Check refuses it, for Load and for
// api.NewServer alike.
func TestLoad_InvalidEncryptionKeyFormat(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "local")
	for _, bad := range []string{"tooshort", strings.Repeat("z", 64)} {
		t.Setenv("HARDCOUNT_ENCRYPTION_KEY", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "HARDCOUNT_ENCRYPTION_KEY") {
			t.Errorf("Load with HARDCOUNT_ENCRYPTION_KEY=%q: %v, want a refusal naming the setting", bad, err)
		}
		if err := ServerFromEnv().Check(); err == nil || !strings.Contains(err.Error(), "HARDCOUNT_ENCRYPTION_KEY") {
			t.Errorf("Check with HARDCOUNT_ENCRYPTION_KEY=%q: %v, want a refusal naming the setting", bad, err)
		}
	}
}

func TestLoad_DiscreteDBVars(t *testing.T) {
	_ = os.Unsetenv("DATABASE_URL")
	_ = os.Setenv("DB_HOST", "localhost")
	_ = os.Setenv("DB_NAME", "hardcount")
	_ = os.Setenv("DB_USER", "hardcount")
	_ = os.Setenv("DB_PASSWORD", "secret")
	defer func() {
		_ = os.Unsetenv("DB_HOST")
		_ = os.Unsetenv("DB_NAME")
		_ = os.Unsetenv("DB_USER")
		_ = os.Unsetenv("DB_PASSWORD")
	}()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DB.URL == "" {
		t.Error("DB URL should be constructed from discrete vars")
	}
}

// TestLoad_ProductionRequiresRedisURL pins HA-1 (2026-08-30): production
// refuses to boot without REDIS_URL, because the general and hosted-invoice
// limiters fail CLOSED without Redis and a Redis-less replica would boot
// green and 429 its share of traffic. Mutation-verify: change the env
// check in validateFatal to "staging" → this fails.
func TestLoad_ProductionRequiresRedisURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_DATABASE_URL", "postgres://app:app@localhost/test")
	t.Setenv("APP_ENV", "production")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("REDIS_URL", "")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error when REDIS_URL is missing in production")
	}
	if !strings.Contains(err.Error(), "REDIS_URL is required in production") {
		t.Errorf("error should name REDIS_URL, got: %v", err)
	}
}

func TestLoad_ProductionWithRedisURLLoads(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_DATABASE_URL", "postgres://app:app@localhost/test")
	t.Setenv("APP_ENV", "production")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("REDIS_URL", "redis://redis:6379")
	t.Setenv("TRUST_PROXY", "none")

	if _, err := Load(); err != nil {
		t.Fatalf("production with REDIS_URL set must load: %v", err)
	}
}

func TestLoad_StagingWithoutRedisLoadsFailOpen(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "staging")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", "")
	t.Setenv("REDIS_URL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("staging without Redis must load (fail-open): %v", err)
	}
	for _, w := range cfg.Validate() {
		if strings.Contains(w, "REDIS_URL") {
			t.Errorf("staging must not warn about REDIS_URL, got %q", w)
		}
	}
}

// APP_ENV is normalised: "Production" must be treated as production
// everywhere, not slip past the fatal checks as an unrecognised value.
func TestLoad_AppEnvIsCaseNormalised(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_DATABASE_URL", "postgres://app:app@localhost/test")
	t.Setenv("APP_ENV", " Production ")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("REDIS_URL", "")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "REDIS_URL is required in production") {
		t.Fatalf("' Production ' must normalise to production and hit the fatal check, got: %v", err)
	}
}

// AppEnv is the one normalisation Load and `hardcount migrate rollback` share:
// the rollback check must call " Local " local, and an unset APP_ENV local.
func TestAppEnv(t *testing.T) {
	for raw, want := range map[string]string{"": "local", " Local ": "local", "staging": "staging", " Staging ": "staging", "PRODUCTION": "production", " Production ": "production"} {
		t.Setenv("APP_ENV", raw)
		if got := AppEnv(); got != want {
			t.Errorf("APP_ENV=%q: got %q, want %q", raw, got, want)
		}
	}
}

// SHUTDOWN_DRAIN_DELAY: unset defaults by environment, values parse as Go
// durations, junk is a load error rather than a silent default.
func TestLoad_ShutdownDrainDelay(t *testing.T) {
	cases := []struct {
		env, raw string
		want     time.Duration
		wantErr  bool
	}{
		{"local", "", 0, false},
		{"staging", "", 5 * time.Second, false},
		{"production", "", 5 * time.Second, false},
		{"production", "250ms", 250 * time.Millisecond, false},
		{"production", "0", 0, false},
		{"production", "junk", 0, true},
		{"production", "-1s", 0, true},
	}
	for _, c := range cases {
		t.Setenv("SHUTDOWN_DRAIN_DELAY", c.raw)
		got, err := loadShutdownDrainDelay(c.env)
		if (err != nil) != c.wantErr {
			t.Errorf("env=%s raw=%q: err=%v wantErr=%v", c.env, c.raw, err, c.wantErr)
			continue
		}
		if got != c.want {
			t.Errorf("env=%s raw=%q: got %v want %v", c.env, c.raw, got, c.want)
		}
	}
}

// INVOICE_GRACE_PERIOD (ADR-120): unset is 1h in every environment, a value is
// a Go duration from 0 to 72h, and anything else stops the boot rather than
// falling back to a default the operator did not choose.
func TestLoad_InvoiceGracePeriod(t *testing.T) {
	cases := []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{"", time.Hour, false},
		{"0", 0, false},
		{"0s", 0, false},
		{"30m", 30 * time.Minute, false},
		{"72h", 72 * time.Hour, false},
		{"72h0m1s", 0, true},
		{"73h", 0, true},
		{"-1s", 0, true},
		{"1", 0, true}, // a bare number has no unit: not a duration
		{"junk", 0, true},
	}
	for _, c := range cases {
		t.Setenv("INVOICE_GRACE_PERIOD", c.raw)
		got, err := loadInvoiceGracePeriod()
		if (err != nil) != c.wantErr {
			t.Errorf("raw=%q: err=%v wantErr=%v", c.raw, err, c.wantErr)
			continue
		}
		if got != c.want {
			t.Errorf("raw=%q: got %v want %v", c.raw, got, c.want)
		}
	}

	// Through Load: the value lands on Config, and an out-of-range value
	// fails the load.
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "local")
	t.Setenv("INVOICE_GRACE_PERIOD", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with the default: %v", err)
	}
	if cfg.InvoiceGracePeriod != time.Hour {
		t.Errorf("Config.InvoiceGracePeriod = %v, want the 1h default", cfg.InvoiceGracePeriod)
	}
	t.Setenv("INVOICE_GRACE_PERIOD", "100h")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "INVOICE_GRACE_PERIOD") {
		t.Errorf("Load with 100h: err=%v, want an error naming INVOICE_GRACE_PERIOD", err)
	}
}

// TestLoad_ProductionRequiresTrustProxy: sweep-2026-08-30 S3. Behind a
// balancer with TRUST_PROXY unset, every per-IP bucket is one bucket for the
// whole install; production refuses to boot. "none" is the explicit "no
// proxy in front" declaration and passes.
func TestLoad_ProductionRequiresTrustProxy(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "production")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("REDIS_URL", "redis://localhost:6379")

	t.Setenv("TRUST_PROXY", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TRUST_PROXY") {
		t.Fatalf("production with TRUST_PROXY unset must refuse to boot naming TRUST_PROXY, got: %v", err)
	}
	for _, ok := range []string{"none", "10.0.0.0/8,127.0.0.1"} {
		t.Setenv("TRUST_PROXY", ok)
		if _, err := Load(); err != nil {
			t.Fatalf("TRUST_PROXY=%q must boot, got: %v", ok, err)
		}
	}
}

// A near-miss of "production" must refuse to boot. Every production safety
// check tests for the exact value "production", so "prod" used to start with
// all of them switched off. Other names (an install's own "dev" or "test")
// keep booting with the Validate warning.
func TestLoad_RejectsNearMissOfProduction(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", "")
	t.Setenv("REDIS_URL", "")
	t.Setenv("TRUST_PROXY", "")

	for _, env := range []string{"prod", " Prod ", "production-eu", "prodution", "productoin"} {
		t.Setenv("APP_ENV", env)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "APP_ENV") {
			t.Errorf("APP_ENV=%q must refuse to boot naming APP_ENV, got: %v", env, err)
		}
	}
	for _, env := range []string{"", "local", "staging", " Staging ", "development", "dev", "test", "foo"} {
		t.Setenv("APP_ENV", env)
		if _, err := Load(); err != nil {
			t.Errorf("APP_ENV=%q must boot, got: %v", env, err)
		}
	}
}

// In staging and production the sign-in cookie is always Secure, and browsers
// keep a Secure cookie only over HTTPS. An address setting that starts with
// http:// says Hardcount is served without TLS there, so start-up names it. Local
// is plain HTTP by design and stays quiet.
func TestValidate_WarnsOnPlainHTTPAddressOutsideLocal(t *testing.T) {
	base := Config{
		Port:     "8080",
		RedisURL: "redis://localhost:6379",
		Server:   envServer("none"),
		DB:       DBConfig{MaxOpenConns: 20, MaxIdleConns: 5, QueryTimeout: 5 * time.Second},
	}
	settings := []string{
		"DASHBOARD_BASE_URL", "CUSTOMER_PORTAL_URL", "HOSTED_INVOICE_BASE_URL",
		"PAYMENT_UPDATE_URL", "PAYMENT_UPDATE_RETURN_URL", "HARDCOUNT_API_BASE_URL",
	}
	for _, name := range settings {
		t.Run(name, func(t *testing.T) {
			for _, other := range settings {
				t.Setenv(other, "")
			}
			for _, c := range []struct {
				env, value string
				warn       bool
			}{
				{"production", "http://billing.example.com", true},
				{"production", " HTTP://billing.example.com/pay ", true},
				{"production", "http://localhost:8080", true},
				{"staging", "http://staging.example.com", true},
				{"production", "https://billing.example.com", false},
				{"production", "", false},
				{"local", "http://localhost:5173", false},
			} {
				t.Setenv(name, c.value)
				cfg := base
				cfg.Env = c.env
				cfg.Server = envServer("none") // read after this case's Setenv
				var got []string
				for _, w := range cfg.Validate() {
					if strings.HasPrefix(w, name+" is an http:// address") {
						got = append(got, w)
					}
				}
				if c.warn && (len(got) != 1 || !strings.Contains(got[0], "https://")) {
					t.Errorf("APP_ENV=%s %s=%q: want one warning that asks for an https:// address, got %q", c.env, name, c.value, got)
				}
				if !c.warn && len(got) != 0 {
					t.Errorf("APP_ENV=%s %s=%q: want no warning, got %q", c.env, name, c.value, got)
				}
			}
		})
	}
}

// A TRUST_PROXY value the router cannot parse used to pass the "is it set"
// gate and then behave exactly as unset. Every entry must parse, in every
// environment.
func TestLoad_TrustProxyMustParse(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_DATABASE_URL", "postgres://app:app@localhost/test")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("REDIS_URL", "redis://localhost:6379")

	for _, env := range []string{"production", "local"} {
		t.Setenv("APP_ENV", env)
		for _, bad := range []string{"10.0.0.0/33", "10.0.0.0/8,bogus", "true", "lb.internal", "10.0.0.0-10.0.0.9", ",", "none,10.0.0.0/8"} {
			t.Setenv("TRUST_PROXY", bad)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "TRUST_PROXY") {
				t.Errorf("APP_ENV=%s TRUST_PROXY=%q must refuse to boot naming TRUST_PROXY, got: %v", env, bad, err)
			}
		}
		for _, ok := range []string{"none", " NONE ", "10.0.0.0/8", " 10.0.0.0/8 , 127.0.0.1 ", "fd00::/8,::1", "10.0.0.0/8,"} {
			t.Setenv("TRUST_PROXY", ok)
			if _, err := Load(); err != nil {
				t.Errorf("APP_ENV=%s TRUST_PROXY=%q must boot, got: %v", env, ok, err)
			}
		}
	}
}

// An origin with a * inside it, such as https://*.example.com, is not a
// pattern: Hardcount matches origins exactly, so it would allow nothing. So
// would an entry that is not an origin, such as app.example.com or
// https://app.example.com/. "*" beside other origins turns the sign-in cookie
// off for them too. A set value with no origin in it would allow none. Each
// stops start-up, in every environment.
func TestLoad_CORSAllowedOriginsMustBeUsable(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_DATABASE_URL", "postgres://app:app@localhost/test")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("TRUST_PROXY", "none")

	for _, env := range []string{"production", "local"} {
		t.Setenv("APP_ENV", env)
		for _, bad := range []string{"https://*.example.com", "h*", "https://app.example.com,*.example.com", "**", "*,https://app.example.com", "https://app.example.com, *", "   ", " , ", "app.example.com", "https://app.example.com/"} {
			t.Setenv("CORS_ALLOWED_ORIGINS", bad)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "CORS_ALLOWED_ORIGINS") {
				t.Errorf("APP_ENV=%s CORS_ALLOWED_ORIGINS=%q must refuse to boot naming CORS_ALLOWED_ORIGINS, got: %v", env, bad, err)
			}
		}
		for _, ok := range []string{"", "*", " * ", "https://app.example.com", " https://a.example.com , https://b.example.com ,", "http://localhost:5173"} {
			t.Setenv("CORS_ALLOWED_ORIGINS", ok)
			if _, err := Load(); err != nil {
				t.Errorf("APP_ENV=%s CORS_ALLOWED_ORIGINS=%q must boot, got: %v", env, ok, err)
			}
		}
	}
}

// A set public address must be a full http or https address with a host:
// Hardcount builds emailed links and Stripe return addresses from it. Each
// bad shape stops start-up, naming the setting and its value. A path and a
// query are fine.
func TestLoad_PublicAddressesMustBeFullURLs(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_DATABASE_URL", "postgres://app:app@localhost/test")
	t.Setenv("APP_ENV", "local")
	for _, name := range publicAddressSettings {
		t.Setenv(name, "")
	}
	for _, name := range publicAddressSettings {
		for _, c := range []struct{ shape, value string }{
			{"no scheme", "app.example.com"},
			{"no host", "https:///billing"},
			{"not http or https", "ftp://app.example.com"},
		} {
			t.Run(name+"/"+c.shape, func(t *testing.T) {
				t.Setenv(name, c.value)
				_, err := Load()
				if want := name + "=" + strconv.Quote(c.value); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s=%q must stop start-up naming %s, got: %v", name, c.value, want, err)
				}
			})
		}
		t.Run(name+"/path and query", func(t *testing.T) {
			t.Setenv(name, "https://app.example.com/billing?src=hardcount")
			if _, err := Load(); err != nil {
				t.Errorf("%s with a path and a query must start, got: %v", name, err)
			}
		})
	}
}

// ParseCORSOrigins feeds the boot check, CORS and the CSRF guard. The usable
// entries come back alongside the error naming the refused ones.
func TestParseCORSOrigins(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want []string
		err  string
	}{
		{"", nil, ""},
		{" , ", nil, "names no origin"},
		{" https://a.example.com , https://b.example.com ,", []string{"https://a.example.com", "https://b.example.com"}, ""},
		{" * ", []string{"*"}, ""},
		{"*,*", []string{"*"}, ""},
		{"https://a.example.com, https://*.example.com, h*", []string{"https://a.example.com"}, `"https://*.example.com", "h*"`},
		{"*, https://a.example.com", []string{"https://a.example.com"}, "* beside other origins"},
		// Not an origin, by AddTrustedOrigin's rule: no Origin header matches.
		{"https://a.example.com, app.example.com", []string{"https://a.example.com"}, `"app.example.com"`}, // no scheme
		{"localhost:5173", nil, `"localhost:5173"`},                                                        // no host
		{"https://app.example.com/", nil, `"https://app.example.com/"`},                                    // a path
		{"https://app.example.com?env=prod", nil, `"https://app.example.com?env=prod"`},                    // a query
		{"https://app.example.com#top", nil, `"https://app.example.com#top"`},                              // a fragment
		{"https://app.example.com:https", nil, `"https://app.example.com:https"`},                          // does not parse
	} {
		got, err := ParseCORSOrigins(tc.spec)
		if !slices.Equal(got, tc.want) {
			t.Errorf("ParseCORSOrigins(%q) = %q, want %q", tc.spec, got, tc.want)
		}
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("ParseCORSOrigins(%q): unexpected error %v", tc.spec, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("ParseCORSOrigins(%q): error %v, want one containing %q", tc.spec, err, tc.err)
		}
	}
}

// ParseTrustProxy is the one parser behind both the boot check and the
// router's trusted-proxy list, so the two cannot disagree about a value.
// The valid networks come back alongside the error naming the bad entries.
func TestParseTrustProxy(t *testing.T) {
	nets, err := ParseTrustProxy("10.0.0.0/8, 127.0.0.1 , , bogus, ::1, 10.0.0.0/33")
	if len(nets) != 3 {
		t.Errorf("parsed %d networks, want 3 (CIDR + two bare IPs)", len(nets))
	}
	if err == nil || !strings.Contains(err.Error(), `"bogus", "10.0.0.0/33"`) {
		t.Errorf("error must name both bad entries, got: %v", err)
	}
	for _, spec := range []string{"", "  ", "none", " None "} {
		if nets, err := ParseTrustProxy(spec); nets != nil || err != nil {
			t.Errorf("ParseTrustProxy(%q) = %v, %v; want nil, nil", spec, nets, err)
		}
	}
	if _, err := ParseTrustProxy(" , "); err == nil {
		t.Error("a value with no address in it must be an error")
	}
}

// A DB_* pool setting that is not an integer used to fall back to the default
// without a word. It is a configuration error, for the server and for the
// migrate command alike.
func TestLoad_RejectsUnparseableInt(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "local")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", "")
	t.Setenv("TRUST_PROXY", "")

	for _, key := range []string{
		"DB_MAX_OPEN_CONNS", "DB_MAX_IDLE_CONNS", "DB_CONN_MAX_LIFETIME_MIN",
		"DB_CONN_MAX_IDLE_TIME_SEC", "DB_PING_TIMEOUT_SEC", "DB_QUERY_TIMEOUT_MS",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "5s")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("Load with %s=5s must fail naming it, got: %v", key, err)
			}
			if _, err := LoadDBOnly(); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("LoadDBOnly with %s=5s must fail naming it, got: %v", key, err)
			}
		})
	}

	t.Setenv("DB_MAX_OPEN_CONNS", " 40 ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("a parseable value must load: %v", err)
	}
	if cfg.DB.MaxOpenConns != 40 {
		t.Errorf("max_open_conns: got %d, want 40", cfg.DB.MaxOpenConns)
	}
}

// HARDCOUNT_RATE_LIMIT_* used to be read by the router, which fell back to the
// default without a word on a value it could not parse, or on 0. Load now
// owns them, and a bad value stops start-up naming the setting.
func TestLoad_RateLimits(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "local")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", "")
	t.Setenv("TRUST_PROXY", "")
	const (
		general = "HARDCOUNT_RATE_LIMIT_GENERAL_PER_MIN"
		authKey = "HARDCOUNT_RATE_LIMIT_AUTH_PER_MIN"
		ingest  = "HARDCOUNT_RATE_LIMIT_INGEST_PER_SEC"
		gate    = "HARDCOUNT_RATE_LIMIT_GATE_PER_SEC"
	)

	t.Setenv(general, "")
	t.Setenv(authKey, "")
	t.Setenv(ingest, "")
	t.Setenv(gate, "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unset: %v", err)
	}
	// The general limit is sized for the dashboard (about 10 requests a
	// page); sign-in and bootstrap keep 100 a minute per address.
	if want := (RateLimits{GeneralPerMinute: 1000, AuthPerMinute: 100, IngestPerSecond: 1000, GatePerSecond: 200}); cfg.RateLimits != want || DefaultRateLimits() != want {
		t.Fatalf("unset: got %+v, defaults %+v, want %+v", cfg.RateLimits, DefaultRateLimits(), want)
	}

	t.Setenv(general, " 250 ")
	t.Setenv(authKey, "30")
	t.Setenv(ingest, "5000")
	t.Setenv(gate, "50")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if want := (RateLimits{GeneralPerMinute: 250, AuthPerMinute: 30, IngestPerSecond: 5000, GatePerSecond: 50}); cfg.RateLimits != want {
		t.Fatalf("set: got %+v, want %+v", cfg.RateLimits, want)
	}

	for _, key := range []string{general, authKey, ingest, gate} {
		for _, bad := range []string{"abc", "0", "-5", "1.5", "100/min"} {
			t.Run(key+"="+bad, func(t *testing.T) {
				t.Setenv(general, "")
				t.Setenv(authKey, "")
				t.Setenv(ingest, "")
				t.Setenv(gate, "")
				t.Setenv(key, bad)
				_, err := Load()
				if err == nil || !strings.Contains(err.Error(), key+"=") {
					t.Fatalf("Load with %s=%q must fail naming it, got: %v", key, bad, err)
				}
			})
		}
	}
}

// RUN_MIGRATIONS_ON_BOOT=ture used to start without the upgrades. A value
// that is not true or false now stops start-up.
func TestLoad_RunMigrationsOnBootMustParse(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "local")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", "")
	t.Setenv("TRUST_PROXY", "")

	for raw, want := range map[string]bool{"": false, "true": true, " TRUE ": true, "yes": true, "1": true, "false": false, "no": false, "0": false} {
		t.Setenv("RUN_MIGRATIONS_ON_BOOT", raw)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("RUN_MIGRATIONS_ON_BOOT=%q: %v", raw, err)
		}
		if cfg.Migrate != want {
			t.Errorf("RUN_MIGRATIONS_ON_BOOT=%q: got %v, want %v", raw, cfg.Migrate, want)
		}
	}
	for _, bad := range []string{"ture", "on", "2"} {
		t.Setenv("RUN_MIGRATIONS_ON_BOOT", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "RUN_MIGRATIONS_ON_BOOT=") {
			t.Errorf("RUN_MIGRATIONS_ON_BOOT=%q must fail naming it, got: %v", bad, err)
		}
	}
}

// An unknown SMTP_TLS stops start-up, naming the three transports, in every
// environment and whether or not SMTP_HOST is set. It used to log a warning
// and send with starttls, so SMTP_TLS=tls (meant: implicit) failed every
// send for a reason the operator could not see.
// Mutation-verify: drop the ParseSMTPTLS check in validateFatal → Load boots.
func TestLoad_RefusesUnknownSMTPTLS(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_DATABASE_URL", "postgres://app:app@localhost/test")
	t.Setenv("HARDCOUNT_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("REDIS_URL", "redis://localhost:6379")
	t.Setenv("TRUST_PROXY", "none")
	t.Setenv("CORS_ALLOWED_ORIGINS", "")

	for _, env := range []string{"production", "local"} {
		t.Setenv("APP_ENV", env)
		for _, host := range []string{"", "smtp.example.com"} {
			t.Setenv("SMTP_HOST", host)
			for _, bad := range []string{"tls", "ssl", "startls", "true", "off"} {
				t.Setenv("SMTP_TLS", bad)
				_, err := Load()
				if err == nil || !strings.Contains(err.Error(), "SMTP_TLS") || !strings.Contains(err.Error(), "starttls") ||
					!strings.Contains(err.Error(), "implicit") || !strings.Contains(err.Error(), "none") {
					t.Errorf("APP_ENV=%s SMTP_HOST=%q SMTP_TLS=%q must refuse to boot naming the three transports, got: %v", env, host, bad, err)
				}
			}
			for _, ok := range []string{"", "starttls", " Implicit ", "NONE"} {
				t.Setenv("SMTP_TLS", ok)
				if _, err := Load(); err != nil {
					t.Errorf("APP_ENV=%s SMTP_TLS=%q must boot, got: %v", env, ok, err)
				}
			}
		}
	}
}

// ParseSMTPTLS feeds the boot check and the email sender.
func TestParseSMTPTLS(t *testing.T) {
	for raw, want := range map[string]string{
		"": "starttls", "  ": "starttls", "starttls": "starttls", "STARTTLS": "starttls",
		" implicit ": "implicit", "none": "none",
	} {
		if got, err := ParseSMTPTLS(raw); err != nil || got != want {
			t.Errorf("ParseSMTPTLS(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"tls", "ssl", "starttls,implicit", "1"} {
		if got, err := ParseSMTPTLS(raw); err == nil {
			t.Errorf("ParseSMTPTLS(%q) = %q, want an error", raw, got)
		}
	}
}

// An unknown LOG_LEVEL stops start-up, naming the levels. It used to mean
// info without a word, so LOG_LEVEL=verbose, meant as debug, hid the very
// lines it was set to show.
// Mutation-verify: drop the ParseLogLevel check in validateFatal → Load boots.
func TestLoad_RefusesUnknownLogLevel(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:test@localhost/test")
	t.Setenv("APP_ENV", "local")
	for _, bad := range []string{"verbose", "trace", "warnings", "fatal", "2"} {
		t.Setenv("LOG_LEVEL", bad)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "LOG_LEVEL") || !strings.Contains(err.Error(), "debug, info") {
			t.Errorf("LOG_LEVEL=%q must refuse to boot naming the levels, got: %v", bad, err)
		}
	}
	for _, ok := range []string{"", "debug", " INFO ", "warn", "Warning", "error"} {
		t.Setenv("LOG_LEVEL", ok)
		if _, err := Load(); err != nil {
			t.Errorf("LOG_LEVEL=%q must boot, got: %v", ok, err)
		}
	}
}

// ParseLogLevel feeds the boot check and the server's logger.
func TestParseLogLevel(t *testing.T) {
	for raw, want := range map[string]slog.Level{
		"": slog.LevelInfo, "info": slog.LevelInfo, "DEBUG": slog.LevelDebug,
		" warn ": slog.LevelWarn, "warning": slog.LevelWarn, "error": slog.LevelError,
	} {
		if got, err := ParseLogLevel(raw); err != nil || got != want {
			t.Errorf("ParseLogLevel(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"verbose", "err", "1"} {
		if _, err := ParseLogLevel(raw); err == nil {
			t.Errorf("ParseLogLevel(%q) = nil error, want a refusal", raw)
		}
	}
}

// envServer is the server's settings from the environment, with TRUST_PROXY
// set to trustProxy.
func envServer(trustProxy string) Server {
	s := ServerFromEnv()
	s.TrustProxy = trustProxy
	return s
}
