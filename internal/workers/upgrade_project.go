package workers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/billing"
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
//	    the standby row to active and the plan (and, for an upgrade the
//	    owner paid for, closes the Pro subscription and opens the Pro+
//	    one); then the shared copy's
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
	// EncryptBucket switches on server-side encryption for the project's
	// bucket (S3Client.EnableDefaultEncryption), as every new project
	// gets at creation (buckets created before that may not have it).
	// nil: skipped (dev).
	EncryptBucket func(ctx context.Context, bucket string) error
	// EncryptObjects rewrites the bucket's objects that were stored
	// before EncryptBucket, so every file is encrypted at rest
	// (S3Client.EncryptExistingObjects). nil: skipped (dev).
	EncryptObjects func(ctx context.Context, bucket string) error

	// Test seams; nil uses the real thing.
	provision  func(ctx context.Context, args jobs.ProvisionTeamDatabaseArgs, attempt int, key string) (*dbprovider.Record, error)
	copyFn     func(ctx context.Context, src upgradecopy.Source, dst upgradecopy.Target, opts upgradecopy.Options) (*upgradecopy.Result, error)
	inspectFn  func(ctx context.Context, pool *pgxpool.Pool, schema string, opts upgradecopy.InspectOptions) (*upgradecopy.Report, error)
	checkFn    func(ctx context.Context, pool *pgxpool.Pool, projectID, upgradeID string) ([]upgradecopy.Finding, error)
	ownerDSNFn func(ctx context.Context, row *upgradeRow) (string, error)
	recheckFn  func(ctx context.Context, src upgradecopy.Source, projectID string, res *upgradecopy.Result) error
}

// upgradePreCutoverAttempts: from this attempt on, a failure before cutover
// fails the upgrade (the project is untouched then). Cutover retries up to
// the job's MaxAttempts.
const upgradePreCutoverAttempts = 3

// upgradeJobTimeout bounds one attempt: creating an instance takes 5–10
// minutes, the copy of the largest shared project a few more.
const upgradeJobTimeout = 60 * time.Minute

// Timeout overrides River's one-minute default.
func (w *UpgradeProjectWorker) Timeout(*river.Job[jobs.UpgradeProjectArgs]) time.Duration {
	return upgradeJobTimeout
}

// Freeze timings. upgradeMinDrain lets requests that passed the
// maintenance check before it was set finish (and outlasts the functions
// runner's 5 s route cache); upgradeWriterWait bounds the
// wait for transactions still writing to the tenant schema (longer than
// the longest statement timeout of a plan on the shared cluster).
var (
	upgradeMinDrain   = 10 * time.Second
	upgradeWriterWait = 75 * time.Second
	upgradeWriterPoll = time.Second
)

// errBlocked marks a failure that retrying won't fix.
var errBlocked = errors.New("the project can't move now")

// errBeforeRouting marks a cutover failure found before the routing
// flipped: the upgrade can still be failed cleanly.
var errBeforeRouting = errors.New("before the routing flipped")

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
	// Per phase: before cutover the project is untouched, so give up
	// early; cutover keeps retrying.
	preFinal := job.Attempt >= upgradePreCutoverAttempts || (job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts)
	final := job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts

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
			if preFinal || isCancel(err) {
				return w.fail(ctx, logger, row, upgradeID, "provision the new database", err)
			}
			return fmt.Errorf("provision the new database: %w", err)
		}
		// The project's files get encryption at rest like a new project
		// with a database of its own: the bucket default first (new
		// objects), then every object stored before is rewritten. Both
		// run before the freeze (no downtime) and are idempotent, so a
		// retry finishes them; a file left unencrypted fails the upgrade
		// before anything changes for the project.
		if w.EncryptBucket != nil && row.bucket != "" {
			if err := w.EncryptBucket(ctx, row.bucket); err != nil {
				if preFinal {
					return w.fail(ctx, logger, row, upgradeID, "encrypt the bucket", err)
				}
				return fmt.Errorf("encrypt the bucket: %w", err)
			}
			if w.EncryptObjects != nil {
				if err := w.EncryptObjects(ctx, row.bucket); err != nil {
					if preFinal {
						return w.fail(ctx, logger, row, upgradeID, "encrypt the files", err)
					}
					return fmt.Errorf("encrypt the files: %w", err)
				}
			}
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
			if errors.Is(err, errBlocked) || errors.Is(err, upgradecopy.ErrVerify) || preFinal {
				return w.fail(ctx, logger, row, upgradeID, "copy", err)
			}
			// Retry with the freeze kept (Copy starts an unfinished copy
			// over on the same target).
			return fmt.Errorf("copy: %w", err)
		}
		if res != nil {
			if err := w.storeCopyResult(ctx, upgradeID, res); err != nil {
				return fmt.Errorf("record the copy: %w", err)
			}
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
			if errors.Is(err, errBeforeRouting) {
				// Found before the routing flipped (the shared copy
				// changed after the copy): the project is still on the
				// shared cluster, so end the upgrade cleanly.
				return w.fail(ctx, logger, row, upgradeID, "check before cutover", err)
			}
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
	bucket      string
	// checkoutID: the upgrade_checkouts row the owner paid through (#685
	// step 4); "" for an admin-triggered upgrade.
	checkoutID string
}

func (w *UpgradeProjectWorker) loadUpgrade(ctx context.Context, upgradeID string) (*upgradeRow, error) {
	var r upgradeRow
	var schema, dbID, bucket, checkoutID *string
	err := w.Pool.QueryRow(ctx,
		`SELECT u.project_id, p.slug, p.name, p.schema_name, u.state, u.from_plan, u.to_plan,
		        u.project_database_id::text, p.s3_bucket, u.checkout_id::text
		   FROM public.project_upgrades u
		   JOIN public.projects p ON p.id = u.project_id
		  WHERE u.id = $1`,
		upgradeID,
	).Scan(&r.projectID, &r.projectSlug, &r.projectName, &schema, &r.state, &r.fromPlan, &r.toPlan, &dbID, &bucket, &checkoutID)
	if err != nil {
		return nil, fmt.Errorf("load upgrade row: %w", err)
	}
	if schema != nil {
		r.schema = *schema
	}
	if dbID != nil {
		r.databaseID = *dbID
	}
	if bucket != nil {
		r.bucket = *bucket
	}
	if checkoutID != nil {
		r.checkoutID = *checkoutID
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
	// A project with a running subscription moves only through the upgrade
	// checkout, and then only with the Pro subscription the checkout
	// credited (cutover replaces it with the Pro+ one). Otherwise billing
	// would keep charging Pro and then end the project as a dedicated plan
	// whose subscription ended.
	var paying bool
	if err := w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.subscriptions s
		 WHERE s.project_id = $1 AND s.status IN ('incomplete', 'scheduled', 'active', 'past_due')
		   AND s.id IS DISTINCT FROM (SELECT c.pro_subscription_id FROM public.upgrade_checkouts c
		                               WHERE c.id = $2::uuid AND c.state IN ('paid', 'upgrading')))`,
		row.projectID, nullIfEmpty(row.checkoutID)).Scan(&paying); err != nil {
		return fmt.Errorf("read subscriptions: %w", err)
	}
	if paying {
		findings = append(findings, upgradecopy.Finding{Code: "subscription", Blocking: true,
			Detail: "the project has a running subscription; upgrades of paying projects come with the upgrade checkout"})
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
		Plan:      row.toPlan,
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
		// A previous attempt finished the copy (and its verify). Its
		// result must have been recorded: cutover checks the source
		// against it. Without one it can't be checked, so give up.
		stored, lerr := w.loadCopyResult(ctx, upgradeID)
		if lerr != nil {
			return nil, lerr
		}
		if stored == nil {
			return nil, fmt.Errorf("%w: the copy finished in an attempt that didn't record it", errBlocked)
		}
		logger.Info("copy already finished on the new database")
		return stored, nil
	}
	return res, err
}

// waitForWriters waits until no other session holds or waits for a write
// lock on a relation of the tenant schema: a transaction that passed the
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
			 WHERE n.nspname = $1 AND l.pid <> pg_catalog.pg_backend_pid()
			   AND l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database())
			   -- Held or waited for (a blocked writer gets its lock later).
			   -- ShareUpdateExclusiveLock is left out: autovacuum / ANALYZE
			   -- hold it and change no row a snapshot sees.
			   AND l.mode IN ('RowExclusiveLock', 'ShareLock',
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
	// 0. While the routing hasn't flipped: nothing may have written to the
	//    shared copy since the copy's snapshot (a request that passed the
	//    freeze checks before they were set and finished late, e.g. a long
	//    upload). Every table's rows and checksum are compared with what
	//    was copied.
	var dbStateNow string
	if err := w.Pool.QueryRow(ctx, `SELECT state FROM public.project_databases WHERE id = $1`, row.databaseID).Scan(&dbStateNow); err != nil {
		return fmt.Errorf("read the new database: %w", err)
	}
	if dbStateNow == string(dbprovider.StateStandby) {
		res, err := w.loadCopyResult(ctx, upgradeID)
		if err != nil {
			return err
		}
		if res == nil {
			return fmt.Errorf("%w: no copy result recorded", errBeforeRouting)
		}
		recheck := w.recheckFn
		if recheck == nil {
			recheck = upgradecopy.SourceUnchanged
		}
		if err := recheck(ctx, upgradecopy.Source{Pool: w.Pool}, row.projectID, res); err != nil {
			if errors.Is(err, upgradecopy.ErrSourceChanged) {
				return fmt.Errorf("%w: %v", errBeforeRouting, err)
			}
			return err
		}
	}
	// 1. Routing, plan and (for a paid upgrade) billing, together, under
	//    the project's row lock (the lock checkout takes). A paid upgrade's
	//    checkout is locked first, as the billing webhook and the cancel
	//    lock it: the credited Pro subscription is closed and the Pro+ one
	//    opened in this transaction (billing.SwapSubscriptionsAtCutover);
	//    the billing sweep then does the Mollie half.
	swapErr := func(err error) error {
		if errors.Is(err, billing.ErrSwapRefused) && dbStateNow == string(dbprovider.StateStandby) {
			// Nothing in this transaction happened: the project is still
			// on the shared cluster, so the upgrade can end cleanly (the
			// billing sweep refunds or has already handled the payment).
			return fmt.Errorf("%w: swap the subscriptions: %v", errBeforeRouting, err)
		}
		return fmt.Errorf("swap the subscriptions: %w", err)
	}
	err := w.inMigratorTx(ctx, func(tx pgx.Tx) error {
		if row.checkoutID != "" {
			if err := billing.LockUpgradeCheckout(ctx, tx, row.checkoutID); err != nil {
				return swapErr(err)
			}
		}
		var plan string
		if err := tx.QueryRow(ctx, `SELECT plan FROM public.projects WHERE id = $1 FOR UPDATE`, row.projectID).Scan(&plan); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}
		if row.checkoutID != "" {
			if err := billing.SwapSubscriptionsAtCutover(ctx, tx, row.checkoutID, row.projectID); err != nil {
				return swapErr(err)
			}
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

func (w *UpgradeProjectWorker) storeCopyResult(ctx context.Context, upgradeID string, res *upgradecopy.Result) error {
	_, err := w.execAndCount(ctx, `UPDATE public.project_upgrades SET copy_result = $1 WHERE id = $2`, res, upgradeID)
	return err
}

func (w *UpgradeProjectWorker) loadCopyResult(ctx context.Context, upgradeID string) (*upgradecopy.Result, error) {
	var res *upgradecopy.Result
	if err := w.Pool.QueryRow(ctx, `SELECT copy_result FROM public.project_upgrades WHERE id = $1`, upgradeID).Scan(&res); err != nil {
		return nil, fmt.Errorf("read the copy result: %w", err)
	}
	return res, nil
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

	// Only while the routing hasn't flipped to the new database: then the
	// project is still on the shared cluster and can be put back.
	n, err := w.execAndCount(freshCtx,
		`UPDATE public.project_upgrades u
		    SET state = 'failed', failed_at = now(), error = $1
		  WHERE u.id = $2 AND u.state IN ('requested', 'provisioning', 'copying', 'cutting_over')
		    AND NOT EXISTS (SELECT 1 FROM public.project_databases pd
		                     WHERE pd.id = u.project_database_id AND pd.state = 'active')`,
		fmt.Sprintf("%s: %v", step, cause), upgradeID)
	if err != nil {
		logger.Error("mark failed failed — the freeze stays on; retrying", "error", err)
		return fmt.Errorf("%s: %w", step, cause)
	}
	if n != 1 {
		// Already failed, or the routing flipped meanwhile: leave the
		// project alone.
		logger.Error("upgrade not failed: its state changed or the project already runs on the new database", "step", step)
		w.alert(row, "Upgrade needs a look",
			fmt.Sprintf("Project %s, upgrade %s, step %s failed (%v) but the upgrade could not be marked failed (state changed or routing already flipped).",
				row.projectSlug, upgradeID, step, cause))
		return river.JobCancel(fmt.Errorf("%s: %w", step, cause))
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

// nullIfEmpty passes "" to SQL as NULL.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
