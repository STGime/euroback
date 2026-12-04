UPDATE public.plan_limits SET project_limit = 10 WHERE plan = 'pro';
UPDATE public.plan_limits SET project_limit = 50 WHERE plan IN ('team', 'legal_team');
