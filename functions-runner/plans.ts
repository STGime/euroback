// Paid plans get the larger function limits (Pro, Pro+, Team and Legal Team
// alike: 60 s per invocation, 5 MB request body). Any other value,
// including a missing X-Plan header, gets Free's. Mirrors
// plans.IsPaidPlan in the Go code.
const PAID_PLANS = new Set(["pro", "pro_plus", "team", "legal_team"]);

export function isPaidPlan(plan: string): boolean {
  return PAID_PLANS.has(plan);
}
