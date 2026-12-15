package tenant

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// DeleteProject must cancel billing first and FAIL CLOSED: if the
// subscription can't be canceled, it aborts before tearing anything down,
// so a live Mollie subscription is never orphaned by the FK cascade. The
// cancel runs before any pool use (the upgrade check is replaced), so this
// needs no database.
func TestDeleteProject_CancelFailsClosed(t *testing.T) {
	svc := &TenantService{
		upgradeInProgress: func(context.Context, string) (bool, error) { return false, nil },
	}
	called := false
	svc.SetSubscriptionCanceller(func(ctx context.Context, projectID string) error {
		called = true
		if projectID != "proj-1" {
			t.Fatalf("canceller got project %q, want proj-1", projectID)
		}
		return errors.New("mollie unavailable")
	})

	err := svc.DeleteProject(context.Background(), "proj-1")
	if !called {
		t.Fatal("subscription canceller was not called")
	}
	if err == nil || !strings.Contains(err.Error(), "cancel subscription before delete") {
		t.Fatalf("want cancel-fail-closed error, got %v", err)
	}
}

// A delete during an upgrade onto a database of the project's own is
// refused before anything happens, billing included: cancelling the
// subscription and then refusing would leave a project without billing.
func TestDeleteProject_RefusedDuringUpgrade(t *testing.T) {
	cancelled := false
	svc := &TenantService{
		upgradeInProgress: func(_ context.Context, id string) (bool, error) {
			if id != "proj-1" {
				t.Fatalf("upgrade check got project %q, want proj-1", id)
			}
			return true, nil
		},
	}
	svc.SetSubscriptionCanceller(func(context.Context, string) error {
		cancelled = true
		return nil
	})
	if err := svc.DeleteProject(context.Background(), "proj-1"); !errors.Is(err, ErrProjectUpgrading) {
		t.Fatalf("want ErrProjectUpgrading, got %v", err)
	}
	if cancelled {
		t.Fatal("subscription was cancelled for a delete that was refused")
	}
}

// A failed upgrade check fails closed: no delete, no billing change.
func TestDeleteProject_UpgradeCheckFailsClosed(t *testing.T) {
	cancelled := false
	svc := &TenantService{
		upgradeInProgress: func(context.Context, string) (bool, error) {
			return false, errors.New("pool down")
		},
	}
	svc.SetSubscriptionCanceller(func(context.Context, string) error {
		cancelled = true
		return nil
	})
	err := svc.DeleteProject(context.Background(), "proj-1")
	if err == nil || !strings.Contains(err.Error(), "check upgrades before delete") {
		t.Fatalf("want upgrade-check error, got %v", err)
	}
	if cancelled {
		t.Fatal("subscription was cancelled although the upgrade check failed")
	}
}
