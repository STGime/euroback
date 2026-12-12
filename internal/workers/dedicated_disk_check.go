package workers

// Disk usage of dedicated databases.
//
// A dedicated database (Pro+, Team, Legal Team) lives on a volume of a
// fixed size: the provider doesn't grow it on its own, and a full volume
// stops writes. The plan's database size isn't enforced either, so
// nothing would tell ops before the customer's app starts failing. This
// hourly check reads each active instance's volume size from the
// provider and the size of its databases from Postgres (as the owner,
// over a short-lived pool), and alerts ops at 80 % and again at 90 %.
//
// It measures database files only (pg_database_size of every database
// the owner can connect to). WAL and temporary files come on top; the
// 80 % threshold leaves room for them.
//
// Alerts are kept in memory: one per instance and level, repeated once
// a day while the level holds. A worker restart may repeat one.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	diskCheckInterval   = time.Hour
	diskCheckPerProject = 30 * time.Second
	diskWarnPercent     = 80
	diskCriticalPercent = 90
	diskRealertAfter    = 24 * time.Hour
)

// diskLevel is how full a volume is: 0 below the warning threshold.
type diskLevel int

const (
	diskOK diskLevel = iota
	diskWarn
	diskCritical
)

func diskLevelFor(usedBytes, volumeBytes int64) diskLevel {
	if volumeBytes <= 0 {
		return diskOK
	}
	pct := float64(usedBytes) * 100 / float64(volumeBytes)
	switch {
	case pct >= diskCriticalPercent:
		return diskCritical
	case pct >= diskWarnPercent:
		return diskWarn
	default:
		return diskOK
	}
}

// diskUsage is one instance's measurement.
type diskUsage struct {
	ProjectID, Slug, Plan string
	InstanceID            string
	UsedBytes             int64
	VolumeBytes           int64
}

// diskAlerter decides whether a measurement needs an alert: when the
// level rises, or a day after the last alert while it holds. A level
// that drops clears the record, so rising again alerts again.
type diskAlerter struct {
	mu   sync.Mutex
	last map[string]diskAlertRecord // by instance id
	now  func() time.Time
}

type diskAlertRecord struct {
	level diskLevel
	at    time.Time
}

func newDiskAlerter() *diskAlerter {
	return &diskAlerter{last: map[string]diskAlertRecord{}, now: time.Now}
}

func (a *diskAlerter) shouldAlert(instanceID string, level diskLevel) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if level == diskOK {
		delete(a.last, instanceID)
		return false
	}
	prev, ok := a.last[instanceID]
	now := a.now()
	if ok && level <= prev.level && now.Sub(prev.at) < diskRealertAfter {
		return false
	}
	a.last[instanceID] = diskAlertRecord{level: level, at: now}
	return true
}

// StartDedicatedDiskCheck launches the hourly check. alert posts an ops
// alert (title, description, critical); nil means log only.
func StartDedicatedDiskCheck(
	ctx context.Context,
	pool *pgxpool.Pool,
	repo *dbprovider.Repo,
	registry *dbprovider.Registry,
	cipher *dbprovider.Cipher,
	alert func(title, description string, critical bool),
) {
	if pool == nil || repo == nil || registry == nil || cipher == nil {
		slog.Warn("dedicated disk check not started: missing pool, repo, provider registry or cipher")
		return
	}
	measure := func(ctx context.Context) ([]diskUsage, error) {
		return measureDedicatedDisks(ctx, pool, repo, registry, cipher)
	}
	alerter := newDiskAlerter()
	go func() {
		// First pass shortly after startup, then hourly.
		first := time.NewTimer(2 * time.Minute)
		defer first.Stop()
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			runDiskCheck(ctx, measure, alerter, alert)
		}
		t := time.NewTicker(diskCheckInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				runDiskCheck(ctx, measure, alerter, alert)
			}
		}
	}()
	slog.Info("dedicated database disk check started", "interval", diskCheckInterval,
		"warn_percent", diskWarnPercent, "critical_percent", diskCriticalPercent)
}

func runDiskCheck(
	ctx context.Context,
	measure func(context.Context) ([]diskUsage, error),
	alerter *diskAlerter,
	alert func(title, description string, critical bool),
) {
	usages, err := measure(ctx)
	if err != nil {
		slog.Error("dedicated disk check: failed", "error", err)
		return
	}
	for _, u := range usages {
		level := diskLevelFor(u.UsedBytes, u.VolumeBytes)
		pct := float64(u.UsedBytes) * 100 / float64(u.VolumeBytes)
		slog.Info("dedicated disk check", "project_id", u.ProjectID, "slug", u.Slug, "plan", u.Plan,
			"used_bytes", u.UsedBytes, "volume_bytes", u.VolumeBytes, "percent", fmt.Sprintf("%.1f", pct))
		if !alerter.shouldAlert(u.InstanceID, level) {
			continue
		}
		critical := level == diskCritical
		slog.Warn("dedicated disk check: volume filling up", "project_id", u.ProjectID, "slug", u.Slug,
			"plan", u.Plan, "percent", fmt.Sprintf("%.1f", pct), "critical", critical)
		if alert != nil {
			alert(
				fmt.Sprintf("Dedicated database %.0f%% full", pct),
				fmt.Sprintf("**%s** (`%s`, %s): databases use %s of a %s volume. The volume doesn't grow on its own and a full one stops writes: resize it (5 GB steps, no downtime) or talk to the customer.",
					u.Slug, u.ProjectID, u.Plan, formatGB(u.UsedBytes), formatGB(u.VolumeBytes)),
				critical,
			)
		}
	}
}

func formatGB(b int64) string {
	return fmt.Sprintf("%.1f GB", float64(b)/1e9)
}

// measureDedicatedDisks reads every active dedicated database's volume
// size from the provider and its database size from Postgres. A project
// that can't be measured is logged and skipped.
func measureDedicatedDisks(
	ctx context.Context,
	pool *pgxpool.Pool,
	repo *dbprovider.Repo,
	registry *dbprovider.Registry,
	cipher *dbprovider.Cipher,
) ([]diskUsage, error) {
	recs, err := repo.ListActive(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]diskUsage, 0, len(recs))
	for i := range recs {
		rec := &recs[i]
		u, err := measureOne(ctx, pool, registry, cipher, rec)
		if err != nil {
			slog.Warn("dedicated disk check: project skipped", "project_id", rec.ProjectID, "error", err)
			continue
		}
		out = append(out, *u)
	}
	return out, nil
}

func measureOne(
	ctx context.Context,
	pool *pgxpool.Pool,
	registry *dbprovider.Registry,
	cipher *dbprovider.Cipher,
	rec *dbprovider.Record,
) (*diskUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, diskCheckPerProject)
	defer cancel()

	u := &diskUsage{ProjectID: rec.ProjectID, InstanceID: rec.ProviderInstanceID}
	if err := pool.QueryRow(ctx,
		`SELECT slug, plan::text FROM public.projects WHERE id = $1`, rec.ProjectID,
	).Scan(&u.Slug, &u.Plan); err != nil {
		return nil, fmt.Errorf("project lookup: %w", err)
	}

	provider, err := registry.Get(rec.Provider)
	if err != nil {
		return nil, err
	}
	inst, err := provider.Describe(ctx, rec.ProviderInstanceID)
	if err != nil {
		return nil, fmt.Errorf("describe instance: %w", err)
	}
	if inst.VolumeBytes <= 0 {
		return nil, fmt.Errorf("provider reported no volume size")
	}
	u.VolumeBytes = inst.VolumeBytes

	owner, err := dbprovider.OpenOwnerPoolFor(ctx, rec, cipher)
	if err != nil {
		return nil, fmt.Errorf("open owner pool: %w", err)
	}
	defer owner.Close()
	if err := owner.QueryRow(ctx,
		`SELECT COALESCE(sum(pg_database_size(oid)), 0)::bigint
		   FROM pg_catalog.pg_database
		  WHERE datallowconn
		    AND has_database_privilege(oid, 'CONNECT')`,
	).Scan(&u.UsedBytes); err != nil {
		return nil, fmt.Errorf("database size: %w", err)
	}
	return u, nil
}
