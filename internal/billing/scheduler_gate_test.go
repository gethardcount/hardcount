package billing

import (
	"time"

	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/leader"
)

// roleGate is a leader.Gate double that leads exactly the roles in lead and
// counts Lead calls per role, so a test can see which roles the scheduler
// polls.
type roleGate struct {
	lead  map[leader.Role]bool
	mu    sync.Mutex
	calls map[leader.Role]int
}

func newRoleGate(lead ...leader.Role) *roleGate {
	g := &roleGate{lead: map[leader.Role]bool{}, calls: map[leader.Role]int{}}
	for _, r := range lead {
		g.lead[r] = true
	}
	return g
}

func (g *roleGate) Lead(ctx context.Context, role leader.Role, _ time.Duration, work func(context.Context)) (bool, error) {
	g.mu.Lock()
	g.calls[role]++
	led := g.lead[role]
	g.mu.Unlock()
	if !led {
		return false, nil
	}
	work(ctx)
	return true, nil
}

func (g *roleGate) callsFor(role leader.Role) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[role]
}

func waitFor(t *testing.T, cond func() bool, within time.Duration, msg string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !cond() {
		t.Fatal(msg)
	}
}

// TestScheduler_Start_RefusesWithoutGate: an ungated scheduler at N>=2 is a
// double-billing machine, so Start returns at once instead of defaulting to
// "always lead". Mutation check: make nil gate mean AlwaysLead → the loop
// polls and fails.
func TestScheduler_Start_RefusesWithoutGate(t *testing.T) {
	t.Parallel()
	var polls atomic.Int32
	s := &Scheduler{engine: &Engine{}, batch: 1, interval: time.Millisecond}
	s.SetOnRun(func() { polls.Add(1) })
	done := make(chan struct{})
	go func() { s.Start(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Start without a gate kept running")
	}
	if got := polls.Load(); got != 0 {
		t.Fatalf("the ungated loop polled %d times", got)
	}
}

// TestScheduler_Start_FollowerPollsBillingAndStaysLive: a replica that never
// leads asks for the billing role, and only that role, on every poll, and
// still stamps onRun, because /health/ready means "this replica's loop is
// alive", not "this replica is the leader" (a healthy follower must not read
// as a stalled scheduler).
func TestScheduler_Start_FollowerPollsBillingAndStaysLive(t *testing.T) {
	t.Parallel()
	gate := newRoleGate()
	var polls atomic.Int32
	s := &Scheduler{engine: &Engine{}, batch: 1, interval: 2 * time.Millisecond}
	s.SetGate(gate)
	s.SetOnRun(func() { polls.Add(1) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Start(ctx)
	waitFor(t, func() bool { return polls.Load() >= 5 }, time.Second, "follower stopped stamping liveness")
	if gate.callsFor(leader.RoleBilling) < 2 {
		t.Fatal("the billing role was never polled")
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.calls) != 1 {
		t.Fatalf("roles polled %v, want only billing", gate.calls)
	}
}

// TestScheduler_Start_GateErrorKeepsTheLoop: DB down at the gate skips the
// poll and keeps the loop alive.
func TestScheduler_Start_GateErrorKeepsTheLoop(t *testing.T) {
	t.Parallel()
	var polls atomic.Int32
	s := &Scheduler{engine: &Engine{}, batch: 1, interval: 2 * time.Millisecond}
	s.SetGate(leader.ErrGate{Err: errors.New("db down")})
	s.SetOnRun(func() { polls.Add(1) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Start(ctx)
	waitFor(t, func() bool { return polls.Load() >= 5 }, time.Second, "loop died on gate error")
}
