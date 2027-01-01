package customer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

// costDashboardTokenPrefix tells this token from an API key, also in a log.
const costDashboardTokenPrefix = "hc_pcd_"

// NewCostDashboardToken returns a new random token for a customer's cost page.
// Whoever has it can open the page.
func NewCostDashboardToken() string {
	var raw [32]byte
	rand.Read(raw[:])
	return costDashboardTokenPrefix + hex.EncodeToString(raw[:])
}

// HashCostDashboardToken returns the hash that is stored and looked up instead
// of the token. A plain SHA-256 is enough, because the token is 32 random
// bytes and cannot be guessed. Whoever reads the database then still cannot
// open a page.
//
// The token itself is not stored, not even encrypted, because nothing reads it
// again.
//
// It must give the same result as the SQL of migration 0172,
// encode(sha256(cost_dashboard_token::bytea),'hex').
// TestHashCostDashboardToken_MatchesSQLBackfill checks that.
func HashCostDashboardToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}
