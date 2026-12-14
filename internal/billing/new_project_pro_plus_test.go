package billing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// A new Pro+ project through checkout: refused while the Pro+ checkout is
// off (also on an existing Pro+ project, unless its subscription ended);
// with it on, any account pays Pro+'s price (no beta access) and the
// confirmed payment creates the project on pro_plus with an active
// subscription. The Team flag doesn't open Pro+.
func TestNewProjectCheckout_ProPlus(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	creator := &fakeCreator{pool: pool}
	svc := NewService(pool, client, Config{ProPlusCheckoutEnabled: true}, true).WithProjectCreator(creator)
	var price int
	if err := pool.QueryRow(ctx, `SELECT price_cents FROM public.plan_limits WHERE plan = 'pro_plus'`).Scan(&price); err != nil {
		t.Fatalf("plan_limits pro_plus (migration 000177): %v", err)
	}

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_pp') RETURNING id`,
		"proplus-co-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles
		    (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Pro Plus Owner', 'Street 1', '10115', 'Berlin', 'DE')`, owner); err != nil {
		t.Fatal(err)
	}
	slug := "test-pp-co-" + u
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.project_databases WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.pending_projects WHERE owner_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})
	req := NewProjectCheckoutRequest{Name: "Pro Plus Co", Slug: slug, Region: "fr-par", Plan: "pro_plus"}

	for name, cfg := range map[string]Config{"off": {}, "team flag only": {TeamCheckoutEnabled: true}} {
		off := NewService(pool, client, cfg, true).WithProjectCreator(creator)
		if _, err := off.NewProjectCheckout(ctx, owner, req); !errors.Is(err, ErrProPlusCheckoutDisabled) {
			t.Fatalf("Pro+ checkout (%s): err = %v, want ErrProPlusCheckoutDisabled", name, err)
		}
		if off.ProPlusCheckoutOpenFor(ctx, owner) {
			t.Errorf("ProPlusCheckoutOpenFor (%s) = true", name)
		}
	}
	// Allowlist mode: refused (before any payment) until the account has
	// pro_plus_access.
	allow := NewService(pool, client, Config{ProPlusCheckoutEnabled: true, ProPlusAllowlistOnly: true}, true).WithProjectCreator(creator)
	if _, err := allow.NewProjectCheckout(ctx, owner, req); !errors.Is(err, ErrProPlusAccessRequired) {
		t.Fatalf("Pro+ checkout (allowlist, no access): err = %v, want ErrProPlusAccessRequired", err)
	}
	if allow.ProPlusCheckoutOpenFor(ctx, owner) {
		t.Error("ProPlusCheckoutOpenFor (allowlist, no access) = true")
	}
	if len(fake.createdPay) != 0 {
		t.Fatalf("refused checkout created %d Mollie payments", len(fake.createdPay))
	}
	if _, err := pool.Exec(ctx, `UPDATE platform_users SET pro_plus_access = true WHERE id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	if !allow.ProPlusCheckoutOpenFor(ctx, owner) {
		t.Fatal("ProPlusCheckoutOpenFor (allowlist, with access) = false")
	}
	if _, err := pool.Exec(ctx, `UPDATE platform_users SET pro_plus_access = false WHERE id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	if !svc.ProPlusCheckoutOpenFor(ctx, owner) {
		t.Fatal("ProPlusCheckoutOpenFor = false with the flag on")
	}
	// The Pro+ flag doesn't open Team.
	teamReq := NewProjectCheckoutRequest{Name: "T", Slug: slug + "-t", Region: "fr-par", Plan: "team"}
	if _, err := svc.NewProjectCheckout(ctx, owner, teamReq); !errors.Is(err, ErrTeamCheckoutDisabled) {
		t.Fatalf("Team checkout with only the Pro+ flag: err = %v, want ErrTeamCheckoutDisabled", err)
	}

	// No Team beta access needed.
	res, err := svc.NewProjectCheckout(ctx, owner, req)
	if err != nil {
		t.Fatalf("Pro+ checkout: %v", err)
	}
	if len(fake.createdPay) != 1 {
		t.Fatalf("Mollie payments = %d, want 1", len(fake.createdPay))
	}
	amount, _ := fake.createdPay[0]["amount"].(map[string]any)
	if want := fmt.Sprintf("%d.%02d", price/100, price%100); amount["value"] != want {
		t.Errorf("first payment amount = %v, want %s", amount["value"], want)
	}

	fake.setPayment("tr_pp", map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": "cst_pp", "mandateId": "mdt_pp",
		"description": "Eurobase Pro+ — Pro Plus Co (new project)",
		"amount":      map[string]any{"value": amount["value"], "currency": "EUR"}, "createdAt": time.Now().UTC(),
		"paidAt":   time.Now().UTC(),
		"metadata": map[string]any{"pending_project_id": res.PendingProjectID, "plan_code": "pro_plus", "owner_id": owner},
	})
	if err := svc.ProcessMollieWebhook(ctx, "tr_pp"); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	if len(creator.plans) != 1 || creator.plans[0] != "pro_plus" {
		t.Fatalf("project creator calls = %v, want one for pro_plus", creator.plans)
	}
	var subPlan, subStatus string
	var subPrice int
	if err := pool.QueryRow(ctx,
		`SELECT plan, status, price_cents FROM public.subscriptions WHERE project_id = $1`, creator.ids[0],
	).Scan(&subPlan, &subStatus, &subPrice); err != nil {
		t.Fatal(err)
	}
	if subPlan != "pro_plus" || subStatus != "active" || subPrice != price {
		t.Errorf("subscription = %s/%s/%d, want pro_plus/active/%d", subPlan, subStatus, subPrice, price)
	}
	if len(fake.refunded) != 0 {
		t.Errorf("refunds = %v, want none", fake.refunded)
	}

	// An existing Pro+ project with its database: paying for Pro+ again
	// is refused while the Pro+ checkout is off, also with the Team flag
	// on (the flag is checked before the live subscription).
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.project_databases
		    (project_id, provider, provider_instance_id, host, port, database_name, username,
		     password_ciphertext, password_nonce, state)
		 VALUES ($1, 'scaleway', 'test-instance', 'db.invalid', 5432, 'rdb', 'owner', '\x00', '\x00', 'active')`,
		creator.ids[0]); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]Config{"off": {}, "team flag only": {TeamCheckoutEnabled: true}} {
		off := NewService(pool, client, cfg, true)
		if _, err := off.CreateCheckout(ctx, owner, creator.ids[0], "pro_plus"); !errors.Is(err, ErrProPlusCheckoutDisabled) {
			t.Errorf("Pro+ checkout on a Pro+ project (%s): err = %v, want ErrProPlusCheckoutDisabled", name, err)
		}
	}
}

// The two Pro+ launch blockers end to end: Mollie refuses the recurring
// subscription when the project is created (ops alert, the hourly sweep
// creates it later), and a chargeback of the first payment stops the
// subscription, after which the grace ends with the project suspended and
// its deletion scheduled.
func TestNewProjectCheckout_ProPlus_RepairThenChargeback(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	creator := &fakeCreator{pool: pool}
	var alerts []string
	svc := NewService(pool, client, Config{ProPlusCheckoutEnabled: true, WebhookBaseURL: "https://api.test"}, true).WithProjectCreator(creator)
	svc.opsAlert = func(title, _ string) { alerts = append(alerts, title) }

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_ppr') RETURNING id`,
		"proplus-rep-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles
		    (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Pro Plus Owner', 'Street 1', '10115', 'Berlin', 'DE')`, owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.audit_log WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.pending_projects WHERE owner_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})
	res, err := svc.NewProjectCheckout(ctx, owner, NewProjectCheckoutRequest{Name: "Repair Co", Slug: "test-pp-rep-" + u, Region: "fr-par", Plan: "pro_plus"})
	if err != nil {
		t.Fatalf("checkout: %v", err)
	}
	amount, _ := fake.createdPay[0]["amount"].(map[string]any)
	first := map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": "cst_ppr", "mandateId": "mdt_ppr",
		"description": "Eurobase Pro+ — Repair Co (new project)", "webhookUrl": "https://api.test/platform/billing/webhook",
		"amount": map[string]any{"value": amount["value"], "currency": "EUR"}, "createdAt": time.Now().UTC(),
		"paidAt":   time.Now().UTC(),
		"metadata": map[string]any{"pending_project_id": res.PendingProjectID, "plan_code": "pro_plus", "owner_id": owner},
	}
	fake.setPayment("tr_ppr", first)

	// 1. Mollie refuses the subscription: project and subscription row are
	// recorded, ops alerted.
	fake.failCreateSub = true
	if err := svc.ProcessMollieWebhook(ctx, "tr_ppr"); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	if len(creator.ids) != 1 {
		t.Fatalf("projects created = %d, want 1", len(creator.ids))
	}
	projectID := creator.ids[0]
	var subID string
	var mollieSub *string
	if err := pool.QueryRow(ctx,
		`SELECT id, mollie_subscription_id FROM public.subscriptions WHERE project_id = $1 AND status = 'active'`, projectID,
	).Scan(&subID, &mollieSub); err != nil {
		t.Fatal(err)
	}
	if mollieSub != nil {
		t.Fatalf("mollie_subscription_id = %v, want NULL after the refusal", *mollieSub)
	}
	if len(alerts) != 1 || alerts[0] != "Recurring subscription not created" {
		t.Fatalf("alerts = %v", alerts)
	}

	// 2. The sweep creates it once Mollie accepts.
	fake.failCreateSub = false
	if _, err := pool.Exec(ctx, `UPDATE public.subscriptions SET started_at = now() - interval '1 hour' WHERE id = $1`, subID); err != nil {
		t.Fatal(err)
	}
	sweep := NewDowngradeService(pool, client, nil, "")
	sweep.repairMissingSubscriptions(ctx)
	if err := pool.QueryRow(ctx, `SELECT mollie_subscription_id FROM public.subscriptions WHERE id = $1`, subID).Scan(&mollieSub); err != nil {
		t.Fatal(err)
	}
	if mollieSub == nil || *mollieSub != "sub_new" {
		t.Fatalf("after the sweep mollie_subscription_id = %v, want sub_new", mollieSub)
	}

	// 3. The first payment is charged back: Mollie subscription cancelled,
	// invoice charged back, subscription past due.
	first["amountChargedBack"] = map[string]any{"value": amount["value"], "currency": "EUR"}
	fake.setPayment("tr_ppr", first)
	if err := svc.ProcessMollieWebhook(ctx, "tr_ppr"); err != nil {
		t.Fatalf("chargeback webhook: %v", err)
	}
	if len(fake.canceledSubs) != 1 || fake.canceledSubs[0] != "sub_new" {
		t.Errorf("cancelled Mollie subscriptions = %v, want [sub_new]", fake.canceledSubs)
	}
	var invStatus, subStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.invoices WHERE mollie_payment_id = 'tr_ppr'`).Scan(&invStatus); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM public.subscriptions WHERE id = $1`, subID).Scan(&subStatus); err != nil {
		t.Fatal(err)
	}
	if invStatus != "charged_back" || subStatus != "past_due" {
		t.Fatalf("invoice/subscription = %s/%s, want charged_back/past_due", invStatus, subStatus)
	}

	// 4. Grace over: the project is suspended and its deletion scheduled,
	// not moved to Free.
	if _, err := pool.Exec(ctx,
		`UPDATE public.subscriptions SET past_due_since = now() - $2::interval WHERE id = $1`,
		subID, (pastDueGracePeriod + time.Hour).String()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE public.projects SET status = 'active' WHERE id = $1 AND status <> 'active'`, projectID); err != nil {
		t.Fatal(err)
	}
	sweep.RunSweep(ctx)
	var plan, status string
	var deleteAfter *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT plan, status, data_delete_after FROM public.projects WHERE id = $1`, projectID,
	).Scan(&plan, &status, &deleteAfter); err != nil {
		t.Fatal(err)
	}
	if plan != "pro_plus" || status != "suspended" || deleteAfter == nil {
		t.Fatalf("project = %s/%s delete_after=%v, want pro_plus/suspended with a deletion date", plan, status, deleteAfter)
	}
}
