package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// ExtensionChangeRefusal is the message for a project transaction that
// changed the database's extensions.
const ExtensionChangeRefusal = "extensions are managed by the platform: they belong to the whole database, " +
	"not to your project, so project code can't create, change or remove them. Contact support if you need one: added extensions are available to every project"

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
	// Deferred constraint triggers would otherwise run at COMMIT, after
	// this check: fire them now (the outcome is the same, an error just
	// surfaces here instead of at commit).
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
	// The fingerprint is database-wide: a change committed elsewhere while
	// fn ran (platform maintenance) also moves it. A transaction that has
	// no xid wrote nothing, so it can't have made the change.
	var wrote bool
	if err := tx.QueryRow(ctx, "SELECT pg_catalog.pg_current_xact_id_if_assigned() IS NOT NULL").Scan(&wrote); err != nil {
		return fmt.Errorf("extension check: %w", err)
	}
	if !wrote {
		return nil
	}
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
		`SELECT pg_catalog.has_function_privilege(pg_catalog.to_regprocedure('public.extension_fingerprint()'), 'EXECUTE')`,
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
