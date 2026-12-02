import { assert, assertEquals, assertRejects } from "jsr:@std/assert@1";
import { EXTENSION_CHANGE_REFUSAL, resetExtensionCheckCache, withExtensionCheck } from "./extension_check.ts";

// A fake transaction: answers the check's queries from state; records SQL.
function fakeTx(opts: { canRead?: boolean | null; wrote?: boolean; fps?: string[]; fpError?: boolean }) {
  const log: string[] = [];
  const fps = [...(opts.fps ?? ["a", "a"])];
  return {
    log,
    // deno-lint-ignore require-await
    async unsafe(sql: string): Promise<Record<string, unknown>[]> {
      log.push(sql);
      if (sql.includes("has_function_privilege")) return [{ ok: opts.canRead === undefined ? true : opts.canRead }];
      if (sql.includes("extension_fingerprint()")) {
        if (opts.fpError) throw new Error("function public.extension_fingerprint() does not exist");
        return [{ fp: fps.shift() }];
      }
      if (sql.includes("pg_current_xact_id_if_assigned")) return [{ wrote: opts.wrote ?? true }];
      return [];
    },
  };
}

Deno.test("withExtensionCheck refuses a write that changed the fingerprint", async () => {
  resetExtensionCheckCache();
  const tx = fakeTx({ fps: ["a", "b"] });
  await assertRejects(() => withExtensionCheck(tx, "t1_func", async () => "r"), Error, EXTENSION_CHANGE_REFUSAL);
  assert(tx.log.includes("SET CONSTRAINTS ALL IMMEDIATE"));
});

Deno.test("withExtensionCheck passes an unchanged write and skips extra work for reads", async () => {
  resetExtensionCheckCache();
  assertEquals(await withExtensionCheck(fakeTx({ fps: ["a", "a"] }), "t2_func", async () => "ok"), "ok");
  const read = fakeTx({ wrote: false, fps: ["a"] });
  assertEquals(await withExtensionCheck(read, "t2_func", async () => "rows"), "rows");
  assert(!read.log.includes("SET CONSTRAINTS ALL IMMEDIATE"), "a read needs no SET CONSTRAINTS");
  assertEquals(read.log.filter((q) => q.includes("extension_fingerprint() AS fp")).length, 1, "one fingerprint read for a read");
});

Deno.test("withExtensionCheck skips when the role can't read the fingerprint", async () => {
  resetExtensionCheckCache();
  const tx = fakeTx({ canRead: null });
  assertEquals(await withExtensionCheck(tx, "t3_func", async () => "ok"), "ok");
  assert(!tx.log.some((q) => q.includes("extension_fingerprint() AS fp")));
});

Deno.test("withExtensionCheck forgets a cached 'allowed' when the read fails", async () => {
  resetExtensionCheckCache();
  await withExtensionCheck(fakeTx({}), "t4_func", async () => "ok"); // caches allowed
  const broken = fakeTx({ fpError: true });
  await assertRejects(() => withExtensionCheck(broken, "t4_func", async () => "x"));
  const next = fakeTx({ canRead: null });
  assertEquals(await withExtensionCheck(next, "t4_func", async () => "ok"), "ok");
  assert(next.log.some((q) => q.includes("has_function_privilege")), "probed again after the failure");
});
