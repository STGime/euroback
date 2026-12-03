package tenant

import (
	"context"
	"testing"

	"github.com/eurobase/euroback/internal/auth"
)

// A value that isn't a project id (a slug passed where the id belongs)
// means "no such project" — answered before any database lookup, so not a
// database error (500).
func TestCallerProjectRole_NotAnID(t *testing.T) {
	c := &auth.Claims{}
	c.Subject = "00000000-0000-0000-0000-000000000001"
	for _, id := range []string{"pgcrypto-probe", "", "1; DROP TABLE x", "urn:uuid:0fbf634b-6ab0-45d3-ac05-4bb65adcc2e7", "{0fbf634b-6ab0-45d3-ac05-4bb65adcc2e7}"} {
		role, err := CallerProjectRole(context.Background(), nil, nil, c, id)
		if err != nil || role != "" {
			t.Fatalf("%q: got role %q, err %v; want \"\", nil", id, role, err)
		}
	}
}
