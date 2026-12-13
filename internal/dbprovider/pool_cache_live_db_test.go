package dbprovider

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPoolCache_FollowsLiveRow_DB: after a restore cutover (the live
// project_databases row moves to a new instance, written by another
// process), the cache stops handing out the pool for the old instance
// within liveCheckInterval and opens one for the new row. Needs
// DATABASE_URL (a migrated platform database); skipped otherwise.
// Pools connect lazily, so the hosts don't have to exist.
func TestPoolCache_FollowsLiveRow_DB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	cipher, err := NewCipher(base64.StdEncoding.EncodeToString(key), CipherVersion)
	if err != nil {
		t.Fatal(err)
	}
	ct, nonce, ver, err := cipher.Seal("owner-pw")
	if err != nil {
		t.Fatal(err)
	}

	userID, projectID := uuid.NewString(), uuid.NewString()
	slug := "poolcache-" + projectID[:8]
	if _, err := db.Exec(ctx, `INSERT INTO public.platform_users (id, email) VALUES ($1, $2)`, userID, slug+"@example.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO public.projects (id, owner_id, name, slug, s3_bucket, schema_name)
		VALUES ($1, $2, $3, $3, $3, $4)`, projectID, userID, slug, "tenant_"+slug); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(ctx, `DELETE FROM public.project_databases WHERE project_id = $1`, projectID)
		_, _ = db.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, projectID)
		_, _ = db.Exec(ctx, `DELETE FROM public.platform_users WHERE id = $1`, userID)
	})
	insert := func(host, state string) string {
		var id string
		if err := db.QueryRow(ctx, `INSERT INTO public.project_databases
			(project_id, provider, provider_instance_id, host, port, database_name, username,
			 password_ciphertext, password_nonce, password_key_version, state)
			VALUES ($1, 'scaleway', $2, $3, 5432, 'rdb', 'eurobase_owner', $4, $5, $6, $7) RETURNING id`,
			projectID, uuid.NewString(), host, ct, nonce, ver, state).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldID := insert("old.invalid", "active")

	old := liveCheckInterval
	liveCheckInterval = 50 * time.Millisecond
	defer func() { liveCheckInterval = old }()

	cache := NewPoolCache(cipher, NewRepo(db), time.Hour, 2)
	defer cache.Close()
	p1, err := cache.GetOwner(ctx, projectID)
	if err != nil {
		t.Fatalf("first GetOwner: %v", err)
	}
	if h := p1.Config().ConnConfig.Host; h != "old.invalid" {
		t.Fatalf("first pool host = %s", h)
	}
	// Within the interval: the same pool, no lookup.
	if p, _ := cache.GetOwner(ctx, projectID); p != p1 {
		t.Error("within the interval: want the cached pool")
	}

	// Cutover, as the restore worker does it.
	newID := insert("new.invalid", "restoring")
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err1 := tx.Exec(ctx, `UPDATE public.project_databases SET state='deleting', deleted_at=now(), superseded_by=$2 WHERE id=$1`, oldID, newID)
	_, err2 := tx.Exec(ctx, `UPDATE public.project_databases SET state='active' WHERE id=$1`, newID)
	if err1 != nil || err2 != nil {
		t.Fatal(fmt.Errorf("cutover: %v / %v", err1, err2))
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	time.Sleep(60 * time.Millisecond)
	p2, err := cache.GetOwner(ctx, projectID)
	if err != nil {
		t.Fatalf("GetOwner after cutover: %v", err)
	}
	if p2 == p1 {
		t.Fatal("after cutover: still the old instance's pool")
	}
	if h := p2.Config().ConnConfig.Host; h != "new.invalid" {
		t.Errorf("pool after cutover host = %s, want new.invalid", h)
	}
	if cache.Size() != 1 {
		t.Errorf("cache size = %d, want 1 (old pool dropped)", cache.Size())
	}
}
