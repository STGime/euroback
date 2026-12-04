package auth

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The profile reports when an account's free Team beta is over, so the
// console offers Team only through checkout.
func TestGetProfile_TeamBetaEnded(t *testing.T) {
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

	email := fmt.Sprintf("profbeta-%d@test.eurobase.local", time.Now().UnixNano())
	t.Cleanup(func() { cleanupPlatformUser(context.Background(), pool, email) })
	var uid string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, password_hash, email_confirmed_at, team_beta_access)
		 VALUES ($1, 'x', now(), true) RETURNING id::text`, email).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	svc := NewPlatformAuthService(pool, strings.Repeat("k", 32))

	p, err := svc.GetProfile(ctx, uid)
	if err != nil || !p.TeamBetaAccess || p.TeamBetaEnded {
		t.Fatalf("fresh beta account: access=%v ended=%v err=%v, want true/false", p != nil && p.TeamBetaAccess, p != nil && p.TeamBetaEnded, err)
	}

	slug := fmt.Sprintf("test-profbeta-%d", time.Now().UnixNano())
	var pid string
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status, beta_ends_at, beta_expired_at)
		 VALUES ($1, 'B', $2, $3, $4, 'fr-par', 'team', 'suspended', now(), now()) RETURNING id`,
		uid, slug, "tenant_"+strings.ReplaceAll(slug, "-", "_"), "eurobase-"+slug).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM projects WHERE id = $1`, pid) })

	p, err = svc.GetProfile(ctx, uid)
	if err != nil || !p.TeamBetaEnded {
		t.Fatalf("after the beta window suspended a project: ended=%v err=%v, want true", p != nil && p.TeamBetaEnded, err)
	}
}
