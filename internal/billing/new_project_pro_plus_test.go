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
		if off.ProPlusCheckoutOpen() {
			t.Errorf("ProPlusCheckoutOpen (%s) = true", name)
		}
	}
	if len(fake.createdPay) != 0 {
		t.Fatalf("refused checkout created %d Mollie payments", len(fake.createdPay))
	}
	if !svc.ProPlusCheckoutOpen() {
		t.Fatal("ProPlusCheckoutOpen = false with the flag on")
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
