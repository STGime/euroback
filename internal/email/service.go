package email

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/eurobase/euroback/internal/locale"
	"log/slog"
	"net/url"
	"strings"

	edb "github.com/eurobase/euroback/internal/db"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// asService runs fn in an auth-service-role tx on s.pool. All
// email_tokens writes/reads go through this — they live in the
// tenant schema and are hit in pre-auth paths where no end_user
// context exists. Closes #164: migration 000055 narrowed the
// email_tokens RLS policy to require `app.intent=internal_auth_path`,
// which RunAsAuthService sets and the generic SQL handler does NOT.
// So a prompt-injected runSQL via MCP cannot reach email_tokens.
func (s *EmailService) asService(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return edb.RunAsAuthService(ctx, s.pool, fn)
}

// EmailService provides high-level email operations.
type EmailService struct {
	client     *EmailClient
	pool       *pgxpool.Pool
	consoleURL string

	// replyTo is the Reply-To of platform mail (console accounts,
	// notices, bulk mail; WithReplyTo). Project mail to a project's own
	// app users (sendProjectScoped) never gets it: their replies must
	// not reach Eurobase.
	replyTo string

	// senderSvc, when set, is consulted on every project-scoped send.
	// If the project has a verified BYO-SMTP sender, the send routes
	// through that custom SMTP and skips the platform TEM + the
	// platform EmailsPerHour quota (#235 Part 1). nil — or
	// ErrNotConfigured on the lookup — both fall back to the platform
	// path unchanged.
	senderSvc *SenderService

	// planGate, when set, keeps custom SMTP to the plans that include it:
	// a project off those plans (never upgraded, or downgraded) sends
	// through the platform even with a verified sender saved.
	planGate PlanGate

	// templateGate, when set, keeps custom email templates to the plans
	// that include them: off-plan (a downgrade) the defaults are sent;
	// the saved templates stay for after an upgrade.
	templateGate TemplateGate

	// deliveryLog, when set, records every auth email's outcome for the
	// project's developers (000135). nil = no log.
	deliveryLog *DeliveryLog

	// bulk, when set, is the sender for bulk mail (see bulk_mail.go);
	// nil = bulk mail uses client.
	bulk *EmailClient
}

// TemplateGate says whether the project's plan includes custom email
// templates (plans.LimitsService.CheckCustomTemplates; Pro and up).
type TemplateGate interface {
	CheckCustomTemplates(ctx context.Context, projectID string) error
}

// WithTemplateGate wires the plan check for custom templates.
func (s *EmailService) WithTemplateGate(g TemplateGate) *EmailService {
	s.templateGate = g
	return s
}

// NewEmailService creates a new email service.
func NewEmailService(client *EmailClient, pool *pgxpool.Pool, consoleURL string) *EmailService {
	return &EmailService{
		client:     client,
		pool:       pool,
		consoleURL: strings.TrimRight(consoleURL, "/"),
	}
}

// WithSenderService wires the per-project BYO-SMTP service (#235 Part
// 1). The argument may be nil — in that case the EmailService stays on
// the platform-sender-only path, identical to pre-#235 behaviour.
func (s *EmailService) WithSenderService(svc *SenderService) *EmailService {
	s.senderSvc = svc
	return s
}

// WithPlanGate wires the plan check for custom SMTP.
func (s *EmailService) WithPlanGate(g PlanGate) *EmailService {
	s.planGate = g
	return s
}

// refuseOffPlanSender runs when a verified custom sender isn't used
// because of the plan. Off-plan, it's un-verified: after an upgrade the
// admin re-tests it rather than auth mail going to credentials that may
// have gone stale meanwhile. A failed plan lookup only logs — the project
// may well be paying, and its sender stays as it is.
func (s *EmailService) refuseOffPlanSender(ctx context.Context, projectID string, err error) {
	if !errors.Is(err, plans.ErrNotOnPlan) {
		slog.Error("custom SMTP: plan check failed, this email goes out through the platform sender",
			"project_id", projectID, "error", err)
		return
	}
	if uerr := s.senderSvc.MarkPlanRefused(ctx, projectID); uerr != nil {
		slog.Error("un-verify off-plan custom SMTP sender failed", "project_id", projectID, "error", uerr)
	}
}

// WithDeliveryLog wires the per-project auth email log.
func (s *EmailService) WithDeliveryLog(l *DeliveryLog) *EmailService {
	s.deliveryLog = l
	return s
}

// RecordSkipped logs an auth email that was deliberately not sent (no
// such user, redirect not allowed, …). The SDK caller still gets "OK";
// the project's developers see the reason in the console.
func (s *EmailService) RecordSkipped(ctx context.Context, projectID, flow, to, reason, detail string) {
	if s == nil {
		return
	}
	s.deliveryLog.Record(ctx, projectID, DeliveryLogEntry{
		Flow: flow, Recipient: to, Outcome: OutcomeSkipped, Reason: reason, Detail: detail,
	})
}

// recordSend logs the outcome of an auth email send.
func (s *EmailService) recordSend(ctx context.Context, projectID, flow, to string, d Delivery, err error) {
	s.deliveryLog.Record(ctx, projectID, classifySend(flow, to, d, err))
}

// classifySend turns a send's result into a log entry.
func classifySend(flow, to string, d Delivery, err error) DeliveryLogEntry {
	e := DeliveryLogEntry{Flow: flow, Recipient: to, Via: d.Via, MessageID: d.MessageID, Locale: d.Locale}
	switch {
	case err == nil && d.SkipReason != "":
		e.Via = ""
		e.Outcome, e.Reason, e.Detail = OutcomeSkipped, d.SkipReason, d.SkipDetail
	case err == nil && d.Via == "":
		e.Outcome, e.Reason = OutcomeSkipped, ReasonEmailNotConfigured
	case err == nil:
		e.Outcome = OutcomeSent
	case d.Via == ViaCustomSMTP:
		e.Outcome, e.Reason, e.Detail = OutcomeFailed, ReasonCustomSMTPFailed, DescribeSMTPError(err)
	case d.Via == ViaPlatform:
		// TEM's error body is operator detail; the project gets the status.
		e.Outcome, e.Reason, e.Detail = OutcomeFailed, ReasonPlatformFailed, "Eurobase's email service didn't accept the message."
		var te *TEMError
		if errors.As(err, &te) {
			e.Detail = fmt.Sprintf("Eurobase's email service didn't accept the message (HTTP %d).", te.Status)
		}
	default:
		e.Outcome, e.Reason, e.Detail = OutcomeFailed, ReasonInternal, "The email couldn't be prepared."
	}
	return e
}

// Delivery is how an email left the platform: Via "" when it didn't get
// as far as a send (not configured, or failed while being prepared).
type Delivery struct {
	Via       string
	Locale    string // the language the email was rendered in
	MessageID string // TEM email id, platform sends only
	// SkipReason: the platform sender deliberately didn't send (a reserved
	// test address, or one that bounced recently); logged as "skipped".
	SkipReason string
	SkipDetail string
}

// sendProjectScoped is the central dispatcher for "send email for
// project X". If the project has a verified custom SMTP sender,
// the send goes through that path; otherwise it falls back to the
// platform TEM client.
//
// Why a single dispatcher: every Send* helper above (Verification,
// PasswordReset, MagicLink) used to call s.client.Send directly. With
// BYO-SMTP we want one place that knows about the project routing
// decision, so the routing rule lives here, not duplicated five
// times. Each helper now passes projectID along with the rendered
// subject + body.
//
// On per-project send failure (e.g. provider auth failed), we
// surface the error rather than silently falling back to the
// platform sender — the failure is what the operator needs to fix,
// not a hidden retry that hides the problem.
func (s *EmailService) sendProjectScoped(ctx context.Context, projectID, to, subject, htmlBody string) (Delivery, error) {
	if s.senderSvc != nil && projectID != "" {
		sender, err := s.senderSvc.LoadForSend(ctx, projectID)
		switch {
		case err == nil:
			// Not on this plan (or the plan couldn't be checked): the
			// platform sends — never the custom sender without a plan
			// that includes it.
			if s.planGate != nil {
				if perr := s.planGate.CheckBYOSMTP(ctx, projectID); perr != nil {
					s.refuseOffPlanSender(ctx, projectID, perr)
					break
				}
			}
			// A sender verified before the host / port / encryption / login
			// rules existed may break them. It is never used: it's un-
			// verified with the reason (the console shows it) and the
			// email goes out through the platform, as for an unverified one.
			if rerr := senderUsable(sender); rerr != nil {
				slog.Warn("custom SMTP sender no longer allowed, falling back to platform",
					"project_id", projectID, "reason", rerr)
				if uerr := s.senderSvc.MarkRefused(ctx, projectID, rerr.Error()); uerr != nil {
					slog.Error("un-verify custom SMTP sender failed", "project_id", projectID, "error", uerr)
				}
				break
			}
			// Verified custom sender — use it.
			return Delivery{Via: ViaCustomSMTP}, sendViaCustomSMTP(ctx, sender, to, subject, htmlBody)
		case errors.Is(err, ErrNotConfigured), errors.Is(err, ErrSenderNotVerified):
			// Fall through to platform send.
		default:
			slog.Warn("project email sender lookup failed, falling back to platform",
				"project_id", projectID, "error", err)
		}
	}
	if !s.client.Configured() {
		_ = s.client.Send(ctx, to, subject, htmlBody) // logs instead of sending
		return Delivery{}, nil
	}
	// The platform sender's reputation is shared by every project: no
	// mail to addresses that can't receive it. (A project's own SMTP
	// server, above, is the project's call.)
	if reason, detail := s.platformSendSkip(ctx, to); reason != "" {
		return Delivery{SkipReason: reason, SkipDetail: detail}, nil
	}
	id, err := s.client.SendWithID(ctx, to, subject, htmlBody)
	return Delivery{Via: ViaPlatform, MessageID: id}, err
}

// WithReplyTo sets the Reply-To of platform mail (see replyTo). Empty:
// none.
func (s *EmailService) WithReplyTo(addr string) *EmailService {
	s.replyTo = addr
	return s
}

// platformClient sends Eurobase's own mail: the platform sender with the
// platform Reply-To.
func (s *EmailService) platformClient() *EmailClient {
	return s.client.WithReplyTo(s.replyTo)
}

// Configured returns whether TEM credentials are set.
func (s *EmailService) Configured() bool {
	return s.client.Configured()
}

// SendBulkBCC sends a single HTML email to every recipient via BCC.
// Recipients do NOT see each other's addresses. Used by superadmin
// broadcast features (e.g. beta-allowlist invitations) where a single
// announcement goes to many people.
//
// Closes #35. Returns a BulkResult so the handler can surface partial
// success ("8/10 sent · 2 failed") to the console. The error is
// non-nil only when nothing went out at all.
func (s *EmailService) SendBulkBCC(ctx context.Context, recipients []string, subject, htmlBody string) (BulkResult, error) {
	return s.platformClient().SendBulk(ctx, recipients, subject, htmlBody)
}

// SendRaw sends a pre-composed HTML email through the underlying TEM client.
// Used by internal background jobs (e.g. usage alerts) that build their own
// subject + body and don't need token generation or template loading.
func (s *EmailService) SendRaw(ctx context.Context, to, subject, htmlBody string) error {
	return s.platformClient().Send(ctx, to, subject, htmlBody)
}

// SendVerificationEmail sends an email verification link to the end-user.
//
// #258: redirectURL is the tenant-owned URL resolved by the caller
// (per-request override → auth_config default). It MUST be non-empty
// and already validated against the tenant's redirect_urls allowlist —
// this function trusts it. The link becomes `{redirectURL}?token=X`
// (or `&token=X` if the URL already has a query string), so a tenant
// can point at either `https://app.example.com/verify` or
// `https://app.example.com/callback?flow=verify`.
func (s *EmailService) SendVerificationEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail, redirectURL string) error {
	d, err := s.sendVerificationEmail(ctx, projectID, projectName, schemaName, userID, userEmail, redirectURL)
	s.recordSend(ctx, projectID, FlowVerification, userEmail, d, err)
	return err
}

func (s *EmailService) sendVerificationEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail, redirectURL string) (Delivery, error) {
	rawToken, tokenHash, err := generateToken()
	if err != nil {
		return Delivery{}, err
	}

	q := fmt.Sprintf(
		`INSERT INTO %s.email_tokens (user_id, token_hash, token_type, expires_at)
		 VALUES ($1, $2, 'verification', now() + interval '24 hours')`,
		quoteIdent(schemaName),
	)
	if err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, userID, tokenHash)
		return err
	}); err != nil {
		return Delivery{}, fmt.Errorf("store verification token: %w", err)
	}

	lang := s.Locale(ctx, projectID, schemaName, userID)
	custom, err := s.loadCustomTemplate(ctx, projectID, "verification", lang)
	if err != nil {
		slog.Warn("failed to load custom template, using default", "error", err)
	}

	actionURL := linkWithLocale(ctx, appendTokenQuery(redirectURL, rawToken), lang)
	subject, body, err := RenderTemplateLocale("verification", lang, custom.Subject, custom.BodyHTML, TemplateData{
		UserEmail:   userEmail,
		ProjectName: s.displayName(ctx, projectID, projectName),
		ActionURL:   actionURL,
		ExpiresIn:   expiresIn(lang, custom, "24h"),
	})
	if err != nil {
		return Delivery{Locale: lang}, fmt.Errorf("render verification email: %w", err)
	}

	return withLocale(lang)(s.sendProjectScoped(ctx, projectID, userEmail, subject, body))
}

// SendPasswordResetEmail sends a password reset link to the end-user.
// See SendVerificationEmail for the redirectURL contract.
func (s *EmailService) SendPasswordResetEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail, redirectURL string) error {
	d, err := s.sendPasswordResetEmail(ctx, projectID, projectName, schemaName, userID, userEmail, redirectURL)
	s.recordSend(ctx, projectID, FlowPasswordReset, userEmail, d, err)
	return err
}

func (s *EmailService) sendPasswordResetEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail, redirectURL string) (Delivery, error) {
	rawToken, tokenHash, err := generateToken()
	if err != nil {
		return Delivery{}, err
	}

	q := fmt.Sprintf(
		`INSERT INTO %s.email_tokens (user_id, token_hash, token_type, expires_at)
		 VALUES ($1, $2, 'password_reset', now() + interval '1 hour')`,
		quoteIdent(schemaName),
	)
	if err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, userID, tokenHash)
		return err
	}); err != nil {
		return Delivery{}, fmt.Errorf("store password reset token: %w", err)
	}

	lang := s.Locale(ctx, projectID, schemaName, userID)
	custom, err := s.loadCustomTemplate(ctx, projectID, "password_reset", lang)
	if err != nil {
		slog.Warn("failed to load custom template, using default", "error", err)
	}

	actionURL := linkWithLocale(ctx, appendTokenQuery(redirectURL, rawToken), lang)
	subject, body, err := RenderTemplateLocale("password_reset", lang, custom.Subject, custom.BodyHTML, TemplateData{
		UserEmail:   userEmail,
		ProjectName: s.displayName(ctx, projectID, projectName),
		ActionURL:   actionURL,
		ExpiresIn:   expiresIn(lang, custom, "1h"),
	})
	if err != nil {
		return Delivery{Locale: lang}, fmt.Errorf("render password reset email: %w", err)
	}

	return withLocale(lang)(s.sendProjectScoped(ctx, projectID, userEmail, subject, body))
}

// SendPasswordChangedEmail tells an end user their password was changed —
// after a change while signed in or a completed reset (#822) — so the
// real owner notices a change they didn't make. No link, no token. Uses
// the project's "password_changed" template (custom on plans that include
// custom templates) and its sender, like the other auth emails.
func (s *EmailService) SendPasswordChangedEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail string) error {
	d, err := s.sendPasswordChangedEmail(ctx, projectID, projectName, schemaName, userID, userEmail)
	s.recordSend(ctx, projectID, FlowPasswordChanged, userEmail, d, err)
	return err
}

func (s *EmailService) sendPasswordChangedEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail string) (Delivery, error) {
	lang := s.Locale(ctx, projectID, schemaName, userID)
	custom, err := s.loadCustomTemplate(ctx, projectID, "password_changed", lang)
	if err != nil {
		slog.Warn("failed to load custom template, using default", "error", err)
	}
	subject, body, err := RenderTemplateLocale("password_changed", lang, custom.Subject, custom.BodyHTML, TemplateData{
		UserEmail:   userEmail,
		ProjectName: s.displayName(ctx, projectID, projectName),
	})
	if err != nil {
		return Delivery{Locale: lang}, fmt.Errorf("render password changed email: %w", err)
	}
	return withLocale(lang)(s.sendProjectScoped(ctx, projectID, userEmail, subject, body))
}

// SendWelcomeEmail sends the project's "welcome" template to an app user
// whose account is ready to use. The caller decides when (and makes sure
// it happens once per user); no link, no token.
func (s *EmailService) SendWelcomeEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail string) error {
	d, err := s.sendWelcomeEmail(ctx, projectID, projectName, schemaName, userID, userEmail)
	s.recordSend(ctx, projectID, FlowWelcome, userEmail, d, err)
	return err
}

func (s *EmailService) sendWelcomeEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail string) (Delivery, error) {
	lang := s.Locale(ctx, projectID, schemaName, userID)
	custom, err := s.loadCustomTemplate(ctx, projectID, "welcome", lang)
	if err != nil {
		slog.Warn("failed to load custom template, using default", "error", err)
	}
	subject, body, err := RenderTemplateLocale("welcome", lang, custom.Subject, custom.BodyHTML, TemplateData{
		UserEmail:   userEmail,
		ProjectName: s.displayName(ctx, projectID, projectName),
	})
	if err != nil {
		return Delivery{Locale: lang}, fmt.Errorf("render welcome email: %w", err)
	}
	return withLocale(lang)(s.sendProjectScoped(ctx, projectID, userEmail, subject, body))
}

// SendMagicLinkEmail sends a magic link sign-in email to the end-user.
// See SendVerificationEmail for the redirectURL contract.
func (s *EmailService) SendMagicLinkEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail, redirectURL string) error {
	d, err := s.sendMagicLinkEmail(ctx, projectID, projectName, schemaName, userID, userEmail, redirectURL)
	s.recordSend(ctx, projectID, FlowMagicLink, userEmail, d, err)
	return err
}

func (s *EmailService) sendMagicLinkEmail(ctx context.Context, projectID, projectName, schemaName, userID, userEmail, redirectURL string) (Delivery, error) {
	rawToken, tokenHash, err := generateToken()
	if err != nil {
		return Delivery{}, err
	}

	q := fmt.Sprintf(
		`INSERT INTO %s.email_tokens (user_id, token_hash, token_type, expires_at)
		 VALUES ($1, $2, 'magic_link', now() + interval '15 minutes')`,
		quoteIdent(schemaName),
	)
	if err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, userID, tokenHash)
		return err
	}); err != nil {
		return Delivery{}, fmt.Errorf("store magic link token: %w", err)
	}

	lang := s.Locale(ctx, projectID, schemaName, userID)
	custom, err := s.loadCustomTemplate(ctx, projectID, "magic_link", lang)
	if err != nil {
		slog.Warn("failed to load custom template, using default", "error", err)
	}

	actionURL := linkWithLocale(ctx, appendTokenQuery(redirectURL, rawToken), lang)
	subject, body, err := RenderTemplateLocale("magic_link", lang, custom.Subject, custom.BodyHTML, TemplateData{
		UserEmail:   userEmail,
		ProjectName: s.displayName(ctx, projectID, projectName),
		ActionURL:   actionURL,
		ExpiresIn:   expiresIn(lang, custom, "15m"),
	})
	if err != nil {
		return Delivery{Locale: lang}, fmt.Errorf("render magic link email: %w", err)
	}

	return withLocale(lang)(s.sendProjectScoped(ctx, projectID, userEmail, subject, body))
}

// SendPlatformPasswordResetEmail sends a password reset email for console users.
func (s *EmailService) SendPlatformPasswordResetEmail(ctx context.Context, userID, userEmail string) error {
	if s.skipPlatformMail(ctx, "password_reset", userID, userEmail) {
		return nil
	}
	rawToken, tokenHash, err := generateToken()
	if err != nil {
		return err
	}

	_, err = s.pool.Exec(ctx,
		`INSERT INTO public.platform_email_tokens (user_id, token_hash, token_type, expires_at)
		 VALUES ($1, $2, 'password_reset', now() + interval '1 hour')`,
		userID, tokenHash,
	)
	if err != nil {
		return fmt.Errorf("store platform reset token: %w", err)
	}

	actionURL := fmt.Sprintf("%s/reset-password?token=%s", s.consoleURL, rawToken)
	subject, body, err := RenderTemplate("password_reset", "", "", TemplateData{
		UserEmail:   userEmail,
		ProjectName: "Eurobase Console",
		ActionURL:   actionURL,
		ExpiresIn:   "1 hour",
	})
	if err != nil {
		return fmt.Errorf("render platform reset email: %w", err)
	}

	// Platform-level email (console user, no tenant). Never routes
	// through a project's BYO-SMTP — that sender belongs to a tenant
	// and platform mail should always come from us.
	return s.platformClient().Send(ctx, userEmail, subject, body)
}

// SendPlatformPasskeysClearedEmail notifies a console user that a
// password reset removed every passkey on their account (#621). No
// token — informational security notice. Satisfies the auth package's
// optional passkeyNoticeEmailer interface.
func (s *EmailService) SendPlatformPasskeysClearedEmail(ctx context.Context, userEmail string) error {
	subject, body, err := RenderPlatformTemplate("passkeys_cleared", TemplateData{
		UserEmail:   userEmail,
		ProjectName: "Eurobase Console",
		ActionURL:   s.consoleURL + "/account",
	})
	if err != nil {
		return fmt.Errorf("render passkeys-cleared email: %w", err)
	}
	return s.platformClient().Send(ctx, userEmail, subject, body)
}

// SendPlatformVerificationEmail sends an email-verification link for a
// console (platform) user. Mirrors SendPlatformPasswordResetEmail: a
// 'verification' token in public.platform_email_tokens (24h, matching
// the tenant verification TTL) + a link to the console's /verify-email
// page. Platform mail always sends from us, never a tenant's BYO-SMTP.
func (s *EmailService) SendPlatformVerificationEmail(ctx context.Context, userID, userEmail string) error {
	if s.skipPlatformMail(ctx, "verification", userID, userEmail) {
		return nil
	}
	rawToken, tokenHash, err := generateToken()
	if err != nil {
		return err
	}

	_, err = s.pool.Exec(ctx,
		`INSERT INTO public.platform_email_tokens (user_id, token_hash, token_type, expires_at)
		 VALUES ($1, $2, 'verification', now() + interval '24 hours')`,
		userID, tokenHash,
	)
	if err != nil {
		return fmt.Errorf("store platform verification token: %w", err)
	}

	actionURL := fmt.Sprintf("%s/verify-email?token=%s", s.consoleURL, rawToken)
	subject, body, err := RenderTemplate("verification", "", "", TemplateData{
		UserEmail:   userEmail,
		ProjectName: "Eurobase Console",
		ActionURL:   actionURL,
		ExpiresIn:   "24 hours",
	})
	if err != nil {
		return fmt.Errorf("render platform verification email: %w", err)
	}

	return s.platformClient().Send(ctx, userEmail, subject, body)
}

// skipPlatformMail: a console account email to an address that recently
// bounced (or a reserved one) is not sent. The caller answers as if it
// were (these endpoints don't reveal whether an account exists).
func (s *EmailService) skipPlatformMail(ctx context.Context, kind, userID, to string) bool {
	if !s.client.Configured() {
		return false
	}
	reason, _ := s.platformSendSkipAfter(ctx, to, consoleRetryAfter)
	if reason == "" {
		return false
	}
	slog.Info("platform email skipped", "type", kind, "user_id", userID, "reason", reason)
	return true
}

// OrgInvitationURL opens an org invitation in the console (after sign-in
// the console returns there); accepting still needs the invitee's own
// sign-in.
func OrgInvitationURL(consoleURL, invitationID string) string {
	return consoleURL + "/organizations?invitation=" + url.QueryEscape(invitationID)
}

// SendPlatformOrgInvitationEmail notifies a platform user that an
// org admin invited them to a Team-tier organization. The invitation
// is pending until they accept it in the console (Organizations),
// signed in as themselves. Platform mail always sends from us, never a
// tenant's BYO-SMTP.
//
// Fire-and-forget from the caller's perspective — a send failure
// (missing TEM creds in dev, provider hiccup) does NOT roll back
// the invite; the caller logs and moves on. #583.
func (s *EmailService) SendPlatformOrgInvitationEmail(ctx context.Context, invitedEmail, orgName, inviterEmail, invitationID string) error {
	actionURL := OrgInvitationURL(s.consoleURL, invitationID)
	subject, body, err := RenderTemplate("org_invitation", "", "", TemplateData{
		UserEmail:    invitedEmail,
		ProjectName:  "Eurobase Console",
		ActionURL:    actionURL,
		OrgName:      orgName,
		InviterEmail: inviterEmail,
	})
	if err != nil {
		return fmt.Errorf("render platform org invitation email: %w", err)
	}
	return s.platformClient().Send(ctx, invitedEmail, subject, body)
}

// VerifyToken validates a tenant email token and marks it as used.
// Returns the user ID on success.
func (s *EmailService) VerifyToken(ctx context.Context, schemaName, rawToken, tokenType string) (string, error) {
	tokenHash := hashSHA256(rawToken)

	var userID string
	q := fmt.Sprintf(
		`UPDATE %s.email_tokens
		 SET used_at = now()
		 WHERE token_hash = $1 AND token_type = $2
		   AND expires_at > now() AND used_at IS NULL
		 RETURNING user_id`,
		quoteIdent(schemaName),
	)
	err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, tokenHash, tokenType).Scan(&userID)
	})
	if err != nil {
		if err == pgx.ErrNoRows {
			return "", fmt.Errorf("invalid or expired token")
		}
		return "", fmt.Errorf("verify token: %w", err)
	}

	return userID, nil
}

// VerifyPlatformToken validates a platform email token and marks it as used.
func (s *EmailService) VerifyPlatformToken(ctx context.Context, rawToken, tokenType string) (string, error) {
	tokenHash := hashSHA256(rawToken)

	var userID string
	err := s.pool.QueryRow(ctx,
		`UPDATE public.platform_email_tokens
		 SET used_at = now()
		 WHERE token_hash = $1 AND token_type = $2
		   AND expires_at > now() AND used_at IS NULL
		 RETURNING user_id`,
		tokenHash, tokenType,
	).Scan(&userID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return "", fmt.Errorf("invalid or expired token")
		}
		return "", fmt.Errorf("verify platform token: %w", err)
	}

	return userID, nil
}

// displayName is the product name auth emails show: the project's
// auth_config.app_name, else its name. fallback (what the caller passed)
// is used only when the lookup fails.
func (s *EmailService) displayName(ctx context.Context, projectID, fallback string) string {
	name, err := ProjectDisplayName(ctx, s.pool, projectID)
	if err != nil || name == "" {
		if err != nil {
			slog.Warn("email: project display name lookup failed", "error", err, "project_id", projectID)
		}
		return fallback
	}
	return name
}

// ProjectDisplayName returns auth_config.app_name when set, else the
// project name.
func ProjectDisplayName(ctx context.Context, pool *pgxpool.Pool, projectID string) (string, error) {
	var name string
	err := pool.QueryRow(ctx,
		`SELECT COALESCE(NULLIF(btrim(auth_config->>'app_name'), ''), name)
		   FROM public.projects WHERE id = $1`, projectID,
	).Scan(&name)
	return name, err
}

// customTemplate is a project's custom auth email template. Locale is the
// language it was written for ("" = all languages without their own).
type customTemplate struct {
	Subject, BodyHTML, Locale string
}

// customTemplateFor returns the project's custom template of templateType
// for lang: the version written in lang, else the one for all languages
// (locale ""), else none (zero value, nil).
func customTemplateFor(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, projectID, templateType, lang string) (customTemplate, error) {
	var t customTemplate
	err := q.QueryRow(ctx,
		`SELECT subject, body_html, locale FROM public.email_templates
		 WHERE project_id = $1 AND template_type = $2 AND locale IN ($3, '')
		 ORDER BY locale = '' LIMIT 1`,
		projectID, templateType, lang,
	).Scan(&t.Subject, &t.BodyHTML, &t.Locale)
	if errors.Is(err, pgx.ErrNoRows) {
		return customTemplate{}, nil
	}
	return t, err
}

func (s *EmailService) loadCustomTemplate(ctx context.Context, projectID, templateType, lang string) (customTemplate, error) {
	t, err := customTemplateFor(ctx, s.pool, projectID, templateType, lang)
	if err != nil || t.BodyHTML == "" && t.Subject == "" {
		return customTemplate{}, err
	}
	// Saved on a plan that included them, but the project has since
	// moved off it: send the default. A failed plan lookup keeps the
	// custom template (a paying project most likely; cosmetic either way).
	if s.templateGate != nil {
		if gerr := s.templateGate.CheckCustomTemplates(ctx, projectID); errors.Is(gerr, plans.ErrNotOnPlan) {
			return customTemplate{}, nil
		} else if gerr != nil {
			slog.Warn("custom templates: plan check failed, using the saved template", "project_id", projectID, "error", gerr)
		}
	}
	return t, nil
}

func generateToken() (string, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate token: %w", err)
	}
	raw := hex.EncodeToString(b)
	return raw, hashSHA256(raw), nil
}

func hashSHA256(input string) string {
	h := sha256.Sum256([]byte(input))
	return hex.EncodeToString(h[:])
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// appendTokenQuery appends `token=<raw>` as a query parameter to the
// tenant's redirect URL, respecting an existing query string AND an
// existing fragment.
//
// The fragment split is the tricky part. If the tenant configures
// `https://app.example.com/#/verify` (a hash-router SPA — Vue's
// createWebHashHistory, React Router's HashRouter, Angular's
// HashLocationStrategy), a naïve `url + "?token=X"` produces
// `https://app.example.com/#/verify?token=X`. Per WHATWG URL,
// everything after `#` is the fragment; the browser doesn't parse
// `?token=X` as a query param, and the tenant's
// `new URL(location).searchParams.get('token')` returns null. The
// user sees "invalid token" and every hash-router SPA is silently
// broken. Fix: split on the first `#`, insert `?token=X` (or
// `&token=X`) before it, re-attach the fragment.
//
// We deliberately do NOT round-trip through net/url — the redirect
// URL is already validated by the caller (URL-in-allowlist check on
// the AuthConfig side), and net/url percent-encoding would alter the
// tenant's URL in ways the tenant didn't expect. The token is hex
// (see generateToken above; always [0-9a-f]) and safe in a URL as-is.
func appendTokenQuery(redirectURL, rawToken string) string {
	// Split on the first `#` so any fragment stays at the end.
	base, frag, hasFrag := strings.Cut(redirectURL, "#")
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	base += sep + "token=" + rawToken
	if hasFrag {
		return base + "#" + frag
	}
	return base
}

// appendLocaleQuery adds `locale=<lang>` to an email link (after the
// token), so the app's landing page can show the same language as the
// email. lang is always a supported language code.
func appendLocaleQuery(link, lang string) string {
	if lang == "" {
		return link
	}
	base, frag, hasFrag := strings.Cut(link, "#")
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	base += sep + "locale=" + lang
	if hasFrag {
		return base + "#" + frag
	}
	return base
}

// expiresIn is the {{.ExpiresIn}} text: in the email's language for the
// built-in templates and for a custom body written for that language;
// English (as before languages existed) for a custom body for all
// languages, which may be written in any language.
func expiresIn(lang string, custom customTemplate, key string) string {
	if custom.BodyHTML != "" && custom.Locale == "" {
		return Duration(locale.Default, key)
	}
	return Duration(lang, key)
}

// linkWithLocale adds the email's language to its link, but only when the
// app sent a "locale" with the request: an app that predates email
// languages keeps getting exactly the link it parses today.
func linkWithLocale(ctx context.Context, link, lang string) string {
	if locale.HintsFrom(ctx).Requested == "" {
		return link
	}
	return appendLocaleQuery(link, lang)
}

// withLocale stamps the email's language onto a send result for the
// email log.
func withLocale(lang string) func(Delivery, error) (Delivery, error) {
	return func(d Delivery, err error) (Delivery, error) {
		d.Locale = lang
		return d, err
	}
}

// Locale picks the language of an auth email to an app user (see
// internal/locale): the user's stored language, then the request's hints,
// then the project default, then English. Lookups are best-effort: a
// failed read (for example a dedicated database created before
// users.locale existed) just skips that step.
func (s *EmailService) Locale(ctx context.Context, projectID, schemaName, userID string) string {
	var stored string
	if schemaName != "" && userID != "" && s.pool != nil {
		q := fmt.Sprintf(`SELECT COALESCE(locale, '') FROM %s.users WHERE id = $1`, quoteIdent(schemaName))
		if err := s.asService(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, q, userID).Scan(&stored)
		}); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.Debug("email: stored language lookup failed", "error", err, "project_id", projectID)
			}
			stored = ""
		}
	}
	var projectDefault string
	if s.pool != nil && projectID != "" {
		_ = s.pool.QueryRow(ctx,
			`SELECT COALESCE(auth_config->>'email_locale', '') FROM public.projects WHERE id = $1`, projectID,
		).Scan(&projectDefault)
	}
	h := locale.HintsFrom(ctx)
	return locale.Resolve(stored, h.Requested, h.AcceptLanguage, projectDefault)
}
