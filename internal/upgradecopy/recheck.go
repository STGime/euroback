package upgradecopy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrSourceChanged: a table on the shared cluster no longer matches what
// Copy copied. Something wrote to the project after the copy's snapshot
// (a request that began before the freeze and finished late); cutting
// over would lose it.
var ErrSourceChanged = errors.New("upgradecopy: the project changed on the shared cluster after the copy")

// SourceUnchanged reads every table of the project's schema on the shared
// cluster again (row count and checksum, as Copy computed them in its
// snapshot) and compares it with res. Run it after Copy, inside the
// freeze, right before cutover. Nothing is changed: tables with FORCE
// ROW LEVEL SECURITY are read in a savepoint that is rolled back, as Copy
// does. res from an earlier attempt (nil) can't be checked: the caller
// must copy again.
func SourceUnchanged(ctx context.Context, src Source, projectID string, res *Result) error {
	if res == nil {
		return errors.New("upgradecopy: no copy result to check against")
	}
	conn, err := src.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("upgradecopy: recheck: %w", err)
	}
	defer conn.Release()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return fmt.Errorf("upgradecopy: recheck: begin: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	for _, s := range []string{
		"SET LOCAL search_path = pg_catalog, pg_temp",
		"SET LOCAL row_security = off",
		"SET LOCAL restrict_nonsystem_relation_kind = 'view, foreign-table'",
		"SET LOCAL statement_timeout = '10min'",
	} {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("upgradecopy: recheck: %w", err)
		}
	}
	if err := applySettings(ctx, tx); err != nil {
		return fmt.Errorf("upgradecopy: recheck: %w", err)
	}
	plan, err := readSource(ctx, tx, res.Schema, projectID)
	if err != nil {
		return err
	}
	copied := make(map[string]TableResult, len(res.Tables))
	for _, t := range res.Tables {
		copied[t.Table] = t
	}
	var changed []string
	seen := map[string]bool{}
	for _, t := range plan.tables {
		seen[t.name] = true
		h, err := recheckTable(ctx, tx, res.Schema, t)
		if err != nil {
			return fmt.Errorf("upgradecopy: recheck %s: %w", t.name, err)
		}
		c, ok := copied[t.name]
		switch {
		case !ok:
			changed = append(changed, t.name+" (new)")
		case c.Rows != h.rows || c.Checksum != h.sum:
			changed = append(changed, fmt.Sprintf("%s (%d rows copied, %d now)", t.name, c.Rows, h.rows))
		}
	}
	for name := range copied {
		if !seen[name] {
			changed = append(changed, name+" (gone)")
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf("%w: %s", ErrSourceChanged, strings.Join(changed, ", "))
	}
	return nil
}

func recheckTable(ctx context.Context, tx pgx.Tx, schema string, t sourceTable) (tableHash, error) {
	if !t.forced {
		return readHash(ctx, tx, schema, t.name, t.columns)
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return tableHash{}, err
	}
	defer sp.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	for _, s := range []string{
		"SET LOCAL lock_timeout = '5s'",
		"ALTER TABLE " + qualified(schema, t.name) + " NO FORCE ROW LEVEL SECURITY",
	} {
		if _, err := sp.Exec(ctx, s); err != nil {
			return tableHash{}, err
		}
	}
	return readHash(ctx, sp, schema, t.name, t.columns)
}
