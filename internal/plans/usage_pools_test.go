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

	s.WithPoolResolver(func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil })
	if tp, cp, err := s.tenantPools(ctx, "p"); err != nil || tp != shared || cp != catalog {
		t.Fatalf("shared project: got %p %p %v", tp, cp, err)
	}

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
