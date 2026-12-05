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

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/jackc/pgx/v5"
)

// DedicatedRetention is how long a dedicated-database project is kept
// after its subscription ended.
const DedicatedRetention = 30 * 24 * time.Hour

// isDedicatedPlan: plans whose project has its own database
// (plans.IsDedicatedPlan). Not the priced-plan list: a priced plan on the
// shared cluster drops to Free like Pro.
func isDedicatedPlan(plan string) bool {
	return plans.IsDedicatedPlan(plan)
}

// endDedicatedPlan suspends a dedicated-plan project whose subscription
// has just ended and schedules its deletion, inside the caller's
// transaction (after the subscription row was closed in it). Returns the
// deletion date, or nil when nothing changed: not a dedicated plan, comped,
// another live subscription, or not active. A project suspended for
// another reason (admin, Team beta window) is left to an admin: it is not
// scheduled for deletion. Idempotent: a second call on a project billing
// suspended keeps the first dates.
func endDedicatedPlan(ctx context.Context, tx pgx.Tx, projectID string) (*time.Time, error) {
	var deleteAfter time.Time
	err := tx.QueryRow(ctx,
		`UPDATE public.projects
		    SET billing_suspended_at  = CASE WHEN status = 'active' THEN now() ELSE billing_suspended_at END,
		        status                = CASE WHEN status = 'active' THEN 'suspended' ELSE status END,
		        subscription_ended_at = COALESCE(subscription_ended_at, now()),
		        data_delete_after     = COALESCE(data_delete_after, now() + make_interval(secs => $2))
		  WHERE id = $1
		    AND plan IN `+plans.DedicatedPlansSQL+`
		    AND (status = 'active' OR (status = 'suspended' AND billing_suspended_at IS NOT NULL))
		    AND (comped_until IS NULL OR comped_until < now())
		    AND NOT EXISTS (
		         SELECT 1 FROM public.subscriptions s
		          WHERE s.project_id = $1
		            AND (s.status IN ('active', 'past_due', 'beta_grant')
		                 -- an unconfirmed scheduled checkout doesn't keep it
		                 OR (s.status = 'scheduled' AND s.mollie_subscription_id IS NOT NULL)))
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

// endBetaOnPayment ends a Team beta when the project's first payment is
// confirmed, inside the activation's transaction: the free beta record
// (status 'beta_grant') is closed, the beta window cleared (end date,
// reminder, expiry), and a project the window suspended is reactivated.
// A suspension for any other reason stays. Returns whether it reactivated
// the project. No-op for a project that never was in the beta.
func endBetaOnPayment(ctx context.Context, tx pgx.Tx, projectID string) (bool, error) {
	if _, err := tx.Exec(ctx,
		`UPDATE public.subscriptions
		    SET status = 'canceled', canceled_at = COALESCE(canceled_at, now())
		  WHERE project_id = $1 AND status = 'beta_grant'`, projectID); err != nil {
		return false, fmt.Errorf("close beta record: %w", err)
	}
	var reactivated bool
	err := tx.QueryRow(ctx,
		`UPDATE public.projects p
		    SET status = CASE WHEN p.status = 'suspended' AND p.beta_expired_at IS NOT NULL
		                           AND p.billing_suspended_at IS NULL
		                      THEN 'active' ELSE p.status END,
		        beta_ends_at = NULL, beta_reminded_at = NULL, beta_expired_at = NULL
		   FROM (SELECT status, beta_expired_at, billing_suspended_at FROM public.projects WHERE id = $1) old
		  WHERE p.id = $1
		    AND (p.beta_ends_at IS NOT NULL OR p.beta_expired_at IS NOT NULL OR p.beta_reminded_at IS NOT NULL)
		 RETURNING old.status = 'suspended' AND old.beta_expired_at IS NOT NULL AND old.billing_suspended_at IS NULL`,
		projectID).Scan(&reactivated)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("end beta window: %w", err)
	}
	return reactivated, nil
}

// endedSubscriptionSQL matches a subscription still in the state it was
// selected in ($2): past_due, or active with a cancel at period end.
const endedSubscriptionSQL = `status = $2 AND (status <> 'active' OR canceled_at IS NOT NULL)`

// endDedicatedOne is downgradeOne for a dedicated-database plan: stop the
// Mollie subscription, close ours, suspend the project and schedule its
// deletion, then tell the owner.
func (s *DowngradeService) endDedicatedOne(ctx context.Context, c downgradeCandidate, reason string) {
	if c.SubscriptionID == nil || c.SubStatus == "" {
		slog.Error("billing: dedicated-plan candidate without a subscription", "project_id", c.ProjectID, "reason", reason)
		return
	}
	// The subscription must still be in the state it was selected in: a
	// renewal that went through meanwhile (past_due → active) must not
	// be ended, here a paid project would be deleted later.
	var still bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.subscriptions WHERE id = $1 AND `+endedSubscriptionSQL+`)`,
		*c.SubscriptionID, c.SubStatus).Scan(&still); err != nil || !still {
		if err != nil {
			slog.Error("billing: dedicated-plan recheck failed", "project_id", c.ProjectID, "error", err)
		}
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
		  WHERE id = $1 AND `+endedSubscriptionSQL,
		*c.SubscriptionID, c.SubStatus)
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
	// Before the mail: the audit log is the record of the suspension.
	audit.NewService(s.pool).Log(ctx, c.ProjectID, "", "system", audit.ActionProjectSuspended,
		audit.WithTarget("project", c.ProjectID),
		audit.WithMetadata(map[string]interface{}{
			"reason": "subscription ended (" + reason + ")", "data_delete_after": deleteAfter.UTC().Format(time.RFC3339)}))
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
      Your data is kept until <strong>%s</strong>. After that date the project, its database and its storage are deleted. Until then the project's database stays running: if you have its connection URL, you can copy your data directly (for example with <code>pg_dump</code>).
    </p>
    <p style="margin:0 0 16px;font-size:14px;line-height:1.6;color:#374151;">
      To keep the project, or if you need help getting your data, write to <a href="mailto:contact@eurobase.app" style="color:#1d4ed8;">contact@eurobase.app</a> before that date (project id <code>%s</code>).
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
