package enduser

import (
	"testing"
	"time"
)

// TestGenerateAccessTokenCapsTTL pins the security-critical cap: no matter
// the session_duration, an access token lives at most accessTokenMaxTTLSeconds.
func TestGenerateAccessTokenCapsTTL(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{604800, accessTokenMaxTTLSeconds}, // 7d session → capped to 1h
		{86400, accessTokenMaxTTLSeconds},  // 24h → capped
		{3600, 3600},                       // 1h → unchanged
		{1800, 1800},                       // 30m → unchanged (already below cap)
		{0, 3600},                          // invalid → 1h fallback
	}
	for _, tc := range cases {
		_, expiresIn, err := generateAccessToken("u", "a@example.com", "p", "secret", tc.in)
		if err != nil {
			t.Fatalf("generateAccessToken(%d): %v", tc.in, err)
		}
		if expiresIn != tc.want {
			t.Errorf("generateAccessToken(%d) expiresIn = %d, want %d", tc.in, expiresIn, tc.want)
		}
	}
}

func TestTTLCache(t *testing.T) {
	c := newTTLCache(30*time.Millisecond, 3)

	if _, ok := c.get("missing"); ok {
		t.Error("missing key should not be found")
	}

	c.set("k", true)
	if v, ok := c.get("k"); !ok || !v {
		t.Errorf("after set: got (%v,%v), want (true,true)", v, ok)
	}

	time.Sleep(45 * time.Millisecond)
	if _, ok := c.get("k"); ok {
		t.Error("entry should have expired")
	}

	// Overflow wholesale-clears (bounded memory); old keys drop.
	c.set("a", true)
	c.set("b", true)
	c.set("c", true)
	c.set("d", true) // len was 3 (== max) → cleared, then d inserted
	if _, ok := c.get("a"); ok {
		t.Error("expected overflow to clear earlier entries")
	}
	if v, ok := c.get("d"); !ok || !v {
		t.Error("most recent entry should survive overflow")
	}
}
