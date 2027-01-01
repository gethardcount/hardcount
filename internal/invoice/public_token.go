package invoice

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

// PublicTokenPrefix starts every token of a hosted invoice page.
const PublicTokenPrefix = "hc_pinv_"

// GeneratePublicToken makes a random 256-bit token for the hosted invoice
// page. Whoever has the token can open the page, so it must not be guessable.
// It does not say live or test mode, because the invoice does.
func GeneratePublicToken() string {
	buf := make([]byte, 32)
	rand.Read(buf)
	return PublicTokenPrefix + hex.EncodeToString(buf)
}

// HashPublicToken returns the hash by which an invoice is found from its
// token. The database then need not hold the token in a readable form. A plain
// SHA-256 is enough, because a random 256-bit token cannot be guessed from it.
// Migration 0107 hashed the older tokens the same way in SQL, so the two must
// match.
func HashPublicToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}
