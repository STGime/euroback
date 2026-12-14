# Runbook: Team-tier backup + point-in-time-recovery test plan

## Why this runbook exists

The Team-tier pricing card advertises:

> Dedicated Postgres per project · **7-day scheduled backups + 7-day point-in-time recovery + 1 restore/month included** · SSO · RBAC · audit trail · SOC 2.

Before the Team tier opens to paying customers, that promise has to be
proven end-to-end against a real Scaleway RDB instance. This runbook
is the test plan and the pass/fail gate for the launch.

## Hard constraints

The Team-tier promise, translated into measurable claims:

| # | Claim | Measurable |
|---|---|---|
| C1 | Scheduled backups exist and run daily | `scw rdb backup list` returns ≥1 backup per calendar day, going back 7 days |
| C2 | 7-day retention on scheduled backups | The oldest backup is < 8 days old; nothing older |
| C3 | Point-in-time recovery is available for any moment in the last 7 days | Restore to a chosen timestamp lands the DB in exactly that state |
| C4 | RPO (max data loss on unplanned failure) is ≤ 5 minutes | Continuous WAL archiving — Scaleway RDB claim, verify by inspecting oldest restorable timestamp gap |
| C5 | RTO (time to restore) meets the customer expectation | Full restore of a 1 GB DB completes in < 15 min (Scaleway's stated target; verify) |
| C6 | Restore does not touch other projects | Restore of project A leaves project B untouched (dedicated-Postgres-per-project guarantee) |
| C7 | 1 restore/month included, further restores metered/paywalled | Restore attempt N+1 in a calendar month either fails cleanly or triggers billing — enforcement lives in our platform, not Scaleway |
| C8 | Backup ciphertext stays in the EU | Scaleway RDB snapshots in fr-par region only; audit-log the S3 bucket location |

C1–C6 are Scaleway-plumbing tests. C7 is our platform-code test.

## Prerequisites

- One Team-tier-shaped dedicated RDB instance (`DB-DEV-S`, PostgreSQL 16,
  1 GB storage, `--backup-schedule-frequency=24` `--backup-schedule-retention=7`).
  Provisioned via `scw rdb instance create` in fr-par with the same
  parameters the provision-tenant worker will use for a real Team-tier
  project. Do NOT re-use an existing prod or shared instance.
- `scw` CLI 2.62.x+ authenticated with the SCW keys used by the platform
  provisioner (same role/permissions as production).
- `psql` client and `pg_dump` / `pg_restore` locally.
- A test project on Team tier in staging (or a placeholder that lets us
  wire the console restore UI once it exists — see the "Follow-ups"
  section at the bottom).
- **Verify the `scw` subcommand surface before running T3 / T4** —
  Scaleway's RDB CLI has shifted across versions. Confirm against the
  installed 2.62.x binary:
  ```sh
  scw rdb backup list --help          # T1
  scw rdb backup create --help        # T3 (must accept instance-id + database-name + name; support --wait)
  scw rdb backup restore --help       # T3 (must accept <backup-id> + instance-id=<destination>; support --wait)
  scw rdb instance get --help         # T4 — see the note below about PITR field removal
  ```
  **PITR CLI note.** As of the 2026-09-06 run, `scw rdb instance clone
  --point-in-time` was removed and the `.restore_to_time` field on
  instance JSON is no longer present. T3 now uses `backup create` +
  `backup restore`; T4 gracefully skips RPO measurement pending
  clarification on what continuous-WAL / PITR capability Scaleway
  still exposes to customers (see [#520](https://github.com/STGime/euroback/issues/520)).

  If a flag or JSON field has been renamed, patch the runbook commands
  before executing; do not "wing it".

## Test data model

Small enough to restore quickly, structured enough to exercise
timestamps, FK relations, and typical BaaS shapes:

```sql
-- Users (auth-shaped)
CREATE TABLE users (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  email TEXT UNIQUE NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Documents (application-shaped, FK to users)
CREATE TABLE documents (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  owner_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  title TEXT NOT NULL,
  body TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Audit-log-shaped table (append-only, order-sensitive)
CREATE TABLE events (
  id BIGSERIAL PRIMARY KEY,
  actor_email TEXT NOT NULL,
  action TEXT NOT NULL,
  at TIMESTAMPTZ NOT NULL DEFAULT now(),
  payload JSONB
);

-- Manifest table — stamps every test run with a checksum row so
-- verify-restore.sh can prove which state it landed in.
CREATE TABLE test_manifest (
  checkpoint_name TEXT PRIMARY KEY,
  taken_at TIMESTAMPTZ NOT NULL,
  row_count_users BIGINT NOT NULL,
  row_count_documents BIGINT NOT NULL,
  row_count_events BIGINT NOT NULL,
  checksum_documents TEXT NOT NULL   -- md5(string_agg(id::text || body, ',' ORDER BY id))
);
```

`scripts/ops/seed-backup-pitr-test-data.sh` in the euroback repo populates these
and stamps `test_manifest` after each mutation phase.
`scripts/ops/verify-restore.sh` compares the current DB state against
a named manifest row.

## Test scenarios

Each scenario has: **setup → action → expected result → pass/fail**.
Run them in order; each one's setup depends on the previous scenario's
final state.

### T1 — Baseline: automatic scheduled backup exists

**Setup:**
1. Fresh RDB instance, seeded via `scripts/ops/seed-backup-pitr-test-data.sh` with
   1,000 users, 5,000 documents, 20,000 events. Stamp manifest row
   `checkpoint_name='baseline'`.
2. Wait > 24 h so at least one scheduled backup has run.

**Action:**
```sh
scw rdb backup list instance-id=<id> region=fr-par -o json | jq
```

**Expected:**
- ≥ 1 backup with `status=ready`, `created_at` within last 24 h.
- `automated=true` (not manually triggered).

**Fail case:** no scheduled backup after > 24 h → open ticket with
Scaleway; blocks Team tier launch until resolved.

### T2 — Manual backup + restore to a NEW instance

Manual snapshot is what the customer-facing "trigger a restore" flow
runs. Verifies the CLI/API surface, restore mechanics, and data
integrity.

**Setup:** state from T1.

**Action:**
```sh
# 1. Take a manual backup, note its ID.
scw rdb backup create instance-id=<id> name=t2-manual region=fr-par
BACKUP_ID=<from output>

# 2. Wait for backup status=ready.
scw rdb backup wait <BACKUP_ID> region=fr-par

# 3. Restore into a fresh instance (destination-inclusive; source
#    instance is untouched).
scw rdb backup restore <BACKUP_ID> \
  instance-id=<new-target-instance-id> region=fr-par
```

**Expected:**
- Restore completes within 15 min for the 1 GB dataset (measure).
- `scripts/ops/verify-restore.sh --manifest=baseline` against the
  restored instance returns 0 (all row counts + checksums match).
- Source instance is completely untouched (verify via `verify-restore.sh`
  on the source, still passes `baseline`).

**Fail case:** row count or checksum mismatch → data integrity bug in
Scaleway RDB, blocking launch. Any restore > 30 min → RTO promise
needs rewording before launch.

### T3 — PITR: restore to a specific timestamp

The core Team-tier claim. Verify that we can land the DB in exactly
the state it was at any chosen moment in the last 7 days.

**Setup:** state from T2 (source instance still has the baseline data).

**Note.** The original T3 draft used `scw rdb instance clone --point-in-time=<timestamp>`. As of 2026-09-06 that flag no longer exists in the Scaleway CLI — the surviving customer-visible restore path is `backup create` + `backup restore into destination`. That is what Team-tier customers will hit for their "1 restore/month" flow, so it's the right thing to measure. `scripts/ops/monthly-backup-pitr-test.sh` automates all of this.

**Action:**
```sh
# 1. Seed baseline + batch-A + batch-B on the source instance
#    (seed script stamps each manifest row).
"$SCRIPT_DIR/seed-backup-pitr-test-data.sh" baseline "$SOURCE_URL" 200
psql "$SOURCE_URL" -c "INSERT INTO events (actor_email, action) VALUES
    ('alice@test', 'batch-A-event-1'), ('alice@test', 'batch-A-event-2');"
"$SCRIPT_DIR/seed-backup-pitr-test-data.sh" batch-A "$SOURCE_URL"

psql "$SOURCE_URL" -c "INSERT INTO events (actor_email, action) VALUES ('bob@test', 'batch-B-event-1');
  DELETE FROM documents WHERE title LIKE 'to-delete-%';"
"$SCRIPT_DIR/seed-backup-pitr-test-data.sh" batch-B "$SOURCE_URL"

# 2. Take a manual backup RIGHT NOW. The backup captures exactly the
#    batch-B state (`--wait` blocks until the backup is durable).
scw rdb backup create instance-id=<source-id> database-name=rdb \
  name=t3-backup-<STAMP> region=fr-par --wait
BACKUP_ID=<from output>

# 3. Continue mutating the source (batch-C) — proves the backup
#    doesn't include batch-C.
psql "$SOURCE_URL" -c "INSERT INTO events (actor_email, action) VALUES ('carol@test', 'batch-C-event');"
"$SCRIPT_DIR/seed-backup-pitr-test-data.sh" batch-C "$SOURCE_URL"

# 4. Provision a fresh destination instance (Scaleway requires the
#    restore target to already exist — the customer restore UI
#    creates this behind the scenes).
scw rdb instance create name=<source-id>-restore engine=PostgreSQL-16 \
  node-type=DB-DEV-S volume-type=sbs_5k volume-size=5GB \
  is-ha-cluster=false user-name=tester password=<gen> region=fr-par
DEST_ID=<from output>
# … wait for DEST_ID to reach ready via `scw rdb instance get`.

# 5. Restore the backup INTO the destination. This is T5's RTO window.
scw rdb backup restore <BACKUP_ID> instance-id=<DEST_ID> region=fr-par --wait
```

**Expected on the destination after restore:**
- `batch-A` events present (both alice@test rows).
- `batch-B` events present (bob@test row).
- `batch-C` events **absent** (post-backup mutations don't travel).
- `documents` where `title LIKE 'to-delete-%'` **absent** (deleted at batch-B).
- `test_manifest` has rows for `baseline`, `batch-A`, `batch-B` but not `batch-C`.

Verified via `verify-restore.sh batch-B <DEST_URL>`.

**Fail case:**
- If C rows appear on the destination → backup was taken after batch-C (script ordering bug); blocker.
- If B rows are missing → backup captured too early; blocker.
- If backup restore fails outright → Scaleway restore path broken; block launch.

### T4 — RPO measurement: how much data can we lose?

**Status: measurement pending (see [#520](https://github.com/STGime/euroback/issues/520)).** The 2026-09-06 run couldn't measure RPO cleanly — Scaleway restructured their CLI and the `.restore_to_time` field on `scw rdb instance get` output disappeared alongside `instance clone --point-in-time`. `scripts/ops/monthly-backup-pitr-test.sh` has a graceful-skip branch: `warn: instance JSON lacks .restore_to_time`, T4 skipped, script exits 0.

Before publishing an RPO number on /security + DPA, we need to clarify with Scaleway whether continuous WAL archiving / arbitrary-timestamp PITR is still exposed to customers (console UI? REST API? support-ticket only?), or whether the customer-visible restore is truly limited to daily-scheduled-backup granularity (worst-case RPO ~24h). See #520 for the investigation checklist and the impact on the pricing card + DPA wording.

**Original method (kept for reference, revive if the CLI restores the field):**

```sh
# Insert one row per second for 60 s, each stamped with its wall-clock
# timestamp.
for i in $(seq 1 60); do
  psql "$SOURCE_URL" -c "INSERT INTO events (actor_email, action, payload)
    VALUES ('rpo-test', 'tick', jsonb_build_object('t', now()));"
  sleep 1
done

# Query the oldest restorable timestamp from Scaleway API.
scw rdb instance get <source-id> region=fr-par -o json \
  | jq '{restorable_from: .restore_from_time, restorable_until: .restore_to_time}'

# Now restore to the *most recent* restorable timestamp minus 5 s and
# compare "highest 'tick' row" between source and clone.
```

**Expected:**
- Gap between the source's latest row and the clone's latest row is
  ≤ 5 seconds.
- This measures actual RPO (not the marketing claim).

**Fail case:** gap > 5 min → the "≤ 5 minute" implicit promise needs
either a real explicit-in-writing SLA number or a claim update.

### T5 — RTO measurement: how long does a restore take?

**Setup:** the same throwaway RDB instance from T3/T4, already seeded
with ~5 MB (SCALE=200 default).

**Action:** `scripts/ops/monthly-backup-pitr-test.sh` clocks the T3
clone from create → ready and prints the number as
`T5 — RTO … = Xs at ~5 MB seeded volume`. That IS the T5 measurement
for the small-data case. It also checks against `MAX_RTO_SECONDS`
(default 600) and posts CRITICAL to Discord + exits 2 on breach.

**What we publish.** The measured number captures Scaleway's fixed
restore-overhead (instance provisioning + plumbing), which dominates
at 5 MB. On /security + DPA:

> Measured RTO at ~5 MB dataset: **~X min** (fixed overhead of a
> new-instance restore). Restore time increases with database size;
> for workloads above ~100 MB we provide a bespoke measurement on
> request.

**Do NOT publish a linear extrapolation from this one point.** The
Postgres restore model is affine — `RTO ≈ FIXED + k·data_size` — and
one measurement pins only the intercept, not the slope. Multiplying
a fixed-overhead-dominated 5-MB number by (N/5) produces figures
that are order-of-magnitude wrong (a 3-minute measurement × 200 =
10 hours at 1 GB, vs. a realistic ~15-30 min). If a customer needs
a specific RTO number at their real data size, we take a bespoke
measurement — that is honest, and cheap enough with our existing
provisioning story.

If we ever want a published 1 GB or 10 GB number, anchor it with a
one-off larger measurement (not the monthly job) so both FIXED and
k are pinned, then publish both points as a range.

**Expected:** RTO at ~5 MB seeded volume < 5 min (Scaleway's ready-
to-ready overhead is a fixed ~2-3 min for the instance plumbing plus
a data-size component that is trivial at this scale).

**Fail case:** > 10 min at 5 MB → block launch (or auto-alert on
the monthly CronJob after launch), investigate with Scaleway.

### T6 — Cross-project isolation

**Setup:** provision a second dedicated RDB instance (`instance-B`),
seed with a distinct dataset (checkpoint `project-B-baseline`).

**Action:**
- Trigger a PITR clone of `instance-A` (from T3).
- While the clone runs, and after it completes, run
  `verify-restore.sh --manifest=project-B-baseline` against
  `instance-B`.

**Expected:** `instance-B` is unaffected, all row counts and checksums
match the `project-B-baseline` manifest exactly.

**Fail case:** *any* drift on instance-B → dedicated-per-project
promise is broken, launch blocked.

### T7 — Restore quota enforcement (platform code, not Scaleway)

Team tier: **1 restore/month included; further restores return 402
with an upsell message** (decision locked in migration
`000108_team_pricing_and_restore_quota.up.sql`). Enforcement is our
platform code — `internal/tenant/backup_handlers.go` →
`enforceRestoreQuota` calls `countMonthlyRestores` and compares
against `plan_limits.included_restores_per_month`.

**Setup:**
- A test project on Team tier in staging.
- Zero restores used this billing period (or delete existing rows
  in `public.restore_operations` for the project first).

**Action:**
1. Trigger restore #1 via `POST /platform/projects/{id}/restore`
   (admin role).
2. Verify: succeeds → new row in `public.restore_operations`,
   `GET /restore-quota` returns `used=1, included=1`.
3. Trigger restore #2 immediately.
4. Verify: `POST /restore` returns HTTP 402 with body of the shape
   `{"error":"<human sentence>","code":"restore_quota_exceeded","included":1,"used":1,"resets_at":"..."}`;
   no new row inserted. (Machine assertion should key on
   `code == "restore_quota_exceeded"`, not on `error` — `error` is a
   human-readable message that may change wording.)

**Expected:** 402 with `restore_quota_exceeded` on the second attempt,
no silent success. Failed restore attempts (terminal-error state) do
NOT count against the quota — `countMonthlyRestores` excludes them.

**Fail case:** restore #2 silently succeeds → quota enforcement bug;
blocking.

### T8 — Backup ciphertext location + encryption

**Setup:** T2's manual backup exists.

**Action:**
```sh
scw rdb backup get <BACKUP_ID> region=fr-par -o json \
  | jq '{region, download_url, encryption_at_rest}'
```

**Expected:**
- `region: fr-par`.
- `encryption_at_rest`: whatever `scw rdb instance get <id>` reports as `encryption.enabled` (a per-instance setting, off by default).
- If `download_url` is present, its hostname resolves to a Scaleway
  Object Storage bucket in fr-par (not a shared / global CDN).

**Fail case:** any non-EU location in the backup path → sovereignty
regression; blocking.

## Success criteria — the pass/fail gate

Team-tier launch is gated on **all 8 tests passing**. If any test
fails:
- **T1, T2, T6, T8** are blockers on Scaleway plumbing → open a
  ticket, do not launch.
- **T3, T4, T5** measurement failures may allow launch with revised
  claim wording (e.g. "10-minute RPO" instead of "5-minute") — legal
  + product must approve the revision before customer comms go out.
- **T7** is a platform-code bug → fix in a follow-up PR, do not
  launch until green.

## Rollback plan (if a real customer restore goes wrong)

Every restore creates a NEW instance (Scaleway pattern for both
manual backup restore and PITR clone). The source instance is
untouched. So the rollback is:
1. Point the app back at the source instance's `DATABASE_URL`.
2. Delete the failed clone.
3. Investigate offline.

Customer impact: zero, because the source was never modified. This
is a nice property of Scaleway's restore model — worth surfacing in
the customer-facing restore UI.

## Publishing measured numbers on /security + DPA

After each `scripts/ops/monthly-backup-pitr-test.sh` run, the two
numbers reach the /security page + DPA v2 Annex 2 by replacing three
placeholder tokens that appear identically in both files:

    {{RPO_MEASURED_SECONDS}}
    {{RTO_MEASURED_SECONDS}}
    {{MEASURED_DATE}}

Note: this fill workflow is **not** written into the placeholder
blocks themselves (they'd self-corrupt because the sed patterns
would match their own documentation). This runbook is the single
canonical location.

**Procedure:**

1. Note the two numbers from the script log and the timestamp of
   the run (the actual measurement moment, not now):
    - `T4 — RPO gap = <RPO>s`
    - `T5 — RTO (clone create → ready) = <RTO>s at ~5 MB seeded volume`
    - The run timestamp is in the Discord post or the script's
      first log line (`creating monthly-pitr-test-<STAMP>`); use it
      as `<RUN_DATE>` in `YYYY-MM-DD` form. **Do not use `date +…`
      at fill time** — the published "Test executed" date must be
      the measurement date, and if the fill lags the run by a day
      the two would drift.
2. For the marketing `/security` page (safe to sed against `main`,
   placeholders visible for a short window are acceptable —
   already shipped that way):
    ```sh
    # GNU sed (Linux):
    sed -i \
      -e "s/{{RPO_MEASURED_SECONDS}}/<RPO>/g" \
      -e "s/{{RTO_MEASURED_SECONDS}}/<RTO>/g" \
      -e "s/{{MEASURED_DATE}}/<RUN_DATE>/g" \
      /path/to/eurobase/src/pages/SecurityPage.vue

    # BSD sed (macOS): same command, but `sed -i ''` instead of `sed -i`.
    ```
3. **Do NOT run this sed against `docs/legal/v2/dpa.md` in `main`.**
   The DPA's placeholder bullet must be added and filled in the
   **same PR** — see the sequencing rule below. When re-adding the
   DPA bullet in a legal-doc PR, substitute the numbers by hand or
   by sed **on the PR branch only**, and merge the finished bullet
   in one atomic commit.
4. Commit each repo separately (independent PRs). Suggested commit:
   `docs: publish measured RTO/RPO from <RUN_DATE> run`. Merge —
   /security auto-deploys via the Scaleway workflow.

**Sequencing rule for the legal doc.** `docs/legal/v2/` is the
diffable source of truth for the DPA (see #498). Do not merge a DPA
change that leaves visible `{{…}}` tokens in main — always land the
placeholder-add and the number-fill together in one PR, or on the
same day at latest. The `/security` marketing page has a lower bar
(placeholders are visible source, not a contract), so a same-day fill
after merge is fine there.

## Already shipped (reference — not follow-ups)

The first draft of this runbook listed these as follow-ups; a code
sweep confirmed they're already in main:

- **Restore endpoint + console UI** — `POST /platform/projects/{id}/restore`, `GET /restore/{id}`, `GET /restore-quota` in `internal/tenant/backup_handlers.go`, wired at `internal/gateway/router.go:820-824`. Console UI at `console/src/routes/(app)/p/[id]/database/pitr/+page.svelte` (PITR calendar picker) + `RestoreProgressPanel.svelte` (5s polling).
- **Restore-history table** — `public.restore_operations` (migration `000091_restore_operations.up.sql`), including a partial unique index that enforces one live restore per project.
- **Quota shape** — Team price + `included_restores_per_month=1` + hard-cap-with-402-upsell decision locked in migration `000108_team_pricing_and_restore_quota.up.sql`. `countMonthlyRestores` excludes terminal-failure states so a broken attempt does not burn the quota.

## Follow-ups (still required before Team-tier GA)

- **Status page: RTO/RPO published numbers** — derived from T4 + T5 measurements. Copy into `/security` page + DPA. See [euroback#512](https://github.com/STGime/euroback/issues/512).
- **Automated recurring test** — this runbook is a one-shot pre-launch gate. Post-launch, a monthly cron that runs T3 + T4 against a synthetic project would catch Scaleway regressions before customers do. See [euroback#513](https://github.com/STGime/euroback/issues/513).

## Refs

- Team-tier pricing card: `eurobase/src/data/content.ts` (hero.tiers Team entry)
- Scaleway RDB docs: https://www.scaleway.com/en/docs/managed-databases-for-postgresql-and-mysql/
- `CLAUDE.md` → Team-tier runtime password + dedicated-DB provisioning (M2.5)
- Related planned issues (to be filed): #503 (Scaleway origin/email migration), #485 (PgBouncer + read replicas), #302 (BYO S3 bucket)
