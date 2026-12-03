package tenant

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestTeamEndedCleanup_DB: once a suspended Team project's retention is
// over it is deleted (owner mailed, ops alerted); a week before, the owner
// is reminded once. Projects that are active again, not on a dedicated
// plan, or paid for again are left alone.
func TestTeamEndedCleanup_DB(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT data_delete_after FROM public.projects LIMIT 0`); err != nil {
		t.Skipf("migration 000172 not applied: %v", err)
	}
	uid := insertTestPlatformUser(t, pool, "team-ended@test.eurobase.local")
	u := time.Now().UnixNano()
	mk := func(name, plan, status, deleteIn string) string {
		slug := fmt.Sprintf("test-ended-%s-%d", name, u)
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status,
			                       billing_suspended_at, subscription_ended_at, data_delete_after)
			 VALUES ($1, $2, $3, $4, $5, 'fr-par', $6, $7, now(), now(), now() + $8::interval) RETURNING id`,
			uid, name, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug, plan, status, deleteIn,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM public.subscriptions WHERE project_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, id)
		})
		return id
	}
	due := mk("due", "team", "suspended", "-1 hour")
	soon := mk("soon", "team", "suspended", "3 days")
	later := mk("later", "team", "suspended", "20 days")
	active := mk("active", "team", "active", "-1 hour")
	pro := mk("pro", "pro", "suspended", "-1 hour")
	paid := mk("paid", "team", "suspended", "-1 hour")
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.subscriptions (project_id, mollie_customer_id, plan, price_cents, currency, billing_interval, status)
		 VALUES ($1, 'cst_x', 'team', 14900, 'EUR', '1 month', 'incomplete')`, paid); err != nil {
		t.Fatal(err)
	}

	var deleted []string
	mailer := &fakeBetaMailer{}
	var alerts int
	job := &TeamEndedCleanup{
		Pool:       pool,
		Delete:     func(_ context.Context, id string) error { deleted = append(deleted, id); return nil },
		Mailer:     mailer,
		OpsWebhook: "https://example.invalid/hook",
		SendDiscord: func(_, _ string, embed map[string]any) {
			if strings.Contains(embed["description"].(string), due) {
				alerts++
			}
		},
	}
	job.RunOnce(ctx)
	job.RunOnce(ctx) // a second pass neither reminds nor deletes again here

	ours := map[string]string{due: "due", soon: "soon", later: "later", active: "active", pro: "pro", paid: "paid"}
	var got []string
	for _, id := range deleted {
		if n, ok := ours[id]; ok {
			got = append(got, n)
		}
	}
	// The fake doesn't delete the row, so the second pass deletes again;
	// only "due" may ever be picked.
	for _, n := range got {
		if n != "due" {
			t.Errorf("deleted %q, want only due", n)
		}
	}
	if len(got) == 0 {
		t.Fatal("due project not deleted")
	}
	if alerts == 0 {
		t.Error("no ops alert for the deleted project")
	}

	reminded := func(id string) bool {
		var r bool
		if err := pool.QueryRow(ctx, `SELECT deletion_reminded_at IS NOT NULL FROM projects WHERE id = $1`, id).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if !reminded(soon) || reminded(later) || reminded(active) || reminded(pro) {
		t.Errorf("reminders: soon %v later %v active %v pro %v; want only soon",
			reminded(soon), reminded(later), reminded(active), reminded(pro))
	}
	var soonMails int
	for _, s := range mailer.subjects {
		if strings.Contains(s, "soon") && strings.Contains(s, "will be deleted") {
			soonMails++
		}
	}
	if soonMails != 1 {
		t.Errorf("reminder mails for soon = %d, want 1", soonMails)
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
