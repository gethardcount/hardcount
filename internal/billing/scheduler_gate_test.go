package billing

import (
	"time"

	"context"
	"sync"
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
	s := &Scheduler{engine: &Engine{}, batch: 1, interval: time.Millisecond}
	done := make(chan struct{})
	go func() { s.Start(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Start without a gate kept running")
	}
}

// TestScheduler_Start_FollowerPollsOnlyBilling: a replica that never leads
// asks for the billing role, and only that role, on every poll.
func TestScheduler_Start_FollowerPollsOnlyBilling(t *testing.T) {
	t.Parallel()
	gate := newRoleGate()
	s := &Scheduler{engine: &Engine{}, batch: 1, interval: 2 * time.Millisecond}
	s.SetGate(gate)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Start(ctx)
	waitFor(t, func() bool { return gate.callsFor(leader.RoleBilling) >= 5 }, time.Second, "the follower stopped polling")
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.calls) != 1 {
		t.Fatalf("roles polled %v, want only billing", gate.calls)
	}
}
