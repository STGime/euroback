package billing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// A Team beta project pays for itself through the normal checkout: refused
// while Team checkout is switched off; otherwise the beta record doesn't
// block it, and the confirmed payment closes the beta record, clears the
// beta window and brings back a project the window suspended. A project
// suspended for another reason stays refused.
func TestBetaToPaid(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	var migrated bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_subscriptions_project_beta_grant')`).Scan(&migrated); err != nil || !migrated {
		t.Skipf("migration 000173 not applied (%v)", err)
	}
	price := setTeamPrice(t, pool)
	fake, client := newFakeMollie(t)
	off := NewService(pool, client, Config{}, true)
	svc := NewService(pool, client, Config{TeamCheckoutEnabled: true, ProPlusCheckoutEnabled: true}, true)

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_beta') RETURNING id`,
		"beta-paid-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles
		    (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Beta Owner', 'Street 1', '10115', 'Berlin', 'DE')`, owner); err != nil {
		t.Fatal(err)
	}
	var projects []string
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.audit_log WHERE project_id = ANY($1)`, projects)
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = ANY($1)`, projects)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = ANY($1)`, projects)
		_, _ = pool.Exec(ctx, `DELETE FROM public.project_databases WHERE project_id = ANY($1)`, projects)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, projects)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})
	// A beta Team project: beta record, beta window, its own database.
	betaProject := func(name, plan, status string, windowExpired bool) string {
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status,
			                       beta_ends_at, beta_reminded_at, beta_expired_at)
			 VALUES ($1, $2, $3, $4, $5, 'fr-par', $8, $6,
			         CASE WHEN $7 THEN now() - interval '1 day' ELSE now() + interval '3 days' END,
			         now() - interval '1 day', CASE WHEN $7 THEN now() END)
			 RETURNING id`,
			owner, name, "test-bp-"+name+"-"+u, "tenant_test_bp_"+name+"_"+u, "eurobase-test-bp-"+name+"-"+u,
			status, windowExpired, plan).Scan(&id); err != nil {
			t.Fatal(err)
		}
		projects = append(projects, id)
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.subscriptions (project_id, plan, price_cents, currency, billing_interval, status, started_at)
			 VALUES ($1, $2, 0, 'EUR', '1 month', 'beta_grant', now() - interval '10 days')`, id, plan); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.project_databases
			    (project_id, provider, provider_instance_id, host, port, database_name, username,
			     password_ciphertext, password_nonce, state)
			 VALUES ($1, 'scaleway', 'test-instance', 'db.invalid', 5432, 'rdb', 'owner', '\x00', '\x00', 'active')`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	pay := func(project, subID, payID, plan string, amount int) {
		t.Helper()
		fake.setPayment(payID, map[string]any{
			"status": "paid", "sequenceType": "first", "customerId": "cst_beta", "mandateId": "mdt_" + payID,
			"amount":    map[string]any{"value": fmt.Sprintf("%d.%02d", amount/100, amount%100), "currency": "EUR"},
			"createdAt": time.Now().UTC(), "paidAt": time.Now().UTC(),
			"metadata": map[string]any{"subscription_id": subID, "project_id": project, "plan_code": plan},
		})
		if err := svc.ProcessMollieWebhook(ctx, payID); err != nil {
			t.Fatalf("webhook %s: %v", payID, err)
		}
		// The fake names every Mollie subscription sub_new; keep ids unique.
		if _, err := pool.Exec(ctx,
			`UPDATE public.subscriptions SET mollie_subscription_id = $2 WHERE project_id = $1 AND mollie_subscription_id = 'sub_new'`,
			project, "sub_"+payID); err != nil {
			t.Fatal(err)
		}
	}
	type state struct {
		status                      string
		endsAt, remindedAt, expired *time.Time
		active, beta                int
	}
	read := func(project string) state {
		var s state
		if err := pool.QueryRow(ctx,
			`SELECT p.status, p.beta_ends_at, p.beta_reminded_at, p.beta_expired_at,
			        (SELECT count(*) FROM public.subscriptions s WHERE s.project_id = p.id AND s.status = 'active'),
			        (SELECT count(*) FROM public.subscriptions s WHERE s.project_id = p.id AND s.status = 'beta_grant')
			   FROM public.projects p WHERE p.id = $1`, project,
		).Scan(&s.status, &s.endsAt, &s.remindedAt, &s.expired, &s.active, &s.beta); err != nil {
			t.Fatal(err)
		}
		return s
	}

	running := betaProject("running", "team", "active", false)
	if _, err := off.CreateCheckout(ctx, owner, running, "team"); !errors.Is(err, ErrTeamCheckoutDisabled) {
		t.Fatalf("Team checkout switched off: err = %v, want ErrTeamCheckoutDisabled", err)
	}
	if _, err := off.CreateCheckout(ctx, owner, running, "legal_team"); !errors.Is(err, ErrTeamCheckoutDisabled) && !errors.Is(err, ErrPlanNotPriced) && !errors.Is(err, ErrPlanNotForProject) {
		t.Fatalf("Legal Team checkout switched off: err = %v, want refused", err)
	}
	co, err := svc.CreateCheckout(ctx, owner, running, "team")
	if err != nil {
		t.Fatalf("checkout on a beta project: %v", err)
	}
	pay(running, co.SubscriptionID, "tr_beta_running", "team", price)
	if s := read(running); s.status != "active" || s.endsAt != nil || s.remindedAt != nil || s.active != 1 || s.beta != 0 {
		t.Errorf("running beta after payment = %+v, want active, no beta window, one active subscription, no beta record", s)
	}

	expired := betaProject("expired", "team", "suspended", true)
	co, err = svc.CreateCheckout(ctx, owner, expired, "team")
	if err != nil {
		t.Fatalf("checkout on a project the beta window suspended: %v", err)
	}
	pay(expired, co.SubscriptionID, "tr_beta_expired", "team", price)
	if s := read(expired); s.status != "active" || s.expired != nil || s.endsAt != nil || s.active != 1 || s.beta != 0 {
		t.Errorf("expired beta after payment = %+v, want reactivated with the beta window cleared", s)
	}
	var audits int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM public.audit_log WHERE project_id = $1 AND action = 'project.unsuspended'`, expired).Scan(&audits); err != nil || audits != 1 {
		t.Errorf("unsuspend audit entries = %d (%v), want 1", audits, err)
	}

	held := betaProject("held", "team", "suspended", false) // suspended by an admin
	if _, err := svc.CreateCheckout(ctx, owner, held, "team"); !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("checkout on a project suspended for another reason: err = %v, want ErrProjectNotFound", err)
	}

	// A beta project moved to Pro+ pays for Pro+ the same way, also
	// after the window suspended it.
	var proPlusPrice int
	if err := pool.QueryRow(ctx, `SELECT price_cents FROM public.plan_limits WHERE plan = 'pro_plus'`).Scan(&proPlusPrice); err != nil {
		t.Fatalf("Pro+ price: %v", err)
	}
	for _, c := range []struct {
		name, status string
		expired      bool
	}{{"pp-running", "active", false}, {"pp-expired", "suspended", true}} {
		id := betaProject(c.name, "pro_plus", c.status, c.expired)
		if _, err := off.CreateCheckout(ctx, owner, id, "pro_plus"); !errors.Is(err, ErrProPlusCheckoutDisabled) {
			t.Errorf("%s: Pro+ checkout switched off: err = %v, want ErrProPlusCheckoutDisabled", c.name, err)
		}
		if _, err := svc.CreateCheckout(ctx, owner, id, "team"); !errors.Is(err, ErrPlanNotForProject) {
			t.Errorf("%s: Team checkout on a Pro+ project: err = %v, want ErrPlanNotForProject", c.name, err)
		}
		co, err := svc.CreateCheckout(ctx, owner, id, "pro_plus")
		if err != nil {
			t.Fatalf("%s: Pro+ checkout on a beta project: %v", c.name, err)
		}
		pay(id, co.SubscriptionID, "tr_beta_"+c.name, "pro_plus", proPlusPrice)
		var plan string
		if err := pool.QueryRow(ctx, `SELECT plan FROM public.projects WHERE id = $1`, id).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		if s := read(id); s.status != "active" || s.endsAt != nil || s.expired != nil || s.active != 1 || s.beta != 0 || plan != "pro_plus" {
			t.Errorf("%s after payment = %+v plan %s, want active Pro+, beta window cleared, one active subscription", c.name, s, plan)
		}
	}
	ppHeld := betaProject("pp-held", "pro_plus", "suspended", false) // suspended by an admin
	if _, err := svc.CreateCheckout(ctx, owner, ppHeld, "pro_plus"); !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("Pro+ checkout on a project suspended for another reason: err = %v, want ErrProjectNotFound", err)
	}
}
