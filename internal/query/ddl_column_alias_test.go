package query

import (
	"encoding/json"
	"testing"
)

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
