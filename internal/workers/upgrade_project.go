package workers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/upgradecopy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// UpgradeProjectWorker moves a Free / Pro project from the shared cluster
// onto a database of its own (Pro+, Team, Legal Team; #685). Enqueued by
// upgrade.Service.RequestUpgrade with jobs.UpgradeProjectArgs.
//
//		requested → provisioning → copying → cutting_over → live
//		    ↓            ↓            ↓
//		  failed       failed       failed      (cutting_over is never failed:
//		                                         it retries until live)
//
//	  - requested: CheckProject + Inspect on the shared cluster (read only).
//	    A blocking finding fails the upgrade before anything is created.
//	  - provisioning: EnsureStandby creates the instance on the target
//	    plan's size, encrypted and bootstrapped, with its row in state
//	    standby: no route serves the project from it. The project keeps
//	    running on the shared cluster meanwhile (no freeze).
//	  - copying: the freeze. maintenance_mode stops SDK traffic, the
//	    gateway refuses console / MCP / CLI writes (upgrade_freeze.go), and
//	    functions / cron get 'upgrading' from runner_get_tenant_db (000188).
//	    CheckProject again, a wait until no transaction still writes to the
//	    tenant schema, then upgradecopy.Copy (snapshot, restore, rows,
//	    verify).
//	  - cutting_over: one transaction under the project's row lock flips
//	    the standby row to active and the plan; then the shared copy's
//	    logins are closed (the keepers skip moved projects), maintenance is
//	    cleared, state live.
//
// A failure before cutover leaves the project on the shared cluster: the
// freeze is lifted, the standby row is marked deleted (the deprovision
// sweeper removes the instance), the upgrade is failed, ops alerted. Once
// the routing has flipped nothing is undone automatically: errors retry
// and alert ops on the last attempt.
//
// The shared copy stays as it was at the freeze, for a rollback window;
// purging it after that window and the admin rollback are a later step.
type UpgradeProjectWorker struct {
	river.WorkerDefaults[jobs.UpgradeProjectArgs]

	// Pool must be the DEVELOPER pool (eurobase_developer). It reads
	// project_upgrades, which migration 000117 revokes from
	// eurobase_gateway, every write runs SET LOCAL ROLE eurobase_migrator,
	// and the copy reads the tenant schema with row security off (as the
	// export does). On the gateway pool every upgrade failed at its first
	// query and couldn't even record the failure (#673).
	Pool *pgxpool.Pool

	// Provisioner creates the instance (EnsureStandby), sharing every bit
	// of the create-time path: cipher, provider idempotency, encryption,
	// runtime + readonly credentials, backup schedule.
	Provisioner *ProvisionTeamDatabaseWorker

	// Repo and Cipher read the standby row and open its owner password.
	Repo   *dbprovider.Repo
	Cipher *dbprovider.Cipher

	// Audit records each step on the project (nil: not recorded).
	Audit *audit.Service
	// Alert tells ops about a failed or stuck upgrade (nil: logged only).
	Alert func(title, description string)

	// Test seams; nil uses the real thing.
	provision  func(ctx context.Context, args jobs.ProvisionTeamDatabaseArgs, attempt int, key string) (*dbprovider.Record, error)
	copyFn     func(ctx context.Context, src upgradecopy.Source, dst upgradecopy.Target, opts upgradecopy.Options) (*upgradecopy.Result, error)
	inspectFn  func(ctx context.Context, pool *pgxpool.Pool, schema string, opts upgradecopy.InspectOptions) (*upgradecopy.Report, error)
	checkFn    func(ctx context.Context, pool *pgxpool.Pool, projectID, upgradeID string) ([]upgradecopy.Finding, error)
	ownerDSNFn func(ctx context.Context, row *upgradeRow) (string, error)
}

// upgradeJobTimeout bounds one attempt: creating an instance takes 5–10
// minutes, the copy of the largest shared project a few more.
const upgradeJobTimeout = 60 * time.Minute

// Timeout overrides River's one-minute default.
func (w *UpgradeProjectWorker) Timeout(*river.Job[jobs.UpgradeProjectArgs]) time.Duration {
	return upgradeJobTimeout
}

// Freeze timings. upgradeMinDrain lets requests that passed the
// maintenance check before it was set finish; upgradeWriterWait bounds the
// wait for transactions still writing to the tenant schema (longer than
// the longest statement timeout of a plan on the shared cluster).
var (
	upgradeMinDrain   = 5 * time.Second
	upgradeWriterWait = 75 * time.Second
	upgradeWriterPoll = time.Second
)

// errBlocked marks a failure that retrying won't fix.
var errBlocked = errors.New("the project can't move now")

func (w *UpgradeProjectWorker) Work(ctx context.Context, job *river.Job[jobs.UpgradeProjectArgs]) error {
	if w.Pool == nil {
		return river.JobCancel(errors.New("upgrade_project worker: pool not configured"))
	}
	upgradeID := job.Args.UpgradeID
	logger := slog.With("upgrade_id", upgradeID)

	row, err := w.loadUpgrade(ctx, upgradeID)
	if err != nil {
		logger.Error("load upgrade row failed", "error", err)
		return err
	}
	logger = logger.With("project_id", row.projectID, "to_plan", row.toPlan)
	final := job.Attempt >= job.MaxAttempts && job.MaxAttempts > 0

	switch row.state {
	case "requested", "provisioning", "copying", "cutting_over":
	default:
		logger.Warn("upgrade already in terminal state — skipping", "state", row.state)
		return river.JobCancel(fmt.Errorf("upgrade %s in terminal state %q", upgradeID, row.state))
	}

	if row.state == "requested" {
		if err := w.preflight(ctx, row, upgradeID); err != nil {
			return w.fail(ctx, logger, row, upgradeID, "preflight", err)
		}
		if err := w.updateState(ctx, upgradeID, "provisioning", "requested"); err != nil {
			return w.fail(ctx, logger, row, upgradeID, "advance to provisioning", err)
		}
		w.audit(ctx, row, audit.ActionProjectUpgradeStarted, nil)
		row.state = "provisioning"
		logger.Info("upgrade state: provisioning")
	}

	if row.state == "provisioning" {
		rec, err := w.provisionStandby(ctx, row, upgradeID, job.Attempt)
		if err != nil {
			if final || isCancel(err) {
				return w.fail(ctx, logger, row, upgradeID, "provision the new database", err)
			}
			return fmt.Errorf("provision the new database: %w", err)
		}
		// The freeze starts here: maintenance first, then the state the
		// gateway's write freeze and the runner read.
		if err := w.setMaintenance(ctx, row.projectID, true); err != nil {
			return w.fail(ctx, logger, row, upgradeID, "enter maintenance", err)
		}
		if err := w.markProvisioned(ctx, upgradeID, rec.ID); err != nil {
			return w.fail(ctx, logger, row, upgradeID, "mark provisioned", err)
		}
		row.state = "copying"
		row.databaseID = rec.ID
		logger.Info("upgrade state: copying (freeze on)", "project_database_id", rec.ID)
	}

	if row.state == "copying" {
		frozenAt := time.Now()
		res, err := w.copyFrozen(ctx, logger, row, upgradeID)
		if err != nil {
			if errors.Is(err, errBlocked) || errors.Is(err, upgradecopy.ErrVerify) || final {
				return w.fail(ctx, logger, row, upgradeID, "copy", err)
			}
			// Retry with the freeze kept (Copy starts an unfinished copy
			// over on the same target).
			return fmt.Errorf("copy: %w", err)
		}
		if err := w.updateState(ctx, upgradeID, "cutting_over", "copying"); err != nil {
			return w.fail(ctx, logger, row, upgradeID, "advance to cutting_over", err)
		}
		if err := w.stampCopied(ctx, upgradeID); err != nil {
			logger.Warn("stamp copied_at failed — non-fatal", "error", err)
		}
		row.state = "cutting_over"
		tables := 0
		if res != nil {
			tables = len(res.Tables)
		}
		logger.Info("upgrade state: cutting_over", "copy_seconds", time.Since(frozenAt).Seconds(), "tables", tables)
	}

	if row.state == "cutting_over" {
		if err := w.cutover(ctx, logger, row, upgradeID); err != nil {
			// The routing may already point at the new database: never
			// fail or undo here. Retry; ops are told on the last attempt.
			logger.Error("upgrade cutover failed", "error", err)
			if final {
				w.alert(row, "Upgrade stuck at cutover",
					fmt.Sprintf("Project %s (%s → %s), upgrade %s: %v. The project may already run on its new database with maintenance on; check and finish by hand.",
						row.projectSlug, row.fromPlan, row.toPlan, upgradeID, err))
			}
			return fmt.Errorf("cutover: %w", err)
		}
		w.audit(ctx, row, audit.ActionProjectUpgradeLive, map[string]interface{}{"project_database_id": row.databaseID})
		logger.Info("upgrade state: live (project now on its own database)")
	}
	return nil
}

func isCancel(err error) bool {
	var c *river.JobCancelError
	return errors.As(err, &c)
}

// upgradeRow is what loadUpgrade returns.
type upgradeRow struct {
	projectID   string
	projectSlug string
	projectName string
	schema      string
	state       string
	fromPlan    string
	toPlan      string
	databaseID  string
}

func (w *UpgradeProjectWorker) loadUpgrade(ctx context.Context, upgradeID string) (*upgradeRow, error) {
	var r upgradeRow
	var schema, dbID *string
	err := w.Pool.QueryRow(ctx,
		`SELECT u.project_id, p.slug, p.name, p.schema_name, u.state, u.from_plan, u.to_plan,
		        u.project_database_id::text
		   FROM public.project_upgrades u
		   JOIN public.projects p ON p.id = u.project_id
		  WHERE u.id = $1`,
		upgradeID,
	).Scan(&r.projectID, &r.projectSlug, &r.projectName, &schema, &r.state, &r.fromPlan, &r.toPlan, &dbID)
	if err != nil {
		return nil, fmt.Errorf("load upgrade row: %w", err)
	}
	if schema != nil {
		r.schema = *schema
	}
	if dbID != nil {
		r.databaseID = *dbID
	}
	return &r, nil
}

// preflight refuses a project that can't move: its platform state
// (CheckProject) and what its schema holds (Inspect, against the target
// plan's database size).
func (w *UpgradeProjectWorker) preflight(ctx context.Context, row *upgradeRow, upgradeID string) error {
	if row.schema == "" {
		return fmt.Errorf("%w: the project has no schema on the shared cluster", errBlocked)
	}
	check := w.checkFn
	if check == nil {
		check = upgradecopy.CheckProject
	}
	findings, err := check(ctx, w.Pool, row.projectID, upgradeID)
	if err != nil {
		return err
	}
	var limitBytes int64
	var sizeMB *int
	if err := w.Pool.QueryRow(ctx, `SELECT db_size_mb FROM public.plan_limits WHERE plan = $1`, row.toPlan).Scan(&sizeMB); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read plan size: %w", err)
	}
	if sizeMB != nil && *sizeMB > 0 {
		limitBytes = int64(*sizeMB) << 20
	}
	inspect := w.inspectFn
	if inspect == nil {
		inspect = upgradecopy.Inspect
	}
	rep, err := inspect(ctx, w.Pool, row.schema, upgradecopy.InspectOptions{LimitBytes: limitBytes})
	if err != nil {
		return err
	}
	findings = append(findings, rep.Findings...)
	if upgradecopy.Blocking(findings) {
		return fmt.Errorf("%w: %s", errBlocked, describeFindings(findings))
	}
	return nil
}

func describeFindings(fs []upgradecopy.Finding) string {
	out := ""
	for _, f := range fs {
		if !f.Blocking {
			continue
		}
		if out != "" {
			out += "; "
		}
		out += f.Code + ": " + f.Detail
	}
	return out
}

func (w *UpgradeProjectWorker) provisionStandby(ctx context.Context, row *upgradeRow, upgradeID string, attempt int) (*dbprovider.Record, error) {
	provision := w.provision
	if provision == nil {
		if w.Provisioner == nil {
			return nil, river.JobCancel(errors.New("Provisioner not configured"))
		}
		provision = w.Provisioner.EnsureStandby
	}
	return provision(ctx, jobs.ProvisionTeamDatabaseArgs{
		ProjectID: row.projectID,
		Slug:      row.projectSlug,
		Provider:  "scaleway",
		Region:    "fr-par",
		Size:      string(dbprovider.SizeForPlan(row.toPlan)),
	}, attempt, fmt.Sprintf("upgrade-%s", upgradeID))
}

// copyFrozen runs inside the freeze: the project's state is checked again,
// in-flight writes are waited out, then the schema is copied and
// verified.
func (w *UpgradeProjectWorker) copyFrozen(ctx context.Context, logger *slog.Logger, row *upgradeRow, upgradeID string) (*upgradecopy.Result, error) {
	// Idempotent: a retry after a crash between setting maintenance and
	// the state change, or an admin who cleared it by hand.
	if err := w.setMaintenance(ctx, row.projectID, true); err != nil {
		return nil, err
	}
	check := w.checkFn
	if check == nil {
		check = upgradecopy.CheckProject
	}
	findings, err := check(ctx, w.Pool, row.projectID, upgradeID)
	if err != nil {
		return nil, err
	}
	if upgradecopy.Blocking(findings) {
		return nil, fmt.Errorf("%w: %s", errBlocked, describeFindings(findings))
	}
	if err := w.waitForWriters(ctx, row.schema); err != nil {
		return nil, err
	}
	if row.databaseID == "" {
		return nil, errors.New("the upgrade has no new database recorded")
	}
	ownerDSN := w.ownerDSNFn
	if ownerDSN == nil {
		ownerDSN = w.standbyOwnerDSN
	}
	dsn, err := ownerDSN(ctx, row)
	if err != nil {
		return nil, err
	}
	copyFn := w.copyFn
	if copyFn == nil {
		copyFn = upgradecopy.Copy
	}
	res, err := copyFn(ctx, upgradecopy.Source{Pool: w.Pool}, upgradecopy.Target{OwnerDSN: dsn},
		upgradecopy.Options{ProjectID: row.projectID, DisplayName: row.projectName, Logger: logger})
	if errors.Is(err, upgradecopy.ErrAlreadyCopied) {
		// A previous attempt finished the copy (and its verify) but
		// crashed before recording it; the source has been frozen since.
		logger.Info("copy already finished on the new database")
		return nil, nil
	}
	return res, err
}

// waitForWriters waits until no other session holds a write lock on a
// relation of the tenant schema: a transaction that passed the
// maintenance / freeze checks before they were set and commits after the
// copy's snapshot would be lost. The freeze stops new ones.
func (w *UpgradeProjectWorker) waitForWriters(ctx context.Context, schema string) error {
	select {
	case <-time.After(upgradeMinDrain):
	case <-ctx.Done():
		return ctx.Err()
	}
	deadline := time.Now().Add(upgradeWriterWait)
	for {
		var writers int
		if err := w.Pool.QueryRow(ctx, `
			SELECT count(DISTINCT l.pid)
			  FROM pg_catalog.pg_locks l
			  JOIN pg_catalog.pg_class c ON c.oid = l.relation
			  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname = $1 AND l.granted AND l.pid <> pg_catalog.pg_backend_pid()
			   AND l.mode IN ('RowExclusiveLock', 'ShareUpdateExclusiveLock', 'ShareLock',
			                  'ShareRowExclusiveLock', 'ExclusiveLock', 'AccessExclusiveLock')`,
			schema).Scan(&writers); err != nil {
			return fmt.Errorf("check for writers: %w", err)
		}
		if writers == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d session(s) still writing to the project after %s", writers, upgradeWriterWait)
		}
		select {
		case <-time.After(upgradeWriterPoll):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (w *UpgradeProjectWorker) standbyOwnerDSN(ctx context.Context, row *upgradeRow) (string, error) {
	if w.Repo == nil || w.Cipher == nil {
		return "", errors.New("upgrade worker: Repo / Cipher not configured")
	}
	rec, err := w.Repo.Get(ctx, row.databaseID)
	if err != nil {
		return "", fmt.Errorf("read the new database: %w", err)
	}
	if rec.ProjectID != row.projectID || rec.State != dbprovider.StateStandby || rec.DeletedAt != nil || rec.Host == "" {
		return "", fmt.Errorf("the new database %s isn't this project's standby (state %s)", rec.ID, rec.State)
	}
	password, err := w.Cipher.Open(rec.PasswordCiphertext, rec.PasswordNonce, rec.PasswordKeyVersion)
	if err != nil {
		return "", fmt.Errorf("open the new database's credential: %w", err)
	}
	return dbprovider.BuildOwnerDSN(rec.Username, password, rec.Host, rec.Port, rec.DatabaseName), nil
}

// cutover moves the project onto its new database. Every step is
// idempotent, so a retry continues where an attempt stopped.
func (w *UpgradeProjectWorker) cutover(ctx context.Context, logger *slog.Logger, row *upgradeRow, upgradeID string) error {
	if row.databaseID == "" {
		return errors.New("the upgrade has no new database recorded")
	}
	// 1. Routing and plan, together, under the project's row lock (the
	//    lock checkout takes).
	err := w.inMigratorTx(ctx, func(tx pgx.Tx) error {
		var plan string
		if err := tx.QueryRow(ctx, `SELECT plan FROM public.projects WHERE id = $1 FOR UPDATE`, row.projectID).Scan(&plan); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}
		var state string
		if err := tx.QueryRow(ctx,
			`SELECT state FROM public.project_databases WHERE id = $1 AND project_id = $2 AND deleted_at IS NULL`,
			row.databaseID, row.projectID).Scan(&state); err != nil {
			return fmt.Errorf("read the new database: %w", err)
		}
		switch state {
		case string(dbprovider.StateStandby):
			if _, err := tx.Exec(ctx,
				`UPDATE public.project_databases SET state = 'active', updated_at = now() WHERE id = $1 AND state = 'standby'`,
				row.databaseID); err != nil {
				return fmt.Errorf("activate the new database: %w", err)
			}
		case string(dbprovider.StateActive):
			// An earlier attempt got here.
		default:
			return fmt.Errorf("the new database is %s", state)
		}
		switch plan {
		case "free", "pro":
			if _, err := tx.Exec(ctx, `UPDATE public.projects SET plan = $1 WHERE id = $2`, row.toPlan, row.projectID); err != nil {
				return fmt.Errorf("flip the plan: %w", err)
			}
		case row.toPlan:
		default:
			return fmt.Errorf("the project's plan changed to %q during the upgrade", plan)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 2. Close the shared copy: nothing may write to it any more, and it
	//    stays as it was at the freeze for the rollback window. NOLOGIN
	//    refuses new sessions; the routes that used them now resolve to
	//    the new database.
	if row.schema != "" {
		if err := w.closeSharedLogins(ctx, row.schema); err != nil {
			return err
		}
	}
	// 3. Lift the freeze and record the move.
	if err := w.setMaintenance(ctx, row.projectID, false); err != nil {
		return fmt.Errorf("clear maintenance: %w", err)
	}
	n, err := w.execAndCount(ctx,
		`UPDATE public.project_upgrades SET state = 'live', cutover_at = now() WHERE id = $1 AND state = 'cutting_over'`,
		upgradeID)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("state transition cutting_over → live affected %d rows", n)
	}
	return nil
}

// closeSharedLogins switches off the shared copy's per-project logins.
// The login keepers skip a project with an active database of its own.
func (w *UpgradeProjectWorker) closeSharedLogins(ctx context.Context, schema string) error {
	return w.inMigratorTx(ctx, func(tx pgx.Tx) error {
		for _, role := range []string{schema + "_func", schema + "_ddl"} {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				continue
			}
			if _, err := tx.Exec(ctx, "ALTER ROLE "+pgx.Identifier{role}.Sanitize()+" NOLOGIN"); err != nil {
				return fmt.Errorf("close %s: %w", role, err)
			}
		}
		return nil
	})
}

func (w *UpgradeProjectWorker) setMaintenance(ctx context.Context, projectID string, on bool) error {
	_, err := w.execAndCount(ctx, `UPDATE public.projects SET maintenance_mode = $1 WHERE id = $2`, on, projectID)
	return err
}

func (w *UpgradeProjectWorker) updateState(ctx context.Context, upgradeID, newState, expected string) error {
	n, err := w.execAndCount(ctx,
		`UPDATE public.project_upgrades SET state = $1 WHERE id = $2 AND state = $3`,
		newState, upgradeID, expected)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("state transition %q → %q affected %d rows (expected 1)", expected, newState, n)
	}
	return nil
}

func (w *UpgradeProjectWorker) markProvisioned(ctx context.Context, upgradeID, projectDatabaseID string) error {
	n, err := w.execAndCount(ctx,
		`UPDATE public.project_upgrades
		    SET state = 'copying', project_database_id = $1, provisioned_at = now()
		  WHERE id = $2 AND state = 'provisioning'`,
		projectDatabaseID, upgradeID)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("mark provisioned affected %d rows (expected 1)", n)
	}
	return nil
}

func (w *UpgradeProjectWorker) stampCopied(ctx context.Context, upgradeID string) error {
	_, err := w.execAndCount(ctx, `UPDATE public.project_upgrades SET copied_at = now() WHERE id = $1`, upgradeID)
	return err
}

// fail ends an upgrade that hasn't cut over: the upgrade is marked failed,
// the freeze lifted, the new database (still standby) marked deleted so
// the deprovision sweeper removes it, ops alerted. Never called once the
// routing may point at the new database.
func (w *UpgradeProjectWorker) fail(ctx context.Context, logger *slog.Logger, row *upgradeRow, upgradeID, step string, cause error) error {
	logger.Error("upgrade failed", "step", step, "error", cause)
	freshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	if _, err := w.execAndCount(freshCtx,
		`UPDATE public.project_upgrades
		    SET state = 'failed', failed_at = now(), error = $1
		  WHERE id = $2 AND state IN ('requested', 'provisioning', 'copying')`,
		fmt.Sprintf("%s: %v", step, cause), upgradeID); err != nil {
		logger.Error("mark failed failed", "error", err)
	}
	if err := w.setMaintenance(freshCtx, row.projectID, false); err != nil {
		logger.Error("clear maintenance failed — ops may need to clear it", "error", err)
	}
	// Every standby row of the project (a retried provisioning may have
	// left more than one for the same instance).
	if _, err := w.execAndCount(freshCtx,
		`UPDATE public.project_databases SET state = 'deleting', deleted_at = now(), updated_at = now()
		  WHERE project_id = $1 AND state = 'standby' AND deleted_at IS NULL`, row.projectID); err != nil {
		logger.Error("mark the new database deleted failed — it keeps running until removed by hand", "error", err)
	}
	w.audit(freshCtx, row, audit.ActionProjectUpgradeFailed, map[string]interface{}{"step": step, "error": cause.Error()})
	w.alert(row, "Upgrade failed",
		fmt.Sprintf("Project %s (%s → %s), upgrade %s, step %s: %v. The project stays on the shared database; any payment needs a refund.",
			row.projectSlug, row.fromPlan, row.toPlan, upgradeID, step, cause))
	return river.JobCancel(fmt.Errorf("%s: %w", step, cause))
}

func (w *UpgradeProjectWorker) audit(ctx context.Context, row *upgradeRow, action string, meta map[string]interface{}) {
	if w.Audit == nil {
		return
	}
	m := map[string]interface{}{"from_plan": row.fromPlan, "to_plan": row.toPlan}
	for k, v := range meta {
		m[k] = v
	}
	w.Audit.Log(ctx, row.projectID, "", "system", action,
		audit.WithTarget("project", row.projectID), audit.WithMetadata(m))
}

func (w *UpgradeProjectWorker) alert(row *upgradeRow, title, description string) {
	if w.Alert != nil {
		w.Alert(title, description)
	}
}

// Preflight checks that Pool can do what Work needs: read project_upgrades
// and assume eurobase_migrator. cmd/worker runs it at startup so wiring
// the wrong pool shows up in the first log lines, not at the first
// upgrade (#673). Nothing is written.
func (w *UpgradeProjectWorker) Preflight(ctx context.Context) error {
	if w.Pool == nil {
		return errors.New("upgrade_project worker: pool not configured")
	}
	tx, err := w.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("upgrade_project preflight: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM public.project_upgrades LIMIT 0`); err != nil {
		return fmt.Errorf("upgrade_project preflight: read project_upgrades: %w", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE eurobase_migrator`); err != nil {
		return fmt.Errorf("upgrade_project preflight: set migrator role: %w", err)
	}
	return nil
}

func (w *UpgradeProjectWorker) inMigratorTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := w.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE eurobase_migrator`); err != nil {
		return fmt.Errorf("set migrator role: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (w *UpgradeProjectWorker) execAndCount(ctx context.Context, sql string, args ...any) (int64, error) {
	var n int64
	err := w.inMigratorTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return err
		}
		n = tag.RowsAffected()
		return nil
	})
	return n, err
}
