package workers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/billing"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// RollbackUpgradeWorker moves a live upgrade's project back to the shared
// copy kept from the freeze (#685). An admin starts it with the owner's
// consent (upgrade.Service.RollbackUpgrade puts the row in 'rolling_back'):
// writes made on the project's own database since the move are lost.
//
//  1. Freeze: maintenance on. 'rolling_back' also refuses platform writes
//     (gateway upgrade freeze) and pauses functions and cron
//     (runner_get_tenant_db answers 'upgrading').
//  2. One transaction under the project's row lock: the dedicated row is
//     marked deleted (state 'deleting', deleted_at), the plan goes back
//     to from_plan, and tenant migrations applied since the move leave the
//     history (they never ran on the shared copy). Refused while a restore
//     of the project's database runs. Every route resolves to the shared cluster from here.
//     The deprovision sweeper deletes the instance 7 days later, so its
//     data stays reachable for ops meanwhile.
//  3. The shared copy's logins (closed at cutover) are opened again at
//     once, not at the keepers' next full pass.
//  4. Wait out the route caches (gateway pool cache, runner route cache),
//     lift the freeze, state 'rolled_back'.
//
// Every step is idempotent; a retry picks up where the last attempt
// stopped. Billing: an upgrade the owner paid for gets its billing undone
// in step 2's transaction (billing.SwapBackAtRollback: Pro+ closed, Pro
// restored); the billing sweep then cancels Pro+ at Mollie, restarts Pro
// and refunds the payment in full. An admin-triggered upgrade has no
// billing (RollbackUpgrade refuses a project with another running
// subscription).
// Storage: files stay in the bucket, but storage_objects is the shared
// copy's: files uploaded since the move are untracked there (their keys
// are refused for new uploads until removed), files deleted since leave
// rows without an object.
type RollbackUpgradeWorker struct {
	river.WorkerDefaults[jobs.RollbackUpgradeArgs]

	// Up supplies the pool (developer, as migrator), audit and alerts.
	Up *UpgradeProjectWorker
	// ReopenShared applies the shared-cluster logins of schema again
	// (tenantlogin.Ensurer.EnsureOne and the DDL keeper's). Required.
	ReopenShared func(ctx context.Context, schema string) error
	// RouteWait: how long cached routes to the dedicated database can
	// live after the switch. Default rollbackRouteWait.
	RouteWait time.Duration
}

// rollbackRouteWait covers the gateway's PoolCache live check (10 s) and
// the functions runner's route cache (5 s).
const rollbackRouteWait = 15 * time.Second

func (w *RollbackUpgradeWorker) Timeout(*river.Job[jobs.RollbackUpgradeArgs]) time.Duration {
	return 5 * time.Minute
}

func (w *RollbackUpgradeWorker) Work(ctx context.Context, job *river.Job[jobs.RollbackUpgradeArgs]) error {
	upgradeID := job.Args.UpgradeID
	row, err := w.Up.loadUpgrade(ctx, upgradeID)
	if err != nil {
		return err
	}
	logger := slog.With("upgrade_id", upgradeID, "project_id", row.projectID)
	switch row.state {
	case "rolled_back":
		return nil
	case "rolling_back":
	default:
		return river.JobCancel(fmt.Errorf("upgrade is %s, not rolling_back", row.state))
	}
	final := job.Attempt >= job.MaxAttempts

	if err := w.rollback(ctx, logger, row, upgradeID); err != nil {
		if errors.Is(err, errRollbackRefused) {
			// Nothing changed yet: the upgrade stays live on its own database.
			if _, uerr := w.Up.execAndCount(context.WithoutCancel(ctx),
				`UPDATE public.project_upgrades SET state = 'live', error = $2 WHERE id = $1 AND state = 'rolling_back'`,
				upgradeID, "rollback refused: "+err.Error()); uerr != nil {
				logger.Error("upgrade rollback: could not put the upgrade back to live", "error", uerr)
			}
			if merr := w.Up.setMaintenance(context.WithoutCancel(ctx), row.projectID, false); merr != nil {
				logger.Error("upgrade rollback: could not clear maintenance", "error", merr)
			}
			w.Up.alert(row, "Upgrade rollback refused",
				fmt.Sprintf("Project %s stays on its own database: %v", row.projectSlug, err))
			return river.JobCancel(err)
		}
		logger.Error("upgrade rollback attempt failed", "attempt", job.Attempt, "error", err)
		if final {
			w.Up.alert(row, "Upgrade rollback stuck",
				fmt.Sprintf("Project %s: the rollback of upgrade %s failed for good (%v). The project may still be frozen (maintenance mode); finish by hand.", row.projectSlug, upgradeID, err))
		}
		return err
	}
	w.Up.audit(ctx, row, "project.upgrade.rolled_back", map[string]interface{}{"upgrade_id": upgradeID})
	w.Up.alert(row, "Upgrade rolled back",
		fmt.Sprintf("Project %s is back on the shared cluster (plan %s). Its own database is kept 7 days, then deleted.", row.projectSlug, row.fromPlan))
	logger.Info("upgrade rolled back: project back on the shared cluster")
	return nil
}

// errRollbackRefused: a check before anything changed failed.
var errRollbackRefused = errors.New("rollback refused")

func (w *RollbackUpgradeWorker) rollback(ctx context.Context, logger *slog.Logger, row *upgradeRow, upgradeID string) error {
	if w.ReopenShared == nil {
		return fmt.Errorf("%w: the worker can't reopen the shared logins (not configured)", errRollbackRefused)
	}
	if row.schema == "" || row.databaseID == "" {
		return fmt.Errorf("%w: the upgrade has no schema or database recorded", errRollbackRefused)
	}
	// The shared copy must still be there (a confirmed upgrade's is
	// purged; RollbackUpgrade only starts from live, so this is a guard).
	var hasSchema bool
	if err := w.Up.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`, row.schema).Scan(&hasSchema); err != nil {
		return err
	}
	if !hasSchema {
		return fmt.Errorf("%w: the shared copy %s no longer exists", errRollbackRefused, row.schema)
	}

	// 1. Freeze.
	if err := w.Up.setMaintenance(ctx, row.projectID, true); err != nil {
		return fmt.Errorf("set maintenance: %w", err)
	}
	// 2. Routing, plan and migration history, together, under the
	//    project's row lock.
	refusedBilling := func(err error) error {
		if errors.Is(err, billing.ErrSwapRefused) {
			return fmt.Errorf("%w: %v", errRollbackRefused, err)
		}
		return fmt.Errorf("swap the subscriptions back: %w", err)
	}
	err := w.Up.inMigratorTx(ctx, func(tx pgx.Tx) error {
		// A paid upgrade's checkout first, as the billing webhook and
		// the cutover lock it.
		if row.checkoutID != "" {
			if err := billing.LockUpgradeCheckout(ctx, tx, row.checkoutID); err != nil {
				return refusedBilling(err)
			}
		}
		var plan string
		if err := tx.QueryRow(ctx, `SELECT plan FROM public.projects WHERE id = $1 FOR UPDATE`, row.projectID).Scan(&plan); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}
		var dbState string
		var deleted bool
		err := tx.QueryRow(ctx,
			`SELECT state, deleted_at IS NOT NULL FROM public.project_databases WHERE id = $1 AND project_id = $2`,
			row.databaseID, row.projectID).Scan(&dbState, &deleted)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: the upgrade's database row is gone", errRollbackRefused)
		}
		if err != nil {
			return fmt.Errorf("read the project's database: %w", err)
		}
		switch {
		case plan == row.fromPlan && deleted:
			return nil // an earlier attempt got here
		case plan != row.toPlan:
			return fmt.Errorf("%w: the project is on plan %q, not %q", errRollbackRefused, plan, row.toPlan)
		case dbState != "active" || deleted:
			return fmt.Errorf("%w: the project's database is %s (deleted %v), not active", errRollbackRefused, dbState, deleted)
		}
		// No other live database for the project (a restore would have
		// replaced this one).
		var others int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM public.project_databases
			  WHERE project_id = $1 AND id <> $2 AND deleted_at IS NULL
			    AND state IN ('provisioning', 'active', 'restoring')`,
			row.projectID, row.databaseID).Scan(&others); err != nil {
			return err
		}
		if others > 0 {
			return fmt.Errorf("%w: the project has another live database", errRollbackRefused)
		}
		// A restore of the project's database in flight would fail at its
		// cutover and leave a new instance behind.
		var restoring bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM public.restore_operations
			                 WHERE project_id = $1 AND state NOT IN ('complete', 'completed', 'failed'))`,
			row.projectID).Scan(&restoring); err != nil {
			return err
		}
		if restoring {
			return fmt.Errorf("%w: a restore of the project's database is running", errRollbackRefused)
		}
		// Billing goes back with the plan: Pro+ closed, Pro restored; the
		// billing sweep then does Mollie and the full refund.
		if row.checkoutID != "" {
			if err := billing.SwapBackAtRollback(ctx, tx, row.checkoutID, row.projectID); err != nil {
				return refusedBilling(err)
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE public.project_databases
			    SET state = 'deleting', deleted_at = coalesce(deleted_at, now()), updated_at = now()
			  WHERE id = $1`, row.databaseID); err != nil {
			return fmt.Errorf("retire the project's database: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE public.projects SET plan = $1 WHERE id = $2`, row.fromPlan, row.projectID); err != nil {
			return fmt.Errorf("restore the plan: %w", err)
		}
		// Tenant migrations applied on the project's own database since the
		// move never ran on the shared copy: drop them from the history, or
		// the next `migrations up` would skip them (as the restore cutover
		// does for history after its snapshot).
		tag, err := tx.Exec(ctx,
			`DELETE FROM public.tenant_migrations
			  WHERE project_id = $1
			    AND applied_at >= (SELECT cutover_at FROM public.project_upgrades WHERE id = $2)`,
			row.projectID, upgradeID)
		if err != nil {
			return fmt.Errorf("roll back the migration history: %w", err)
		}
		if n := tag.RowsAffected(); n > 0 {
			logger.Warn("upgrade rollback: migration history since the move removed", "versions", n)
		}
		return nil
	})
	if err != nil {
		return err
	}
	logger.Info("upgrade rollback: routing back on the shared cluster")
	// 3. The shared logins, closed at cutover.
	if err := w.ReopenShared(ctx, row.schema); err != nil {
		return fmt.Errorf("reopen the shared logins: %w", err)
	}
	// 4. Cached routes to the dedicated database expire, then lift the
	//    freeze and record it.
	wait := w.RouteWait
	if wait == 0 {
		wait = rollbackRouteWait
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
	}
	if err := w.Up.setMaintenance(ctx, row.projectID, false); err != nil {
		return fmt.Errorf("clear maintenance: %w", err)
	}
	if _, err := w.Up.execAndCount(ctx,
		`UPDATE public.project_upgrades SET state = 'rolled_back', rolled_back_at = now() WHERE id = $1 AND state = 'rolling_back'`,
		upgradeID); err != nil {
		return err
	}
	return nil
}
