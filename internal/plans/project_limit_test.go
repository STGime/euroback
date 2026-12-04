package plans

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Free projects are limited per account (whatever else it has); paid
// projects aren't; suspended projects don't count.
func TestCheckProjectLimit_DB(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Skipf("cannot connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("cannot ping: %v", err)
	}
	svc := NewLimitsService(pool)
	free, err := svc.GetLimits(ctx, "free")
	if err != nil || free.ProjectLimit < 1 {
		t.Fatalf("free limits: %+v %v", free, err)
	}

	email := fmt.Sprintf("projlimit-%d@test.eurobase.local", time.Now().UnixNano())
	var uid string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, password_hash, email_confirmed_at) VALUES ($1, 'x', now()) RETURNING id::text`,
		email).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE owner_id = $1::uuid`, uid)
		_, _ = pool.Exec(context.Background(), `DELETE FROM platform_users WHERE id = $1::uuid`, uid)
	})
	add := func(plan, status string) {
		slug := fmt.Sprintf("test-projlimit-%d", time.Now().UnixNano())
		if _, err := pool.Exec(ctx,
			`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
			 VALUES ($1, 'L', $2, $3, $4, 'fr-par', $5, $6)`,
			uid, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug, plan, status); err != nil {
			t.Fatal(err)
		}
	}

	// Paid projects and a Team project don't use up Free slots.
	add("team", "active")
	for i := 0; i < 12; i++ {
		add("pro", "active")
	}
	for i := 0; i < free.ProjectLimit; i++ {
		if err := svc.CheckProjectLimit(ctx, uid, "free", false); err != nil {
			t.Fatalf("free project %d of %d refused: %v", i+1, free.ProjectLimit, err)
		}
		add("free", "active")
	}
	if err := svc.CheckProjectLimit(ctx, uid, "free", false); !errors.Is(err, ErrFreeProjectLimit) {
		t.Fatalf("free project over the limit: err = %v, want ErrFreeProjectLimit", err)
	}
	// Paid projects stay possible with the Free slots full.
	for _, tc := range []struct {
		plan string
		paid bool
	}{{"pro", false}, {"pro", true}, {"team", true}, {"legal_team", true}, {"team", false}} {
		if err := svc.CheckProjectLimit(ctx, uid, tc.plan, tc.paid); err != nil {
			t.Errorf("%s (paid=%v) refused: %v", tc.plan, tc.paid, err)
		}
	}
	// A suspended Free project frees its slot.
	if _, err := pool.Exec(ctx,
		`UPDATE projects SET status = 'suspended' WHERE id = (SELECT id FROM projects WHERE owner_id = $1::uuid AND plan = 'free' LIMIT 1)`,
		uid); err != nil {
		t.Fatal(err)
	}
	if err := svc.CheckProjectLimit(ctx, uid, "free", false); err != nil {
		t.Errorf("free project after suspending one: %v", err)
	}
}
