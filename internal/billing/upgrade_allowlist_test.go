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
	_, client := newFakeMollie(t)
	svc := NewService(pool, client, Config{
		ConsoleBaseURL: "https://console.test", WebhookBaseURL: "https://api.test",
		ProPlusCheckoutEnabled: true, ProPlusUpgradeEnabled: true, ProPlusUpgradeAllowlistOnly: true,
	}, true).WithUpgrades(&stubUpgrades{})
	fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)

	if _, err := svc.QuoteUpgrade(ctx, fx.owner, fx.projectID); !errors.Is(err, ErrProPlusAccessRequired) {
		t.Fatalf("without pro_plus_access: err = %v, want ErrProPlusAccessRequired", err)
	}
	// The console's billing config field asks the same gate.
	if err := svc.upgradeCheckoutOpen(ctx, fx.owner); !errors.Is(err, ErrProPlusAccessRequired) {
		t.Errorf("pro_plus_upgrade gate without access: err = %v", err)
	}
	// Fail closed on a bad id (lookup can't match).
	if err := svc.upgradeCheckoutOpen(ctx, ""); !errors.Is(err, ErrProPlusAccessRequired) {
		t.Errorf("empty user: err = %v, want ErrProPlusAccessRequired", err)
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
	if err := svc.upgradeCheckoutOpen(ctx, fx.owner); err != nil {
		t.Errorf("pro_plus_upgrade gate with access: %v", err)
	}
	// The flag in "true" mode: open whatever pro_plus_access says.
	open := NewService(pool, client, Config{
		ConsoleBaseURL: "https://console.test", WebhookBaseURL: "https://api.test",
		ProPlusCheckoutEnabled: true, ProPlusUpgradeEnabled: true,
	}, true).WithUpgrades(&stubUpgrades{})
	if _, err := pool.Exec(ctx, `UPDATE platform_users SET pro_plus_access = false WHERE id = $1`, fx.owner); err != nil {
		t.Fatal(err)
	}
	if err := open.upgradeCheckoutOpen(ctx, fx.owner); err != nil {
		t.Errorf("flag true, no access: %v; want open", err)
	}
}
