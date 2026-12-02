package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ExtensionChangeRefusal is the message for a project transaction that
// changed the database's extensions.
const ExtensionChangeRefusal = "extensions are managed by the platform: they belong to the whole database, " +
	"not to your project, so project code can't create, change or remove them. On Pro, contact support and we enable the one you need for your project"

// ErrExtensionsChanged is returned when fn changed the database's
// extensions; the caller's transaction must be rolled back.
var ErrExtensionsChanged = errors.New(ExtensionChangeRefusal)

// WithExtensionCheck runs fn inside tx and returns ErrExtensionsChanged
// when fn changed the database's extensions (public.extension_fingerprint,
// 000169): on the shared cluster extensions are database-wide, and project
// code (triggers, RLS policy functions, RPC bodies, cron SQL, foreign-key
// actions into project tables) runs inside these transactions. fn's own
// error is returned unchanged.
//
// cacheKey names the session's role (e.g. "func:<schema>"): whether that
// role may call the fingerprint function is remembered for a while, so a
// request normally costs one query before fn and one after. Where it
// can't — a dedicated (Team) database has no such function, or a brand-new
// project's role isn't granted yet — the check is skipped.
func WithExtensionCheck(ctx context.Context, tx pgx.Tx, cacheKey string, fn func() error) error {
	ok, err := canReadExtensionFingerprint(ctx, tx, cacheKey)
	if err != nil {
		return err
	}
	if !ok {
		return fn()
	}
	before, err := readExtensionFingerprint(ctx, tx, cacheKey)
	if err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	// A transaction without an xid wrote nothing: it can't have changed an
	// extension and has no deferred trigger events. Most requests are reads.
	var wrote bool
	if err := tx.QueryRow(ctx, "SELECT pg_catalog.pg_current_xact_id_if_assigned() IS NOT NULL").Scan(&wrote); err != nil {
		return fmt.Errorf("extension check: %w", err)
	}
	if !wrote {
		return nil
	}
	// Deferred constraint triggers would otherwise run at COMMIT, after
	// this check: fire them now (the outcome is the same, an error just
	// surfaces here instead of at commit). A trigger that defers new work
	// again from there still runs at COMMIT: a known residual; the
	// database's own ownership rules remain the boundary.
	if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return err
	}
	after, err := readExtensionFingerprint(ctx, tx, cacheKey)
	if err != nil {
		return err
	}
	if after == before {
		return nil
	}
	// The fingerprint is database-wide: a platform change committed while
	// fn ran also moves it. Rare; the request is refused and can be retried.
	return ErrExtensionsChanged
}

func readExtensionFingerprint(ctx context.Context, tx pgx.Tx, cacheKey string) (string, error) {
	var fp string
	if err := tx.QueryRow(ctx, "SELECT public.extension_fingerprint()").Scan(&fp); err != nil {
		// The function or grant went away since it was cached (a rollback
		// of 000169, a revoke): probe again next time rather than fail
		// every request until the cache entry expires.
		fingerprintAccessCache.Delete(cacheKey)
		return "", fmt.Errorf("extension check: %w", err)
	}
	return fp, nil
}

type fingerprintAccess struct {
	ok    bool
	until time.Time
}

var (
	fingerprintAccessCache sync.Map // cacheKey → fingerprintAccess
	fingerprintAccessTTL   = 5 * time.Minute
	fingerprintMissTTL     = time.Minute
)

// canReadExtensionFingerprint reports whether the session's role can call
// public.extension_fingerprint(). The probe can't fail the transaction:
// to_regprocedure gives NULL for a missing function and
// has_function_privilege(NULL, …) is NULL.
func canReadExtensionFingerprint(ctx context.Context, tx pgx.Tx, cacheKey string) (bool, error) {
	if v, found := fingerprintAccessCache.Load(cacheKey); found {
		if a := v.(fingerprintAccess); time.Now().Before(a.until) {
			return a.ok, nil
		}
	}
	var ok *bool
	if err := tx.QueryRow(ctx,
		// EXECUTE alone isn't enough: calling public.x also needs USAGE on
		// the schema, or the call would fail instead of being skipped.
		`SELECT pg_catalog.has_function_privilege(pg_catalog.to_regprocedure('public.extension_fingerprint()'), 'EXECUTE')
		        AND pg_catalog.has_schema_privilege('public', 'USAGE')`,
	).Scan(&ok); err != nil {
		return false, fmt.Errorf("extension check: %w", err)
	}
	a := fingerprintAccess{ok: ok != nil && *ok, until: time.Now().Add(fingerprintAccessTTL)}
	if !a.ok {
		a.until = time.Now().Add(fingerprintMissTTL)
		if ok != nil {
			// The function exists but this role can't run it: a shared-cluster
			// role the login keeper hasn't granted yet.
			slog.Warn("extension check skipped: role can't execute public.extension_fingerprint()", "key", cacheKey)
		}
	}
	fingerprintAccessCache.Store(cacheKey, a)
	return a.ok, nil
}

// RunAsServiceChecked is RunAsService with fn under WithExtensionCheck, for
// service-role transactions that can run project code: foreign-key actions
// on project tables (deleting or updating an app user, deleting a storage
// object) fire the project's triggers, and reading project tables runs
// their RLS policy functions. cacheKey is per project schema ("svc:<schema>").
func RunAsServiceChecked(ctx context.Context, pool *pgxpool.Pool, cacheKey string, fn func(context.Context, pgx.Tx) error) error {
	return RunAsService(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return WithExtensionCheck(ctx, tx, cacheKey, func() error { return fn(ctx, tx) })
	})
}

// RunAsAuthServiceChecked is RunAsAuthService with fn under
// WithExtensionCheck (see RunAsServiceChecked).
func RunAsAuthServiceChecked(ctx context.Context, pool *pgxpool.Pool, cacheKey string, fn func(context.Context, pgx.Tx) error) error {
	return RunAsAuthService(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return WithExtensionCheck(ctx, tx, cacheKey, func() error { return fn(ctx, tx) })
	})
}
