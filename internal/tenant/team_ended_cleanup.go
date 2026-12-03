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
	"github.com/jackc/pgx/v5/pgxpool"
)

// TeamEndedReminderBefore is when the owner is told the deletion is near.
const TeamEndedReminderBefore = 7 * 24 * time.Hour

// teamEndedDueSQL selects the projects the job may act on. $1 is the
// cut-off for data_delete_after.
const teamEndedDueSQL = `
	  FROM public.projects p
	  JOIN public.platform_users u ON u.id = p.owner_id
	 WHERE p.data_delete_after IS NOT NULL
	   AND p.data_delete_after <= $1
	   AND p.status = 'suspended'
	   AND p.plan IN ('team', 'legal_team')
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
	// Claimed in the UPDATE, so two workers never mail twice.
	rows, err := t.Pool.Query(ctx, `
		UPDATE public.projects q
		   SET deletion_reminded_at = now()
		  FROM (SELECT p.id, p.name, p.slug, u.email, p.data_delete_after`+teamEndedDueSQL+`
		           AND p.deletion_reminded_at IS NULL
		           AND p.data_delete_after > now()) d
		 WHERE q.id = d.id
		RETURNING d.id, d.name, d.slug, d.email, d.data_delete_after`,
		time.Now().Add(TeamEndedReminderBefore))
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
		// Checked again right before: a payment may have arrived since
		// the list was read.
		var still bool
		if err := t.Pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1`+teamEndedDueSQL+` AND p.id = $2)`,
			time.Now(), p.id).Scan(&still); err != nil || !still {
			continue
		}
		if err := t.Delete(ctx, p.id); err != nil {
			slog.Error("team ended: project delete failed", "project_id", p.id, "error", err)
			continue
		}
		if t.Audit != nil {
			t.Audit.Log(ctx, p.id, "", "system", audit.ActionProjectDeleted,
				audit.WithTarget("project", p.id),
				audit.WithMetadata(map[string]interface{}{"slug": p.slug, "reason": "subscription ended, retention over"}))
		}
		subject, body := renderTeamEndedMail(p, true)
		mailProjectOwner(ctx, t.Pool, t.Mailer, p, subject, body)
		t.alertOps(p)
		slog.Warn("team ended: project deleted after retention", "project_id", p.id, "slug", p.slug)
	}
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
