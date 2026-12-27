package leader

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestLease_ConstantsLeaveNoElectionGap checks that a running holder that
// cannot renew stops before a successor can start. It stops AbandonAfter
// after its last acknowledged renew, plus at most one StatementTimeout for a
// statement already issued; a successor can start LeaseTTL after that same
// renew. A frozen process is the exception (see the package comment).
func TestLease_ConstantsLeaveNoElectionGap(t *testing.T) {
	if AbandonAfter+StatementTimeout >= LeaseTTL {
		t.Fatalf("AbandonAfter (%v) + StatementTimeout (%v) must be < LeaseTTL (%v)", AbandonAfter, StatementTimeout, LeaseTTL)
	}
	if HeartbeatEvery*2 > AbandonAfter {
		t.Fatalf("AbandonAfter (%v) must tolerate two missed beats at HeartbeatEvery (%v)", AbandonAfter, HeartbeatEvery)
	}
	if MaxPoll > LeaseTTL {
		t.Fatalf("MaxPoll (%v) must not exceed LeaseTTL (%v)", MaxPoll, LeaseTTL)
	}
}

func TestDoubles(t *testing.T) {
	ran := false
	led, err := AlwaysLead{}.Lead(context.Background(), RoleWebhookOutbox, time.Minute, func(context.Context) {
		ran = true
	})
	if !led || err != nil || !ran {
		t.Fatalf("AlwaysLead: led=%v err=%v ran=%v", led, err, ran)
	}
	led, err = NeverLead{}.Lead(context.Background(), RoleWebhookOutbox, time.Minute, func(context.Context) { t.Error("NeverLead ran work") })
	if led || err != nil {
		t.Fatalf("NeverLead: led=%v err=%v", led, err)
	}
	want := errors.New("boom")
	if _, err := (ErrGate{Err: want}).Lead(context.Background(), RoleWebhookOutbox, time.Minute, nil); !errors.Is(err, want) {
		t.Fatalf("ErrGate: %v", err)
	}
}

func TestHolderID_Shape(t *testing.T) {
	a, b := holderID(), holderID()
	if a == b {
		t.Fatalf("holder ids must differ per mint: %s", a)
	}
}
