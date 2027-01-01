package migrate

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// LockTimeoutEnv is the setting for how long a migration waits for a table
// lock. While it waits, every other query on the table waits behind it.
// Without a limit, one long transaction would make the table unusable.
const LockTimeoutEnv = "MIGRATION_LOCK_TIMEOUT"

// DefaultLockTimeout is how long a migration waits for a lock when
// LockTimeoutEnv is unset. It is long enough to get past ordinary short
// transactions, and short enough that queued app queries recover quickly.
const DefaultLockTimeout = 5 * time.Second

// lockTimeout reads LockTimeoutEnv. "0" means no limit (Postgres'
// default), for an operator who has chosen to wait.
func lockTimeout() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(LockTimeoutEnv))
	if raw == "" {
		return DefaultLockTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if raw == "0" {
		d, err = 0, nil
	}
	if err != nil || d < 0 || (d > 0 && d < time.Millisecond) {
		return 0, fmt.Errorf("%s=%q: want a duration such as 5s, 30s or 2m, or 0 for no limit", LockTimeoutEnv, raw)
	}
	return d, nil
}
