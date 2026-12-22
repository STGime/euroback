package cli

import (
	"strings"
	"testing"
)

func TestMigrateTarget_PasswordNotInArgs(t *testing.T) {
	cases := []struct {
		in, wantURL, wantPW string
	}{
		{"postgres://mig:s3cr%40t@db.example:5432/app?sslmode=require", "postgres://mig@db.example:5432/app?sslmode=require", "s3cr@t"},
		{"postgres://mig@db.example/app?password=qp&sslmode=disable", "postgres://mig@db.example/app?sslmode=disable", "qp"},
		{"postgres://mig@db.example/app", "postgres://mig@db.example/app", ""},
		// No host in the authority: host in the query, or a Unix socket.
		{"postgres://mig:pw@/app?host=localhost&port=5432", "postgres://mig@/app?host=localhost&port=5432", "pw"},
		{"postgres:///app?host=/var/run/postgresql", "postgres:///app?host=/var/run/postgresql", ""},
		{"postgres://mig:pw@[::1]:5432/app", "postgres://mig@[::1]:5432/app", "pw"},
		// An empty password stays as given: nothing to hide.
		{"postgres://mig:@db.example/app", "postgres://mig:@db.example/app", ""},
	}
	for _, c := range cases {
		tg, err := newMigrateTarget(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if tg.url != c.wantURL || tg.password != c.wantPW {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.in, tg.url, tg.password, c.wantURL, c.wantPW)
		}
		all := strings.Join(tg.args("up"), " ") + " " + tg.display("up")
		if c.wantPW != "" && strings.Contains(all, c.wantPW) {
			t.Errorf("%s: password in args or display: %s", c.in, all)
		}
		hasEnv := false
		for _, e := range tg.env() {
			if e == "PGPASSWORD="+c.wantPW {
				hasEnv = true
			}
		}
		if c.wantPW != "" && !hasEnv {
			t.Errorf("%s: PGPASSWORD not in the child environment", c.in)
		}
	}
	if _, err := newMigrateTarget("host=db user=mig"); err == nil {
		t.Error("a non-URL setting was accepted")
	}
}

func TestMigrateTarget_DisplayAndEnv(t *testing.T) {
	t.Setenv("PGPASSWORD", "from-shell")
	tg, err := newMigrateTarget("postgres://mig:url-pw@db.example/app")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := tg.display("up"), "PGPASSWORD=*** migrate -path ./migrations -database postgres://mig@db.example/app up"; got != want {
		t.Errorf("display = %q, want %q", got, want)
	}
	// The URL's password must win over one already in the environment:
	// os/exec keeps the last of duplicate keys.
	last := ""
	for _, e := range tg.env() {
		if strings.HasPrefix(e, "PGPASSWORD=") {
			last = e
		}
	}
	if last != "PGPASSWORD=url-pw" {
		t.Errorf("last PGPASSWORD entry = %q", last)
	}
}
