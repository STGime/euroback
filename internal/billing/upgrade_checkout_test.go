package billing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/upgradecopy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// stubUpgrades stands in for the upgrade service.
type stubUpgrades struct {
	findings []upgradecopy.Finding
	refuse   bool
	err      error
	requests int
	state    string
}

func (u *stubUpgrades) Preflight(context.Context, string, string) ([]upgradecopy.Finding, error) {
	return u.findings, nil
}

func (u *stubUpgrades) RequestPaidUpgrade(context.Context, string) (string, bool, error) {
	u.requests++
	if u.refuse || u.err != nil {
		return "", u.refuse, u.err
	}
	return "upg-1", false, nil
}

func (u *stubUpgrades) UpgradeStateForCheckout(context.Context, string) (string, error) {
	return u.state, nil
}

type upgradeFixture struct {
	pool                 *pgxpool.Pool
	owner, projectID     string
	proSubID, customerID string
}

// seedUpgrade: a project on plan with its owner (billing profile, Mollie
// customer). From Pro: an active Pro subscription with a paid invoice for
// the current period (20 of 30 days left) renewing in renewIn.
func seedUpgrade(t *testing.T, pool *pgxpool.Pool, plan string, renewIn time.Duration) *upgradeFixture {
	t.Helper()
	ctx := context.Background()
	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	fx := &upgradeFixture{pool: pool, customerID: "cst_up_" + u}
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, $2) RETURNING id`,
		"up-"+u+"@eurobase.app", fx.customerID).Scan(&fx.owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Owner', 'Street 1', '10115', 'Berlin', 'DE')`, fx.owner); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		 VALUES ($1, 'Upgrade', $2, $3, $4, 'fr-par', $5, 'active') RETURNING id`,
		fx.owner, "test-up-"+u, "tenant_test_up_"+u, "eurobase-test-up-"+u, plan).Scan(&fx.projectID); err != nil {
		t.Fatal(err)
	}
	if plan == "pro" {
		now := time.Now().UTC()
		start, end := now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour)
		if err := pool.QueryRow(ctx,
			`INSERT INTO public.subscriptions (project_id, mollie_customer_id, mollie_subscription_id, plan, price_cents,
			     currency, billing_interval, status, started_at, next_charge_at)
			 VALUES ($1, $2, $3, 'pro', 2500, 'EUR', '1 month', 'active', $4, $5) RETURNING id`,
			fx.projectID, fx.customerID, "sub_up_"+u, start, now.Add(renewIn)).Scan(&fx.proSubID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.invoices (project_id, subscription_id, mollie_payment_id, amount_cents, status, paid_at,
			     period_start, period_end, billed_to_user_id)
			 VALUES ($1, $2, $3, 2500, 'paid', $4, $4, $5, $6)`,
			fx.projectID, fx.proSubID, "tr_pro_"+u, start, end, fx.owner); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.upgrade_checkouts WHERE owner_id = $1`, fx.owner)
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = $1`, fx.projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = $1`, fx.projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, fx.projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, fx.owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, fx.owner)
	})
	return fx
}

func (fx *upgradeFixture) checkout(t *testing.T, id string) (state string, refunded bool, invoiceStatus string) {
	t.Helper()
	var inv *string
	if err := fx.pool.QueryRow(context.Background(),
		`SELECT c.state, c.refund_mollie_id IS NOT NULL, i.status FROM public.upgrade_checkouts c
		   LEFT JOIN public.invoices i ON i.id = c.invoice_id WHERE c.id = $1`, id).Scan(&state, &refunded, &inv); err != nil {
		t.Fatal(err)
	}
	if inv != nil {
		invoiceStatus = *inv
	}
	return
}

func upgradeService(t *testing.T, pool *pgxpool.Pool, stub *stubUpgrades) (*Service, *fakeMollie) {
	fake, client := newFakeMollie(t)
	svc := NewService(pool, client, Config{
		ConsoleBaseURL: "https://console.test", WebhookBaseURL: "https://api.test",
		ProPlusCheckoutEnabled: true, ProPlusUpgradeEnabled: true,
	}, true).WithUpgrades(stub)
	return svc, fake
}

// The whole paid path from Pro: quote with the credit, checkout (payment
// for price − credit, invoice with two lines), payment confirmed → the
// upgrade starts; meanwhile cancelling Pro and other checkouts wait.
func TestUpgradeCheckout_ProPaidStartsUpgrade(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	stub := &stubUpgrades{}
	svc, fake := upgradeService(t, pool, stub)
	fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)

	q, err := svc.QuoteUpgrade(ctx, fx.owner, fx.projectID)
	if err != nil {
		t.Fatalf("quote: %v", err)
	}
	// €25 for 30 days, 19 whole days left (a started day counts as used)
	// → 2500×19/30 = 1583 → €15.
	if !q.CanUpgrade || q.Reason != "" || q.PriceCents != 5900 || q.CreditCents != 1500 || q.AmountCents != 4400 || q.CreditDays != 19 {
		t.Fatalf("quote = %+v, want €59 − €15 = €44 for 19 unused days", q)
	}
	res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
	if err != nil {
		t.Fatalf("checkout: %v", err)
	}
	if res.AmountCents != 4400 || len(fake.createdPay) != 1 {
		t.Fatalf("checkout = %+v, payments %d", res, len(fake.createdPay))
	}
	body := fake.createdPay[0]
	amount, _ := body["amount"].(map[string]any)
	meta, _ := body["metadata"].(map[string]any)
	if amount["value"] != "44.00" || meta["purpose"] != purposeUpgrade || meta["upgrade_checkout_id"] != res.CheckoutID || body["sequenceType"] != "first" {
		t.Fatalf("mollie payment = %v", body)
	}
	var lines int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.invoice_lines l JOIN public.upgrade_checkouts c ON c.invoice_id = l.invoice_id WHERE c.id = $1`,
		res.CheckoutID).Scan(&lines); err != nil || lines != 2 {
		t.Fatalf("invoice lines = %d (%v), want the Pro+ month and the credit", lines, err)
	}
	var payID string
	if err := pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	// A second click while the payment page is open: the same checkout.
	fake.setPayment(payID, map[string]any{"status": "open",
		"_links": map[string]any{"checkout": map[string]any{"href": "https://mollie.test/checkout"}}})
	again, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
	if err != nil || again.CheckoutID != res.CheckoutID || len(fake.createdPay) != 1 {
		t.Errorf("second click: %+v, %v, payments %d; want the same checkout, no new payment", again, err, len(fake.createdPay))
	}

	// Mollie confirms.
	fake.setPayment(payID, map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": fx.customerID, "mandateId": "mdt_1",
		"amount":   map[string]any{"value": "44.00", "currency": "EUR"},
		"metadata": map[string]any{"purpose": purposeUpgrade, "upgrade_checkout_id": res.CheckoutID, "project_id": fx.projectID},
	})
	if err := svc.processPaymentWebhook(ctx, payID); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	state, refunded, inv := fx.checkout(t, res.CheckoutID)
	if state != "upgrading" || refunded || inv != "paid" || stub.requests != 1 {
		t.Fatalf("after payment: state=%s refunded=%v invoice=%s requests=%d; want upgrading, paid invoice, one request", state, refunded, inv, stub.requests)
	}
	// Redelivery: nothing more happens.
	if err := svc.processPaymentWebhook(ctx, payID); err != nil || stub.requests != 1 {
		t.Errorf("redelivery: err=%v requests=%d", err, stub.requests)
	}
	// While the upgrade runs: no cancel, no other checkout, no handover.
	if _, err := svc.CancelSubscription(ctx, fx.owner, fx.proSubID, CancelModeImmediate); !errors.Is(err, ErrProjectUpgrading) {
		t.Errorf("cancel during the upgrade: err = %v, want ErrProjectUpgrading", err)
	}
	if _, err := svc.CreateCheckout(ctx, fx.owner, fx.projectID, "pro"); !errors.Is(err, ErrProjectUpgrading) {
		t.Errorf("checkout during the upgrade: err = %v, want ErrProjectUpgrading", err)
	}
	if err := svc.CheckTransferable(ctx, fx.projectID); !errors.Is(err, ErrProjectUpgrading) {
		t.Errorf("transfer during the upgrade: err = %v, want ErrProjectUpgrading", err)
	}

	// The upgrade fails → the sweep refunds in full.
	stub.state = "failed"
	svc.RunUpgradeBillingSweep(ctx)
	state, refunded, inv = fx.checkout(t, res.CheckoutID)
	if state != "refunded" || !refunded || inv != "refunded" || len(fake.refunded) != 1 || fake.refunded[0] != payID {
		t.Fatalf("after the failed upgrade: state=%s refunded=%v invoice=%s mollie refunds=%v; want a full refund", state, refunded, inv, fake.refunded)
	}
	svc.RunUpgradeBillingSweep(ctx)
	if len(fake.refunded) != 1 {
		t.Errorf("refunded twice: %v", fake.refunded)
	}
}

// Refusals before any payment, and refunds instead of an upgrade.
func TestUpgradeCheckout_RefusalsAndRefunds(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()

	t.Run("off by default", func(t *testing.T) {
		fake, client := newFakeMollie(t)
		_ = fake
		svc := NewService(pool, client, Config{ProPlusCheckoutEnabled: true}, true).WithUpgrades(&stubUpgrades{})
		fx := seedUpgrade(t, pool, "free", 0)
		if _, err := svc.QuoteUpgrade(ctx, fx.owner, fx.projectID); !errors.Is(err, ErrUpgradeCheckoutDisabled) {
			t.Errorf("err = %v, want ErrUpgradeCheckoutDisabled", err)
		}
	})
	t.Run("free: no credit; a blocking check refuses before any payment", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "free", 0)
		q, err := svc.QuoteUpgrade(ctx, fx.owner, fx.projectID)
		if err != nil || !q.CanUpgrade || q.CreditCents != 0 || q.AmountCents != 5900 {
			t.Fatalf("quote = %+v, %v; want €59, no credit", q, err)
		}
		stub.findings = []upgradecopy.Finding{{Code: "size", Detail: "too big", Blocking: true}}
		if _, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID); !errors.Is(err, ErrUpgradeNotPossible) || len(fake.createdPay) != 0 {
			t.Errorf("blocked: err = %v, payments %d; want ErrUpgradeNotPossible and no payment", err, len(fake.createdPay))
		}
	})
	t.Run("pro renewing within 48 hours: not now", func(t *testing.T) {
		svc, _ := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "pro", 24*time.Hour)
		q, err := svc.QuoteUpgrade(ctx, fx.owner, fx.projectID)
		if err != nil || q.Reason == "" {
			t.Errorf("quote = %+v, %v; want a reason (renewal within 48 h)", q, err)
		}
	})
	t.Run("not the owner", func(t *testing.T) {
		svc, _ := upgradeService(t, pool, &stubUpgrades{})
		fx := seedUpgrade(t, pool, "free", 0)
		other := seedUpgrade(t, pool, "free", 0)
		if _, err := svc.QuoteUpgrade(ctx, other.owner, fx.projectID); !errors.Is(err, ErrProjectNotFound) {
			t.Errorf("err = %v, want ErrProjectNotFound", err)
		}
	})
	paid := func(t *testing.T, svc *Service, fake *fakeMollie, fx *upgradeFixture, extra map[string]any) (string, string) {
		t.Helper()
		res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
		if err != nil {
			t.Fatalf("checkout: %v", err)
		}
		var payID string
		if err := pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID); err != nil {
			t.Fatal(err)
		}
		p := map[string]any{
			"status": "paid", "sequenceType": "first", "customerId": fx.customerID, "mandateId": "mdt_1",
			"amount":   map[string]any{"value": "59.00", "currency": "EUR"},
			"metadata": map[string]any{"purpose": purposeUpgrade, "upgrade_checkout_id": res.CheckoutID},
		}
		for k, v := range extra {
			p[k] = v
		}
		fake.setPayment(payID, p)
		return res.CheckoutID, payID
	}
	t.Run("the plan changed before the payment came in: refunded, no upgrade", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "free", 0)
		id, payID := paid(t, svc, fake, fx, nil)
		if _, err := pool.Exec(ctx, `UPDATE projects SET plan = 'pro' WHERE id = $1`, fx.projectID); err != nil {
			t.Fatal(err)
		}
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, refunded, _ := fx.checkout(t, id); state != "refunded" || !refunded || stub.requests != 0 {
			t.Errorf("state=%s refunded=%v requests=%d; want refunded, no upgrade", state, refunded, stub.requests)
		}
	})
	t.Run("the upgrade service refuses: refunded", func(t *testing.T) {
		stub := &stubUpgrades{refuse: true, err: errors.New("in flight")}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "free", 0)
		id, payID := paid(t, svc, fake, fx, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, refunded, _ := fx.checkout(t, id); state != "refunded" || !refunded {
			t.Errorf("state=%s refunded=%v; want refunded", state, refunded)
		}
	})
	t.Run("a transient error starting the upgrade: stays paid, the sweep retries", func(t *testing.T) {
		stub := &stubUpgrades{err: errors.New("db down")}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "free", 0)
		id, payID := paid(t, svc, fake, fx, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, _, _ := fx.checkout(t, id); state != "paid" {
			t.Fatalf("state = %s, want paid", state)
		}
		stub.err = nil
		svc.RunUpgradeBillingSweep(ctx)
		if state, _, _ := fx.checkout(t, id); state != "upgrading" || stub.requests != 2 {
			t.Errorf("after the sweep: state=%s requests=%d; want upgrading", state, stub.requests)
		}
	})
	t.Run("a payment already being refunded never starts an upgrade", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "free", 0)
		id, payID := paid(t, svc, fake, fx, map[string]any{"amountRefunded": map[string]any{"value": "59.00", "currency": "EUR"}})
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, _, _ := fx.checkout(t, id); state != "reversed" || stub.requests != 0 {
			t.Errorf("state=%s requests=%d; want reversed, no upgrade", state, stub.requests)
		}
	})
	t.Run("failed payment, then a late payment after expiry: refunded", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "free", 0)
		id, payID := paid(t, svc, fake, fx, map[string]any{"status": "failed"})
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, _, inv := fx.checkout(t, id); state != "failed_payment" || inv != "failed" {
			t.Fatalf("state=%s invoice=%s; want failed_payment, failed", state, inv)
		}
		fake.payments[payID]["status"] = "paid"
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, refunded, _ := fx.checkout(t, id); state != "refunded" || !refunded || stub.requests != 0 {
			t.Errorf("late payment: state=%s refunded=%v requests=%d; want refunded, no upgrade", state, refunded, stub.requests)
		}
	})
}

// rolePool connects like DATABASE_URL but runs every session as role (the
// tests' superuser would hide a missing grant).
func rolePool(t *testing.T, role string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Skipf("parse DATABASE_URL: %v", err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
		return err
	}
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Skipf("pool as %s: %v", role, err)
	}
	t.Cleanup(p.Close)
	return p
}

// The paid path and the refund with the production roles: the gateway
// pool for billing, the developer pool for billing profiles.
func TestUpgradeCheckout_ProductionRoles(t *testing.T) {
	admin := handoverTestDB(t)
	ctx := context.Background()
	if os.Getenv("DATABASE_URL") == "" {
		t.Skip("DATABASE_URL not set")
	}
	gw, dev := rolePool(t, "eurobase_gateway"), rolePool(t, "eurobase_developer")
	stub := &stubUpgrades{}
	fake, client := newFakeMollie(t)
	svc := NewService(gw, client, Config{ConsoleBaseURL: "https://console.test", WebhookBaseURL: "https://api.test",
		ProPlusCheckoutEnabled: true, ProPlusUpgradeEnabled: true}, true).WithUpgrades(stub).WithDeveloperPool(dev)
	fx := seedUpgrade(t, admin, "pro", 20*24*time.Hour)

	res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
	if err != nil {
		t.Fatalf("checkout as the gateway: %v", err)
	}
	var payID string
	if err := admin.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	fake.setPayment(payID, map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": fx.customerID, "mandateId": "mdt_1",
		"amount":   map[string]any{"value": fmt.Sprintf("%d.00", res.AmountCents/100), "currency": "EUR"},
		"metadata": map[string]any{"purpose": purposeUpgrade, "upgrade_checkout_id": res.CheckoutID},
	})
	if err := svc.processPaymentWebhook(ctx, payID); err != nil {
		t.Fatalf("webhook as the gateway: %v", err)
	}
	if state, _, inv := fx.checkout(t, res.CheckoutID); state != "upgrading" || inv != "paid" {
		t.Fatalf("state=%s invoice=%s; want upgrading, paid", state, inv)
	}
	// The invoice renders with its lines, the Pro+ line with the paid period.
	var invoiceID string
	if err := admin.QueryRow(ctx, `SELECT invoice_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&invoiceID); err != nil {
		t.Fatal(err)
	}
	data, _, err := svc.loadInvoiceData(ctx, invoiceID)
	if err != nil {
		t.Fatalf("render data: %v", err)
	}
	if len(data.Lines) != 2 || data.Lines[0].PeriodFrom.IsZero() || !data.Lines[1].PeriodFrom.IsZero() {
		t.Errorf("lines = %+v; want the Pro+ month with the invoice's period, then the credit", data.Lines)
	}
	if _, err := svc.CancelSubscription(ctx, fx.owner, fx.proSubID, CancelModeImmediate); !errors.Is(err, ErrProjectUpgrading) {
		t.Errorf("cancel as the gateway: err = %v, want ErrProjectUpgrading", err)
	}
	stub.state = "failed"
	svc.RunUpgradeBillingSweep(ctx)
	if state, refunded, inv := fx.checkout(t, res.CheckoutID); state != "refunded" || !refunded || inv != "refunded" {
		t.Errorf("refund as the gateway: state=%s refunded=%v invoice=%s", state, refunded, inv)
	}
}

// A refund whose record was lost (a crash between Mollie and the database)
// or that ops made by hand is recorded, not made again; a payment that
// isn't the checkout's amount is refunded.
func TestUpgradeCheckout_RefundOnceAndAmount(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	stub := &stubUpgrades{}
	svc, fake := upgradeService(t, pool, stub)
	fx := seedUpgrade(t, pool, "free", 0)
	res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
	if err != nil {
		t.Fatal(err)
	}
	var payID string
	if err := pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	// Paid less than the checkout's amount: refunded, no upgrade.
	fake.setPayment(payID, map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": fx.customerID,
		"amount":   map[string]any{"value": "1.00", "currency": "EUR"},
		"metadata": map[string]any{"purpose": purposeUpgrade, "upgrade_checkout_id": res.CheckoutID},
	})
	if err := svc.processPaymentWebhook(ctx, payID); err != nil {
		t.Fatal(err)
	}
	if state, refunded, _ := fx.checkout(t, res.CheckoutID); state != "refunded" || !refunded || stub.requests != 0 || len(fake.refunded) != 1 {
		t.Fatalf("wrong amount: state=%s refunded=%v requests=%d refunds=%v; want refunded once, no upgrade", state, refunded, stub.requests, fake.refunded)
	}

	// Another checkout, its refund made but not recorded: recorded, not repeated.
	fx2 := seedUpgrade(t, pool, "free", 0)
	res2, err := svc.StartUpgradeCheckout(ctx, fx2.owner, fx2.projectID)
	if err != nil {
		t.Fatal(err)
	}
	var pay2 string
	if err := pool.QueryRow(ctx, `UPDATE public.upgrade_checkouts SET state = 'refund_pending' WHERE id = $1 RETURNING mollie_payment_id`, res2.CheckoutID).Scan(&pay2); err != nil {
		t.Fatal(err)
	}
	fake.setPayment(pay2, map[string]any{"status": "paid", "amount": map[string]any{"value": "59.00", "currency": "EUR"},
		"amountRefunded": map[string]any{"value": "59.00", "currency": "EUR"},
		"metadata":       map[string]any{"purpose": purposeUpgrade, "upgrade_checkout_id": res2.CheckoutID}})
	before := len(fake.refunded)
	svc.RunUpgradeBillingSweep(ctx)
	if state, _, inv := fx2.checkout(t, res2.CheckoutID); state != "refunded" || inv != "refunded" || len(fake.refunded) != before {
		t.Errorf("lost refund record: state=%s invoice=%s new mollie refunds=%d; want recorded, none created", state, inv, len(fake.refunded)-before)
	}
}

// Cases from the second review: cancel racing the payment, a payment after
// the credited period, a rolled-back upgrade, a chargeback while a refund
// is pending, and a transfer accepted while the move is paid for.
func TestUpgradeCheckout_RacesAndEndings(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	// open starts a Pro checkout and returns it with its payment id; pay
	// sets that payment paid for the checkout's amount.
	open := func(t *testing.T, svc *Service, fx *upgradeFixture) (string, string) {
		t.Helper()
		res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
		if err != nil {
			t.Fatal(err)
		}
		var payID string
		if err := pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID); err != nil {
			t.Fatal(err)
		}
		return res.CheckoutID, payID
	}
	pay := func(fake *fakeMollie, fx *upgradeFixture, id, payID string, extra map[string]any) {
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		p := map[string]any{
			"status": "paid", "sequenceType": "first", "customerId": fx.customerID, "mandateId": "mdt_r",
			"amount":   map[string]any{"value": fmt.Sprintf("%d.%02d", cents/100, cents%100), "currency": "EUR"},
			"metadata": map[string]any{"purpose": purposeUpgrade, "upgrade_checkout_id": id},
		}
		for k, v := range extra {
			p[k] = v
		}
		fake.setPayment(payID, p)
	}

	t.Run("Pro cancelled while the payment page is open: the payment is refunded, no upgrade", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := open(t, svc, fx)
		if _, err := svc.CancelSubscription(ctx, fx.owner, fx.proSubID, CancelModeImmediate); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if state, _, _ := fx.checkout(t, id); state != "expired" {
			t.Fatalf("checkout after the cancel = %s, want expired", state)
		}
		for _, r := range fake.refunded {
			if r == payID {
				t.Fatalf("the cancel refunded the upgrade payment: %v", fake.refunded)
			}
		}
		pay(fake, fx, id, payID, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, refunded, _ := fx.checkout(t, id); state != "refunded" || !refunded || stub.requests != 0 {
			t.Errorf("payment after the cancel: state=%s refunded=%v requests=%d; want refunded, no upgrade", state, refunded, stub.requests)
		}
	})
	t.Run("Pro renews before the payment arrives: refunded", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := open(t, svc, fx)
		if _, err := pool.Exec(ctx, `UPDATE public.subscriptions SET next_charge_at = now() + interval '30 minutes' WHERE id = $1`, fx.proSubID); err != nil {
			t.Fatal(err)
		}
		pay(fake, fx, id, payID, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, refunded, _ := fx.checkout(t, id); state != "refunded" || !refunded || stub.requests != 0 {
			t.Errorf("state=%s refunded=%v requests=%d; want refunded, no upgrade", state, refunded, stub.requests)
		}
	})
	t.Run("the upgrade was rolled back: refunded in full", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := open(t, svc, fx)
		pay(fake, fx, id, payID, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		stub.state = "live"
		svc.RunUpgradeBillingSweep(ctx)
		if state, _, _ := fx.checkout(t, id); state != "upgrading" {
			t.Fatalf("live: state = %s, want upgrading", state)
		}
		stub.state = "rolled_back"
		svc.RunUpgradeBillingSweep(ctx)
		if state, refunded, inv := fx.checkout(t, id); state != "refunded" || !refunded || inv != "refunded" {
			t.Fatalf("rolled back: state=%s refunded=%v invoice=%s; want refunded", state, refunded, inv)
		}
		if err := svc.CheckTransferable(ctx, fx.projectID); err != nil {
			t.Errorf("after the refund the project still counts as upgrading: %v", err)
		}
	})
	t.Run("charged back while the refund is pending: reversed, no refund", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "free", 0)
		id, payID := open(t, svc, fx)
		if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = 'refund_pending' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		pay(fake, fx, id, payID, map[string]any{"amountChargedBack": map[string]any{"value": "59.00", "currency": "EUR"}})
		before := len(fake.refunded)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		svc.RunUpgradeBillingSweep(ctx)
		if state, _, inv := fx.checkout(t, id); state != "reversed" || inv != "charged_back" || len(fake.refunded) != before {
			t.Errorf("state=%s invoice=%s new refunds=%d; want reversed, charged_back, none", state, inv, len(fake.refunded)-before)
		}
	})
	t.Run("as the gateway role: cancel gives up an open checkout, the refund and the transfer check work", func(t *testing.T) {
		gw, dev := rolePool(t, "eurobase_gateway"), rolePool(t, "eurobase_developer")
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, gw, stub)
		svc = svc.WithDeveloperPool(dev)
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := open(t, svc, fx)
		if _, err := svc.CancelSubscription(ctx, fx.owner, fx.proSubID, CancelModeImmediate); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		pay(fake, fx, id, payID, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if state, refunded, _ := fx.checkout(t, id); state != "refunded" || !refunded {
			t.Fatalf("state=%s refunded=%v; want refunded", state, refunded)
		}
		fx2 := seedUpgrade(t, pool, "free", 0)
		id2, pay2 := open(t, svc, fx2)
		pay(fake, fx2, id2, pay2, nil)
		if err := svc.processPaymentWebhook(ctx, pay2); err != nil {
			t.Fatal(err)
		}
		tx, err := gw.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, _, err := svc.HandOverInTx(ctx, tx, fx2.projectID); !errors.Is(err, ErrProjectUpgrading) {
			t.Errorf("handover: err = %v, want ErrProjectUpgrading", err)
		}
	})
	t.Run("a transfer accepted while the move is paid for is refused", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := open(t, svc, fx)
		pay(fake, fx, id, payID, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, _, err := svc.HandOverInTx(ctx, tx, fx.projectID); !errors.Is(err, ErrProjectUpgrading) {
			t.Errorf("handover: err = %v, want ErrProjectUpgrading", err)
		}
	})
}
