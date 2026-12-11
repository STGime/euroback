package workers

// Missing dedicated database sweeper.
//
// CreateProject queues the dedicated-database job for a Pro+ / Team /
// Legal Team project after the project row has committed, and only logs
// when queueing fails. Such a project (paid for, when it came through the
// new-project checkout) would stay without a database and nobody would
// hear about it. This hourly sweep queues the job again for an active
// project on a plan with its own database that is paid for (or comped, or
// a beta project), was created 15 minutes to 20 hours ago, and has never
// had a project_databases row or a provisioning job; and alerts ops.
//
// It only covers "the job was never queued": a project with any
// project_databases row (live, failed or torn down) or any provisioning
// job still known to River is left alone — a job that failed for good
// already alerted ops (OnFinalFailure) and its retry is a decision for
// them. River's ByArgs uniqueness on ProvisionTeamDatabaseArgs also
// collapses a job queued meanwhile by CreateProject or the retry button.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

const (
	missingDBSweepInterval = time.Hour
	// missingDBMinAge leaves a just-created project to CreateProject's own
	// enqueue (and its job to start).
	missingDBMinAge = 15 * time.Minute
	// missingDBMaxAge keeps the sweep to projects whose every provisioning
	// job is still in river_job: River keeps completed and cancelled jobs
	// 24 h and discarded ones 7 days (v0.31 defaults; the worker doesn't
	// change them). Older, a job that failed for good may have been pruned
	// and the sweep would queue it again every day.
	missingDBMaxAge = 20 * time.Hour
)

// missingDBCandidatesSQL lists active projects on a plan with their own
// database that never got a database row or a provisioning job.
var missingDBCandidatesSQL = `
SELECT p.id::text, p.slug, p.plan
  FROM public.projects p
 WHERE p.status = 'active'
   AND p.plan IN ` + plans.DedicatedPlansSQL + `
   AND p.created_at < now() - make_interval(secs => $1)
   AND p.created_at > now() - make_interval(secs => $2)
   -- paid for (the webhook records the subscription right after creating
   -- the project), comped, or a free beta project
   AND (EXISTS (SELECT 1 FROM public.subscriptions s
                 WHERE s.project_id = p.id
                   AND s.status IN ('incomplete', 'active', 'past_due', 'scheduled', 'beta_grant'))
        OR p.comped_until > now()
        OR p.beta_ends_at IS NOT NULL)
   AND NOT EXISTS (SELECT 1 FROM public.project_databases d WHERE d.project_id = p.id)
   AND NOT EXISTS (SELECT 1 FROM public.river_job j
                    WHERE j.kind = 'provision_team_database'
                      AND j.args->>'project_id' = p.id::text)
 ORDER BY p.created_at
 LIMIT 50`

type missingDBCandidate struct {
	ProjectID, Slug, Plan string
}

// StartMissingDatabaseSweeper launches the hourly sweep. alert posts an
// ops alert (title, description); nil means log only.
func StartMissingDatabaseSweeper(ctx context.Context, pool *pgxpool.Pool, riverClient *river.Client[pgx.Tx], alert func(title, description string)) {
	if pool == nil || riverClient == nil {
		return
	}
	list := func(ctx context.Context) ([]missingDBCandidate, error) {
		return listMissingDBCandidates(ctx, pool, missingDBMinAge, missingDBMaxAge)
	}
	enqueue := func(ctx context.Context, c missingDBCandidate) (bool, error) {
		res, err := riverClient.Insert(ctx, provisionArgsFor(c), nil)
		if err != nil {
			return false, err
		}
		return !res.UniqueSkippedAsDuplicate, nil
	}
	go func() {
		t := time.NewTicker(missingDBSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				runMissingDBSweep(ctx, list, enqueue, alert)
			}
		}
	}()
	slog.Info("missing dedicated database sweeper started", "interval", missingDBSweepInterval)
}

func listMissingDBCandidates(ctx context.Context, pool *pgxpool.Pool, minAge, maxAge time.Duration) ([]missingDBCandidate, error) {
	rows, err := pool.Query(ctx, missingDBCandidatesSQL, minAge.Seconds(), maxAge.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (missingDBCandidate, error) {
		var c missingDBCandidate
		err := r.Scan(&c.ProjectID, &c.Slug, &c.Plan)
		return c, err
	})
}

// provisionArgsFor builds the same arguments CreateProject queues, so
// River's ByArgs uniqueness treats both as one job.
func provisionArgsFor(c missingDBCandidate) jobs.ProvisionTeamDatabaseArgs {
	return jobs.ProvisionTeamDatabaseArgs{
		ProjectID: c.ProjectID,
		Slug:      c.Slug,
		Provider:  "scaleway",
		Region:    "fr-par",
		Size:      string(dbprovider.SizeForPlan(c.Plan)),
	}
}

func runMissingDBSweep(
	ctx context.Context,
	list func(context.Context) ([]missingDBCandidate, error),
	enqueue func(context.Context, missingDBCandidate) (bool, error),
	alert func(title, description string),
) {
	candidates, err := list(ctx)
	if err != nil {
		slog.Error("missing database sweep: list failed", "error", err)
		return
	}
	for _, c := range candidates {
		queued, err := enqueue(ctx, c)
		if err != nil {
			slog.Error("missing database sweep: enqueue failed", "project_id", c.ProjectID, "plan", c.Plan, "error", err)
			continue
		}
		if !queued {
			continue
		}
		slog.Warn("missing database sweep: queued provisioning for a project without a database",
			"project_id", c.ProjectID, "slug", c.Slug, "plan", c.Plan)
		if alert != nil {
			alert("Dedicated database job was missing",
				fmt.Sprintf("**%s** (`%s`, %s) had no database and no provisioning job; queued it now. Check that it comes up.",
					c.Slug, c.ProjectID, c.Plan))
		}
	}
}
