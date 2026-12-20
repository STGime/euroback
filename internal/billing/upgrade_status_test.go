package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUpgradeStatus(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	stub := &stubUpgrades{}
	svc, fake := upgradeService(t, pool, stub)
	fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)

	phase := func() (string, string) {
		t.Helper()
		st, err := svc.UpgradeStatusFor(ctx, fx.owner, fx.projectID)
		if err != nil {
			t.Fatal(err)
		}
		return st.Phase, st.Step
	}
	if p, _ := phase(); p != "none" {
		t.Fatalf("before any checkout: %s, want none", p)
	}
	if _, err := svc.UpgradeStatusFor(ctx, "00000000-0000-0000-0000-000000000000", fx.projectID); !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("another account: err = %v, want ErrProjectNotFound", err)
	}

	res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := phase(); p != "awaiting_payment" {
		t.Errorf("checkout open: %s, want awaiting_payment", p)
	}
	var payID string
	_ = pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID)
	setUpgradePayment(fake, fx, res.CheckoutID, payID, res.AmountCents, nil)
	if err := svc.processPaymentWebhook(ctx, payID); err != nil {
		t.Fatal(err)
	}
	stub.state = "copying"
	if p, s := phase(); p != "moving" || s != "copying" {
		t.Errorf("during the copy: %s/%s, want moving/copying", p, s)
	}
	cutover(t, pool, res.CheckoutID, fx.projectID, false)
	if p, _ := phase(); p != "finishing" {
		t.Errorf("after cutover: %s, want finishing", p)
	}
	svc.RunUpgradeBillingSweep(ctx)
	if p, _ := phase(); p != "done" {
		t.Errorf("after the swap: %s, want done", p)
	}
	// An agreed rollback (ops): moving back, then moved back (refunded).
	if err := rollBack(t, pool, res.CheckoutID, fx.projectID, "pro", false); err != nil {
		t.Fatal(err)
	}
	if p, _ := phase(); p != "moving_back" {
		t.Errorf("rollback running: %s, want moving_back", p)
	}
	svc.RunUpgradeBillingSweep(ctx)
	if p, _ := phase(); p != "moved_back" {
		t.Errorf("rolled back: %s, want moved_back", p)
	}
	// Backdate past the touch trigger (test superuser only).
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Skipf("can't skip triggers: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE public.upgrade_checkouts SET updated_at = now() - interval '8 days' WHERE id = $1`, res.CheckoutID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := phase(); p != "none" {
		t.Errorf("a week later: %s, want none", p)
	}
}

// Each checkout state (with and without a payment) shows the right phase.
func TestUpgradeStatus_States(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	stub := &stubUpgrades{}
	svc, _ := upgradeService(t, pool, stub)
	fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
	var id string
	if err := pool.QueryRow(ctx,
		`INSERT INTO public.upgrade_checkouts (project_id, owner_id, from_plan, to_plan, pro_subscription_id, price_cents, amount_cents, state)
		 VALUES ($1, $2, 'pro', 'pro_plus', $3, 5900, 5900, 'open') RETURNING id`, fx.projectID, fx.owner, fx.proSubID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		state, upgrade string
		payment        bool
		want           string
	}{
		{"open", "", false, "none"},
		{"expired", "", false, "none"},
		{"expired", "", true, "payment_failed"},
		{"upgrading", "live", true, "finishing"},
		{"upgrading", "failed", true, "refunding"},
		{"upgrading", "rolling_back", true, "moving_back"},
		{"refund_pending", "", true, "refunding"},
		{"refunded", "", true, "refunded"},
		{"reversed", "", true, "none"},
	}
	for _, c := range cases {
		pay := any(nil)
		if c.payment {
			pay = "tr_status_" + id
		}
		if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = $2, mollie_payment_id = $3 WHERE id = $1`, id, c.state, pay); err != nil {
			t.Fatal(err)
		}
		stub.state = c.upgrade
		st, err := svc.UpgradeStatusFor(ctx, fx.owner, fx.projectID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Phase != c.want {
			t.Errorf("%s / upgrade %q / payment %v: %s, want %s", c.state, c.upgrade, c.payment, st.Phase, c.want)
		}
	}
}
