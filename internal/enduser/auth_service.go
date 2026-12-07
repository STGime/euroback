package enduser

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eurobase/euroback/internal/locale"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/db"
	"github.com/eurobase/euroback/internal/email"
	"github.com/eurobase/euroback/internal/events"
	"github.com/eurobase/euroback/internal/oauth"
	"github.com/eurobase/euroback/internal/query"
	"github.com/eurobase/euroback/internal/ratelimit"
	"github.com/eurobase/euroback/internal/sms"
	"github.com/eurobase/euroback/internal/tenant"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

// ErrAccountExistsLinkRequired is returned when an OAuth callback resolves
// to an email that matches an existing user but no provider identity is
// linked yet. The caller must reject the OAuth signin and tell the user
// to first sign in with their existing credentials, then add the provider
// from a settings page (where the link can be authenticated by the
// existing user, not by the OAuth provider's email claim).
//
// Closed advisory GHSA-269x-fqhj-x9jq.
var ErrAccountExistsLinkRequired = errors.New("account exists — sign in with your existing credentials and link this provider from settings")

// ErrSignupsDisabled: the project has turned off public signup
// (auth_config.disable_signup), so this request would have created a
// new user. Existing users are unaffected.
var ErrSignupsDisabled = errors.New("signups_disabled")

// errPhoneSignupSkipped: phone OTP for an unknown number while signup is
// disabled. Not returned to the caller (see SendPhoneOTP).
var errPhoneSignupSkipped = errors.New("phone signup skipped: signup disabled")

// asService runs fn in an auth-service-role transaction. Sets both
// `app.end_user_role='service'` (RLS service bypass, migration
// 000038) AND `app.intent='internal_auth_path'` (migration 000055
// for #164). All queries against tenant schemas in AuthService —
// notably the refresh_tokens CRUD — go through this so policies
// permit the query.
//
// The intent GUC is what blocks a prompt-injected `runSQL` via MCP
// from reading these tables; the generic SQL handler doesn't set it.
//
// Pool selection is Team-tier-aware via tenantPool(ctx): the SDK
// middleware `sdkTenantPoolMw` (gateway/router.go) stashes the
// dedicated instance's runtime pool via query.ContextWithTenantPool
// for every /v1/auth/** request AND the OAuth callback route
// (which sits outside /auth by necessity but carries the middleware
// per-route). tenantPool prefers the stashed pool; falls back to
// s.pool for Free/Pro. Same shape as VaultService.tenantPool —
// see the enumeration in that file for the full list of routes
// that populate the ctx.
func (s *AuthService) asService(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return db.RunAsAuthService(ctx, s.tenantPool(ctx), fn)
}

// tenantPool returns the pool that owns the caller's tenant schema.
// For Team-tier projects the tenant schema (users / user_identities
// / refresh_tokens / email_tokens) lives on the dedicated Scaleway
// instance, not on the shared platform DB — post-PR-A #378 those
// tables don't exist on shared for Team-tier, so every /v1/auth/**
// endpoint would 42P01 without this routing.
//
// **Every caller of an AuthService method that hits tenant tables
// MUST be behind a middleware that populates ContextWithTenantPool
// for Team-tier requests, or Team-tier gets 42P01 on shared.** The
// routes that do:
//
//   - /v1/auth/**                                    — sdkTenantPoolMw (runtime pool)
//   - /v1/auth/oauth/{provider}/callback (GET/POST)  — sdkTenantPoolMw (runtime pool)
//
// Falls back to s.pool for Free/Pro (nothing stashed). If a future
// caller adds a route that reaches AuthService without one of these
// middlewares, Team-tier end users of that route break.
func (s *AuthService) tenantPool(ctx context.Context) *pgxpool.Pool {
	if p := query.TenantPoolFromContext(ctx); p != nil {
		return p
	}
	return s.pool
}

// OAuthSecretLookup returns the decrypted client_secret for a given provider
// in a given project schema. Satisfied by tenant.TenantService.GetOAuthClientSecret.
type OAuthSecretLookup func(ctx context.Context, schemaName, providerName string) (string, error)

// AuthService handles end-user auth operations scoped to a tenant schema.
type AuthService struct {
	pool         *pgxpool.Pool
	emailService *email.EmailService
	smsService   *sms.Service
	oauthSecrets OAuthSecretLookup

	// rateLimiter (#227) gates per-project hourly send quotas on email
	// and SMS paths. Nil-safe: a missing limiter means quota checks
	// fail open (same fail-open contract as the auth limiter — a Redis
	// outage shouldn't take auth offline). Set via SetRateLimiter.
	rateLimiter *ratelimit.RateLimiter

	// passwordChangedHook, when set (tests), is called instead of sending
	// the "password changed" notice.
	passwordChangedHook func(projectID, userEmail string)

	// welcomeHook, when set (tests), is called instead of sending the
	// welcome email, after the once-per-user claim and synchronously.
	welcomeHook func(projectID, userEmail string)

	// banCache backs IsBanned (the data-plane suspension recheck). Short
	// TTL so a suspend takes effect quickly without a DB hit per request.
	banCache *ttlCache
}

// NewAuthService creates a new end-user auth service.
func NewAuthService(pool *pgxpool.Pool) *AuthService {
	return &AuthService{pool: pool, banCache: newTTLCache(banCacheTTL, banCacheMaxEntries)}
}

// SetEmailService sets the email service for sending verification/reset emails.
func (s *AuthService) SetEmailService(svc *email.EmailService) {
	s.emailService = svc
}

// SetSMSService sets the SMS service for sending phone OTP codes.
func (s *AuthService) SetSMSService(svc *sms.Service) {
	s.smsService = svc
}

// SetRateLimiter wires in the Redis-backed limiter used for per-project
// hourly quotas on email and SMS sends (#227). Without it, every
// `checkEmailQuota` / `checkSMSQuota` call fails open — the contract
// matches the auth limiter so dev environments without Redis stay
// functional.
func (s *AuthService) SetRateLimiter(rl *ratelimit.RateLimiter) {
	s.rateLimiter = rl
}

// checkSMSQuota gates a per-project SMS send on the hourly cap from
// auth_config.rate_limits.sms_per_hour. Returns nil if the send may
// proceed; returns ratelimit.ErrQuotaExceeded when the project is over
// its hourly cap. Same fail-open contract as the auth limiter (nil
// limiter / Redis hiccup → allow).
//
// Email side is NOT yet enforced — per the #234 review, the platform's
// single-shared-SMTP model means an aggressive per-project email cap
// breaks legitimate signup flows with no BYO-SMTP escape hatch. The
// EmailsPerHour knob still exists in the config struct so the UI can
// surface it once BYO-SMTP lands; until then the quota helper is wired
// only for SMS, where projects bring their own per-tenant GatewayAPI
// budget via configuration.
func (s *AuthService) checkSMSQuota(ctx context.Context, projectID string, cfg tenant.AuthConfig) error {
	limits := cfg.EffectiveRateLimits()
	_, err := ratelimit.CheckProjectHourlyQuota(s.rateLimiter, ctx, "sms", projectID, limits.SMSPerHour)
	return err
}

// SetOAuthSecretLookup wires in a function that resolves encrypted OAuth
// client_secret values from the vault at sign-in time. If not set, OAuth
// sign-in will fail with a clear error.
func (s *AuthService) SetOAuthSecretLookup(lookup OAuthSecretLookup) {
	s.oauthSecrets = lookup
}

// storeNewUserLocale saves the language of a user this request created
// (the app's "locale" field, else Accept-Language unless the project chose
// a default language) as users.locale, which
// then decides the language of every later auth email. Best-effort and in
// its own transaction: a dedicated database created before the column
// existed just keeps no stored language.
func (s *AuthService) storeNewUserLocale(ctx context.Context, schemaName, userID, projectDefault string) {
	l := locale.ForNewUser(ctx, projectDefault)
	if l == "" || userID == "" {
		return
	}
	q := fmt.Sprintf(`UPDATE %s.users SET locale = $1 WHERE id = $2 AND locale IS NULL`, quoteIdent(schemaName))
	if err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, l, userID)
		return err
	}); err != nil {
		slog.Warn("could not store the new user's language", "error", err, "schema", schemaName)
	}
}

// SignUp creates a new end-user in the given tenant schema.
func (s *AuthService) SignUp(ctx context.Context, schemaName, jwtSecret string, projectID string, config tenant.AuthConfig, req SignUpRequest) (*AuthResponse, error) {
	if !config.IsEmailPasswordEnabled() {
		return nil, fmt.Errorf("email/password authentication is disabled")
	}
	// Checked before any lookup, so the answer doesn't depend on whether
	// the email is registered.
	if config.DisableSignup {
		return nil, ErrSignupsDisabled
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" {
		return nil, fmt.Errorf("email is required")
	}
	if !isValidEmail(email) {
		return nil, fmt.Errorf("invalid email address")
	}
	if len(req.Password) < config.PasswordMinLength {
		return nil, fmt.Errorf("password must be at least %d characters", config.PasswordMinLength)
	}

	// Resolve the verification redirect URL BEFORE creating the user
	// (#258). This makes signup fail loud + atomic when
	// require_email_confirmation is on but no redirect URL is
	// configured — better than creating an orphaned unconfirmed user
	// who can never get a verify email that lands anywhere useful.
	// The resolver checks the per-request override first, then falls
	// back to auth_config.email_verification_url. Either MUST be in
	// redirect_urls; the resolver enforces that.
	var verifyRedirectURL string
	if config.RequireEmailConfirmation {
		var ok bool
		verifyRedirectURL, ok = config.ResolveEmailRedirect(tenant.EmailFlowVerification, req.EmailRedirectTo)
		if !ok {
			if req.EmailRedirectTo != "" {
				return nil, fmt.Errorf("email_redirect_to must be listed in redirect_urls")
			}
			return nil, fmt.Errorf("email confirmation is enabled but auth_config.email_verification_url is not configured (see docs/compliance/tenant-email-flows.md)")
		}
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), 12)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	metadataJSON, _ := json.Marshal(req.Metadata)
	if req.Metadata == nil {
		metadataJSON = []byte("{}")
	}

	// If email confirmation is required, leave email_confirmed_at as NULL.
	emailConfirmedExpr := "now()"
	if config.RequireEmailConfirmation {
		emailConfirmedExpr = "NULL"
	}

	var user User
	q := fmt.Sprintf(
		`INSERT INTO %s.users (email, password_hash, metadata, email_confirmed_at)
		 VALUES ($1, $2, $3, %s)
		 RETURNING id, email, display_name, avatar_url, metadata, email_confirmed_at, created_at, updated_at`,
		quoteIdent(schemaName), emailConfirmedExpr,
	)
	err = s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, email, string(hash), string(metadataJSON)).
			Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &user.EmailConfirmedAt, &user.CreatedAt, &user.UpdatedAt)
	})
	if err != nil {
		if strings.Contains(err.Error(), "duplicate") || strings.Contains(err.Error(), "unique") {
			return nil, fmt.Errorf("email already registered")
		}
		return nil, fmt.Errorf("create user: %w", err)
	}
	_ = json.Unmarshal(metadataJSON, &user.Metadata)
	s.storeNewUserLocale(ctx, schemaName, user.ID, config.EmailLocale)

	slog.Info("end-user signed up", "schema", schemaName, "user_id", user.ID, "email", user.Email)
	emitUserEvent(ctx, projectID, events.AuthUserCreated, user, "email")

	// If email confirmation is required and an email service is available, send verification email.
	// verifyRedirectURL is guaranteed non-empty here because the resolver
	// above returned early if RequireEmailConfirmation && the URL couldn't
	// be resolved.
	if config.RequireEmailConfirmation && s.emailService != nil {
		if err := s.emailService.SendVerificationEmail(ctx, projectID, "", schemaName, user.ID, user.EmailString(), verifyRedirectURL); err != nil {
			slog.Error("failed to send verification email", "error", err, "user_id", user.ID)
		}
	}

	// Email confirmation required (#806): no session until the address
	// is confirmed — SignIn and RefreshToken refuse this user until then,
	// so tokens issued here would be the only way past that check.
	if config.RequireEmailConfirmation {
		return &AuthResponse{User: user, ConfirmationRequired: true}, nil
	}
	s.welcomeNewUser(ctx, projectID, schemaName, config, user.ID, user.EmailString())

	sessionDurationSecs := config.SessionDurationSeconds()
	accessToken, expiresIn, err := generateAccessToken(user.ID, user.EmailString(), projectID, jwtSecret, sessionDurationSecs)
	if err != nil {
		return nil, err
	}

	refreshToken, err := s.createRefreshToken(ctx, schemaName, user.ID)
	if err != nil {
		return nil, err
	}

	return &AuthResponse{
		AccessToken:  accessToken,
		TokenType:    "bearer",
		ExpiresIn:    expiresIn,
		RefreshToken: refreshToken,
		User:         user,
	}, nil
}

// SignIn authenticates an end-user by email + password.
func (s *AuthService) SignIn(ctx context.Context, schemaName, jwtSecret string, projectID string, config tenant.AuthConfig, req SignInRequest) (*AuthResponse, error) {
	if !config.IsEmailPasswordEnabled() {
		return nil, fmt.Errorf("email/password authentication is disabled")
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))

	var user User
	var passwordHash string
	var metadataJSON []byte

	var bannedAt *time.Time

	q := fmt.Sprintf(
		`SELECT id, email, display_name, avatar_url, metadata, password_hash, banned_at, email_confirmed_at, created_at, updated_at
		 FROM %s.users
		 WHERE email = $1 AND password_hash IS NOT NULL`,
		quoteIdent(schemaName),
	)
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, email).
			Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &passwordHash, &bannedAt, &user.EmailConfirmedAt, &user.CreatedAt, &user.UpdatedAt)
	})
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("invalid email or password")
		}
		return nil, fmt.Errorf("query user: %w", err)
	}
	_ = json.Unmarshal(metadataJSON, &user.Metadata)

	if bannedAt != nil {
		return nil, fmt.Errorf("account suspended")
	}

	if cost, err := bcrypt.Cost([]byte(passwordHash)); err != nil || cost > maxPasswordHashCost {
		slog.Warn("end-user password hash not usable", "schema", schemaName, "user_id", user.ID)
		return nil, fmt.Errorf("invalid email or password")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.Password)); err != nil {
		return nil, fmt.Errorf("invalid email or password")
	}

	// Sign-in guard: block unverified users when email confirmation is
	// required. Only reached with the correct password (#806).
	if emailConfirmationPending(config.RequireEmailConfirmation, true, user.EmailConfirmedAt) {
		return nil, ErrEmailNotConfirmed
	}

	// Update last_sign_in_at.
	updateQ := fmt.Sprintf(`UPDATE %s.users SET last_sign_in_at = now() WHERE id = $1`, quoteIdent(schemaName))
	_ = s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, updateQ, user.ID)
		return err
	})

	slog.Info("end-user signed in", "schema", schemaName, "user_id", user.ID, "email", user.Email)

	sessionDurationSecs := config.SessionDurationSeconds()
	accessToken, expiresIn, err := generateAccessToken(user.ID, user.EmailString(), projectID, jwtSecret, sessionDurationSecs)
	if err != nil {
		return nil, err
	}

	refreshToken, err := s.createRefreshToken(ctx, schemaName, user.ID)
	if err != nil {
		return nil, err
	}

	return &AuthResponse{
		AccessToken:  accessToken,
		TokenType:    "bearer",
		ExpiresIn:    expiresIn,
		RefreshToken: refreshToken,
		User:         user,
	}, nil
}

// RefreshToken rotates a refresh token and issues a new access + refresh token pair.
func (s *AuthService) RefreshToken(ctx context.Context, schemaName, jwtSecret, projectID string, config tenant.AuthConfig, rawRefreshToken string) (*AuthResponse, error) {
	tokenHash := hashSHA256(rawRefreshToken)

	// Direct Begin (not through asService) because this method sets
	// additional session config beyond the standard service-role
	// GUCs. Same tenantPool routing rationale as asService — see
	// its doc comment. Without this, /v1/auth/refresh 42P01s for
	// Team-tier post-PR-A #378.
	tx, err := s.tenantPool(ctx).Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Two GUCs — must mirror db.RunAsAuthService, NOT the plain
	// service-role wrapper:
	//   * app.end_user_role='service' — RLS service bypass on the
	//     tenant tables that key on user identity (000038).
	//   * app.intent='internal_auth_path' — the ONLY predicate on
	//     refresh_tokens / email_tokens / vault_secrets since
	//     migration 000055 narrowed those policies for #164. The
	//     dedicated instance uses the same policy shape (see
	//     dedicated_bootstrap.sql). Without this GUC the UPDATE
	//     below RLS-filters to zero rows and RefreshToken returns
	//     a misleading "invalid or expired refresh token" — verified
	//     by reviewer on a live PG16.
	if _, err := tx.Exec(ctx, "SELECT set_config('app.end_user_role', 'service', true)"); err != nil {
		return nil, fmt.Errorf("set service role: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.intent', 'internal_auth_path', true)"); err != nil {
		return nil, fmt.Errorf("set internal_auth_path intent: %w", err)
	}

	// Find and revoke the old refresh token.
	var userID string
	q := fmt.Sprintf(
		`UPDATE %s.refresh_tokens
		 SET revoked_at = now()
		 WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > now()
		 RETURNING user_id`,
		quoteIdent(schemaName),
	)
	err = tx.QueryRow(ctx, q, tokenHash).Scan(&userID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrInvalidRefreshToken
		}
		return nil, fmt.Errorf("revoke old token: %w", err)
	}

	// Look up user.
	var user User
	var metadataJSON []byte
	var hasPassword bool
	var bannedAt *time.Time
	userQ := fmt.Sprintf(
		`SELECT id, email, display_name, avatar_url, metadata, banned_at, email_confirmed_at, password_hash IS NOT NULL, created_at, updated_at
		 FROM %s.users WHERE id = $1`,
		quoteIdent(schemaName),
	)
	err = tx.QueryRow(ctx, userQ, userID).
		Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &bannedAt, &user.EmailConfirmedAt, &hasPassword, &user.CreatedAt, &user.UpdatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			// The user was deleted: the session is over.
			return nil, ErrInvalidRefreshToken
		}
		return nil, fmt.Errorf("query user: %w", err)
	}
	// A banned user gets no new tokens, even with a still-valid refresh
	// token. The other entry paths (sign-in, magic link, OAuth, phone)
	// check this; refresh did not, so a ban didn't end existing sessions.
	// Answered 403 (ErrAccountSuspended) so the SDK ends the session
	// rather than retrying a 5xx. The old token's revoke is rolled back
	// with the deferred rollback on this error.
	if bannedAt != nil {
		return nil, ErrAccountSuspended
	}
	// Same rule as SignIn (#806): a password user whose email isn't
	// confirmed gets no new tokens (the deferred rollback keeps the old
	// refresh token as it was).
	if emailConfirmationPending(config.RequireEmailConfirmation, hasPassword, user.EmailConfirmedAt) {
		return nil, ErrEmailNotConfirmed
	}
	_ = json.Unmarshal(metadataJSON, &user.Metadata)

	// Create new refresh token.
	newRawToken, err := generateRandomHex(32)
	if err != nil {
		return nil, err
	}
	newTokenHash := hashSHA256(newRawToken)
	insertQ := fmt.Sprintf(
		`INSERT INTO %s.refresh_tokens (user_id, token_hash, expires_at)
		 VALUES ($1, $2, now() + interval '30 days')`,
		quoteIdent(schemaName),
	)
	_, err = tx.Exec(ctx, insertQ, userID, newTokenHash)
	if err != nil {
		return nil, fmt.Errorf("insert new refresh token: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	accessToken, expiresIn, err := generateAccessToken(user.ID, user.EmailString(), projectID, jwtSecret, config.SessionDurationSeconds())
	if err != nil {
		return nil, err
	}

	return &AuthResponse{
		AccessToken:  accessToken,
		TokenType:    "bearer",
		ExpiresIn:    expiresIn,
		RefreshToken: newRawToken,
		User:         user,
	}, nil
}

// SignOut revokes the given refresh token.
func (s *AuthService) SignOut(ctx context.Context, schemaName, rawRefreshToken string) error {
	tokenHash := hashSHA256(rawRefreshToken)
	q := fmt.Sprintf(
		`UPDATE %s.refresh_tokens SET revoked_at = now()
		 WHERE token_hash = $1 AND revoked_at IS NULL`,
		quoteIdent(schemaName),
	)
	return s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, tokenHash)
		return err
	})
}

// SignOutAll revokes every live refresh token for userID — a full sign-out
// across all that user's sessions/devices. Used when sign-out is
// authenticated by the access token (so a bare POST /v1/auth/signout, with
// no refresh_token in the body, still ends the session instead of silently
// no-op'ing). Idempotent.
func (s *AuthService) SignOutAll(ctx context.Context, schemaName, userID string) error {
	q := fmt.Sprintf(
		`UPDATE %s.refresh_tokens SET revoked_at = now()
		 WHERE user_id = $1::uuid AND revoked_at IS NULL`,
		quoteIdent(schemaName),
	)
	return s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, userID)
		return err
	})
}

// GetUser retrieves an end-user by ID.
func (s *AuthService) GetUser(ctx context.Context, schemaName, userID string) (*User, error) {
	var user User
	var metadataJSON []byte
	var bannedAt *time.Time
	q := fmt.Sprintf(
		`SELECT id, email, display_name, avatar_url, metadata, email_confirmed_at, created_at, updated_at, banned_at
		 FROM %s.users WHERE id = $1`,
		quoteIdent(schemaName),
	)
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, userID).
			Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &user.EmailConfirmedAt, &user.CreatedAt, &user.UpdatedAt, &bannedAt)
	})
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("user not found")
		}
		return nil, fmt.Errorf("query user: %w", err)
	}
	// A suspended user's access token stays valid until it expires; GET
	// /v1/auth/user is where a server asks whether the user may still act.
	if bannedAt != nil {
		return nil, ErrAccountSuspended
	}
	_ = json.Unmarshal(metadataJSON, &user.Metadata)
	return &user, nil
}

// createRefreshToken generates and stores a refresh token for a user.
func (s *AuthService) createRefreshToken(ctx context.Context, schemaName, userID string) (string, error) {
	rawToken, err := generateRandomHex(32)
	if err != nil {
		return "", err
	}
	tokenHash := hashSHA256(rawToken)

	q := fmt.Sprintf(
		`INSERT INTO %s.refresh_tokens (user_id, token_hash, expires_at)
		 VALUES ($1, $2, now() + interval '30 days')`,
		quoteIdent(schemaName),
	)
	err = s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, userID, tokenHash)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("insert refresh token: %w", err)
	}

	return rawToken, nil
}

// accessTokenMaxTTLSeconds caps an end-user access token's lifetime,
// independent of the project's (longer, revocable) session_duration. Access
// tokens carry no jti and aren't individually revocable, so this bounds the
// exposure of a leaked / signed-out / just-suspended token; clients renew
// with the refresh token. 1 hour.
const accessTokenMaxTTLSeconds = 3600

// generateAccessToken creates an end-user access token, signed with HS256
// or ES256 depending on ENDUSER_JWT_ALG (auth.SignEndUserToken, #809).
func generateAccessToken(userID, email, projectID, secret string, sessionDurationSecs int) (string, int, error) {
	expiresIn := sessionDurationSecs
	if expiresIn <= 0 {
		expiresIn = 3600 // fallback to 1 hour
	}
	// Cap the access token well below the session. Access tokens carry no
	// jti and aren't individually revocable, so this bounds how long a
	// leaked, signed-out, or just-suspended token keeps working on the data
	// plane; the client renews with the refresh token (the real, revocable
	// session, which suspend/sign-out revoke). Before this, the access
	// token lived the full session_duration (up to 7 days by default), so a
	// banned or signed-out user kept reading and writing for up to a week.
	if expiresIn > accessTokenMaxTTLSeconds {
		expiresIn = accessTokenMaxTTLSeconds
	}
	now := time.Now()

	claims := jwt.MapClaims{
		"sub":        userID,
		"email":      email,
		"project_id": projectID,
		"type":       "enduser",
		"iss":        "eurobase",
		"iat":        now.Unix(),
		"exp":        now.Add(time.Duration(expiresIn) * time.Second).Unix(),
	}

	signed, err := auth.SignEndUserToken(claims, secret, projectID)
	if err != nil {
		return "", 0, fmt.Errorf("sign JWT: %w", err)
	}

	return signed, expiresIn, nil
}

func generateRandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func hashSHA256(input string) string {
	h := sha256.Sum256([]byte(input))
	return hex.EncodeToString(h[:])
}

// quoteIdent quotes a SQL identifier to prevent injection.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// ForgotPassword initiates a password reset for an end-user.
// Always returns nil to prevent email enumeration.
//
// #258: config + emailRedirectTo added so the reset email can point at
// the tenant's own /reset-password page. Same resolver contract as
// SignUp — per-request → auth_config default → soft-fail (log + return
// nil) if neither is configured. Soft-fail chosen here rather than
// hard-fail because ForgotPassword must NEVER enumerate; a 400 for
// "reset URL not configured" would leak the fact that a project has
// no reset URL.
func (s *AuthService) ForgotPassword(ctx context.Context, schemaName, projectID, projectName, emailAddr string, config tenant.AuthConfig, emailRedirectTo string) error {
	if s.emailService == nil {
		slog.Warn("forgot-password: email service not configured")
		return nil
	}

	emailAddr = strings.ToLower(strings.TrimSpace(emailAddr))

	var userID string
	q := fmt.Sprintf(`SELECT id FROM %s.users WHERE email = $1`, quoteIdent(schemaName))
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, emailAddr).Scan(&userID)
	})
	if err != nil {
		// User not found — return nil to prevent enumeration.
		recordLookupSkip(ctx, s.emailService, projectID, email.FlowPasswordReset, emailAddr, err)
		return nil
	}

	redirectURL, ok := config.ResolveEmailRedirect(tenant.EmailFlowPasswordReset, emailRedirectTo)
	if !ok {
		recordRedirectSkip(ctx, s.emailService, projectID, email.FlowPasswordReset, emailAddr, emailRedirectTo)
		// Soft-fail: log and return nil. See docstring — a hard fail
		// would leak enumeration. Log the per-request override
		// separately so a tenant with a typo in their SDK's
		// emailRedirectTo can find it in their own log drain
		// (review #4 — silent DX debugging nightmare otherwise).
		if emailRedirectTo != "" {
			slog.Warn("forgot-password: per_request_redirect_rejected", "project_id", projectID, "value", emailRedirectTo)
		} else {
			slog.Warn("forgot-password: no reset URL configured", "project_id", projectID)
		}
		return nil
	}

	if err := s.emailService.SendPasswordResetEmail(ctx, projectID, projectName, schemaName, userID, emailAddr, redirectURL); err != nil {
		slog.Error("failed to send password reset email", "error", err, "user_id", userID)
	}
	return nil
}

// notifyPasswordChanged sends the "your password was changed" notice
// (#822) in the background: the change already succeeded, and a slow
// custom SMTP server mustn't hold up the response. The outcome lands in
// the project's email log like every auth email.
func (s *AuthService) notifyPasswordChanged(ctx context.Context, projectID, schemaName, userID, userEmail string) {
	if userEmail == "" || !strings.Contains(userEmail, "@") {
		return // phone-only accounts have no address to tell
	}
	if s.passwordChangedHook != nil {
		s.passwordChangedHook(projectID, userEmail)
		return
	}
	if s.emailService == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	go func() {
		defer cancel()
		var projectName string
		_ = s.pool.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1`, projectID).Scan(&projectName)
		if err := s.emailService.SendPasswordChangedEmail(ctx, projectID, projectName, schemaName, userID, userEmail); err != nil {
			slog.Warn("password changed notice failed", "error", err, "project_id", projectID)
		}
	}()
}

// welcomeNewUser sends the project's welcome email (when it's switched on)
// in the background, at most once per app user: the first caller records
// the user in public.project_welcome_emails and sends; later ones find
// the row and stop. Called where an account becomes ready to use —
// signup without confirmation, the first confirmation of the address,
// a new OAuth user — so a project that switches it on doesn't mail users
// who were already confirmed. A user who is still unconfirmed (created
// before, or by the project without confirming) gets it when they confirm. Not retried: a failed send is in the project's email
// log.
func (s *AuthService) welcomeNewUser(ctx context.Context, projectID, schemaName string, config tenant.AuthConfig, userID, userEmail string) {
	if !config.SendWelcomeEmail || userID == "" || !strings.Contains(userEmail, "@") {
		return
	}
	if s.emailService == nil && s.welcomeHook == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	run := func() {
		defer cancel()
		claimed, err := claimWelcome(ctx, s.pool, projectID, userID)
		if err != nil {
			slog.Warn("welcome email: could not record the user", "error", err, "project_id", projectID)
			return
		}
		if !claimed {
			return
		}
		if s.welcomeHook != nil {
			s.welcomeHook(projectID, userEmail)
			return
		}
		var projectName string
		_ = s.pool.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1`, projectID).Scan(&projectName)
		if err := s.emailService.SendWelcomeEmail(ctx, projectID, projectName, schemaName, userID, userEmail); err != nil {
			slog.Warn("welcome email failed", "error", err, "project_id", projectID)
		}
	}
	if s.welcomeHook != nil {
		run()
		return
	}
	go run()
}

// claimWelcome records that userID of projectID gets (or got) the welcome
// email. True only for the call that inserted the row. INSERT only: the
// gateway role can't read the table.
func claimWelcome(ctx context.Context, pool *pgxpool.Pool, projectID, userID string) (bool, error) {
	tag, err := pool.Exec(ctx,
		`INSERT INTO public.project_welcome_emails (project_id, user_id) VALUES ($1, $2)
		 ON CONFLICT DO NOTHING`, projectID, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ResetPassword completes a password reset using a token.
func (s *AuthService) ResetPassword(ctx context.Context, schemaName, projectID string, config tenant.AuthConfig, rawToken, newPassword string) error {
	if len(newPassword) < config.PasswordMinLength {
		return fmt.Errorf("password must be at least %d characters", config.PasswordMinLength)
	}
	if s.emailService == nil {
		return fmt.Errorf("email service not configured")
	}

	userID, err := s.emailService.VerifyToken(ctx, schemaName, rawToken, "password_reset")
	if err != nil {
		return err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), 12)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	// Update password + revoke all refresh tokens in a single service-role tx.
	// Following the emailed reset link proves the address: confirm it too.
	// The CTE reads the row as it was before the update, so wasUnconfirmed
	// says whether this reset confirmed the address (welcome email); a
	// suspended user counts as confirmed, so they get no welcome email.
	updateQ := fmt.Sprintf(
		`WITH prev AS (SELECT email_confirmed_at IS NULL AND banned_at IS NULL AS unconfirmed FROM %[1]s.users WHERE id = $2)
		 UPDATE %[1]s.users SET password_hash = $1, email_confirmed_at = COALESCE(email_confirmed_at, now()), updated_at = now()
		 WHERE id = $2
		 RETURNING (SELECT unconfirmed FROM prev)`, quoteIdent(schemaName))
	revokeQ := fmt.Sprintf(`UPDATE %s.refresh_tokens SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, quoteIdent(schemaName))
	var wasUnconfirmed bool
	if err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, updateQ, string(hash), userID).Scan(&wasUnconfirmed); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("user not found")
			}
			return fmt.Errorf("update password: %w", err)
		}
		if _, err := tx.Exec(ctx, revokeQ, userID); err != nil {
			slog.Error("failed to revoke refresh tokens after password reset", "error", err, "user_id", userID)
		}
		return nil
	}); err != nil {
		return err
	}

	slog.Info("end-user password reset", "schema", schemaName, "user_id", userID)

	var userEmail string
	_ = s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, fmt.Sprintf(`SELECT COALESCE(email, '') FROM %s.users WHERE id = $1`, quoteIdent(schemaName)), userID).Scan(&userEmail)
	})
	s.notifyPasswordChanged(ctx, projectID, schemaName, userID, userEmail)
	if wasUnconfirmed {
		s.welcomeNewUser(ctx, projectID, schemaName, config, userID, userEmail)
	}
	return nil
}

// VerifyEmail confirms an end-user's email address.
func (s *AuthService) VerifyEmail(ctx context.Context, schemaName, projectID string, config tenant.AuthConfig, rawToken string) error {
	if s.emailService == nil {
		return fmt.Errorf("email service not configured")
	}

	userID, err := s.emailService.VerifyToken(ctx, schemaName, rawToken, "verification")
	if err != nil {
		return err
	}

	// See ResetPassword for the CTE: was the address unconfirmed until now?
	q := fmt.Sprintf(
		`WITH prev AS (SELECT email_confirmed_at IS NULL AND banned_at IS NULL AS unconfirmed FROM %[1]s.users WHERE id = $1)
		 UPDATE %[1]s.users SET email_confirmed_at = now(), updated_at = now() WHERE id = $1
		 RETURNING COALESCE(email, ''), (SELECT unconfirmed FROM prev)`, quoteIdent(schemaName))
	var userEmail string
	var wasUnconfirmed bool
	if err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, userID).Scan(&userEmail, &wasUnconfirmed)
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("user not found")
		}
		return fmt.Errorf("confirm email: %w", err)
	}

	slog.Info("end-user email verified", "schema", schemaName, "user_id", userID)
	if wasUnconfirmed {
		s.welcomeNewUser(ctx, projectID, schemaName, config, userID, userEmail)
	}
	return nil
}

// RequestMagicLink sends a magic link email for passwordless sign-in.
// Always returns nil to prevent email enumeration.
//
// #258: emailRedirectTo added. Same soft-fail contract as ForgotPassword
// — a hard "no URL configured" error would leak enumeration.
func (s *AuthService) RequestMagicLink(ctx context.Context, schemaName, projectID, projectName string, config tenant.AuthConfig, emailAddr, emailRedirectTo string) error {
	if !config.IsMagicLinkEnabled() {
		return fmt.Errorf("magic link authentication is disabled")
	}

	if s.emailService == nil {
		slog.Warn("request-magic-link: email service not configured")
		return nil
	}

	emailAddr = strings.ToLower(strings.TrimSpace(emailAddr))

	var userID string
	q := fmt.Sprintf(`SELECT id FROM %s.users WHERE email = $1`, quoteIdent(schemaName))
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, emailAddr).Scan(&userID)
	})
	if err != nil {
		// User not found — return nil to prevent enumeration.
		recordLookupSkip(ctx, s.emailService, projectID, email.FlowMagicLink, emailAddr, err)
		return nil
	}

	redirectURL, ok := config.ResolveEmailRedirect(tenant.EmailFlowMagicLink, emailRedirectTo)
	if !ok {
		recordRedirectSkip(ctx, s.emailService, projectID, email.FlowMagicLink, emailAddr, emailRedirectTo)
		if emailRedirectTo != "" {
			slog.Warn("request-magic-link: per_request_redirect_rejected", "project_id", projectID, "value", emailRedirectTo)
		} else {
			slog.Warn("request-magic-link: no magic-link URL configured", "project_id", projectID)
		}
		return nil
	}

	if err := s.emailService.SendMagicLinkEmail(ctx, projectID, projectName, schemaName, userID, emailAddr, redirectURL); err != nil {
		slog.Error("failed to send magic link email", "error", err, "user_id", userID)
	}
	return nil
}

// SignInWithMagicLink completes a magic link sign-in using a token.
func (s *AuthService) SignInWithMagicLink(ctx context.Context, schemaName, jwtSecret, projectID string, config tenant.AuthConfig, rawToken string) (*AuthResponse, error) {
	if !config.IsMagicLinkEnabled() {
		return nil, fmt.Errorf("magic link authentication is disabled")
	}

	if s.emailService == nil {
		return nil, fmt.Errorf("email service not configured")
	}

	userID, err := s.emailService.VerifyToken(ctx, schemaName, rawToken, "magic_link")
	if err != nil {
		return nil, err
	}

	// Fetch the user.
	var user User
	var metadataJSON []byte
	var bannedAt *time.Time
	var emailConfirmedAt *time.Time

	userQ := fmt.Sprintf(
		`SELECT id, email, display_name, avatar_url, metadata, banned_at, email_confirmed_at, created_at, updated_at
		 FROM %s.users WHERE id = $1`,
		quoteIdent(schemaName),
	)
	err = s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, userQ, userID).
			Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &bannedAt, &emailConfirmedAt, &user.CreatedAt, &user.UpdatedAt)
	})
	if err != nil {
		return nil, fmt.Errorf("query user: %w", err)
	}
	_ = json.Unmarshal(metadataJSON, &user.Metadata)

	if bannedAt != nil {
		return nil, fmt.Errorf("account suspended")
	}

	// Magic link confirms email implicitly + updates last_sign_in_at.
	confirmErr := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if emailConfirmedAt == nil {
			confirmQ := fmt.Sprintf(`UPDATE %s.users SET email_confirmed_at = now(), updated_at = now() WHERE id = $1`, quoteIdent(schemaName))
			if _, err := tx.Exec(ctx, confirmQ, userID); err != nil {
				return err
			}
		}
		updateQ := fmt.Sprintf(`UPDATE %s.users SET last_sign_in_at = now() WHERE id = $1`, quoteIdent(schemaName))
		_, err := tx.Exec(ctx, updateQ, userID)
		return err
	})

	if emailConfirmedAt == nil {
		now := time.Now()
		emailConfirmedAt = &now
		// This sign-in confirmed the address (when the update went through).
		if confirmErr == nil {
			s.welcomeNewUser(ctx, projectID, schemaName, config, user.ID, user.EmailString())
		}
	}
	user.EmailConfirmedAt = emailConfirmedAt

	slog.Info("end-user signed in via magic link", "schema", schemaName, "user_id", user.ID, "email", user.Email)

	sessionDurationSecs := config.SessionDurationSeconds()
	accessToken, expiresIn, err := generateAccessToken(user.ID, user.EmailString(), projectID, jwtSecret, sessionDurationSecs)
	if err != nil {
		return nil, err
	}

	refreshToken, err := s.createRefreshToken(ctx, schemaName, user.ID)
	if err != nil {
		return nil, err
	}

	return &AuthResponse{
		AccessToken:  accessToken,
		TokenType:    "bearer",
		ExpiresIn:    expiresIn,
		RefreshToken: refreshToken,
		User:         user,
	}, nil
}

// SignInWithOAuth exchanges an OAuth authorization code for user info,
// finds or creates the user, and returns an auth session.
func (s *AuthService) SignInWithOAuth(ctx context.Context, schemaName, jwtSecret, projectID string, config tenant.AuthConfig, providerName, code, redirectURL string) (*AuthResponse, error) {
	// Get OAuth provider config from auth_config (client_id + enabled flag).
	providerConfig, ok := config.GetOAuthProvider(providerName)
	if !ok {
		return nil, fmt.Errorf("oauth provider %q is not enabled", providerName)
	}

	// Load the encrypted client_secret from the vault.
	if s.oauthSecrets == nil {
		return nil, fmt.Errorf("oauth not available: vault lookup not configured on gateway")
	}
	clientSecret, err := s.oauthSecrets(ctx, schemaName, providerName)
	if err != nil {
		return nil, fmt.Errorf("load oauth secret for %q: %w", providerName, err)
	}
	if clientSecret == "" {
		return nil, fmt.Errorf("oauth provider %q is missing a client_secret (set one in the console)", providerName)
	}

	// Get the provider implementation.
	provider, err := oauth.Get(providerName)
	if err != nil {
		return nil, err
	}

	// Exchange code for user info.
	userInfo, err := provider.ExchangeCode(ctx, oauth.ExchangeConfig{
		ClientID:     providerConfig.ClientID,
		ClientSecret: clientSecret,
		Code:         code,
		RedirectURL:  redirectURL,
		TeamID:       providerConfig.TeamID,
		KeyID:        providerConfig.KeyID,
		TenantID:     providerConfig.TenantID,
	})
	if err != nil {
		return nil, fmt.Errorf("oauth exchange failed: %w", err)
	}

	var user User
	var metadataJSON []byte
	var bannedAt *time.Time

	// Build identity_data snapshot from provider profile.
	identityData, _ := json.Marshal(map[string]string{
		"email":   userInfo.Email,
		"name":    userInfo.Name,
		"picture": userInfo.AvatarURL,
	})

	// Run the whole find-or-create flow inside one service-role transaction.
	createdUser := false // a new account was created in the tx below (#845 event)
	txErr := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Try to find user via user_identities table (supports multiple linked providers).
		findIdentityQ := fmt.Sprintf(
			`SELECT u.id, u.email, u.display_name, u.avatar_url, u.metadata, u.banned_at, u.email_confirmed_at, u.created_at, u.updated_at
			 FROM %s.user_identities i
			 JOIN %s.users u ON u.id = i.user_id
			 WHERE i.provider = $1 AND i.provider_user_id = $2`,
			quoteIdent(schemaName), quoteIdent(schemaName),
		)
		err := tx.QueryRow(ctx, findIdentityQ, providerName, userInfo.ProviderID).
			Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &bannedAt, &user.EmailConfirmedAt, &user.CreatedAt, &user.UpdatedAt)

		if err == pgx.ErrNoRows {
			// Fallback: check legacy provider columns on users table.
			findLegacyQ := fmt.Sprintf(
				`SELECT id, email, display_name, avatar_url, metadata, banned_at, email_confirmed_at, created_at, updated_at
				 FROM %s.users
				 WHERE provider = $1 AND provider_user_id = $2`,
				quoteIdent(schemaName),
			)
			err = tx.QueryRow(ctx, findLegacyQ, providerName, userInfo.ProviderID).
				Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &bannedAt, &user.EmailConfirmedAt, &user.CreatedAt, &user.UpdatedAt)
		}

		if err == pgx.ErrNoRows {
			// Closed advisory GHSA-269x-fqhj-x9jq: previously this branch
			// auto-linked the OAuth identity to any existing user with a
			// matching email — without checking the provider's email-
			// verified flag and without an out-of-band confirmation. An
			// attacker who could create a provider account claiming a
			// victim's address could take over the victim's account.
			//
			// We now refuse to auto-link entirely. If the email matches an
			// existing user, the OAuth flow returns ErrAccountExistsLinkRequired
			// and the caller surfaces a "sign in with your existing
			// credentials and add this provider from settings" error.
			emailLower := strings.ToLower(strings.TrimSpace(userInfo.Email))
			findByEmailQ := fmt.Sprintf(
				`SELECT 1 FROM %s.users WHERE email = $1`,
				quoteIdent(schemaName),
			)
			var exists int
			err = tx.QueryRow(ctx, findByEmailQ, emailLower).Scan(&exists)
			if err == nil {
				slog.Warn("oauth signup blocked — email already registered to another identity",
					"schema", schemaName, "provider", providerName, "email_lower", emailLower)
				return ErrAccountExistsLinkRequired
			}
			if err != pgx.ErrNoRows {
				return fmt.Errorf("query user by email: %w", err)
			}

			// No existing user for this email — create a fresh one,
			// unless the project has turned off public signup.
			if config.DisableSignup {
				return ErrSignupsDisabled
			}
			var displayName *string
			if userInfo.Name != "" {
				displayName = &userInfo.Name
			}
			var avatarURL *string
			if userInfo.AvatarURL != "" {
				avatarURL = &userInfo.AvatarURL
			}

			insertQ := fmt.Sprintf(
				`INSERT INTO %s.users (email, display_name, avatar_url, provider, provider_user_id, email_confirmed_at, metadata)
				 VALUES ($1, $2, $3, $4, $5, now(), '{}'::jsonb)
				 RETURNING id, email, display_name, avatar_url, metadata, email_confirmed_at, created_at, updated_at`,
				quoteIdent(schemaName),
			)
			err = tx.QueryRow(ctx, insertQ, emailLower, displayName, avatarURL, providerName, userInfo.ProviderID).
				Scan(&user.ID, &user.Email, &user.DisplayName, &user.AvatarURL, &metadataJSON, &user.EmailConfirmedAt, &user.CreatedAt, &user.UpdatedAt)
			if err != nil {
				return fmt.Errorf("create oauth user: %w", err)
			}
			_ = json.Unmarshal(metadataJSON, &user.Metadata)
			slog.Info("end-user signed up via oauth", "schema", schemaName, "user_id", user.ID, "provider", providerName)
			createdUser = true

			// Create identity row.
			upsertIdentityQ := fmt.Sprintf(
				`INSERT INTO %s.user_identities (user_id, provider, provider_user_id, identity_data, last_sign_in_at)
				 VALUES ($1, $2, $3, $4, now())
				 ON CONFLICT (provider, provider_user_id) DO UPDATE SET identity_data = $4, last_sign_in_at = now(), updated_at = now()`,
				quoteIdent(schemaName),
			)
			_, _ = tx.Exec(ctx, upsertIdentityQ, user.ID, providerName, userInfo.ProviderID, identityData)
		} else if err != nil {
			return fmt.Errorf("query user by provider identity: %w", err)
		} else {
			_ = json.Unmarshal(metadataJSON, &user.Metadata)
			// Update identity_data with latest profile snapshot.
			updateIdentityQ := fmt.Sprintf(
				`UPDATE %s.user_identities SET identity_data = $1, last_sign_in_at = now(), updated_at = now()
				 WHERE provider = $2 AND provider_user_id = $3`,
				quoteIdent(schemaName),
			)
			_, _ = tx.Exec(ctx, updateIdentityQ, identityData, providerName, userInfo.ProviderID)
		}

		if bannedAt != nil {
			// Don't update last_sign_in_at for suspended accounts; the outer
			// function still returns "account suspended" after commit.
			return nil
		}

		// Update last_sign_in_at.
		updateQ := fmt.Sprintf(`UPDATE %s.users SET last_sign_in_at = now() WHERE id = $1`, quoteIdent(schemaName))
		_, _ = tx.Exec(ctx, updateQ, user.ID)
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	if createdUser {
		s.storeNewUserLocale(ctx, schemaName, user.ID, config.EmailLocale)
		emitUserEvent(ctx, projectID, events.AuthUserCreated, user, providerName)
		s.welcomeNewUser(ctx, projectID, schemaName, config, user.ID, user.EmailString())
	}

	if bannedAt != nil {
		return nil, fmt.Errorf("account suspended")
	}

	slog.Info("end-user signed in via oauth", "schema", schemaName, "user_id", user.ID, "provider", providerName)

	sessionDurationSecs := config.SessionDurationSeconds()
	accessToken, expiresIn, err := generateAccessToken(user.ID, user.EmailString(), projectID, jwtSecret, sessionDurationSecs)
	if err != nil {
		return nil, err
	}

	refreshToken, err := s.createRefreshToken(ctx, schemaName, user.ID)
	if err != nil {
		return nil, err
	}

	return &AuthResponse{
		AccessToken:  accessToken,
		TokenType:    "bearer",
		ExpiresIn:    expiresIn,
		RefreshToken: refreshToken,
		User:         user,
	}, nil
}

// ResendVerification resends the verification email to an end-user.
//
// #258: config + emailRedirectTo added. Same soft-fail contract as
// ForgotPassword / RequestMagicLink — must not enumerate.
func (s *AuthService) ResendVerification(ctx context.Context, schemaName, projectID, projectName, emailAddr string, config tenant.AuthConfig, emailRedirectTo string) error {
	if s.emailService == nil {
		slog.Warn("resend-verification: email service not configured")
		return nil
	}

	emailAddr = strings.ToLower(strings.TrimSpace(emailAddr))

	var userID string
	var emailConfirmedAt *time.Time
	q := fmt.Sprintf(`SELECT id, email_confirmed_at FROM %s.users WHERE email = $1`, quoteIdent(schemaName))
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, emailAddr).Scan(&userID, &emailConfirmedAt)
	})
	if err != nil {
		recordLookupSkip(ctx, s.emailService, projectID, email.FlowVerification, emailAddr, err)
		return nil // prevent enumeration
	}

	if emailConfirmedAt != nil {
		s.emailService.RecordSkipped(ctx, projectID, email.FlowVerification, emailAddr, email.ReasonAlreadyConfirmed, "")
		return nil // already confirmed
	}

	redirectURL, ok := config.ResolveEmailRedirect(tenant.EmailFlowVerification, emailRedirectTo)
	if !ok {
		recordRedirectSkip(ctx, s.emailService, projectID, email.FlowVerification, emailAddr, emailRedirectTo)
		if emailRedirectTo != "" {
			slog.Warn("resend-verification: per_request_redirect_rejected", "project_id", projectID, "value", emailRedirectTo)
		} else {
			slog.Warn("resend-verification: no verification URL configured", "project_id", projectID)
		}
		return nil
	}

	if err := s.emailService.SendVerificationEmail(ctx, projectID, projectName, schemaName, userID, emailAddr, redirectURL); err != nil {
		slog.Error("failed to resend verification email", "error", err, "user_id", userID)
	}
	return nil
}

// SendPhoneOTP finds or creates a user by phone number and sends an OTP code.
func (s *AuthService) SendPhoneOTP(ctx context.Context, schemaName, projectID, phone string, config tenant.AuthConfig) error {
	if s.smsService == nil {
		return fmt.Errorf("sms not available: SMS provider not configured")
	}

	phone = strings.TrimSpace(phone)
	if phone == "" || phone[0] != '+' {
		return fmt.Errorf("phone must be in E.164 format (e.g., +33612345678)")
	}

	// Find or create user by phone number.
	var userID string
	createdUser := false // #845 event
	findQ := fmt.Sprintf(`SELECT id FROM %s.users WHERE phone = $1`, quoteIdent(schemaName))
	insertQ := fmt.Sprintf(
		`INSERT INTO %s.users (phone, metadata)
		 VALUES ($1, '{}'::jsonb)
		 RETURNING id`,
		quoteIdent(schemaName),
	)
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		e := tx.QueryRow(ctx, findQ, phone).Scan(&userID)
		if e == pgx.ErrNoRows {
			if config.DisableSignup {
				return errPhoneSignupSkipped
			}
			if e = tx.QueryRow(ctx, insertQ, phone).Scan(&userID); e != nil {
				return fmt.Errorf("create phone user: %w", e)
			}
			slog.Info("end-user created via phone otp", "schema", schemaName, "user_id", userID)
			createdUser = true
			return nil
		}
		if e != nil {
			return fmt.Errorf("find user by phone: %w", e)
		}
		return nil
	})
	if errors.Is(err, errPhoneSignupSkipped) {
		// Unknown phone and signup is off: answer as if the code was sent
		// (no SMS), so the reply doesn't reveal whether a number is
		// registered — same as the SMS cap below.
		slog.Info("phone otp skipped: unknown phone and signup is disabled", "project_id", projectID)
		return nil
	}
	if err != nil {
		return err
	}
	if createdUser {
		emitUserEvent(ctx, projectID, events.AuthUserCreated, User{ID: userID, Phone: &phone}, "phone")
	}

	// #227: per-project hourly SMS cap. Silent skip — the user attempt
	// returns 200 as if the OTP was sent; the WARN log is the
	// operator's signal that the project hit its SMS cap. (Surfacing
	// 429 to the caller would reveal whether their phone is in the
	// system, since unknown phones already return 200.)
	if err := s.checkSMSQuota(ctx, projectID, config); err != nil {
		slog.Warn("phone otp skipped: project hourly SMS quota exceeded",
			"project_id", projectID, "user_id", userID)
		return nil
	}

	if err := s.smsService.SendOTP(ctx, projectID, schemaName, userID, phone); err != nil {
		if config.DisableSignup {
			// An unknown number gets a quiet "sent" while signup is off;
			// a send error for a known number must look the same, or it
			// tells the caller the number is registered.
			slog.Error("phone otp send failed", "project_id", projectID, "user_id", userID, "error", err)
			return nil
		}
		return err
	}
	return nil
}

// VerifyPhoneOTP verifies a phone OTP code and returns an auth session.
func (s *AuthService) VerifyPhoneOTP(ctx context.Context, schemaName, jwtSecret, projectID string, config tenant.AuthConfig, phone, code string) (*AuthResponse, error) {
	if s.smsService == nil {
		return nil, fmt.Errorf("sms not available: SMS provider not configured")
	}

	phone = strings.TrimSpace(phone)
	code = strings.TrimSpace(code)

	// #233: verify is now bound to the phone number, so a wrong-code
	// attempt only exhausts the guess budget on that specific phone's
	// active token rather than sweeping the whole tenant's active
	// phone-OTP set.
	userID, err := s.smsService.VerifyOTP(ctx, schemaName, phone, code)
	if err != nil {
		return nil, err
	}

	// Load the user and confirm phone.
	var user User
	var metadataJSON []byte
	var bannedAt *time.Time
	var hasPassword bool
	updateQ := fmt.Sprintf(
		`UPDATE %s.users SET phone_confirmed_at = COALESCE(phone_confirmed_at, now()), last_sign_in_at = now(), updated_at = now()
		 WHERE id = $1
		 RETURNING id, email, phone, display_name, avatar_url, metadata, banned_at, email_confirmed_at, password_hash IS NOT NULL, created_at, updated_at`,
		quoteIdent(schemaName),
	)
	upsertIdentityQ := fmt.Sprintf(
		`INSERT INTO %s.user_identities (user_id, provider, provider_user_id, last_sign_in_at)
		 VALUES ($1, 'phone', $2, now())
		 ON CONFLICT (provider, provider_user_id) DO UPDATE SET last_sign_in_at = now(), updated_at = now()`,
		quoteIdent(schemaName),
	)
	err = s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, updateQ, userID).
			Scan(&user.ID, &user.Email, &user.Phone, &user.DisplayName, &user.AvatarURL, &metadataJSON, &bannedAt, &user.EmailConfirmedAt, &hasPassword, &user.CreatedAt, &user.UpdatedAt); e != nil {
			return fmt.Errorf("load phone user: %w", e)
		}
		_ = json.Unmarshal(metadataJSON, &user.Metadata)
		if bannedAt != nil {
			return nil
		}
		// Same rule as SignIn / RefreshToken (#806); rolls back the
		// phone confirmation + last_sign_in_at above.
		if emailConfirmationPending(config.RequireEmailConfirmation, hasPassword, user.EmailConfirmedAt) {
			return ErrEmailNotConfirmed
		}
		_, _ = tx.Exec(ctx, upsertIdentityQ, user.ID, phone)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if bannedAt != nil {
		return nil, fmt.Errorf("account suspended")
	}

	slog.Info("end-user signed in via phone otp", "schema", schemaName, "user_id", user.ID)

	// Use email for JWT subject; fall back to phone if no email.
	jwtSubject := user.EmailString()
	if jwtSubject == "" && user.Phone != nil {
		jwtSubject = *user.Phone
	}

	sessionDurationSecs := config.SessionDurationSeconds()
	accessToken, expiresIn, err := generateAccessToken(user.ID, jwtSubject, projectID, jwtSecret, sessionDurationSecs)
	if err != nil {
		return nil, err
	}

	refreshToken, err := s.createRefreshToken(ctx, schemaName, user.ID)
	if err != nil {
		return nil, err
	}

	return &AuthResponse{
		AccessToken:  accessToken,
		TokenType:    "bearer",
		ExpiresIn:    expiresIn,
		RefreshToken: refreshToken,
		User:         user,
	}, nil
}

// recordRedirectSkip logs an auth email skipped because its redirect URL
// was rejected (a per-request emailRedirectTo not in redirect_urls) or
// none is configured for the flow.
func recordRedirectSkip(ctx context.Context, es *email.EmailService, projectID, flow, to, requested string) {
	if requested != "" {
		es.RecordSkipped(ctx, projectID, flow, to, email.ReasonRedirectRejected, redirectForLog(requested))
		return
	}
	es.RecordSkipped(ctx, projectID, flow, to, email.ReasonNoRedirect, "")
}

// recordLookupSkip logs an auth email skipped because the user lookup
// failed: no such user, or (anything else) an internal error — never
// "no user" for a user that may well exist.
func recordLookupSkip(ctx context.Context, es *email.EmailService, projectID, flow, to string, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		es.RecordSkipped(ctx, projectID, flow, to, email.ReasonNoUser, "")
		return
	}
	slog.Error("auth email: user lookup failed", "project_id", projectID, "flow", flow, "error", err)
	es.RecordSkipped(ctx, projectID, flow, to, email.ReasonInternal, "The user lookup failed.")
}

// redirectForLog keeps the scheme, host and path of a rejected redirect
// URL — what's needed to compare it with the allowlist — and drops the
// query and fragment (tokens, personal data).
func redirectForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "(not a valid absolute URL)"
	}
	out := u.Scheme + "://" + u.Host + u.EscapedPath()
	if len(out) > 200 {
		out = out[:200] + "…"
	}
	return out
}
