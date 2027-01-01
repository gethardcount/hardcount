package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// Each key gets a secret of its own, drawn at random: two keys share no
// secret, display prefix or hash, and no secret is all zeros. The hash is
// SHA-256 of the whole key.
func TestMintKey_DrawsASecretPerKey(t *testing.T) {
	raw1, display1, hash1 := mintKey(KeyTypeSecret, false)
	raw2, display2, hash2 := mintKey(KeyTypeSecret, false)
	if raw1 == raw2 || display1 == display2 || hash1 == hash2 {
		t.Errorf("two keys share a secret, display prefix or hash: %q %q", display1, display2)
	}
	p := typePrefix(KeyTypeSecret, false)
	for _, secret := range []string{strings.TrimPrefix(raw1, p), strings.TrimPrefix(raw2, p)} {
		if strings.Trim(secret, "0") == "" {
			t.Errorf("%q is all zeros", secret)
		}
	}
	if sum := sha256.Sum256([]byte(raw1)); hash1 != hex.EncodeToString(sum[:]) {
		t.Errorf("hash %q is not SHA-256 of the key", hash1)
	}
}

// A key's last_used_at write is due at most once per lastUsedTouchInterval,
// per key: again once the interval has passed, and never held back by
// another key's write.
func TestLastUsedDue_OncePerIntervalPerKey(t *testing.T) {
	var d lastUsedDebounce
	t0 := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	for _, step := range []struct {
		id   string
		at   time.Time
		want bool
	}{
		{"key_a", t0, true},
		{"key_a", t0.Add(30 * time.Second), false},
		{"key_b", t0.Add(30 * time.Second), true},
		{"key_a", t0.Add(lastUsedTouchInterval - time.Nanosecond), false},
		{"key_a", t0.Add(lastUsedTouchInterval), true},
		{"key_a", t0.Add(lastUsedTouchInterval + time.Second), false},
	} {
		if got := d.due(step.id, step.at); got != step.want {
			t.Errorf("due(%s, +%s) = %v, want %v", step.id, step.at.Sub(t0), got, step.want)
		}
	}
}

// A key's status at a moment: revoked once revoked, even before its expiry;
// otherwise expired at or after its expires_at; otherwise active.
func TestStatusAt_RevokedElseExpiredFromExpiresAtElseActive(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	for _, c := range []struct {
		name string
		key  domain.APIKey
		want string
	}{
		{"no expiry", domain.APIKey{}, domain.APIKeyStatusActive},
		{"expires later", domain.APIKey{ExpiresAt: at(time.Second)}, domain.APIKeyStatusActive},
		{"expires now", domain.APIKey{ExpiresAt: at(0)}, domain.APIKeyStatusExpired},
		{"expired earlier", domain.APIKey{ExpiresAt: at(-time.Hour)}, domain.APIKeyStatusExpired},
		{"revoked", domain.APIKey{RevokedAt: at(-time.Minute)}, domain.APIKeyStatusRevoked},
		{"revoked before it expires", domain.APIKey{RevokedAt: at(-time.Minute), ExpiresAt: at(time.Hour)}, domain.APIKeyStatusRevoked},
		{"revoked after it expired", domain.APIKey{RevokedAt: at(-time.Minute), ExpiresAt: at(-time.Hour)}, domain.APIKeyStatusRevoked},
	} {
		if got := statusAt(c.key, now); got != c.want {
			t.Errorf("%s: status %q, want %q", c.name, got, c.want)
		}
	}
}

// noAudit is an AuditTxLogger for a test that changes no key.
type noAudit struct{}

func (noAudit) LogInTxFields(context.Context, *sql.Tx, string, string, string, string, map[string]any) error {
	return nil
}

// A string that is not a key is refused before any lookup: one of the four
// type-and-mode prefixes, then exactly 64 lowercase hex characters. The
// service's store is closed, so a refusal that came from a lookup would be an
// outage error, not ErrInvalidKey; a well-formed key does reach the store.
func TestValidateKey_RefusesAStringThatIsNotAKeyBeforeAnyLookup(t *testing.T) {
	down := testutil.OpenTracedDB(t, nil)
	_ = down.Pool.Close()
	keys := NewService(down, noAudit{})
	secret := strings.Repeat("0123456789abcdef", 4)

	for name, raw := range map[string]string{
		"no mode (the older format)":  "hc_secret_" + secret,
		"63 hex characters":           "hc_secret_live_" + secret[1:],
		"65 hex characters":           "hc_secret_live_" + secret + "a",
		"uppercase hex":               "hc_ingest_test_" + strings.ToUpper(secret),
		"a character that is not hex": "hc_secret_test_" + secret[:63] + "g",
	} {
		if _, err := keys.ValidateKey(t.Context(), raw); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("%s: got %v, want ErrInvalidKey without a lookup", name, err)
		}
	}
	for _, raw := range []string{"hc_secret_live_" + secret, "hc_ingest_test_" + secret} {
		if _, err := keys.ValidateKey(t.Context(), raw); err == nil || errors.Is(err, ErrInvalidKey) {
			t.Errorf("%s…: got %v, want the lookup's outage error", raw[:15], err)
		}
	}
}
