package enduser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/eurobase/euroback/internal/email"
	"github.com/eurobase/euroback/internal/tenant"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The welcome email (auth_config.send_welcome_email) goes out once per app
// user, when the account becomes ready to use, and only when switched on.
// Needs a migrated PG16 (ENDUSER_PASSKEY_TEST_URL); the service runs on
// ENDUSER_GATEWAY_TEST_URL when set, as in production (the gateway may
// only INSERT into project_welcome_emails).
func TestWelcomeEmail_DB(t *testing.T) {
	url := os.Getenv("ENDUSER_PASSKEY_TEST_URL")
	if url == "" {
		t.Skip("ENDUSER_PASSKEY_TEST_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Skipf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	svcPool := pool
	if gwURL := os.Getenv("ENDUSER_GATEWAY_TEST_URL"); gwURL != "" {
		gw, err := pgxpool.New(ctx, gwURL)
		if err != nil {
			t.Fatalf("gateway pool: %v", err)
		}
		t.Cleanup(gw.Close)
		svcPool = gw
	}

	pid := uuid.NewString()
	ownerEmail := "welcome-" + pid + "@t.local"
	if _, err := pool.Exec(ctx, `INSERT INTO platform_users (email) VALUES ($1)`, ownerEmail); err != nil {
		t.Fatal(err)
	}
	var ownerID, schema string
	_ = pool.QueryRow(ctx, `SELECT id FROM platform_users WHERE email=$1`, ownerEmail).Scan(&ownerID)
	if _, err := pool.Exec(ctx, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		VALUES ($1,$2,'Welcome',$3,'tenant_welcome',$4,'fr-par','free','provisioning')`, pid, ownerID, "welcome-"+pid[:8], "welcome-"+pid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `SELECT provision_tenant($1,'Welcome','free')`, pid); err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(ctx, `SELECT schema_name FROM projects WHERE id=$1`, pid).Scan(&schema)
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `SELECT deprovision_tenant($1)`, pid)
		_, _ = pool.Exec(c, `DELETE FROM projects WHERE id=$1`, pid)
		_, _ = pool.Exec(c, `DELETE FROM platform_users WHERE id=$1`, ownerID)
	})

	const jwtSecret = "test-jwt-secret-0123456789abcdef0123456789"
	cfg := func(confirm, welcome bool) tenant.AuthConfig {
		return tenant.ParseAuthConfig([]byte(fmt.Sprintf(`{
			"providers": {"email_password": {"enabled": true}, "magic_link": {"enabled": true}},
			"password_min_length": 8,
			"require_email_confirmation": %t,
			"send_welcome_email": %t,
			"redirect_urls": ["https://app.example.com/verify"],
			"email_verification_url": "https://app.example.com/verify",
			"session_duration": "1h"
		}`, confirm, welcome)))
	}
	if !cfg(false, true).SendWelcomeEmail {
		t.Fatal("test config: send_welcome_email not parsed")
	}

	svc := &AuthService{pool: svcPool}
	// The email service only verifies tokens here (an unconfigured client:
	// nothing is sent); the hook stands in for the welcome send.
	svc.emailService = email.NewEmailService(email.NewEmailClient("", "", "", "", ""), svcPool, "")
	var welcomed []string
	var mu sync.Mutex
	svc.welcomeHook = func(projectID, userEmail string) {
		if projectID != pid {
			t.Errorf("welcome for project %s, want %s", projectID, pid)
		}
		mu.Lock()
		welcomed = append(welcomed, userEmail)
		mu.Unlock()
	}
	expect := func(step string, want ...string) {
		t.Helper()
		if fmt.Sprint(welcomed) != fmt.Sprint(want) {
			t.Fatalf("%s: welcomed %v, want %v", step, welcomed, want)
		}
		welcomed = nil
	}
	token := func(userID, typ string) string {
		t.Helper()
		raw := uuid.NewString()
		h := sha256.Sum256([]byte(raw))
		if _, err := pool.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.email_tokens (user_id, token_hash, token_type, expires_at)
			VALUES ($1, $2, $3, now() + interval '1 hour')`, schema), userID, hex.EncodeToString(h[:]), typ); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	signUp := func(c tenant.AuthConfig, addr string) string {
		t.Helper()
		resp, err := svc.SignUp(ctx, schema, jwtSecret, pid, c, SignUpRequest{Email: addr, Password: "correct-horse-1"})
		if err != nil {
			t.Fatalf("signup %s: %v", addr, err)
		}
		return resp.User.ID
	}

	// Off by default: nothing.
	signUp(cfg(false, false), "off@example.com")
	expect("signup, switched off")

	// No confirmation required: at signup.
	signUp(cfg(false, true), "now@example.com")
	expect("signup without confirmation", "now@example.com")

	// Confirmation required: not at signup, at the first confirmation only.
	c := cfg(true, true)
	later := signUp(c, "later@example.com")
	expect("signup with confirmation")
	if err := svc.VerifyEmail(ctx, schema, pid, c, token(later, "verification")); err != nil {
		t.Fatal(err)
	}
	expect("first confirmation", "later@example.com")
	if err := svc.VerifyEmail(ctx, schema, pid, c, token(later, "verification")); err != nil {
		t.Fatal(err)
	}
	expect("second confirmation")
	// Un-confirmed by an admin and confirmed again: still once.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %s.users SET email_confirmed_at = NULL WHERE id = $1`, schema), later); err != nil {
		t.Fatal(err)
	}
	if err := svc.VerifyEmail(ctx, schema, pid, c, token(later, "verification")); err != nil {
		t.Fatal(err)
	}
	expect("confirmation after un-confirm")

	// A password reset that confirms the address welcomes; one that
	// doesn't, doesn't.
	reset := signUp(c, "reset@example.com")
	if err := svc.ResetPassword(ctx, schema, pid, c, token(reset, "password_reset"), "new-password-2"); err != nil {
		t.Fatal(err)
	}
	expect("reset confirming the address", "reset@example.com")
	if err := svc.ResetPassword(ctx, schema, pid, c, token(reset, "password_reset"), "new-password-3"); err != nil {
		t.Fatal(err)
	}
	expect("reset of a confirmed user")

	// A magic-link sign-in that confirms the address welcomes.
	magic := signUp(c, "magic@example.com")
	if _, err := svc.SignInWithMagicLink(ctx, schema, jwtSecret, pid, c, token(magic, "magic_link")); err != nil {
		t.Fatal(err)
	}
	expect("magic link confirming the address", "magic@example.com")
	if _, err := svc.SignInWithMagicLink(ctx, schema, jwtSecret, pid, c, token(magic, "magic_link")); err != nil {
		t.Fatal(err)
	}
	expect("second magic link")

	// Switched on later: users confirmed before aren't mailed when they
	// next confirm a reset or sign in.
	old := signUp(cfg(true, false), "old@example.com")
	if err := svc.VerifyEmail(ctx, schema, pid, cfg(true, false), token(old, "verification")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SignInWithMagicLink(ctx, schema, jwtSecret, pid, c, token(old, "magic_link")); err != nil {
		t.Fatal(err)
	}
	expect("existing user after switching on")

	// Added by the project unconfirmed (admin API, import): welcomed when
	// they confirm, as documented.
	var added string
	if err := pool.QueryRow(ctx, fmt.Sprintf(`INSERT INTO %s.users (email, email_confirmed_at) VALUES ('added@example.com', NULL) RETURNING id`, schema)).Scan(&added); err != nil {
		t.Fatal(err)
	}
	if err := svc.VerifyEmail(ctx, schema, pid, c, token(added, "verification")); err != nil {
		t.Fatal(err)
	}
	expect("project-added user confirming", "added@example.com")

	// Suspended before confirming: an old verification link or a reset
	// confirms the address but sends no welcome.
	for _, typ := range []string{"verification", "password_reset"} {
		banned := signUp(c, "banned-"+typ+"@example.com")
		if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %s.users SET banned_at = now() WHERE id = $1`, schema), banned); err != nil {
			t.Fatal(err)
		}
		var err error
		if typ == "verification" {
			err = svc.VerifyEmail(ctx, schema, pid, c, token(banned, typ))
		} else {
			err = svc.ResetPassword(ctx, schema, pid, c, token(banned, typ), "new-password-4")
		}
		if err != nil {
			t.Fatalf("%s of a suspended user: %v", typ, err)
		}
		expect(typ + " of a suspended user")
	}

	// Two confirmations at once: one welcome.
	both := signUp(c, "both@example.com")
	t1, t2 := token(both, "verification"), token(both, "verification")
	var wg sync.WaitGroup
	for _, tok := range []string{t1, t2} {
		wg.Add(1)
		go func(tok string) {
			defer wg.Done()
			if err := svc.VerifyEmail(ctx, schema, pid, c, tok); err != nil {
				t.Error(err)
			}
		}(tok)
	}
	wg.Wait()
	expect("parallel confirmations", "both@example.com")

	// The claim: one winner per user.
	u := uuid.NewString()
	for i, want := range []bool{true, false} {
		got, err := claimWelcome(ctx, svcPool, pid, u)
		if err != nil || got != want {
			t.Fatalf("claim %d = %v, %v; want %v", i, got, err, want)
		}
	}
}
