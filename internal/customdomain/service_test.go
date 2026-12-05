package customdomain

import (
	"errors"
	"net"
	"strings"
	"testing"
)

func TestIsDNSNotFound(t *testing.T) {
	if !isDNSNotFound(&net.DNSError{IsNotFound: true}) {
		t.Error("NXDOMAIN / no-record must count as not-found (→ not verified yet)")
	}
	if isDNSNotFound(&net.DNSError{IsTimeout: true}) {
		t.Error("a timeout is a resolver failure, not not-found (→ surfaced, status unchanged)")
	}
	if isDNSNotFound(errors.New("resolver down")) {
		t.Error("a generic resolver error must not count as not-found")
	}
}

func TestValidateHostname(t *testing.T) {
	ok := map[string]string{
		"api.example.com":              "api.example.com",
		"  API.Example.COM  ":          "api.example.com", // case + trim
		"https://api.example.com/path": "api.example.com", // scheme + path stripped
		"@db.customer.co.uk":           "db.customer.co.uk",
		"api.example.com.":             "api.example.com", // trailing dot
		"a.b.c.example.io":             "a.b.c.example.io",
	}
	for in, want := range ok {
		got, err := validateHostname(in)
		if err != nil {
			t.Errorf("validateHostname(%q) unexpected error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("validateHostname(%q) = %q, want %q", in, got, want)
		}
	}

	bad := []string{
		"",               // empty
		"nodot",          // single label
		"eurobase.app",   // reserved apex
		"x.eurobase.app", // reserved subdomain (that's a slug domain)
		"api.sub.eurobase.app",
		"has space.com",                   // space
		"-bad.example.com",                // label starts with hyphen
		"bad-.example.com",                // label ends with hyphen
		"foo@bar.com",                     // @ inside (after prefix strip it's still there)
		strings.Repeat("a", 254) + ".com", // too long
	}
	for _, in := range bad {
		if got, err := validateHostname(in); err == nil {
			t.Errorf("validateHostname(%q) = %q, want error", in, got)
		}
	}
}

func TestVerificationMatches(t *testing.T) {
	tok := "eb_verify_abc123"
	if !verificationMatches([]string{"other", "  eb_verify_abc123 ", "x"}, tok) {
		t.Error("expected match (with surrounding whitespace)")
	}
	if verificationMatches([]string{"eb_verify_different", "nope"}, tok) {
		t.Error("expected no match for a different token")
	}
	if verificationMatches(nil, tok) {
		t.Error("expected no match for empty records")
	}
	if verificationMatches([]string{""}, "") {
		// guard: an empty token must never match an empty record
		t.Error("empty token must not verify")
	}
}

func TestChallengeRecord(t *testing.T) {
	if got := challengeRecord("api.example.com"); got != "_eurobase-challenge.api.example.com" {
		t.Errorf("challengeRecord = %q", got)
	}
}

func TestNewTokenFormat(t *testing.T) {
	a, err := newToken()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newToken()
	if a == b {
		t.Error("tokens should be unique")
	}
	if !strings.HasPrefix(a, "eb_verify_") || len(a) < 30 {
		t.Errorf("unexpected token shape: %q", a)
	}
}
