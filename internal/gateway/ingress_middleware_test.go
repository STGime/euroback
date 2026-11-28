package gateway

import (
	"os"
	"strings"
	"testing"
)

// The client-address middleware must stay the router's first middleware
// (nothing may read forwarding headers before it decides which to
// believe), and chi's RealIP — which trusts True-Client-IP — must not
// come back.
func TestRouter_IngressRealIPFirst(t *testing.T) {
	b, err := os.ReadFile("router.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, "middleware.RealIP") {
		t.Fatal("router.go uses chi's middleware.RealIP; use clientip.IngressRealIP")
	}
	i := strings.Index(src, "r := chi.NewRouter()")
	if i < 0 {
		t.Fatal("router construction not found")
	}
	first := strings.Index(src[i:], "r.Use(")
	if first < 0 || !strings.HasPrefix(src[i+first:], "r.Use(clientip.IngressRealIP)") {
		t.Fatal("the first r.Use after chi.NewRouter() must be clientip.IngressRealIP")
	}
}
