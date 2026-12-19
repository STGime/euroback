package dbprovider

import (
	"strings"
	"testing"

	"github.com/eurobase/euroback/internal/query"
)

// readonlySearchPath must stay what every other tenant path uses.
func TestReadonlySearchPath_MatchesTenantSearchPath(t *testing.T) {
	for _, s := range []string{"tenant_bc122934_6ea6_4dc3_97b6_278fd90add6c", `odd"name`} {
		if got, want := readonlySearchPath(s), query.TenantSearchPath(s, true); got != want {
			t.Errorf("readonlySearchPath(%q) = %q, want %q", s, got, want)
		}
	}
}

// New instances get the same is_service_role() the worker puts on old ones.
func TestDedicatedBootstrapSQL_IsServiceRoleMatches(t *testing.T) {
	if !strings.Contains(dedicatedBootstrapSQL, isServiceRoleSQL+";") {
		t.Fatalf("dedicated_bootstrap.sql must define public.is_service_role() exactly as isServiceRoleSQL:\n%s", isServiceRoleSQL)
	}
}
