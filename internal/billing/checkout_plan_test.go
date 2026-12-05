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

func TestCheckPlanFitsProject(t *testing.T) {
	cases := []struct {
		plan, projectPlan string
		dedicatedDB       bool
		ok                bool
	}{
		{"pro", "free", false, true},         // Free → Pro, the normal upgrade
		{"pro", "pro", false, true},          // resubscribe after a cancel
		{"team", "free", false, false},       // would set plan=team on the shared cluster
		{"team", "pro", false, false},        // same, needs the upgrade copy
		{"legal_team", "free", false, false}, //
		{"team", "team", true, true},         // a Team project resubscribing after a cancel
		{"legal_team", "team", true, false},  // plan change between dedicated plans
		{"pro", "team", true, false},         // would set plan=pro on a dedicated project
		{"pro", "team", false, false},        // Team project whose database failed to provision
		{"team", "team", false, false},       // nothing to pay for until the database exists
		{"pro", "free", true, false},         // live dedicated row on a non-Team plan: leave alone
	}
	for _, c := range cases {
		err := checkPlanFitsProject(c.plan, c.projectPlan, c.dedicatedDB)
		if c.ok && err != nil {
			t.Errorf("plan %s on a %s project (dedicated=%v): err = %v, want nil", c.plan, c.projectPlan, c.dedicatedDB, err)
		}
		if !c.ok && !errors.Is(err, ErrPlanNotForProject) {
			t.Errorf("plan %s on a %s project (dedicated=%v): err = %v, want ErrPlanNotForProject", c.plan, c.projectPlan, c.dedicatedDB, err)
		}
	}
}

// End to end against the database: a checkout for Team on a shared
// project, or for Pro on a Team project, is refused before anything is
// written or sent to Mollie.
func TestCreateCheckout_PlanMustFitProject(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	svc := NewService(pool, client, Config{TeamCheckoutEnabled: true}, true)
	setTeamPrice(t, pool)

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_plan') RETURNING id`,
		"plan-fit-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles
		    (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Owner', 'Street 1', '10115', 'Berlin', 'DE')`, owner); err != nil {
		t.Fatal(err)
	}
	newProject := func(name, plan string) string {
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			 VALUES ($1, $2, $3, $4, $5, 'fr-par', $6, 'active') RETURNING id`,
			owner, name, "test-pf-"+name+"-"+u, "tenant_test_pf_"+name+"_"+u, "eurobase-test-pf-"+name+"-"+u, plan,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	free := newProject("free", "free")
	team := newProject("team", "team")
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.project_databases
		    (project_id, provider, provider_instance_id, host, port, database_name, username,
		     password_ciphertext, password_nonce, state)
		 VALUES ($1, 'scaleway', 'test-instance', 'db.invalid', 5432, 'rdb', 'owner', '\x00', '\x00', 'active')`,
		team); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		ids := []string{free, team}
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.project_databases WHERE project_id = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})

	// Pro+ has its own database: never on a shared project, never on a
	// Team project.
	for _, c := range []struct{ project, plan string }{{free, "team"}, {team, "pro"}, {free, "pro_plus"}, {team, "pro_plus"}} {
		if _, err := svc.CreateCheckout(ctx, owner, c.project, c.plan); !errors.Is(err, ErrPlanNotForProject) {
			t.Errorf("checkout %s on project %s: err = %v, want ErrPlanNotForProject", c.plan, c.project, err)
		}
	}
	var subs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.subscriptions WHERE project_id = ANY($1)`, []string{free, team}).Scan(&subs); err != nil {
		t.Fatal(err)
	}
	if subs != 0 || len(fake.createdPay) != 0 {
		t.Errorf("refused checkouts left %d subscriptions and %d Mollie payments, want none", subs, len(fake.createdPay))
	}

	// The allowed cases still go through.
	if _, err := svc.CreateCheckout(ctx, owner, free, "pro"); err != nil {
		t.Errorf("Pro on a Free project: %v", err)
	}
	if _, err := svc.CreateCheckout(ctx, owner, team, "team"); err != nil {
		t.Errorf("Team on its own Team project: %v", err)
	}
}

// setTeamPrice gives Team a price for the test (a fresh database has
// none) and puts the original back afterwards.
func setTeamPrice(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	ctx := context.Background()
	var orig *int
	if err := pool.QueryRow(ctx, `SELECT price_cents FROM public.plan_limits WHERE plan = 'team'`).Scan(&orig); err != nil {
		t.Skipf("plan_limits: %v", err)
	}
	if orig != nil {
		return *orig
	}
	if _, err := pool.Exec(ctx, `UPDATE public.plan_limits SET price_cents = 14900 WHERE plan = 'team'`); err != nil {
		t.Skipf("plan_limits: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE public.plan_limits SET price_cents = NULL WHERE plan = 'team'`)
	})
	return 14900
}

// The dedicated check must not follow the priced-plan list: a plan priced
// from plan_limits that isn't dedicated is a shared-cluster plan, and a
// dedicated plan stays refused for a shared project however it's priced.
func TestCheckPlanFitsProject_NotPricedPlans(t *testing.T) {
	dbPricedPlans["priced_shared_test"] = struct{}{}
	t.Cleanup(func() { delete(dbPricedPlans, "priced_shared_test") })
	if err := checkPlanFitsProject("priced_shared_test", "free", false); err != nil {
		t.Fatalf("priced, non-dedicated plan on a shared project: %v, want nil", err)
	}
	if err := checkPlanFitsProject("priced_shared_test", "team", true); !errors.Is(err, ErrPlanNotForProject) {
		t.Fatalf("priced, non-dedicated plan on a Team project: %v, want ErrPlanNotForProject", err)
	}
}
