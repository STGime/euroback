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

/** Legal Team only: the German legal-tech retention features. */
export function isLegalTeam(plan: string | null | undefined): boolean {
	return plan === 'legal_team';
}

/** Display name of a plan, like the backend's PlanDisplayName. */
export function planLabel(plan: string | null | undefined): string {
	switch (plan) {
		case 'pro':
			return 'Pro';
		case 'pro_plus':
			return 'Pro+';
		case 'team':
			return 'Team';
		case 'legal_team':
			return 'Legal Team';
		case 'free':
		case null:
		case undefined:
		case '':
			return 'Free';
		default:
			return plan; // a plan this console doesn't know yet
	}
}

/** Monthly price of a paid Pro+ project, as shown in the console. */
export const PRO_PLUS_PRICE_LABEL = '€49/mo';

/**
 * Whether a project on this dedicated-database plan can be paid for in
 * the console right now: Pro+ needs PRO_PLUS_CHECKOUT_ENABLED, Team
 * TEAM_CHECKOUT_ENABLED (billing config). Subscribing again after a
 * subscription ended is allowed regardless (the server exempts it).
 */
export function dedicatedCheckoutOpen(
	plan: string | null | undefined,
	cfg:
		| { enabled?: boolean; team_checkout?: boolean; pro_plus_checkout?: boolean; pro_plus_renewal?: boolean }
		| null
		| undefined
): boolean {
	if (!cfg?.enabled) return false;
	// pro_plus_renewal: paying for an existing Pro+ project, open to its
	// owner in allowlist mode too (pro_plus_checkout is only about buying
	// a new one). Falls back for a gateway without the field.
	if (plan === 'pro_plus') return !!(cfg.pro_plus_renewal ?? cfg.pro_plus_checkout);
	if (plan === 'team') return !!cfg.team_checkout;
	return false;
}

/**
 * Dedicated-database plans that can be bought through checkout, so a
 * project whose subscription ended can subscribe again in the console.
 * Legal Team is not sold yet.
 */
export function isCheckoutPlan(plan: string | null | undefined): plan is 'pro_plus' | 'team' {
	return plan === 'pro_plus' || plan === 'team';
}

/** What a dedicated-database plan includes, one line for the billing page. */
export function dedicatedPlanSummary(plan: string | null | undefined): string {
	if (plan === 'pro_plus') {
		return '250k MAU · 25 GB dedicated database · 200 GB file storage · never pauses.';
	}
	return '1M MAU · 100 GB dedicated database · 500 GB file storage · never pauses.';
}
