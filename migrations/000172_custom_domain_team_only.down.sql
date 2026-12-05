-- 000172_custom_domain_team_only.down.sql
UPDATE public.plan_limits SET custom_domain = true WHERE plan = 'pro';
