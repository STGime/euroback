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

// An ExtensionCheck guards project code in a transaction: StartExtensionCheck
// reads public.extension_fingerprint() (000169) before the project code runs,
// Finish reads it again after and returns ErrExtensionsChanged when it moved.
// On the shared cluster extensions are database-wide, and project code
// (triggers, RLS policy functions, RPC bodies, cron SQL, foreign-key actions
// into project tables) runs inside these transactions.
//
// Cost: Start sends its read together with the caller's own setup SQL (one
// round trip), Finish is one round trip. Whether the session's role may call
// the fingerprint function is remembered per cacheKey (e.g. "func:<schema>")
// and the database the transaction is connected to (host, port, database),
// for a while: a project moved to a database of its own keeps its schema
// name, and the shared cluster's answer must not be reused there. Where it can't — a dedicated (Team) database has no such
// function, or a brand-new project's role isn't granted yet — the check is
// skipped.
type ExtensionCheck struct {
	key    string
	before string
	active bool
}

const (
	fingerprintSQL = "SELECT public.extension_fingerprint()"
	// SET CONSTRAINTS first: deferred constraint triggers would otherwise run
	// at COMMIT, after the check (one that defers new work again from there
	// still runs at COMMIT: a known residual; the database's own ownership
	// rules remain the boundary). Without an xid the transaction wrote
	// nothing, so it changed no extension: the fingerprint isn't read then.
	finishSQL = "SET CONSTRAINTS ALL IMMEDIATE; " +
		"SELECT CASE WHEN pg_catalog.pg_current_xact_id_if_assigned() IS NULL THEN NULL " +
		"ELSE public.extension_fingerprint() END"
)

// StartExtensionCheck runs prelude — constant, parameter-free SQL the caller
// sends at this point anyway (statements separated by ";"), or "" — and, when
// the session's role can read it, the extension fingerprint, in one
// simple-protocol round trip. prelude must never contain caller input other
// than quoted identifiers.
func StartExtensionCheck(ctx context.Context, tx pgx.Tx, cacheKey, prelude string) (*ExtensionCheck, error) {
	cacheKey = fingerprintCacheKey(tx, cacheKey)
	c := &ExtensionCheck{key: cacheKey}
	ok, err := canReadExtensionFingerprint(ctx, tx, cacheKey)
	if err != nil {
		return nil, err
	}
	if !ok {
		if prelude != "" {
			if _, err := simpleExec(ctx, tx, prelude); err != nil {
				return nil, err
			}
		}
		return c, nil
	}
	sql := fingerprintSQL
	if prelude != "" {
		sql = prelude + "; " + fingerprintSQL
	}
	fp, err := simpleExec(ctx, tx, sql)
	if err != nil || fp == nil {
		// The function or grant went away since it was cached (a rollback
		// of 000169, a revoke): probe again next time rather than fail
		// every request until the cache entry expires.
		fingerprintAccessCache.Delete(cacheKey)
		if err == nil {
			err = errors.New("no fingerprint returned")
		}
		return nil, fmt.Errorf("extension check: %w", err)
	}
	c.before, c.active = *fp, true
	return c, nil
}

// Finish returns ErrExtensionsChanged when the database's extensions changed
// since StartExtensionCheck; the caller's transaction must be rolled back.
// An error from a deferred trigger is returned unchanged.
func (c *ExtensionCheck) Finish(ctx context.Context, tx pgx.Tx) error {
	if c == nil || !c.active {
		return nil
	}
	after, err := simpleExec(ctx, tx, finishSQL)
	if err != nil {
		// Could be the fingerprint call (function or grant gone): probe
		// again next time. A deferred trigger's own error passes through.
		fingerprintAccessCache.Delete(c.key)
		return err
	}
	if after == nil || *after == c.before {
		return nil
	}
	// The fingerprint is database-wide: a platform change committed while
	// the project code ran also moves it. Rare; the request is refused and
	// can be retried.
	return ErrExtensionsChanged
}

// WithExtensionCheck runs fn under an ExtensionCheck with no setup SQL to
// send along (two round trips). fn's own error is returned unchanged.
func WithExtensionCheck(ctx context.Context, tx pgx.Tx, cacheKey string, fn func() error) error {
	c, err := StartExtensionCheck(ctx, tx, cacheKey, "")
	if err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return c.Finish(ctx, tx)
}

// simpleExec runs constant SQL (possibly several statements) over the simple
// protocol, in one round trip, and returns the first column of the first row
// of the last SELECT (nil when there is none, it returned no rows, or the
// value is NULL). A SELECT is recognised by its command tag: pgconn fills
// FieldDescriptions only while reading rows. The first error stops the rest, as the server does.
func simpleExec(ctx context.Context, tx pgx.Tx, sql string) (*string, error) {
	results, err := tx.Conn().PgConn().Exec(ctx, sql).ReadAll()
	if err != nil {
		return nil, err
	}
	var out *string
	for _, r := range results {
		if r.Err != nil {
			return nil, r.Err
		}
		if !r.CommandTag.Select() {
			continue
		}
		out = nil
		if len(r.Rows) > 0 && len(r.Rows[0]) > 0 && r.Rows[0][0] != nil {
			v := string(r.Rows[0][0])
			out = &v
		}
	}
	return out, nil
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

// fingerprintCacheKey adds the database tx is connected to (from the
// connection's config, no round trip) to cacheKey.
func fingerprintCacheKey(tx pgx.Tx, cacheKey string) string {
	conn := tx.Conn()
	if conn == nil {
		return cacheKey
	}
	cfg := conn.Config()
	return fmt.Sprintf("%s@%s:%d/%s", cacheKey, cfg.Host, cfg.Port, cfg.Database)
}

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
