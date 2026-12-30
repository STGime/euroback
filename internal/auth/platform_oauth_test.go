package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/eurobase/euroback/internal/oauth"
)

func testOAuthSvc() *PlatformAuthService {
	return &PlatformAuthService{jwtSecret: []byte("test-oauth-state-secret-please-ignore")}
}

func TestPlatformOAuthState_RoundTrip(t *testing.T) {
	svc := testOAuthSvc()
	state, err := svc.signOAuthState("github")
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	got, err := svc.verifyOAuthState(state)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got != "github" {
		t.Errorf("provider = %q, want github", got)
	}
}

func TestPlatformOAuthState_TamperRejected(t *testing.T) {
	svc := testOAuthSvc()
	state, _ := svc.signOAuthState("github")
	// Flip the last character of the signature.
	bad := state[:len(state)-1]
	if state[len(state)-1] == 'A' {
		bad += "B"
	} else {
		bad += "A"
	}
	if _, err := svc.verifyOAuthState(bad); err == nil {
		t.Fatal("expected tampered state to be rejected")
	}
	// A state signed with a different secret must not verify either.
	other := &PlatformAuthService{jwtSecret: []byte("a-totally-different-secret-value")}
	foreign, _ := other.signOAuthState("github")
	if _, err := svc.verifyOAuthState(foreign); err == nil {
		t.Fatal("expected state from a different secret to be rejected")
	}
}

func TestPlatformOAuthState_Expired(t *testing.T) {
	svc := testOAuthSvc()
	payload := struct {
		P string `json:"p"`
		N string `json:"n"`
		E int64  `json:"e"`
	}{"google", "deadbeef", time.Now().Add(-time.Minute).Unix()}
	b, _ := json.Marshal(payload)
	body := base64.RawURLEncoding.EncodeToString(b)
	state := body + "." + svc.oauthStateMAC(body)
	if _, err := svc.verifyOAuthState(state); err == nil {
		t.Fatal("expected expired state to be rejected")
	}
}

func TestPlatformOAuthState_Malformed(t *testing.T) {
	svc := testOAuthSvc()
	for _, s := range []string{"", "nodot", "a.b.c garbage"} {
		if _, err := svc.verifyOAuthState(s); err == nil {
			t.Errorf("expected %q to be rejected", s)
		}
	}
}

// --- DB-backed: find-or-create / link-refuse / mint. Mirrors the other
// integration tests here (skips without DATABASE_URL). ---

func TestPlatformOAuth_FindOrCreate(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set; skipping platform oauth integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Skipf("cannot connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("cannot ping: %v", err)
	}

	newEmail := fmt.Sprintf("oauth-new-%d@test.eurobase.local", os.Getpid())
	existEmail := fmt.Sprintf("oauth-exist-%d@test.eurobase.local", os.Getpid())
	t.Cleanup(func() {
		cleanupPlatformUser(context.Background(), pool, newEmail)
		cleanupPlatformUser(context.Background(), pool, existEmail)
	})
	cleanupPlatformUser(ctx, pool, newEmail)
	cleanupPlatformUser(ctx, pool, existEmail)

	svc := NewPlatformAuthService(pool, "test-jwt-secret-please-ignore")
	svc.AllowPublicSignup = true

	gh := func(id, email string) *oauth.UserInfo {
		return &oauth.UserInfo{Email: email, Name: "Test Dev", ProviderID: id}
	}

	// 1. New identity → a new account + an oauth session (login_via=oauth).
	resp, err := svc.oauthUpsertAndIssue(ctx, "github", gh("gh-100", newEmail))
	if err != nil {
		t.Fatalf("new-account oauth sign-in: %v", err)
	}
	if resp.AccessToken == "" {
		t.Fatal("expected an access token for a new oauth account")
	}
	claims, err := svc.ValidatePlatformJWT(resp.AccessToken)
	if err != nil {
		t.Fatalf("validate minted token: %v", err)
	}
	if claims.LoginVia != LoginViaOAuth {
		t.Errorf("login_via = %q, want %q", claims.LoginVia, LoginViaOAuth)
	}
	firstUserID := claims.Subject

	// 2. Same identity again → same account, not a duplicate.
	resp2, err := svc.oauthUpsertAndIssue(ctx, "github", gh("gh-100", newEmail))
	if err != nil {
		t.Fatalf("repeat oauth sign-in: %v", err)
	}
	claims2, _ := svc.ValidatePlatformJWT(resp2.AccessToken)
	if claims2.Subject != firstUserID {
		t.Errorf("repeat sign-in created a different user: %s != %s", claims2.Subject, firstUserID)
	}

	// 3. A brand-new identity whose email already belongs to an account is
	// refused (never auto-linked — the takeover guard).
	var existID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, password_hash, email_confirmed_at)
		 VALUES ($1, 'x', now()) RETURNING id`, existEmail).Scan(&existID); err != nil {
		t.Fatalf("seed existing account: %v", err)
	}
	if _, err := svc.oauthUpsertAndIssue(ctx, "github", gh("gh-200", existEmail)); !errors.Is(err, ErrOAuthAccountExists) {
		t.Errorf("expected ErrOAuthAccountExists for an email already registered, got %v", err)
	}

	// 4. No email from the provider → refused.
	if _, err := svc.oauthUpsertAndIssue(ctx, "github", gh("gh-300", "")); !errors.Is(err, ErrOAuthNoEmail) {
		t.Errorf("expected ErrOAuthNoEmail, got %v", err)
	}
}
