package billing

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type pendingResumeFixture struct {
	pool      *pgxpool.Pool
	fake      *fakeMollie
	svc       *Service
	creator   *fakeCreator
	owner     string
	slug      string
	pendingID string
	paymentID string
	amount    string
	alerts    *[]string
}

// pendingResumeFixture starts a Pro+ new-project checkout and leaves it
// unfinished: a pending row with its Mollie payment, no project yet.
func newPendingResumeFixture(t *testing.T) *pendingResumeFixture {
	t.Helper()
	pool := handoverTestDB(t)
	ctx := context.Background()
	fake, client := newFakeMollie(t)
	creator := &fakeCreator{pool: pool}
	svc := NewService(pool, client, Config{ProPlusCheckoutEnabled: true}, true).WithProjectCreator(creator)
	var alerts []string
	svc.opsAlert = func(title, _ string) { alerts = append(alerts, title) }

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_resume') RETURNING id`,
		"resume-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles
		    (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Resume Owner', 'Street 1', '10115', 'Berlin', 'DE')`, owner); err != nil {
		t.Fatal(err)
	}
	fx := &pendingResumeFixture{pool: pool, fake: fake, svc: svc, creator: creator, owner: owner, slug: "test-resume-" + u, alerts: &alerts}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, creator.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.pending_projects WHERE owner_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})

	res, err := svc.NewProjectCheckout(ctx, owner, NewProjectCheckoutRequest{Name: "Resume Co", Slug: fx.slug, Region: "fr-par", Plan: "pro_plus"})
	if err != nil {
		t.Fatalf("checkout: %v", err)
	}
	fx.pendingID = res.PendingProjectID
	if err := pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.pending_projects WHERE id = $1`, fx.pendingID).Scan(&fx.paymentID); err != nil {
		t.Fatalf("pending payment id: %v", err)
	}
	amount, _ := fake.createdPay[0]["amount"].(map[string]any)
	fx.amount, _ = amount["value"].(string)
	return fx
}

func (fx *pendingResumeFixture) setPayment(status string, extra map[string]any) {
	p := map[string]any{
		"status": status, "sequenceType": "first", "customerId": "cst_resume", "mandateId": "mdt_resume",
		"description": "Eurobase Pro+ — Resume Co (new project)",
		"amount":      map[string]any{"value": fx.amount, "currency": "EUR"}, "createdAt": time.Now().UTC(),
		"metadata": map[string]any{"pending_project_id": fx.pendingID, "plan_code": "pro_plus", "owner_id": fx.owner},
	}
	if status == "paid" {
		p["paidAt"] = time.Now().UTC().Add(-30 * time.Minute)
	}
	for k, v := range extra {
		p[k] = v
	}
	fx.fake.setPayment(fx.paymentID, p)
}

func (fx *pendingResumeFixture) pendingExists(t *testing.T) bool {
	t.Helper()
	var n int
	if err := fx.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM public.pending_projects WHERE id = $1`, fx.pendingID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// The activation stopped after the project was created (the webhook
// answers 200 either way, so Mollie doesn't retry): the sweep's resume
// adopts that project and records its subscription and invoice.
func TestResumePendingActivation_FinishesAfterProjectCreated(t *testing.T) {
	fx := newPendingResumeFixture(t)
	ctx := context.Background()
	fx.setPayment("paid", nil)
	// The first attempt got as far as creating the project.
	projectID, err := fx.creator.CreateProjectForBilling(ctx, fx.owner, "", "Resume Co", fx.slug, "fr-par", "pro_plus", nil, false)
	if err != nil {
		t.Fatal(err)
	}

	if err := fx.svc.ResumePendingActivation(ctx, fx.pendingID, fx.paymentID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(fx.creator.plans) != 1 {
		t.Errorf("project created %d times, want once (adopted on resume)", len(fx.creator.plans))
	}
	var status, plan string
	if err := fx.pool.QueryRow(ctx,
		`SELECT status, plan FROM public.subscriptions WHERE project_id = $1 AND mollie_payment_id = $2`,
		projectID, fx.paymentID).Scan(&status, &plan); err != nil {
		t.Fatalf("subscription: %v", err)
	}
	if status != "active" || plan != "pro_plus" {
		t.Errorf("subscription = %s/%s, want active/pro_plus", status, plan)
	}
	var invoiceStatus string
	if err := fx.pool.QueryRow(ctx, `SELECT status FROM public.invoices WHERE mollie_payment_id = $1`, fx.paymentID).Scan(&invoiceStatus); err != nil || invoiceStatus != "paid" {
		t.Errorf("invoice = %q (%v), want paid", invoiceStatus, err)
	}
	if fx.pendingExists(t) {
		t.Error("pending row kept after the activation finished")
	}
	if len(fx.fake.refunded) != 0 {
		t.Errorf("refunds = %v, want none", fx.fake.refunded)
	}
	if len(*fx.alerts) != 1 || (*fx.alerts)[0] != "Unfinished checkout completed" {
		t.Errorf("alerts = %v", *fx.alerts)
	}

	// A second resume (row already gone in practice) changes nothing.
	if err := fx.svc.ResumePendingActivation(ctx, fx.pendingID, fx.paymentID); err != nil {
		t.Fatalf("second resume: %v", err)
	}
	var subs int
	_ = fx.pool.QueryRow(ctx, `SELECT count(*) FROM public.subscriptions WHERE project_id = $1`, projectID).Scan(&subs)
	if subs != 1 {
		t.Errorf("subscriptions = %d, want 1", subs)
	}
}

// The payment arrived but nothing was created: resume creates the project.
func TestResumePendingActivation_CreatesProject(t *testing.T) {
	fx := newPendingResumeFixture(t)
	ctx := context.Background()
	fx.setPayment("paid", nil)
	if err := fx.svc.ResumePendingActivation(ctx, fx.pendingID, fx.paymentID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(fx.creator.ids) != 1 || fx.creator.plans[0] != "pro_plus" {
		t.Fatalf("projects created = %v, want one pro_plus", fx.creator.plans)
	}
	if fx.pendingExists(t) {
		t.Error("pending row kept")
	}
}

// A payment that is still open, failed, or was refunded / charged back.
func TestResumePendingActivation_PaymentStates(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		status      string
		extra       map[string]any
		keepPending bool
		alert       string
	}{
		"open":                    {status: "open", keepPending: true},
		"paid moments ago":        {status: "paid", extra: map[string]any{"paidAt": time.Now().UTC()}, keepPending: true},
		"refund not paid out yet": {status: "paid", extra: map[string]any{"amountRemaining": map[string]any{"value": "0.00", "currency": "EUR"}}, alert: "Unfinished checkout dropped"},
		"expired":                 {status: "expired"},
		"refunded":                {status: "paid", extra: map[string]any{"amountRefunded": map[string]any{"value": "@", "currency": "EUR"}}, alert: "Unfinished checkout dropped"},
		"charged back":            {status: "paid", extra: map[string]any{"amountChargedBack": map[string]any{"value": "@", "currency": "EUR"}}, alert: "Unfinished checkout dropped"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx := newPendingResumeFixture(t)
			for k, v := range tc.extra {
				if m, ok := v.(map[string]any); ok && k != "amountRemaining" {
					m["value"] = fx.amount
				}
			}
			fx.setPayment(tc.status, tc.extra)
			if err := fx.svc.ResumePendingActivation(ctx, fx.pendingID, fx.paymentID); err != nil {
				t.Fatalf("resume: %v", err)
			}
			if len(fx.creator.plans) != 0 {
				t.Errorf("project created for a %s payment", name)
			}
			if got := fx.pendingExists(t); got != tc.keepPending {
				t.Errorf("pending row kept = %v, want %v", got, tc.keepPending)
			}
			if len(fx.fake.refunded) != 0 {
				t.Errorf("refunds = %v, want none", fx.fake.refunded)
			}
			if tc.alert == "" && len(*fx.alerts) != 0 || tc.alert != "" && (len(*fx.alerts) != 1 || (*fx.alerts)[0] != tc.alert) {
				t.Errorf("alerts = %v, want %q", *fx.alerts, tc.alert)
			}
		})
	}
}

// A checkout the activation refunds (here: the price changed since the
// checkout) drops its pending row, so the sweep doesn't resume it again.
func TestNewProjectActivation_RefundDropsPending(t *testing.T) {
	fx := newPendingResumeFixture(t)
	ctx := context.Background()
	fx.amount = "1.00"
	fx.setPayment("paid", nil)
	if err := fx.svc.ProcessMollieWebhook(ctx, fx.paymentID); err == nil {
		t.Fatal("webhook for a changed price: no error")
	}
	if len(fx.fake.refunded) != 1 {
		t.Fatalf("refunds = %v, want one", fx.fake.refunded)
	}
	if fx.pendingExists(t) {
		t.Error("pending row kept after the refund")
	}
}

// The sweep resumes only rows with a payment that are older than a
// webhook round trip.
func TestPendingSweep_ResumesStaleRows(t *testing.T) {
	fx := newPendingResumeFixture(t)
	ctx := context.Background()
	var resumed []string
	sweeper := NewPendingSweeper(fx.pool).WithResume(func(_ context.Context, pendingID, paymentID string) error {
		if pendingID == fx.pendingID {
			resumed = append(resumed, paymentID)
		}
		return nil
	})
	sweeper.RunSweep(ctx)
	if len(resumed) != 0 {
		t.Fatalf("fresh row resumed: %v", resumed)
	}
	if _, err := fx.pool.Exec(ctx,
		`UPDATE public.pending_projects SET created_at = now() - interval '20 minutes' WHERE id = $1`, fx.pendingID); err != nil {
		t.Fatal(err)
	}
	sweeper.RunSweep(ctx)
	if len(resumed) != 1 || resumed[0] != fx.paymentID {
		t.Errorf("resumed = %v, want [%s]", resumed, fx.paymentID)
	}
}

// A refund on resume after an earlier attempt already created the project
// (here: the price changed meanwhile) tells ops the project is left over.
func TestNewProjectActivation_RefundLeavingProjectAlerts(t *testing.T) {
	fx := newPendingResumeFixture(t)
	ctx := context.Background()
	projectID, err := fx.creator.CreateProjectForBilling(ctx, fx.owner, "", "Resume Co", fx.slug, "fr-par", "pro_plus", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	fx.amount = "1.00"
	fx.setPayment("paid", nil)
	if err := fx.svc.ResumePendingActivation(ctx, fx.pendingID, fx.paymentID); err == nil {
		t.Fatal("resume for a changed price: no error")
	}
	if len(fx.fake.refunded) != 1 || fx.pendingExists(t) {
		t.Fatalf("refunds = %v, pending kept = %v; want one refund, row dropped", fx.fake.refunded, fx.pendingExists(t))
	}
	if len(*fx.alerts) != 1 || (*fx.alerts)[0] != "Refunded checkout left a project" {
		t.Errorf("alerts = %v (project %s)", *fx.alerts, projectID)
	}
}

// Rows older than a week are left to ops (logged), not resumed.
func TestPendingSweep_SkipsOldRows(t *testing.T) {
	fx := newPendingResumeFixture(t)
	ctx := context.Background()
	if _, err := fx.pool.Exec(ctx,
		`UPDATE public.pending_projects SET created_at = now() - interval '8 days' WHERE id = $1`, fx.pendingID); err != nil {
		t.Fatal(err)
	}
	var resumed int
	NewPendingSweeper(fx.pool).WithResume(func(_ context.Context, pendingID, _ string) error {
		if pendingID == fx.pendingID {
			resumed++
		}
		return nil
	}).RunSweep(ctx)
	if resumed != 0 {
		t.Errorf("an 8-day-old row was resumed")
	}
}
