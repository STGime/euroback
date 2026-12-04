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

// fakeCreator stands in for TenantService.CreateProjectForBilling: it
// inserts the project row on the plan it was asked for.
type fakeCreator struct {
	pool  *pgxpool.Pool
	plans []string
	ids   []string
}

func (f *fakeCreator) CreateProjectForBilling(ctx context.Context, ownerID, _, name, slug, region, plan string, _ *string, _ bool) (string, error) {
	f.plans = append(f.plans, plan)
	var id string
	err := f.pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'active') RETURNING id`,
		ownerID, name, slug, "tenant_"+slug, "eurobase-"+slug, region, plan,
	).Scan(&id)
	if err == nil {
		f.ids = append(f.ids, id)
	}
	return id, err
}

// A new Team project through checkout: refused without Team beta access;
// with it, the payment is Team's price and the confirmed payment creates
// the project on Team with an active Team subscription.
func TestNewProjectCheckout_Team(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	creator := &fakeCreator{pool: pool}
	svc := NewService(pool, client, Config{TeamCheckoutEnabled: true}, true).WithProjectCreator(creator)
	price := setTeamPrice(t, pool)
	teamPrice := &price

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_team') RETURNING id`,
		"team-co-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles
		    (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Team Owner', 'Street 1', '10115', 'Berlin', 'DE')`, owner); err != nil {
		t.Fatal(err)
	}
	slug := "test-team-co-" + u
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.pending_projects WHERE owner_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})
	req := NewProjectCheckoutRequest{Name: "Team Co", Slug: slug, Region: "fr-par", Plan: "team"}

	// Switched off (the default): refused for everyone, beta or not.
	off := NewService(pool, client, Config{}, true).WithProjectCreator(creator)
	if _, err := pool.Exec(ctx, `UPDATE platform_users SET team_beta_access = true WHERE id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := off.NewProjectCheckout(ctx, owner, req); !errors.Is(err, ErrTeamCheckoutDisabled) {
		t.Fatalf("Team checkout switched off: err = %v, want ErrTeamCheckoutDisabled", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE platform_users SET team_beta_access = false WHERE id = $1`, owner); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.NewProjectCheckout(ctx, owner, req); !errors.Is(err, ErrTeamBetaRequired) {
		t.Fatalf("Team checkout without beta access: err = %v, want ErrTeamBetaRequired", err)
	}
	if len(fake.createdPay) != 0 {
		t.Fatalf("refused checkout created %d Mollie payments", len(fake.createdPay))
	}
	if _, err := svc.NewProjectCheckout(ctx, owner, NewProjectCheckoutRequest{Name: "L", Slug: slug, Region: "fr-par", Plan: "legal_team"}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("Legal Team checkout: err = %v, want ErrInvalidPlan", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE platform_users SET team_beta_access = true WHERE id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	res, err := svc.NewProjectCheckout(ctx, owner, req)
	if err != nil {
		t.Fatalf("Team checkout with beta access: %v", err)
	}
	if len(fake.createdPay) != 1 {
		t.Fatalf("Mollie payments = %d, want 1", len(fake.createdPay))
	}
	amount, _ := fake.createdPay[0]["amount"].(map[string]any)
	if want := fmt.Sprintf("%d.%02d", *teamPrice/100, *teamPrice%100); amount["value"] != want {
		t.Errorf("first payment amount = %v, want %s", amount["value"], want)
	}

	fake.setPayment("tr_team", map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": "cst_team", "mandateId": "mdt_team",
		"description": "Eurobase team — Team Co (new project)",
		"amount":      map[string]any{"value": amount["value"], "currency": "EUR"}, "createdAt": time.Now().UTC(),
		"paidAt":   time.Now().UTC(),
		"metadata": map[string]any{"pending_project_id": res.PendingProjectID, "plan_code": "team", "owner_id": owner},
	})
	if err := svc.ProcessMollieWebhook(ctx, "tr_team"); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	if len(creator.plans) != 1 || creator.plans[0] != "team" {
		t.Fatalf("project creator calls = %v, want one for team", creator.plans)
	}
	var subPlan, subStatus string
	var subPrice int
	if err := pool.QueryRow(ctx,
		`SELECT plan, status, price_cents FROM public.subscriptions WHERE project_id = $1`, creator.ids[0],
	).Scan(&subPlan, &subStatus, &subPrice); err != nil {
		t.Fatal(err)
	}
	if subPlan != "team" || subStatus != "active" || subPrice != *teamPrice {
		t.Errorf("subscription = %s/%s/%d, want team/active/%d", subPlan, subStatus, subPrice, *teamPrice)
	}
	if len(fake.refunded) != 0 {
		t.Errorf("refunds = %v, want none", fake.refunded)
	}
}

// The webhook's adopt branch (a project left by a crashed earlier attempt)
// only adopts a project on the plan paid for; a project the owner created
// under that slug on another plan meanwhile gets the payment refunded.
func TestNewProjectActivation_AdoptOnlySamePlan(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	creator := &fakeCreator{pool: pool}
	svc := NewService(pool, client, Config{}, true).WithProjectCreator(creator)

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner, pendingID, projectID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_adopt') RETURNING id`,
		"adopt-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	slug := "test-adopt-" + u
	if err := pool.QueryRow(ctx,
		`INSERT INTO public.pending_projects (owner_id, name, slug, region, plan) VALUES ($1, 'Adopt', $2, 'fr-par', 'pro') RETURNING id`,
		owner, slug).Scan(&pendingID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		 VALUES ($1, 'Adopt', $2, $3, $4, 'fr-par', 'free', 'active') RETURNING id`,
		owner, slug, "tenant_"+slug, "eurobase-"+slug).Scan(&projectID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.pending_projects WHERE owner_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})
	fake.setPayment("tr_adopt", map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": "cst_adopt", "mandateId": "mdt_adopt",
		"amount": map[string]any{"value": "25.00", "currency": "EUR"}, "createdAt": time.Now().UTC(),
		"metadata": map[string]any{"pending_project_id": pendingID, "plan_code": "pro", "owner_id": owner},
	})
	if err := svc.ProcessMollieWebhook(ctx, "tr_adopt"); err == nil {
		t.Fatal("webhook adopted a Free project for a Pro payment, want an error")
	}
	if len(fake.refunded) != 1 || fake.refunded[0] != "tr_adopt" {
		t.Errorf("refunds = %v, want tr_adopt", fake.refunded)
	}
	var subs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.subscriptions WHERE project_id = $1`, projectID).Scan(&subs); err != nil {
		t.Fatal(err)
	}
	if subs != 0 || len(creator.plans) != 0 {
		t.Errorf("subscriptions = %d, project creator calls = %d, want none", subs, len(creator.plans))
	}
}

// A payment whose amount isn't the plan's current price (the price changed
// between checkout and payment) is refunded; no project, no subscription.
func TestNewProjectActivation_RefundsWhenPriceChanged(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	creator := &fakeCreator{pool: pool}
	svc := NewService(pool, client, Config{}, true).WithProjectCreator(creator)

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner, pendingID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_price') RETURNING id`,
		"price-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO public.pending_projects (owner_id, name, slug, region, plan) VALUES ($1, 'Price', $2, 'fr-par', 'pro') RETURNING id`,
		owner, "test-price-"+u).Scan(&pendingID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.pending_projects WHERE owner_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})
	fake.setPayment("tr_price", map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": "cst_price", "mandateId": "mdt_price",
		"amount": map[string]any{"value": "19.00", "currency": "EUR"}, "createdAt": time.Now().UTC(),
		"metadata": map[string]any{"pending_project_id": pendingID, "plan_code": "pro", "owner_id": owner},
	})
	if err := svc.ProcessMollieWebhook(ctx, "tr_price"); err == nil {
		t.Fatal("webhook accepted a payment that doesn't match the price, want an error")
	}
	if len(fake.refunded) != 1 || fake.refunded[0] != "tr_price" {
		t.Errorf("refunds = %v, want tr_price", fake.refunded)
	}
	if len(creator.plans) != 0 {
		t.Errorf("project creator calls = %v, want none", creator.plans)
	}
}
