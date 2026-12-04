-- Paid projects aren't limited in number: each Pro / Team / Legal Team
-- project has its own subscription. 0 = unlimited (as for webhook_limit).
-- Free stays at its per-account limit (plans.CheckProjectLimit); free beta
-- Team projects have their own cap in code (plans.TeamBetaProjectLimit).
UPDATE public.plan_limits SET project_limit = 0 WHERE plan IN ('pro', 'team', 'legal_team');
