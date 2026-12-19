package workers

// RestoreTeamDatabaseWorker executes the two-instance restore state
// machine for projects with a database of their own (Pro+, Team,
// Legal Team):
//
//   1. Load the pending restore_operations row and the OLD
//      project_databases row (restore.old_instance_id).
//   2. Create a NEW, empty instance shaped like the old one
//      (Provider.CreateRestoreTarget: node, volume, encryption at
//      rest) whose owner login has the old instance's password, so the
//      project's sealed owner credential stays valid.
//   3. Insert the NEW project_databases row (state='restoring') and
//      wait until the instance is ready and encrypted.
//   4. Create the old instance's logins on it (NOLOGIN): the snapshot's
//      GRANTs name them, and the provider's single-transaction restore
//      rolls back completely on a missing one. Then restore the snapshot
//      into it (Provider.RestoreSnapshot; the provider's restore always
//      goes into an existing instance) and wait until the snapshot is
//      no longer restoring.
//   5. Verify: log in as the owner and find the project's schema with
//      its tables.
//   6. Set the instance up for the platform like a new one
//      (bootstrapRuntime: runtime / read-only / function logins with
//      the new row's passwords, provider grants, read-only lockdown;
//      then the backup schedule).
//   7. Atomic swap: new row → state='active'; old row →
//      state='deleting', deleted_at=now(), superseded_by=new; restore
//      row → 'complete'.
//
// The deprovision sweeper picks the old instance up later
// (superseded_by marks it). On a failure at any step the new instance
// is deleted, its row marked deleted, and the restore row set to
// 'failed' with the error: the project stays on the OLD instance — no
// data loss, and a failed restore doesn't count against the quota.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

type RestoreTeamDatabaseWorker struct {
	river.WorkerDefaults[jobs.RestoreTeamDatabaseArgs]
	Pool     *pgxpool.Pool
	Registry *dbprovider.Registry
	Cipher   *dbprovider.Cipher
	Repo     *dbprovider.Repo
	// Setup sets the restored instance up like a newly provisioned one
	// (its bootstrapRuntime and applyBackupSchedule, with the secrets
	// and plan limits it was built with). Required: without it the
	// restored database would have no runtime login for the gateway.
	Setup *ProvisionTeamDatabaseWorker
	// MigratorPool runs the cutover as eurobase_migrator (SET LOCAL ROLE,
	// the developer pool in production): besides the live-row swap it
	// removes tenant-migration history the restored database doesn't
	// have, which only the table's owner may delete. Nil (development
	// without a developer login): the cutover runs on Pool and the
	// history is left as it is, with a warning.
	MigratorPool *pgxpool.Pool

	// PollInterval defaults to 10 s. PollTimeout (new instance ready)
	// defaults to 15 min; RestoreTimeout (the data restore) to
	// defaultRestoreDataTimeout.
	PollInterval   time.Duration
	PollTimeout    time.Duration
	RestoreTimeout time.Duration
}

const (
	defaultRestorePollInterval = 10 * time.Second
	defaultRestorePollTimeout  = 15 * time.Minute
	// restoreSlack covers everything around the three waits: creating
	// the target (with retries), the rows, preparing the logins,
	// verification, the platform setup and the cutover. Asserted by
	// TestRestoreTeamDatabaseWorker_Timeout.
	restoreSlack = 10 * time.Minute
	// restoreTargetAttempts: CreateRestoreTarget is retried with the
	// same idempotency key when the call fails in a way that may have
	// created the instance anyway (timeout, 5xx), so a lost answer
	// doesn't leave an instance nobody tracks.
	restoreTargetAttempts = 3
	// defaultRestoreDataTimeout bounds the wait for the provider's
	// restore of the snapshot into the new instance: minutes for a
	// small database, the provider says up to several hours for a large
	// one.
	defaultRestoreDataTimeout = 4 * time.Hour
)

// restoreStartGrace: how long after the request a "not restoring" read
// is ignored outright (the provider may not have started yet). After
// it, a restore never seen running counts as finished only once the
// project's data is on the instance; restoreNotStartedCap bounds that
// wait. Vars for tests.
var (
	restoreStartGrace    = 30 * time.Second
	restoreNotStartedCap = 20 * time.Minute
	restoreTargetBackoff = 15 * time.Second
)

// Timeout overrides River's 1-minute default: the restore waits for a
// new instance (defaultRestorePollTimeout), its encryption
// (defaultEncryptTimeout) and the data restore
// (defaultRestoreDataTimeout), plus restoreSlack for the rest.
//
// A worker shutdown (deploy) cancels a running restore: it is marked
// failed, the new instance deleted, and the project stays on the old
// one; the customer can start it again (a failed restore isn't
// counted).
//
// The total is longer than River's stuck-job rescue (1 h by default),
// so a long restore can be handed out a second time while the first
// run still works on it. The second run stops at once: it only acts
// on a restore row still in 'pending' (step 1), which the first run
// left at its first step. Keep that check first.
func (w *RestoreTeamDatabaseWorker) Timeout(*river.Job[jobs.RestoreTeamDatabaseArgs]) time.Duration {
	return defaultRestorePollTimeout + defaultEncryptTimeout + defaultRestoreDataTimeout + restoreSlack
}

func (w *RestoreTeamDatabaseWorker) Work(ctx context.Context, job *river.Job[jobs.RestoreTeamDatabaseArgs]) error {
	restoreID := job.Args.RestoreOperationID
	logger := slog.With("restore_operation_id", restoreID)
	logger.Info("restore worker starting")

	// 1. Load the restore-op row + the OLD instance record.
	var (
		projectID     string
		kind          string
		sourceRef     string
		targetTime    *time.Time
		state         string
		oldInstanceID string
	)
	err := w.Pool.QueryRow(ctx,
		`SELECT project_id::text, kind, source_ref, target_time, state, old_instance_id::text
		   FROM public.restore_operations
		  WHERE id = $1::uuid`,
		restoreID,
	).Scan(&projectID, &kind, &sourceRef, &targetTime, &state, &oldInstanceID)
	if err != nil {
		return river.JobCancel(fmt.Errorf("load restore_operations: %w", err))
	}
	if state != "pending" {
		// Already picked up by an earlier attempt (or manually reset).
		// Cancel — nothing to do.
		logger.Warn("restore already in progress or done", "state", state)
		return river.JobCancel(fmt.Errorf("restore state is %s, expected pending", state))
	}

	oldRec, err := w.Repo.Get(ctx, oldInstanceID)
	if err != nil {
		return w.fail(ctx, restoreID, fmt.Errorf("load old instance: %w", err))
	}
	provider, err := w.Registry.Get(oldRec.Provider)
	if err != nil {
		return w.fail(ctx, restoreID, fmt.Errorf("provider lookup: %w", err))
	}
	if w.Setup == nil {
		return w.fail(ctx, restoreID, errors.New("restore worker not configured (no setup worker)"))
	}

	// 2. Snapshot-only since the provider removed PITR (see
	// euroback#520). "pitr" rows may still exist from before — fail
	// cleanly rather than mis-restore.
	switch kind {
	case "snapshot":
	case "pitr":
		return w.fail(ctx, restoreID, errors.New("pitr restore path removed; source snapshot required"))
	default:
		return w.fail(ctx, restoreID, fmt.Errorf("unknown restore kind: %s", kind))
	}
	snapshotID := sourceRef

	ownerPassword, err := w.Cipher.Open(oldRec.PasswordCiphertext, oldRec.PasswordNonce, oldRec.PasswordKeyVersion)
	if err != nil {
		return w.fail(ctx, restoreID, fmt.Errorf("open owner password: %w", err))
	}

	// 3. Create the target instance.
	if err := w.setState(ctx, restoreID, "provisioning", ""); err != nil {
		return fmt.Errorf("mark provisioning: %w", err)
	}
	var schemaName string
	if err := w.Pool.QueryRow(ctx, `SELECT schema_name FROM public.projects WHERE id = $1::uuid`, projectID).Scan(&schemaName); err != nil {
		return w.fail(ctx, restoreID, fmt.Errorf("load project schema: %w", err))
	}
	var snapshotTaken *time.Time
	if err := w.Pool.QueryRow(ctx,
		`SELECT created_at FROM public.backup_snapshots WHERE project_id = $1::uuid AND provider_snapshot_id = $2`,
		projectID, snapshotID).Scan(&snapshotTaken); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return w.fail(ctx, restoreID, fmt.Errorf("load snapshot time: %w", err))
	}

	logger.Info("creating restore target instance", "source_instance", oldRec.ProviderInstanceID)
	newInst, err := createRestoreTarget(ctx, provider, oldRec.ProviderInstanceID, dbprovider.RestoreTargetOpts{
		ProjectID:      projectID,
		OwnerPassword:  ownerPassword,
		IdempotencyKey: "restore-" + restoreID,
	}, logger)
	if err != nil {
		return w.fail(ctx, restoreID, fmt.Errorf("create restore target: %w", err))
	}
	logger = logger.With("new_provider_instance_id", newInst.ProviderID)

	// Same owner login and password as the old instance: reuse its
	// sealed credential.
	newInst.Username = oldRec.Username
	newRec, err := w.Repo.InsertProvisioning(ctx, projectID, newInst, provider.Name(),
		oldRec.PasswordCiphertext, oldRec.PasswordNonce, oldRec.PasswordKeyVersion)
	if err != nil {
		bestEffortDelete(context.WithoutCancel(ctx), provider, newInst.ProviderID, logger, "insert new row failed")
		return w.fail(ctx, restoreID, fmt.Errorf("insert new project_databases: %w", err))
	}
	// From here on a failure deletes the new instance and its row.
	abort := func(err error) error {
		bestEffortDelete(context.WithoutCancel(ctx), provider, newInst.ProviderID, logger, "restore failed")
		if mErr := w.Repo.MarkDeleted(context.WithoutCancel(ctx), newRec.ID); mErr != nil {
			logger.Error("failed to mark the new row deleted", "error", mErr)
		}
		return w.fail(ctx, restoreID, err)
	}
	// InsertProvisioning wrote state='provisioning'; 'restoring' tells
	// the two lifecycle paths apart (and keeps it out of the live set).
	if err := w.Repo.UpdateState(ctx, newRec.ID, dbprovider.StateRestoring, "", 0); err != nil {
		return abort(fmt.Errorf("flip to restoring: %w", err))
	}
	if err := w.setNewInstanceID(ctx, restoreID, newRec.ID); err != nil {
		return abort(fmt.Errorf("set new_instance_id: %w", err))
	}

	pollInterval := w.PollInterval
	if pollInterval == 0 {
		pollInterval = defaultRestorePollInterval
	}
	timeout := w.PollTimeout
	if timeout == 0 {
		timeout = defaultRestorePollTimeout
	}
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	active, err := pollUntilActive(pollCtx, provider, newInst.ProviderID, pollInterval, logger)
	cancel()
	if err == nil {
		// Requested at create; switched on here if the provider didn't.
		active, err = ensureEncrypted(ctx, provider, active, pollInterval, logger)
	}
	if err != nil {
		return abort(fmt.Errorf("wait for the new instance: %w", err))
	}

	// 4. Restore the snapshot into it. The snapshot's GRANTs name the
	// old instance's logins (runtime, read-only, function, any the
	// customer made); the provider restores in one transaction, so a
	// login missing on the new instance rolls the whole restore back
	// (reported as done, nothing restored). Create them first, without
	// a login; the setup step below gives the platform's their new
	// passwords.
	oldOwnerDSN := dbprovider.BuildOwnerDSN(oldRec.Username, ownerPassword, oldRec.Host, oldRec.Port, oldRec.DatabaseName)
	newOwnerDSN := dbprovider.BuildOwnerDSN(oldRec.Username, ownerPassword, active.Host, active.Port, newRec.DatabaseName)
	created, err := copyRoles(ctx, oldOwnerDSN, newOwnerDSN, platformRoles(schemaName), logger)
	if err != nil {
		return abort(fmt.Errorf("prepare logins on the new instance: %w", err))
	}
	logger.Info("logins prepared on the new instance", "created", created)

	logger.Info("restoring snapshot into the new instance", "snapshot_id", snapshotID)
	if err := provider.RestoreSnapshot(ctx, snapshotID, newInst.ProviderID); err != nil {
		return abort(fmt.Errorf("provider restore: %w", err))
	}
	dataTimeout := w.RestoreTimeout
	if dataTimeout == 0 {
		dataTimeout = defaultRestoreDataTimeout
	}
	dataPresent := func(ctx context.Context, inst *dbprovider.Instance) (bool, error) {
		n, err := countSchemaTables(ctx, dbprovider.BuildOwnerDSN(oldRec.Username, ownerPassword, inst.Host, inst.Port, newRec.DatabaseName), schemaName)
		return n > 0, err
	}
	active, err = waitForRestore(ctx, provider, snapshotID, newInst.ProviderID, pollInterval, dataTimeout, dataPresent, logger)
	if err != nil {
		return abort(fmt.Errorf("wait for the restore: %w", err))
	}

	// 5. Verify the data is there, and read which tenant migrations the
	// restored database has (their markers).
	if err := w.setState(ctx, restoreID, "verifying", ""); err != nil {
		return abort(fmt.Errorf("mark verifying: %w", err))
	}
	newOwnerDSN = dbprovider.BuildOwnerDSN(oldRec.Username, ownerPassword, active.Host, active.Port, newRec.DatabaseName)
	tables, err := countSchemaTables(ctx, newOwnerDSN, schemaName)
	if err != nil {
		return abort(fmt.Errorf("verify restored database: %w", err))
	}
	if tables == 0 {
		return abort(fmt.Errorf("verify restored database: schema %s has no tables after the restore", schemaName))
	}
	markers, err := migrationMarkers(ctx, newOwnerDSN, schemaName)
	if err != nil {
		return abort(fmt.Errorf("read migration markers: %w", err))
	}
	logger.Info("restored database verified", "schema", schemaName, "tables", tables, "migration_markers", len(markers))

	// 6. Platform logins, grants and backup schedule, like a new
	// instance. newRec gets the host/port the bootstrap connects to.
	newRec.Host, newRec.Port = active.Host, active.Port
	if err := w.Setup.bootstrapRuntime(ctx, provider, newRec, active, logger); err != nil {
		return abort(fmt.Errorf("set up the restored instance: %w", err))
	}
	w.Setup.applyBackupSchedule(ctx, provider, newRec, "", logger)

	// 7. Atomic swap in a single tx: the OLD row exits the live set
	//    (state='deleting', deleted_at=now(), superseded_by=new) and
	//    the NEW row enters it (state='active' with the polled host
	//    /port). Migration 000092 drops 'restoring' from the live-
	//    instance unique-index predicate so co-existence is legal up
	//    to this moment; the tx flips both, so at no time do two rows
	//    satisfy the "live" predicate. restore_operations goes to
	//    'complete' in the same tx.
	if err := w.setState(ctx, restoreID, "cutover", ""); err != nil {
		return abort(fmt.Errorf("mark cutover: %w", err))
	}
	dropped, err := w.cutover(ctx, cutoverArgs{
		restoreID: restoreID, projectID: projectID, oldID: oldRec.ID, newID: newRec.ID,
		active: active, markers: markers, snapshotTaken: snapshotTaken,
	}, logger)
	if err != nil {
		return abort(err)
	}
	if len(dropped) > 0 {
		logger.Info("tenant migrations not in the snapshot removed from the history; they run again on the next migrations up", "versions", dropped)
	}

	logger.Info("restore complete",
		"new_instance_id", newRec.ID,
		"new_host", active.Host,
		"old_instance_id", oldRec.ID)
	return nil
}

type cutoverArgs struct {
	restoreID, projectID, oldID, newID string
	active                             *dbprovider.Instance
	// markers: the tenant-migration versions the restored database has.
	markers []int64
	// snapshotTaken: when the snapshot was taken (nil if unknown).
	snapshotTaken *time.Time
}

// errCutoverState: a row the cutover changes isn't in the state the
// restore left it in (the project was deleted, the old database
// replaced, the restore row changed by someone else). Nothing changes.
var errCutoverState = errors.New("cutover refused")

// cutover swaps the live row in one transaction (see step 7), only if
// the project and both rows are still as the restore expects, and
// removes the shared tenant-migration history the restored database
// doesn't have (versions without a marker there, applied after the
// snapshot was taken), so the next "migrations up" runs them again
// instead of skipping them. Returns the versions removed.
func (w *RestoreTeamDatabaseWorker) cutover(ctx context.Context, a cutoverArgs, logger *slog.Logger) ([]int64, error) {
	pool := w.MigratorPool
	if pool == nil {
		pool = w.Pool
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin cutover tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed path returns before defer
	if w.MigratorPool != nil {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE eurobase_migrator"); err != nil {
			return nil, fmt.Errorf("cutover: assume migrator: %w", err)
		}
	}

	var status string
	if err := tx.QueryRow(ctx,
		`SELECT status FROM public.projects WHERE id = $1::uuid FOR SHARE`, a.projectID,
	).Scan(&status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: the project no longer exists", errCutoverState)
		}
		return nil, fmt.Errorf("cutover: load project: %w", err)
	}
	if status != "active" && status != "suspended" {
		return nil, fmt.Errorf("%w: project status is %s", errCutoverState, status)
	}

	exec1 := func(what, sql string, args ...any) error {
		tag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("%w: %s changed %d rows, want 1", errCutoverState, what, tag.RowsAffected())
		}
		return nil
	}
	if err := exec1("mark old instance superseded",
		`UPDATE public.project_databases
		    SET state = 'deleting',
		        deleted_at = now(),
		        superseded_by = $2::uuid
		  WHERE id = $1::uuid AND project_id = $3::uuid
		    AND state = 'active' AND deleted_at IS NULL`,
		a.oldID, a.newID, a.projectID); err != nil {
		return nil, err
	}
	if err := exec1("promote new instance to active",
		`UPDATE public.project_databases
		    SET state = 'active',
		        host  = $2,
		        port  = $3
		  WHERE id = $1::uuid AND project_id = $4::uuid
		    AND state = 'restoring' AND deleted_at IS NULL`,
		a.newID, a.active.Host, a.active.Port, a.projectID); err != nil {
		return nil, err
	}
	if err := exec1("mark restore complete",
		`UPDATE public.restore_operations
		    SET state = 'complete',
		        completed_at = now()
		  WHERE id = $1::uuid AND state = 'cutover'`,
		a.restoreID); err != nil {
		return nil, err
	}

	var dropped []int64
	if w.MigratorPool == nil {
		logger.Warn("restore cutover without a migrator pool: tenant migration history left as it is")
	} else {
		markers := a.markers
		if markers == nil {
			markers = []int64{}
		}
		// Unmarked history from before the snapshot isn't this
		// database's either (no marker = the body never ran here), but
		// it predates the snapshot: report it, don't touch it.
		var older []int64
		rows, err := tx.Query(ctx,
			`SELECT version FROM public.tenant_migrations
			  WHERE project_id = $1::uuid AND version <> ALL($2::bigint[])
			    AND $3::timestamptz IS NOT NULL AND applied_at < $3::timestamptz
			  ORDER BY version`,
			a.projectID, markers, a.snapshotTaken)
		if err != nil {
			return nil, fmt.Errorf("cutover: read migration history: %w", err)
		}
		if older, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			return nil, fmt.Errorf("cutover: read migration history: %w", err)
		}
		if len(older) > 0 {
			logger.Warn("tenant migration history from before the snapshot has no marker on the restored database; left as it is", "versions", older)
		}
		rows, err = tx.Query(ctx,
			`DELETE FROM public.tenant_migrations
			  WHERE project_id = $1::uuid AND version <> ALL($2::bigint[])
			    AND ($3::timestamptz IS NULL OR applied_at >= $3::timestamptz)
			  RETURNING version`,
			a.projectID, markers, a.snapshotTaken)
		if err != nil {
			return nil, fmt.Errorf("cutover: roll back migration history: %w", err)
		}
		if dropped, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			return nil, fmt.Errorf("cutover: roll back migration history: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit cutover: %w", err)
	}
	return dropped, nil
}

// createRestoreTarget calls Provider.CreateRestoreTarget, retrying a
// failure that may have created the instance anyway with the same
// idempotency key (the provider then answers with that instance).
func createRestoreTarget(ctx context.Context, provider dbprovider.Provider, sourceID string, opts dbprovider.RestoreTargetOpts, logger *slog.Logger) (*dbprovider.Instance, error) {
	var lastErr error
	for attempt := 1; attempt <= restoreTargetAttempts; attempt++ {
		inst, err := provider.CreateRestoreTarget(ctx, sourceID, opts)
		if err == nil {
			return inst, nil
		}
		lastErr = err
		if isNonRetryable(err) || ctx.Err() != nil {
			break
		}
		logger.Warn("create restore target failed; retrying with the same key", "attempt", attempt, "error", err)
		if attempt < restoreTargetAttempts {
			select {
			case <-ctx.Done():
				return nil, lastErr
			case <-time.After(restoreTargetBackoff):
			}
		}
	}
	// The provider may still have created it: say what to look for.
	logger.Error("create restore target failed; check the provider for an instance tagged with this restore and delete it",
		"idempotency_key", opts.IdempotencyKey, "error", lastErr)
	return nil, lastErr
}

// waitForRestore polls until the snapshot is no longer restoring and the
// target instance is ready again with an endpoint. A restore that was
// seen running is done when both hold. One never seen running (the
// provider may report it only briefly, or not yet) is done only once
// dataPresent finds the project's data on the instance, checked after
// restoreStartGrace; without data by restoreNotStartedCap the wait
// fails.
func waitForRestore(
	ctx context.Context,
	provider dbprovider.Provider,
	snapshotID, instanceID string,
	interval, timeout time.Duration,
	dataPresent func(context.Context, *dbprovider.Instance) (bool, error),
	logger *slog.Logger,
) (*dbprovider.Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := time.Now()
	seenRestoring := false
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("restore not finished after %s: %w", timeout, ctx.Err())
		case <-time.After(interval):
		}
		restoring, err := provider.SnapshotRestoring(ctx, snapshotID)
		if err != nil {
			if isNonRetryable(err) || errors.Is(err, dbprovider.ErrRestoreFailed) {
				return nil, err
			}
			logger.Warn("snapshot state read failed during restore", "error", err)
			continue
		}
		if restoring {
			seenRestoring = true
			continue
		}
		if !seenRestoring && time.Since(started) < restoreStartGrace {
			continue
		}
		inst, err := provider.Describe(ctx, instanceID)
		if err != nil {
			if isNonRetryable(err) {
				return nil, err
			}
			logger.Warn("describe failed during restore", "error", err)
			continue
		}
		if inst.State == dbprovider.StateFailed {
			return nil, errors.New("provider reports failed state during the restore")
		}
		if !inst.Settled || inst.State != dbprovider.StateActive || inst.Host == "" || inst.Port == 0 {
			continue
		}
		if seenRestoring {
			return inst, nil
		}
		ok, err := dataPresent(ctx, inst)
		if err != nil {
			logger.Warn("data check failed during restore", "error", err)
		}
		if ok {
			return inst, nil
		}
		if time.Since(started) > restoreNotStartedCap {
			return nil, fmt.Errorf("the provider didn't restore the snapshot within %s (never seen restoring, no data)", restoreNotStartedCap)
		}
	}
}

// platformRoles: the roles the platform itself creates on a dedicated
// instance, which every snapshot's GRANTs name.
func platformRoles(schemaName string) []string {
	return []string{"eurobase_gateway", "eurobase_readonly", schemaName + "_func"}
}

// copyRoles creates, on the new instance, every role the old one has
// apart from the provider's own (pg_*, _rdb*) and the owner: NOLOGIN,
// no password, no other attributes. When the old instance can't be
// reached it falls back to the platform's roles (fallback), so a
// restore of a project whose database is down still works unless the
// customer made roles of their own (then the restore restores nothing
// and the verification fails). Returns the names it created; roles that
// already exist are left alone.
func copyRoles(ctx context.Context, oldOwnerDSN, newOwnerDSN string, fallback []string, logger *slog.Logger) ([]string, error) {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	names, err := listRoles(cctx, oldOwnerDSN)
	if err != nil {
		logger.Warn("old instance unreachable; creating the platform's roles only", "error", err)
		names = fallback
	}

	dst, err := pgx.Connect(cctx, newOwnerDSN)
	if err != nil {
		return nil, fmt.Errorf("connect to the new instance: %w", err)
	}
	defer dst.Close(context.WithoutCancel(ctx))
	var created []string
	for _, name := range names {
		var exists bool
		if err := dst.QueryRow(cctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1)`, name).Scan(&exists); err != nil {
			return created, fmt.Errorf("check role %s: %w", name, err)
		}
		if exists {
			continue
		}
		if _, err := dst.Exec(cctx, "CREATE ROLE "+pgx.Identifier{name}.Sanitize()+" NOLOGIN"); err != nil {
			return created, fmt.Errorf("create role %s: %w", name, err)
		}
		created = append(created, name)
	}
	return created, nil
}

func listRoles(ctx context.Context, dsn string) ([]string, error) {
	src, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect to the old instance: %w", err)
	}
	defer src.Close(context.WithoutCancel(ctx))
	rows, err := src.Query(ctx,
		`SELECT rolname FROM pg_catalog.pg_roles
		  WHERE rolname !~ '^(pg_|_rdb)' AND rolname <> current_user
		  ORDER BY rolname`)
	if err != nil {
		return nil, fmt.Errorf("list roles: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// migrationMarkers reads the tenant-migration versions recorded on the
// restored database (public.tenant_migration_markers, written in the
// same transaction as each body). No table = none.
func migrationMarkers(ctx context.Context, ownerDSN, schemaName string) ([]int64, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(cctx, ownerDSN)
	if err != nil {
		return nil, fmt.Errorf("connect as owner: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var exists bool
	if err := conn.QueryRow(cctx, `SELECT to_regclass('public.tenant_migration_markers') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return []int64{}, nil
	}
	rows, err := conn.Query(cctx, `SELECT version FROM public.tenant_migration_markers WHERE schema_name = $1`, schemaName)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// countSchemaTables logs in as the owner on the restored instance and
// counts the tables in the project's schema.
func countSchemaTables(ctx context.Context, ownerDSN, schemaName string) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(cctx, ownerDSN)
	if err != nil {
		return 0, fmt.Errorf("connect as owner: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var n int
	err = conn.QueryRow(cctx,
		`SELECT count(*) FROM pg_catalog.pg_tables WHERE schemaname = $1`, schemaName).Scan(&n)
	return n, err
}

// ── helpers ──────────────────────────────────────────────────────

func (w *RestoreTeamDatabaseWorker) setState(ctx context.Context, restoreID, state, errMsg string) error {
	if _, err := w.Pool.Exec(ctx,
		`UPDATE public.restore_operations
		    SET state = $2, error = NULLIF($3, '')
		  WHERE id = $1::uuid`,
		restoreID, state, errMsg,
	); err != nil {
		return fmt.Errorf("update state=%s: %w", state, err)
	}
	return nil
}

func (w *RestoreTeamDatabaseWorker) setNewInstanceID(ctx context.Context, restoreID, newInstanceID string) error {
	if _, err := w.Pool.Exec(ctx,
		`UPDATE public.restore_operations
		    SET new_instance_id = $2::uuid
		  WHERE id = $1::uuid`,
		restoreID, newInstanceID,
	); err != nil {
		return err
	}
	return nil
}

// fail marks the row failed with an error message and cancels the
// job so River doesn't retry a state we can't recover from.
func (w *RestoreTeamDatabaseWorker) fail(ctx context.Context, restoreID string, err error) error {
	if setErr := w.setState(context.WithoutCancel(ctx), restoreID, "failed", err.Error()); setErr != nil {
		slog.Error("also failed to mark restore_operations failed",
			"restore_id", restoreID, "set_error", setErr, "original_error", err)
	}
	if _, cErr := w.Pool.Exec(context.WithoutCancel(ctx),
		`UPDATE public.restore_operations SET completed_at = now() WHERE id = $1::uuid`,
		restoreID,
	); cErr != nil {
		slog.Error("failed to set restore completed_at", "restore_id", restoreID, "error", cErr)
	}
	return river.JobCancel(err)
}
