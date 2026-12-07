package enduser

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/query"
	"github.com/jackc/pgx/v5"
)

// The data plane (EndUserMiddleware on /v1/db, /v1/storage, …) validates an
// access token's signature and expiry but not whether the user is still
// active. Access tokens are short-lived now (generateAccessToken), but a
// token issued before a suspend — or one issued before this change, up to 7
// days old — would otherwise keep working until it expires. IsBanned closes
// that: the middleware rechecks banned_at per authenticated request, so a
// suspend takes effect within banCacheTTL. (A deleted user is left to the
// existing downstream rejection, so this stays a suspension check only.)
const (
	// banCacheTTL bounds how stale a not-banned answer can be, i.e. the
	// longest a just-suspended user's token keeps working on the data
	// plane. Short, but long enough to keep the per-request lookup rare on
	// hot paths. Suspension also revokes refresh tokens, so the user can't
	// renew past the access token's own (short) expiry regardless.
	banCacheTTL = 15 * time.Second
	// banCacheMaxEntries caps per-pod memory (keyed by schema+user). On
	// overflow the cache is cleared wholesale — simple, and only costs a
	// brief burst of lookups.
	banCacheMaxEntries = 50000
)

// ttlCache is a tiny concurrency-safe bool cache with per-entry expiry.
type ttlCache struct {
	ttl    time.Duration
	max    int
	mu     sync.Mutex
	values map[string]ttlEntry
}

type ttlEntry struct {
	val bool
	exp time.Time
}

func newTTLCache(ttl time.Duration, max int) *ttlCache {
	return &ttlCache{ttl: ttl, max: max, values: make(map[string]ttlEntry)}
}

func (c *ttlCache) get(key string) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.values[key]
	if !ok || time.Now().After(e.exp) {
		return false, false
	}
	return e.val, true
}

func (c *ttlCache) set(key string, val bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.values) >= c.max {
		c.values = make(map[string]ttlEntry) // cheap bound; rebuild on demand
	}
	c.values[key] = ttlEntry{val: val, exp: time.Now().Add(c.ttl)}
}

// IsBanned reports whether userID is suspended (banned_at set) in
// schemaName, with a short cache. Satisfies auth.BanChecker so
// EndUserMiddleware can gate the data plane. A *deleted* user is not this
// check's job — it reports not-banned and lets the downstream handler /
// RLS / FK reject the request as it already does (e.g. storage claimKey →
// 401 "end user no longer exists"); only an existing-but-suspended user is
// blocked here (403).
func (s *AuthService) IsBanned(ctx context.Context, schemaName, userID string) (bool, error) {
	// Only check when we can target the project's real database. A
	// dedicated (Team) project's users table lives only on its instance, so
	// the tenant pool must already be on the ctx (sdkTenantPoolMw); if it
	// isn't yet — a surface that resolves the pool after this middleware —
	// skip rather than query the shared cluster, which has no row (created-
	// as-Team) or a stale one (upgraded from Pro). Shared-cluster projects
	// use s.pool and are always checkable. The short access-token TTL
	// bounds any skipped case. (asService falls back to s.pool when no
	// tenant pool is stashed, which is exactly the wrong pool for Team.)
	pc, _ := auth.ProjectFromContext(ctx)
	dedicated := (pc != nil && pc.HasDedicatedDB) || query.HasDedicatedDBFromContext(ctx)
	if dedicated && query.TenantPoolFromContext(ctx) == nil {
		return false, nil
	}

	key := schemaName + "\x00" + userID
	if v, ok := s.banCache.get(key); ok {
		return v, nil
	}

	var banned bool
	q := fmt.Sprintf(
		`SELECT banned_at IS NOT NULL FROM %s.users WHERE id = $1::uuid`,
		quoteIdent(schemaName),
	)
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, userID).Scan(&banned)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Deleted user: not "suspended". Leave it to the existing
		// downstream handling (claimKey/RLS/FK → 401), which the data
		// plane and its tests already rely on.
		s.banCache.set(key, false)
		return false, nil
	}
	if err != nil {
		return false, err // caller decides fail-open/closed; don't cache
	}
	s.banCache.set(key, banned)
	return banned, nil
}
