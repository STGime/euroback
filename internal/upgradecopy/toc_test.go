package upgradecopy

import (
	"strings"
	"testing"
)

func TestFilterTOC(t *testing.T) {
	const s = "tenant_0a1b2c3d_0000_4000_8000_000000000001"
	list := strings.Join([]string{
		";",
		"; Archive created at 2026-12-14",
		"6; 2615 16400 SCHEMA - " + s + " ",
		"7; 0 0 COMMENT - SCHEMA " + s + " ",
		"230; 1255 16450 FUNCTION " + s + " auth_uid() ",
		"231; 1255 16451 FUNCTION " + s + " auth_role() ",
		"232; 1255 16452 FUNCTION " + s + " auth_email() ",
		"233; 1255 16453 FUNCTION " + s + " auth_uid_for(uuid) ",
		"234; 1255 16454 FUNCTION " + s + " count_items() ",
		"240; 1259 16460 TABLE " + s + " items ",
		"241; 0 0 COMMENT " + s + " TABLE items ",
		"300; 2606 16470 CONSTRAINT " + s + " items items_pkey ",
		"310; 3256 16480 POLICY " + s + " items own ",
	}, "\n")
	kept, dropped := filterTOC(list, s)
	if len(dropped) != 5 {
		t.Fatalf("dropped %d entries, want 5: %q", len(dropped), dropped)
	}
	for _, want := range []string{"auth_uid_for(uuid)", "count_items()", "TABLE " + s + " items", "COMMENT " + s + " TABLE items", "items_pkey", "POLICY " + s + " items own"} {
		if !strings.Contains(kept, want) {
			t.Errorf("kept list lost %q", want)
		}
	}
	for _, gone := range []string{"SCHEMA - " + s, "COMMENT - SCHEMA", "auth_uid() ", "auth_role()", "auth_email()"} {
		if strings.Contains(kept, gone) {
			t.Errorf("kept list still has %q", gone)
		}
	}
	// Another schema's entries are never touched.
	other := "6; 2615 16400 SCHEMA - tenant_x \n230; 1255 1 FUNCTION tenant_x auth_uid() "
	if _, d := filterTOC(other, s); len(d) != 0 {
		t.Errorf("dropped another schema's entries: %q", d)
	}
}

func TestSchemaFor(t *testing.T) {
	got := SchemaFor("0A1B2C3D-0000-4000-8000-000000000001")
	if got != "tenant_0a1b2c3d_0000_4000_8000_000000000001" || !schemaNameRE.MatchString(got) {
		t.Fatalf("SchemaFor = %q", got)
	}
	for _, bad := range []string{"tenant_x", "public", `tenant_0a1b2c3d_0000_4000_8000_00000000000"`} {
		if schemaNameRE.MatchString(bad) {
			t.Errorf("schemaNameRE accepts %q", bad)
		}
	}
}

func TestAllowedDependency(t *testing.T) {
	cases := []struct {
		ns, ext, proname string
		want             bool
	}{
		{"ext_pgcrypto", "", "digest", true},
		{"public", "pgcrypto", "digest", true},
		{"public", "uuid-ossp", "uuid_generate_v4", true},
		{"public", "", "current_end_user_id", true},
		{"public", "", "is_service_role", true},
		{"public", "", "my_helper", false},
		{"public", "pgtap", "ok", false},
		{"public", "citext", "", false},
		{"tenant_other", "", "f", false},
	}
	for _, c := range cases {
		if got := allowedDependency(c.ns, c.ext, c.proname); got != c.want {
			t.Errorf("allowedDependency(%q, %q, %q) = %t, want %t", c.ns, c.ext, c.proname, got, c.want)
		}
	}
}

func TestDiff(t *testing.T) {
	a, b := diff([]string{"x", "y", "y", "z"}, []string{"y", "z", "w"})
	if strings.Join(a, ",") != "x,y" || strings.Join(b, ",") != "w" {
		t.Fatalf("diff = %v, %v", a, b)
	}
}
