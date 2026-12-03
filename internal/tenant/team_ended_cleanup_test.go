package tenant

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/audit"
)

// TestTeamEndedCleanup_DB: a project billing suspended is deleted once its
// date has passed and its owner was reminded (ops alerted, audit written
// first); a project whose date passed without a reminder is reminded and
// its date moved a week out. Everything else is left alone: active again,
// suspended by an admin, not a dedicated plan, comped, or with any live or
// pending subscription.
func TestTeamEndedCleanup_DB(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT data_delete_after FROM public.projects LIMIT 0`); err != nil {
		t.Skipf("migration 000172 not applied: %v", err)
	}
	uid := insertTestPlatformUser(t, pool, "team-ended@test.eurobase.local")
	u := time.Now().UnixNano()
	type opt struct {
		plan, status, deleteIn string
		reminded, billing      bool
	}
	mk := func(name string, o opt) string {
		slug := fmt.Sprintf("test-ended-%s-%d", name, u)
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status,
			                       billing_suspended_at, subscription_ended_at, data_delete_after, deletion_reminded_at)
			 VALUES ($1, $2, $3, $4, $5, 'fr-par', $6, $7, CASE WHEN $9 THEN now() END, now(),
			         now() + $8::interval, CASE WHEN $10 THEN now() - interval '8 days' END) RETURNING id`,
			uid, name, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug,
			o.plan, o.status, o.deleteIn, o.billing, o.reminded,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM public.audit_log WHERE project_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM public.subscriptions WHERE project_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, id)
		})
		return id
	}
	due := opt{plan: "team", status: "suspended", deleteIn: "-1 hour", reminded: true, billing: true}
	ids := map[string]string{}
	ids["due"] = mk("due", due)
	ids["unreminded"] = mk("unreminded", opt{plan: "team", status: "suspended", deleteIn: "-1 hour", billing: true})
	ids["soon"] = mk("soon", opt{plan: "team", status: "suspended", deleteIn: "3 days", billing: true})
	ids["later"] = mk("later", opt{plan: "team", status: "suspended", deleteIn: "20 days", billing: true})
	ids["active"] = mk("active", opt{plan: "team", status: "active", deleteIn: "-1 hour", reminded: true, billing: true})
	ids["admin"] = mk("admin", opt{plan: "team", status: "suspended", deleteIn: "-1 hour", reminded: true})
	ids["pro"] = mk("pro", opt{plan: "pro", status: "suspended", deleteIn: "-1 hour", reminded: true, billing: true})
	ids["comped"] = mk("comped", due)
	if _, err := pool.Exec(ctx, `UPDATE projects SET comped_until = now() + interval '1 day' WHERE id = $1`, ids["comped"]); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{"incomplete", "active", "past_due", "scheduled", "beta_grant"} {
		id := mk("sub-"+st, due)
		ids["sub-"+st] = id
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.subscriptions (project_id, mollie_customer_id, plan, price_cents, currency, billing_interval, status, starts_at)
			 VALUES ($1, 'cst_x', 'team', 14900, 'EUR', '1 month', $2, CASE WHEN $2 = 'scheduled' THEN now() + interval '1 day' END)`,
			id, st); err != nil {
			t.Fatalf("seed %s subscription: %v", st, err)
		}
	}

	var deleted []string
	mailer := &fakeBetaMailer{}
	var alerts int
	job := &TeamEndedCleanup{
		Pool: pool,
		Delete: func(_ context.Context, id string) error {
			// The audit entry is written before the delete.
			var n int
			_ = pool.QueryRow(ctx, `SELECT count(*) FROM public.audit_log WHERE project_id = $1 AND action = 'project.deleted'`, id).Scan(&n)
			if n == 0 {
				t.Errorf("no audit entry before deleting %s", id)
			}
			deleted = append(deleted, id)
			_, err := pool.Exec(ctx, `UPDATE projects SET status = 'suspended', data_delete_after = NULL WHERE id = $1`, id)
			return err
		},
		Audit:      audit.NewService(pool),
		Mailer:     mailer,
		OpsWebhook: "https://example.invalid/hook",
		SendDiscord: func(_, _ string, embed map[string]any) {
			if strings.Contains(embed["description"].(string), ids["due"]) {
				alerts++
			}
		},
	}
	job.RunOnce(ctx)
	job.RunOnce(ctx)

	names := map[string]string{}
	for n, id := range ids {
		names[id] = n
	}
	var got []string
	for _, id := range deleted {
		if n, ok := names[id]; ok {
			got = append(got, n)
		}
	}
	if len(got) != 1 || got[0] != "due" {
		t.Fatalf("deleted %v, want only [due]", got)
	}
	if alerts != 1 {
		t.Errorf("ops alerts for due = %d, want 1", alerts)
	}

	state := func(n string) (reminded bool, deleteAfter *time.Time) {
		if err := pool.QueryRow(ctx,
			`SELECT deletion_reminded_at IS NOT NULL, data_delete_after FROM projects WHERE id = $1`, ids[n],
		).Scan(&reminded, &deleteAfter); err != nil {
			t.Fatal(err)
		}
		return
	}
	if r, d := state("unreminded"); !r || d == nil || time.Until(*d) < 6*24*time.Hour {
		t.Errorf("unreminded: reminded %v, date %v; want reminded and moved a week out", r, d)
	}
	if r, _ := state("soon"); !r {
		t.Error("soon not reminded")
	}
	for _, n := range []string{"later"} {
		if r, _ := state(n); r {
			t.Errorf("%s reminded", n)
		}
	}
	var st string
	for _, n := range []string{"active", "admin", "pro", "comped", "sub-incomplete", "sub-active", "sub-past_due", "sub-scheduled", "sub-beta_grant"} {
		if err := pool.QueryRow(ctx, `SELECT status FROM projects WHERE id = $1`, ids[n]).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st == "deleting" {
			t.Errorf("%s was claimed for deletion", n)
		}
	}
	reminders := 0
	for _, s := range mailer.subjects {
		if strings.Contains(s, "will be deleted") {
			reminders++
		}
	}
	if reminders != 2 { // soon + unreminded, once each
		t.Errorf("reminder mails = %d, want 2", reminders)
	}
}

// A checkout that opened a subscription first wins: the claim then finds
// the project no longer due. Once claimed, the project is 'deleting' and
// no longer matches what checkout accepts.
func TestTeamEndedCleanup_ClaimRespectsCheckout_DB(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT data_delete_after FROM public.projects LIMIT 0`); err != nil {
		t.Skipf("migration 000172 not applied: %v", err)
	}
	uid := insertTestPlatformUser(t, pool, "team-ended-claim@test.eurobase.local")
	slug := fmt.Sprintf("test-ended-claim-%d", time.Now().UnixNano())
	var id string
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status,
		                       billing_suspended_at, subscription_ended_at, data_delete_after, deletion_reminded_at)
		 VALUES ($1, 'Claim', $2, $3, $4, 'fr-par', 'team', 'suspended', now(), now(), now() - interval '1 hour', now() - interval '8 days')
		 RETURNING id`, uid, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.subscriptions WHERE project_id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, id)
	})
	job := &TeamEndedCleanup{Pool: pool}

	// Checkout holds the row (FOR SHARE) and inserts its subscription;
	// the claim waits, then sees it.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO public.subscriptions (project_id, mollie_customer_id, plan, price_cents, currency, billing_interval, status)
		 SELECT $1, 'cst_x', 'team', 14900, 'EUR', '1 month', 'incomplete'
		  WHERE EXISTS (SELECT 1 FROM public.projects WHERE id = $1 FOR SHARE)`, id); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool)
	go func() {
		ok, err := job.claim(ctx, id)
		if err != nil {
			t.Error(err)
		}
		done <- ok
	}()
	time.Sleep(200 * time.Millisecond)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if <-done {
		t.Fatal("claimed a project whose checkout committed first")
	}

	if _, err := pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if ok, err := job.claim(ctx, id); err != nil || !ok {
		t.Fatalf("claim of a due project: %v, %v", ok, err)
	}
	var checkoutWouldAccept bool
	if err := pool.QueryRow(ctx,
		`SELECT status = 'active' OR (status = 'suspended' AND billing_suspended_at IS NOT NULL) FROM projects WHERE id = $1`,
		id).Scan(&checkoutWouldAccept); err != nil {
		t.Fatal(err)
	}
	if checkoutWouldAccept {
		t.Error("a claimed project still matches what checkout accepts")
	}
}

func TestRenderTeamEndedMail(t *testing.T) {
	p := betaProject{id: "p1", name: "Acme <b>\r\nBcc: x", slug: "acme", endsAt: time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)}
	subject, body := renderTeamEndedMail(p, false)
	if strings.ContainsAny(subject, "\r\n") || !strings.Contains(subject, "5 January 2027") {
		t.Errorf("subject = %q", subject)
	}
	if strings.Contains(body, "<b>") || !strings.Contains(body, "pg_dump") {
		t.Errorf("reminder body escapes the name and mentions the export")
	}
	if subject, _ := renderTeamEndedMail(p, true); !strings.Contains(subject, "deleted") {
		t.Errorf("deleted subject = %q", subject)
	}
}
