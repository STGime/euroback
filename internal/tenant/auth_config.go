package tenant

import (
	"encoding/json"
	"fmt"
	"github.com/eurobase/euroback/internal/locale"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ProviderConfig defines settings for a single auth provider.
type ProviderConfig struct {
	Enabled bool `json:"enabled"`
}

// OAuthProviderConfig holds the settings for a social login provider.
//
// ClientSecret is only populated on incoming requests (when the user sets or
// changes the secret). The secret is never persisted to auth_config JSONB —
// it is stored encrypted in the project vault at key "oauth.{provider}.client_secret".
// SecretSet indicates whether a secret exists in the vault (used in API responses
// so the UI can display "secret configured" without ever sending the value).
type OAuthProviderConfig struct {
	Enabled      bool   `json:"enabled"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	SecretSet    bool   `json:"secret_set,omitempty"`
	// Apple-specific fields (ignored by other providers).
	TeamID string `json:"team_id,omitempty"`
	KeyID  string `json:"key_id,omitempty"`
	// Microsoft-specific (ignored by other providers). Empty, "common",
	// "organizations", or "consumers" enable multi-tenant login; a specific
	// Entra tenant GUID locks sign-in to one organisation.
	TenantID string `json:"tenant_id,omitempty"`
}

// AuthConfig holds the per-project authentication configuration.
type AuthConfig struct {
	Providers                map[string]ProviderConfig      `json:"providers"`
	OAuthProviders           map[string]OAuthProviderConfig `json:"oauth_providers,omitempty"`
	PasswordMinLength        int                            `json:"password_min_length"`
	RequireEmailConfirmation bool                           `json:"require_email_confirmation"`
	SessionDuration          string                         `json:"session_duration"`
	RedirectURLs             []string                       `json:"redirect_urls"`
	// CORSOrigins are browser origins permitted to call this project's
	// API endpoints. Format: scheme + host + optional :port, no path.
	// Examples: "http://localhost:3000", "https://app.example.com".
	// The platform's own origins (eurobase.app, *.eurobase.app, plus any
	// gateway-configured ALLOWED_ORIGINS) are always allowed regardless
	// of this setting; this list is purely additive for tenant-owned
	// browser apps. Empty list = same as default (platform origins only).
	CORSOrigins []string `json:"cors_origins,omitempty"`

	// RateLimits is the per-project override block for the Supabase-style
	// Rate Limits page (#224). Pointer (and `omitempty`) so an absent
	// sub-object reads as "use defaults" rather than "all zeros". Each
	// knob inside is also optional — zero means "use the default for
	// this knob only", so a project can override only the values it
	// cares about. See DefaultRateLimits and EffectiveRateLimits below.
	RateLimits *RateLimits `json:"rate_limits,omitempty"`

	// ── Email-flow redirect URLs (#258, part of #257) ──
	//
	// These three URLs point at the TENANT'S OWN APP — not Eurobase's
	// console. The verification/reset/magic-link email carries a
	// `?token=...` query parameter to whichever of these is
	// configured; the tenant's app reads the token and calls the SDK's
	// `verifyEmail(token)` / `resetPassword(token, newPassword)` /
	// `signInWithMagicLink(token)`.
	//
	// Each URL MUST be a member of RedirectURLs (the existing per-project
	// URL allowlist); the platform rejects PATCH / signup calls that
	// reference a URL not on that list, same shape as the Supabase
	// site_url / additional_redirect_urls contract.
	//
	// Backend resolution order (per SDK call, e.g. signUp):
	//   1. per-request `email_redirect_to` in the SDK call, or
	//   2. this per-project default, or
	//   3. 400 with a clear "configure email_verification_url" error.
	// The previously-shipped default of `{consoleURL}/verify-email` is
	// no longer used — that route never existed and the flow was
	// broken. See #257 for the investigation.
	EmailVerificationURL string `json:"email_verification_url,omitempty"`
	PasswordResetURL     string `json:"password_reset_url,omitempty"`
	MagicLinkURL         string `json:"magic_link_url,omitempty"`

	// AppName is the product name shown to end users in auth emails
	// (subject and body). Empty = the project name. Plain text, at most
	// MaxAppNameLength characters, no control characters.
	AppName string `json:"app_name,omitempty"`

	// EmailLocale is the project's default language for auth emails to its
	// app users, used when neither the user's stored language nor the
	// request names a supported one; it beats the browser's language (see
	// internal/locale). Empty = Automatic: the browser's language, else
	// English.
	EmailLocale string `json:"email_locale,omitempty"`

	// SendWelcomeEmail sends the "welcome" template once to each new app
	// user whose account is ready to use: right after signup when email
	// confirmation is off, else when they confirm their address (also by
	// magic link or password reset), and on the first OAuth sign-in. Off
	// by default. Users already confirmed when it's switched on, users
	// without an email address (phone) and users the project creates as
	// confirmed (console, admin API, import) get none; a user who is still
	// unconfirmed gets it when they confirm.
	SendWelcomeEmail bool `json:"send_welcome_email,omitempty"`

	// Passkeys is the per-project WebAuthn (passkey) config (#630). nil or
	// disabled = off. When enabled, RPID is the relying-party id — the
	// registrable domain of the TENANT'S app (e.g. "app.example.com", or
	// "localhost" for dev) — and Origins the full origins allowed to run
	// ceremonies (e.g. "https://app.example.com"); every origin's host must
	// equal RPID or be a subdomain of it. A passkey is cryptographically
	// bound to RPID at creation, so changing RPID orphans every enrolled
	// end-user credential — treat it as permanent.
	Passkeys *PasskeyConfig `json:"passkeys,omitempty"`

	// DisableSignup turns off public signup: password signup, OAuth and
	// phone OTP no longer create new users (existing users keep signing
	// in). The Admin users API and batch import still create users, so a
	// project can run invitation-only. False (the default) = open signup.
	DisableSignup bool `json:"disable_signup,omitempty"`
}

// PasskeyConfig is the per-project WebAuthn relying-party config (#630).
type PasskeyConfig struct {
	Enabled bool     `json:"enabled"`
	RPID    string   `json:"rp_id,omitempty"`
	Origins []string `json:"origins,omitempty"`
}

// RateLimits is the per-project overrides surface for the Rate Limits page
// (#224 umbrella). Every field is a "zero means default" override — see
// EffectiveRateLimits for the merge.
//
// The platform also enforces per-identifier anti-brute-force counters
// (signin failures, forgot-password, magic-link, resend-verify, phone
// OTP) at platform-wide defaults; those are NOT exposed here because the
// Supabase Rate Limits page deliberately doesn't surface them — they're
// security floors, not knobs.
type RateLimits struct {
	// SignupSigninPer5MinPerIP gates the per-IP request volume on
	// /v1/auth/signup and /v1/auth/signin together. The per-email
	// signin-failure counter is a separate axis (anti-brute-force, not
	// surfaced) and continues to apply.
	SignupSigninPer5MinPerIP int `json:"signup_signin_per_5min_per_ip,omitempty"`

	// TokenRefreshPer5MinPerIP gates POST /v1/auth/refresh per IP.
	// Wired in #226.
	TokenRefreshPer5MinPerIP int `json:"token_refresh_per_5min_per_ip,omitempty"`

	// TokenVerificationPer5MinPerIP gates the OTP verify + magic-link
	// verify endpoints per IP. Wired in #226.
	TokenVerificationPer5MinPerIP int `json:"token_verification_per_5min_per_ip,omitempty"`

	// EmailsPerHour caps platform-side outbound emails per project per
	// rolling hour, regardless of trigger (verification, password reset,
	// magic link, raw). Wired in #227.
	EmailsPerHour int `json:"emails_per_hour,omitempty"`

	// SMSPerHour caps platform-side outbound SMS per project per
	// rolling hour. Wired in #227.
	SMSPerHour int `json:"sms_per_hour,omitempty"`

	// TrustProxy controls whether the per-project rate limiter keys off
	// the leftmost X-Forwarded-For entry (true) or the TCP peer (false).
	// Enforced by ratelimit.ClientIPForProject (#228).
	//
	// *bool, not bool, so we can tell "user explicitly set false" apart
	// from "field absent → use platform default". With a plain bool,
	// any project that ever saved a RateLimits sub-object without a
	// trust_proxy field would lock in `false` regardless of what the
	// platform default later said. The pointer keeps the override
	// honest — nil means "I haven't decided; pick the platform's
	// answer". EffectiveRateLimits guarantees the pointer is non-nil
	// in its return value, so callers can dereference safely.
	//
	// ── The two-direction trade-off ──
	//
	// The choice between `true` and `false` here trades one failure
	// mode for the opposite one — the right answer depends on the
	// deployment, and "safe by default" depends on which side you're
	// most worried about.
	//
	// TrustProxy = true (key on leftmost XFF):
	//   * Correct only if **exactly one trusted hop authoritatively
	//     overwrites XFF with the real client IP**. nginx-ingress with
	//     `use-forwarded-headers: false` does exactly that.
	//   * Gives true per-end-user keying — the published
	//     "per-IP" knob means what the UI says.
	//   * Failure mode: if the chain APPENDS to XFF (typical with
	//     `use-forwarded-headers: true`, sometimes needed to recover
	//     the client IP through a load balancer), leftmost-XFF is
	//     client-controlled. An attacker rotating the header bypasses
	//     every per-IP gate.
	//
	// TrustProxy = false (key on TCP peer):
	//   * Safe under any XFF configuration — no infra assumption.
	//   * Failure mode: in deployments that pre-aggregate behind a
	//     controlled hop (every Eurobase prod request comes through
	//     one nginx pod), `r.RemoteAddr` is the same value for every
	//     request. The "per-IP" gate effectively becomes per-project
	//     total — a 9-person office team can't all sign up in the
	//     same hour.
	//
	// ── Why the Eurobase default is false (for now) ──
	//
	// The default-true correctness depends on the Scaleway LB ↔
	// nginx-ingress XFF behavior — none of which is declared in this
	// repo (the Ingress YAML only sets ssl-redirect and proxy-body-
	// size; there's no controller ConfigMap or LB-side proxy-protocol
	// annotation). Until that's verified empirically in prod, shipping
	// `true` as the default would lean on an assumption we haven't
	// confirmed: if a future operator (or a never-noticed current
	// config) flips `use-forwarded-headers: true`, every per-IP gate
	// becomes a header-rotation bypass without anything in code
	// changing.
	//
	// So we ship `false`, accept the per-project-total degradation,
	// and track the proper flip in a follow-up: verify what XFF the
	// gateway actually receives, document the required ingress + LB
	// config as a hard precondition, then re-default to true. The
	// long-term hardening is a trusted-hop-count / known-proxy-CIDR
	// strategy that's robust to both extra hops and header forgery;
	// the same follow-up covers that.
	//
	// Projects that know their deployment trusts XFF can opt in today
	// by setting `"trust_proxy": true` in auth_config; the console UI
	// in #229 will surface this choice with the same trade-off
	// written out.
	TrustProxy *bool `json:"trust_proxy,omitempty"`

	// TrustedProxyHops is the number of trusted reverse-proxy hops
	// between the internet and the gateway. Only consulted when
	// TrustProxy=true. Consumed by ratelimit.ClientIPForProject
	// (#238).
	//
	// The extractor picks the XFF entry at index
	// `len(entries) - TrustedProxyHops` (0-indexed). Any entries to
	// the LEFT of that index are treated as client-controlled and
	// discarded. This is the difference between the old
	// leftmost-XFF behaviour (client can prepend arbitrary entries
	// and win) and the rightmost-with-known-N behaviour (client
	// entries get pushed out of the trusted window).
	//
	// Two supported chain shapes for Eurobase:
	//   * TrustedProxyHops = 1 (default) — canonical shape when
	//     nginx-ingress runs with `use-forwarded-headers: false` and
	//     writes a single XFF entry containing the client IP (from
	//     Scaleway LB proxy-protocol v2 or direct connection).
	//   * TrustedProxyHops = 2 — when Scaleway LB and nginx both
	//     append their view of the source to XFF (LB appends the
	//     real client, nginx appends the LB's IP). Requires
	//     `use-forwarded-headers: true` on nginx.
	//
	// Fewer observed entries than TrustedProxyHops → fail-closed to
	// TCP peer. This catches direct-to-gateway requests (which
	// shouldn't happen through our infra) and header-strip attacks.
	//
	// *int, not int, for the same "distinguish absent from explicit
	// zero" reason as TrustProxy. Zero is not a valid value (would
	// index out of bounds); the merge in EffectiveRateLimits fills
	// nil with the platform default.
	TrustedProxyHops *int `json:"trusted_proxy_hops,omitempty"`
}

// DefaultRateLimits returns the platform-wide defaults applied when a
// project hasn't overridden a knob.
//
// Most numbers mirror Supabase's published defaults. Two deliberate
// divergences:
//
//   - SignupSigninPer5MinPerIP = 8 (not 30): held at the interim
//     ~96/h floor while EmailsPerHour enforcement is parked behind
//     the BYO-SMTP feature in #235. Bumps to 30 when that lands.
//
// TrustProxy ships as false (Supabase parity, safe-by-default). In
// Eurobase's deployment a true default would key off the nginx-ingress
// XFF rewrite — and *if* `use-forwarded-headers: true` is set anywhere
// in the Scaleway-LB → nginx chain, leftmost XFF becomes
// client-controlled and every per-IP gate becomes header-rotation-
// bypassable. A separate follow-up issue tracks empirically verifying
// the chain's XFF behavior in prod; once confirmed safe, the default
// can flip via the console (or this constant). Project owners who know
// their deployment trusts XFF can opt in today — see the TrustProxy
// field comment for the precondition.
//
// SMSPerHour IS enforced — projects bring their own GatewayAPI budget
// via configuration so a per-project cap is a real safeguard, not a
// self-DoS. EmailsPerHour exists for UI surfacing but has no code
// path consuming it today; #235 unblocks email enforcement.
func DefaultRateLimits() RateLimits {
	falseVal := false
	// TrustedProxyHops = 1 matches the current prod chain shape
	// documented in the field comment: nginx-ingress with
	// `use-forwarded-headers: false` writes exactly one XFF entry.
	// If prod is ever reconfigured (LB append + nginx append =
	// 2 hops), projects override via the console. The default stays
	// on the safer single-hop assumption.
	oneHop := 1
	return RateLimits{
		SignupSigninPer5MinPerIP:      8,
		TokenRefreshPer5MinPerIP:      150,
		TokenVerificationPer5MinPerIP: 30,
		EmailsPerHour:                 2,
		SMSPerHour:                    30,
		TrustProxy:                    &falseVal,
		TrustedProxyHops:              &oneHop,
	}
}

// MaxRateLimits are the per-project ceilings on user-configurable
// overrides. Values above these are refused by
// UpdateAuthConfig → ValidateRateLimits. Ops can lift a specific
// project by SQL-editing projects.auth_config directly (same escape
// hatch used elsewhere) when a real enterprise case needs headroom.
//
// The numbers are deliberately conservative — high enough for busy
// legitimate use, low enough that a mis-set knob (or a compromised
// tenant admin token) can't burn platform budget or take the whole
// per-IP defence off.
//
//   - SMSPerHour = 10: GatewayAPI ~€0.05/SMS → ceiling of €0.50/h per
//     project. Real limit is per-hour, so a project setting max=10
//     is capped at 240/day and 7 200/month worst case.
//   - TokenRefreshPer5MinPerIP = 500: 100/min per IP. Above any
//     realistic SDK refresh cadence; still catches runaway retry loops.
//   - TokenVerificationPer5MinPerIP = 150: 30/min per IP. Preserves
//     brute-force resistance on 6-digit OTPs (~1M combinations).
//   - SignupSigninPer5MinPerIP = 30: 6/min per IP. Enough headroom for
//     a shared-IP office; below the threshold at which a single IP can
//     bot-farm mass signups.
//   - EmailsPerHour: no cap here today — the field is hidden from the
//     UI (enforcement parked behind #235). When enforcement lands the
//     cap will be added here at ~1000.
type maxRateLimits struct {
	SMSPerHour                    int
	TokenRefreshPer5MinPerIP      int
	TokenVerificationPer5MinPerIP int
	SignupSigninPer5MinPerIP      int
}

// MaxRateLimits exposes the ceilings so the console can render the
// same `max` attribute clients see enforced server-side. Keep the
// numbers in sync with the Svelte UI's rate-limits page.
func MaxRateLimits() (sms, tokenRefresh, tokenVerify, signupSignin int) {
	m := maxRateLimitsValues()
	return m.SMSPerHour, m.TokenRefreshPer5MinPerIP, m.TokenVerificationPer5MinPerIP, m.SignupSigninPer5MinPerIP
}

func maxRateLimitsValues() maxRateLimits {
	return maxRateLimits{
		SMSPerHour:                    10,
		TokenRefreshPer5MinPerIP:      500,
		TokenVerificationPer5MinPerIP: 150,
		SignupSigninPer5MinPerIP:      30,
	}
}

// ValidateRateLimits refuses any override above MaxRateLimits. Zero
// means "use platform default" and passes. Negative values are also
// refused — they can't legitimately mean anything.
//
// Called by TenantService.UpdateAuthConfig before persist. The
// console's client-side max attribute is a UX nicety; this is the
// actual enforcement point.
func ValidateRateLimits(rl *RateLimits) error {
	if rl == nil {
		return nil
	}
	max := maxRateLimitsValues()
	switch {
	case rl.SMSPerHour < 0:
		return fmt.Errorf("sms_per_hour: negative values not allowed")
	case rl.SMSPerHour > max.SMSPerHour:
		return fmt.Errorf("sms_per_hour: %d exceeds platform ceiling of %d", rl.SMSPerHour, max.SMSPerHour)
	case rl.TokenRefreshPer5MinPerIP < 0:
		return fmt.Errorf("token_refresh_per_5min_per_ip: negative values not allowed")
	case rl.TokenRefreshPer5MinPerIP > max.TokenRefreshPer5MinPerIP:
		return fmt.Errorf("token_refresh_per_5min_per_ip: %d exceeds platform ceiling of %d", rl.TokenRefreshPer5MinPerIP, max.TokenRefreshPer5MinPerIP)
	case rl.TokenVerificationPer5MinPerIP < 0:
		return fmt.Errorf("token_verification_per_5min_per_ip: negative values not allowed")
	case rl.TokenVerificationPer5MinPerIP > max.TokenVerificationPer5MinPerIP:
		return fmt.Errorf("token_verification_per_5min_per_ip: %d exceeds platform ceiling of %d", rl.TokenVerificationPer5MinPerIP, max.TokenVerificationPer5MinPerIP)
	case rl.SignupSigninPer5MinPerIP < 0:
		return fmt.Errorf("signup_signin_per_5min_per_ip: negative values not allowed")
	case rl.SignupSigninPer5MinPerIP > max.SignupSigninPer5MinPerIP:
		return fmt.Errorf("signup_signin_per_5min_per_ip: %d exceeds platform ceiling of %d", rl.SignupSigninPer5MinPerIP, max.SignupSigninPer5MinPerIP)
	}
	return nil
}

// EffectiveRateLimits returns the merged knobs: each zero-valued override
// in the project's stored config is filled from DefaultRateLimits. Safe to
// call on a config whose RateLimits field is nil.
//
// The returned value is guaranteed to have all int fields non-zero AND
// TrustProxy non-nil, so callers can read every field without nil checks.
// (TrustProxy is *bool in the storage shape so we can distinguish
// "explicit false" from "field absent"; the merge below collapses that
// distinction so the consumer never has to.)
func (c *AuthConfig) EffectiveRateLimits() RateLimits {
	defaults := DefaultRateLimits()
	if c == nil || c.RateLimits == nil {
		return defaults
	}
	out := *c.RateLimits
	if out.SignupSigninPer5MinPerIP == 0 {
		out.SignupSigninPer5MinPerIP = defaults.SignupSigninPer5MinPerIP
	}
	if out.TokenRefreshPer5MinPerIP == 0 {
		out.TokenRefreshPer5MinPerIP = defaults.TokenRefreshPer5MinPerIP
	}
	if out.TokenVerificationPer5MinPerIP == 0 {
		out.TokenVerificationPer5MinPerIP = defaults.TokenVerificationPer5MinPerIP
	}
	if out.EmailsPerHour == 0 {
		out.EmailsPerHour = defaults.EmailsPerHour
	}
	if out.SMSPerHour == 0 {
		out.SMSPerHour = defaults.SMSPerHour
	}
	if out.TrustProxy == nil {
		out.TrustProxy = defaults.TrustProxy
	}
	// TrustedProxyHops: nil OR explicit ≤0 both fall back to the
	// default. Zero would index out of bounds in the extractor; the
	// extractor also fails-closed for safety, but catching it in the
	// merge means the operator's console value ("0") gets the safer
	// interpretation rather than silently falling through.
	if out.TrustedProxyHops == nil || *out.TrustedProxyHops <= 0 {
		out.TrustedProxyHops = defaults.TrustedProxyHops
	}
	return out
}

// allowedSessionDurations is the set of valid session duration values.
var allowedSessionDurations = map[string]bool{
	"1h":   true,
	"24h":  true,
	"168h": true,
	"720h": true,
}

// DefaultAuthConfig returns the default auth configuration for new projects.
func DefaultAuthConfig() AuthConfig {
	return AuthConfig{
		Providers: map[string]ProviderConfig{
			"email_password": {Enabled: true},
		},
		PasswordMinLength:        8,
		RequireEmailConfirmation: false,
		SessionDuration:          "168h",
		RedirectURLs:             []string{"http://localhost:3000"},
		// Match RedirectURLs (issue #198): the scaffold targets a
		// localhost:3000 browser app, and an origin trusted to receive
		// OAuth redirects must also be CORS-allowed for API calls or
		// every fresh browser app hits an opaque CORS wall. Remote
		// sites cannot forge a localhost Origin header, so keeping
		// this entry on production projects is not an exposure.
		CORSOrigins: []string{"http://localhost:3000"},
	}
}

// Validate checks that the AuthConfig values are within allowed bounds.
// MaxAppNameLength caps AuthConfig.AppName (characters).
const MaxAppNameLength = 60

func (c *AuthConfig) Validate() error {
	c.EmailLocale = strings.TrimSpace(c.EmailLocale)
	if c.EmailLocale != "" {
		l := locale.Normalize(c.EmailLocale)
		if l == "" {
			return fmt.Errorf("email_locale must be one of %s", strings.Join(locale.Supported, ", "))
		}
		c.EmailLocale = l
	}
	c.AppName = strings.TrimSpace(c.AppName)
	if utf8.RuneCountInString(c.AppName) > MaxAppNameLength {
		return fmt.Errorf("app_name must be at most %d characters", MaxAppNameLength)
	}
	for _, r := range c.AppName {
		if unicode.IsControl(r) {
			return fmt.Errorf("app_name must not contain control characters or line breaks")
		}
	}

	if c.PasswordMinLength < 8 || c.PasswordMinLength > 128 {
		return fmt.Errorf("password_min_length must be between 8 and 128")
	}

	if !allowedSessionDurations[c.SessionDuration] {
		return fmt.Errorf("session_duration must be one of: 1h, 24h, 168h, 720h")
	}

	for _, rawURL := range c.RedirectURLs {
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("invalid redirect URL: %s", rawURL)
		}
	}

	// Each configured email-flow URL (#258) must be a member of
	// RedirectURLs. Same shape Supabase ships with `site_url` +
	// `additional_redirect_urls`; keeps the tenant from accidentally
	// pointing an email link at a host their own app doesn't own.
	for _, entry := range []struct {
		field string
		value string
	}{
		{"email_verification_url", c.EmailVerificationURL},
		{"password_reset_url", c.PasswordResetURL},
		{"magic_link_url", c.MagicLinkURL},
	} {
		if entry.value == "" {
			continue
		}
		if !c.isInRedirectAllowlist(entry.value) {
			return fmt.Errorf("%s must be in redirect_urls: %s", entry.field, entry.value)
		}
	}

	for _, raw := range c.CORSOrigins {
		// Loopback port wildcard ("http://localhost:*" et al.) is a valid
		// entry but doesn't parse as a URL (":*" is not a valid port), so
		// accept it before url.Parse. See parseLoopbackPortWildcard.
		if _, ok := parseLoopbackPortWildcard(raw); ok {
			continue
		}
		// CORS origin format: scheme://host[:port], no path. Browsers
		// send the Origin header in this exact shape; mismatches don't
		// match.
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("invalid cors_origin: %s (use scheme://host[:port])", raw)
		}
		if u.Path != "" && u.Path != "/" {
			return fmt.Errorf("cors_origin must not include a path: %s", raw)
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("cors_origin must not include query or fragment: %s", raw)
		}
	}

	// #630: passkey (WebAuthn) relying-party config. RPID is the tenant
	// app's registrable domain; every origin must be that host or a
	// subdomain of it (the browser binds credentials to the rp_id).
	if c.Passkeys != nil && c.Passkeys.Enabled {
		if c.Passkeys.RPID == "" {
			return fmt.Errorf("passkeys.rp_id is required when passkeys are enabled")
		}
		if len(c.Passkeys.Origins) == 0 {
			return fmt.Errorf("passkeys.origins must list at least one origin when passkeys are enabled")
		}
		for _, raw := range c.Passkeys.Origins {
			u, err := url.Parse(raw)
			if err != nil || u.Scheme == "" || u.Host == "" {
				return fmt.Errorf("invalid passkey origin: %s (use scheme://host[:port])", raw)
			}
			if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("passkey origin must not include a path, query, or fragment: %s", raw)
			}
			if host := u.Hostname(); host != c.Passkeys.RPID && !strings.HasSuffix(host, "."+c.Passkeys.RPID) {
				return fmt.Errorf("passkey origin %s must be rp_id %q or a subdomain of it", raw, c.Passkeys.RPID)
			}
		}
	}

	hasEnabled := false
	for _, p := range c.Providers {
		if p.Enabled {
			hasEnabled = true
			break
		}
	}
	if !hasEnabled {
		// For OAuth providers we only require a client_id to be set; the
		// secret lives in the vault and may not be present in this struct.
		for _, p := range c.OAuthProviders {
			if p.Enabled && p.ClientID != "" {
				hasEnabled = true
				break
			}
		}
	}
	if !hasEnabled {
		return fmt.Errorf("at least one auth provider must be enabled")
	}

	return nil
}

// IsMaskedSecret returns true if the given string looks like a masked value
// returned by MaskSecretsJSON (i.e., contains asterisks). Used by the update
// handler to detect when the console is echoing back a masked value and
// preserve the vault entry instead of overwriting it.
func IsMaskedSecret(s string) bool {
	return strings.Contains(s, "*")
}

// SessionDurationSeconds parses the session duration string and returns seconds.
func (c *AuthConfig) SessionDurationSeconds() int {
	d, err := time.ParseDuration(c.SessionDuration)
	if err != nil {
		return 3600 // fallback to 1 hour
	}
	return int(d.Seconds())
}

// EmailFlow enumerates the three email-flow redirects (#258). Kept as
// typed constants rather than a raw string so the resolver call sites
// can't drift out of sync with the AuthConfig fields.
type EmailFlow string

const (
	EmailFlowVerification  EmailFlow = "verification"
	EmailFlowPasswordReset EmailFlow = "password_reset"
	EmailFlowMagicLink     EmailFlow = "magic_link"
)

// ResolveEmailRedirect returns the URL the email-flow link should
// point at, following the #258 resolution order:
//
//  1. Per-request override (from the SDK signup/reset/magic-link call).
//     Must be in RedirectURLs — pass "" if the caller didn't specify.
//  2. Per-project default (auth_config.email_*_url).
//  3. Empty string + `ok=false` → the caller MUST reject the request
//     (400 with a clear "configure email_verification_url" error).
//
// The previously-shipped `{consoleURL}/verify-email` default is gone —
// it 404'd anyway and pretending it worked was the whole reason #257
// exists. See docs/compliance/tenant-email-flows.md (#261) for the
// full contract.
func (c *AuthConfig) ResolveEmailRedirect(flow EmailFlow, perRequest string) (string, bool) {
	if perRequest != "" {
		if !c.isInRedirectAllowlist(perRequest) {
			return "", false
		}
		return perRequest, true
	}
	var def string
	switch flow {
	case EmailFlowVerification:
		def = c.EmailVerificationURL
	case EmailFlowPasswordReset:
		def = c.PasswordResetURL
	case EmailFlowMagicLink:
		def = c.MagicLinkURL
	}
	if def == "" {
		return "", false
	}
	return def, true
}

// isInRedirectAllowlist reports whether the given URL is a member of
// RedirectURLs. Match rules (RFC 3986 §3.2.2 / §3.1):
//
//   - Scheme + host are compared case-insensitive (RFC-correct: browsers
//     routinely lowercase both, a tenant that stores
//     "https://App.Example.com/verify" and calls with the lowercased
//     variant should still match).
//   - Path, query, and fragment are compared case-sensitive (RFC-correct
//     for path; conservative for query/fragment — no upside to being
//     permissive there, downside is a well-known open-redirect vector).
//   - Whitespace trimmed on both sides.
//
// Anything that fails to parse as a URL falls back to plain
// case-insensitive string compare (post-trim) so tenants with e.g.
// custom schemes like "myapp://verify" still work.
//
// The strict-path rule is deliberate: a fuzzy host-match / path-prefix
// check is the canonical open-redirect pattern. Same shape Supabase
// runs against additional_redirect_urls.
func (c *AuthConfig) isInRedirectAllowlist(candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	for _, u := range c.RedirectURLs {
		if urlsMatch(strings.TrimSpace(u), candidate) {
			return true
		}
	}
	return false
}

// urlsMatch is the RFC-aware equality check used by the allowlist.
// Split out so the tests can exercise it without going through an
// AuthConfig struct.
func urlsMatch(a, b string) bool {
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Scheme == "" || ub.Scheme == "" {
		// One side isn't a parseable URL — fall back to a plain
		// case-insensitive compare so custom-scheme tenants (e.g.
		// "myapp://verify") aren't spuriously refused.
		return strings.EqualFold(a, b)
	}
	if !strings.EqualFold(ua.Scheme, ub.Scheme) {
		return false
	}
	if !strings.EqualFold(ua.Host, ub.Host) {
		return false
	}
	// Path / query / fragment: case-sensitive.
	if ua.EscapedPath() != ub.EscapedPath() {
		return false
	}
	if ua.RawQuery != ub.RawQuery {
		return false
	}
	if ua.Fragment != ub.Fragment {
		return false
	}
	return true
}

// IsEmailPasswordEnabled returns whether the email_password provider is enabled.
func (c *AuthConfig) IsEmailPasswordEnabled() bool {
	p, ok := c.Providers["email_password"]
	return ok && p.Enabled
}

// IsMagicLinkEnabled returns whether the magic_link provider is enabled.
func (c *AuthConfig) IsMagicLinkEnabled() bool {
	p, ok := c.Providers["magic_link"]
	return ok && p.Enabled
}

// IsPasskeyEnabled reports whether end-user passkeys are on AND usable
// (a relying-party id + at least one origin configured). #630.
func (c *AuthConfig) IsPasskeyEnabled() bool {
	return c.Passkeys != nil && c.Passkeys.Enabled && c.Passkeys.RPID != "" && len(c.Passkeys.Origins) > 0
}

// IsPhoneAuthEnabled returns whether the phone provider is enabled.
func (c *AuthConfig) IsPhoneAuthEnabled() bool {
	p, ok := c.Providers["phone"]
	return ok && p.Enabled
}

// GetOAuthProvider returns the OAuth provider config if it exists and is enabled
// with a client_id configured. The client_secret is NOT checked here — it lives
// in the vault and is loaded separately by the auth service during the OAuth
// code exchange. Callers must fetch the secret from the vault using the project
// schema and the key "oauth.{provider}.client_secret".
func (c *AuthConfig) GetOAuthProvider(name string) (OAuthProviderConfig, bool) {
	if c.OAuthProviders == nil {
		return OAuthProviderConfig{}, false
	}
	p, ok := c.OAuthProviders[name]
	return p, ok && p.Enabled && p.ClientID != ""
}

// IsCORSOriginAllowed reports whether the given browser Origin header
// matches one of the project's configured cors_origins entries. Match
// is exact on scheme+host+port — the spec requires browsers to send
// the Origin in canonical form, so substring matches and trailing
// slashes are not accepted.
//
// The single exception is a loopback port wildcard entry
// ("http://localhost:*" and the 127.0.0.1 / [::1] spellings), which
// matches its scheme+host on ANY port. See parseLoopbackPortWildcard
// for why that widening is loopback-only and not remote-exploitable.
func (c *AuthConfig) IsCORSOriginAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	for _, allowed := range c.CORSOrigins {
		// Trim a trailing slash someone may have stored — purely a
		// quality-of-life fix, the Validate() above also strips it on
		// write. Browsers themselves never send a trailing slash.
		allowed = strings.TrimRight(strings.TrimSpace(allowed), "/")
		if allowed == origin {
			return true
		}
		if prefix, ok := parseLoopbackPortWildcard(allowed); ok && originMatchesLoopbackPrefix(origin, prefix) {
			return true
		}
	}
	return false
}

// loopbackHosts are the three spellings of the loopback interface that
// browsers treat as distinct origins (each must be allowlisted
// separately). A cors_origins entry of "<scheme>://<loopback>:*" matches
// that host on any port.
var loopbackHosts = map[string]bool{
	"localhost": true,
	"127.0.0.1": true,
	"[::1]":     true,
}

// parseLoopbackPortWildcard reports whether raw is a loopback port
// wildcard ("http://localhost:*", "https://127.0.0.1:*", "http://[::1]:*",
// …) and, when so, returns its "scheme://host" prefix with the ":*"
// stripped.
//
// The wildcard is restricted to loopback hosts on purpose. A remote web
// page can never carry a loopback Origin: the browser sets the Origin
// header from where the page was actually served, and DNS rebinding
// changes the request's target Host, not its Origin. So "any port on
// localhost" only ever widens trust to software already running on the
// developer's own machine — the standard carve-out local dev servers
// need (e.g. a tool that binds a fresh random port each run) without
// opening a remote-exploitable hole. Anything non-loopback must use an
// exact origin.
func parseLoopbackPortWildcard(raw string) (prefix string, ok bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasSuffix(raw, ":*") {
		return "", false
	}
	base := raw[:len(raw)-len(":*")]
	i := strings.Index(base, "://")
	if i <= 0 {
		return "", false
	}
	scheme, host := base[:i], base[i+len("://"):]
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if !loopbackHosts[host] {
		return "", false
	}
	return scheme + "://" + host, true
}

// originMatchesLoopbackPrefix reports whether a browser Origin matches a
// "scheme://loopbackhost" prefix on any (or no) port. The tail after the
// prefix must be empty or ":"+digits, so a look-alike host such as
// "http://localhost.evil.com" or a bogus "http://localhost:1.evil.com"
// can never match.
func originMatchesLoopbackPrefix(origin, prefix string) bool {
	if origin == prefix {
		return true // default-port origin, no explicit :port
	}
	if !strings.HasPrefix(origin, prefix+":") {
		return false
	}
	port := origin[len(prefix)+1:]
	if port == "" {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// IsRedirectURLAllowed checks whether the given URL is in the allowed redirect list.
//
// Path matching requires a segment boundary — closes #48. Previously a
// substring HasPrefix let `https://app.example.com/cb-evil` match an
// allowed entry of `https://app.example.com/cb`, which (combined with a
// foothold on a same-host path) would let an attacker intercept the OAuth
// authorization code.
func (c *AuthConfig) IsRedirectURLAllowed(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	candidate := u.Scheme + "://" + u.Host + u.Path
	for _, allowed := range c.RedirectURLs {
		a, err := url.Parse(allowed)
		if err != nil {
			continue
		}
		if a.Scheme != u.Scheme || a.Host != u.Host {
			continue
		}
		// Empty/root allowed-path → any path on the host is fine.
		if a.Path == "" || a.Path == "/" {
			return true
		}
		allowedURL := a.Scheme + "://" + a.Host + a.Path
		// Exact path match, OR the candidate path is a deeper segment
		// (must start with allowed + "/" to enforce a boundary).
		// `u.Path` parsed off the candidate already strips query and
		// fragment, so segment-boundary on `/` is the only concern.
		if candidate == allowedURL || strings.HasPrefix(candidate, allowedURL+"/") {
			return true
		}
	}
	return false
}

// MaskSecretsJSON takes raw auth_config JSON and removes any client_secret
// values that may still be present (legacy rows) and replaces them with a
// secret_set boolean. After the OAuth secret migration, auth_config JSONB
// should never contain a client_secret at all — this function is a safety
// net for any pre-migration rows. Used before returning project data in
// API responses.
func MaskSecretsJSON(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	var cfg map[string]interface{}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return raw
	}
	if oauthRaw, ok := cfg["oauth_providers"]; ok {
		if oauth, ok := oauthRaw.(map[string]interface{}); ok {
			for providerName, providerRaw := range oauth {
				if provider, ok := providerRaw.(map[string]interface{}); ok {
					if _, hasSecret := provider["client_secret"]; hasSecret {
						delete(provider, "client_secret")
					}
					oauth[providerName] = provider
				}
			}
			cfg["oauth_providers"] = oauth
		}
	}
	masked, err := json.Marshal(cfg)
	if err != nil {
		return raw
	}
	return masked
}

// AnnotateOAuthSecretStatus accepts auth_config JSON and a lookup function
// that returns whether a given provider has a vault entry. It decorates the
// oauth_providers map entries with "secret_set": true/false so the UI can
// show "Secret configured" without ever fetching the actual secret. When
// the lookup can't tell (known=false — e.g. a Team project's dedicated
// database is unavailable, #689) the entry gets "secret_status":"unknown"
// and no secret_set, so the console never claims a stored secret is
// missing.
func AnnotateOAuthSecretStatus(raw []byte, hasSecret func(provider string) (set, known bool)) []byte {
	if len(raw) == 0 {
		return raw
	}
	var cfg map[string]interface{}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return raw
	}
	oauthRaw, ok := cfg["oauth_providers"]
	if !ok {
		return raw
	}
	oauth, ok := oauthRaw.(map[string]interface{})
	if !ok {
		return raw
	}
	for providerName, providerRaw := range oauth {
		provider, ok := providerRaw.(map[string]interface{})
		if !ok {
			continue
		}
		if set, known := hasSecret(providerName); known {
			provider["secret_set"] = set
			delete(provider, "secret_status")
		} else {
			delete(provider, "secret_set")
			provider["secret_status"] = "unknown"
		}
		delete(provider, "client_secret")
		oauth[providerName] = provider
	}
	cfg["oauth_providers"] = oauth
	annotated, err := json.Marshal(cfg)
	if err != nil {
		return raw
	}
	return annotated
}

// ParseAuthConfig parses a JSON string into an AuthConfig, returning defaults if empty.
func ParseAuthConfig(raw []byte) AuthConfig {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "" || strings.TrimSpace(string(raw)) == "{}" || strings.TrimSpace(string(raw)) == "null" {
		return DefaultAuthConfig()
	}
	// A project that never saved its auth settings but has a default email
	// language (migration 000162 sets "en" on every existing project) is
	// still unconfigured: it keeps the full defaults (localhost redirect and
	// CORS origin, providers), plus the language.
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) == nil && len(keys) > 0 {
		onlyLocale := true
		for k := range keys {
			if k != "email_locale" {
				onlyLocale = false
				break
			}
		}
		if onlyLocale {
			cfg := DefaultAuthConfig()
			_ = json.Unmarshal(keys["email_locale"], &cfg.EmailLocale)
			return cfg
		}
	}

	var cfg AuthConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return DefaultAuthConfig()
	}

	// Fill in zero values with defaults.
	defaults := DefaultAuthConfig()
	if cfg.PasswordMinLength == 0 {
		cfg.PasswordMinLength = defaults.PasswordMinLength
	}
	if cfg.SessionDuration == "" {
		cfg.SessionDuration = defaults.SessionDuration
	}
	if cfg.Providers == nil {
		cfg.Providers = defaults.Providers
	}

	return cfg
}
