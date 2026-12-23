package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type stubBanChecker struct {
	banned bool
	err    error
}

func (s stubBanChecker) IsBanned(ctx context.Context, schemaName, userID string) (bool, error) {
	return s.banned, s.err
}

// TestEndUserMiddleware_BanCheck pins the data-plane suspension recheck:
// a valid token for a banned user is 403'd, a healthy user passes, a checker
// error fails open, and a nil checker preserves the old behaviour.
func TestEndUserMiddleware_BanCheck(t *testing.T) {
	tok, err := SignEndUserToken(testClaims(time.Now().Add(time.Hour)), testSecretA, "proj-a")
	if err != nil {
		t.Fatal(err)
	}

	run := func(checker BanChecker, withChecker bool) (int, bool) {
		r := httptest.NewRequest(http.MethodGet, "/v1/db/t", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		pc := &ProjectContext{ProjectID: "proj-a", SchemaName: "tenant_x", JWTSecret: testSecretA}
		r = r.WithContext(ContextWithProject(r.Context(), pc))

		mw := NewEndUserMiddleware()
		if withChecker {
			mw = mw.WithBanChecker(checker)
		}
		passed := false
		rr := httptest.NewRecorder()
		mw.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			passed = true
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rr, r)
		return rr.Code, passed
	}

	if code, passed := run(stubBanChecker{banned: true}, true); code != http.StatusForbidden || passed {
		t.Errorf("banned user: got code=%d passed=%v, want 403 and not passed", code, passed)
	}
	if code, passed := run(stubBanChecker{banned: false}, true); code != http.StatusOK || !passed {
		t.Errorf("active user: got code=%d passed=%v, want 200 and passed", code, passed)
	}
	if code, passed := run(stubBanChecker{err: errors.New("db down")}, true); code != http.StatusOK || !passed {
		t.Errorf("checker error must fail open: got code=%d passed=%v, want 200 and passed", code, passed)
	}
	if code, passed := run(nil, false); code != http.StatusOK || !passed {
		t.Errorf("nil checker (back-compat): got code=%d passed=%v, want 200 and passed", code, passed)
	}
}
