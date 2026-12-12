package plans

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// tenantPools must never answer a dedicated project from the shared
// cluster: a resolver error is passed on, not replaced by the shared pool.
func TestTenantPools(t *testing.T) {
	shared, catalog, dedicated := &pgxpool.Pool{}, &pgxpool.Pool{}, &pgxpool.Pool{}
	ctx := context.Background()

	s := NewLimitsService(shared).WithCatalogPool(catalog)
	if tp, cp, err := s.tenantPools(ctx, "p"); err != nil || tp != shared || cp != catalog {
		t.Fatalf("no resolver: got %p %p %v", tp, cp, err)
	}

	plan := "pro"
	s.planLookup = func(context.Context, string) (string, error) { return plan, nil }
	s.WithPoolResolver(func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil })
	if tp, cp, err := s.tenantPools(ctx, "p"); err != nil || tp != shared || cp != catalog {
		t.Fatalf("shared project: got %p %p %v", tp, cp, err)
	}

	// No pool yet for a plan with its own database (being set up): never
	// the shared cluster.
	for _, plan = range []string{"pro_plus", "team", "legal_team"} {
		if tp, cp, err := s.tenantPools(ctx, "p"); err == nil || tp != nil || cp != nil {
			t.Fatalf("%s without a pool: got %p %p %v", plan, tp, cp, err)
		}
	}
	plan = "pro"

	s.WithPoolResolver(func(context.Context, string) (*pgxpool.Pool, error) { return dedicated, nil })
	if tp, cp, err := s.tenantPools(ctx, "p"); err != nil || tp != dedicated || cp != dedicated {
		t.Fatalf("dedicated project: got %p %p %v", tp, cp, err)
	}

	unavailable := errors.New("dedicated database unavailable")
	s.WithPoolResolver(func(context.Context, string) (*pgxpool.Pool, error) { return nil, unavailable })
	if tp, cp, err := s.tenantPools(ctx, "p"); !errors.Is(err, unavailable) || tp != nil || cp != nil {
		t.Fatalf("unavailable dedicated project: got %p %p %v", tp, cp, err)
	}

	// Without a catalog pool, catalog reads use the shared pool.
	s2 := NewLimitsService(shared)
	if _, cp, _ := s2.tenantPools(ctx, "p"); cp != shared {
		t.Fatalf("no catalog pool: catalog = %p, want shared", cp)
	}
}
