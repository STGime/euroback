package cli

import "testing"

func TestParseColumnSpec(t *testing.T) {
	cases := []struct {
		spec string
		want columnDef
	}{
		{"id:uuid:pk", columnDef{Name: "id", Type: "uuid", PrimaryKey: true}},
		{"slug:text:unique", columnDef{Name: "slug", Type: "text", Unique: true}},
		{"slug:text:uniq", columnDef{Name: "slug", Type: "text", Unique: true}},
		{"note:text:null", columnDef{Name: "note", Type: "text", Nullable: true}},
		{"id:uuid:pk:unique", columnDef{Name: "id", Type: "uuid", PrimaryKey: true, Unique: true}},
		{"created_at:timestamptz:default=now()", columnDef{Name: "created_at", Type: "timestamptz", Default: "now()"}},
	}
	for _, tc := range cases {
		got, err := parseColumnSpec(tc.spec)
		if err != nil {
			t.Errorf("parseColumnSpec(%q) error: %v", tc.spec, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseColumnSpec(%q) = %+v, want %+v", tc.spec, got, tc.want)
		}
	}

	if _, err := parseColumnSpec("bad:text:nope"); err == nil {
		t.Error("expected error for unknown modifier")
	}
	if _, err := parseColumnSpec("noType"); err == nil {
		t.Error("expected error for missing type")
	}
}
