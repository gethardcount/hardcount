package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// A key is a type prefix, hc_{type}_{mode}_, then secretBytes random bytes in
// lowercase hex. Its row stores the key's hash (hashKey), never the key, and
// is found by that hash. It also stores the key's display prefix, the type
// prefix and the first displayHexLen hex characters, as key_prefix, so an
// operator can tell keys apart; api_keys_prefix_shape_check states its shape.
// In hc_secret_live_3f9a…, hc_secret_live_ is the type prefix; with the next
// displayHexLen characters it is the display prefix.
const (
	secretBytes   = 32
	displayHexLen = 12
)

// typePrefix returns a key's type prefix, "hc_{type}_{mode}_": hc_secret_live_,
// hc_ingest_test_ and so on. The visible mode lets an operator spot a test
// key in a production config.
func typePrefix(kt KeyType, livemode bool) string {
	return "hc_" + string(kt) + "_" + domain.ModeName(livemode) + "_"
}

// typePrefixes are the type prefixes a key can have: each key type, live and
// test.
var typePrefixes = func() []string {
	var ps []string
	for _, kt := range keyTypes {
		ps = append(ps, typePrefix(kt, true), typePrefix(kt, false))
	}
	return ps
}()

// displayPrefix returns the display prefix of raw, or false when raw is not a
// key: one of typePrefixes, then exactly 2*secretBytes lowercase hex
// characters.
func displayPrefix(raw string) (string, bool) {
	for _, p := range typePrefixes {
		secret, ok := strings.CutPrefix(raw, p)
		if !ok {
			continue
		}
		if len(secret) != 2*secretBytes || strings.Trim(secret, "0123456789abcdef") != "" {
			return "", false
		}
		return p + secret[:displayHexLen], true
	}
	return "", false
}

// mintKey returns a new raw key of kt in mode livemode, its display prefix,
// and its hash.
func mintKey(kt KeyType, livemode bool) (raw, display, hash string) {
	secret := make([]byte, secretBytes)
	rand.Read(secret)
	secretHex := hex.EncodeToString(secret)
	p := typePrefix(kt, livemode)
	raw = p + secretHex
	return raw, p + secretHex[:displayHexLen], hashKey(raw)
}

// hashKey returns hex(SHA-256(raw)), the hash a key's row stores and is found
// by. One round of a fast hash with no salt is enough: a key is secretBytes
// random bytes, not a password, so there is nothing to guess and no two keys
// share a hash.
func hashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
