package tenant

// Deletion of dedicated-database projects whose paid subscription ended
// (migration 000172). Billing suspends such a project and sets
// projects.data_delete_after (billing/dedicated_end.go); the worker runs
// TeamEndedCleanup hourly:
//
//   - TeamEndedReminderBefore the deletion, the owner gets one email
//     (deletion_reminded_at).
//   - Once data_delete_after has passed, the project is deleted with
//     DeleteProject (dedicated instance, storage, project row), the owner
//     gets an email and ops a Discord alert.
//
// Only projects that are still suspended, on a dedicated plan, not comped
// and without a live subscription are touched; paying again clears
// data_delete_after (billing.reactivateAfterPlanEnd).

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TeamEndedReminderBefore is when the owner is told the deletion is near.
const TeamEndedReminderBefore = 7 * 24 * time.Hour

// teamEndedDueSQL selects the projects the job may act on: suspended by
// billing (never by an admin or the beta window), still on a dedicated
// plan, not comped, nothing paid or being paid. 'deleting' is a project
// this job claimed whose delete failed (retried). $1 is the cut-off for
// data_delete_after.
const teamEndedDueSQL = `
	  FROM public.projects p
	  JOIN public.platform_users u ON u.id = p.owner_id
	 WHERE p.data_delete_after IS NOT NULL
	   AND p.data_delete_after <= $1
	   AND p.billing_suspended_at IS NOT NULL
	   AND p.status IN ('suspended', 'deleting')
	   AND p.plan IN ` + plans.DedicatedPlansSQL + `
	   AND (p.comped_until IS NULL OR p.comped_until < now())
	   AND NOT EXISTS (
	        SELECT 1 FROM public.subscriptions s
	         WHERE s.project_id = p.id
	           AND s.status IN ('incomplete', 'active', 'past_due', 'scheduled', 'beta_grant'))`

// TeamEndedCleanup reminds owners and deletes projects whose retention
// after the end of their subscription is over.
type TeamEndedCleanup struct {
	Pool        *pgxpool.Pool
	Delete      func(ctx context.Context, projectID string) error // TenantService.DeleteProject
	Mailer      BetaMailer                                        // nil: no owner emails
	Audit       *audit.Service
	OpsWebhook  string
	SendDiscord func(webhookURL, what string, embed map[string]any) // tests; default postDiscordAsync
}

// Start runs the job at startup and then every interval until ctx ends.
func (t *TeamEndedCleanup) Start(ctx context.Context, interval time.Duration) {
	go func() {
		t.RunOnce(ctx)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				t.RunOnce(ctx)
			}
		}
	}()
}

// RunOnce does one pass: reminders first, then deletions.
func (t *TeamEndedCleanup) RunOnce(ctx context.Context) {
	if t.Pool == nil {
		return
	}
	t.remind(ctx)
	t.deleteDue(ctx)
}

func (t *TeamEndedCleanup) remind(ctx context.Context) {
	// Claimed in the UPDATE, so two workers never mail twice. Every
	// deletion is preceded by a reminder at least TeamEndedReminderBefore
	// ahead: a date already closer (the job was down, a comp lapsed) is
	// moved out to that.
	rows, err := t.Pool.Query(ctx, `
		UPDATE public.projects q
		   SET deletion_reminded_at = now(),
		       data_delete_after = GREATEST(q.data_delete_after, now() + make_interval(secs => $2))
		  FROM (SELECT p.id, p.name, p.slug, u.email`+teamEndedDueSQL+`
		           AND p.status = 'suspended'
		           AND p.deletion_reminded_at IS NULL) d
		 WHERE q.id = d.id
		RETURNING d.id, d.name, d.slug, d.email, q.data_delete_after`,
		time.Now().Add(TeamEndedReminderBefore), TeamEndedReminderBefore.Seconds())
	if err != nil {
		slog.Error("team ended: reminder query failed", "error", err)
		return
	}
	list, err := scanBetaProjects(rows)
	if err != nil {
		slog.Error("team ended: reminder scan failed", "error", err)
		return
	}
	for _, p := range list {
		subject, body := renderTeamEndedMail(p, false)
		mailProjectOwner(ctx, t.Pool, t.Mailer, p, subject, body)
		slog.Info("team ended: deletion reminder sent", "project_id", p.id, "delete_after", p.endsAt)
	}
}

func (t *TeamEndedCleanup) deleteDue(ctx context.Context) {
	if t.Delete == nil {
		return
	}
	rows, err := t.Pool.Query(ctx,
		`SELECT p.id, p.name, p.slug, u.email, p.data_delete_after`+teamEndedDueSQL+`
		    AND p.deletion_reminded_at IS NOT NULL
		 ORDER BY p.data_delete_after LIMIT 20`, time.Now())
	if err != nil {
		slog.Error("team ended: due query failed", "error", err)
		return
	}
	list, err := scanBetaProjects(rows)
	if err != nil {
		slog.Error("team ended: due scan failed", "error", err)
		return
	}
	for _, p := range list {
		claimed, err := t.claim(ctx, p.id)
		if err != nil {
			slog.Error("team ended: claim failed", "project_id", p.id, "error", err)
			continue
		}
		if !claimed {
			continue // paid for, comped or reactivated since the list was read
		}
		// Before the delete: the audit row references the project.
		if t.Audit != nil {
			t.Audit.Log(ctx, p.id, "", "system", audit.ActionProjectDeleted,
				audit.WithTarget("project", p.id),
				audit.WithMetadata(map[string]interface{}{"slug": p.slug, "reason": "subscription ended, retention over"}))
		}
		if err := t.Delete(ctx, p.id); err != nil {
			slog.Error("team ended: project delete failed, retried next pass", "project_id", p.id, "error", err)
			continue
		}
		subject, body := renderTeamEndedMail(p, true)
		mailProjectOwner(ctx, t.Pool, t.Mailer, p, subject, body)
		t.alertOps(p)
		slog.Warn("team ended: project deleted after retention", "project_id", p.id, "slug", p.slug)
	}
}

// claim moves a due project to 'deleting' under its row lock, after
// checking again that it is still due. Checkout takes the same lock when it
// opens a subscription (billing.CreateCheckout), so either the checkout's
// row exists and the project is no longer due, or the project is
// 'deleting' and checkout refuses it: a payment can't land on a project
// that is being deleted.
func (t *TeamEndedCleanup) claim(ctx context.Context, projectID string) (bool, error) {
	tx, err := t.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM public.projects WHERE id = $1 FOR UPDATE`, projectID); err != nil {
		return false, err
	}
	// A separate statement after the lock: it sees what committed while
	// this transaction waited for it.
	var due bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1`+teamEndedDueSQL+` AND p.deletion_reminded_at IS NOT NULL AND p.id = $2)`,
		time.Now(), projectID).Scan(&due); err != nil || !due {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE public.projects SET status = 'deleting' WHERE id = $1`, projectID); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// alertOps pings ops: project slug and id only, no personal data.
func (t *TeamEndedCleanup) alertOps(p betaProject) {
	if t.OpsWebhook == "" {
		return
	}
	send := t.SendDiscord
	if send == nil {
		send = postDiscordAsync
	}
	send(t.OpsWebhook, "team_ended", map[string]any{
		"title":       "🗑️ Ended Team project deleted",
		"description": fmt.Sprintf("**%s** (`%s`): subscription ended, 30-day retention over; project, database and storage deleted.", p.slug, p.id),
		"color":       0xef4444,
	})
}

func renderTeamEndedMail(p betaProject, deleted bool) (subject, body string) {
	name := html.EscapeString(p.name)
	when := p.endsAt.UTC().Format("2 January 2006")
	if deleted {
		subject = fmt.Sprintf("Eurobase — %s has been deleted", mailSubjectName(p.name))
		return subject, renderOwnerMail("Project deleted",
			fmt.Sprintf("Your project <strong>%s</strong> has been deleted: its subscription ended and the 30 days we keep the data afterwards are over. "+
				"Its database, storage, functions and users are gone.", name),
			`If you have questions, write to <a href="mailto:contact@eurobase.app" style="color:#1d4ed8;">contact@eurobase.app</a>.`)
	}
	subject = fmt.Sprintf("Eurobase — %s will be deleted on %s", mailSubjectName(p.name), when)
	return subject, renderOwnerMail("Project deletion",
		fmt.Sprintf("Your project <strong>%s</strong> is suspended because its subscription ended. "+
			"It will be deleted on <strong>%s</strong>, with its database, storage, functions and users.", name, when),
		"Until then its database stays reachable on its connection URL, so you can copy your data (for example with <code>pg_dump</code>). "+
			`To keep the project, subscribe again on its billing page or write to <a href="mailto:contact@eurobase.app" style="color:#1d4ed8;">contact@eurobase.app</a>.`)
}

// TeamDatabaseFailedAlert returns the provision worker's OnFinalFailure
// hook: a Discord alert with the project's slug and id, whether it is
// paid for (a paying customer without a database: retry from Admin →
// Projects or refund), and a short error.
func TeamDatabaseFailedAlert(pool *pgxpool.Pool, webhookURL string) func(ctx context.Context, projectID string, err error) {
	return func(ctx context.Context, projectID string, cause error) {
		// Paid: a priced subscription exists. A project bought through
		// the new-project checkout gets its subscription row only after
		// its database job is queued, so a job failing at once (or a
		// failed subscription write) finds none yet: a Team project
		// without a beta window and without a beta grant was bought, or
		// is an early beta project from before the window existed.
		var slug string
		var paid, noBeta bool
		qerr := pool.QueryRow(ctx,
			`SELECT p.slug,
			        EXISTS (SELECT 1 FROM public.subscriptions s
			                 WHERE s.project_id = p.id AND s.price_cents > 0
			                   AND s.status IN ('incomplete', 'active', 'past_due')),
			        p.beta_ends_at IS NULL AND NOT EXISTS (
			            SELECT 1 FROM public.subscriptions s
			             WHERE s.project_id = p.id AND s.status = 'beta_grant')
			   FROM public.projects p WHERE p.id = $1`, projectID).Scan(&slug, &paid, &noBeta)
		if qerr != nil {
			slug = "?"
		}
		msg := cause.Error()
		if len(msg) > 200 {
			msg = msg[:200] + "…"
		}
		slog.Error("team database: provisioning failed for good", "project_id", projectID, "slug", slug, "paid", paid, "no_beta", noBeta, "error", cause)
		what := "Beta project."
		switch {
		case qerr != nil:
			what = "Project state unknown: check whether it is paid for."
		case paid:
			what = "**Paid project**: retry from Admin → Projects, or refund the payment."
		case noBeta:
			what = "**Probably paid** (no beta window; its subscription may not be recorded yet): check Mollie, then retry from Admin → Projects or refund."
		}
		PostDiscordAlert(webhookURL, "team_db_failed", map[string]any{
			"title":       "🔴 Dedicated database could not be created",
			"description": fmt.Sprintf("**%s** (`%s`)\n%s\n`%s`", slug, projectID, what, msg),
			"color":       0xef4444,
		})
	}
}
