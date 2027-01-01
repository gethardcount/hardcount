// Package leader lets one copy of the server at a time run a background job,
// such as billing (ADR-114). Each such role has a row in leader_leases. A copy
// takes the role's lease for one run and renews it while the run goes on (the
// heartbeat). If it loses the lease, the work is cancelled. An operator can
// pause a role. Each lease has a token that rises every time, so a copy can
// tell whether the lease is still its own.
//
// The lease decides when a job runs, not who may write. A process that was
// frozen can go on for a moment beside the next one. So each job's own writes
// must be safe when two run at once.
//
// A Postgres session lock would not do. It lives as long as its connection,
// which can outlast the machine, and it does not work behind a pooler.
//
// Times are compared only on the database's clock, and durations only on the
// process's own. The two are never mixed.
package leader

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"
)

// Role is a background job that one copy at a time may run. The database
// allows only these (TestLease_RolesMatchCheckConstraint).
type Role string

const (
	RoleBilling         Role = "billing"
	RoleWebhookOutbox   Role = "webhook_outbox"
	RoleEmailOutbox     Role = "email_outbox"
	RoleWebhookDelivery Role = "webhook_delivery"
	RoleCreditWarning   Role = "credit_warning"
)

// Roles are all the roles.
var Roles = []Role{RoleBilling, RoleWebhookOutbox, RoleEmailOutbox, RoleWebhookDelivery, RoleCreditWarning}

// The times of a lease are fixed here and not settings, because a wrong one
// would let two copies run a job at once without an error. AbandonAfter +
// StatementTimeout must be less than LeaseTTL, so that a copy that gives up
// has stopped before another can start
// (TestLease_ConstantsLeaveNoElectionGap).
const (
	// LeaseTTL is how long a lease lasts without being renewed.
	LeaseTTL = 10 * time.Second
	// HeartbeatEvery is how often a running job renews its lease.
	HeartbeatEvery = 3 * time.Second
	// StatementTimeout is the time limit of each statement on a lease.
	StatementTimeout = 2 * time.Second
	// AbandonAfter is how long a job goes on without a successful renewal
	// before it stops itself. It counts from when the last successful one was
	// sent.
	AbandonAfter = 6 * time.Second
	// MaxPoll is the longest time between two attempts to take a role. If a
	// copy dies, another takes over within LeaseTTL + MaxPoll.
	MaxPoll = 5 * time.Second
	// interruptedCooldown is how long a role waits after a run that lost its
	// lease, or the role's interval if that is shorter. Otherwise a slow
	// database would make an hourly job start every few seconds. A shutdown
	// causes no wait. A panic causes a wait of one interval (sqlRelease).
	interruptedCooldown = 60 * time.Second
)

var (
	// ErrLeaseLost is the cause when a run is cancelled because its lease was
	// taken over, paused or released, or could not be renewed in time.
	ErrLeaseLost = errors.New("leader: lease lost")
)

// Gate decides whether this copy may run a job now. *Manager implements it.
type Gate interface {
	// Lead runs work if this copy gets the role's lease. It returns false, nil
	// when the role is not due, is paused or runs elsewhere, and the caller
	// asks again later. work's ctx is cancelled with ErrLeaseLost if the lease
	// is lost.
	//
	// Lead releases the lease after work, even after a shutdown. If work
	// panics, the run counts as not completed, and the panic goes on to the
	// caller, who must recover it.
	Lead(ctx context.Context, role Role, interval time.Duration, work func(ctx context.Context)) (led bool, err error)
}

// holderID returns a name for this process: hostname:pid:8hex. The random part
// makes it unique, because containers can share a host name and a process ID.
// It is only shown, never compared.
func holderID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s:%d:%s", host, os.Getpid(), hex.EncodeToString(b[:]))
}
