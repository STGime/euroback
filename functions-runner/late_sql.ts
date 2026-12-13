// A ctx.db.sql call that finishes after its invocation's time budget has
// passed: the caller already got 504 "Function timed out", so the
// function log can't show how the statement ended. The runner logs it
// instead (stdout, shipped to the log store): project, function and
// request, how long the call took and its SQLSTATE. Never the SQL text or
// the error message — both can carry project data.

export interface LateSqlRecord {
  msg: "ctx.db.sql finished after the invocation timed out";
  project_id: string;
  function_id: string;
  request_id: string;
  elapsed_ms: number;
  budget_ms: number;
  // "ok", a five-character SQLSTATE (57014 = statement timeout), or
  // "error" for a failure without one (connection, driver).
  outcome: string;
}

const sqlstateRe = /^[0-9A-Z]{5}$/;

export function sqlOutcome(err: unknown): string {
  if (err === undefined) return "ok";
  const code = (err as { code?: unknown } | null)?.code;
  return typeof code === "string" && sqlstateRe.test(code) ? code : "error";
}

// lateSqlRecord returns the line to log, or null while the invocation's
// budget (counted from invokedAt) hasn't passed.
export function lateSqlRecord(o: {
  invokedAt: number;
  callStartedAt: number;
  now: number;
  budgetMs: number;
  projectId: string;
  functionId: string;
  requestId: string;
  err?: unknown;
}): LateSqlRecord | null {
  if (o.now - o.invokedAt < o.budgetMs) return null;
  return {
    msg: "ctx.db.sql finished after the invocation timed out",
    project_id: o.projectId,
    function_id: o.functionId,
    request_id: o.requestId,
    elapsed_ms: o.now - o.callStartedAt,
    budget_ms: o.budgetMs,
    outcome: sqlOutcome(o.err),
  };
}
