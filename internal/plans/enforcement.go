package plans

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// ErrFreeProjectLimit: the account already has its Free projects.
var ErrFreeProjectLimit = errors.New("free project limit reached")

// FreeProjectsWithPaidPlan is how many active Free projects an account
// may have while it pays for a project (an active project with a running
// paid subscription, or comped); otherwise plan_limits.free.project_limit
// applies. A free beta Team project doesn't count as paying.
const FreeProjectsWithPaidPlan = 10

// TeamBetaProjectLimit caps the free beta Team / Legal Team projects an
// account can run at once (each is a dedicated database Eurobase pays
// for). Paid Team projects don't count.
const TeamBetaProjectLimit = 50

// CheckProjectLimit decides whether ownerID may own one more project on
// plan. Paid projects are not limited in number: Pro, and Team / Legal
// Team bought through checkout (paid=true), each have their own
// subscription. What is limited is what costs Eurobase without paying:
//
//   - Free: at most FreeProjectsWithPaidPlan (10) active Free projects
//     while the account pays for a project (running paid subscription,
//     or comped),
//     else plan_limits.free.project_limit (2). An account that stops
//     paying keeps its Free projects (nothing is suspended or deleted
//     for this); it can't create another until it is under the limit.
//   - Team / Legal Team beta (paid=false): at most TeamBetaProjectLimit
//     active Team / Legal Team projects.
//
// Suspended projects don't count. Projects over the limit from before
// are kept; only new ones are refused.
func (s *LimitsService) CheckProjectLimit(ctx context.Context, ownerID, plan string, paid bool) error {
	switch {
	case plan == "pro", plan == "pro_plus":
		return nil
	case (plan == "team" || plan == "legal_team") && paid:
		return nil
	case plan == "team" || plan == "legal_team":
		var n int
		if err := s.pool.QueryRow(ctx,
			// Beta projects only: they carry a beta window (a paid one,
			// or one switched to paid, has none).
			`SELECT count(*) FROM public.projects
			  WHERE owner_id = $1::uuid AND status = 'active' AND plan IN ('team', 'legal_team')
			    AND beta_ends_at IS NOT NULL`,
			ownerID).Scan(&n); err != nil {
			slog.Error("check project limit: count failed", "owner_id", ownerID, "error", err)
			return fmt.Errorf("failed to count projects: %w", err)
		}
		if n >= TeamBetaProjectLimit {
			slog.Warn("project limit reached", "owner_id", ownerID, "plan", plan, "current", n, "limit", TeamBetaProjectLimit)
			return fmt.Errorf("beta Team projects are limited to %d per account", TeamBetaProjectLimit)
		}
		return nil
	}

	// Free (and anything else that isn't paid for).
	limits, err := s.GetLimits(ctx, "free")
	if err != nil {
		return err
	}
	var n int
	var paying bool
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE p.plan = 'free'),
		        count(*) FILTER (WHERE p.plan IN ('pro', 'pro_plus', 'team', 'legal_team') AND (
		            (p.comped_until IS NOT NULL AND p.comped_until > now())
		            OR EXISTS (SELECT 1 FROM public.subscriptions s
		                        WHERE s.project_id = p.id AND s.price_cents > 0
		                          AND s.status IN ('active', 'past_due')))) > 0
		   FROM public.projects p
		  WHERE p.owner_id = $1::uuid AND p.status = 'active'`,
		ownerID).Scan(&n, &paying); err != nil {
		slog.Error("check project limit: count failed", "owner_id", ownerID, "error", err)
		return fmt.Errorf("failed to count projects: %w", err)
	}
	limit := limits.ProjectLimit
	if paying {
		limit = FreeProjectsWithPaidPlan
	}
	if limit > 0 && n >= limit {
		slog.Warn("project limit reached", "owner_id", ownerID, "plan", "free", "paying", paying, "current", n, "limit", limit)
		if paying {
			return fmt.Errorf("%w: an account can have %d Free projects; create this one as Pro (no limit on paid projects), or delete a Free project you no longer need",
				ErrFreeProjectLimit, limit)
		}
		return fmt.Errorf("%w: an account can have %d Free projects, or %d while it also has a Pro or Team project; create this one as Pro, or delete a Free project you no longer need",
			ErrFreeProjectLimit, limit, FreeProjectsWithPaidPlan)
	}
	return nil
}

// CheckWebhookLimit verifies the project has not exceeded its plan's webhook limit.
// A webhook_limit of 0 means unlimited.
func (s *LimitsService) CheckWebhookLimit(ctx context.Context, projectID string) error {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}

	// 0 = unlimited
	if limits.WebhookLimit == 0 {
		return nil
	}

	var count int
	err = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM webhooks WHERE project_id = $1`, projectID,
	).Scan(&count)
	if err != nil {
		slog.Error("check webhook limit: count failed", "project_id", projectID, "error", err)
		return fmt.Errorf("failed to count webhooks: %w", err)
	}

	if count >= limits.WebhookLimit {
		slog.Warn("webhook limit reached", "project_id", projectID, "plan", limits.Plan, "current", count, "limit", limits.WebhookLimit)
		return fmt.Errorf("%s plan limited to %d webhooks, upgrade to pro", limits.Plan, limits.WebhookLimit)
	}

	return nil
}

// CheckMAULimit verifies the project has not exceeded its plan's monthly active user limit.
// Uses GetEffectiveProjectLimits so grandfathered Free projects keep
// the pre-Phase-B 10 000 cap until their `grandfathered_until` window
// closes (public-beta launch plan decision #3, migration 000076).
func (s *LimitsService) CheckMAULimit(ctx context.Context, projectID, schemaName string) error {
	limits, err := s.GetEffectiveProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}

	var count int
	query := fmt.Sprintf(`SELECT count(*) FROM %q.users`, schemaName)
	err = s.pool.QueryRow(ctx, query).Scan(&count)
	if err != nil {
		slog.Error("check MAU limit: count failed", "project_id", projectID, "schema", schemaName, "error", err)
		return fmt.Errorf("failed to count users: %w", err)
	}

	if count >= limits.MAULimit {
		slog.Warn("MAU limit reached", "project_id", projectID, "plan", limits.Plan, "current", count, "limit", limits.MAULimit)
		return fmt.Errorf("%s plan limited to %d monthly active users, upgrade to pro", limits.Plan, limits.MAULimit)
	}

	return nil
}

// CheckCustomTemplates verifies the project's plan allows custom email templates.
func (s *LimitsService) CheckCustomTemplates(ctx context.Context, projectID string) error {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}

	if !limits.CustomTemplates {
		slog.Warn("custom templates not available", "project_id", projectID, "plan", limits.Plan)
		return fmt.Errorf("%w: custom email templates are not available on the %s plan, upgrade to pro", ErrNotOnPlan, limits.Plan)
	}

	return nil
}

// GetUploadSizeLimit returns the maximum upload size in bytes for the project's plan.
func (s *LimitsService) GetUploadSizeLimit(ctx context.Context, projectID string) (int64, error) {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return 0, err
	}

	return int64(limits.UploadSizeMB) * 1024 * 1024, nil
}

// CheckCustomDomain gates the CNAME-your-own-domain feature (Phase B
// binary Pro-only gate, migration 000075). Free = false, Pro = true.
// Doesn't consider grandfathering — the feature didn't exist on the
// pre-Phase-B plan, so enabling it for grandfathered Free projects
// would be a real product change, not a grandfather.
func (s *LimitsService) CheckCustomDomain(ctx context.Context, projectID string) error {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}
	if !limits.CustomDomain {
		slog.Warn("custom domain not available", "project_id", projectID, "plan", limits.Plan)
		return fmt.Errorf("%w: custom domains are not available on the %s plan", ErrNotOnPlan, limits.Plan)
	}
	return nil
}

// ErrNotOnPlan: the project's plan doesn't include the feature. Any other
// error from a Check* is a lookup failure — don't tell a paying customer
// to upgrade because of it.
var ErrNotOnPlan = errors.New("not on this plan")

// CheckBYOSMTP gates bring-your-own-SMTP for auth mail (Phase B
// binary Pro-only gate, migration 000075).
func (s *LimitsService) CheckBYOSMTP(ctx context.Context, projectID string) error {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}
	if !limits.BYOSMTP {
		slog.Warn("BYO SMTP not available", "project_id", projectID, "plan", limits.Plan)
		return fmt.Errorf("%w: BYO SMTP is not available on the %s plan, upgrade to pro", ErrNotOnPlan, limits.Plan)
	}
	return nil
}

// CheckQuotaAlerts gates Slack / webhook alerts at 80% of any quota
// (Phase B binary Pro-only gate, migration 000075).
func (s *LimitsService) CheckQuotaAlerts(ctx context.Context, projectID string) error {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}
	if !limits.QuotaAlerts {
		slog.Warn("quota alerts not available", "project_id", projectID, "plan", limits.Plan)
		return fmt.Errorf("quota alerts are not available on the %s plan, upgrade to pro", limits.Plan)
	}
	return nil
}

// CheckDedicatedDB gates features that only Team-tier projects have —
// backup / PITR / restore endpoints, direct DATABASE_URL exposure (M4),
// and the M2b Legal-Team compliance surface. Returns nil for any plan
// with `dedicated_db = true` in plan_limits (currently Team + Legal-Team).
// Keep that column in step with dedicatedPlans (IsDedicatedPlan).
//
// Callers should surface this as HTTP 402 (payment required) so the
// console can render an upgrade prompt.
func (s *LimitsService) CheckDedicatedDB(ctx context.Context, projectID string) error {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}
	if !limits.DedicatedDB {
		slog.Warn("dedicated-DB feature not available", "project_id", projectID, "plan", limits.Plan)
		return fmt.Errorf("this feature requires a dedicated database — upgrade to Team from %s", limits.Plan)
	}
	return nil
}

// legalTechPlans is the allow-list of plan codes that grant access
// to the M2b German legal-tech compliance surface (staff secrecy
// register, retention holds, GoBD export, extended audit retention).
// Kept as an explicit set so a typoed or new plan code doesn't
// accidentally unlock legal-tech-specific features.
var legalTechPlans = map[string]struct{}{
	"legal_team": {},
}

// CheckLegalTeamTier gates the M2b German legal-tech compliance
// features. Distinct from CheckDedicatedDB because "has a dedicated
// database" (base Team) is not the same signal as "has committed to
// the legal-tech compliance package" (Legal Team). Team-tier
// customers get their own DB but do NOT get the §203 / §43e / GoBD
// / retention-hold surface unless they upgraded to Legal Team.
//
// Callers should surface this as HTTP 402 with a code the console
// maps to a "learn about Legal Team" upgrade prompt.
func (s *LimitsService) CheckLegalTeamTier(ctx context.Context, projectID string) error {
	limits, err := s.GetProjectLimits(ctx, projectID)
	if err != nil {
		return err
	}
	if _, ok := legalTechPlans[limits.Plan]; !ok {
		slog.Warn("legal-tech feature not available", "project_id", projectID, "plan", limits.Plan)
		return fmt.Errorf("this feature is part of the Legal Team tier — currently on %s", limits.Plan)
	}
	return nil
}
