import { assertEquals } from "https://deno.land/std@0.224.0/assert/mod.ts";
import { isPaidPlan } from "./plans.ts";

Deno.test("paid plans get the larger function limits", () => {
  for (const p of ["pro", "pro_plus", "team", "legal_team"]) assertEquals(isPaidPlan(p), true, p);
  for (const p of ["free", "", "PRO", "enterprise"]) assertEquals(isPaidPlan(p), false, p);
});
