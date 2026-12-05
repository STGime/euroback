package auth

import "testing"

func TestPlausibleCustomHost(t *testing.T) {
	ok := []string{
		"api.example.com",
		"db.customer.co.uk",
		"a.b.c.example.io",
		"sub.example.com",
	}
	for _, h := range ok {
		if !plausibleCustomHost(h) {
			t.Errorf("plausibleCustomHost(%q) = false, want true", h)
		}
	}

	bad := []string{
		"",             // empty
		"localhost",    // reserved
		"nodot",        // single label
		"192.168.1.10", // bare IPv4
		"::1",          // bare IPv6
		"2001:db8::1",  // bare IPv6
	}
	for _, h := range bad {
		if plausibleCustomHost(h) {
			t.Errorf("plausibleCustomHost(%q) = true, want false", h)
		}
	}
}
