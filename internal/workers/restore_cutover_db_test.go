package workers

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestRestoreCutover_DB: the cutover swaps the live row, completes the
// restore and removes the tenant-migration history the restored database
// doesn't have (no marker, applied after the snapshot); and it refuses,
// changing nothing, when a row isn't in the state the restore left it in.
// Needs DATABASE_URL (a migrated platform database whose login can SET
// ROLE eurobase_migrator); skipped otherwise.
func TestRestoreCutover_DB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	userID, projectID := uuid.NewString(), uuid.NewString()
	slug := "cutover-" + projectID[:8]
	mustExec(t, pool, `INSERT INTO public.platform_users (id, email) VALUES ($1, $2)`, userID, slug+"@example.test")
	mustExec(t, pool, `INSERT INTO public.projects (id, owner_id, name, slug, s3_bucket, schema_name, status)
		VALUES ($1, $2, $3, $3, $3, $4, 'active')`, projectID, userID, slug, "tenant_"+slug)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM public.restore_operations WHERE project_id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.tenant_migrations WHERE project_id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.project_databases WHERE project_id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM public.platform_users WHERE id = $1`, userID)
	})
	insertDB := func(state string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO public.project_databases
			(project_id, provider, provider_instance_id, host, port, database_name, username,
			 password_ciphertext, password_nonce, password_key_version, state)
			VALUES ($1, 'scaleway', $2, 'h.invalid', 5432, 'rdb', 'eurobase_owner', '\x00', '\x00', 2, $3) RETURNING id`,
			projectID, uuid.NewString(), state).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldID := insertDB("active")
	newID := insertDB("restoring")
	var restoreID string
	if err := pool.QueryRow(ctx, `INSERT INTO public.restore_operations (project_id, kind, source_ref, state, old_instance_id, new_instance_id)
		VALUES ($1, 'snapshot', 'bkp', 'cutover', $2, $3) RETURNING id`, projectID, oldID, newID).Scan(&restoreID); err != nil {
		t.Fatal(err)
	}
	snap := time.Now().Add(-time.Hour)
	for _, m := range []struct {
		v  int64
		at time.Time
	}{{1, snap.Add(-time.Hour)}, {2, snap.Add(time.Minute)}, {3, snap.Add(-time.Minute)}, {4, snap.Add(2 * time.Minute)}} {
		mustExec(t, pool, `INSERT INTO public.tenant_migrations (project_id, version, sql, checksum, applied_at)
			VALUES ($1, $2, 'select 1', 'x', $3)`, projectID, m.v, m.at)
	}
	w := &RestoreTeamDatabaseWorker{Pool: pool, MigratorPool: pool}
	args := cutoverArgs{
		restoreID: restoreID, projectID: projectID, oldID: oldID, newID: newID,
		active:  &dbprovider.Instance{Host: "new.invalid", Port: 6543},
		markers: []int64{1, 4}, snapshotTaken: &snap,
	}

	// A second live row (the old one replaced meanwhile): refused.
	mustExec(t, pool, `UPDATE public.project_databases SET state = 'deleting', deleted_at = now() WHERE id = $1`, oldID)
	if _, err := w.cutover(ctx, args, slog.Default()); !errors.Is(err, errCutoverState) {
		t.Fatalf("old row gone: got %v, want errCutoverState", err)
	}
	var newState string
	_ = pool.QueryRow(ctx, `SELECT state FROM public.project_databases WHERE id = $1`, newID).Scan(&newState)
	if newState != "restoring" {
		t.Errorf("after a refused cutover the new row is %s, want restoring", newState)
	}
	mustExec(t, pool, `UPDATE public.project_databases SET state = 'active', deleted_at = NULL WHERE id = $1`, oldID)

	dropped, err := w.cutover(ctx, args, slog.Default())
	if err != nil {
		t.Fatalf("cutover: %v", err)
	}
	if !slices.Equal(dropped, []int64{2}) {
		t.Errorf("dropped %v, want [2]", dropped)
	}
	var live, host string
	_ = pool.QueryRow(ctx, `SELECT id, host FROM public.project_databases WHERE project_id = $1 AND state = 'active' AND deleted_at IS NULL`, projectID).Scan(&live, &host)
	if live != newID || host != "new.invalid" {
		t.Errorf("live row %s (%s), want %s (new.invalid)", live, host, newID)
	}
	var rstate string
	_ = pool.QueryRow(ctx, `SELECT state FROM public.restore_operations WHERE id = $1`, restoreID).Scan(&rstate)
	if rstate != "complete" {
		t.Errorf("restore state %s, want complete", rstate)
	}
	rows, _ := pool.Query(ctx, `SELECT version FROM public.tenant_migrations WHERE project_id = $1 ORDER BY version`, projectID)
	var left []int64
	for rows.Next() {
		var v int64
		_ = rows.Scan(&v)
		left = append(left, v)
	}
	if !slices.Equal(left, []int64{1, 3, 4}) {
		t.Errorf("history left %v, want [1 3 4]", left)
	}

	// Run again: the restore row isn't in 'cutover' any more → refused.
	if _, err := w.cutover(ctx, args, slog.Default()); !errors.Is(err, errCutoverState) {
		t.Errorf("second cutover: got %v, want errCutoverState", err)
	}
}
