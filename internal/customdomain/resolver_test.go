package customdomain

import "testing"

func TestResolverIsVerified(t *testing.T) {
	var nilR *VerifiedHostCache
	if nilR.IsVerified("api.example.com") {
		t.Error("nil resolver must report not-verified (safe default)")
	}

	r := NewVerifiedHostCache(nil) // no pool needed; we drive the set directly
	if r.IsVerified("api.example.com") {
		t.Error("fresh resolver has an empty set; nothing is verified")
	}

	set := map[string]struct{}{
		"api.example.com": {},
		"db.customer.io":  {},
	}
	r.set.Store(&set)

	if !r.IsVerified("api.example.com") {
		t.Error("expected api.example.com to be verified")
	}
	if !r.IsVerified("db.customer.io") {
		t.Error("expected db.customer.io to be verified")
	}
	if r.IsVerified("other.example.com") {
		t.Error("a host not in the set must not be verified")
	}
	// The middleware lowercases before the lookup, and refresh stores the
	// (already-lowercased) stored hostnames; a mixed-case probe must miss.
	if r.IsVerified("API.example.com") {
		t.Error("lookup is exact; the caller is responsible for lowercasing")
	}
}
