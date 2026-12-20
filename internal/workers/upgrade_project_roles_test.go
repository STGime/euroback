package workers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/storage"
	"github.com/eurobase/euroback/internal/upgrade"
	"github.com/eurobase/euroback/internal/upgradecopy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
)

// #673: the upgrade orchestrator runs on the pool cmd/worker gives it, with
// the production roles — not a superuser. On eurobase_gateway every upgrade
// failed at its first query (000117 revokes project_upgrades) and couldn't
// record the failure; on eurobase_developer every step works.
//
// Needs a superuser URL to a database migrated by scripts/db/apply-migrations.sh:
//
//	UPGRADE_TEST_ADMIN_URL=postgres://postgres@localhost:5432/eurobase \
//	go test ./internal/workers/ -run UpgradeWorker
func TestUpgradeWorker_ProductionRoles(t *testing.T) {
	adminURL := os.Getenv("UPGRADE_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("UPGRADE_TEST_ADMIN_URL not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	developer := poolAsRole(t, adminURL, "eurobase_developer")
	gateway := poolAsRole(t, adminURL, "eurobase_gateway")

	oldDrain, oldWait := upgradeMinDrain, upgradeWriterWait
	upgradeMinDrain, upgradeWriterWait = 10*time.Millisecond, 2*time.Second
	defer func() { upgradeMinDrain, upgradeWriterWait = oldDrain, oldWait }()

	// newUpgrade creates a Pro project (with its shared logins) and an
	// upgrade row in state.
	newUpgrade := func(t *testing.T, state, toPlan string) (projectID, upgradeID, schema string) {
		t.Helper()
		suffix := randHex(t, 4)
		projectID = "7d0f1c2e-0000-4000-8000-" + randHex(t, 6)
		schema = "tenant_upgrade_" + suffix
		mustExec(t, admin, `INSERT INTO platform_users (id, email) VALUES ($1, $2)`, projectID, "upgrade-"+suffix+"@team.test")
		mustExec(t, admin, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			VALUES ($1, $1, 'upgrade', $2, $3, $4, 'fr-par', 'pro', 'active')`,
			projectID, "upgrade-"+suffix, schema, "b-upgrade-"+suffix)
		mustExec(t, admin, `SET ROLE eurobase_migrator; CREATE ROLE `+schema+`_func LOGIN; CREATE ROLE `+schema+`_ddl LOGIN; RESET ROLE`)
		if err := admin.QueryRow(ctx, `INSERT INTO project_upgrades (project_id, from_plan, to_plan, state)
			VALUES ($1, 'pro', $2, $3) RETURNING id`, projectID, toPlan, state).Scan(&upgradeID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			c := context.Background()
			_, _ = admin.Exec(c, `DELETE FROM project_upgrades WHERE project_id = $1`, projectID)
			_, _ = admin.Exec(c, `DELETE FROM project_databases WHERE project_id = $1`, projectID)
			_, _ = admin.Exec(c, `DELETE FROM audit_log WHERE project_id = $1`, projectID)
			_, _ = admin.Exec(c, `DELETE FROM projects WHERE id = $1`, projectID)
			_, _ = admin.Exec(c, `DROP ROLE IF EXISTS `+schema+`_func`)
			_, _ = admin.Exec(c, `DROP ROLE IF EXISTS `+schema+`_ddl`)
		})
		return projectID, upgradeID, schema
	}
	// standby inserts the upgrade's new database row as EnsureStandby
	// leaves it.
	standby := func(t *testing.T, projectID string) *dbprovider.Record {
		t.Helper()
		var id string
		if err := admin.QueryRow(ctx, `INSERT INTO project_databases
			    (project_id, provider, provider_instance_id, host, port, database_name, username,
			     password_ciphertext, password_nonce, state)
			 VALUES ($1, 'scaleway', 'test-instance', 'db.invalid', 5432, 'rdb', 'owner', '\x00', '\x00', 'standby')
			 RETURNING id`, projectID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return &dbprovider.Record{ID: id, ProjectID: projectID, State: dbprovider.StateStandby}
	}
	type seams struct {
		check      []upgradecopy.Finding
		copyErr    error
		provision  func(projectID string) (*dbprovider.Record, error)
		duringCopy func()
		recheck    error
		rechecked  *bool
		// filesErr: the bucket's existing files can't all be encrypted.
		filesErr error
	}
	worker := func(pool *pgxpool.Pool, sm seams) *UpgradeProjectWorker {
		w := &UpgradeProjectWorker{Pool: pool}
		w.checkFn = func(context.Context, *pgxpool.Pool, string, string) ([]upgradecopy.Finding, error) {
			return sm.check, nil
		}
		w.inspectFn = func(context.Context, *pgxpool.Pool, string, upgradecopy.InspectOptions) (*upgradecopy.Report, error) {
			return &upgradecopy.Report{}, nil
		}
		w.provision = func(_ context.Context, args jobs.ProvisionTeamDatabaseArgs, _ int, _ string) (*dbprovider.Record, error) {
			if sm.provision == nil {
				return nil, errors.New("no provisioner in this test")
			}
			return sm.provision(args.ProjectID)
		}
		// The owner DSN needs a real credential; the copy is faked.
		w.ownerDSNFn = func(context.Context, *upgradeRow) (string, error) { return "postgres://owner@db.invalid/rdb", nil }
		w.recheckFn = func(_ context.Context, _ upgradecopy.Source, _ string, res *upgradecopy.Result) error {
			if res == nil || res.Schema != "copied" {
				return errors.New("recheck without the recorded copy result")
			}
			if sm.rechecked != nil {
				*sm.rechecked = true
			}
			return sm.recheck
		}
		if sm.filesErr != nil {
			w.EncryptBucket = func(context.Context, string) error { return nil }
			w.EncryptObjects = func(context.Context, string) error { return sm.filesErr }
		}
		w.copyFn = func(context.Context, upgradecopy.Source, upgradecopy.Target, upgradecopy.Options) (*upgradecopy.Result, error) {
			if sm.duringCopy != nil {
				sm.duringCopy()
			}
			if sm.copyErr != nil {
				return nil, sm.copyErr
			}
			return &upgradecopy.Result{Schema: "copied"}, nil
		}
		return w
	}
	runAt := func(w *UpgradeProjectWorker, upgradeID string, attempt int) error {
		return w.Work(ctx, &river.Job[jobs.UpgradeProjectArgs]{
			JobRow: &rivertype.JobRow{Attempt: attempt, MaxAttempts: 10},
			Args:   jobs.UpgradeProjectArgs{UpgradeID: upgradeID},
		})
	}
	run := func(w *UpgradeProjectWorker, upgradeID string) error { return runAt(w, upgradeID, 1) }
	read := func(t *testing.T, projectID, upgradeID string) (state, errText, plan string, maintenance bool) {
		t.Helper()
		var e *string
		if err := admin.QueryRow(ctx, `SELECT u.state, u.error, p.plan, p.maintenance_mode
			FROM project_upgrades u JOIN projects p ON p.id = u.project_id WHERE u.id = $1`, upgradeID).
			Scan(&state, &e, &plan, &maintenance); err != nil {
			t.Fatal(err)
		}
		if e != nil {
			errText = *e
		}
		return state, errText, plan, maintenance
	}
	dbState := func(t *testing.T, id string) (state string, deleted bool) {
		t.Helper()
		if err := admin.QueryRow(ctx, `SELECT state, deleted_at IS NOT NULL FROM project_databases WHERE id = $1`, id).Scan(&state, &deleted); err != nil {
			t.Fatal(err)
		}
		return state, deleted
	}
	canLogin := func(t *testing.T, role string) bool {
		t.Helper()
		var ok bool
		if err := admin.QueryRow(ctx, `SELECT rolcanlogin FROM pg_roles WHERE rolname = $1`, role).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	runnerState := func(t *testing.T, projectID string) string {
		t.Helper()
		var st *string
		err := admin.QueryRow(ctx, `SELECT state FROM public.runner_get_tenant_db($1)`, projectID).Scan(&st)
		if errors.Is(err, pgx.ErrNoRows) || st == nil {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return *st
	}

	t.Run("preflight: refuses the gateway pool, accepts the developer pool", func(t *testing.T) {
		if err := (&UpgradeProjectWorker{Pool: gateway}).Preflight(ctx); err == nil {
			t.Error("preflight passed on eurobase_gateway")
		}
		if err := (&UpgradeProjectWorker{Pool: developer}).Preflight(ctx); err != nil {
			t.Errorf("preflight on eurobase_developer: %v", err)
		}
	})

	t.Run("gateway pool: fails at the first query and can't record it (the bug)", func(t *testing.T) {
		projectID, upgradeID, _ := newUpgrade(t, "requested", "pro_plus")
		err := run(worker(gateway, seams{}), upgradeID)
		if err == nil || !strings.Contains(err.Error(), "permission denied for table project_upgrades") {
			t.Errorf("err = %v, want 42501 on project_upgrades", err)
		}
		if state, _, _, _ := read(t, projectID, upgradeID); state != "requested" {
			t.Errorf("state = %q, want it stuck in requested", state)
		}
	})

	t.Run("a blocking finding fails the upgrade before anything is created", func(t *testing.T) {
		projectID, upgradeID, _ := newUpgrade(t, "requested", "pro_plus")
		provisioned := false
		err := run(worker(developer, seams{
			check:     []upgradecopy.Finding{{Code: "comped", Detail: "comped", Blocking: true}},
			provision: func(string) (*dbprovider.Record, error) { provisioned = true; return nil, errors.New("unexpected") },
		}), upgradeID)
		if err == nil || provisioned {
			t.Fatalf("err = %v, provisioned = %v; want a failure before provisioning", err, provisioned)
		}
		state, errText, plan, maintenance := read(t, projectID, upgradeID)
		if state != "failed" || !strings.Contains(errText, "comped") || plan != "pro" || maintenance {
			t.Errorf("state=%q error=%q plan=%q maintenance=%v; want failed with the finding, pro, off", state, errText, plan, maintenance)
		}
	})

	t.Run("runner: functions keep running while the new database is created", func(t *testing.T) {
		projectID, _, _ := newUpgrade(t, "provisioning", "pro_plus")
		standby(t, projectID)
		if st := runnerState(t, projectID); st != "" {
			t.Errorf("runner_get_tenant_db during provisioning = %q, want no row (shared cluster)", st)
		}
	})

	t.Run("requested → live: standby until cutover, freeze during the copy, logins closed", func(t *testing.T) {
		projectID, upgradeID, schema := newUpgrade(t, "requested", "pro_plus")
		var rec *dbprovider.Record
		var during struct {
			maintenance bool
			state       string
			dbState     string
			runner      string
		}
		rechecked := false
		w := worker(developer, seams{
			rechecked: &rechecked,
			provision: func(pid string) (*dbprovider.Record, error) {
				rec = standby(t, pid)
				// Not yet a route to it.
				if st := runnerState(t, pid); st != "" {
					t.Errorf("runner_get_tenant_db with a standby row = %q, want no row", st)
				}
				return rec, nil
			},
			duringCopy: func() {
				_, _, _, during.maintenance = read(t, projectID, upgradeID)
				during.state, _, _, _ = read(t, projectID, upgradeID)
				during.dbState, _ = dbState(t, rec.ID)
				during.runner = runnerState(t, projectID)
			},
		})
		if err := run(w, upgradeID); err != nil {
			t.Fatalf("Work: %v", err)
		}
		if !during.maintenance || during.state != "copying" || during.dbState != "standby" || during.runner != "upgrading" {
			t.Errorf("during the copy: maintenance=%v state=%q db=%q runner=%q; want on, copying, standby, upgrading",
				during.maintenance, during.state, during.dbState, during.runner)
		}
		state, _, plan, maintenance := read(t, projectID, upgradeID)
		if state != "live" || plan != "pro_plus" || maintenance {
			t.Errorf("state=%q plan=%q maintenance=%v; want live, pro_plus, off", state, plan, maintenance)
		}
		if st, deleted := dbState(t, rec.ID); st != "active" || deleted {
			t.Errorf("new database %s deleted=%v, want active", st, deleted)
		}
		if canLogin(t, schema+"_func") || canLogin(t, schema+"_ddl") {
			t.Error("the shared copy's logins are still open")
		}
		if st := runnerState(t, projectID); st != "active" {
			t.Errorf("runner_get_tenant_db after cutover = %q, want active", st)
		}
		if !rechecked {
			t.Error("cutover didn't check the shared copy against the recorded copy")
		}
	})

	t.Run("a project with a running subscription is refused", func(t *testing.T) {
		projectID, upgradeID, _ := newUpgrade(t, "requested", "pro_plus")
		mustExec(t, admin, `INSERT INTO subscriptions (project_id, plan, status) VALUES ($1, 'pro', 'active')`, projectID)
		t.Cleanup(func() {
			_, _ = admin.Exec(context.Background(), `DELETE FROM subscriptions WHERE project_id = $1`, projectID)
		})
		if err := run(worker(developer, seams{}), upgradeID); err == nil {
			t.Fatal("Work succeeded")
		}
		if state, errText, _, _ := read(t, projectID, upgradeID); state != "failed" || !strings.Contains(errText, "subscription") {
			t.Errorf("state=%q error=%q; want failed for the subscription", state, errText)
		}
	})

	t.Run("a write to the shared copy after the copy stops the cutover", func(t *testing.T) {
		projectID, upgradeID, schema := newUpgrade(t, "requested", "pro_plus")
		var rec *dbprovider.Record
		err := run(worker(developer, seams{
			provision: func(pid string) (*dbprovider.Record, error) { rec = standby(t, pid); return rec, nil },
			recheck:   fmt.Errorf("%w: items (2 rows copied, 3 now)", upgradecopy.ErrSourceChanged),
		}), upgradeID)
		if err == nil {
			t.Fatal("Work succeeded")
		}
		state, errText, plan, maintenance := read(t, projectID, upgradeID)
		if state != "failed" || !strings.Contains(errText, "items") || plan != "pro" || maintenance {
			t.Errorf("state=%q error=%q plan=%q maintenance=%v; want failed, pro, off", state, errText, plan, maintenance)
		}
		if st, deleted := dbState(t, rec.ID); !deleted || st != "deleting" {
			t.Errorf("new database %s deleted=%v, want deleting", st, deleted)
		}
		if !canLogin(t, schema+"_func") {
			t.Error("the shared copy's logins were closed although the cutover didn't happen")
		}
	})

	t.Run("files that can't be encrypted stop the upgrade before the freeze", func(t *testing.T) {
		projectID, upgradeID, schema := newUpgrade(t, "requested", "pro_plus")
		var rec *dbprovider.Record
		w := worker(developer, seams{
			provision: func(pid string) (*dbprovider.Record, error) {
				if rec == nil {
					rec = standby(t, pid)
				}
				return rec, nil
			},
			filesErr: fmt.Errorf("bucket b: 2 of 5 %w", storage.ErrObjectsNotEncrypted),
		})
		// First attempt: retried, nothing changes for the project.
		if err := runAt(w, upgradeID, 1); err == nil {
			t.Fatal("Work succeeded")
		}
		state, _, plan, maintenance := read(t, projectID, upgradeID)
		if state != "provisioning" || plan != "pro" || maintenance {
			t.Errorf("after attempt 1: state=%q plan=%q maintenance=%v; want provisioning, pro, off", state, plan, maintenance)
		}
		// Last attempt before cutover: the upgrade fails, the project stays.
		if err := runAt(w, upgradeID, upgradePreCutoverAttempts); err == nil {
			t.Fatal("Work succeeded")
		}
		state, errText, plan, maintenance := read(t, projectID, upgradeID)
		if state != "failed" || !strings.Contains(errText, "encrypt the files") || plan != "pro" || maintenance {
			t.Errorf("state=%q error=%q plan=%q maintenance=%v; want failed (encrypt the files), pro, off", state, errText, plan, maintenance)
		}
		if st, deleted := dbState(t, rec.ID); !deleted || st != "deleting" {
			t.Errorf("new database %s deleted=%v, want deleting", st, deleted)
		}
		if !canLogin(t, schema+"_func") {
			t.Error("the shared copy's logins were closed although nothing moved")
		}
	})

	t.Run("sweeper: re-enqueues an upgrade without a job, alerts once when frozen too long", func(t *testing.T) {
		// River's tables (the worker creates them at startup, as migrator).
		migrator := poolAsRole(t, adminURL, "eurobase_migrator")
		rm, err := rivermigrate.New(riverpgxv5.New(migrator), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rm.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
			t.Fatal(err)
		}
		_, upgradeID, _ := newUpgrade(t, "copying", "pro_plus")
		mustExec(t, admin, `UPDATE project_upgrades SET provisioned_at = now() - interval '2 hours' WHERE id = $1`, upgradeID)
		var enqueued, alerts []string
		alerted := map[string]bool{}
		for i := 0; i < 2; i++ {
			runUpgradeSweep(ctx, developer, func(_ context.Context, id, _ string) error { enqueued = append(enqueued, id); return nil },
				func(title, _ string) { alerts = append(alerts, title) }, alerted)
		}
		n := 0
		for _, id := range enqueued {
			if id == upgradeID {
				n++
			}
		}
		if n != 2 { // no job exists in this test, so each pass enqueues it
			t.Errorf("enqueued %d times, want 2", n)
		}
		frozen := 0
		for _, a := range alerts {
			if a == "Upgrade frozen too long" {
				frozen++
			}
		}
		if frozen != 1 {
			t.Errorf("alerts = %v, want exactly one 'frozen too long' for this upgrade", alerts)
		}
	})

	t.Run("a failed copy leaves the project on the shared cluster", func(t *testing.T) {
		projectID, upgradeID, schema := newUpgrade(t, "requested", "pro_plus")
		var rec *dbprovider.Record
		err := run(worker(developer, seams{
			provision: func(pid string) (*dbprovider.Record, error) { rec = standby(t, pid); return rec, nil },
			copyErr:   fmt.Errorf("%w: rows differ", upgradecopy.ErrVerify),
		}), upgradeID)
		if err == nil {
			t.Fatal("Work succeeded")
		}
		state, errText, plan, maintenance := read(t, projectID, upgradeID)
		if state != "failed" || !strings.Contains(errText, "rows differ") || plan != "pro" || maintenance {
			t.Errorf("state=%q error=%q plan=%q maintenance=%v; want failed, pro, off", state, errText, plan, maintenance)
		}
		if st, deleted := dbState(t, rec.ID); !deleted || st != "deleting" {
			t.Errorf("new database %s deleted=%v, want deleting", st, deleted)
		}
		if !canLogin(t, schema+"_func") {
			t.Error("the shared copy's logins were closed although the upgrade failed")
		}
	})

	t.Run("cutover resumes after an attempt that flipped the routing", func(t *testing.T) {
		projectID, upgradeID, _ := newUpgrade(t, "cutting_over", "pro_plus")
		rec := standby(t, projectID)
		mustExec(t, admin, `UPDATE project_databases SET state = 'active' WHERE id = $1`, rec.ID)
		mustExec(t, admin, `UPDATE projects SET plan = 'pro_plus', maintenance_mode = true WHERE id = $1`, projectID)
		mustExec(t, admin, `UPDATE project_upgrades SET project_database_id = $1 WHERE id = $2`, rec.ID, upgradeID)
		if err := run(worker(developer, seams{}), upgradeID); err != nil {
			t.Fatalf("Work: %v", err)
		}
		state, _, plan, maintenance := read(t, projectID, upgradeID)
		if state != "live" || plan != "pro_plus" || maintenance {
			t.Errorf("state=%q plan=%q maintenance=%v; want live, pro_plus, off", state, plan, maintenance)
		}
	})

	// Rollback and purge (#685, PR 3b). River's tables, and an insert-only
	// client on the developer pool as the gateway's upgrade service has.
	riverReady := func(t *testing.T) *river.Client[pgx.Tx] {
		t.Helper()
		migrator := poolAsRole(t, adminURL, "eurobase_migrator")
		rm, err := rivermigrate.New(riverpgxv5.New(migrator), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rm.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
			t.Fatal(err)
		}
		rc, err := river.NewClient(riverpgxv5.New(developer), &river.Config{})
		if err != nil {
			t.Fatal(err)
		}
		return rc
	}
	// liveUpgrade: a project moved to its own database, its shared copy
	// (with a row) kept and closed, as cutover leaves it.
	liveUpgrade := func(t *testing.T) (projectID, upgradeID, schema, slug, dbID string) {
		t.Helper()
		projectID, upgradeID, schema = newUpgrade(t, "live", "pro_plus")
		rec := standby(t, projectID)
		mustExec(t, admin, `UPDATE project_databases SET state = 'active' WHERE id = $1`, rec.ID)
		mustExec(t, admin, `UPDATE projects SET plan = 'pro_plus' WHERE id = $1`, projectID)
		mustExec(t, admin, `UPDATE project_upgrades SET project_database_id = $1, cutover_at = now() - interval '1 day' WHERE id = $2`, rec.ID, upgradeID)
		// As in production: the schema is the migrator's (provision_tenant),
		// the app table the project's _ddl role's (converged).
		mustExec(t, admin, `SET ROLE eurobase_migrator; CREATE SCHEMA `+schema+`; CREATE TABLE `+schema+`.notes (n int); INSERT INTO `+schema+`.notes VALUES (1); RESET ROLE`)
		mustExec(t, admin, `ALTER TABLE `+schema+`.notes OWNER TO `+schema+`_ddl`)
		mustExec(t, admin, `ALTER ROLE `+schema+`_func NOLOGIN; ALTER ROLE `+schema+`_ddl NOLOGIN`)
		t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
		if err := admin.QueryRow(ctx, `SELECT slug FROM projects WHERE id = $1`, projectID).Scan(&slug); err != nil {
			t.Fatal(err)
		}
		return projectID, upgradeID, schema, slug, rec.ID
	}
	jobQueued := func(t *testing.T, kind, upgradeID string) bool {
		t.Helper()
		var ok bool
		if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM river_job WHERE kind = $1 AND args->>'upgrade_id' = $2)`,
			kind, upgradeID).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	schemaExists := func(t *testing.T, schema string) bool {
		t.Helper()
		var ok bool
		if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	rollbackJob := func(upgradeID string, attempt int) *river.Job[jobs.RollbackUpgradeArgs] {
		return &river.Job[jobs.RollbackUpgradeArgs]{JobRow: &rivertype.JobRow{Attempt: attempt, MaxAttempts: 10}, Args: jobs.RollbackUpgradeArgs{UpgradeID: upgradeID}}
	}
	purgeJob := func(upgradeID string) *river.Job[jobs.PurgeUpgradeSourceArgs] {
		return &river.Job[jobs.PurgeUpgradeSourceArgs]{JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 5}, Args: jobs.PurgeUpgradeSourceArgs{UpgradeID: upgradeID}}
	}

	t.Run("rollback: back on the shared copy, plan restored, logins reopened, database kept", func(t *testing.T) {
		svc := upgrade.NewService(developer, riverReady(t))
		projectID, upgradeID, schema, slug, dbID := liveUpgrade(t)
		if err := svc.RollbackUpgrade(ctx, upgradeID, "not-"+slug); !errors.Is(err, upgrade.ErrRollbackConfirmation) {
			t.Fatalf("wrong slug: err = %v, want ErrRollbackConfirmation", err)
		}
		if err := svc.AbortUpgrade(ctx, upgradeID); !errors.Is(err, upgrade.ErrUpgradeNotAbortable) {
			t.Fatalf("abort of a live upgrade: err = %v, want ErrUpgradeNotAbortable", err)
		}
		// Migration history: v1 from before the move stays, v2 applied on the
		// project's own database since the move goes (it never ran on the
		// shared copy).
		mustExec(t, admin, `INSERT INTO tenant_migrations (project_id, version, sql, checksum, applied_at)
			VALUES ($1, 1, 'select 1', 'c1', now() - interval '3 days'), ($1, 2, 'select 2', 'c2', now())`, projectID)
		if err := svc.RollbackUpgrade(ctx, upgradeID, slug); err != nil {
			t.Fatalf("RollbackUpgrade: %v", err)
		}
		if state, _, _, _ := read(t, projectID, upgradeID); state != "rolling_back" || !jobQueued(t, "rollback_upgrade", upgradeID) {
			t.Fatalf("state = %q, job queued = %v; want rolling_back with a job", state, jobQueued(t, "rollback_upgrade", upgradeID))
		}
		if st := runnerState(t, projectID); st != "upgrading" {
			t.Errorf("runner_get_tenant_db while rolling back = %q, want upgrading (functions and cron pause)", st)
		}
		var reopened []string
		w := &RollbackUpgradeWorker{
			Up: worker(developer, seams{}),
			ReopenShared: func(_ context.Context, sch string) error {
				reopened = append(reopened, sch)
				mustExec(t, admin, `ALTER ROLE `+sch+`_func LOGIN; ALTER ROLE `+sch+`_ddl LOGIN`)
				return nil
			},
			RouteWait: 10 * time.Millisecond,
		}
		if err := w.Work(ctx, rollbackJob(upgradeID, 1)); err != nil {
			t.Fatalf("Work: %v", err)
		}
		state, _, plan, maintenance := read(t, projectID, upgradeID)
		if state != "rolled_back" || plan != "pro" || maintenance {
			t.Errorf("state=%q plan=%q maintenance=%v; want rolled_back, pro, off", state, plan, maintenance)
		}
		if st, deleted := dbState(t, dbID); st != "deleting" || !deleted {
			t.Errorf("own database %s deleted=%v, want deleting (kept for the 7-day sweeper)", st, deleted)
		}
		if len(reopened) != 1 || reopened[0] != schema || !canLogin(t, schema+"_func") {
			t.Errorf("reopened %v, _func login %v; want the shared logins open again", reopened, canLogin(t, schema+"_func"))
		}
		if st := runnerState(t, projectID); st != "" {
			t.Errorf("runner_get_tenant_db after the rollback = %q, want no row (shared cluster)", st)
		}
		if !schemaExists(t, schema) {
			t.Error("the shared copy is gone")
		}
		var versions []int64
		rows, err := admin.Query(ctx, `SELECT version FROM tenant_migrations WHERE project_id = $1 ORDER BY version`, projectID)
		if err != nil {
			t.Fatal(err)
		}
		if versions, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			t.Fatal(err)
		}
		if len(versions) != 1 || versions[0] != 1 {
			t.Errorf("migration history after the rollback = %v, want [1] (v2 ran only on the project's own database)", versions)
		}
		// Idempotent, and the project can be upgraded again.
		if err := w.Work(ctx, rollbackJob(upgradeID, 2)); err != nil {
			t.Errorf("second Work: %v", err)
		}
		mustExec(t, admin, `INSERT INTO project_upgrades (project_id, from_plan, to_plan, state) VALUES ($1, 'pro', 'pro_plus', 'requested')`, projectID)
	})

	t.Run("rollback: only live, within the window; refused when the project changed", func(t *testing.T) {
		svc := upgrade.NewService(developer, riverReady(t))
		_, upgradeID, _, slug, _ := liveUpgrade(t)
		mustExec(t, admin, `UPDATE project_upgrades SET cutover_at = now() - interval '8 days' WHERE id = $1`, upgradeID)
		if err := svc.RollbackUpgrade(ctx, upgradeID, slug); !errors.Is(err, upgrade.ErrRollbackWindowOver) {
			t.Errorf("after 8 days: err = %v, want ErrRollbackWindowOver", err)
		}
		projectID2, upgradeID2, _ := newUpgrade(t, "copying", "pro_plus")
		var slug2 string
		if err := admin.QueryRow(ctx, `SELECT slug FROM projects WHERE id = $1`, projectID2).Scan(&slug2); err != nil {
			t.Fatal(err)
		}
		if err := svc.RollbackUpgrade(ctx, upgradeID2, slug2); !errors.Is(err, upgrade.ErrUpgradeNotLive) {
			t.Errorf("copying: err = %v, want ErrUpgradeNotLive", err)
		}
		// A running subscription: billing doesn't follow a rollback.
		projectIDs, upgradeIDs, _, slugS, _ := liveUpgrade(t)
		mustExec(t, admin, `INSERT INTO subscriptions (project_id, plan, status) VALUES ($1, 'team', 'active')`, projectIDs)
		t.Cleanup(func() {
			_, _ = admin.Exec(context.Background(), `DELETE FROM subscriptions WHERE project_id = $1`, projectIDs)
		})
		if err := svc.RollbackUpgrade(ctx, upgradeIDs, slugS); !errors.Is(err, upgrade.ErrPayingProject) {
			t.Errorf("with a subscription: err = %v, want ErrPayingProject", err)
		}
		// A restore of the project's database in flight: refused by the worker.
		projectIDr, upgradeIDr, _, _, dbIDr := liveUpgrade(t)
		mustExec(t, admin, `UPDATE project_upgrades SET state = 'rolling_back' WHERE id = $1`, upgradeIDr)
		mustExec(t, admin, `INSERT INTO restore_operations (project_id, kind, source_ref, state, old_instance_id)
			VALUES ($1, 'snapshot', 'snap', 'provisioning', $2)`, projectIDr, dbIDr)
		t.Cleanup(func() {
			_, _ = admin.Exec(context.Background(), `DELETE FROM restore_operations WHERE project_id = $1`, projectIDr)
		})
		wr := &RollbackUpgradeWorker{Up: worker(developer, seams{}), ReopenShared: func(context.Context, string) error { return nil }, RouteWait: time.Millisecond}
		if err := wr.Work(ctx, rollbackJob(upgradeIDr, 1)); err == nil {
			t.Error("rollback ran during a restore")
		}
		if state, errText, _, _ := read(t, projectIDr, upgradeIDr); state != "live" || !strings.Contains(errText, "restore") {
			t.Errorf("during a restore: state=%q error=%q, want live with the reason", state, errText)
		}
		// Without a way to reopen the shared logins: refused before anything changes.
		projectIDn, upgradeIDn, _, _, dbIDn := liveUpgrade(t)
		mustExec(t, admin, `UPDATE project_upgrades SET state = 'rolling_back' WHERE id = $1`, upgradeIDn)
		if err := (&RollbackUpgradeWorker{Up: worker(developer, seams{})}).Work(ctx, rollbackJob(upgradeIDn, 1)); err == nil {
			t.Error("rollback ran without ReopenShared")
		}
		if st, deleted := dbState(t, dbIDn); st != "active" || deleted {
			t.Errorf("without ReopenShared: own database %s deleted=%v, want untouched", st, deleted)
		}
		if _, _, plan, maintenance := read(t, projectIDn, upgradeIDn); plan != "pro_plus" || maintenance {
			t.Errorf("without ReopenShared: plan=%q maintenance=%v, want pro_plus, off", plan, maintenance)
		}

		// The worker refuses (and puts the upgrade back to live) when the
		// project's plan changed meanwhile; nothing else changes.
		projectID3, upgradeID3, schema3, _, dbID3 := liveUpgrade(t)
		mustExec(t, admin, `UPDATE project_upgrades SET state = 'rolling_back' WHERE id = $1`, upgradeID3)
		mustExec(t, admin, `UPDATE projects SET plan = 'team' WHERE id = $1`, projectID3)
		w := &RollbackUpgradeWorker{Up: worker(developer, seams{}), ReopenShared: func(context.Context, string) error { return nil }, RouteWait: time.Millisecond}
		if err := w.Work(ctx, rollbackJob(upgradeID3, 1)); err == nil {
			t.Fatal("Work succeeded")
		}
		state, errText, plan, maintenance := read(t, projectID3, upgradeID3)
		if state != "live" || !strings.Contains(errText, "rollback refused") || plan != "team" || maintenance {
			t.Errorf("state=%q error=%q plan=%q maintenance=%v; want live, refused, team, off", state, errText, plan, maintenance)
		}
		if st, deleted := dbState(t, dbID3); st != "active" || deleted {
			t.Errorf("own database %s deleted=%v, want untouched", st, deleted)
		}
		if canLogin(t, schema3+"_func") {
			t.Error("the shared logins were reopened")
		}
	})

	t.Run("confirm queues the purge; the purge drops the shared copy only while the project runs on its own database", func(t *testing.T) {
		svc := upgrade.NewService(developer, riverReady(t))
		projectID, upgradeID, schema, _, _ := liveUpgrade(t)
		if err := svc.ConfirmUpgrade(ctx, upgradeID); err != nil {
			t.Fatalf("ConfirmUpgrade: %v", err)
		}
		if state, _, _, _ := read(t, projectID, upgradeID); state != "confirmed" || !jobQueued(t, "purge_upgrade_source", upgradeID) {
			t.Fatalf("state = %q; want confirmed with a purge job", state)
		}
		p := &PurgeUpgradeSourceWorker{Up: worker(developer, seams{})}
		if err := p.Work(ctx, purgeJob(upgradeID)); err != nil {
			t.Fatalf("purge: %v", err)
		}
		var purged bool
		if err := admin.QueryRow(ctx, `SELECT purged_at IS NOT NULL FROM project_upgrades WHERE id = $1`, upgradeID).Scan(&purged); err != nil {
			t.Fatal(err)
		}
		if schemaExists(t, schema) || !purged {
			t.Errorf("schema exists %v, purged %v; want dropped and recorded", schemaExists(t, schema), purged)
		}
		if err := p.Work(ctx, purgeJob(upgradeID)); err != nil {
			t.Errorf("second purge: %v", err)
		}

		// A restore during the window replaced the upgrade's database row:
		// still purged (the project runs on a database of its own).
		projectIDp, upgradeIDp, schemaP, _, dbIDp := liveUpgrade(t)
		mustExec(t, admin, `UPDATE project_upgrades SET state = 'confirmed' WHERE id = $1`, upgradeIDp)
		mustExec(t, admin, `UPDATE project_databases SET state = 'deleting', deleted_at = now() WHERE id = $1`, dbIDp)
		restored := standby(t, projectIDp)
		mustExec(t, admin, `UPDATE project_databases SET state = 'active' WHERE id = $1`, restored.ID)
		if err := p.Work(ctx, purgeJob(upgradeIDp)); err != nil {
			t.Errorf("purge after a restore: %v", err)
		}
		if schemaExists(t, schemaP) {
			t.Error("after a restore: the shared copy was kept")
		}

		// Not on its own database (e.g. rolled back by hand): kept.
		_, upgradeID2, schema2, _, dbID2 := liveUpgrade(t)
		mustExec(t, admin, `UPDATE project_upgrades SET state = 'confirmed' WHERE id = $1`, upgradeID2)
		mustExec(t, admin, `UPDATE project_databases SET state = 'deleting', deleted_at = now() WHERE id = $1`, dbID2)
		if err := p.Work(ctx, purgeJob(upgradeID2)); err == nil {
			t.Error("purge succeeded for a project not on its own database")
		}
		if !schemaExists(t, schema2) {
			t.Error("the shared copy was dropped although the project doesn't run on its own database")
		}
	})

	t.Run("paid upgrade: cutover swaps the subscriptions with the routing", func(t *testing.T) {
		// paidCutover: a paid upgrade whose earlier attempt flipped the
		// routing, its checkout in checkoutState.
		paidCutover := func(t *testing.T, checkoutState string) (projectID, upgradeID, proSub, checkoutID string) {
			t.Helper()
			projectID, upgradeID, _ = newUpgrade(t, "cutting_over", "pro_plus")
			rec := standby(t, projectID)
			mustExec(t, admin, `UPDATE project_databases SET state = 'active' WHERE id = $1`, rec.ID)
			mustExec(t, admin, `UPDATE projects SET maintenance_mode = true WHERE id = $1`, projectID)
			mustExec(t, admin, `UPDATE platform_users SET mollie_customer_id = $2 WHERE id = $1`, projectID, "cst_"+projectID[:8])
			if err := admin.QueryRow(ctx, `INSERT INTO subscriptions (project_id, plan, status, price_cents, mollie_customer_id, mollie_subscription_id)
				VALUES ($1, 'pro', 'active', 2500, $2, $3) RETURNING id`, projectID, "cst_"+projectID[:8], "sub_"+projectID).Scan(&proSub); err != nil {
				t.Fatal(err)
			}
			if err := admin.QueryRow(ctx, `INSERT INTO upgrade_checkouts (project_id, owner_id, from_plan, to_plan, pro_subscription_id, price_cents, amount_cents, state, paid_at)
				VALUES ($1, $1, 'pro', 'pro_plus', $2, 5900, 5900, $3, now()) RETURNING id`, projectID, proSub, checkoutState).Scan(&checkoutID); err != nil {
				t.Fatal(err)
			}
			mustExec(t, admin, `UPDATE project_upgrades SET project_database_id = $1, checkout_id = $2 WHERE id = $3`, rec.ID, checkoutID, upgradeID)
			t.Cleanup(func() {
				c := context.Background()
				_, _ = admin.Exec(c, `UPDATE project_upgrades SET checkout_id = NULL WHERE id = $1`, upgradeID)
				_, _ = admin.Exec(c, `DELETE FROM upgrade_checkouts WHERE id = $1`, checkoutID)
				_, _ = admin.Exec(c, `DELETE FROM subscriptions WHERE project_id = $1`, projectID)
			})
			return
		}
		projectID, upgradeID, proSub, checkoutID := paidCutover(t, "upgrading")
		if err := run(worker(developer, seams{}), upgradeID); err != nil {
			t.Fatalf("Work: %v", err)
		}
		state, _, plan, maintenance := read(t, projectID, upgradeID)
		if state != "live" || plan != "pro_plus" || maintenance {
			t.Errorf("state=%q plan=%q maintenance=%v; want live, pro_plus, off", state, plan, maintenance)
		}
		var proStatus, cState string
		var plusPlan *string
		if err := admin.QueryRow(ctx, `SELECT s.status, c.state, pp.plan FROM upgrade_checkouts c
			JOIN subscriptions s ON s.id = $2 LEFT JOIN subscriptions pp ON pp.id = c.pro_plus_subscription_id
			WHERE c.id = $1`, checkoutID, proSub).Scan(&proStatus, &cState, &plusPlan); err != nil {
			t.Fatal(err)
		}
		if proStatus != "canceled" || cState != "swap_pending" || plusPlan == nil || *plusPlan != "pro_plus" {
			t.Errorf("Pro %s, checkout %s, Pro+ row %v; want canceled, swap_pending, a pro_plus row", proStatus, cState, plusPlan)
		}
		// Rollback of a paid upgrade: refused while its swap is still
		// running (swap_pending), then the billing goes back with the
		// plan in the worker's transaction.
		var slug, schema string
		if err := admin.QueryRow(ctx, `SELECT slug, schema_name FROM projects WHERE id = $1`, projectID).Scan(&slug, &schema); err != nil {
			t.Fatal(err)
		}
		usvc := upgrade.NewService(developer, riverReady(t))
		if err := usvc.RollbackUpgrade(ctx, upgradeID, slug); !errors.Is(err, upgrade.ErrRollbackBillingPending) {
			t.Errorf("rollback while the swap runs: err = %v, want ErrRollbackBillingPending", err)
		}
		mustExec(t, admin, `UPDATE upgrade_checkouts SET state = 'done' WHERE id = $1`, checkoutID)
		mustExec(t, admin, `UPDATE project_upgrades SET cutover_at = now() WHERE id = $1`, upgradeID)
		if err := usvc.RollbackUpgrade(ctx, upgradeID, slug); err != nil {
			t.Fatalf("rollback of a paid upgrade: %v", err)
		}
		mustExec(t, admin, `SET ROLE eurobase_migrator; CREATE SCHEMA `+schema+`; RESET ROLE`)
		t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
		rw := &RollbackUpgradeWorker{Up: worker(developer, seams{}), ReopenShared: func(context.Context, string) error { return nil }, RouteWait: time.Millisecond}
		if err := rw.Work(ctx, rollbackJob(upgradeID, 1)); err != nil {
			t.Fatalf("rollback worker: %v", err)
		}
		state, _, plan, _ = read(t, projectID, upgradeID)
		var restored *string
		var ppStatus string
		if err := admin.QueryRow(ctx, `SELECT c.state, c.restored_pro_subscription_id::text, pp.status FROM upgrade_checkouts c
			JOIN subscriptions pp ON pp.id = c.pro_plus_subscription_id WHERE c.id = $1`, checkoutID).Scan(&cState, &restored, &ppStatus); err != nil {
			t.Fatal(err)
		}
		if state != "rolled_back" || plan != "pro" || cState != "rollback_pending" || restored == nil || ppStatus != "canceled" {
			t.Errorf("after the rollback: upgrade %s, plan %s, checkout %s, restored %v, Pro+ %s; want rolled_back, pro, rollback_pending, a Pro row, canceled",
				state, plan, cState, restored, ppStatus)
		}

		// After the routing flipped (an attempt by older code), a refused
		// swap is retried, never failed: the project runs on its new
		// database.
		projectID3, upgradeID3, _, _ := paidCutover(t, "refund_pending")
		mustExec(t, admin, `UPDATE projects SET plan = 'pro_plus' WHERE id = $1`, projectID3)
		if err := run(worker(developer, seams{}), upgradeID3); err == nil {
			t.Fatal("Work succeeded with a checkout that can't be swapped")
		}
		state3, _, _, _ := read(t, projectID3, upgradeID3)
		var dbID3 string
		_ = admin.QueryRow(ctx, `SELECT project_database_id FROM project_upgrades WHERE id = $1`, upgradeID3).Scan(&dbID3)
		if st, deleted := dbState(t, dbID3); state3 != "cutting_over" || deleted || st != "active" {
			t.Errorf("after the flip: upgrade %s, database %s deleted=%v; want cutting_over, active, kept", state3, st, deleted)
		}

		// A checkout that can't be swapped (here: its payment is being
		// refunded): nothing in the transaction happens and the upgrade
		// fails cleanly, the project back on the shared cluster and
		// unfrozen.
		projectID2, upgradeID2, proSub2, checkoutID2 := paidCutover(t, "refund_pending")
		var dbID2 string
		if err := admin.QueryRow(ctx, `SELECT project_database_id FROM project_upgrades WHERE id = $1`, upgradeID2).Scan(&dbID2); err != nil {
			t.Fatal(err)
		}
		mustExec(t, admin, `UPDATE project_databases SET state = 'standby' WHERE id = $1`, dbID2)
		mustExec(t, admin, `UPDATE project_upgrades SET copy_result = '{"schema": "copied"}' WHERE id = $1`, upgradeID2)
		mustExec(t, admin, `UPDATE projects SET plan = 'pro' WHERE id = $1`, projectID2)
		_ = run(worker(developer, seams{}), upgradeID2)
		state, errText, plan, maintenance := read(t, projectID2, upgradeID2)
		if state != "failed" || !strings.Contains(errText, "swap the subscriptions") || plan != "pro" || maintenance {
			t.Errorf("state=%q error=%q plan=%q maintenance=%v; want failed by the swap, pro, unfrozen", state, errText, plan, maintenance)
		}
		if st, deleted := dbState(t, dbID2); !deleted || st != "deleting" {
			t.Errorf("new database %s deleted=%v, want deleting", st, deleted)
		}
		if err := admin.QueryRow(ctx, `SELECT s.status, c.state FROM upgrade_checkouts c JOIN subscriptions s ON s.id = $2 WHERE c.id = $1`,
			checkoutID2, proSub2).Scan(&proStatus, &cState); err != nil {
			t.Fatal(err)
		}
		if proStatus != "active" || cState != "refund_pending" {
			t.Errorf("Pro %s, checkout %s; want both unchanged", proStatus, cState)
		}
	})

	t.Run("paid upgrade: one per checkout, the credited Pro subscription is accepted, another one refuses", func(t *testing.T) {
		svc := upgrade.NewService(developer, riverReady(t))
		projectID, oldUpgrade, _ := newUpgrade(t, "failed", "pro_plus")
		_ = oldUpgrade
		var ownerID, subID, checkoutID string
		if err := admin.QueryRow(ctx, `SELECT owner_id FROM projects WHERE id = $1`, projectID).Scan(&ownerID); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRow(ctx, `INSERT INTO subscriptions (project_id, plan, status) VALUES ($1, 'pro', 'active') RETURNING id`, projectID).Scan(&subID); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRow(ctx, `INSERT INTO upgrade_checkouts (project_id, owner_id, from_plan, to_plan, pro_subscription_id, price_cents, amount_cents, state)
			VALUES ($1, $2, 'pro', 'pro_plus', $3, 5900, 5900, 'paid') RETURNING id`, projectID, ownerID, subID).Scan(&checkoutID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			c := context.Background()
			_, _ = admin.Exec(c, `DELETE FROM project_upgrades WHERE checkout_id = $1`, checkoutID)
			_, _ = admin.Exec(c, `DELETE FROM upgrade_checkouts WHERE id = $1`, checkoutID)
			_, _ = admin.Exec(c, `DELETE FROM subscriptions WHERE project_id = $1`, projectID)
		})
		// The admin path still refuses a paying project.
		if _, err := svc.RequestUpgrade(ctx, projectID, "", "pro_plus"); !errors.Is(err, upgrade.ErrPayingProject) {
			t.Errorf("admin upgrade of a paying project: err = %v, want ErrPayingProject", err)
		}
		// Two callers at once (the webhook and the sweep, two gateway pods):
		// both get the same upgrade; neither sees "upgrade in flight" (which
		// billing would take for a refusal and refund).
		type res struct {
			id  string
			err error
		}
		results := make(chan res, 2)
		for i := 0; i < 2; i++ {
			go func() {
				id, err := svc.RequestPaidUpgrade(ctx, checkoutID)
				results <- res{id, err}
			}()
		}
		r1, r2 := <-results, <-results
		if r1.err != nil || r2.err != nil || r1.id == "" || r1.id != r2.id {
			t.Fatalf("concurrent RequestPaidUpgrade: %+v, %+v; want the same upgrade twice", r1, r2)
		}
		id := r1.id
		again, err := svc.RequestPaidUpgrade(ctx, checkoutID)
		if err != nil || again != id || !jobQueued(t, "upgrade_project", id) {
			t.Fatalf("second call: %q, %v; want the same upgrade %q with its job", again, err, id)
		}
		if st, err := svc.UpgradeStateForCheckout(ctx, checkoutID); err != nil || st != "requested" {
			t.Errorf("state for checkout = %q, %v; want requested", st, err)
		}
		// The worker's checks accept the credited Pro subscription: the run
		// gets past them and stops at provisioning (none in this test).
		err = run(worker(developer, seams{}), id)
		if err == nil || strings.Contains(err.Error(), "running subscription") {
			t.Errorf("worker: err = %v; want it past the subscription check (stopped at provisioning)", err)
		}

		// Another subscription next to the credited one: refused.
		projectID2, _, _ := newUpgrade(t, "failed", "pro_plus")
		var owner2, sub2, checkout2 string
		if err := admin.QueryRow(ctx, `SELECT owner_id FROM projects WHERE id = $1`, projectID2).Scan(&owner2); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueryRow(ctx, `INSERT INTO subscriptions (project_id, plan, status) VALUES ($1, 'pro', 'active') RETURNING id`, projectID2).Scan(&sub2); err != nil {
			t.Fatal(err)
		}
		mustExec(t, admin, `INSERT INTO subscriptions (project_id, plan, status) VALUES ($1, 'team', 'scheduled')`, projectID2)
		if err := admin.QueryRow(ctx, `INSERT INTO upgrade_checkouts (project_id, owner_id, from_plan, to_plan, pro_subscription_id, price_cents, amount_cents, state)
			VALUES ($1, $2, 'pro', 'pro_plus', $3, 5900, 5900, 'paid') RETURNING id`, projectID2, owner2, sub2).Scan(&checkout2); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			c := context.Background()
			_, _ = admin.Exec(c, `DELETE FROM upgrade_checkouts WHERE id = $1`, checkout2)
			_, _ = admin.Exec(c, `DELETE FROM subscriptions WHERE project_id = $1`, projectID2)
		})
		if _, err := svc.RequestPaidUpgrade(ctx, checkout2); !errors.Is(err, upgrade.ErrPayingProject) {
			t.Errorf("with another subscription: err = %v, want ErrPayingProject", err)
		}
	})
}
