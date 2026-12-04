package billing

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// allMail keeps every mail sent, by recipient.
type allMail struct{ bodies map[string][]string }

func (m *allMail) SendRaw(_ context.Context, to, _, body string) error {
	if m.bodies == nil {
		m.bodies = map[string][]string{}
	}
	m.bodies[to] = append(m.bodies[to], body)
	return nil
}

type endFixture struct {
	owner, project, sub string
}

// seedDedicatedEnd creates an owner with a project on plan and a
// subscription in subStatus. canceledAt marks an end-of-period cancel
// whose date has passed.
func seedDedicatedEnd(t *testing.T, pool *pgxpool.Pool, plan, subStatus string, canceled bool) endFixture {
	t.Helper()
	ctx := context.Background()
	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var fx endFixture
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, mollie_customer_id) VALUES ($1, 'cst_end') RETURNING id`,
		"end-"+u+"@eurobase.app").Scan(&fx.owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	slug := "test-end-" + u
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		 VALUES ($1, 'End Co', $2, $3, $4, 'fr-par', $5, 'active') RETURNING id`,
		fx.owner, slug, "tenant_"+slug, "eurobase-"+slug, plan).Scan(&fx.project); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO public.subscriptions
		    (project_id, mollie_customer_id, mollie_subscription_id, plan, price_cents,
		     currency, billing_interval, status, started_at, next_charge_at, canceled_at, past_due_since)
		 VALUES ($1, 'cst_end', NULL, $2, 14900, 'EUR', '1 month', $3, now() - interval '40 days',
		         now() - interval '1 hour', CASE WHEN $4 THEN now() - interval '10 days' END,
		         CASE WHEN $3 = 'past_due' THEN now() - interval '30 days' END)
		 RETURNING id`,
		fx.project, plan, subStatus, canceled).Scan(&fx.sub); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = $1`, fx.project)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, fx.project)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, fx.owner)
	})
	return fx
}

type endState struct {
	status, subStatus string
	billingSuspended  bool
	deleteAfter       *time.Time
}

func readEndState(t *testing.T, pool *pgxpool.Pool, fx endFixture) endState {
	t.Helper()
	var s endState
	if err := pool.QueryRow(context.Background(),
		`SELECT p.status, s.status, p.billing_suspended_at IS NOT NULL, p.data_delete_after
		   FROM public.projects p JOIN public.subscriptions s ON s.project_id = p.id
		  WHERE p.id = $1 AND s.id = $2`, fx.project, fx.sub,
	).Scan(&s.status, &s.subStatus, &s.billingSuspended, &s.deleteAfter); err != nil {
		t.Fatal(err)
	}
	return s
}

// The sweep ends a Team subscription (end-of-period cancel reached, or
// past_due too long): subscription expired, project suspended with a
// deletion date 30 days out, owner mailed. A Pro project in the same
// state still drops to Free.
func TestDowngradeSweep_EndsTeamSubscription(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT data_delete_after FROM public.projects LIMIT 0`); err != nil {
		t.Skipf("migration 000172 not applied: %v", err)
	}
	_, client := newFakeMollie(t)

	for _, c := range []struct {
		name, subStatus string
		canceled        bool
		reason          string
	}{
		{"end of period", "active", true, "end_of_period_cancel"},
		{"past due", "past_due", false, "past_due_grace_elapsed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			mailer := &allMail{}
			svc := NewDowngradeService(pool, client, mailer, "")
			team := seedDedicatedEnd(t, pool, "team", c.subStatus, c.canceled)
			pro := seedDedicatedEnd(t, pool, "pro", c.subStatus, c.canceled)
			svc.RunSweep(ctx)

			got := readEndState(t, pool, team)
			if got.subStatus != "expired" || got.status != "suspended" || !got.billingSuspended || got.deleteAfter == nil {
				t.Fatalf("team after sweep = %+v, want expired / suspended by billing / deletion date", got)
			}
			if d := time.Until(*got.deleteAfter); d < 29*24*time.Hour || d > 31*24*time.Hour {
				t.Errorf("deletion in %v, want ~30 days", d)
			}
			var plan string
			if err := pool.QueryRow(ctx, `SELECT plan FROM public.projects WHERE id = $1`, team.project).Scan(&plan); err != nil || plan != "team" {
				t.Errorf("team project plan = %q (%v), want team", plan, err)
			}
			teamMail := mailer.bodies[ownerEmail(t, pool, team)]
			if len(teamMail) != 1 || !contains(teamMail[0], "pg_dump") {
				t.Errorf("team owner mails = %d, want one with the export hint", len(teamMail))
			}

			if err := pool.QueryRow(ctx, `SELECT plan FROM public.projects WHERE id = $1`, pro.project).Scan(&plan); err != nil || plan != "free" {
				t.Errorf("pro project plan = %q (%v), want free", plan, err)
			}
			if p := readEndState(t, pool, pro); p.status != "active" || p.deleteAfter != nil {
				t.Errorf("pro project = %+v, want active and no deletion date", p)
			}

			// A second sweep changes nothing (dates kept, no second mail).
			svc.RunSweep(ctx)
			again := readEndState(t, pool, team)
			if !again.deleteAfter.Equal(*got.deleteAfter) || len(mailer.bodies[ownerEmail(t, pool, team)]) != 1 {
				t.Errorf("second sweep changed the deletion date or mailed again")
			}
		})
	}
}

// endDedicatedPlan leaves alone a comped project, one with a confirmed
// successor subscription, and one suspended for another reason; an
// unconfirmed scheduled checkout doesn't count.
func TestEndDedicatedPlan_Guards(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT data_delete_after FROM public.projects LIMIT 0`); err != nil {
		t.Skipf("migration 000172 not applied: %v", err)
	}
	end := func(project string) *time.Time {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE public.subscriptions SET status = 'expired' WHERE project_id = $1 AND status = 'active'`, project); err != nil {
			t.Fatal(err)
		}
		d, err := endDedicatedPlan(ctx, tx, project)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return d
	}

	comped := seedDedicatedEnd(t, pool, "team", "active", true)
	if _, err := pool.Exec(ctx, `UPDATE public.projects SET comped_until = now() + interval '30 days' WHERE id = $1`, comped.project); err != nil {
		t.Fatal(err)
	}
	if d := end(comped.project); d != nil {
		t.Errorf("comped project got a deletion date")
	}

	other := seedDedicatedEnd(t, pool, "team", "active", true)
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.subscriptions (project_id, mollie_customer_id, mollie_subscription_id, plan, price_cents, currency, billing_interval, status, starts_at)
		 VALUES ($1, 'cst_end', 'sub_next', 'team', 14900, 'EUR', '1 month', 'scheduled', now() + interval '1 day')`, other.project); err != nil {
		t.Fatal(err)
	}
	if d := end(other.project); d != nil {
		t.Errorf("project with a scheduled successor got a deletion date")
	}

	adminSuspended := seedDedicatedEnd(t, pool, "team", "active", true)
	if _, err := pool.Exec(ctx, `UPDATE public.projects SET status = 'suspended' WHERE id = $1`, adminSuspended.project); err != nil {
		t.Fatal(err)
	}
	if d := end(adminSuspended.project); d != nil {
		t.Error("a project suspended for another reason was scheduled for deletion")
	}

	// An unconfirmed scheduled checkout (no Mollie subscription) doesn't
	// keep the project.
	abandoned := seedDedicatedEnd(t, pool, "team", "active", true)
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.subscriptions (project_id, mollie_customer_id, plan, price_cents, currency, billing_interval, status, starts_at)
		 VALUES ($1, 'cst_end', 'team', 14900, 'EUR', '1 month', 'scheduled', now() + interval '1 day')`, abandoned.project); err != nil {
		t.Fatal(err)
	}
	if d := end(abandoned.project); d == nil {
		t.Error("an unconfirmed scheduled checkout kept the project from ending")
	}

	// Paying again: billing's suspension is lifted, another one stays;
	// both lose the deletion date.
	billing := seedDedicatedEnd(t, pool, "team", "active", true)
	if d := end(billing.project); d == nil {
		t.Fatal("no deletion date")
	}
	for _, fx := range []endFixture{billing, adminSuspended} { // adminSuspended: no dates, a payment changes nothing
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := reactivateAfterPlanEnd(ctx, tx, fx.project); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if s := readEndState(t, pool, billing); s.status != "active" || s.deleteAfter != nil {
		t.Errorf("after paying again = %+v, want active, no deletion date", s)
	}
	if s := readEndState(t, pool, adminSuspended); s.status != "suspended" {
		t.Errorf("admin-suspended after reactivation = %+v, want still suspended", s)
	}
}

func ownerEmail(t *testing.T, pool *pgxpool.Pool, fx endFixture) string {
	t.Helper()
	var e string
	if err := pool.QueryRow(context.Background(), `SELECT email FROM platform_users WHERE id = $1`, fx.owner).Scan(&e); err != nil {
		t.Fatal(err)
	}
	return e
}

// The owner of an ended Team project subscribes again through the normal
// checkout: the confirmed payment reactivates the project and cancels the
// deletion.
func TestResubscribe_ReactivatesEndedTeamProject(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT data_delete_after FROM public.projects LIMIT 0`); err != nil {
		t.Skipf("migration 000172 not applied: %v", err)
	}
	price := setTeamPrice(t, pool)
	fake, client := newFakeMollie(t)
	svc := NewService(pool, client, Config{TeamCheckoutEnabled: true}, true)

	fx := seedDedicatedEnd(t, pool, "team", "past_due", false)
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.billing_profiles
		    (platform_user_id, entity_type, legal_name, street_address, postal_code, city, country)
		 VALUES ($1, 'individual', 'Owner', 'Street 1', '10115', 'Berlin', 'DE')`, fx.owner); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.project_databases
		    (project_id, provider, provider_instance_id, host, port, database_name, username,
		     password_ciphertext, password_nonce, state)
		 VALUES ($1, 'scaleway', 'test-instance', 'db.invalid', 5432, 'rdb', 'owner', '\x00', '\x00', 'active')`,
		fx.project); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.invoices WHERE project_id = $1`, fx.project)
		_, _ = pool.Exec(ctx, `DELETE FROM public.project_databases WHERE project_id = $1`, fx.project)
		_, _ = pool.Exec(ctx, `DELETE FROM public.billing_profiles WHERE platform_user_id = $1`, fx.owner)
	})

	NewDowngradeService(pool, client, nil, "").RunSweep(ctx)
	if s := readEndState(t, pool, fx); s.status != "suspended" || s.deleteAfter == nil {
		t.Fatalf("after the sweep = %+v, want suspended with a deletion date", s)
	}

	co, err := svc.CreateCheckout(ctx, fx.owner, fx.project, "team")
	if err != nil {
		t.Fatalf("checkout on the ended Team project: %v", err)
	}
	fake.setPayment("tr_again", map[string]any{
		"status": "paid", "sequenceType": "first", "customerId": "cst_end", "mandateId": "mdt_again",
		"amount":    map[string]any{"value": fmt.Sprintf("%d.%02d", price/100, price%100), "currency": "EUR"},
		"createdAt": time.Now().UTC(), "paidAt": time.Now().UTC(),
		"metadata": map[string]any{"subscription_id": co.SubscriptionID, "project_id": fx.project, "plan_code": "team"},
	})
	if err := svc.ProcessMollieWebhook(ctx, "tr_again"); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	var status string
	var deleteAfter *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT status, data_delete_after FROM public.projects WHERE id = $1`, fx.project,
	).Scan(&status, &deleteAfter); err != nil {
		t.Fatal(err)
	}
	if status != "active" || deleteAfter != nil {
		t.Errorf("after paying again: status %s, deletion %v; want active, none", status, deleteAfter)
	}
}

// A renewal that went through after the sweep selected a past-due
// subscription: the subscription is left running and the project active.
func TestEndDedicatedOne_RenewedMeanwhile(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT data_delete_after FROM public.projects LIMIT 0`); err != nil {
		t.Skipf("migration 000172 not applied: %v", err)
	}
	fake, client := newFakeMollie(t)
	fx := seedDedicatedEnd(t, pool, "team", "active", false) // already paid again
	svc := NewDowngradeService(pool, client, &allMail{}, "")
	sub := fx.sub
	svc.endDedicatedOne(ctx, downgradeCandidate{
		ProjectID: fx.project, ProjectName: "End Co", Plan: "team",
		SubscriptionID: &sub, SubStatus: "past_due",
		MollieSubscriptionID: strPtr("sub_live"), MollieCustomerID: strPtr("cst_end"),
	}, "past_due_grace_elapsed")
	if s := readEndState(t, pool, fx); s.subStatus != "active" || s.status != "active" || s.deleteAfter != nil {
		t.Errorf("after a stale candidate = %+v, want untouched", s)
	}
	if len(fake.canceledSubs) != 0 {
		t.Errorf("mollie subscription cancelled for a renewed subscription: %v", fake.canceledSubs)
	}
}

func strPtr(s string) *string { return &s }
