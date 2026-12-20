package billing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// rollBack runs the billing half of the rollback worker's transaction (on
// the given pool, as eurobase_migrator when asMigrator), with the plan going
// back as the worker does.
func rollBack(t *testing.T, pool *pgxpool.Pool, checkoutID, projectID, fromPlan string, asMigrator bool) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if asMigrator {
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE eurobase_migrator`); err != nil {
			t.Fatal(err)
		}
	}
	if err := LockUpgradeCheckout(ctx, tx, checkoutID); err != nil {
		return err
	}
	if err := SwapBackAtRollback(ctx, tx, checkoutID, projectID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE public.projects SET plan = $2 WHERE id = $1`, projectID, fromPlan); err != nil {
		t.Fatal(err)
	}
	return tx.Commit(ctx)
}

type rollbackView struct {
	checkoutState, proPlusStatus, invoiceStatus string
	restoredID, restoredStatus, restoredMollie  string
	restoredCanceled                            bool
	restoredPrice                               int
	restoredNext                                *time.Time
	refundedCents                               int
}

func readRollback(t *testing.T, pool *pgxpool.Pool, checkoutID string) rollbackView {
	t.Helper()
	var v rollbackView
	var rID, rStatus, rMollie *string
	var rCanceled *bool
	var rPrice, refunded *int
	if err := pool.QueryRow(context.Background(),
		`SELECT c.state, pp.status, i.status, r.id::text, r.status, r.mollie_subscription_id, r.canceled_at IS NOT NULL,
		        r.price_cents, r.next_charge_at, c.refunded_cents
		   FROM public.upgrade_checkouts c
		   JOIN public.subscriptions pp ON pp.id = c.pro_plus_subscription_id
		   JOIN public.invoices i ON i.id = c.invoice_id
		   LEFT JOIN public.subscriptions r ON r.id = c.restored_pro_subscription_id
		  WHERE c.id = $1`, checkoutID).
		Scan(&v.checkoutState, &v.proPlusStatus, &v.invoiceStatus, &rID, &rStatus, &rMollie, &rCanceled, &rPrice, &v.restoredNext, &refunded); err != nil {
		t.Fatal(err)
	}
	v.restoredID, v.restoredStatus, v.restoredMollie = strOr(rID, ""), strOr(rStatus, ""), strOr(rMollie, "")
	if rCanceled != nil {
		v.restoredCanceled = *rCanceled
	}
	if rPrice != nil {
		v.restoredPrice = *rPrice
	}
	if refunded != nil {
		v.refundedCents = *refunded
	}
	return v
}

// movedUpgrade: a Pro (or Free) project paid, moved and swapped (checkout
// done, Pro+ started at Mollie).
func movedUpgrade(t *testing.T, svc *Service, fake *fakeMollie, fx *upgradeFixture) (checkoutID, payID string) {
	t.Helper()
	ctx := context.Background()
	if fx.proSubID != "" {
		checkoutID, payID = paidUpgrade(t, svc, fake, fx, nil)
	} else {
		res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
		if err != nil {
			t.Fatal(err)
		}
		checkoutID = res.CheckoutID
		_ = fx.pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, checkoutID).Scan(&payID)
		setUpgradePayment(fake, fx, checkoutID, payID, res.AmountCents, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
	}
	cutover(t, fx.pool, checkoutID, fx.projectID, false)
	svc.RunUpgradeBillingSweep(ctx)
	if state, _, _ := fx.checkout(t, checkoutID); state != "done" {
		t.Fatalf("after the swap: %s, want done", state)
	}
	return checkoutID, payID
}

func TestUpgradeRollback_Billing(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()

	t.Run("from Pro: Pro+ stopped, Pro restored on its old renewal date, the payment refunded in full", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		// Pro renews during the move: the old row's next charge moves on a
		// month (the renewal is refunded by the swap).
		var oldNext time.Time
		if err := pool.QueryRow(ctx, `SELECT pro_period_end FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&oldNext); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE public.subscriptions SET next_charge_at = next_charge_at + interval '1 month' WHERE id = $1`, fx.proSubID); err != nil {
			t.Fatal(err)
		}
		renewal := "tr_rb_renew_" + fx.projectID
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.invoices (project_id, subscription_id, mollie_payment_id, amount_cents, status, paid_at,
			     period_start, period_end, billed_to_user_id)
			 SELECT $1, $2, $3, 2500, 'paid', now(), c.pro_period_end, c.pro_period_end + interval '1 month', $4
			   FROM public.upgrade_checkouts c WHERE c.id = $5`, fx.projectID, fx.proSubID, renewal, fx.owner, id); err != nil {
			t.Fatal(err)
		}
		fake.setPayment(renewal, map[string]any{"status": "paid", "sequenceType": "recurring",
			"amount": map[string]any{"value": "25.00", "currency": "EUR"}})
		cutover(t, pool, id, fx.projectID, false)
		svc.RunUpgradeBillingSweep(ctx)
		var amount int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&amount)
		canceledBefore, createdBefore := len(fake.canceledSubs), len(fake.createdSubs)

		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatalf("swap back: %v", err)
		}
		v := readRollback(t, pool, id)
		if v.checkoutState != "rollback_pending" || v.proPlusStatus != "canceled" || v.restoredStatus != "active" ||
			v.restoredCanceled || v.restoredPrice != 2500 || v.restoredNext == nil || !v.restoredNext.Equal(oldNext) {
			t.Fatalf("after the swap back: %+v; want rollback_pending, Pro+ canceled, Pro active at €25 renewing %v", v, oldNext)
		}
		// A retried rollback transaction changes nothing.
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatalf("retried swap back: %v", err)
		}
		if again := readRollback(t, pool, id); again.restoredID != v.restoredID {
			t.Fatalf("retry restored another Pro row")
		}

		svc.RunUpgradeBillingSweep(ctx)
		v = readRollback(t, pool, id)
		if v.checkoutState != "rolled_back" || v.restoredMollie == "" || v.invoiceStatus != "refunded" || v.refundedCents != amount {
			t.Fatalf("after the sweep: %+v; want rolled_back, Pro started, %d refunded", v, amount)
		}
		if got := fake.canceledSubs[canceledBefore:]; len(got) != 1 || got[0] != "sub_new" {
			t.Errorf("Mollie cancels = %v, want the Pro+ subscription", got)
		}
		created := fake.createdSubs[createdBefore:]
		if len(created) != 1 {
			t.Fatalf("Mollie subscriptions created = %d, want the restored Pro", len(created))
		}
		amt, _ := created[0]["amount"].(map[string]any)
		meta, _ := created[0]["metadata"].(map[string]any)
		if amt["value"] != "25.00" || created[0]["startDate"] != mollieDate(oldNext) || meta["plan_code"] != "pro" || meta["subscription_id"] != v.restoredID {
			t.Errorf("restored Pro = %v; want €25 from the old renewal date %s", created[0], mollieDate(oldNext))
		}
		if len(fake.refunded) != 2 || fake.refunded[0] != renewal || fake.refunded[1] != payID {
			t.Errorf("refunds = %v, want the renewal during the move, then the upgrade payment once", fake.refunded)
		}
		svc.RunUpgradeBillingSweep(ctx)
		if len(fake.refunded) != 2 || len(fake.createdSubs) != createdBefore+1 {
			t.Errorf("second sweep did more: refunds %v, created %d", fake.refunded, len(fake.createdSubs))
		}
		// Settled: the project isn't busy any more.
		if err := svc.CheckTransferable(ctx, fx.projectID); errors.Is(err, ErrProjectUpgrading) {
			t.Error("still busy after the rollback")
		}
	})

	t.Run("Pro+ cancelled by the owner: Pro comes back cancelled at period end, not started at Mollie", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := movedUpgrade(t, svc, fake, fx)
		if _, err := pool.Exec(ctx, `UPDATE public.subscriptions SET canceled_at = now()
		     WHERE id = (SELECT pro_plus_subscription_id FROM public.upgrade_checkouts WHERE id = $1)`, id); err != nil {
			t.Fatal(err)
		}
		createdBefore := len(fake.createdSubs)
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		svc.RunUpgradeBillingSweep(ctx)
		v := readRollback(t, pool, id)
		if v.checkoutState != "rolled_back" || !v.restoredCanceled || v.restoredMollie != "" || len(fake.createdSubs) != createdBefore {
			t.Errorf("%+v, created %d; want rolled_back, Pro cancelled at period end, nothing started", v, len(fake.createdSubs)-createdBefore)
		}
	})

	t.Run("charged back before the rollback: no refund, the restored Pro ends at its renewal date", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := movedUpgrade(t, svc, fake, fx)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		value := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"amountChargedBack": map[string]any{"value": value, "currency": "EUR"}})
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		createdBefore := len(fake.createdSubs)
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		svc.RunUpgradeBillingSweep(ctx)
		v := readRollback(t, pool, id)
		if v.checkoutState != "reversed" || v.restoredStatus != "active" || !v.restoredCanceled || v.invoiceStatus != "charged_back" || v.refundedCents != 0 {
			t.Errorf("%+v; want reversed, Pro active until its renewal date (cancelled), invoice charged back, nothing refunded", v)
		}
		if len(fake.refunded) != 0 || len(fake.createdSubs) != createdBefore {
			t.Errorf("refunds %v, created %d; want none", fake.refunded, len(fake.createdSubs)-createdBefore)
		}
		// The dispute is won: the invoice is paid again (ops told to refund).
		setUpgradePayment(fake, fx, id, payID, cents, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if v := readRollback(t, pool, id); v.invoiceStatus != "paid" {
			t.Errorf("after the reversal: invoice %s, want paid", v.invoiceStatus)
		}
	})

	t.Run("partly charged back: no refund, Pro ends at its renewal date", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := movedUpgrade(t, svc, fake, fx)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"amountChargedBack": map[string]any{"value": "10.00", "currency": "EUR"}})
		createdBefore := len(fake.createdSubs)
		svc.RunUpgradeBillingSweep(ctx)
		v := readRollback(t, pool, id)
		if v.checkoutState != "reversed" || !v.restoredCanceled || len(fake.refunded) != 0 || len(fake.createdSubs) != createdBefore {
			t.Errorf("%+v, refunds %v; want reversed, Pro ending, no refund, nothing started", v, fake.refunded)
		}
	})

	t.Run("Pro can't be restarted at Mollie yet: the refund goes out anyway", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := movedUpgrade(t, svc, fake, fx)
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		fake.failCreateSub = true
		svc.RunUpgradeBillingSweep(ctx)
		v := readRollback(t, pool, id)
		if v.checkoutState != "rollback_pending" || v.invoiceStatus != "refunded" || len(fake.refunded) != 1 || fake.refunded[0] != payID {
			t.Fatalf("after a failed restore: %+v, refunds %v; want refunded, still rollback_pending", v, fake.refunded)
		}
		fake.failCreateSub = false
		svc.RunUpgradeBillingSweep(ctx)
		v = readRollback(t, pool, id)
		if v.checkoutState != "rolled_back" || v.restoredMollie == "" || len(fake.refunded) != 1 {
			t.Errorf("after the retry: %+v, refunds %v; want rolled_back, Pro started, refunded once", v, fake.refunded)
		}
	})

	t.Run("charged back after our refund: the owner keeps the restored Pro", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := movedUpgrade(t, svc, fake, fx)
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		fake.failCreateSub = true
		svc.RunUpgradeBillingSweep(ctx) // refunded, Pro not restarted yet
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		value := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{
			"amountRefunded":    map[string]any{"value": value, "currency": "EUR"},
			"amountChargedBack": map[string]any{"value": value, "currency": "EUR"}})
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		fake.failCreateSub = false
		svc.RunUpgradeBillingSweep(ctx)
		v := readRollback(t, pool, id)
		if v.checkoutState != "rolled_back" || v.restoredCanceled || v.restoredMollie == "" || len(fake.refunded) != 1 {
			t.Errorf("%+v, refunds %v; want rolled_back, Pro restarted, refunded once", v, fake.refunded)
		}
	})

	t.Run("Mollie refuses to restart Pro for a day: Pro ends at its renewal date", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := movedUpgrade(t, svc, fake, fx)
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		fake.failCreateSub = true
		svc.RunUpgradeBillingSweep(ctx)
		if v := readRollback(t, pool, id); v.checkoutState != "rollback_pending" {
			t.Fatalf("first failure: %s, want rollback_pending", v.checkoutState)
		}
		if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET refunded_at = now() - interval '25 hours' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		svc.RunUpgradeBillingSweep(ctx)
		if v := readRollback(t, pool, id); v.checkoutState != "rolled_back" || !v.restoredCanceled || v.restoredMollie != "" {
			t.Errorf("after a day: %+v; want rolled_back, Pro ending at its renewal date", v)
		}
	})

	t.Run("no mandate to restart Pro on: refunded, Pro ends at its renewal date", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := movedUpgrade(t, svc, fake, fx)
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"mandateId": ""})
		if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET mollie_mandate_id = NULL WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		createdBefore := len(fake.createdSubs)
		svc.RunUpgradeBillingSweep(ctx)
		v := readRollback(t, pool, id)
		if v.checkoutState != "rolled_back" || !v.restoredCanceled || v.invoiceStatus != "refunded" || len(fake.createdSubs) != createdBefore {
			t.Errorf("%+v; want rolled_back, refunded, Pro ending at its renewal date, nothing started", v)
		}
	})

	t.Run("from Free: Pro+ stopped and refunded, no Pro", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "free", 0)
		id, payID := movedUpgrade(t, svc, fake, fx)
		createdBefore := len(fake.createdSubs)
		if err := rollBack(t, pool, id, fx.projectID, "free", false); err != nil {
			t.Fatal(err)
		}
		svc.RunUpgradeBillingSweep(ctx)
		v := readRollback(t, pool, id)
		if v.checkoutState != "rolled_back" || v.restoredID != "" || v.proPlusStatus != "canceled" || len(fake.refunded) != 1 || fake.refunded[0] != payID {
			t.Errorf("%+v, refunds %v; want rolled_back, no Pro, the payment refunded", v, fake.refunded)
		}
		if len(fake.createdSubs) != createdBefore {
			t.Errorf("created %d subscriptions, want none", len(fake.createdSubs)-createdBefore)
		}
	})

	t.Run("refused while the swap hasn't finished, or after the owner changed", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false) // swap_pending
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); !errors.Is(err, ErrSwapRefused) {
			t.Errorf("swap_pending: err = %v, want ErrSwapRefused", err)
		}
		svc.RunUpgradeBillingSweep(ctx) // done
		var other string
		if err := pool.QueryRow(ctx, `INSERT INTO platform_users (email) VALUES ($1) RETURNING id`,
			fmt.Sprintf("rb-%d@eurobase.app", time.Now().UnixNano())).Scan(&other); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM platform_users WHERE id = $1`, other) })
		if _, err := pool.Exec(ctx, `UPDATE public.projects SET owner_id = $2 WHERE id = $1`, fx.projectID, other); err != nil {
			t.Fatal(err)
		}
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); !errors.Is(err, ErrSwapRefused) {
			t.Errorf("new owner: err = %v, want ErrSwapRefused", err)
		}
		_, _ = pool.Exec(ctx, `UPDATE public.projects SET owner_id = $2 WHERE id = $1`, fx.projectID, fx.owner)
		if v := readRollback(t, pool, id); v.checkoutState != "done" || v.proPlusStatus != "active" {
			t.Errorf("after refusals: %+v; want unchanged (done, Pro+ active)", v)
		}
	})
}

// The rollback billing with the production roles: the swap back on the
// developer pool as eurobase_migrator, the sweep on the gateway pool.
func TestUpgradeRollback_ProductionRoles(t *testing.T) {
	admin := handoverTestDB(t)
	ctx := context.Background()
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL not set")
	}
	gw, dev := rolePool(t, "eurobase_gateway"), rolePool(t, "eurobase_developer")
	fake, client := newFakeMollie(t)
	svc := NewService(gw, client, Config{ConsoleBaseURL: "https://console.test", WebhookBaseURL: "https://api.test",
		ProPlusCheckoutEnabled: true, ProPlusUpgradeEnabled: true}, true).WithUpgrades(&stubUpgrades{}).WithDeveloperPool(dev)
	fx := seedUpgrade(t, admin, "pro", 20*24*time.Hour)
	id, _ := paidUpgrade(t, svc, fake, fx, nil)
	cutover(t, dev, id, fx.projectID, true)
	svc.RunUpgradeBillingSweep(ctx)
	if err := rollBack(t, dev, id, fx.projectID, "pro", true); err != nil {
		t.Fatalf("swap back as the migrator: %v", err)
	}
	svc.RunUpgradeBillingSweep(ctx)
	if v := readRollback(t, admin, id); v.checkoutState != "rolled_back" || v.restoredStatus != "active" || v.restoredMollie == "" {
		t.Errorf("with production roles: %+v; want rolled_back, Pro restored and started", v)
	}
	// The chargeback path on the gateway pool.
	fx2 := seedUpgrade(t, admin, "pro", 20*24*time.Hour)
	id2, pay2 := paidUpgrade(t, svc, fake, fx2, nil)
	cutover(t, dev, id2, fx2.projectID, true)
	svc.RunUpgradeBillingSweep(ctx)
	if err := rollBack(t, dev, id2, fx2.projectID, "pro", true); err != nil {
		t.Fatal(err)
	}
	var cents int
	_ = admin.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id2).Scan(&cents)
	setUpgradePayment(fake, fx2, id2, pay2, cents, map[string]any{"amountChargedBack": map[string]any{"value": fmt.Sprintf("%d.%02d", cents/100, cents%100), "currency": "EUR"}})
	svc.RunUpgradeBillingSweep(ctx)
	if v := readRollback(t, admin, id2); v.checkoutState != "reversed" || !v.restoredCanceled {
		t.Errorf("chargeback with production roles: %+v; want reversed, Pro ending", v)
	}
}
