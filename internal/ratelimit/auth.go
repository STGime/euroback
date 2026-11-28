package ratelimit

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/eurobase/euroback/internal/clientip"
)

// Auth endpoint rate limit configuration.
//
// The per-IP limits key on the client address resolved by
// internal/clientip. Since 2026-11-28 the Scaleway load balancer passes
// the real client address to nginx with PROXY protocol, and nginx writes
// it into X-Forwarded-For, so these are real per-client limits (see
// docs/runbooks/rate-limits-ip-source.md). Before that every request
// carried the load balancer's address and these limits were
// product-wide, which is why they used to be much higher.
//
// SignupLimit: console accounts created per client IP. The slot is given
// back when a signup fails (as for the mailbox limit), so only created
// accounts count; 10 an hour leaves room for a team signing up from one
// office address.
//
// SignupMailboxLimit counts accounts created per mailbox (mailaddr.Base:
// "+tag" and Gmail dots ignored), which doesn't depend on the client IP.
// A slot is reserved before the signup and given back when it fails
// (ReleaseAuthRate), so typos and retries cost nothing while concurrent
// requests still count; 5 a day is far above what one person needs.
const (
	SignupLimit         = 10
	SignupWindow        = 1 * time.Hour
	SignupMailboxLimit  = 5
	SignupMailboxWindow = 24 * time.Hour
	// SignupChallengeLimit caps signup challenges handed out per client
	// IP (each costs a key derivation). A signup page asks for one on
	// load and again after 10 minutes or a refusal.
	SignupChallengeLimit  = 30
	SignupChallengeWindow = 1 * time.Minute
	SigninFailLimit       = 5
	SigninFailWindow      = 15 * time.Minute
	ForgotPasswordLimit   = 3
	ForgotPasswordWindow  = 15 * time.Minute
	ResendVerifyLimit     = 1
	ResendVerifyWindow    = 5 * time.Minute
	MagicLinkLimit        = 3
	MagicLinkWindow       = 15 * time.Minute
	PhoneOTPLimit         = 3
	PhoneOTPWindow        = 15 * time.Minute
)

// Per-source-IP ceilings on the email/SMS-SENDING endpoints of projects
// apps (SDK auth), enforced IN ADDITION to the per-email/phone limits
// above. Without them, spreading a request across many addresses evades
// the per-email cap and drives unbounded password-reset / magic-link /
// verification emails (and paid SMS) — the F3 finding.
//
// They key on ClientIPForProject, i.e. the project's trust_proxy setting
// (on by default since the load balancer passes real client addresses).
// They stay generous on purpose: an app's own server may call these
// endpoints for many of its users from one address, and a lower number
// would break that. They are abuse ceilings, not per-user throttles. SMS
// is tighter because every send costs money. Magic link is a primary
// login path, hence the highest ceiling.
const (
	ForgotPasswordIPLimit  = 60
	ForgotPasswordIPWindow = 1 * time.Hour
	MagicLinkIPLimit       = 300
	MagicLinkIPWindow      = 1 * time.Hour
	ResendVerifyIPLimit    = 60
	ResendVerifyIPWindow   = 1 * time.Hour
	PhoneOTPIPLimit        = 30
	PhoneOTPIPWindow       = 1 * time.Hour
)

// Per-client-IP ceilings for the console's own (platform) password reset
// and verification resend. Only people use these, from a browser, so
// they can be much lower than the SDK ceilings above.
const (
	PlatformForgotPasswordIPLimit  = 10
	PlatformForgotPasswordIPWindow = 1 * time.Hour
	PlatformResendVerifyIPLimit    = 10
	PlatformResendVerifyIPWindow   = 1 * time.Hour
)

// CheckAuthRate checks the rate limit for an auth action and writes a 429
// response if exceeded. Returns true if the request should be blocked.
// If the limiter is nil (Redis not configured), always allows.
//
// Platform-wide identifier-keyed action (forgot-password, magic-link,
// resend-verify, phone OTP, signin-fail). Per-project knobs use
// CheckAuthRateForProject instead.
func CheckAuthRate(limiter *RateLimiter, w http.ResponseWriter, ctx context.Context, action, identifier string, limit int, window time.Duration) bool {
	if limiter == nil {
		return false
	}

	key := fmt.Sprintf("auth:%s:%s", action, identifier)
	allowed, info, _ := limiter.Allow(ctx, key, limit, window)
	if !allowed {
		writeTooManyRequests(w, info)
		return true
	}
	return false
}

// ReleaseAuthRate gives back one request CheckAuthRate recorded for
// (action, identifier), for limits that count only completed actions: the
// caller reserves a slot with CheckAuthRate before the action (so requests
// in flight at the same time count too) and releases it when the action
// fails. A Redis error is ignored (the slot then expires with the window).
func ReleaseAuthRate(limiter *RateLimiter, ctx context.Context, action, identifier string) {
	if limiter == nil {
		return
	}
	_ = limiter.Release(ctx, fmt.Sprintf("auth:%s:%s", action, identifier))
}

func writeTooManyRequests(w http.ResponseWriter, info RateLimitInfo) {
	retryAfter := time.Until(time.Unix(info.ResetAt, 0)).Seconds()
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", fmt.Sprintf("%.0f", retryAfter))
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", info.Limit))
	w.Header().Set("X-RateLimit-Remaining", "0")
	w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", info.ResetAt))
	w.WriteHeader(http.StatusTooManyRequests)
	fmt.Fprintf(w, `{"error":"too many requests, try again in %.0f seconds"}`, retryAfter)
}

// RecordSigninFailure increments the signin failure counter for an email
// without checking the limit. Called after a failed signin attempt so that
// successful logins don't consume the budget.
func RecordSigninFailure(limiter *RateLimiter, ctx context.Context, email string) {
	if limiter == nil {
		return
	}
	key := fmt.Sprintf("auth:signin_fail:%s", email)
	_, _, _ = limiter.Allow(ctx, key, SigninFailLimit, SigninFailWindow)
}

// CheckSigninFailRate checks whether the signin failure limit has been
// exceeded for the given email. Returns true if blocked.
func CheckSigninFailRate(limiter *RateLimiter, w http.ResponseWriter, ctx context.Context, email string) bool {
	return CheckAuthRate(limiter, w, ctx, "signin_fail", email, SigninFailLimit, SigninFailWindow)
}

// CheckAuthRateForProject is the per-project sibling of CheckAuthRate. The
// caller supplies the action's (limit, window) — typically resolved from
// the project's AuthConfig.EffectiveRateLimits() — and the projectID
// becomes part of the Redis key so two tenants never share a counter.
//
// Same fail-open behaviour as the platform helper: when the limiter is
// nil (Redis not configured, dev), every request is allowed.
//
// The identifier is the per-call dimension (usually an IP, sometimes an
// email/phone). The key shape is:
//
//	auth:{action}:project:{projectID}:{identifier}
//
// distinct from the platform-keyed
//
//	auth:{action}:{identifier}
//
// so legacy and per-project counters can coexist during the rollout
// window without aliasing each other.
func CheckAuthRateForProject(limiter *RateLimiter, w http.ResponseWriter, ctx context.Context, action, projectID, identifier string, limit int, window time.Duration) bool {
	if limiter == nil {
		return false
	}

	key := fmt.Sprintf("auth:%s:project:%s:%s", action, projectID, identifier)
	allowed, info, _ := limiter.Allow(ctx, key, limit, window)
	if !allowed {
		resetTime := time.Unix(info.ResetAt, 0)
		retryAfter := time.Until(resetTime).Seconds()
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", fmt.Sprintf("%.0f", retryAfter))
		w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", info.Limit))
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", info.ResetAt))
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, `{"error":"too many requests, try again in %.0f seconds"}`, retryAfter)
		return true
	}
	return false
}

// FiveMinutes is the canonical window used by the per-IP knobs on the
// Rate Limits page (signup+signin, token refresh, token verification).
// Centralised so a future change to the contract is one constant, not a
// search-and-replace across handlers.
const FiveMinutes = 5 * time.Minute

// ClientIP extracts the client IP for the platform-wide limiters
// (contact / support / sovereignty forms) using the deployment-wide
// trusted-hop rule in internal/clientip.
//
// It previously trusted the LEFTMOST X-Forwarded-For entry
// unconditionally — the entry the client controls — so a spoofed
// header bypassed every IP-keyed limit that used it (security report
// 2026-09-16, secondary finding). It now resolves the entry the trusted
// proxy appended and fails closed to the TCP peer when the chain
// doesn't match the configured hop count. Per-project gates keep using
// ClientIPForProject, which honours the project's `trust_proxy` knob
// (#228); both share one implementation.
func ClientIP(r *http.Request) string {
	return clientip.FromRequestDefault(r)
}

// ClientIPForProject is the per-project sibling that honours
// auth_config.rate_limits.trust_proxy (#228) and
// auth_config.rate_limits.trusted_proxy_hops (#238).
//
//   - trustProxy=false → TCP peer only; XFF is ignored entirely.
//     Safe under any XFF configuration. The cost is that when the
//     gateway sits behind one shared hop (every request in Eurobase
//     prod arrives through one nginx pod), `r.RemoteAddr` is the
//     same value for every request — the per-IP gate effectively
//     becomes per-project total.
//
//   - trustProxy=true → **trusted-hop-count extraction (#238).**
//     Pick the XFF entry at index `len(entries) - trustedHops`
//     (0-indexed). Entries to the LEFT of that index are treated as
//     client-controlled and discarded. This is the difference between
//     the old leftmost-XFF behaviour (client can prepend arbitrary
//     entries and win) and the rightmost-with-known-N behaviour
//     (client-forged entries get pushed out of the trusted window
//     regardless of how many the attacker prepends).
//
//     Two supported shapes:
//     trustedHops=1 — nginx-ingress `use-forwarded-headers: false`,
//     single XFF entry from the trusted proxy
//     (via Scaleway LB proxy-protocol v2 or direct).
//     trustedHops=2 — LB and nginx both append their view of the
//     source (LB appends real client, nginx appends
//     LB's IP). Requires nginx
//     `use-forwarded-headers: true`.
//
//     **Fail-closed**: fewer observed XFF entries than trustedHops
//     → return TCP peer instead of the leftmost entry. Catches
//     direct-to-gateway requests (shouldn't happen through our infra)
//     and header-strip attacks. A misconfigured `trustedHops` value
//     that's higher than the actual chain length becomes an
//     availability issue (all requests key on one TCP peer), not a
//     security issue.
//
// The per-project default is `TrustProxy=false, TrustedProxyHops=1` —
// customers control their own ingress shape, so the safe default is to
// ignore XFF until they opt in. The platform-wide ClientIP above uses
// internal/clientip's default (trust, 1 hop) instead, because that
// surface sits behind Eurobase's own known-shape ingress. See the field
// comments in internal/tenant/auth_config.go for the full trade-off
// walkthrough.
//
// trustedHops ≤ 0 is treated as 1 (belt + suspenders on top of the
// EffectiveRateLimits merge that already normalises ≤0 → default).
// An out-of-range value must not be usable as a bypass primitive.
func ClientIPForProject(r *http.Request, trustProxy bool, trustedHops int) string {
	// Single implementation lives in internal/clientip so the platform
	// auth routes (which cannot import this package — it imports auth)
	// resolve the client IP by the same trusted-hop rule.
	return clientip.FromRequest(r, trustProxy, trustedHops)
}

// leftmostXFF returns the first entry of an X-Forwarded-For header,
// trimming any whitespace a comma-and-space separator would have left
// in. `"203.0.113.7, 10.0.0.5"` → `"203.0.113.7"`; a single-entry
// header is returned verbatim (also trimmed). Stable across ClientIP
// and ClientIPForProject so the extractor lives in one place.
func leftmostXFF(xff string) string {
	if i := indexByte(xff, ','); i >= 0 {
		return trimSpace(xff[:i])
	}
	return trimSpace(xff)
}

// splitXFF returns the comma-separated XFF entries, each trimmed of
// surrounding whitespace. Empty entries are dropped (an XFF like
// `"1.2.3.4,,5.6.7.8"` becomes two entries, not three) so a malformed
// header can't shift the trusted-hop index. `""` returns nil.
func splitXFF(xff string) []string {
	if xff == "" {
		return nil
	}
	out := make([]string, 0, 3)
	start := 0
	for i := 0; i < len(xff); i++ {
		if xff[i] == ',' {
			if v := trimSpace(xff[start:i]); v != "" {
				out = append(out, v)
			}
			start = i + 1
		}
	}
	if v := trimSpace(xff[start:]); v != "" {
		out = append(out, v)
	}
	return out
}

func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func trimSpace(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// remoteAddrNoPort returns r.RemoteAddr with any trailing ":port" stripped.
// Stable across both helpers so changes to address parsing (e.g. IPv6
// brackets) land in one place.
func remoteAddrNoPort(r *http.Request) string {
	addr := r.RemoteAddr
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i]
		}
	}
	return addr
}
