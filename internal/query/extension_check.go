package query

import (
	"context"
	"errors"

	"github.com/eurobase/euroback/internal/db"
	"github.com/jackc/pgx/v5"
)

// ExtensionChangeRefusal is the message for a project transaction that
// changed the database's extensions (see db.WithExtensionCheck).
const ExtensionChangeRefusal = db.ExtensionChangeRefusal

// WithExtensionCheck is db.WithExtensionCheck with the refusal reported as
// a RefusedError (logged as "refused", answered as a client error).
func WithExtensionCheck(ctx context.Context, tx pgx.Tx, cacheKey string, fn func() error) error {
	err := db.WithExtensionCheck(ctx, tx, cacheKey, fn)
	if errors.Is(err, db.ErrExtensionsChanged) {
		return refused(err)
	}
	return err
}
