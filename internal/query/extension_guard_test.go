package query

import (
	"errors"
	"testing"
)

func TestValidateNoExtensionStatements(t *testing.T) {
	refused := []string{
		"CREATE EXTENSION vector",
		"create extension if not exists \"uuid-ossp\"",
		"DROP EXTENSION pgcrypto CASCADE",
		"drop extension if exists citext",
		"ALTER EXTENSION vector UPDATE",
		"COMMENT ON EXTENSION vector IS 'x'",
		"/* hi */ CREATE /* x */ EXTENSION hstore",
	}
	for _, sql := range refused {
		err := ValidateNoExtensionStatements(sql)
		var re *RefusedError
		if !errors.As(err, &re) {
			t.Errorf("%q: want a refusal, got %v", sql, err)
		}
	}
	allowed := []string{
		"SELECT 1",
		"SELECT 'CREATE EXTENSION vector'",
		"INSERT INTO notes (extension) VALUES ('drop extension')",
		"UPDATE files SET extension = 'pdf'",
		"CREATE TABLE extension (id int)",
		"SELECT * FROM extension",
	}
	for _, sql := range allowed {
		if err := ValidateNoExtensionStatements(sql); err != nil {
			t.Errorf("%q: want allowed, got %v", sql, err)
		}
	}
}
