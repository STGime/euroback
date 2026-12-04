import type { BillingConfig } from './api.js';

/**
 * What the new-project screens offer for Team:
 *   - 'beta'    — free beta project (account has Team beta access and
 *                 its free window isn't over).
 *   - 'paid'    — bought through checkout (€149/mo): the free beta is
 *                 over and Team can be paid for (TEAM_CHECKOUT_ENABLED).
 *   - 'request' — no beta access: the screen may offer a request form.
 *   - 'none'    — nothing usable: the beta is over and Team can't be
 *                 paid for yet. Show no Team option.
 * The server enforces the same rules (403 team_beta_ended, 503
 * team_checkout_unavailable); this only keeps the console from showing
 * an option that can't be used.
 */
export type TeamOffer = 'beta' | 'paid' | 'request' | 'none';

export function teamOffer(
	profile: { team_beta_access?: boolean; team_beta_ended?: boolean } | null,
	cfg: BillingConfig | null
): TeamOffer {
	if (!profile?.team_beta_access) return 'request';
	if (!profile.team_beta_ended) return 'beta';
	if (cfg?.enabled && cfg.team_checkout) return 'paid';
	return 'none';
}

/** Monthly price of a paid Team project, as shown in the console. */
export const TEAM_PRICE_LABEL = '€149/mo';
