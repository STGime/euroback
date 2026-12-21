package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

// PRO_PLUS_UPGRADE_ENABLED=allowlist: only accounts with pro_plus_access
// can quote or start the upgrade, whatever the Pro+ checkout's own mode.
func TestUpgradeAllowlist(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	_ = fake
	svc := NewService(pool, client, Config{
		ConsoleBaseURL: "https://console.test", WebhookBaseURL: "https://api.test",
		ProPlusCheckoutEnabled: true, ProPlusUpgradeEnabled: true, ProPlusUpgradeAllowlistOnly: true,
	}, true).WithUpgrades(&stubUpgrades{})
	fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)

	if _, err := svc.QuoteUpgrade(ctx, fx.owner, fx.projectID); !errors.Is(err, ErrProPlusAccessRequired) {
		t.Fatalf("without pro_plus_access: err = %v, want ErrProPlusAccessRequired", err)
	}
	if _, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID); !errors.Is(err, ErrProPlusAccessRequired) {
		t.Errorf("checkout without pro_plus_access: err = %v, want ErrProPlusAccessRequired", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE platform_users SET pro_plus_access = true WHERE id = $1`, fx.owner); err != nil {
		t.Fatal(err)
	}
	q, err := svc.QuoteUpgrade(ctx, fx.owner, fx.projectID)
	if err != nil || !q.CanUpgrade {
		t.Fatalf("with pro_plus_access: %+v, %v; want a quote that can upgrade", q, err)
	}
	if _, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID); err != nil {
		t.Errorf("checkout with pro_plus_access: %v", err)
	}
}
