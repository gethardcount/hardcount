package subscription

import (
	"context"
	"errors"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
)

// downSettings fails every read, as a settings DB blip would.
type downSettings struct{}

func (downSettings) Get(_ context.Context, _ string) (domain.TenantSettings, error) {
	return domain.TenantSettings{}, errors.New("settings read: connection reset")
}

// The service stores the period boundaries and anchor day every later close
// bills from, in the tenant zone. A failed settings read must refuse the
// write, not store UTC-anchored boundaries (P24).

func TestMovePlan_TimezoneUnreadableFailsWithNothingWritten(t *testing.T) {
	store := newMemStore()
	svc := newPlanSvc(store, nil)
	svc.SetSettingsReader(downSettings{})

	if _, err := svc.MovePlan(context.Background(), "t1", "cus_1", "pln_1"); err == nil {
		t.Fatal("MovePlan succeeded with unreadable settings; want an error")
	}
	if n := len(store.subs); n != 0 {
		t.Errorf("subscriptions written: got %d, want 0", n)
	}
}
