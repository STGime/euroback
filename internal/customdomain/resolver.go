package customdomain

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// VerifiedHostCache keeps an in-memory set of verified custom hostnames, refreshed
// from the DB on an interval. The subdomain middleware is mounted on every
// request, so it uses this as an O(1) gate before any DB work: a request
// whose Host isn't a known verified custom domain passes through without a
// query, so a bogus/attacker Host header can't force a DB lookup per
// request. The set is only a fast "maybe" — the middleware still confirms
// against the DB (verified + active) on a hit, so a briefly-stale set is
// fail-safe (a deleted domain stops routing once the DB check misses; a
// newly-verified one starts once the next refresh picks it up).
type VerifiedHostCache struct {
	pool     *pgxpool.Pool
	interval time.Duration
	set      atomic.Pointer[map[string]struct{}]
}

const defaultRefreshInterval = 30 * time.Second

// NewVerifiedHostCache builds a VerifiedHostCache with an empty set (nothing routes until the
// first refresh).
func NewVerifiedHostCache(pool *pgxpool.Pool) *VerifiedHostCache {
	r := &VerifiedHostCache{pool: pool, interval: defaultRefreshInterval}
	empty := map[string]struct{}{}
	r.set.Store(&empty)
	return r
}

// IsVerified reports whether host (lowercased by the caller) was a verified
// custom domain as of the last refresh. Safe on a nil receiver.
func (r *VerifiedHostCache) IsVerified(host string) bool {
	if r == nil {
		return false
	}
	m := r.set.Load()
	if m == nil {
		return false
	}
	_, ok := (*m)[host]
	return ok
}

// Start loads the set once, then refreshes every interval until ctx is
// cancelled. A failed refresh keeps the previous set (fail-safe).
func (r *VerifiedHostCache) Start(ctx context.Context) {
	if err := r.refresh(ctx); err != nil {
		slog.Warn("custom-domain resolver: initial load failed", "error", err)
	}
	go func() {
		t := time.NewTicker(r.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := r.refresh(ctx); err != nil {
					slog.Warn("custom-domain resolver: refresh failed", "error", err)
				}
			}
		}
	}()
}

func (r *VerifiedHostCache) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT hostname FROM public.project_domains WHERE status = 'verified'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := make(map[string]struct{})
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return err
		}
		next[h] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.set.Store(&next) // only replaced on success
	return nil
}
