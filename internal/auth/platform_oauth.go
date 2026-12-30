package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/eurobase/euroback/internal/mailaddr"
	"github.com/eurobase/euroback/internal/oauth"
)

// Developer-account OAuth sign-in (GitHub #1135, Google #1136). This is the
// console/platform account's own social login — distinct from the per-tenant
// end-user OAuth (internal/enduser), which signs in a customer's APP users.
//
// Security model mirrors the end-user path's post-GHSA-269x-fqhj-x9jq rule:
// an OAuth identity is NEVER auto-linked to an existing account by matching
// email. We find the account by (provider, provider_user_id); if that's new
// and the email already belongs to an account, we refuse and tell the user
// to sign in with their existing method and link the provider from settings.
// Only a genuinely new email creates an account. The session is minted
// through generatePlatformJWT (login_via=oauth), the single chokepoint that
// refuses suspended accounts, and oauth does not satisfy an org's
// sso_required (treated as password by enforcement).
//
// MFA: OAuth is a browser redirect, so the callback can't pause for a
// passkey step-up the way the JSON password path does. To avoid any chance
// of bypassing MFA, an account that has passkeys is refused the OAuth path
// (ErrOAuthMFARequired) — it must sign in with email + passkey. OAuth+MFA is
// a follow-up.

const platformOAuthStateTTL = 10 * time.Minute

var (
	// ErrOAuthNotEnabled: the provider isn't configured on this gateway.
	ErrOAuthNotEnabled = errors.New("this sign-in method is not available")
	// ErrOAuthAccountExists: the email already belongs to an account, so we
	// won't silently link the provider to it (takeover guard). The message
	// deliberately does NOT mention linking from settings — that flow isn't
	// built yet (follow-up); restore the "then link …" wording once it is.
	ErrOAuthAccountExists = errors.New("an account with this email already exists — please sign in with your email instead")
	// ErrOAuthMFARequired: the account has passkey MFA; OAuth can't step up
	// mid-redirect, so it's refused rather than allowed to bypass MFA.
	ErrOAuthMFARequired = errors.New("this account uses passkey two-factor sign-in — sign in with your email and passkey")
	// ErrOAuthNoEmail: the provider returned no usable (verified) email.
	ErrOAuthNoEmail = errors.New("your provider account has no verified email we can use")
)

// PlatformOAuthProvider holds one provider's app credentials.
type PlatformOAuthProvider struct {
	ClientID     string
	ClientSecret string
}

type platformOAuthConfig struct {
	providers       map[string]PlatformOAuthProvider // keyed by provider name
	redirectBaseURL string                           // gateway public base, e.g. https://api.eurobase.app (the callback lives here)
	consoleURL      string                           // console base, e.g. https://console.eurobase.app (where the token/error is handed back)
}

// EnablePlatformOAuth wires developer-account OAuth. providers maps a
// provider name ("github","google") to its app credentials; redirectBaseURL
// is the gateway's public URL (the provider redirect_uri is built from it)
// and consoleURL is where the callback sends the browser with the session.
// A nil/empty providers map leaves OAuth off.
func (s *PlatformAuthService) EnablePlatformOAuth(providers map[string]PlatformOAuthProvider, redirectBaseURL, consoleURL string) {
	live := map[string]PlatformOAuthProvider{}
	for name, p := range providers {
		if p.ClientID == "" || p.ClientSecret == "" {
			continue
		}
		if _, err := oauth.Get(name); err != nil {
			slog.Warn("platform oauth: skipping unknown provider", "provider", name)
			continue
		}
		live[name] = p
	}
	if len(live) == 0 {
		return
	}
	s.oauth = &platformOAuthConfig{
		providers:       live,
		redirectBaseURL: strings.TrimRight(redirectBaseURL, "/"),
		consoleURL:      strings.TrimRight(consoleURL, "/"),
	}
}

// PlatformOAuthEnabled reports whether provider is configured.
func (s *PlatformAuthService) PlatformOAuthEnabled(provider string) bool {
	if s.oauth == nil {
		return false
	}
	_, ok := s.oauth.providers[provider]
	return ok
}

// PlatformOAuthProviderNames lists the enabled providers (for the console to
// decide which buttons to show).
func (s *PlatformAuthService) PlatformOAuthProviderNames() []string {
	if s.oauth == nil {
		return nil
	}
	names := make([]string, 0, len(s.oauth.providers))
	for name := range s.oauth.providers {
		names = append(names, name)
	}
	return names
}

func (s *PlatformAuthService) oauthRedirectURI(provider string) string {
	return s.oauth.redirectBaseURL + "/platform/auth/oauth/" + provider + "/callback"
}

// signOAuthState returns a stateless, HMAC-signed CSRF state binding the
// provider and an expiry — no DB row, like the passkey login challenge.
func (s *PlatformAuthService) signOAuthState(provider string) (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	payload := struct {
		P string `json:"p"`
		N string `json:"n"`
		E int64  `json:"e"`
	}{provider, hex.EncodeToString(nonce), time.Now().Add(platformOAuthStateTTL).Unix()}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(b)
	sig := s.oauthStateMAC(body)
	return body + "." + sig, nil
}

func (s *PlatformAuthService) oauthStateMAC(body string) string {
	mac := hmac.New(sha256.New, s.jwtSecret)
	mac.Write([]byte("eurobase/platform-oauth-state/" + body))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verifyOAuthState checks the signature and expiry and returns the bound
// provider.
func (s *PlatformAuthService) verifyOAuthState(state string) (string, error) {
	body, sig, ok := strings.Cut(state, ".")
	if !ok {
		return "", errors.New("malformed state")
	}
	if !hmac.Equal([]byte(sig), []byte(s.oauthStateMAC(body))) {
		return "", errors.New("bad state signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return "", err
	}
	var p struct {
		P string `json:"p"`
		N string `json:"n"`
		E int64  `json:"e"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", err
	}
	if time.Now().Unix() > p.E {
		return "", errors.New("state expired")
	}
	return p.P, nil
}

// BuildOAuthAuthorizeURL returns the provider authorize URL (with a fresh
// signed state) to redirect the browser to.
func (s *PlatformAuthService) BuildOAuthAuthorizeURL(provider string) (string, error) {
	if !s.PlatformOAuthEnabled(provider) {
		return "", ErrOAuthNotEnabled
	}
	p, err := oauth.Get(provider)
	if err != nil {
		return "", err
	}
	state, err := s.signOAuthState(provider)
	if err != nil {
		return "", err
	}
	cfg := s.oauth.providers[provider]
	return p.AuthURL(oauth.AuthURLConfig{
		ClientID:    cfg.ClientID,
		RedirectURL: s.oauthRedirectURI(provider),
		State:       state,
	}), nil
}

// CompleteOAuthSignIn exchanges the authorization code with the provider and
// resolves it to a platform session (or a typed refusal).
func (s *PlatformAuthService) CompleteOAuthSignIn(ctx context.Context, provider, code string) (*PlatformAuthResponse, error) {
	if !s.PlatformOAuthEnabled(provider) {
		return nil, ErrOAuthNotEnabled
	}
	p, err := oauth.Get(provider)
	if err != nil {
		return nil, err
	}
	cfg := s.oauth.providers[provider]
	userInfo, err := p.ExchangeCode(ctx, oauth.ExchangeConfig{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		Code:         code,
		RedirectURL:  s.oauthRedirectURI(provider),
	})
	if err != nil {
		return nil, fmt.Errorf("oauth exchange failed: %w", err)
	}
	return s.oauthUpsertAndIssue(ctx, provider, userInfo)
}

// oauthUpsertAndIssue is the find-or-create/link-refuse + MFA + mint core,
// split out from the provider exchange so it can be unit-tested with a
// synthetic UserInfo.
func (s *PlatformAuthService) oauthUpsertAndIssue(ctx context.Context, provider string, userInfo *oauth.UserInfo) (*PlatformAuthResponse, error) {
	email := strings.ToLower(strings.TrimSpace(userInfo.Email))
	if email == "" {
		return nil, ErrOAuthNoEmail
	}

	// 1. Known identity → that's the account.
	var userID, userEmail string
	var isSuperadmin bool
	err := s.pool.QueryRow(ctx,
		`SELECT u.id, u.email, COALESCE(u.is_superadmin, false)
		   FROM platform_user_identities i
		   JOIN platform_users u ON u.id = i.platform_user_id
		  WHERE i.provider = $1 AND i.provider_user_id = $2`,
		provider, userInfo.ProviderID,
	).Scan(&userID, &userEmail, &isSuperadmin)
	switch {
	case err == nil:
		if resp, refused, rerr := s.oauthRefuseIfMFA(ctx, userID); rerr != nil || refused {
			return resp, rerr
		}
		_, _ = s.pool.Exec(ctx,
			`UPDATE platform_user_identities SET last_sign_in_at = now(), updated_at = now(), identity_data = $3
			  WHERE provider = $1 AND provider_user_id = $2`,
			provider, userInfo.ProviderID, oauthIdentityData(userInfo))
		_, _ = s.pool.Exec(ctx, `UPDATE platform_users SET last_sign_in_at = now() WHERE id = $1`, userID)
		slog.Info("platform user signed in via oauth", "user_id", userID, "provider", provider)
		return s.oauthIssue(ctx, userID, userEmail, isSuperadmin)
	case errors.Is(err, pgx.ErrNoRows):
		// fall through to create
	default:
		return nil, fmt.Errorf("query oauth identity: %w", err)
	}

	// 2. New identity. Never auto-link to an existing account (GHSA): if the
	// inbox already has an account (or a suspended one), refuse — the user
	// signs in with their existing method and links from settings. Same
	// generic message either way so it doesn't reveal a suspension.
	if taken, suspended := s.mailboxAccounts(ctx, email); taken || suspended {
		slog.Warn("platform oauth blocked — email already registered", "provider", provider, "domain", signupEmailDomain(email))
		return nil, ErrOAuthAccountExists
	}

	// 3. Genuinely new. Apply the signup guards that matter here (reserved
	// test domains; allowlist/waitlist). The proof-of-work challenge, the
	// MX check and the disposable-domain blocklist are deliberately not on
	// this path — the email came verified from GitHub/Google, which already
	// gate bots and undeliverable addresses.
	if mailaddr.IsReserved(email) {
		return nil, ErrOAuthAccountExists
	}
	if !s.AllowPublicSignup && !s.allowlisted(ctx, email) {
		return nil, &WaitlistError{Email: email}
	}

	var displayName *string
	if userInfo.Name != "" {
		displayName = &userInfo.Name
	}
	identityData := oauthIdentityData(userInfo)

	err = pgxTx(ctx, s.pool, func(tx pgx.Tx) error {
		if ierr := tx.QueryRow(ctx,
			`INSERT INTO platform_users (email, display_name, email_confirmed_at)
			 VALUES ($1, $2, now())
			 RETURNING id, COALESCE(is_superadmin, false)`,
			email, displayName,
		).Scan(&userID, &isSuperadmin); ierr != nil {
			return fmt.Errorf("create oauth account: %w", ierr)
		}
		if _, ierr := tx.Exec(ctx,
			`INSERT INTO platform_user_identities (platform_user_id, provider, provider_user_id, email, identity_data, last_sign_in_at)
			 VALUES ($1, $2, $3, $4, $5, now())`,
			userID, provider, userInfo.ProviderID, email, identityData,
		); ierr != nil {
			return fmt.Errorf("link oauth identity: %w", ierr)
		}
		// Onboarding drip, same as password signup (best effort, in-tx).
		if s.dripEnqueuer != nil {
			if derr := s.dripEnqueuer(ctx, tx, userID, time.Now()); derr != nil {
				return fmt.Errorf("enqueue onboarding: %w", derr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slog.Info("platform user signed up via oauth", "user_id", userID, "provider", provider)
	return s.oauthIssue(ctx, userID, email, isSuperadmin)
}

// oauthRefuseIfMFA returns refused=true (with ErrOAuthMFARequired) when the
// account has passkeys, so the OAuth redirect flow can't bypass MFA. Fails
// closed on a lookup error.
func (s *PlatformAuthService) oauthRefuseIfMFA(ctx context.Context, userID string) (resp *PlatformAuthResponse, refused bool, err error) {
	if !s.passkeysEnabled() {
		return nil, false, nil
	}
	n, cerr := s.passkeys.CountCredentials(ctx, userID)
	if cerr != nil {
		return nil, true, fmt.Errorf("check passkeys: %w", cerr)
	}
	if n > 0 {
		return nil, true, ErrOAuthMFARequired
	}
	return nil, false, nil
}

func (s *PlatformAuthService) oauthIssue(ctx context.Context, userID, email string, isSuperadmin bool) (*PlatformAuthResponse, error) {
	token, expiresIn, err := s.generatePlatformJWT(ctx, userID, email, isSuperadmin, LoginViaOAuth, "")
	if err != nil {
		return nil, err // includes ErrAccountSuspended from the chokepoint
	}
	return &PlatformAuthResponse{
		AccessToken: token,
		TokenType:   "bearer",
		ExpiresIn:   expiresIn,
		User:        PlatformUser{ID: userID, Email: email},
	}, nil
}

func oauthIdentityData(u *oauth.UserInfo) string {
	b, _ := json.Marshal(map[string]string{"email": u.Email, "name": u.Name, "picture": u.AvatarURL})
	return string(b)
}

// pgxTx runs fn in a transaction, committing on success and rolling back on
// error.
func pgxTx(ctx context.Context, pool pgxPool, fn func(pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// pgxPool is the slice of *pgxpool.Pool this file uses (eases testing).
type pgxPool interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}
