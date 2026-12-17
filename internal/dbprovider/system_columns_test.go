package dbprovider

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// New instances get email_tokens.attempts and its index from the
// bootstrap; instances bootstrapped before get them from
// EnsureSystemColumns (the worker's per-instance pass). Phone sign-in
// (internal/sms) reads and bumps the column.
func TestRLS_DedicatedSystemColumns(t *testing.T) {
	owner, _, schema, cleanup := setupDedicatedTest(t)
	defer cleanup()
	ctx := context.Background()

	if ok, err := SystemColumnsReady(ctx, owner, schema); err != nil || !ok {
		t.Fatalf("fresh bootstrap: SystemColumnsReady = %v, %v", ok, err)
	}

	// An instance bootstrapped before the column existed.
	table := pgx.Identifier{schema, "email_tokens"}.Sanitize()
	if _, err := owner.Exec(ctx, `DROP INDEX `+pgx.Identifier{schema, "idx_email_tokens_user_type_expires"}.Sanitize()+`;
		ALTER TABLE `+table+` DROP COLUMN attempts`); err != nil {
		t.Fatal(err)
	}
	if ok, err := SystemColumnsReady(ctx, owner, schema); err != nil || ok {
		t.Fatalf("without the column: SystemColumnsReady = %v, %v", ok, err)
	}
	if err := EnsureSystemColumns(ctx, owner, schema); err != nil {
		t.Fatalf("EnsureSystemColumns: %v", err)
	}
	if err := EnsureSystemColumns(ctx, owner, schema); err != nil {
		t.Fatalf("EnsureSystemColumns again: %v", err)
	}
	if ok, err := SystemColumnsReady(ctx, owner, schema); err != nil || !ok {
		t.Fatalf("after EnsureSystemColumns: SystemColumnsReady = %v, %v", ok, err)
	}

	// The phone-code path's statements run.
	var uid string
	if err := owner.QueryRow(ctx, `INSERT INTO `+pgx.Identifier{schema, "users"}.Sanitize()+` (phone) VALUES ('+4915100000001') RETURNING id::text`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO `+table+` (user_id, token_hash, token_type, expires_at)
		VALUES ($1, 'h', 'phone_verification', now() + interval '10 minutes')`, uid); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := owner.QueryRow(ctx, `UPDATE `+table+` SET attempts = attempts + 1 WHERE user_id = $1 RETURNING attempts`, uid).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("attempts = %d, %v", attempts, err)
	}
}
