import { assert, assertEquals, assertRejects } from "jsr:@std/assert@1";
import {
  EXTENSION_CHANGE_REFUSAL,
  finishExtensionCheck,
  resetExtensionCheckCache,
  startExtensionCheck,
} from "./extension_check.ts";

// A fake transaction: answers the check's queries from state and records
// each round trip (one entry per unsafe() call). Multi-statement simple
// queries answer like postgres.js: one nested array per result.
function fakeTx(opts: { canRead?: boolean | null; wrote?: boolean; fps?: string[]; fpError?: boolean; deferredError?: boolean }) {
  const log: string[] = [];
  const fps = [...(opts.fps ?? ["a", "a"])];
  // deno-lint-ignore no-explicit-any
  const answer = (sql: string): any[] => {
    if (sql.includes("has_function_privilege")) return [{ ok: opts.canRead === undefined ? true : opts.canRead }];
    const parts = sql.split(";").map((s) => s.trim()).filter(Boolean);
    // deno-lint-ignore no-explicit-any
    const results = parts.map((p): any[] => {
      if (p === "SET CONSTRAINTS ALL IMMEDIATE" && opts.deferredError) throw new Error("deferred trigger failed");
      if (p.includes("pg_current_xact_id_if_assigned")) {
        if (!(opts.wrote ?? true)) return [{ fp: null }];
        if (opts.fpError) throw new Error("function public.extension_fingerprint() does not exist");
        return [{ fp: fps.shift() }];
      }
      if (p.includes("extension_fingerprint()")) {
        if (opts.fpError) throw new Error("function public.extension_fingerprint() does not exist");
        return [{ fp: fps.shift() }];
      }
      return [];
    });
    return results.length === 1 ? results[0] : results;
  };
  return {
    log,
    unsafe(sql: string) {
      log.push(sql);
      const p = Promise.resolve().then(() => answer(sql));
      return Object.assign(p, { simple: () => p });
    },
  };
}

const PRELUDE = "SET LOCAL statement_timeout = 10000; SET LOCAL search_path TO \"t\"; SET LOCAL standard_conforming_strings = on";

Deno.test("extension check refuses a write that changed the fingerprint", async () => {
  resetExtensionCheckCache();
  const tx = fakeTx({ fps: ["a", "b"] });
  const check = await startExtensionCheck(tx, "t1_func", PRELUDE);
  await assertRejects(() => finishExtensionCheck(tx, check), Error, EXTENSION_CHANGE_REFUSAL);
  assert(tx.log.at(-1)!.startsWith("SET CONSTRAINTS ALL IMMEDIATE;"), "deferred triggers fire before the read");
});

Deno.test("extension check: the first read travels with the prelude, the last is one round trip", async () => {
  resetExtensionCheckCache();
  const tx = fakeTx({ fps: ["a", "a"] });
  const check = await startExtensionCheck(tx, "t2_func", PRELUDE); // probe + prelude
  await finishExtensionCheck(tx, check);
  assertEquals(tx.log.length, 3, "probe, prelude+fingerprint, finish");
  assert(tx.log[1].startsWith(PRELUDE + "; SELECT public.extension_fingerprint()"));
  // Probe cached: two round trips per transaction from now on.
  const next = fakeTx({ wrote: false, fps: ["a"] });
  await finishExtensionCheck(next, await startExtensionCheck(next, "t2_func", PRELUDE));
  assertEquals(next.log.length, 2);
});

Deno.test("extension check: a read passes without reading the fingerprint again", async () => {
  resetExtensionCheckCache();
  const tx = fakeTx({ wrote: false, fps: ["a"] });
  await finishExtensionCheck(tx, await startExtensionCheck(tx, "t3_func", PRELUDE));
});

Deno.test("extension check skips when the role can't read the fingerprint, but still runs the prelude", async () => {
  resetExtensionCheckCache();
  const tx = fakeTx({ canRead: null });
  const check = await startExtensionCheck(tx, "t4_func", PRELUDE);
  assertEquals(check, null);
  await finishExtensionCheck(tx, check);
  assertEquals(tx.log, [tx.log[0], PRELUDE]);
});

Deno.test("extension check forgets a cached 'allowed' when a read fails", async () => {
  resetExtensionCheckCache();
  const ok = fakeTx({});
  await finishExtensionCheck(ok, await startExtensionCheck(ok, "t5_func", "")); // caches allowed
  const broken = fakeTx({ fpError: true });
  await assertRejects(() => startExtensionCheck(broken, "t5_func", PRELUDE));
  const next = fakeTx({ canRead: null });
  await startExtensionCheck(next, "t5_func", PRELUDE);
  assert(next.log.some((q) => q.includes("has_function_privilege")), "probed again after the failure");
});

Deno.test("extension check passes a deferred trigger's own error through", async () => {
  resetExtensionCheckCache();
  const tx = fakeTx({ deferredError: true });
  const check = await startExtensionCheck(tx, "t6_func", PRELUDE);
  await assertRejects(() => finishExtensionCheck(tx, check), Error, "deferred trigger failed");
});
