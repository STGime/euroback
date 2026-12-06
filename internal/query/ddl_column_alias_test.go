package query

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestBuildCreateTableSQL_Constraints covers the PRIMARY KEY / UNIQUE
// emission rules: a sole-column PK suppresses a redundant UNIQUE on the
// same column, a composite-PK member still gets its own UNIQUE, and UNIQUE
// constraints are emitted without an explicit (truncation-prone) name.
func TestBuildCreateTableSQL_Constraints(t *testing.T) {
	t.Run("sole-PK column marked unique: no redundant UNIQUE", func(t *testing.T) {
		sql := buildCreateTableSQL("app", "t", []ColumnDefinition{
			{Name: "id", Type: "uuid", IsPrimaryKey: true, IsUnique: true},
			{Name: "body", Type: "text"},
		})
		if !strings.Contains(sql, `PRIMARY KEY ("id")`) {
			t.Errorf("missing PRIMARY KEY:\n%s", sql)
		}
		if strings.Contains(sql, "UNIQUE") {
			t.Errorf("sole-PK column should not also get a UNIQUE:\n%s", sql)
		}
	})

	t.Run("non-PK unique column: UNIQUE emitted, unnamed", func(t *testing.T) {
		sql := buildCreateTableSQL("app", "t", []ColumnDefinition{
			{Name: "id", Type: "uuid", IsPrimaryKey: true},
			{Name: "slug", Type: "text", IsUnique: true},
		})
		if !strings.Contains(sql, `UNIQUE ("slug")`) {
			t.Errorf("expected UNIQUE on slug:\n%s", sql)
		}
		// No explicit constraint name (avoids 63-byte truncation collisions).
		if strings.Contains(sql, "CONSTRAINT") {
			t.Errorf("UNIQUE should be unnamed:\n%s", sql)
		}
	})

	t.Run("composite PK member marked unique: UNIQUE kept", func(t *testing.T) {
		sql := buildCreateTableSQL("app", "t", []ColumnDefinition{
			{Name: "a", Type: "integer", IsPrimaryKey: true, IsUnique: true},
			{Name: "b", Type: "integer", IsPrimaryKey: true},
		})
		if !strings.Contains(sql, `PRIMARY KEY ("a", "b")`) {
			t.Errorf("expected composite PK:\n%s", sql)
		}
		// a is only part of the composite PK, so its own UNIQUE is not
		// redundant and must be kept.
		if !strings.Contains(sql, `UNIQUE ("a")`) {
			t.Errorf("composite-PK member should keep its UNIQUE:\n%s", sql)
		}
	})

	t.Run("long names: two unique columns don't collide on a name", func(t *testing.T) {
		long := strings.Repeat("a", 60)
		sql := buildCreateTableSQL("app", "tbl_"+long, []ColumnDefinition{
			{Name: "col_" + long + "_x", Type: "text", IsUnique: true},
			{Name: "col_" + long + "_y", Type: "text", IsUnique: true},
		})
		// Unnamed UNIQUE constraints carry no explicit identifier, so there
		// is nothing to truncate or collide.
		if strings.Contains(sql, "CONSTRAINT") {
			t.Errorf("expected unnamed UNIQUE constraints:\n%s", sql)
		}
		if strings.Count(sql, "UNIQUE (") != 2 {
			t.Errorf("expected two UNIQUE constraints:\n%s", sql)
		}
	})
}

// TestColumnDefinitionUnmarshalAliases pins the client↔server field-name
// contract: the server must accept the SDK/CLI spellings `primary_key` /
// `unique` as well as the canonical `is_primary_key` / `is_unique`.
// Regression guard for the silent-drop bug where SDK/CLI-created tables
// came out with no PRIMARY KEY or UNIQUE constraint.
func TestColumnDefinitionUnmarshalAliases(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantPK   bool
		wantUniq bool
	}{
		{"canonical", `{"name":"id","type":"uuid","is_primary_key":true,"is_unique":true}`, true, true},
		{"sdk_cli_aliases", `{"name":"id","type":"uuid","primary_key":true,"unique":true}`, true, true},
		{"alias_pk_only", `{"name":"id","type":"uuid","primary_key":true}`, true, false},
		{"alias_unique_only", `{"name":"email","type":"text","unique":true}`, false, true},
		{"neither", `{"name":"body","type":"text"}`, false, false},
		{"canonical_false_alias_true", `{"name":"id","type":"uuid","is_primary_key":false,"primary_key":true}`, true, false},
		{"both_false", `{"name":"id","type":"uuid","is_primary_key":false,"primary_key":false}`, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var col ColumnDefinition
			if err := json.Unmarshal([]byte(tc.in), &col); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if col.IsPrimaryKey != tc.wantPK {
				t.Errorf("IsPrimaryKey = %v, want %v", col.IsPrimaryKey, tc.wantPK)
			}
			if col.IsUnique != tc.wantUniq {
				t.Errorf("IsUnique = %v, want %v", col.IsUnique, tc.wantUniq)
			}
		})
	}
}

// TestCreateTableRequestColumnAliases checks the aliases survive decoding
// of the real request body (columns nested in CreateTableRequest).
func TestCreateTableRequestColumnAliases(t *testing.T) {
	body := `{"name":"posts","columns":[
		{"name":"id","type":"uuid","primary_key":true},
		{"name":"slug","type":"text","unique":true}
	]}`
	var req CreateTableRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if len(req.Columns) != 2 {
		t.Fatalf("got %d columns, want 2", len(req.Columns))
	}
	if !req.Columns[0].IsPrimaryKey {
		t.Error("id column: primary_key alias not applied")
	}
	if !req.Columns[1].IsUnique {
		t.Error("slug column: unique alias not applied")
	}
}
