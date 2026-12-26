// Package auth provides authentication middleware and helpers for the Eurobase platform.
package auth

import (
	"context"
	"time"
)

// contextKey is a type-safe key for context values in this package.
type contextKey int

const claimsKey contextKey = iota

// Auth provenance constants for Claims.LoginVia. Any other value
// (including empty for pre-fix tokens minted before login_via was
// introduced) is treated as "password" — the safe default when
// enforcing sso_required-org access.
const (
	LoginViaPassword = "password"
	LoginViaSSO      = "sso"
	// LoginViaPasskey: passkey-only sign-in or password → passkey
	// step-up (#621). Not accepted by organizations.sso_required —
	// only LoginViaSSO for the matching org is — except for a
	// superadmin whose account passes VerifySuperadminPasskeyBypass
	// (tenant.ClaimsSatisfySSOFor).
	LoginViaPasskey = "passkey"
	// LoginViaPAT: a personal access token (set by PATService.Validate).
	// Tokens are handed to tools; account- and org-level actions refuse
	// them (RequireConsoleSession).
	LoginViaPAT = "pat"
	// LoginViaOAuth: developer-account sign-in via a social provider
	// (GitHub #1135 / Google #1136). Like password/passkey it does NOT
	// satisfy an organization's sso_required (only LoginViaSSO does), which
	// the "treated as password" default above already enforces.
	LoginViaOAuth = "oauth"
)

// Claims holds the authenticated user's identity extracted from a JWT.
type Claims struct {
	Subject      string // Platform user ID (UUID from platform_users.id)
	Email        string // User email
	IsSuperadmin bool   // Platform-wide admin. Granted via platform_users.is_superadmin.
	// LoginVia records how this session was authenticated. Set at JWT
	// mint time. Missing / empty on pre-fix tokens; enforcement code
	// must treat that case as LoginViaPassword (safe default).
	LoginVia string
	// SsoOrgID is the org id this session authenticated against via
	// SSO. Non-empty only when LoginVia = LoginViaSSO. Enforcement of
	// organizations.sso_required accepts the session only when
	// SsoOrgID matches the target org.
	SsoOrgID string
	// IssuedAt is the JWT iat. Zero for PATs. Used by the passkey
	// re-auth window (a fresh session may manage passkeys without
	// re-entering the password).
	IssuedAt time.Time
	// PATID is the personal access token's id when the request used one.
	PATID string
	// PATProjectID / PATRole scope a project-scoped token (#702): it works
	// only for that project, with at most that role (capped by the
	// creator's current role in tenant.CallerProjectRole). Both empty for
	// a legacy account-wide token and for console sessions.
	PATProjectID string
	PATRole      string
}

// ClaimsFromContext extracts the authenticated claims from the request context.
// Returns nil, false if no claims are present (i.e. unauthenticated request).
func ClaimsFromContext(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(claimsKey).(*Claims)
	return c, ok
}

// contextWithClaims stores the claims in the given context (internal use).
func contextWithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsKey, c)
}

// ContextWithClaims stores the claims in the given context.
// Exported for use in test auth middleware.
func ContextWithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsKey, c)
}
