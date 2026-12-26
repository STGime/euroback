package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/mailaddr"
	"github.com/eurobase/euroback/internal/plans"
)

// PlatformAuthService handles sign-up, sign-in, and JWT generation
// for platform (console) users stored in public.platform_users.
// PlatformEmailer is the interface for sending platform email tokens.
type PlatformEmailer interface {
	SendPlatformPasswordResetEmail(ctx context.Context, userID, userEmail string) error
	SendPlatformVerificationEmail(ctx context.Context, userID, userEmail string) error
	VerifyPlatformToken(ctx context.Context, rawToken, tokenType string) (string, error)
}

// ErrEmailNotVerified is returned by SignIn when the account exists and
// the password is correct but the email has not been confirmed. Typed so
// the HTTP handler can return a distinct status + machine-readable code
// ("email_not_verified") that lets the console offer a "resend" action
// rather than showing a generic "invalid credentials" message.
var ErrEmailNotVerified = errors.New("email not verified")

// ErrAccountSuspended is returned when a suspended platform user tries to
// sign in (any login path) or create a project.
var ErrAccountSuspended = errors.New("this account has been suspended")

// DripEnqueuer is an optional hook the gateway wires up in main.go to
// enqueue the onboarding drip series when a signup succeeds. Runs
// inside the same tx as the platform_users insert so a signup that
// rolls back never leaves orphan drip jobs. Typed as a closure rather
// than a River client to keep the auth package free of a hard River
// dep — cmd/gateway/main.go passes a closure that calls
// workers.EnqueueOnboardingSeries.
//
// Phase C of the public-beta launch plan.
type DripEnqueuer func(ctx context.Context, tx pgx.Tx, userID string, signupTime time.Time) error

type PlatformAuthService struct {
	pool *pgxpool.Pool
	// developerPool is the eurobase_developer-role connection used for
	// queries against org tables — migration 000114 REVOKEs ALL on
	// public.organizations / public.org_members from eurobase_gateway,
	// so the gateway `pool` above can neither read nor write them.
	// Optional: when unset (dev / older harness), any code path that
	// needs it degrades gracefully (skips the org check with a warn).
	developerPool     *pgxpool.Pool
	jwtSecret         []byte
	emailService      PlatformEmailer
	dripEnqueuer      DripEnqueuer
	AllowPublicSignup bool // when false, only emails in platform_allowlist can sign up

	// Passkey MFA (#621) — wired by EnablePasskeys; nil in dev / tests
	// without a developer pool. See passkey.go.
	webAuthn       *webauthn.WebAuthn
	passkeys       passkeyStore
	auditor        auditLogger
	lookupIdentity func(ctx context.Context, userID string) (*passkeyIdentity, error)
	checkPassword  func(ctx context.Context, userID, password string) (bool, error)

	// mailDomains, when set (EnableMailDomainCheck), refuses signups
	// whose email domain can't receive mail. See signup_maildomain.go.
	mailDomains mailDomainResolver
	// signupChallenge, when set (EnableSignupChallenge), makes signup
	// require a solved proof-of-work challenge (signup_challenge.go).
	signupChallenge *SignupChallenge

	// oauth, when set (EnablePlatformOAuth), lets developers sign in to
	// their console account with a social provider (platform_oauth.go).
	oauth *platformOAuthConfig
}

// WaitlistError is returned when a signup attempt is blocked by the allowlist.
type WaitlistError struct {
	Email string
}

func (e *WaitlistError) Error() string {
	return "waitlist"
}

// ErrOrgHandoffRequired is returned by DeleteAccount when the caller
// is the sole admin of an org that still has other members. The HTTP
// handler maps it to 409 so a user-fixable condition surfaces as
// something other than a 500 (which the console renders as a generic
// failure and ops alerts count as a server fault).
var ErrOrgHandoffRequired = errors.New("hand off admin of your organization(s) to another member before deleting your account")

// SetEmailService sets the email service for password reset emails.
func (s *PlatformAuthService) SetEmailService(svc PlatformEmailer) {
	s.emailService = svc
}

// SetDripEnqueuer wires the Phase-C onboarding-drip enqueue hook.
// Optional — if unset, SignUp just skips the enqueue step and a user
// gets no drip mails. Runs inside the signup tx.
func (s *PlatformAuthService) SetDripEnqueuer(fn DripEnqueuer) {
	s.dripEnqueuer = fn
}

// SetDeveloperPool wires the eurobase_developer-role pool used for org
// membership queries in DeleteAccount. Optional — when unset the
// account-delete path skips the org sole-admin check (dev / test).
func (s *PlatformAuthService) SetDeveloperPool(pool *pgxpool.Pool) {
	s.developerPool = pool
}

// PlatformUser represents a row from public.platform_users.
type PlatformUser struct {
	ID          string  `json:"id"`
	Email       string  `json:"email"`
	DisplayName *string `json:"display_name,omitempty"`
}

// PlatformProfile is the full profile returned by the account endpoint.
type PlatformProfile struct {
	ID           string     `json:"id"`
	Email        string     `json:"email"`
	DisplayName  *string    `json:"display_name"`
	Plan         string     `json:"plan"`
	IsSuperadmin bool       `json:"is_superadmin"`
	CreatedAt    time.Time  `json:"created_at"`
	LastSignInAt *time.Time `json:"last_sign_in_at"`
	// TeamBetaAccess gates the console's "Create Team project" CTA
	// on the pricing page. True → the user was granted access via
	// the admin panel; false → the page keeps its "Coming soon"
	// copy. Team-tier M2 (migration 000084, issue #307).
	TeamBetaAccess bool `json:"team_beta_access"`
	// LegalTeamBetaAccess gates the Legal Team tier (M2b, migration
	// 000087) — a premium tier bundling the German legal-tech
	// compliance pack. Separate flag from Team so ops can hand
	// them out independently.
	LegalTeamBetaAccess bool `json:"legal_team_beta_access"`
	// TeamBetaEnded: the account's free Team beta is over
	// (TeamBetaEndedSQL), so further Team projects are bought, not
	// created free. The console offers Team only through checkout then.
	TeamBetaEnded bool `json:"team_beta_ended"`
}

// TeamBetaEndedSQL ($1 = owner id) is true when one of the owner's Team
// projects was suspended because its beta ended (and not extended
// since), or a beta project of theirs switched to paid (its beta record
// closed; also when the project was moved to Pro+ before paying): further
// Team projects are bought, not another free window.
// Project creation (tenant) and the profile use it.
const TeamBetaEndedSQL = `SELECT EXISTS (SELECT 1 FROM public.projects
	                 WHERE owner_id = $1::uuid AND beta_expired_at IS NOT NULL)
	     OR EXISTS (SELECT 1 FROM public.subscriptions s
	                  JOIN public.projects p ON p.id = s.project_id
	                 WHERE p.owner_id = $1::uuid AND s.plan IN ` + plans.DedicatedPlansSQL + `
	                   AND s.price_cents = 0 AND s.status = 'canceled'
	                   AND s.mollie_subscription_id IS NULL AND s.mollie_customer_id IS NULL
	                   AND EXISTS (SELECT 1 FROM public.subscriptions paid
	                                WHERE paid.project_id = s.project_id AND paid.price_cents > 0))`

// PlatformAuthResponse is returned after successful sign-up or sign-in.
//
// When EmailVerificationRequired is true (a fresh signup that must
// confirm its email before it can sign in), AccessToken is empty — no
// session is issued until verification. The console shows a
// "check your email" state instead of logging the user in.
type PlatformAuthResponse struct {
	AccessToken string       `json:"access_token"`
	TokenType   string       `json:"token_type"`
	ExpiresIn   int          `json:"expires_in"`
	User        PlatformUser `json:"user"`

	EmailVerificationRequired bool `json:"email_verification_required,omitempty"`

	// MFA step-up (#621). Set when the password was correct but the
	// account has >= 1 passkey: no session is issued; the console runs
	// navigator.credentials.get(PasskeyOptions) and POSTs the assertion
	// with MFAToken to /platform/auth/passkey/step-up.
	MFARequired    bool            `json:"mfa_required,omitempty"`
	MFAToken       string          `json:"mfa_token,omitempty"`
	PasskeyOptions json.RawMessage `json:"passkey_options,omitempty"`
}

// NewPlatformAuthService creates a new service for platform auth.
func NewPlatformAuthService(pool *pgxpool.Pool, jwtSecret string) *PlatformAuthService {
	return &PlatformAuthService{
		pool:      pool,
		jwtSecret: []byte(jwtSecret),
	}
}

// AcceptedDocument represents one click-through consent bundled with a
// signup request. Recorded to `legal_acceptances` in the same tx as
// the `platform_users` insert, so no user row ever lives without its
// consent trail (Phase A of the public-beta launch plan; closes the
// gap called out in docs/legal/v1/dpa.md).
type AcceptedDocument struct {
	Type    string `json:"type"`    // 'terms' | 'dpa' | 'privacy' | …
	Version string `json:"version"` // '2.0'
}

// ErrStaleDocumentVersion is returned when a client sends a document
// version that isn't the currently-required one (superseded or unknown).
// Typed sentinel — the HTTP handler recognises it and returns 400 rather
// than 500, and the console can safely re-fetch the legal-documents list
// on receipt. Fixes #279 review high #1.
type ErrStaleDocumentVersion struct {
	DocumentType string
	Version      string
}

func (e *ErrStaleDocumentVersion) Error() string {
	return fmt.Sprintf("unknown or superseded document version: %s v%s — please refresh the page and try again", e.DocumentType, e.Version)
}

// requiredAcceptances is the set of document types signup MUST record.
// Additional documents (privacy, aup) may be present in the client
// payload and get recorded too, but their absence isn't a hard block —
// only Terms + DPA are load-bearing on GDPR Article 7 lawful-basis
// grounds.
var requiredAcceptances = []string{"terms", "dpa"}

// ErrUndeliverableEmail refuses a signup with an address on a domain that
// can never receive mail (reserved test domains, mailaddr.IsReserved).
var ErrUndeliverableEmail = errors.New("this address can't receive email (reserved test domain) — use a real address")

// ErrBlockedSignupDomain refuses a signup from a domain on the
// admin-managed signup blocklist (public.platform_blocked_signup_domains;
// candidates built by mailaddr.SignupDomainCandidates) — deliverable
// domains that only ever produce abuse or throwaway accounts. The message
// is kept generic so it doesn't advertise the blocklist.
var ErrBlockedSignupDomain = errors.New("this email address can't be used to sign up")

// ErrNotPlainEmail refuses quoted, escaped or otherwise unusual address
// forms (mailaddr.IsPlain): they reach the same inbox as the plain form.
var ErrNotPlainEmail = errors.New("please use a plain email address, like name@example.com")

// ErrMailboxInUse refuses a signup to an inbox that already has an
// account under another spelling (mailaddr.Base: "+tag" and Gmail dots
// ignored): one account per inbox. An address on platform_allowlist is
// exempt (team test accounts). The inbox of a suspended account gets the
// same answer, so it doesn't tell whether that account is suspended.
var ErrMailboxInUse = errors.New("an account already uses this inbox under another address (for example with a +tag) — please sign in with that account, or use Forgot password to get a reset link at this inbox")

// mailboxAccounts reports whether another account (not the exact address,
// which the insert answers with "email already registered") delivers to
// the same inbox as email, and whether one of those is suspended. The SQL
// narrows the rows by domain and by the local part without quotes,
// backslashes, "+tag" and dots, split at the last "@" like Base (so it
// keeps every row Base could match, including legacy quoted addresses);
// Base decides. Fails open on a read error, like the domain
// blocklist: abuse mitigation, not a security boundary.
func (s *PlatformAuthService) mailboxAccounts(ctx context.Context, email string) (taken, suspended bool) {
	base := mailaddr.Base(email)
	at := strings.LastIndexByte(base, '@')
	if at < 0 {
		return false, false
	}
	local, domain := strings.ReplaceAll(base[:at], ".", ""), base[at+1:]
	domains := []string{domain}
	if domain == "gmail.com" {
		domains = append(domains, "googlemail.com")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT email, suspended_at IS NOT NULL
		  FROM public.platform_users
		 WHERE rtrim(substring(lower(email) from '@([^@]*)$'), '.') = ANY($1)
		   AND replace(split_part(translate(substring(lower(email) from '^(.*)@[^@]*$'), '"\', ''), '+', 1), '.', '') = $2`,
		domains, local)
	if err != nil {
		slog.Warn("signup mailbox check failed; allowing signup", "error", err)
		return false, false
	}
	defer rows.Close()
	for rows.Next() {
		var e string
		var susp bool
		if err := rows.Scan(&e, &susp); err != nil {
			slog.Warn("signup mailbox check failed; allowing signup", "error", err)
			return false, false
		}
		if strings.EqualFold(e, email) || mailaddr.Base(e) != base {
			continue
		}
		taken = true
		if susp {
			suspended = true
		}
	}
	if err := rows.Err(); err != nil {
		slog.Warn("signup mailbox check failed; allowing signup", "error", err)
		return false, false
	}
	return taken, suspended
}

// allowlisted reports whether email is on platform_allowlist.
func (s *PlatformAuthService) allowlisted(ctx context.Context, email string) bool {
	var ok bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM platform_allowlist WHERE email = $1)`, email,
	).Scan(&ok); err != nil {
		// Fail open, like the other signup abuse checks.
		slog.Warn("signup allowlist lookup failed; allowing signup", "error", err)
		return true
	}
	return ok
}

// SignUp creates a new platform user with email + bcrypt-hashed password.
// When AllowPublicSignup is false (default), only emails present in the
// platform_allowlist table can register. Others receive a waitlist error.
//
// `accepted` is the click-through list from the signup form. Must
// include entries for all `requiredAcceptances` document types with
// matching `document_type + document_version` rows in `legal_documents`;
// otherwise SignUp fails without touching `platform_users`. On success,
// one row per accepted document lands in `legal_acceptances` inside the
// same transaction as the user insert, so there's never a user without
// its consent trail.
func (s *PlatformAuthService) SignUp(ctx context.Context, email, password string, accepted []AcceptedDocument, clientIP, userAgent string) (*PlatformAuthResponse, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, fmt.Errorf("email is required")
	}
	if !mailaddr.IsPlain(email) {
		return nil, ErrNotPlainEmail
	}
	if mailaddr.IsReserved(email) {
		return nil, ErrUndeliverableEmail
	}
	if candidates := mailaddr.SignupDomainCandidates(email); len(candidates) > 0 {
		// Admin-managed blocklist (public.platform_blocked_signup_domains):
		// a signup is refused when the address's domain, or any parent
		// domain, is listed. Fail OPEN on a query error — a transient read
		// failure must not block every legitimate signup (this is abuse
		// mitigation, not a security boundary).
		var blocked bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM public.platform_blocked_signup_domains WHERE domain = ANY($1))`,
			candidates,
		).Scan(&blocked); err != nil {
			slog.Warn("signup blocklist check failed; allowing signup", "error", err)
		} else if blocked {
			slog.Info("signup blocked by domain blocklist", "email", email)
			return nil, ErrBlockedSignupDomain
		}
	}
	// One account per inbox. A suspended account's inbox is refused even
	// for an allowlisted address (a suspended user can't come back under
	// "name+1@…"), with the same answer as an active one.
	if taken, suspended := s.mailboxAccounts(ctx, email); suspended {
		slog.Info("signup refused: mailbox of a suspended account")
		return nil, ErrMailboxInUse
	} else if taken && !s.allowlisted(ctx, email) {
		slog.Info("signup refused: mailbox already has an account")
		return nil, ErrMailboxInUse
	}
	if err := ValidatePasswordStrength(password, email); err != nil {
		return nil, err
	}
	if err := validateRequiredAcceptances(accepted); err != nil {
		return nil, err
	}
	// Last before creating the account (it's a DNS lookup): the domain
	// must be able to receive the verification email (SIGNUP_MX_CHECK).
	if err := s.refuseUndeliverableDomain(ctx, email); err != nil {
		return nil, err
	}

	// Email verification is required whenever an email service is wired
	// (production). Without one (local dev booting without SMTP secrets),
	// there's no way to deliver a link, so fall back to auto-confirming
	// — mirrors the "empty config is legal in dev" pattern used
	// elsewhere. When required, the row lands with email_confirmed_at
	// NULL and no session is issued until the link is clicked.
	verificationRequired := s.emailService != nil
	emailConfirmedExpr := "now()"
	if verificationRequired {
		emailConfirmedExpr = "NULL"
	}

	if !s.AllowPublicSignup {
		var allowed bool
		_ = s.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM platform_allowlist WHERE email = $1)`,
			email,
		).Scan(&allowed)
		if !allowed {
			if _, err := s.pool.Exec(ctx,
				`INSERT INTO platform_waitlist (email)
				 VALUES ($1)
				 ON CONFLICT (email) DO UPDATE
				    SET last_attempt_at = now(),
				        attempts        = platform_waitlist.attempts + 1`,
				email,
			); err != nil {
				slog.Warn("record waitlist signup", "email", email, "error", err)
			}
			return nil, &WaitlistError{Email: email}
		}
	}

	// Resolve each accepted (type, version) to a legal_documents row
	// BEFORE opening the user-insert tx. If the client sent a version
	// we don't recognise (e.g. an old browser tab from before we
	// rolled v2), a typed ErrStaleDocumentVersion bubbles up so the
	// HTTP layer returns 400 and the console can re-fetch — better
	// than silently accepting a stale acceptance.
	documents, err := s.resolveAcceptedDocuments(ctx, accepted)
	if err != nil {
		return nil, err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed path returns before deferred rollback

	var user PlatformUser
	err = tx.QueryRow(ctx,
		fmt.Sprintf(
			`INSERT INTO platform_users (email, password_hash, email_confirmed_at)
			 VALUES ($1, $2, %s)
			 RETURNING id, email, display_name`,
			emailConfirmedExpr,
		),
		email, string(hash),
	).Scan(&user.ID, &user.Email, &user.DisplayName)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate") || strings.Contains(err.Error(), "unique") {
			return nil, fmt.Errorf("email already registered")
		}
		return nil, fmt.Errorf("create user: %w", err)
	}

	// Write one acceptance row per accepted document. `clientIP` and
	// `userAgent` may be empty (e.g. in a test) — the columns are
	// nullable. IP is parsed via net.ParseIP so a malformed XFF value
	// (`1.2.3.4:5678`, `unknown`, a hostname) writes NULL rather than
	// crashing the INET cast + rolling back the whole signup — #279
	// review high #2. `document_type` is lowercased at insert so the
	// `idx_legal_acceptances_user_type` index is queryable
	// case-consistently — #279 review med #4. The `checksum` we
	// resolved above lands in the row so audit later can prove what
	// bytes the user saw (defensible under GDPR Article 7 even if a
	// future deploy mutates `legal_documents.checksum` — #279 med #3).
	var ipParam interface{}
	if parsed := net.ParseIP(clientIP); parsed != nil {
		ipParam = parsed.String()
	}
	var uaParam interface{}
	if userAgent != "" {
		uaParam = userAgent
	}
	for i, doc := range accepted {
		_, err = tx.Exec(ctx,
			`INSERT INTO legal_acceptances (user_id, document_id, document_type, document_version, document_checksum, ip, user_agent)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			user.ID, documents[i].id, strings.ToLower(doc.Type), doc.Version, documents[i].checksum, ipParam, uaParam,
		)
		if err != nil {
			return nil, fmt.Errorf("record acceptance for %s: %w", doc.Type, err)
		}
	}

	// Enqueue the onboarding drip series inside the same tx (Phase C).
	// Wrapped in a SAVEPOINT — a River insert failure (missing/stale
	// river_job schema on first Phase-C deploy, driver hiccup, etc.)
	// would otherwise abort the outer tx and Postgres would convert
	// the subsequent COMMIT into a ROLLBACK, dropping the signup.
	// With a savepoint, only the enqueue rolls back; the platform_users
	// + legal_acceptances rows still commit. Trade-off matches the
	// PR's locked-in intent: signup should not be blocked by a queue
	// insert. `signupTime = now()` matches what the user just saw.
	if s.dripEnqueuer != nil {
		sp, spErr := tx.Begin(ctx)
		if spErr != nil {
			slog.Warn("open drip-enqueue savepoint failed — signup continues without drip", "user_id", user.ID, "error", spErr)
		} else {
			if err := s.dripEnqueuer(ctx, sp, user.ID, time.Now().UTC()); err != nil {
				slog.Warn("enqueue onboarding drip failed — signup continues without drip", "user_id", user.ID, "error", err)
				_ = sp.Rollback(ctx)
			} else if err := sp.Commit(ctx); err != nil {
				slog.Warn("commit drip-enqueue savepoint failed — signup continues without drip", "user_id", user.ID, "error", err)
			}
		}
	}

	// Cheap COUNT(*) inside the tx so the Discord ping below can
	// include a running total. Kept inside the tx so the counted
	// value includes the row we just inserted — matches what the
	// admin dashboard would show a moment later. A failure here is
	// non-fatal; we log and pass 0 to the notifier.
	var totalSignups int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.platform_users`).Scan(&totalSignups); err != nil {
		slog.Warn("count platform_users for signup notification failed — continuing", "error", err)
		totalSignups = 0
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit signup: %w", err)
	}

	slog.Info("platform user signed up", "user_id", user.ID, "email", user.Email, "acceptances", len(accepted))

	// Fire-and-forget Discord ping (goroutine inside notifySignupAsync).
	// No-op when DISCORD_SIGNUPS_WEBHOOK is unset.
	notifySignupAsync(user.Email, totalSignups)

	// Verification required: send the confirmation email and return WITHOUT
	// a session. SignIn is hard-blocked until the link is clicked, so
	// issuing a token here would be a token the middleware must then
	// reject — cleaner to issue none. A send failure is non-fatal (the
	// row is committed); the user can trigger a resend.
	if verificationRequired {
		if err := s.emailService.SendPlatformVerificationEmail(ctx, user.ID, user.Email); err != nil {
			slog.Error("failed to send platform verification email", "error", err, "user_id", user.ID)
		}
		return &PlatformAuthResponse{
			User:                      user,
			EmailVerificationRequired: true,
		}, nil
	}

	// Dev fallback (no email service): auto-confirmed above, so log in.
	// New signups are never superadmin; that flag is granted out-of-band.
	token, expiresIn, err := s.generatePlatformJWT(ctx, user.ID, user.Email, false, LoginViaPassword, "")
	if err != nil {
		return nil, err
	}

	return &PlatformAuthResponse{
		AccessToken: token,
		TokenType:   "bearer",
		ExpiresIn:   expiresIn,
		User:        user,
	}, nil
}

// validateRequiredAcceptances ensures every entry in `requiredAcceptances`
// is present in `accepted`. Returns a user-facing error naming the
// missing docs so the console can highlight the checkboxes.
func validateRequiredAcceptances(accepted []AcceptedDocument) error {
	seen := make(map[string]bool, len(accepted))
	for _, doc := range accepted {
		seen[strings.ToLower(doc.Type)] = true
	}
	var missing []string
	for _, req := range requiredAcceptances {
		if !seen[req] {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("you must accept the following to sign up: %s", strings.Join(missing, ", "))
	}
	return nil
}

// resolvedDocument bundles the DB-resolved fields the caller needs to
// insert into legal_acceptances: the FK id, and the checksum the user
// saw at click-through time. Denormalising the checksum into the
// acceptance row means an audit later can prove exactly which bytes
// the user consented to, even if the `legal_documents` row gets its
// checksum column mutated by a follow-up deploy (#279 review med #3).
type resolvedDocument struct {
	id       string
	checksum string
}

// resolveAcceptedDocuments looks each (type, version) up in
// legal_documents. Returns the resolved rows in the same order as
// the input. A missing row returns a typed ErrStaleDocumentVersion
// so the HTTP layer can 400 + the console can re-fetch.
func (s *PlatformAuthService) resolveAcceptedDocuments(ctx context.Context, accepted []AcceptedDocument) ([]resolvedDocument, error) {
	out := make([]resolvedDocument, len(accepted))
	for i, doc := range accepted {
		var r resolvedDocument
		err := s.pool.QueryRow(ctx,
			`SELECT id, checksum FROM legal_documents
			  WHERE document_type = $1
			    AND version = $2
			    AND active = true
			    AND superseded_at IS NULL`,
			strings.ToLower(doc.Type), doc.Version,
		).Scan(&r.id, &r.checksum)
		if err != nil {
			if err == pgx.ErrNoRows {
				return nil, &ErrStaleDocumentVersion{DocumentType: doc.Type, Version: doc.Version}
			}
			return nil, fmt.Errorf("resolve document %s v%s: %w", doc.Type, doc.Version, err)
		}
		out[i] = r
	}
	return out, nil
}

// SignIn authenticates a platform user by email + password.
func (s *PlatformAuthService) SignIn(ctx context.Context, email, password string) (*PlatformAuthResponse, error) {
	email = strings.ToLower(strings.TrimSpace(email))

	var user PlatformUser
	var passwordHash string
	var isSuperadmin bool
	var emailConfirmedAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id, email, display_name, password_hash, COALESCE(is_superadmin, false), email_confirmed_at
		 FROM platform_users
		 WHERE email = $1 AND password_hash IS NOT NULL`,
		email,
	).Scan(&user.ID, &user.Email, &user.DisplayName, &passwordHash, &isSuperadmin, &emailConfirmedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("invalid email or password")
		}
		return nil, fmt.Errorf("query user: %w", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password)); err != nil {
		return nil, fmt.Errorf("invalid email or password")
	}

	// Hard gate: an unconfirmed email cannot sign in. Checked AFTER the
	// password comparison so the response can't be used to distinguish a
	// registered-but-unverified email from a wrong password until the
	// password is already known-correct (no new enumeration signal for a
	// caller who doesn't have the password).
	if emailConfirmedAt == nil {
		return nil, ErrEmailNotVerified
	}

	// MFA (#621): an account with >= 1 passkey can't sign in with the
	// password alone. Issue a single-use step-up challenge instead of a
	// session. Fails closed — if we can't tell whether the user has
	// passkeys, we don't hand out a password-only session.
	if s.passkeysEnabled() {
		n, err := s.passkeys.CountCredentials(ctx, user.ID)
		if err != nil {
			return nil, fmt.Errorf("check passkeys: %w", err)
		}
		if n > 0 {
			ch, err := s.beginStepUp(ctx, user.ID)
			if err != nil {
				return nil, err
			}
			slog.Info("platform user password ok, passkey step-up required", "user_id", user.ID)
			return &PlatformAuthResponse{
				User:           user,
				MFARequired:    true,
				MFAToken:       ch.ChallengeID,
				PasskeyOptions: ch.Options,
			}, nil
		}
	}

	// Update last sign-in timestamp.
	_, _ = s.pool.Exec(ctx,
		`UPDATE platform_users SET last_sign_in_at = now() WHERE id = $1`,
		user.ID,
	)

	slog.Info("platform user signed in", "user_id", user.ID, "email", user.Email, "is_superadmin", isSuperadmin)

	token, expiresIn, err := s.generatePlatformJWT(ctx, user.ID, user.Email, isSuperadmin, LoginViaPassword, "")
	if err != nil {
		return nil, err
	}

	return &PlatformAuthResponse{
		AccessToken: token,
		TokenType:   "bearer",
		ExpiresIn:   expiresIn,
		User:        user,
	}, nil
}

// VerifyEmail confirms a platform user's email from a verification
// token and, on success, issues a session (so clicking the link both
// verifies and signs the user in). Idempotent at the DB level: a token
// is single-use (VerifyPlatformToken marks it used), and the UPDATE
// only sets email_confirmed_at when it's still NULL.
func (s *PlatformAuthService) VerifyEmail(ctx context.Context, rawToken string) (*PlatformAuthResponse, error) {
	if s.emailService == nil {
		return nil, fmt.Errorf("email verification is not available")
	}
	userID, err := s.emailService.VerifyPlatformToken(ctx, rawToken, "verification")
	if err != nil {
		return nil, err // "invalid or expired token"
	}

	var user PlatformUser
	var isSuperadmin bool
	err = s.pool.QueryRow(ctx,
		`UPDATE platform_users
		    SET email_confirmed_at = COALESCE(email_confirmed_at, now())
		  WHERE id = $1
		  RETURNING id, email, display_name, COALESCE(is_superadmin, false)`,
		userID,
	).Scan(&user.ID, &user.Email, &user.DisplayName, &isSuperadmin)
	if err != nil {
		return nil, fmt.Errorf("confirm email: %w", err)
	}

	slog.Info("platform user verified email", "user_id", user.ID, "email", user.Email)
	// A verified address is deliverable: take it off the bounce list
	// (best effort; the list only gates non-essential mail).
	if _, err := s.pool.Exec(ctx, `DELETE FROM email_suppressions WHERE email = lower($1)`, user.Email); err != nil {
		slog.Warn("clearing email suppression after verification failed", "user_id", user.ID, "error", err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM email_bounce_blocks WHERE address_hash = $1`, mailaddr.Hash(user.Email)); err != nil {
		slog.Warn("clearing email bounce block after verification failed", "user_id", user.ID, "error", err)
	}

	// MFA (#621): a verification link must not become a passkey bypass.
	// A leftover link (e.g. an earlier "resend" still inside its 24h
	// TTL) clicked after the user confirmed and enrolled a passkey would
	// otherwise mint a session without the passkey step. Such an
	// account is already verified — send them to the normal sign-in.
	if s.passkeysEnabled() {
		n, err := s.passkeys.CountCredentials(ctx, user.ID)
		if err != nil {
			return nil, fmt.Errorf("check passkeys: %w", err)
		}
		if n > 0 {
			return nil, fmt.Errorf("invalid or expired token")
		}
	}

	token, expiresIn, err := s.generatePlatformJWT(ctx, user.ID, user.Email, isSuperadmin, LoginViaPassword, "")
	if err != nil {
		return nil, err
	}
	return &PlatformAuthResponse{
		AccessToken: token,
		TokenType:   "bearer",
		ExpiresIn:   expiresIn,
		User:        user,
	}, nil
}

// ResendVerification re-sends the verification email for an unconfirmed
// account. Always returns nil regardless of whether the email exists or
// is already verified — same anti-enumeration contract as
// ForgotPassword: the caller learns nothing about account existence.
func (s *PlatformAuthService) ResendVerification(ctx context.Context, email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || s.emailService == nil {
		return nil
	}
	var userID, userEmail string
	err := s.pool.QueryRow(ctx,
		`SELECT id, email FROM platform_users
		  WHERE email = $1 AND password_hash IS NOT NULL AND email_confirmed_at IS NULL`,
		email,
	).Scan(&userID, &userEmail)
	if err != nil {
		if err != pgx.ErrNoRows {
			slog.Warn("resend-verification lookup failed", "error", err)
		}
		return nil // no such unverified user — stay silent
	}
	if err := s.emailService.SendPlatformVerificationEmail(ctx, userID, userEmail); err != nil {
		slog.Error("failed to resend platform verification email", "error", err, "user_id", userID)
	}
	return nil
}

// IssuePlatformJWT is the exported wrapper around generatePlatformJWT
// for tests + external password-provenance callers. Production
// password sites (SignUp, SignIn, VerifyEmail) currently call
// generatePlatformJWT directly with LoginViaPassword; forgot-password
// re-lands users on SignIn rather than minting from the reset flow.
// Kept for API stability + the SSO handler's existing test seams.
// login_via=password is implicit; downstream org sso_required
// enforcement will refuse this session for orgs that require SSO.
func (s *PlatformAuthService) IssuePlatformJWT(ctx context.Context, userID, email string, isSuperadmin bool) (string, int, error) {
	return s.generatePlatformJWT(ctx, userID, email, isSuperadmin, LoginViaPassword, "")
}

// IssuePlatformJWTForSSO mints a JWT with login_via='sso' and
// sso_org_id set. Called by the SSO callback so
// organizations.sso_required can distinguish a session backed by
// that org's OIDC handshake from a password login. Being SSO-backed
// for org A doesn't grant SSO-satisfied access to org B — see
// SessionSatisfiesSSOFor.
func (s *PlatformAuthService) IssuePlatformJWTForSSO(ctx context.Context, userID, email string, isSuperadmin bool, ssoOrgID string) (string, int, error) {
	return s.generatePlatformJWT(ctx, userID, email, isSuperadmin, LoginViaSSO, ssoOrgID)
}

// generatePlatformJWT creates an HS256 JWT for a platform user. The
// isSuperadmin flag is embedded in the token so downstream middleware can
// gate admin routes without a per-request DB hit; it is re-verified from
// platform_users on sensitive actions.
//
// loginVia / ssoOrgID travel as JWT claims so
// organizations.sso_required (migration 000121) can enforce at every
// org-owned access site — otherwise password login would be
// interchangeable with SSO login for a member, defeating the
// enforcement contract the customer is buying.
func (s *PlatformAuthService) generatePlatformJWT(ctx context.Context, userID, email string, isSuperadmin bool, loginVia, ssoOrgID string) (string, int, error) {
	// Account suspension is enforced at the single point every login path
	// mints a session through, so no path can hand a suspended account a
	// token. Fail closed: a lookup error denies the session. (A nil pool
	// means there is no user store at all — only the unit tests that mint a
	// token without a DB; prod always has the pool, and SignIn's own lookup
	// would fail first otherwise.)
	if s.pool != nil {
		var suspended bool
		if err := s.pool.QueryRow(ctx, `SELECT suspended_at IS NOT NULL FROM platform_users WHERE id = $1`, userID).Scan(&suspended); err != nil {
			return "", 0, fmt.Errorf("check account status: %w", err)
		}
		if suspended {
			return "", 0, ErrAccountSuspended
		}
	}

	expiresIn := 24 * 3600 // 24 hours
	now := time.Now()

	claims := jwt.MapClaims{
		"sub":           userID,
		"email":         email,
		"type":          "platform",
		"iss":           "eurobase",
		"iat":           now.Unix(),
		"exp":           now.Add(time.Duration(expiresIn) * time.Second).Unix(),
		"is_superadmin": isSuperadmin,
	}
	// Omit empty values so pre-fix tokens (parsed after this deploy)
	// still look consistent — a missing login_via is treated as
	// LoginViaPassword by enforcement, which is the safe direction.
	if loginVia != "" {
		claims["login_via"] = loginVia
	}
	if ssoOrgID != "" {
		claims["sso_org_id"] = ssoOrgID
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(s.jwtSecret)
	if err != nil {
		return "", 0, fmt.Errorf("sign JWT: %w", err)
	}

	return signed, expiresIn, nil
}

// GetProfile returns the full profile for a platform user.
func (s *PlatformAuthService) GetProfile(ctx context.Context, userID string) (*PlatformProfile, error) {
	var p PlatformProfile
	err := s.pool.QueryRow(ctx,
		`SELECT id, email, display_name, COALESCE(plan, 'free'), COALESCE(is_superadmin, false),
		        created_at, last_sign_in_at,
		        COALESCE(team_beta_access, false),
		        COALESCE(legal_team_beta_access, false)
		 FROM platform_users WHERE id = $1`,
		userID,
	).Scan(&p.ID, &p.Email, &p.DisplayName, &p.Plan, &p.IsSuperadmin,
		&p.CreatedAt, &p.LastSignInAt, &p.TeamBetaAccess, &p.LegalTeamBetaAccess)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("user not found")
		}
		return nil, fmt.Errorf("query profile: %w", err)
	}
	if p.TeamBetaAccess {
		if err := s.pool.QueryRow(ctx, TeamBetaEndedSQL, userID).Scan(&p.TeamBetaEnded); err != nil {
			return nil, fmt.Errorf("query team beta state: %w", err)
		}
	}
	return &p, nil
}

// UpdateDisplayName sets the display name for a platform user.
func (s *PlatformAuthService) UpdateDisplayName(ctx context.Context, userID, displayName string) error {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return fmt.Errorf("display name is required")
	}
	if len(displayName) > 100 {
		return fmt.Errorf("display name must be at most 100 characters")
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE platform_users SET display_name = $1 WHERE id = $2`,
		displayName, userID,
	)
	if err != nil {
		return fmt.Errorf("update display name: %w", err)
	}
	return nil
}

// ChangePassword verifies the current password and updates to a new one.
func (s *PlatformAuthService) ChangePassword(ctx context.Context, userID, currentPassword, newPassword string) error {
	var email, passwordHash string
	err := s.pool.QueryRow(ctx,
		`SELECT email, password_hash FROM platform_users WHERE id = $1`,
		userID,
	).Scan(&email, &passwordHash)
	if err != nil {
		return fmt.Errorf("query user: %w", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(currentPassword)); err != nil {
		return fmt.Errorf("current password is incorrect")
	}

	// Same NIST-style strength policy as signup, now that we have the
	// account email for the derived-password check. Checked after the
	// current-password comparison so a caller who can't authenticate
	// doesn't get password-policy feedback.
	if err := ValidatePasswordStrength(newPassword, email); err != nil {
		return err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), 12)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	_, err = s.pool.Exec(ctx,
		`UPDATE platform_users SET password_hash = $1 WHERE id = $2`,
		string(hash), userID,
	)
	if err != nil {
		return fmt.Errorf("update password: %w", err)
	}

	slog.Info("platform user changed password", "user_id", userID)
	return nil
}

// DeleteAccount removes a platform user after verifying all projects
// are deleted and no org would be orphaned.
//
// Two classes of orgs the caller belongs to are handled explicitly:
//
//   - Sole-admin-of-a-shared-org: caller is the only admin AND other
//     (non-admin) members exist. Refuse — deleting would leave those
//     members with no admin. Caller must hand off admin first.
//   - Solo org: caller is the ONLY member. Delete the org alongside
//     the user. Without this, users end up unable to close their own
//     account without ops help just because they created a personal
//     org. Matches AdminDeleteUser.
//
// The org check runs on the developer pool (migration 000114 REVOKEs
// ALL on org tables from eurobase_gateway). If no developer pool has
// been wired (dev / test), the check is skipped and only the
// project-count guard runs — preserving the pre-org behavior.
func (s *PlatformAuthService) DeleteAccount(ctx context.Context, userID string) error {
	var count int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM projects WHERE owner_id = $1::uuid AND status != 'deleting'`,
		userID,
	).Scan(&count)
	if err != nil {
		return fmt.Errorf("check projects: %w", err)
	}
	if count > 0 {
		return fmt.Errorf("delete all projects before deleting your account")
	}

	var soloOrgIDs []string
	if s.developerPool != nil {
		rows, err := s.developerPool.Query(ctx,
			`SELECT m.org_id::text,
			        CASE
			          WHEN EXISTS (
			                 SELECT 1 FROM public.org_members m2
			                  WHERE m2.org_id = m.org_id
			                    AND m2.role = 'admin'
			                    AND m2.platform_user_id <> m.platform_user_id
			               ) THEN 'survives'
			          WHEN EXISTS (
			                 SELECT 1 FROM public.org_members m2
			                  WHERE m2.org_id = m.org_id
			                    AND m2.platform_user_id <> m.platform_user_id
			               ) THEN 'orphaned'
			          ELSE 'solo'
			        END AS category
			   FROM public.org_members m
			  WHERE m.platform_user_id = $1::uuid`,
			userID,
		)
		if err != nil {
			return fmt.Errorf("check org membership: %w", err)
		}
		var orphaned int
		for rows.Next() {
			var orgID, category string
			if err := rows.Scan(&orgID, &category); err != nil {
				rows.Close()
				return fmt.Errorf("scan org membership: %w", err)
			}
			switch category {
			case "solo":
				soloOrgIDs = append(soloOrgIDs, orgID)
			case "orphaned":
				orphaned++
			}
		}
		// rows.Err() surfaces mid-iteration failures (dropped conn,
		// cancelled ctx). Without this check we'd fail OPEN: any
		// `orphaned` row past the cut-off would be silently missed,
		// orphaned would stay 0, and we'd strand the very members
		// the guard exists to protect.
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return fmt.Errorf("iterate org membership: %w", rowsErr)
		}
		rows.Close()
		if orphaned > 0 {
			return ErrOrgHandoffRequired
		}
	} else {
		slog.Warn("delete account: developer pool not wired — skipping org sole-admin check", "user_id", userID)
	}

	_, err = s.pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, userID)
	if err != nil {
		return fmt.Errorf("delete account: %w", err)
	}

	// Best-effort cleanup of the now-empty solo orgs. Non-fatal on
	// error — the user is already gone; a leftover row is a cleanup
	// task, not a caller-visible failure. The `NOT EXISTS` guards the
	// narrow race where someone joins the org between the query above
	// and this DELETE.
	orgsDeleted := 0
	if len(soloOrgIDs) > 0 && s.developerPool != nil {
		for _, orgID := range soloOrgIDs {
			del, err := s.developerPool.Exec(ctx,
				`DELETE FROM public.organizations o
				  WHERE o.id = $1::uuid
				    AND NOT EXISTS (
				      SELECT 1 FROM public.org_members m WHERE m.org_id = o.id
				    )`,
				orgID,
			)
			if err != nil {
				slog.Warn("delete account: solo-org cleanup failed",
					"user_id", userID, "org_id", orgID, "error", err)
				continue
			}
			if del.RowsAffected() > 0 {
				orgsDeleted++
			}
		}
	}

	slog.Info("platform user deleted account",
		"user_id", userID,
		"orgs_deleted", orgsDeleted)
	return nil
}

// ValidatePlatformJWT parses and validates a platform JWT, returning the claims.
func (s *PlatformAuthService) ValidatePlatformJWT(tokenStr string) (*Claims, error) {
	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return s.jwtSecret, nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || !token.Valid {
		return nil, fmt.Errorf("invalid token: %w", err)
	}

	mapClaims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, fmt.Errorf("invalid claims type")
	}

	// Verify this is a platform token.
	tokenType, _ := mapClaims["type"].(string)
	if tokenType != "platform" {
		return nil, fmt.Errorf("not a platform token")
	}

	sub, _ := mapClaims.GetSubject()
	email, _ := mapClaims["email"].(string)
	isSuperadmin, _ := mapClaims["is_superadmin"].(bool)
	// login_via / sso_org_id are optional (empty on pre-fix tokens
	// minted before migration 000121 shipped). Enforcement code
	// treats an empty login_via as LoginViaPassword — the safe
	// default for sso_required orgs.
	loginVia, _ := mapClaims["login_via"].(string)
	ssoOrgID, _ := mapClaims["sso_org_id"].(string)
	var issuedAt time.Time
	if iat, err := mapClaims.GetIssuedAt(); err == nil && iat != nil {
		issuedAt = iat.Time
	}

	if sub == "" {
		return nil, fmt.Errorf("token missing subject")
	}

	return &Claims{
		Subject:      sub,
		Email:        email,
		IsSuperadmin: isSuperadmin,
		LoginVia:     loginVia,
		SsoOrgID:     ssoOrgID,
		IssuedAt:     issuedAt,
	}, nil
}

// ForgotPassword initiates a platform password reset.
// Always returns nil to prevent email enumeration.
func (s *PlatformAuthService) ForgotPassword(ctx context.Context, emailAddr string) error {
	if s.emailService == nil {
		slog.Warn("platform forgot-password: email service not configured")
		return nil
	}

	emailAddr = strings.ToLower(strings.TrimSpace(emailAddr))

	var userID string
	var unconfirmedPasswordUser bool
	err := s.pool.QueryRow(ctx,
		`SELECT id, (password_hash IS NOT NULL AND email_confirmed_at IS NULL)
		   FROM platform_users WHERE email = $1`,
		emailAddr,
	).Scan(&userID, &unconfirmedPasswordUser)
	if err != nil {
		return nil // prevent enumeration
	}

	// An unconfirmed account can't sign in whatever its password, so a
	// reset link would be a dead end. Send the confirmation email instead:
	// it goes to the same inbox and signs them in. Same accounts as
	// ResendVerification (password accounts only). The response is the same.
	if unconfirmedPasswordUser {
		if err := s.emailService.SendPlatformVerificationEmail(ctx, userID, emailAddr); err != nil {
			slog.Error("failed to send platform verification email (forgot password)", "error", err, "user_id", userID)
		}
		return nil
	}

	if err := s.emailService.SendPlatformPasswordResetEmail(ctx, userID, emailAddr); err != nil {
		slog.Error("failed to send platform password reset email", "error", err, "user_id", userID)
	}
	return nil
}

// ResetPasswordWithToken resets a platform user's password using a token.
func (s *PlatformAuthService) ResetPasswordWithToken(ctx context.Context, rawToken, newPassword string) error {
	// Validate strength BEFORE consuming the token, so a weak new
	// password doesn't burn a single-use reset token. Email is unknown
	// until the token resolves, so the email-derived check is skipped
	// here (length + blocklist + sequence checks still apply).
	if err := ValidatePasswordStrength(newPassword, ""); err != nil {
		return err
	}
	if s.emailService == nil {
		return fmt.Errorf("email service not configured")
	}

	userID, err := s.emailService.VerifyPlatformToken(ctx, rawToken, "password_reset")
	if err != nil {
		return err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), 12)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	// Passkey accounts (#621): the email reset is the MVP recovery path
	// for a user who lost every passkey, so it clears them — otherwise
	// the new password would still hit the passkey step-up. Password
	// update + passkey delete run in one transaction (developer pool)
	// so a failure leaves the account exactly as it was.
	var userEmail string
	cleared := 0
	if s.passkeysEnabled() {
		userEmail, cleared, err = s.resetPasswordClearingPasskeys(ctx, userID, string(hash))
		if err != nil {
			return err
		}
	} else {
		err = s.pool.QueryRow(ctx,
			`UPDATE platform_users SET password_hash = $1 WHERE id = $2 RETURNING email`,
			string(hash), userID,
		).Scan(&userEmail)
		if err != nil {
			return fmt.Errorf("update password: %w", err)
		}
	}

	slog.Info("platform user reset password via token", "user_id", userID, "passkeys_cleared", cleared)
	if cleared > 0 {
		s.audit(ctx, userID, userEmail, audit.ActionPasskeysClearedByReset, PasskeyRequestMeta{}, map[string]interface{}{
			"passkeys_cleared": cleared,
		})
		if notifier, ok := s.emailService.(passkeyNoticeEmailer); ok {
			if err := notifier.SendPlatformPasskeysClearedEmail(ctx, userEmail); err != nil {
				slog.Error("failed to send passkeys-cleared notice", "error", err, "user_id", userID)
			}
		}
	}
	return nil
}

// passwordMatches reports whether password is the user's current one.
// Used by the passkey re-auth check.
func (s *PlatformAuthService) passwordMatches(ctx context.Context, userID, password string) (bool, error) {
	var hash *string
	err := s.pool.QueryRow(ctx, `SELECT password_hash FROM platform_users WHERE id = $1`, userID).Scan(&hash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("query user: %w", err)
	}
	if hash == nil {
		return false, nil
	}
	return bcrypt.CompareHashAndPassword([]byte(*hash), []byte(password)) == nil, nil
}
