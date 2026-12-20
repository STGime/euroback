package billing

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/jackc/pgx/v5/pgxpool"
)

// paidUpgrade takes a Pro project through checkout and payment: the
// checkout is 'upgrading' (the upgrade is stubbed). Returns the checkout
// and its payment.
func paidUpgrade(t *testing.T, svc *Service, fake *fakeMollie, fx *upgradeFixture, extra map[string]any) (string, string) {
	t.Helper()
	ctx := context.Background()
	res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
	if err != nil {
		t.Fatalf("checkout: %v", err)
	}
	var payID string
	if err := fx.pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	setUpgradePayment(fake, fx, res.CheckoutID, payID, res.AmountCents, extra)
	if err := svc.processPaymentWebhook(ctx, payID); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	if state, _, _ := fx.checkout(t, res.CheckoutID); state != "upgrading" {
		t.Fatalf("after payment: state=%s, want upgrading", state)
	}
	return res.CheckoutID, payID
}

func setUpgradePayment(fake *fakeMollie, fx *upgradeFixture, checkoutID, payID string, cents int, extra map[string]any) {
	p := map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": fx.customerID, "mandateId": "mdt_swap",
		"amount":   map[string]any{"value": fmt.Sprintf("%d.%02d", cents/100, cents%100), "currency": "EUR"},
		"metadata": map[string]any{"purpose": purposeUpgrade, "upgrade_checkout_id": checkoutID},
	}
	for k, v := range extra {
		p[k] = v
	}
	fake.setPayment(payID, p)
}

// cutover runs the billing half of the upgrade's cutover transaction, as
// the worker does (on the given pool, as eurobase_migrator when asMigrator).
func cutover(t *testing.T, pool *pgxpool.Pool, checkoutID, projectID string, asMigrator bool) {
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
	if err := SwapSubscriptionsAtCutover(ctx, tx, checkoutID, projectID); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE public.projects SET plan = 'pro_plus' WHERE id = $1`, projectID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

type swapView struct {
	checkoutState, proStatus, proPlusStatus, invoiceStatus string
	proPlusID, proPlusMollie, invoiceSub                   string
	proCanceled                                            bool
	proPlusPrice                                           int
	proPlusNextCharge                                      *time.Time
}

func readSwap(t *testing.T, pool *pgxpool.Pool, checkoutID string) swapView {
	t.Helper()
	var v swapView
	var proPlusID, proPlusMollie, proPlusStatus, invoiceSub *string
	var proPlusPrice *int
	if err := pool.QueryRow(context.Background(),
		`SELECT c.state, pro.status, pro.canceled_at IS NOT NULL,
		        pp.id::text, pp.status, pp.mollie_subscription_id, pp.price_cents, pp.next_charge_at,
		        i.status, i.subscription_id::text
		   FROM public.upgrade_checkouts c
		   JOIN public.subscriptions pro ON pro.id = c.pro_subscription_id
		   LEFT JOIN public.subscriptions pp ON pp.id = c.pro_plus_subscription_id
		   JOIN public.invoices i ON i.id = c.invoice_id
		  WHERE c.id = $1`, checkoutID).
		Scan(&v.checkoutState, &v.proStatus, &v.proCanceled, &proPlusID, &proPlusStatus, &proPlusMollie,
			&proPlusPrice, &v.proPlusNextCharge, &v.invoiceStatus, &invoiceSub); err != nil {
		t.Fatal(err)
	}
	v.proPlusID, v.proPlusStatus, v.proPlusMollie, v.invoiceSub = strOr(proPlusID, ""), strOr(proPlusStatus, ""), strOr(proPlusMollie, ""), strOr(invoiceSub, "")
	if proPlusPrice != nil {
		v.proPlusPrice = *proPlusPrice
	}
	return v
}

// The swap: at cutover the Pro row closes and the Pro+ row opens in the
// same transaction; the sweep then stops Pro and starts Pro+ at Mollie.
func TestUpgradeSwap_CutoverAndSweep(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()

	t.Run("cutover swaps the rows, the sweep swaps the Mollie subscriptions", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		var proMollie string
		var paidAt time.Time
		if err := pool.QueryRow(ctx, `SELECT s.mollie_subscription_id, c.paid_at FROM public.upgrade_checkouts c
		     JOIN public.subscriptions s ON s.id = c.pro_subscription_id WHERE c.id = $1`, id).Scan(&proMollie, &paidAt); err != nil {
			t.Fatal(err)
		}

		cutover(t, pool, id, fx.projectID, false)
		v := readSwap(t, pool, id)
		if v.checkoutState != "swap_pending" || v.proStatus != "canceled" || !v.proCanceled || v.proPlusStatus != "active" ||
			v.proPlusMollie != "" || v.proPlusPrice != 5900 || v.invoiceSub != v.proPlusID || v.invoiceStatus != "paid" {
			t.Fatalf("after cutover: %+v; want swap_pending, Pro canceled, Pro+ active at €59 holding the invoice", v)
		}
		if v.proPlusNextCharge == nil || v.proPlusNextCharge.Sub(addMonthClamped(paidAt)).Abs() > time.Minute {
			t.Errorf("Pro+ next charge = %v, want a month after the payment (%v)", v.proPlusNextCharge, addMonthClamped(paidAt))
		}
		// A retried cutover changes nothing.
		cutover(t, pool, id, fx.projectID, false)
		if again := readSwap(t, pool, id); again.proPlusID != v.proPlusID {
			t.Fatalf("retried cutover opened another Pro+ row: %s vs %s", again.proPlusID, v.proPlusID)
		}
		// Nothing at Mollie yet (the cutover transaction can't call it).
		if len(fake.canceledSubs) != 0 || len(fake.createdSubs) != 0 {
			t.Fatalf("Mollie touched at cutover: canceled %v, created %d", fake.canceledSubs, len(fake.createdSubs))
		}

		svc.RunUpgradeBillingSweep(ctx)
		v = readSwap(t, pool, id)
		if v.checkoutState != "done" || v.proPlusMollie != "sub_new" {
			t.Fatalf("after the sweep: %+v; want done, Pro+ linked", v)
		}
		if len(fake.canceledSubs) != 1 || fake.canceledSubs[0] != proMollie {
			t.Errorf("Mollie cancels = %v, want the Pro subscription %s", fake.canceledSubs, proMollie)
		}
		if len(fake.createdSubs) != 1 {
			t.Fatalf("Mollie subscriptions created = %d, want 1", len(fake.createdSubs))
		}
		body := fake.createdSubs[0]
		amount, _ := body["amount"].(map[string]any)
		meta, _ := body["metadata"].(map[string]any)
		if amount["value"] != "59.00" || body["mandateId"] != "mdt_swap" || body["startDate"] != mollie.DefaultRecurringStartDate(paidAt) ||
			meta["subscription_id"] != v.proPlusID || meta["plan_code"] != "pro_plus" || meta["project_id"] != fx.projectID {
			t.Errorf("Pro+ subscription = %v; want €59 on the upgrade mandate, first charge a month after the payment", body)
		}
		if len(fake.refunded) != 0 {
			t.Errorf("refunds = %v, want none", fake.refunded)
		}
		svc.RunUpgradeBillingSweep(ctx)
		if len(fake.createdSubs) != 1 || len(fake.canceledSubs) != 1 {
			t.Errorf("second sweep: created %d, canceled %v; want nothing more", len(fake.createdSubs), fake.canceledSubs)
		}
		// Done: the project is no longer busy.
		if err := svc.CheckTransferable(ctx, fx.projectID); err == ErrProjectUpgrading {
			t.Errorf("transfer after the swap: still busy")
		}

		// A Pro renewal Mollie charges after all (created before the
		// cancel reached it) lands on the closed row: refunded.
		fake.setPayment("tr_late_pro", map[string]any{
			"status": "paid", "sequenceType": "recurring", "customerId": fx.customerID, "subscriptionId": proMollie,
			"amount": map[string]any{"value": "25.00", "currency": "EUR"}, "createdAt": time.Now().Format(time.RFC3339),
		})
		if err := svc.processPaymentWebhook(ctx, "tr_late_pro"); err != nil {
			t.Fatalf("late Pro renewal: %v", err)
		}
		if len(fake.refunded) != 1 || fake.refunded[0] != "tr_late_pro" {
			t.Errorf("refunds = %v, want the late Pro renewal", fake.refunded)
		}
		_ = payID
	})

	t.Run("a Pro renewal charged while the project moved is refunded", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := paidUpgrade(t, svc, fake, fx, nil)
		renewal := "tr_renew_" + fx.projectID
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
		var st string
		if err := pool.QueryRow(ctx, `SELECT status FROM public.invoices WHERE mollie_payment_id = $1`, renewal).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != "refunded" || len(fake.refunded) != 1 || fake.refunded[0] != renewal {
			t.Errorf("renewal invoice %s, refunds %v; want the renewal refunded", st, fake.refunded)
		}
		// The credited period's invoice stays paid.
		var paidCount int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM public.invoices WHERE subscription_id = $1 AND status = 'paid'`, fx.proSubID).Scan(&paidCount)
		if paidCount != 1 {
			t.Errorf("paid Pro invoices = %d, want the credited one", paidCount)
		}
		if v := readSwap(t, pool, id); v.checkoutState != "done" {
			t.Errorf("checkout %s, want done", v.checkoutState)
		}
	})

	t.Run("charged back after the move: the standard path (past due, Mollie stopped)", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false)
		svc.RunUpgradeBillingSweep(ctx)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		value := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"amountChargedBack": map[string]any{"value": value, "currency": "EUR"}})
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatalf("chargeback webhook: %v", err)
		}
		v := readSwap(t, pool, id)
		if v.invoiceStatus != "charged_back" || v.proPlusStatus != "past_due" {
			t.Errorf("after the chargeback: %+v; want the invoice charged back, Pro+ past due", v)
		}
		if n := len(fake.canceledSubs); n != 2 || fake.canceledSubs[1] != "sub_new" {
			t.Errorf("Mollie cancels = %v; want Pro, then the Pro+ subscription", fake.canceledSubs)
		}
		// Redelivery: nothing more.
		if err := svc.processPaymentWebhook(ctx, payID); err != nil || len(fake.canceledSubs) != 2 {
			t.Errorf("redelivery: %v, cancels %v", err, fake.canceledSubs)
		}
		// The dispute is won: the invoice is paid again (the subscription
		// isn't restarted; ops are told).
		setUpgradePayment(fake, fx, id, payID, cents, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if v := readSwap(t, pool, id); v.invoiceStatus != "paid" {
			t.Errorf("after the reversal: invoice %s, want paid", v.invoiceStatus)
		}
	})

	t.Run("charged back while the project moved: no Pro+ subscription at Mollie", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		value := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"amountChargedBack": map[string]any{"value": value, "currency": "EUR"}})
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, _, inv := fx.checkout(t, id); state != "upgrading" || inv != "paid" {
			t.Fatalf("during the move: state=%s invoice=%s; want still upgrading (ops alerted)", state, inv)
		}
		cutover(t, pool, id, fx.projectID, false)
		svc.RunUpgradeBillingSweep(ctx)
		v := readSwap(t, pool, id)
		if v.checkoutState != "done" || v.invoiceStatus != "charged_back" || v.proPlusStatus != "past_due" || v.proPlusMollie != "" {
			t.Errorf("after the swap: %+v; want done, invoice charged back, Pro+ past due without a Mollie subscription", v)
		}
		if len(fake.createdSubs) != 0 || len(fake.refunded) != 0 {
			t.Errorf("created %d subscriptions, refunds %v; want none", len(fake.createdSubs), fake.refunded)
		}
	})

	t.Run("Mollie unreachable: stays swap_pending, the next sweep finishes", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false)
		fake.failCancel = true
		svc.RunUpgradeBillingSweep(ctx)
		if v := readSwap(t, pool, id); v.checkoutState != "swap_pending" || len(fake.createdSubs) != 0 {
			t.Fatalf("after a failed cancel: %+v, created %d; want swap_pending, Pro+ not started", v, len(fake.createdSubs))
		}
		fake.failCancel = false
		svc.RunUpgradeBillingSweep(ctx)
		if v := readSwap(t, pool, id); v.checkoutState != "done" || v.proPlusMollie != "sub_new" {
			t.Errorf("after the retry: %+v; want done", v)
		}
	})

	t.Run("partly refunded by hand: Pro+ is still started", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"amountRefunded": map[string]any{"value": "5.00", "currency": "EUR"}})
		svc.RunUpgradeBillingSweep(ctx)
		if v := readSwap(t, pool, id); v.checkoutState != "done" || v.proPlusMollie != "sub_new" {
			t.Errorf("after a partial refund: %+v; want done with Pro+ started", v)
		}
	})

	t.Run("refunded in full by hand, or no mandate: done, Pro+ not started (ops alerted)", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			extra map[string]any
			nullM bool
		}{
			{"full refund", nil, false},
			{"no mandate", map[string]any{"mandateId": ""}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc, fake := upgradeService(t, pool, &stubUpgrades{})
				fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
				id, payID := paidUpgrade(t, svc, fake, fx, nil)
				cutover(t, pool, id, fx.projectID, false)
				var cents int
				_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
				extra := tc.extra
				if extra == nil {
					value := fmt.Sprintf("%d.%02d", cents/100, cents%100)
					extra = map[string]any{"amountRefunded": map[string]any{"value": value, "currency": "EUR"}}
				}
				setUpgradePayment(fake, fx, id, payID, cents, extra)
				if tc.nullM {
					if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET mollie_mandate_id = NULL WHERE id = $1`, id); err != nil {
						t.Fatal(err)
					}
				}
				svc.RunUpgradeBillingSweep(ctx)
				if v := readSwap(t, pool, id); v.checkoutState != "done" || v.proPlusMollie != "" || len(fake.createdSubs) != 0 {
					t.Errorf("%s: %+v, created %d; want done, Pro+ not started at Mollie", tc.name, v, len(fake.createdSubs))
				}
			})
		}
	})

	t.Run("charged back while Pro+ is being created: cancelled at Mollie, past due", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		value := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		// The fake holds its lock while serving, so the change is made
		// directly on the map.
		fake.onCreateSub = func() {
			p := fake.payments[payID]
			p["amountChargedBack"] = map[string]any{"value": value, "currency": "EUR"}
		}
		svc.RunUpgradeBillingSweep(ctx)
		v := readSwap(t, pool, id)
		if v.checkoutState != "done" || v.proPlusStatus != "past_due" || v.invoiceStatus != "charged_back" {
			t.Errorf("after the race: %+v; want done, Pro+ past due, invoice charged back", v)
		}
		found := false
		for _, c := range fake.canceledSubs {
			found = found || c == "sub_new"
		}
		if !found {
			t.Errorf("Mollie cancels = %v; want the new Pro+ subscription cancelled", fake.canceledSubs)
		}
	})

	t.Run("a renewal whose period doesn't line up with the credited one is still refunded", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := paidUpgrade(t, svc, fake, fx, nil)
		renewal := "tr_renew2_" + fx.projectID
		// Paid after the upgrade payment, its period starting days before
		// the end the quote used.
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.invoices (project_id, subscription_id, mollie_payment_id, amount_cents, status, paid_at,
			     period_start, period_end, billed_to_user_id)
			 SELECT $1, $2, $3, 2500, 'paid', now() + interval '1 minute', c.pro_period_end - interval '3 days',
			        c.pro_period_end + interval '27 days', $4
			   FROM public.upgrade_checkouts c WHERE c.id = $5`, fx.projectID, fx.proSubID, renewal, fx.owner, id); err != nil {
			t.Fatal(err)
		}
		fake.setPayment(renewal, map[string]any{"status": "paid", "sequenceType": "recurring",
			"amount": map[string]any{"value": "25.00", "currency": "EUR"}})
		cutover(t, pool, id, fx.projectID, false)
		svc.RunUpgradeBillingSweep(ctx)
		if len(fake.refunded) != 1 || fake.refunded[0] != renewal {
			t.Errorf("refunds = %v; want the renewal, not the credited invoice", fake.refunded)
		}
	})

	t.Run("partly charged back: Pro+ is still started", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"amountChargedBack": map[string]any{"value": "5.00", "currency": "EUR"}})
		svc.RunUpgradeBillingSweep(ctx)
		if v := readSwap(t, pool, id); v.checkoutState != "done" || v.proPlusMollie != "sub_new" || v.proPlusStatus != "active" {
			t.Errorf("after a partial chargeback: %+v; want done, Pro+ started and active", v)
		}
	})

	t.Run("a Pro renewal recorded after the swap finished is refunded by a later sweep", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false)
		svc.RunUpgradeBillingSweep(ctx)
		if v := readSwap(t, pool, id); v.checkoutState != "done" {
			t.Fatalf("checkout %s, want done", v.checkoutState)
		}
		renewal := "tr_renew3_" + fx.projectID
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.invoices (project_id, subscription_id, mollie_payment_id, amount_cents, status, paid_at,
			     period_start, period_end, billed_to_user_id)
			 SELECT $1, $2, $3, 2500, 'paid', now(), c.pro_period_end, c.pro_period_end + interval '1 month', $4
			   FROM public.upgrade_checkouts c WHERE c.id = $5`, fx.projectID, fx.proSubID, renewal, fx.owner, id); err != nil {
			t.Fatal(err)
		}
		fake.setPayment(renewal, map[string]any{"status": "paid", "sequenceType": "recurring",
			"amount": map[string]any{"value": "25.00", "currency": "EUR"}})
		svc.RunUpgradeBillingSweep(ctx)
		if len(fake.refunded) != 1 || fake.refunded[0] != renewal {
			t.Errorf("refunds = %v; want the late renewal", fake.refunded)
		}
		// The Pro+ subscription can't be cancelled immediately (its refund
		// would be computed from the credited Pro invoice).
		var proPlus string
		_ = pool.QueryRow(ctx, `SELECT pro_plus_subscription_id FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&proPlus)
		if _, err := svc.CancelSubscription(ctx, fx.owner, proPlus, CancelModeImmediate); err == nil {
			t.Error("immediate cancel of the upgrade's Pro+ subscription: no error")
		}
	})

	t.Run("from Free: only the Pro+ row", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "free", 0)
		res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
		if err != nil {
			t.Fatal(err)
		}
		var payID string
		_ = pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID)
		setUpgradePayment(fake, fx, res.CheckoutID, payID, res.AmountCents, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		cutover(t, pool, res.CheckoutID, fx.projectID, false)
		svc.RunUpgradeBillingSweep(ctx)
		var state string
		var mollieSub *string
		if err := pool.QueryRow(ctx, `SELECT c.state, s.mollie_subscription_id FROM public.upgrade_checkouts c
		     JOIN public.subscriptions s ON s.id = c.pro_plus_subscription_id WHERE c.id = $1`, res.CheckoutID).Scan(&state, &mollieSub); err != nil {
			t.Fatal(err)
		}
		if state != "done" || mollieSub == nil || len(fake.canceledSubs) != 0 {
			t.Errorf("state=%s mollie=%v cancels=%v; want done, Pro+ started, nothing cancelled", state, mollieSub, fake.canceledSubs)
		}
	})

	t.Run("a checkout that isn't upgrading refuses the cutover", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, _ := paidUpgrade(t, svc, fake, fx, nil)
		if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = 'refund_pending' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := SwapSubscriptionsAtCutover(ctx, tx, id, fx.projectID); err == nil {
			t.Error("swap of a refund_pending checkout: no error")
		}
	})
}

// The swap with the production roles: the cutover on the developer pool
// as eurobase_migrator (as the upgrade worker runs it), the sweep on the
// gateway pool.
func TestUpgradeSwap_ProductionRoles(t *testing.T) {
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
	v := readSwap(t, admin, id)
	if v.checkoutState != "done" || v.proStatus != "canceled" || v.proPlusMollie != "sub_new" || v.invoiceSub != v.proPlusID {
		t.Errorf("with production roles: %+v; want done, Pro canceled, Pro+ linked", v)
	}
}
