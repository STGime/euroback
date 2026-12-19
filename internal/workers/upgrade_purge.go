package workers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/jobs"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// PurgeUpgradeSourceWorker drops a confirmed upgrade's shared copy: the
// project's schema on the shared cluster, kept unchanged from the freeze
// for the rollback window (#685). Queued with the confirmation (admin
// confirm, or the confirm sweeper 7 days after cutover).
//
// It drops only while the project still runs on a database of its own
// (the upgrade's, or one a restore put in its place), checked under the project's row lock in the same transaction
// as the drop (public.deprovision_tenant: DROP SCHEMA … CASCADE, as on
// project delete). The shared per-project roles stay NOLOGIN, as after a
// project delete. Idempotent: a dropped schema or a recorded purge is a
// no-op.
type PurgeUpgradeSourceWorker struct {
	river.WorkerDefaults[jobs.PurgeUpgradeSourceArgs]

	// Up supplies the pool (developer, as migrator), audit and alerts.
	Up *UpgradeProjectWorker
}

func (w *PurgeUpgradeSourceWorker) Timeout(*river.Job[jobs.PurgeUpgradeSourceArgs]) time.Duration {
	return 10 * time.Minute
}

// errPurgeRefused: the project isn't (only) on the upgrade's database.
var errPurgeRefused = errors.New("purge refused")

func (w *PurgeUpgradeSourceWorker) Work(ctx context.Context, job *river.Job[jobs.PurgeUpgradeSourceArgs]) error {
	upgradeID := job.Args.UpgradeID
	row, err := w.Up.loadUpgrade(ctx, upgradeID)
	if err != nil {
		return err
	}
	logger := slog.With("upgrade_id", upgradeID, "project_id", row.projectID)
	if row.state != "confirmed" {
		return river.JobCancel(fmt.Errorf("upgrade is %s, not confirmed", row.state))
	}
	var purged bool
	if err := w.Up.Pool.QueryRow(ctx,
		`SELECT purged_at IS NOT NULL FROM public.project_upgrades WHERE id = $1`, upgradeID).Scan(&purged); err != nil {
		return err
	}
	if purged {
		return nil
	}
	if row.schema == "" {
		return river.JobCancel(fmt.Errorf("%w: no schema recorded", errPurgeRefused))
	}

	dropped := false
	err = w.Up.inMigratorTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM public.projects WHERE id = $1 FOR UPDATE`, row.projectID); err != nil {
			return fmt.Errorf("lock project: %w", err)
		}
		// Any active database of the project: a restore during the window
		// replaces the upgrade's row with a new one.
		var live bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM public.project_databases
			                 WHERE project_id = $1 AND state = 'active' AND deleted_at IS NULL)`,
			row.projectID).Scan(&live); err != nil {
			return err
		}
		if !live {
			return fmt.Errorf("%w: the project isn't running on a database of its own", errPurgeRefused)
		}
		var hasSchema bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`, row.schema).Scan(&hasSchema); err != nil {
			return err
		}
		if hasSchema {
			// Don't queue behind a straggler holding a lock on the copy.
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '10s'`); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `SELECT public.deprovision_tenant($1::uuid)`, row.projectID); err != nil {
				return fmt.Errorf("drop the shared copy: %w", err)
			}
			dropped = true
		}
		_, err := tx.Exec(ctx, `UPDATE public.project_upgrades SET purged_at = now() WHERE id = $1`, upgradeID)
		return err
	})
	if err != nil {
		if errors.Is(err, errPurgeRefused) {
			w.Up.alert(row, "Upgrade purge refused",
				fmt.Sprintf("Project %s: the shared copy of confirmed upgrade %s was kept: %v", row.projectSlug, upgradeID, err))
			return river.JobCancel(err)
		}
		if job.Attempt >= job.MaxAttempts {
			w.Up.alert(row, "Upgrade purge failed",
				fmt.Sprintf("Project %s: the shared copy of upgrade %s could not be dropped (%v). It stays until dropped by hand.", row.projectSlug, upgradeID, err))
		}
		return err
	}
	w.Up.audit(ctx, row, "project.upgrade.source_purged", map[string]interface{}{"upgrade_id": upgradeID, "dropped": dropped})
	logger.Info("upgrade: shared copy purged", "schema", row.schema, "dropped", dropped)
	return nil
}
