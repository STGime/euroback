package workers

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/jobs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// Upgrade sweeper (#685). An upgrade's job can disappear while the upgrade
// is half done: a worker killed during a deploy (River rescues the running
// job only after an hour, and discards it when that was its last
// attempt), or a job discarded for another reason. Then the project would
// stay frozen with nobody to finish or undo it (also a rollback, state
// rolling_back). Every
// upgradeSweepInterval the sweeper re-enqueues every live upgrade without
// a pending or running job (the worker resumes from its state) and tells
// ops; it also tells ops once about an upgrade frozen for longer than
// upgradeFrozenAlertAfter.
var (
	upgradeSweepInterval    = 10 * time.Minute
	upgradeFrozenAlertAfter = 30 * time.Minute
)

// orphanedUpgradesSQL lists live upgrades with no job that will run them.
// River's tables are the migrator's; the developer pool reads them.
const orphanedUpgradesSQL = `
	SELECT u.id::text, p.slug, u.state
	  FROM public.project_upgrades u
	  JOIN public.projects p ON p.id = u.project_id
	 WHERE u.state IN ('requested', 'provisioning', 'copying', 'cutting_over', 'rolling_back')
	   AND NOT EXISTS (SELECT 1 FROM public.river_job j
	                    WHERE j.kind = CASE WHEN u.state = 'rolling_back' THEN 'rollback_upgrade' ELSE 'upgrade_project' END
	                      AND j.args->>'upgrade_id' = u.id::text
	                      AND j.state IN ('available', 'pending', 'running', 'retryable', 'scheduled'))`

// frozenUpgradesSQL lists upgrades frozen for longer than $1 seconds.
const frozenUpgradesSQL = `
	SELECT u.id::text, p.slug, u.state
	  FROM public.project_upgrades u
	  JOIN public.projects p ON p.id = u.project_id
	 WHERE (u.state IN ('copying', 'cutting_over') AND u.provisioned_at < now() - make_interval(secs => $1))
	    OR (u.state = 'rolling_back' AND u.updated_at < now() - make_interval(secs => $1))`

type sweptUpgrade struct{ id, slug, state string }

// StartUpgradeSweeper runs the sweep on pool (the developer pool).
func StartUpgradeSweeper(ctx context.Context, pool *pgxpool.Pool, riverClient *river.Client[pgx.Tx], alert func(title, description string)) {
	if pool == nil || riverClient == nil {
		return
	}
	enqueue := func(ctx context.Context, id, state string) error {
		var args river.JobArgs = jobs.UpgradeProjectArgs{UpgradeID: id}
		if state == "rolling_back" {
			args = jobs.RollbackUpgradeArgs{UpgradeID: id}
		}
		_, err := riverClient.Insert(ctx, args, nil)
		return err
	}
	alerted := map[string]bool{}
	go func() {
		t := time.NewTicker(upgradeSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				runUpgradeSweep(ctx, pool, enqueue, alert, alerted)
			}
		}
	}()
	slog.Info("upgrade sweeper started", "interval", upgradeSweepInterval)
}

func runUpgradeSweep(ctx context.Context, pool *pgxpool.Pool, enqueue func(ctx context.Context, id, state string) error,
	alert func(title, description string), alerted map[string]bool) {
	orphans, err := listUpgrades(ctx, pool, orphanedUpgradesSQL)
	if err != nil {
		slog.Error("upgrade sweeper: list orphaned upgrades", "error", err)
	}
	for _, u := range orphans {
		if err := enqueue(ctx, u.id, u.state); err != nil {
			slog.Error("upgrade sweeper: re-enqueue failed", "upgrade_id", u.id, "error", err)
			continue
		}
		slog.Warn("upgrade sweeper: re-enqueued an upgrade without a job", "upgrade_id", u.id, "state", u.state)
		if alert != nil {
			alert("Upgrade resumed", fmt.Sprintf("Upgrade %s of %s had no job left in state %s; it was queued again.", u.id, u.slug, u.state))
		}
	}
	frozen, err := listUpgrades(ctx, pool, frozenUpgradesSQL, upgradeFrozenAlertAfter.Seconds())
	if err != nil {
		slog.Error("upgrade sweeper: list frozen upgrades", "error", err)
	}
	for _, u := range frozen {
		if alerted[u.id] {
			continue
		}
		alerted[u.id] = true
		if alert != nil {
			alert("Upgrade frozen too long", fmt.Sprintf("Upgrade %s of %s has been in %s for more than %s: the project is frozen (maintenance on). Check the worker.",
				u.id, u.slug, u.state, upgradeFrozenAlertAfter))
		}
	}
}

func listUpgrades(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) ([]sweptUpgrade, error) {
	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (sweptUpgrade, error) {
		var u sweptUpgrade
		err := r.Scan(&u.id, &u.slug, &u.state)
		return u, err
	})
}
