// Plan helpers, mirroring internal/plans (IsPaidPlan, IsDedicatedPlan,
// IsTeamTier). Use these instead of comparing plan strings in pages.

/** Plans that pay for the project. Unknown values are unpaid. */
export function isPaidPlan(plan: string | null | undefined): boolean {
	return plan === 'pro' || plan === 'pro_plus' || plan === 'team' || plan === 'legal_team';
}

/**
 * Plans whose project has a database of its own (connection URL, backups,
 * restore, connection state). Anything about where the data lives.
 */
export function isDedicatedPlan(plan: string | null | undefined): boolean {
	return plan === 'pro_plus' || plan === 'team' || plan === 'legal_team';
}

/**
 * Team and Legal Team: the plans with Team-only features (support
 * tickets, signed legal documents, Team beta). Pro+ has its own
 * database but none of these.
 */
export function isTeamTier(plan: string | null | undefined): boolean {
	return plan === 'team' || plan === 'legal_team';
}
