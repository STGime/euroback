package enduser

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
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

// The revoke must not follow the request's cancellation: a page that
// navigates away mid-sign-out would otherwise cancel it. With the request
// context already cancelled, the revoke still tries the database (and here
// fails to connect) instead of stopping with "context canceled".
func TestHandleSignOut_RevokeOutlivesRequest(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://u:p@127.0.0.1:1/db?connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	h := HandleSignOut(NewAuthService(pool))
	req := httptest.NewRequest("POST", "/v1/auth/signout", strings.NewReader(`{"refresh_token":"rt"}`))
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(auth.ContextWithProject(ctx, &auth.ProjectContext{ProjectID: "p", SchemaName: "tenant_s"}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	out := logs.String()
	if !strings.Contains(out, "signout failed") {
		t.Fatalf("no signout failure logged: %q", out)
	}
	if strings.Contains(out, "context canceled") {
		t.Fatalf("revoke stopped with the request's cancellation: %q", out)
	}
}
