-- 000172_custom_domain_team_only.up.sql
--
-- Custom domains are a Team feature (#15). The custom_domain gate had been
-- true for both Pro and Team (000075 enabled it for Pro; 000085 / 000087
-- for Team / Legal Team). Turn it off for Pro so only Team and Legal Team
-- have it. Free stays false.
--
-- Rollout note (same shape as 000075): plans.LimitsService caches
-- *PlanLimits for process lifetime, so gateway pods that warmed the "pro"
-- entry before this ran keep returning custom_domain=true until they
-- restart. CI runs the migrate Job before the gateway rolls, so the cache
-- cycles on the same change. No explicit BEGIN/COMMIT: golang-migrate
-- wraps the file.

UPDATE public.plan_limits SET custom_domain = false WHERE plan = 'pro';
