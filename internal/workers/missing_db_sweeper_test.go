package workers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

func TestRunMissingDBSweep(t *testing.T) {
	ctx := context.Background()
	cands := []missingDBCandidate{
		{ProjectID: "p1", Slug: "one", Plan: "pro_plus"},
		{ProjectID: "p2", Slug: "two", Plan: "team"},
		{ProjectID: "p3", Slug: "three", Plan: "team"},
	}
	var alerts []string
	runMissingDBSweep(ctx,
		func(context.Context) ([]missingDBCandidate, error) { return cands, nil },
		func(_ context.Context, c missingDBCandidate) (bool, error) {
			switch c.ProjectID {
			case "p2":
				return false, nil // a job was queued meanwhile: River skipped the duplicate
			case "p3":
				return false, errors.New("river down")
			}
			return true, nil
		},
		func(title, desc string) { alerts = append(alerts, title+": "+desc) },
	)
	if len(alerts) != 1 || !strings.Contains(alerts[0], "`p1`") {
		t.Errorf("alerts = %v, want one for p1", alerts)
	}

	// A list failure alerts nobody and enqueues nothing.
	runMissingDBSweep(ctx,
		func(context.Context) ([]missingDBCandidate, error) { return nil, errors.New("db down") },
		func(context.Context, missingDBCandidate) (bool, error) {
			t.Fatal("enqueue after a failed list")
			return false, nil
		},
		func(string, string) { t.Fatal("alert after a failed list") },
	)
}

// The candidate query against a real database: only an active project on a
// plan with its own database, older than the minimum age, without any
// database row and without a provisioning job. Queueing the job through
// River (same args as CreateProject) takes it off the list.
func TestListMissingDBCandidates(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://eurobase_api:localdev@localhost:5433/eurobase?sslmode=disable"
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Skipf("no test database: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("no test database: %v", err)
	}
	m, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Skipf("river schema: %v", err)
	}
	rc, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}

	u := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var owner string
	if err := pool.QueryRow(ctx, `INSERT INTO platform_users (email) VALUES ($1) RETURNING id`, "missingdb-"+u+"@eurobase.app").Scan(&owner); err != nil {
		t.Skipf("seed: %v", err)
	}
	var ids []string
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM public.river_job WHERE kind = 'provision_team_database' AND args->>'project_id' = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.project_databases WHERE project_id::text = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.subscriptions WHERE project_id::text = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id::text = ANY($1)`, ids)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, owner)
	})
	project := func(name, plan, status string, age time.Duration) string {
		t.Helper()
		slug := "test-mdb-" + name + "-" + u
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status, created_at)
			 VALUES ($1, $2, $3, $4, $5, 'fr-par', $6, $7, now() - make_interval(secs => $8)) RETURNING id`,
			owner, name, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug, plan, status, age.Seconds(),
		).Scan(&id); err != nil {
			t.Fatalf("project %s: %v", name, err)
		}
		ids = append(ids, id)
		return id
	}
	paid := func(id string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO public.subscriptions (project_id, plan, price_cents, status) VALUES ($1, 'pro_plus', 4900, 'active')`, id); err != nil {
			t.Fatal(err)
		}
	}
	missing := project("missing", "pro_plus", "active", time.Hour)
	paid(missing)
	beta := project("beta", "team", "active", time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE projects SET beta_ends_at = now() + interval '14 days' WHERE id = $1`, beta); err != nil {
		t.Fatal(err)
	}
	project("unpaid", "pro_plus", "active", time.Hour) // e.g. left by a refunded checkout
	paid(project("young", "pro_plus", "active", time.Minute))
	paid(project("old", "pro_plus", "active", 2*24*time.Hour)) // its jobs may be pruned
	project("free", "free", "active", time.Hour)
	paid(project("suspended", "pro_plus", "suspended", time.Hour))
	withRow := project("withrow", "pro_plus", "active", time.Hour)
	paid(withRow)
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.project_databases
		    (project_id, provider, provider_instance_id, host, port, database_name, username,
		     password_ciphertext, password_nonce, state, deleted_at)
		 VALUES ($1, 'scaleway', 'gone', 'db.invalid', 5432, 'rdb', 'owner', '\x00', '\x00', 'failed', now())`,
		withRow); err != nil {
		t.Fatal(err)
	}

	ours := func() []missingDBCandidate {
		t.Helper()
		all, err := listMissingDBCandidates(ctx, pool, missingDBMinAge, missingDBMaxAge)
		if err != nil {
			t.Fatal(err)
		}
		var out []missingDBCandidate
		for _, c := range all {
			for _, id := range ids {
				if c.ProjectID == id {
					out = append(out, c)
				}
			}
		}
		return out
	}
	got := ours()
	if len(got) != 2 || got[0].ProjectID != missing || got[0].Plan != "pro_plus" || got[1].ProjectID != beta {
		t.Fatalf("candidates = %+v, want %s (paid) and %s (beta)", got, missing, beta)
	}
	got = got[:1]

	res, err := rc.Insert(ctx, provisionArgsFor(got[0]), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.UniqueSkippedAsDuplicate {
		t.Fatal("first insert skipped as duplicate")
	}
	// Same args again (what CreateProject would have queued): collapsed.
	if res2, err := rc.Insert(ctx, provisionArgsFor(got[0]), nil); err != nil || !res2.UniqueSkippedAsDuplicate {
		t.Errorf("second insert: skipped=%v err=%v, want a skipped duplicate", res2 != nil && res2.UniqueSkippedAsDuplicate, err)
	}
	if got := ours(); len(got) != 1 || got[0].ProjectID != beta {
		t.Errorf("candidates after queueing = %+v, want only the beta project", got)
	}
}
