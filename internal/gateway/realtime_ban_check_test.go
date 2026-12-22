package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/eurobase/euroback/internal/query"
)

func TestRealtimeBanCheck_DedicatedRouting(t *testing.T) {
	ctx := context.Background()
	calls := 0
	isBanned := func(ctx context.Context, schema, userID string) (bool, error) {
		calls++
		if !query.HasDedicatedDBFromContext(ctx) || query.TenantPoolFromContext(ctx) == nil {
			t.Errorf("dedicated project checked without its own pool on the context")
		}
		return true, nil
	}
	dedicated := banProject{ID: "p1", Schema: "tenant_p1", Dedicated: true}

	// Routing off: a dedicated project isn't checked (never the shared copy).
	check := banCheckWith(isBanned, nil, time.Now)
	if b, err := check(ctx, dedicated, "u"); b || err != nil || calls != 0 {
		t.Fatalf("routing off: got %v, %v, %d calls; want false, nil, 0", b, err, calls)
	}

	// Routing on: the check gets the project's own pool.
	pool := &pgxpool.Pool{}
	check = banCheckWith(isBanned, func(_ context.Context, id string) (*pgxpool.Pool, error) {
		if id != "p1" {
			t.Errorf("pool asked for %q", id)
		}
		return pool, nil
	}, time.Now)
	if b, err := check(ctx, dedicated, "u"); !b || err != nil || calls != 1 {
		t.Fatalf("routing on: got %v, %v, %d calls; want true, nil, 1", b, err, calls)
	}
}

func TestRealtimeBanCheck_BackoffAfterFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_000_000, 0)
	clock := func() time.Time { return now }
	poolCalls, banCalls := 0, 0
	down := errors.New("unreachable")
	check := banCheckWith(
		func(context.Context, string, string) (bool, error) { banCalls++; return false, nil },
		func(context.Context, string) (*pgxpool.Pool, error) { poolCalls++; return nil, down },
		clock,
	)
	bad := banProject{ID: "down", Dedicated: true}
	good := banProject{ID: "ok", Schema: "tenant_ok"}

	if _, err := check(ctx, bad, "u1"); !errors.Is(err, down) {
		t.Fatalf("first check: err = %v, want the pool error", err)
	}
	// The same project is skipped right away; other projects aren't.
	for i := 0; i < 5; i++ {
		if _, err := check(ctx, bad, "u2"); !errors.Is(err, errRealtimeBanCheckSkipped) {
			t.Fatalf("check %d: err = %v, want skipped", i, err)
		}
	}
	if poolCalls != 1 {
		t.Fatalf("pool asked %d times, want 1", poolCalls)
	}
	if _, err := check(ctx, good, "u3"); err != nil || banCalls != 1 {
		t.Fatalf("other project: err = %v, %d calls", err, banCalls)
	}
	// After the backoff the project is tried again.
	now = now.Add(realtimeBanBackoff)
	if _, err := check(ctx, bad, "u1"); !errors.Is(err, down) || poolCalls != 2 {
		t.Fatalf("after backoff: err = %v, pool calls %d; want the pool error, 2", err, poolCalls)
	}
}
