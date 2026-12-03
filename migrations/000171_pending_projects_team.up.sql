-- 000171_pending_projects_team.up.sql
--
-- A new Team project can be bought through the new-project checkout
-- (#1060): the pending row carries plan 'team' until the first payment
-- is confirmed and the webhook creates the project. Legal Team stays out.

ALTER TABLE public.pending_projects
    DROP CONSTRAINT pending_projects_plan_check,
    ADD CONSTRAINT pending_projects_plan_check CHECK (plan IN ('pro', 'team'));
