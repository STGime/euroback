package enduser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A revoke that fails must not be answered "ok": the refresh token would
// stay valid while the app believes the user signed out.
func TestHandleSignOut_FailedRevokeIs500(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://u:p@127.0.0.1:1/db?connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	h := HandleSignOut(NewAuthService(pool))
	req := httptest.NewRequest("POST", "/v1/auth/signout", strings.NewReader(`{"refresh_token":"rt"}`))
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()
	req = req.WithContext(auth.ContextWithProject(ctx, &auth.ProjectContext{ProjectID: "p", SchemaName: "tenant_s"}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body %s)", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %q", rec.Body.String())
	}
	if body["error"] == "" || body["status"] == "ok" {
		t.Fatalf("body = %v, want an error and no status ok", body)
	}
}
