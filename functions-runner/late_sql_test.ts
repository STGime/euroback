import { assertEquals } from "https://deno.land/std@0.224.0/assert/mod.ts";
import { lateSqlRecord, sqlOutcome } from "./late_sql.ts";

const base = { callStartedAt: 1_007, budgetMs: 10_000, projectId: "p", functionId: "f", requestId: "r" };

Deno.test("nothing to log while the invocation hasn't timed out", () => {
  assertEquals(lateSqlRecord({ ...base, timedOut: false, now: 20_000, err: { code: "57014" } }), null);
});

Deno.test("a statement cancelled after the budget is logged with its SQLSTATE, no text", () => {
  const rec = lateSqlRecord({ ...base, timedOut: true, now: 11_010, err: Object.assign(new Error("canceling statement due to statement timeout: secret"), { code: "57014" }) });
  assertEquals(rec, {
    msg: "ctx.db.sql finished after the invocation timed out",
    project_id: "p",
    function_id: "f",
    request_id: "r",
    elapsed_ms: 10_003,
    budget_ms: 10_000,
    outcome: "57014",
  });
  assertEquals(JSON.stringify(rec).includes("secret"), false);
});

Deno.test("outcome: ok, SQLSTATE, or error", () => {
  assertEquals(sqlOutcome(undefined), "ok");
  assertEquals(sqlOutcome({ code: "40P01" }), "40P01");
  assertEquals(sqlOutcome({ code: "ECONNRESET" }), "error");
  assertEquals(sqlOutcome(new Error("x")), "error");
  assertEquals(sqlOutcome(null), "error");
});
