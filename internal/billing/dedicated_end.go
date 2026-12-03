package billing

// End of a paid subscription on a dedicated-database plan (Team, Legal
// Team). Such a project can't drop to Free: its data lives on its own
// database and there is no way back to the shared cluster. So when the
// subscription ends (immediate cancel, an end-of-period cancel reaching
// its date, a renewal that kept failing) the project is suspended, the
// database is kept for DedicatedRetention so the owner can copy their
// data, and the worker's tenant.TeamEndedCleanup deletes the project
// after that. Subscribing again before then reactivates it
// (reactivateAfterPlanEnd).

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/jackc/pgx/v5"
)

// DedicatedRetention is how long a dedicated-database project is kept
// after its subscription ended.
const DedicatedRetention = 30 * 24 * time.Hour

func isDedicatedPlan(plan string) bool {
	_, ok := dbPricedPlans[plan]
	return ok
}

// endDedicatedPlan suspends a dedicated-plan project whose subscription
// has just ended and schedules its deletion, inside the caller's
// transaction (after the subscription row was closed in it). Returns the
// deletion date, or nil when nothing changed: not a dedicated plan, comped,
// another live subscription, or a status other than active / suspended.
// Idempotent: a second call keeps the first end and deletion dates.
func endDedicatedPlan(ctx context.Context, tx pgx.Tx, projectID string) (*time.Time, error) {
	var deleteAfter time.Time
	err := tx.QueryRow(ctx,
		`UPDATE public.projects
		    SET billing_suspended_at  = CASE WHEN status = 'active' THEN now() ELSE billing_suspended_at END,
		        status                = CASE WHEN status = 'active' THEN 'suspended' ELSE status END,
		        subscription_ended_at = COALESCE(subscription_ended_at, now()),
		        data_delete_after     = COALESCE(data_delete_after, now() + make_interval(secs => $2))
		  WHERE id = $1
		    AND plan IN ('team', 'legal_team')
		    AND status IN ('active', 'suspended')
		    AND (comped_until IS NULL OR comped_until < now())
		    AND NOT EXISTS (
		         SELECT 1 FROM public.subscriptions s
		          WHERE s.project_id = $1
		            AND s.status IN ('active', 'past_due', 'scheduled', 'beta_grant'))
		 RETURNING data_delete_after`,
		projectID, DedicatedRetention.Seconds(),
	).Scan(&deleteAfter)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("end dedicated plan: %w", err)
	}
	return &deleteAfter, nil
}

// reactivateAfterPlanEnd undoes endDedicatedPlan when the project is paid
// for again, inside the activation's transaction: the deletion is
// cancelled, and the project is reactivated if billing suspended it (a
// suspension made for another reason stays).
func reactivateAfterPlanEnd(ctx context.Context, tx pgx.Tx, projectID string) error {
	_, err := tx.Exec(ctx,
		`UPDATE public.projects
		    SET status = CASE WHEN status = 'suspended' AND billing_suspended_at IS NOT NULL
		                      THEN 'active' ELSE status END,
		        billing_suspended_at  = NULL,
		        subscription_ended_at = NULL,
		        data_delete_after     = NULL,
		        deletion_reminded_at  = NULL
		  WHERE id = $1 AND subscription_ended_at IS NOT NULL`,
		projectID)
	if err != nil {
		return fmt.Errorf("reactivate project after plan end: %w", err)
	}
	return nil
}

// endDedicatedOne is downgradeOne for a dedicated-database plan: stop the
// Mollie subscription, close ours, suspend the project and schedule its
// deletion, then tell the owner.
func (s *DowngradeService) endDedicatedOne(ctx context.Context, c downgradeCandidate, reason string) {
	if c.SubscriptionID == nil {
		slog.Error("billing: dedicated-plan candidate without a subscription", "project_id", c.ProjectID, "reason", reason)
		return
	}
	if c.MollieSubscriptionID != nil && c.MollieCustomerID != nil &&
		*c.MollieSubscriptionID != "" && *c.MollieCustomerID != "" {
		if _, err := s.client.CancelSubscription(ctx, *c.MollieCustomerID, *c.MollieSubscriptionID); err != nil && !errors.Is(err, mollie.ErrNotFound) {
			slog.Warn("billing: mollie cancel failed while ending a dedicated plan",
				"project_id", c.ProjectID, "mollie_subscription_id", *c.MollieSubscriptionID, "error", err)
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		slog.Error("billing: end dedicated plan begin failed", "project_id", c.ProjectID, "error", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`UPDATE public.subscriptions
		    SET status = 'expired', canceled_at = COALESCE(canceled_at, now())
		  WHERE id = $1 AND status IN ('active', 'past_due', 'incomplete')`,
		*c.SubscriptionID)
	if err != nil {
		slog.Error("billing: end dedicated plan subscription update failed", "project_id", c.ProjectID, "error", err)
		return
	}
	if tag.RowsAffected() == 0 {
		return // closed meanwhile (handover, another sweep)
	}
	deleteAfter, err := endDedicatedPlan(ctx, tx, c.ProjectID)
	if err != nil {
		slog.Error("billing: end dedicated plan failed", "project_id", c.ProjectID, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.Error("billing: end dedicated plan commit failed", "project_id", c.ProjectID, "error", err)
		return
	}
	if deleteAfter == nil {
		// Comped, another live subscription, or not active/suspended:
		// the subscription is closed, the project left as it is.
		slog.Warn("billing: dedicated-plan subscription ended, project left unchanged",
			"project_id", c.ProjectID, "plan", c.Plan, "reason", reason)
		return
	}
	slog.Warn("billing: dedicated-plan subscription ended, project suspended",
		"project_id", c.ProjectID, "plan", c.Plan, "reason", reason, "data_delete_after", *deleteAfter)
	s.sendDedicatedEndedMail(ctx, c, reason, *deleteAfter)
}

func (s *DowngradeService) sendDedicatedEndedMail(ctx context.Context, c downgradeCandidate, reason string, deleteAfter time.Time) {
	if s.mailer == nil || c.OwnerEmail == "" {
		return
	}
	why := "its subscription payment failed and the retry window has ended"
	if reason == "end_of_period_cancel" {
		why = "its subscription was cancelled and the period it paid for has ended"
	}
	plainName := strings.Map(func(r rune) rune { // a mail header: no control characters
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, c.ProjectName)
	subject := fmt.Sprintf("Eurobase — %s is suspended", plainName)
	body := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<body style="margin:0;padding:24px;background-color:#f3f4f6;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;">
  <div style="max-width:600px;margin:0 auto;background:#ffffff;border-radius:12px;padding:32px;color:#111827;">
    <p style="margin:0 0 16px;font-size:16px;">Hi,</p>
    <p style="margin:0 0 16px;font-size:15px;line-height:1.6;color:#374151;">
      Your project <strong>%s</strong> is suspended &mdash; %s. Its API, functions and scheduled jobs no longer answer.
    </p>
    <p style="margin:0 0 16px;font-size:14px;line-height:1.6;color:#374151;">
      Your data is kept until <strong>%s</strong>. Until then the project's database stays reachable on its connection URL, so you can copy your data (for example with <code>pg_dump</code>). After that date the project, its database and its storage are deleted.
    </p>
    <p style="margin:0 0 16px;font-size:14px;line-height:1.6;color:#374151;">
      To keep the project, subscribe again on <a href="https://console.eurobase.app/p/%s/billing" style="color:#1d4ed8;">the project's billing page</a> before that date, or write to <a href="mailto:contact@eurobase.app" style="color:#1d4ed8;">contact@eurobase.app</a>.
    </p>
    <p style="margin:20px 0 6px;font-size:14px;color:#374151;">Thanks,<br><strong>Stefan</strong></p>
    <p style="margin:24px 0 0;font-size:12px;color:#9ca3af;">Eurobase O&Uuml;, Ahtri 12, Tallinn 15551, Estonia</p>
  </div>
</body>
</html>`, html.EscapeString(c.ProjectName), why, deleteAfter.UTC().Format("2 January 2006"), c.ProjectID)
	if err := s.mailer.SendRaw(ctx, c.OwnerEmail, subject, body); err != nil {
		slog.Warn("billing: dedicated-plan end mail failed", "project_id", c.ProjectID, "error", err)
	}
}
