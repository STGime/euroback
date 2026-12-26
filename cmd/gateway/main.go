// Package main is the entrypoint for the Eurobase API gateway.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	// Embed IANA tzdata so time.LoadLocation works in the alpine runtime
	// image, which ships no /usr/share/zoneinfo (schedules API timezones).
	_ "time/tzdata"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/auth/oidc"
	"github.com/eurobase/euroback/internal/billing"
	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/eurobase/euroback/internal/clientip"
	"github.com/eurobase/euroback/internal/compliance"
	"github.com/eurobase/euroback/internal/customdomain"
	"github.com/eurobase/euroback/internal/db"
	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/email"
	"github.com/eurobase/euroback/internal/enduser"
	"github.com/eurobase/euroback/internal/events"
	"github.com/eurobase/euroback/internal/functions"
	"github.com/eurobase/euroback/internal/gateway"
	"github.com/eurobase/euroback/internal/metrics"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/eurobase/euroback/internal/query"
	"github.com/eurobase/euroback/internal/ratelimit"
	"github.com/eurobase/euroback/internal/realtime"
	"github.com/eurobase/euroback/internal/sms"
	"github.com/eurobase/euroback/internal/sovereignty"
	"github.com/eurobase/euroback/internal/sqllog"
	"github.com/eurobase/euroback/internal/storage"
	"github.com/eurobase/euroback/internal/tenant"
	"github.com/eurobase/euroback/internal/tenantconn"
	"github.com/eurobase/euroback/internal/tenantlogin"
	"github.com/eurobase/euroback/internal/upgrade"
	"github.com/eurobase/euroback/internal/upgradecopy"
	"github.com/eurobase/euroback/internal/vault"
	"github.com/eurobase/euroback/internal/workers"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"golang.org/x/crypto/bcrypt"
)

func main() {
	// ── Check for --create-admin flag ──
	if len(os.Args) >= 2 && os.Args[1] == "--create-admin" {
		createAdmin()
		return
	}

	// ── Load configuration from environment variables ──
	databaseURL := requireEnv("DATABASE_URL")
	platformJWTSecret := requireEnv("PLATFORM_JWT_SECRET")
	// End-user access tokens: HS256 (default) or ES256 (#809). Every
	// gateway verifies both; switch signing only once all gateways run
	// code that verifies ES256.
	if err := auth.SetEndUserTokenAlg(os.Getenv("ENDUSER_JWT_ALG")); err != nil {
		slog.Error("invalid ENDUSER_JWT_ALG", "error", err)
		os.Exit(1)
	}
	slog.Info("end-user access tokens", "alg", auth.EndUserTokenAlg())
	redisURL := os.Getenv("REDIS_URL")

	port := os.Getenv("GATEWAY_PORT")
	if port == "" {
		port = "8080"
	}

	// Metrics server listens on a separate private port so it is never
	// exposed through the public ingress. Default 9100 is conventional for
	// node-level exporters and cleanly distinct from the API port.
	metricsPort := os.Getenv("METRICS_PORT")
	if metricsPort == "" {
		metricsPort = "9100"
	}
	buildVersion := os.Getenv("BUILD_VERSION")

	// ── Set up structured logging ──
	logLevel := parseLogLevel(os.Getenv("LOG_LEVEL"))
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: logLevel,
	}))
	slog.SetDefault(logger)

	slog.Info("starting eurobase gateway", "port", port)

	// ── Initialize database connection pool ──
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool, err := db.NewPool(ctx, databaseURL, db.WithSessionReset())
	if err != nil {
		slog.Error("failed to connect to database", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	slog.Info("database connection pool established")

	// Optional second pool for platform-authenticated developer traffic
	// (DATABASE_URL_DEVELOPER → eurobase_developer role, member of
	// eurobase_migrator). Wired only into routes under /platform that
	// run developer-authored SQL/DDL on tenant schemas. SDK runtime
	// traffic stays on the gateway pool above. If the env var is empty
	// (local dev before bootstrap, or staging without the role) we leave
	// developerPool nil and the router falls back to the gateway pool —
	// migrations that need ALTER/REFERENCES will still fail with a clear
	// error from the SET ROLE attempt.
	developerDatabaseURL := os.Getenv("DATABASE_URL_DEVELOPER")
	var developerPool *pgxpool.Pool
	if developerDatabaseURL != "" {
		developerPool, err = db.NewPool(ctx, developerDatabaseURL, db.WithSessionReset())
		if err != nil {
			slog.Error("failed to connect with DATABASE_URL_DEVELOPER", "error", err)
			os.Exit(1)
		}
		defer developerPool.Close()
		slog.Info("developer database connection pool established")
	} else {
		slog.Warn("DATABASE_URL_DEVELOPER not set — platform routes will run on the gateway pool and will fail on tenant DDL until the developer role is configured")
	}

	// Per-project login for SDK customer SQL (/v1/db/sql + RPC) — the
	// step-4 security remediation: customer SQL runs as the project's own
	// `<schema>_func` role through the gateway PgBouncer pooler, never the
	// shared gateway pool (where a role reset in customer SQL could pivot
	// between tenant schemas). Off unless SDK_FUNC_LOGIN=1 so the
	// connection budget and tenant-table ownership can be verified before
	// the flip; requires FUNC_PASSWORD_SECRET (≥32 bytes), the gateway
	// pooler URL, and DATABASE_URL_DEVELOPER (Team routing lookups).
	var sdkLoginResolver *tenantconn.Resolver
	if os.Getenv("SDK_FUNC_LOGIN") == "1" {
		funcSecret := os.Getenv("FUNC_PASSWORD_SECRET")
		switch {
		case len(funcSecret) < tenantlogin.MinSecretLen:
			slog.Error("SDK_FUNC_LOGIN=1 needs FUNC_PASSWORD_SECRET", "min_bytes", tenantlogin.MinSecretLen)
			os.Exit(1)
		case os.Getenv("GATEWAY_DB_POOLER_URL") == "":
			slog.Error("SDK_FUNC_LOGIN=1 needs GATEWAY_DB_POOLER_URL (the gateway PgBouncer tenant alias)")
			os.Exit(1)
		case developerPool == nil:
			slog.Error("SDK_FUNC_LOGIN=1 needs DATABASE_URL_DEVELOPER for Team-tier routing lookups")
			os.Exit(1)
		}
		base, perr := pgx.ParseConfig(os.Getenv("GATEWAY_DB_POOLER_URL"))
		if perr != nil {
			slog.Error("invalid GATEWAY_DB_POOLER_URL", "error", perr)
			os.Exit(1)
		}
		sdkLoginResolver = tenantconn.NewResolver(base, []byte(funcSecret), developerPool, "eurobase-gateway")
		slog.Info("SDK customer SQL runs on per-project logins via the gateway pooler", "pooler_host", base.Host)
	} else {
		slog.Warn("SDK_FUNC_LOGIN not set — SDK customer SQL (/v1/db/sql, RPC) runs on the shared gateway pool")
	}

	// Tenant migrations executor (#190). Runs each migration under a
	// per-tenant LOGIN role the gateway connects as: the developer pool
	// (as migrator) sets the role's derived password, then a short-lived
	// connection AS that role runs the SQL — so a malicious body can reach
	// exactly one tenant. Disabled (endpoint 503) when DDL_PASSWORD_SECRET
	// is unset; never falls back to a privileged pool. See migration 000063.
	// Platform `_ddl` login runner (step 6d, behind PLATFORM_DDL_LOGIN):
	// console/MCP SQL on the shared cluster runs as the tenant's own `_ddl`
	// login instead of eurobase_migrator. Nil keeps the migrator path.
	var platformDDLRunner *tenantconn.DDLRunner
	if os.Getenv("PLATFORM_DDL_LOGIN") == "1" && !tenantlogin.PersistentDDLLogin() {
		slog.Warn("PLATFORM_DDL_LOGIN=1 is ignored unless DDL_PERSISTENT_LOGIN=1 is also set — console SQL stays on eurobase_migrator")
	}

	migrationExec := query.NewMigrationExecutor(developerPool, databaseURL, []byte(os.Getenv("DDL_PASSWORD_SECRET")))
	if migrationExec.Enabled() {
		slog.Info("tenant migrations enabled")
		// Persistent `_ddl` login (step 6): migrations use the login the
		// worker keeps instead of switching it on and off per run. Must be
		// set on the worker too.
		if tenantlogin.PersistentDDLLogin() {
			var ddlEnsurer *tenantlogin.DDLEnsurer
			dbCfg, err := pgx.ParseConfig(databaseURL)
			if err == nil {
				ddlEnsurer, err = tenantlogin.NewDDLEnsurer(developerPool, dbCfg.Database, []byte(os.Getenv("DDL_PASSWORD_SECRET")))
			}
			if err != nil || ddlEnsurer == nil {
				// Same as the worker: log and keep the per-run login.
				slog.Error("DDL_PERSISTENT_LOGIN is set but the DDL login can't be set up — tenant migrations keep switching it per run", "error", err)
			} else {
				migrationExec.WithPersistentLogin(ddlEnsurer.EnsureOne)
				slog.Info("tenant DDL roles use persistent logins")

				// Step 6d: route console/MCP SQL onto the `_ddl` login too.
				// Off unless PLATFORM_DDL_LOGIN=1 (ships dark). Uses a direct
				// (non-pooler) connection as the `_ddl` role, deriving the
				// password from DDL_PASSWORD_SECRET like migrations.
				if os.Getenv("PLATFORM_DDL_LOGIN") == "1" {
					if base, perr := pgx.ParseConfig(databaseURL); perr != nil {
						slog.Error("PLATFORM_DDL_LOGIN set but DATABASE_URL won't parse — console SQL stays on migrator", "error", perr)
					} else {
						platformDDLRunner = tenantconn.NewDDLRunner(base, []byte(os.Getenv("DDL_PASSWORD_SECRET")), ddlEnsurer.EnsureOne)
						if platformDDLRunner != nil {
							slog.Info("console/MCP SQL runs on per-project _ddl logins (PLATFORM_DDL_LOGIN)")
						}
					}
				}
			}
		}
	} else {
		slog.Warn("DDL_PASSWORD_SECRET not set — tenant migrations endpoint will return 503 until configured")
	}

	// ── Set up plan limits ──
	limitsSvc := plans.NewLimitsService(pool)
	if developerPool != nil {
		limitsSvc.WithCatalogPool(developerPool)
	}
	slog.Info("plan limits service initialized")

	// ── Idle-pause worker ── (Phase B of the public-beta launch plan)
	// Hourly scan of Free projects that haven't seen a signed request
	// in 30 days; flips them to state='paused'. The wake-on-request
	// path in the subdomain middleware handles the reverse direction
	// with a deliberate ~30 s pause to make "Pro never pauses" a
	// visible pain point.
	go plans.NewIdlePauseWorker(pool).Run(ctx)
	slog.Info("idle-pause worker scheduled")

	// ── Set up platform auth ──
	platformAuthSvc := auth.NewPlatformAuthService(pool, platformJWTSecret)
	// Wire the developer pool so /platform/auth/account/delete can read
	// public.org_members (REVOKE'd from eurobase_gateway by 000114) when
	// deciding whether the caller would orphan an org.
	if developerPool != nil {
		platformAuthSvc.SetDeveloperPool(developerPool)
	}
	platformAuthSvc.AllowPublicSignup = os.Getenv("ALLOW_PUBLIC_SIGNUP") == "true"
	if os.Getenv("SIGNUP_MX_CHECK") == "true" {
		// Refuse platform signups whose email domain can't receive mail
		// (no MX / A records); a failed lookup is logged and allowed.
		platformAuthSvc.EnableMailDomainCheck(net.DefaultResolver)
		// The contact form too: a reply could never reach such an
		// address, and automated scanners fill it with made-up ones.
		tenant.SetContactMailDomainCheck(platformAuthSvc.RefuseUndeliverableDomain)
	}
	// Every IP-keyed limiter and audit-IP capture (platform auth routes,
	// contact/support/sovereignty forms) resolves the client from the
	// TRUSTED side of X-Forwarded-For — PLATFORM_TRUST_PROXY /
	// PLATFORM_TRUSTED_PROXY_HOPS — so a spoofed leftmost entry can't
	// bypass a limit or poison an audit IP. One config, one resolver.
	clientip.ConfigureFromEnv()
	// Which requests came through the ingress: nginx sends
	// INGRESS_PROXY_SECRET in clientip.IngressHeader; with
	// INGRESS_PROXY_ENFORCE=true, requests without it (sent from inside the
	// cluster) lose their forwarding headers. See
	// docs/runbooks/rate-limits-ip-source.md.
	if n := clientip.ConfigureIngressFromEnv(); n > 0 && n < 32 {
		log.Fatalf("INGRESS_PROXY_SECRET / INGRESS_PROXY_SECRET_PREVIOUS must be at least 32 bytes (got %d)", n)
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("INGRESS_PROXY_ENFORCE")), "true") && !clientip.IngressEnforced() {
		log.Fatalf("INGRESS_PROXY_ENFORCE=true needs INGRESS_PROXY_SECRET")
	}
	if !clientip.IngressConfigured() {
		slog.Warn("INGRESS_PROXY_SECRET not set: forwarding headers are believed from any caller (see docs/runbooks/rate-limits-ip-source.md)")
	}

	// Real-time signup notifications to Discord — optional. When
	// DISCORD_SIGNUPS_WEBHOOK is unset, the notifier is a silent
	// no-op (matches the DISCORD_ALERTS_WEBHOOK pattern in
	// deploy/k8s/{cert,health}-monitor-cronjob.yaml).
	auth.SetDiscordSignupsWebhook(os.Getenv("DISCORD_SIGNUPS_WEBHOOK"))

	// Real-time marketing-site contact-form notifications to Discord.
	// Falls back to DISCORD_SIGNUPS_WEBHOOK when the contact-specific
	// var is unset — contact-form messages are adjacent to signups
	// (both are "new engagement" events, not ops incidents) so
	// routing to the same channel is the sensible default and skips
	// the "add a new key to eurobase-secrets" step. Set
	// DISCORD_CONTACT_WEBHOOK explicitly to route contact pings to a
	// dedicated channel. Empty on both → silent no-op, matching the
	// signup + alerts convention.
	contactWebhook := os.Getenv("DISCORD_CONTACT_WEBHOOK")
	if contactWebhook == "" {
		contactWebhook = os.Getenv("DISCORD_SIGNUPS_WEBHOOK")
	}
	tenant.SetDiscordContactWebhook(contactWebhook)

	// Team-tier priority-support ticket notifications. Same fallback
	// chain as the contact form but starts with the dedicated
	// DISCORD_SUPPORT_WEBHOOK, then the ops-alerts channel
	// (DISCORD_ALERTS_WEBHOOK — already in eurobase-secrets via
	// deploy/create-secrets.sh), then the signups channel. Ops picks
	// which channel via that env chain — no code change needed to
	// re-route.
	supportWebhook := os.Getenv("DISCORD_SUPPORT_WEBHOOK")
	if supportWebhook == "" {
		supportWebhook = os.Getenv("DISCORD_ALERTS_WEBHOOK")
	}
	if supportWebhook == "" {
		supportWebhook = os.Getenv("DISCORD_SIGNUPS_WEBHOOK")
	}
	tenant.SetDiscordSupportWebhook(supportWebhook)

	if !platformAuthSvc.AllowPublicSignup {
		slog.Info("signup gated behind platform_allowlist (set ALLOW_PUBLIC_SIGNUP=true to open)")
	}
	patSvc := auth.NewPATService(pool)
	platformAuth := auth.NewPlatformAuthMiddleware(platformAuthSvc).WithPATService(patSvc)

	// ── River insert-only client for onboarding-drip enqueue (Phase C) ──
	// The gateway only enqueues; the worker pod runs the actual jobs.
	// A River client with no Workers is "insert-only" and safe here.
	riverInsertOnly, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	if err != nil {
		slog.Error("failed to create river insert-only client", "error", err)
		os.Exit(1)
	}
	platformAuthSvc.SetDripEnqueuer(func(ctx context.Context, tx pgx.Tx, userID string, signupTime time.Time) error {
		return workers.EnqueueOnboardingSeries(ctx, riverInsertOnly, tx, userID, signupTime)
	})
	slog.Info("onboarding drip enqueuer wired")

	// ── Set up rate limiter (optional — degrades gracefully) ──
	var limiter *ratelimit.RateLimiter
	if redisURL != "" {
		var err error
		limiter, err = ratelimit.NewRateLimiter(redisURL)
		if err != nil {
			slog.Warn("failed to connect rate limiter to redis, rate limiting disabled", "error", err)
		} else {
			defer limiter.Close()
		}
	} else {
		slog.Warn("REDIS_URL not set, rate limiting disabled")
	}

	// Signup proof-of-work check (ALTCHA, self-hosted): SIGNUP_CHALLENGE=
	// required makes POST /platform/auth/signup need a solved challenge
	// from GET /platform/auth/signup/challenge. The key is
	// SIGNUP_CHALLENGE_SECRET (≥32 bytes); without it in production the
	// gateway refuses to start rather than silently leave signup open.
	// A misspelt value must not leave the check off in production either.
	challengeEnv, challengeSuffix := os.Getenv("ENV"), os.Getenv("DOMAIN_SUFFIX")
	challengeProd := challengeEnv == "production" || challengeEnv == "prod" || strings.HasSuffix(challengeSuffix, "eurobase.app")
	switch mode := os.Getenv("SIGNUP_CHALLENGE"); mode {
	case "required":
		sc, err := auth.NewSignupChallenge(os.Getenv("SIGNUP_CHALLENGE_SECRET"))
		if err != nil {
			if challengeProd {
				log.Fatalf("FATAL: SIGNUP_CHALLENGE=required but %v", err)
			}
			slog.Warn("SIGNUP_CHALLENGE=required ignored", "error", err)
			break
		}
		if limiter != nil {
			sc.SetClaimer(limiter.ClaimOnce)
		} else {
			slog.Warn("signup challenge without Redis: a solved challenge can be reused until it expires")
		}
		platformAuthSvc.EnableSignupChallenge(sc)
		slog.Info("signup challenge required")
	case "", "off":
	default:
		if challengeProd {
			log.Fatalf("FATAL: unknown SIGNUP_CHALLENGE value %q (use \"required\" or \"off\")", mode)
		}
		slog.Warn("unknown SIGNUP_CHALLENGE value, check off", "value", mode)
	}

	// ── Set up S3 client for Scaleway Object Storage (optional — degrades gracefully) ──
	var s3Client *storage.S3Client
	scwAccessKey := os.Getenv("SCW_ACCESS_KEY")
	scwSecretKey := os.Getenv("SCW_SECRET_KEY")
	scwS3Endpoint := os.Getenv("SCW_S3_ENDPOINT")
	scwS3Region := os.Getenv("SCW_S3_REGION")
	if scwAccessKey != "" && scwSecretKey != "" {
		if scwS3Endpoint == "" {
			scwS3Endpoint = "https://s3.fr-par.scw.cloud"
		}
		var s3Err error
		s3Client, s3Err = storage.NewS3Client(scwS3Endpoint, scwS3Region, scwAccessKey, scwSecretKey)
		if s3Err != nil {
			slog.Error("failed to create S3 client, storage routes will be disabled", "error", s3Err)
		}
	} else {
		slog.Warn("SCW_ACCESS_KEY / SCW_SECRET_KEY not set, storage routes disabled")
	}

	// ── Set up Scaleway TEM email client (optional — degrades gracefully) ──
	scwTEMKey := os.Getenv("SCW_TEM_SECRET_KEY")
	scwTEMRegion := os.Getenv("SCW_TEM_REGION")
	scwTEMProjectID := os.Getenv("SCW_TEM_PROJECT_ID")
	if scwTEMProjectID == "" {
		scwTEMProjectID = os.Getenv("SCW_PROJECT_ID") // fallback to main project ID
	}
	emailFromAddr := os.Getenv("EMAIL_FROM_ADDRESS")
	emailFromName := os.Getenv("EMAIL_FROM_NAME")
	consoleURL := os.Getenv("CONSOLE_URL")
	if consoleURL == "" {
		consoleURL = "http://localhost:5173"
	}

	emailClient := email.NewEmailClient(scwTEMKey, scwTEMRegion, scwTEMProjectID, emailFromAddr, emailFromName)
	var emailService *email.EmailService
	if emailClient.Configured() {
		emailService = email.NewEmailService(emailClient, pool, consoleURL)
		slog.Info("email service configured (Scaleway TEM)")
	} else {
		emailService = email.NewEmailService(emailClient, pool, consoleURL)
		slog.Warn("SCW_TEM_SECRET_KEY or EMAIL_FROM_ADDRESS not set, emails will be logged instead of sent")
	}
	// Product updates (admin broadcasts) go out from their own sender
	// when EMAIL_FROM_ADDRESS_BULK is set (a separately registered
	// sending domain), keeping them apart from sign-in mail.
	emailService.WithBulkSender(os.Getenv("EMAIL_FROM_ADDRESS_BULK"), os.Getenv("EMAIL_FROM_NAME_BULK"))
	// Replies to Eurobase's own mail (console accounts, notices, bulk
	// mail) go to EMAIL_REPLY_TO; project mail to app users never.
	emailService.WithReplyTo(email.ReplyToFromEnv())

	// Auth email log (000135): the gateway role may only insert; the
	// console reads it and the cleanup deletes on the developer pool.
	emailService.WithDeliveryLog(email.NewDeliveryLog(pool))
	if developerPool != nil {
		gateway.StartEmailLogCleanup(ctx, developerPool)
		// SQL log (000139): 30-day retention, same pattern.
		sqllog.StartCleanup(ctx, developerPool)
	}
	// Outbound SMTP blocked by the hosting provider: custom-SMTP connect
	// timeouts are explained as that, and the console shows a notice.
	email.SetSMTPEgressBlocked(os.Getenv("CUSTOM_SMTP_EGRESS_BLOCKED") == "true")

	// Wire email into platform auth.
	platformAuthSvc.SetEmailService(emailService)

	// ── Console passkey MFA (#621) ──
	// RP id / origin default to the CONSOLE_URL host (console.eurobase.app
	// in prod — deliberately not the eurobase.app suffix, which tenant
	// apps share). WEBAUTHN_RP_ID / WEBAUTHN_RP_ORIGINS override.
	// Fails closed: with the developer pool present, a WebAuthn setup
	// error aborts startup — running without passkeys would let accounts
	// that enrolled one sign in with the password alone.
	if developerPool != nil {
		pkCfg, err := auth.PasskeyConfigFromConsoleURL(consoleURL, os.Getenv("WEBAUTHN_RP_ID"), os.Getenv("WEBAUTHN_RP_ORIGINS"))
		if err == nil {
			err = platformAuthSvc.EnablePasskeys(pkCfg)
		}
		if err != nil {
			slog.Error("failed to configure console passkeys", "error", err)
			os.Exit(1)
		}
		slog.Info("console passkeys enabled", "rp_id", pkCfg.RPID, "origins", pkCfg.RPOrigins)
	} else {
		// Without the developer pool passkeys are off, and SignIn would
		// hand password-only sessions to accounts that enrolled one.
		// Acceptable in local dev; never in production.
		env := strings.ToLower(os.Getenv("ENV"))
		suffix := strings.ToLower(os.Getenv("DOMAIN_SUFFIX"))
		if env == "production" || env == "prod" || strings.HasSuffix(suffix, "eurobase.app") {
			slog.Error("DATABASE_URL_DEVELOPER not set on a production-looking environment — console passkey MFA cannot be enforced; refusing to start")
			os.Exit(1)
		}
		slog.Warn("DATABASE_URL_DEVELOPER not set — console passkeys disabled")
	}

	// ── Developer-account OAuth sign-in (GitHub #1135 / Google #1136) ──
	// Optional: enabled per provider when its app credentials are set.
	// The provider redirect_uri is built from the gateway's public base
	// (PLATFORM_BASE_URL, e.g. https://api.eurobase.app); the session is
	// handed back to the console at CONSOLE_URL.
	{
		oauthBase := os.Getenv("PLATFORM_BASE_URL")
		oauthProviders := map[string]auth.PlatformOAuthProvider{
			"github": {
				ClientID:     os.Getenv("GITHUB_OAUTH_CLIENT_ID"),
				ClientSecret: os.Getenv("GITHUB_OAUTH_CLIENT_SECRET"),
			},
			"google": {
				ClientID:     os.Getenv("GOOGLE_OAUTH_CLIENT_ID"),
				ClientSecret: os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET"),
			},
		}
		platformAuthSvc.EnablePlatformOAuth(oauthProviders, oauthBase, consoleURL)
		if names := platformAuthSvc.PlatformOAuthProviderNames(); len(names) > 0 {
			slog.Info("developer-account oauth enabled", "providers", names)
		}
	}

	// ── Set up GatewayAPI SMS client (optional — degrades gracefully) ──
	smsAPIToken := os.Getenv("GATEWAYAPI_TOKEN")
	smsSender := os.Getenv("SMS_SENDER")
	smsClient := sms.NewClient(smsAPIToken, smsSender)
	var smsService *sms.Service
	if smsClient.Configured() {
		smsService = sms.NewService(smsClient, pool)
		slog.Info("sms service configured (GatewayAPI)")
	} else {
		smsService = sms.NewService(smsClient, pool)
		slog.Warn("GATEWAYAPI_TOKEN not set, SMS will be logged instead of sent")
	}

	// ── Set up realtime WebSocket hub ──
	hub := realtime.NewHub()
	go hub.Run()
	// Close realtime connections whose API key was rotated or regenerated
	// away: the key is only checked when a connection opens.
	go hub.RunKeySweep(ctx, 30*time.Second, realtime.PoolKeyCheck(pool))
	// The same for connections opened with a console session or an app
	// user's token: expired, no longer a member, project not active.
	go hub.RunSessionSweep(ctx, 60*time.Second)
	slog.Info("realtime hub started")

	// Set up Redis bridge for cross-instance realtime fan-out (optional).
	var rtBridge *realtime.RedisBridge
	if redisURL != "" {
		var bridgeErr error
		rtBridge, bridgeErr = realtime.NewRedisBridge(redisURL, hub)
		if bridgeErr != nil {
			slog.Warn("failed to connect realtime redis bridge, cross-instance fan-out disabled",
				"error", bridgeErr,
			)
		} else {
			go rtBridge.Subscribe(ctx)
			defer rtBridge.Close()
		}
	} else {
		slog.Warn("REDIS_URL not set, realtime cross-instance fan-out disabled")
	}
	_ = rtBridge // Available for cross-instance fan-out via EventPublisher.

	// ── Periodic sweeper for expired OAuth state rows (closes #58) ──
	// 10-minute cadence matches the state TTL so a row sits in the
	// table for at most ~20 minutes after expiry. consumeOAuthState
	// no longer cleans opportunistically on lookup miss, so this
	// goroutine is the sole reaper.
	go enduser.RunOAuthStateSweeper(ctx, pool, 10*time.Minute)

	// ── Set up request log pipeline ──
	logCh := make(chan gateway.LogEntry, 10000)
	gateway.StartLogWriter(ctx, pool, logCh)
	gateway.StartLogCleanup(ctx, pool)
	slog.Info("request logging pipeline started")

	// ── Start token cleanup job (expired refresh/email tokens across all tenants) ──
	// Team projects' tokens live on their dedicated database (#681): the
	// job opens a short-lived owner pool there — never the shared cluster.
	var tokenCipher *dbprovider.Cipher
	if vk := os.Getenv("VAULT_ENCRYPTION_KEY"); vk != "" {
		if c, err := dbprovider.NewCipher(vk, dbprovider.CipherVersion); err != nil {
			slog.Error("token cleanup: VAULT_ENCRYPTION_KEY invalid — Team projects' tokens won't be cleaned", "error", err)
		} else {
			tokenCipher = c
		}
	}
	tokenRepo := dbprovider.NewRepo(pool)
	gateway.StartTokenCleanup(ctx, pool, func(ctx context.Context, projectID string) (*pgxpool.Pool, error) {
		p, err := dbprovider.OpenOwnerPool(ctx, tokenRepo, tokenCipher, projectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return p, err
	})
	slog.Info("token cleanup job started")

	// ── Start usage alerts job (daily scan, 80/90/100% thresholds) ──
	limitsSvc.StartUsageAlerts(ctx, emailService)
	slog.Info("usage alerts job started")

	// ── Dev mode: bypass platform auth for local testing ──
	// Refuses to start if DEV_MODE is true on a production-looking host, so a
	// stray env var can't silently disable auth. Override with ALLOW_DEV_MODE_IN_PROD=true
	// (you'd never set that on a real deploy).
	devMode := os.Getenv("DEV_MODE") == "true"
	if devMode && os.Getenv("ALLOW_DEV_MODE_IN_PROD") != "true" {
		env := strings.ToLower(os.Getenv("ENV"))
		suffix := strings.ToLower(os.Getenv("DOMAIN_SUFFIX"))
		if env == "production" || env == "prod" || strings.HasSuffix(suffix, "eurobase.app") {
			log.Fatal("FATAL: DEV_MODE=true detected on a production-looking environment. " +
				"This disables all platform auth. Refuse to start. " +
				"Set ALLOW_DEV_MODE_IN_PROD=true to override (you shouldn't).")
		}
	}
	if devMode {
		slog.Warn("DEV MODE ACTIVE — platform auth is bypassed; never run this in production")
	}

	// ── Set up vault (encrypted secrets storage) ──
	// Required in production — OAuth secrets and vault entries need encryption.
	var vaultSvc *vault.VaultService
	if vaultKey := os.Getenv("VAULT_ENCRYPTION_KEY"); vaultKey != "" {
		var vaultErr error
		vaultSvc, vaultErr = vault.NewVaultService(pool, vaultKey)
		if vaultErr != nil {
			slog.Error("failed to initialize vault", "error", vaultErr)
			if !devMode {
				log.Fatalf("FATAL: vault initialization failed in production: %v", vaultErr)
			}
		} else {
			slog.Info("vault service initialized")
		}
	} else if !devMode {
		log.Fatal("FATAL: VAULT_ENCRYPTION_KEY is required in production — OAuth secrets cannot be stored without encryption")
	} else {
		slog.Warn("VAULT_ENCRYPTION_KEY not set, vault disabled (dev mode)")
	}

	// ── Migrate legacy plaintext OAuth secrets into the vault ──
	// Idempotent: once secrets have been moved, subsequent runs scan no rows.
	if vaultSvc != nil && vaultSvc.Configured() {
		if err := tenant.MigrateOAuthSecretsToVault(ctx, pool, vaultSvc); err != nil {
			slog.Error("oauth secret migration failed", "error", err)
		}
	}

	// ── Set up subdomain middleware for SDK URLs ({slug}.eurobase.app) ──
	domainSuffix := os.Getenv("DOMAIN_SUFFIX")
	if domainSuffix == "" {
		domainSuffix = "eurobase.app"
	}
	subdomainMw := auth.NewSubdomainMiddleware(pool, domainSuffix)
	// Custom domains (#15): resolve verified custom hosts to their project.
	// The resolver keeps an in-memory set of verified hostnames (refreshed
	// from public.project_domains) so the globally-mounted middleware gates
	// the per-request DB lookup in O(1). Inert until a project verifies a
	// domain and ingress accepts the host (PR 2b).
	cdVerifiedHosts := customdomain.NewVerifiedHostCache(pool)
	cdVerifiedHosts.Start(ctx)
	subdomainMw.WithVerifiedHostChecker(cdVerifiedHosts)

	// ── Edge Functions runner URL (internal ClusterIP of the Deno runner) ──
	fnRunnerURL := os.Getenv("FUNCTION_RUNNER_URL") // e.g. http://functions:8000
	if fnRunnerURL != "" {
		slog.Info("edge functions runner configured", "url", fnRunnerURL, "free_url", os.Getenv("FUNCTION_RUNNER_URL_FREE"))
	} else {
		slog.Warn("FUNCTION_RUNNER_URL not set, edge function invocation will return 501")
	}

	// ── Functions runner HMAC signer ──
	// Closes layer 3 of advisory GHSA-7428-mvpp-rhr7. The runner verifies
	// the signature on every /invoke; cluster-internal forgery is blocked.
	// Production: secret missing aborts startup. Dev/staging without
	// FUNCTIONS_RUNNER_HMAC_SECRET runs unsigned (the runner is in soft
	// mode by default, so requests still succeed); a clear warning is
	// logged.
	var fnSigner *functions.Signer
	if secret := os.Getenv("FUNCTIONS_RUNNER_HMAC_SECRET"); secret != "" {
		s, err := functions.NewSigner(secret)
		if err != nil {
			log.Fatalf("FATAL: FUNCTIONS_RUNNER_HMAC_SECRET invalid: %v", err)
		}
		fnSigner = s
		slog.Info("functions runner HMAC signing enabled")
	} else {
		// Fail closed in obvious-prod environments. Same fence shape as
		// DEV_MODE (line ~219).
		env := strings.ToLower(os.Getenv("ENV"))
		suffix := strings.ToLower(os.Getenv("DOMAIN_SUFFIX"))
		if env == "production" || env == "prod" || strings.HasSuffix(suffix, "eurobase.app") {
			log.Fatal("FATAL: FUNCTIONS_RUNNER_HMAC_SECRET is required in production. " +
				"Generate via `openssl rand -hex 32` and add to the eurobase-secrets k8s Secret.")
		}
		slog.Warn("FUNCTIONS_RUNNER_HMAC_SECRET not set — gateway will send UNSIGNED requests to the functions runner. Only acceptable in dev/staging while the runner is in soft mode.")
	}

	// Team-tier SDK routing safety fence.
	// TEAM_TIER_ROUTING=1 turns on the router's SDK path from the
	// shared pool to per-project dedicated pools. The dedicated pool
	// opens as eurobase_gateway (non-owner) so RLS binds for
	// end-user traffic — but only if the runtime credential has
	// been provisioned by BootstrapDedicated. That path is gated on
	// RUNTIME_PASSWORD_SECRET (see internal/workers/provision_team_db.go
	// which explicitly skips bootstrap and leaves runtime_username
	// NULL when the secret is empty). If the flag is on and the
	// secret is empty, EVERY new Team-tier project has NULL runtime
	// creds and every SDK request would hit the pool cache's
	// ErrRuntimeCredMissing → shared-pool fallback → loud 42P01,
	// which is technically safe but a 100% outage. Better to fail
	// startup so the misconfiguration is caught at deploy time.
	if os.Getenv("TEAM_TIER_ROUTING") == "1" && len(os.Getenv("RUNTIME_PASSWORD_SECRET")) == 0 {
		log.Fatal("FATAL: TEAM_TIER_ROUTING=1 requires RUNTIME_PASSWORD_SECRET to be set. " +
			"Without it, ProvisionTeamDatabaseWorker skips bootstrap and every dedicated instance " +
			"lands with NULL runtime credentials, and every Team-tier SDK request would fall back " +
			"to the shared pool (42P01). Generate via `openssl rand -hex 32` and add to eurobase-secrets.")
	}

	// ── CORS allowlist ──
	// Always include wildcarded project subdomains + apex of the configured
	// domain suffix; callers can extend with ALLOWED_ORIGINS (comma-separated).
	allowedOrigins := []string{
		"https://*." + domainSuffix,
		"https://" + domainSuffix,
	}
	if extra := os.Getenv("ALLOWED_ORIGINS"); extra != "" {
		for _, o := range strings.Split(extra, ",") {
			if o = strings.TrimSpace(o); o != "" {
				allowedOrigins = append(allowedOrigins, o)
			}
		}
	}
	if devMode {
		allowedOrigins = append(allowedOrigins, "http://localhost:3000", "http://localhost:5173", "http://127.0.0.1:3000", "http://127.0.0.1:5173")
	}
	slog.Info("cors allowlist configured", "origins", allowedOrigins)

	// ── Start DSAR export cleanup job (delete expired exports + S3 objects hourly) ──
	if s3Client != nil {
		exportCleanupSvc := compliance.NewExportService(pool, s3Client, nil)
		go func() {
			ticker := time.NewTicker(1 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					exportCleanupSvc.CleanupExpired(ctx)
				}
			}
		}()
		slog.Info("DSAR export cleanup job started (hourly)")
	}

	// ── Set up Prometheus metrics (served on a private port) ──
	metricsReg := metrics.New(buildVersion)
	go func() {
		if err := metricsReg.Serve(ctx, "0.0.0.0:"+metricsPort); err != nil {
			slog.Error("metrics server error", "error", err)
		}
	}()

	// ── Personal-data access logger (Tier-1 GDPR #4) ──
	// Async, sampled, batched writer to public.data_access_log. Reads on the
	// gateway pool; never on the request critical path. Config:
	//   AUDIT_DATA_ACCESS_ENABLED      "false" disables it entirely (default on)
	//   AUDIT_DATA_ACCESS_READ_SAMPLE  P(log) for reads, 0..1 (default 1 = all)
	accessCfg := audit.DefaultAccessRecorderConfig()
	if os.Getenv("AUDIT_DATA_ACCESS_ENABLED") == "false" {
		accessCfg.Enabled = false
	}
	if v := os.Getenv("AUDIT_DATA_ACCESS_READ_SAMPLE"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f <= 1 {
			accessCfg.ReadSample = f
		} else {
			slog.Warn("ignoring invalid AUDIT_DATA_ACCESS_READ_SAMPLE", "value", v)
		}
	}
	accessRecorder := audit.NewAccessRecorder(pool, accessCfg)

	// ── Unsubscribe token signer (Phase C) ──
	// HMAC-signs opt-out URLs baked into every outbound platform
	// mail footer. Shares the PLATFORM_JWT_SECRET so gateway +
	// worker agree on the derived HMAC key.
	unsubSigner := email.NewUnsubscribeSigner(platformJWTSecret)

	// ── Billing service (Mollie) ──
	// Feature-flagged behind BILLING_ENABLED — every checkout call
	// short-circuits to 503 until PR 8 flips the flag in prod. The
	// Mollie client is constructed with the API key that matches
	// MOLLIE_ENV; a mismatched prefix logs a warning at construction
	// time. Empty MOLLIE_API_KEY_* also boots cleanly (returns
	// ErrUnauthorized from every endpoint) so the process runs in
	// environments without secrets wired.
	billingEnabled := os.Getenv("BILLING_ENABLED") == "true"
	mollieEnv := mollie.EnvTest
	if os.Getenv("MOLLIE_ENV") == "live" {
		mollieEnv = mollie.EnvLive
	}
	mollieAPIKey := os.Getenv("MOLLIE_API_KEY_TEST")
	if mollieEnv == mollie.EnvLive {
		mollieAPIKey = os.Getenv("MOLLIE_API_KEY_LIVE")
	}
	mollieClient := mollie.NewClient(mollie.Config{
		APIKey: mollieAPIKey,
		Env:    mollieEnv,
	})
	consoleBaseURL := os.Getenv("CONSOLE_BASE_URL")
	if consoleBaseURL == "" {
		consoleBaseURL = "https://console.eurobase.app"
	}
	platformBaseURL := os.Getenv("PLATFORM_BASE_URL")
	if platformBaseURL == "" {
		platformBaseURL = "https://api.eurobase.app"
	}
	// billing.NewService takes the gateway pool for its non-PII
	// paths (subscriptions, invoices, projects, platform_users);
	// WithDeveloperPool attaches the eurobase_developer pool for
	// the billing-PII paths (public.billing_profiles reads +
	// writes, and the invoice-render JOIN on it). Migration 000106
	// REVOKEs billing_profiles from gateway, so those queries will
	// fail 42501 without this — see PR #443 review.
	proPlusOn, proPlusAllowlist := proPlusCheckoutMode(os.Getenv("PRO_PLUS_CHECKOUT_ENABLED"))
	upgradeOn, upgradeAllowlist := proPlusMode("PRO_PLUS_UPGRADE_ENABLED", os.Getenv("PRO_PLUS_UPGRADE_ENABLED"))
	billingSvc := billing.NewService(pool, mollieClient, billing.Config{
		ConsoleBaseURL: consoleBaseURL,
		WebhookBaseURL: platformBaseURL,
		Mode:           string(mollieEnv),
		// Buying a Team project (#1060); off until Team launches.
		TeamCheckoutEnabled: os.Getenv("TEAM_CHECKOUT_ENABLED") == "true",
		// Buying a Pro+ project (#1057): off, allowlisted accounts only,
		// or everyone (proPlusCheckoutMode).
		ProPlusCheckoutEnabled: proPlusOn,
		ProPlusAllowlistOnly:   proPlusAllowlist,
		// Paying to move an existing Free / Pro project to Pro+ (#685);
		// off by default.
		ProPlusUpgradeEnabled:       upgradeOn,
		ProPlusUpgradeAllowlistOnly: upgradeAllowlist,
	}, billingEnabled).WithMetrics(metricsReg).WithStorage(s3Client).WithInvoiceMailer(emailService).WithDeveloperPool(developerPool).
		WithOpsAlerts(os.Getenv("DISCORD_ALERTS_WEBHOOK"))
	if billingEnabled {
		slog.Info("billing: enabled", "mollie_env", mollieEnv)
	} else {
		slog.Info("billing: disabled (BILLING_ENABLED not 'true')")
	}

	// Downgrade sweep — hourly goroutine that flips past-due
	// grace-elapsed and legacy-Pro grace-elapsed projects back to
	// Free. Only started when billing is enabled; otherwise the
	// grace timestamps set by migration 000080 aren't yet relevant.
	if billingEnabled {
		downgradeSvc := billing.NewDowngradeService(pool, mollieClient, emailService, "hello@eurobase.app").
			WithOpsAlerts(os.Getenv("DISCORD_ALERTS_WEBHOOK"))
		downgradeSvc.StartLoop(ctx)

		// Pending-project sweeper — hourly goroutine that cleans up
		// pending_projects rows abandoned before Mollie completed
		// checkout (#406). Same shape as the downgrade sweep;
		// unresolved rows past 24h are deleted, resolved-but-stale
		// rows are logged for ops attention.
		// A checkout with a payment the webhook didn't finish is
		// resumed by the sweep (ResumePendingActivation).
		pendingSweeper := billing.NewPendingSweeper(pool).WithResume(billingSvc.ResumePendingActivation)
		pendingSweeper.StartLoop(ctx)
	}

	// ── Team-tier SSO wiring ──
	// PLATFORM_ENCRYPTION_KEY must be exactly 32 bytes (raw) for
	// AES-256. Encoded as hex in the env for readability (64 hex
	// chars → 32 bytes). Empty is legal in dev; disables SSO config
	// writes but doesn't crash — endpoints return 503 so the console
	// degrades gracefully.
	var ssoWiring gateway.SSOWiring
	{
		platformEncKeyHex := os.Getenv("PLATFORM_ENCRYPTION_KEY")
		var platformEncKey []byte
		if platformEncKeyHex != "" {
			b, err := hex.DecodeString(platformEncKeyHex)
			if err != nil {
				log.Fatalf("PLATFORM_ENCRYPTION_KEY must be hex-encoded: %v", err)
			}
			platformEncKey = b
		}
		orgsSvc, err := tenant.NewOrgsService(developerPool, platformEncKey)
		if err != nil {
			log.Fatalf("orgs service init failed: %v", err)
		}
		consoleURL := consoleBaseURL
		if consoleURL == "" {
			consoleURL = "https://console.eurobase.app"
		}
		platformBaseURL := os.Getenv("PLATFORM_BASE_URL")
		if platformBaseURL == "" {
			platformBaseURL = "https://api.eurobase.app"
		}
		oidcClient := oidc.NewClient()
		// Redirect back to /login so the login page's fragment handler
		// picks up `#access_token=...`. Landing on `/` would go through
		// the app-layout auth guard, which strips the fragment on its
		// bounce to /login and loses the token.
		ssoH := auth.NewSSOHandler(pool, platformAuthSvc, gateway.NewOrgsSSOAdapter(orgsSvc), oidcClient, auth.SSOConfig{
			PlatformJWTSecret:  []byte(platformJWTSecret),
			ConsoleRedirectURL: strings.TrimRight(consoleURL, "/") + "/login",
			CallbackURL:        platformBaseURL + "/platform/auth/sso/callback",
		})
		ssoWiring = gateway.SSOWiring{
			Orgs:       orgsSvc,
			SSOHandler: ssoH,
		}
		if !orgsSvc.SSOConfigWritable() {
			slog.Info("SSO surface enabled but PLATFORM_ENCRYPTION_KEY unset — org config writes will 503")
		} else {
			slog.Info("SSO surface enabled with encrypted client_secret storage")
		}
	}

	// ── Set up chi router (extracted for testability) ──
	// Load the CLOUD Act Exposure Checker vendor DB from the
	// embedded YAML (git submodule at internal/sovereignty/data).
	// A load failure is non-fatal — the gateway starts and the
	// checker routes just don't register. Any deploy where the
	// submodule wasn't checked out surfaces here at boot rather
	// than as a 500 on the first request.
	sovereigntyReg, sovErr := sovereignty.LoadEmbedded()
	if sovErr != nil {
		slog.Warn("sovereignty checker: vendor DB unavailable, routes disabled",
			"error", sovErr)
		sovereigntyReg = nil
	} else {
		slog.Info("sovereignty checker: vendor DB loaded",
			"count", sovereigntyReg.Count())
	}

	// Free/Pro → Team tier upgrade orchestrator. Uses developerPool
	// so writes on project_upgrades hit eurobase_developer (member
	// of migrator); the service SET LOCAL ROLE elevates inside each
	// tx. riverInsertOnly is the same client used for the drip enqueue
	// above — see internal/upgrade for the state machine flow.
	upgradeSvc := upgrade.NewService(developerPool, riverInsertOnly)
	// Paid upgrades (#685): billing hands a paid checkout to the upgrade
	// service; the sweep finishes what a webhook left half done. Runs
	// whatever PRO_PLUS_UPGRADE_ENABLED says, so checkouts opened before
	// it was switched off still finish.
	billingSvc.WithUpgrades(paidUpgrades{upgradeSvc})
	if billingEnabled {
		billingSvc.StartUpgradeBillingSweep(ctx)
	}

	// Customer webhooks and function triggers (#845): the router's write
	// paths enqueue deliveries on the project_events queue; the worker
	// sends them.
	projectEvents := events.NewEmitter(pool, events.RiverInserter(riverInsertOnly))

	r := gateway.NewRouter(pool, developerPool, migrationExec, platformAuth, platformAuthSvc, limiter, accessRecorder, s3Client, hub, logCh, subdomainMw, emailService, smsService, limitsSvc, vaultSvc, fnRunnerURL, fnSigner, os.Getenv("FUNCTIONS_RUNNER_HMAC_SECRET"), metricsReg, allowedOrigins, unsubSigner, billingSvc, ssoWiring, sovereigntyReg, upgradeSvc, sdkLoginResolver, gateway.PlatformDDLLogin(platformDDLRunner), projectEvents, devMode)

	// ── Start HTTP server ──
	srv := &http.Server{
		Addr:        ":" + port,
		Handler:     r,
		ReadTimeout: 10 * time.Second,
		// Above gateway.FunctionInvokeTimeout (70 s) so an edge-function
		// invocation's answer is written; other requests end at the
		// router's 30 s timeout (gateway.RequestTimeout).
		WriteTimeout: gateway.FunctionInvokeTimeout + 5*time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// ── Graceful shutdown ──
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		slog.Info("gateway listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	sig := <-sigCh
	slog.Info("received shutdown signal", "signal", sig.String())

	// Long enough for an edge-function invocation in flight to finish
	// (terminationGracePeriodSeconds in gateway.yaml stays above it).
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), gateway.FunctionInvokeTimeout+5*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "error", err)
		os.Exit(1)
	}

	// Flush buffered data-access-log events before closing the pool.
	accessRecorder.Close(shutdownCtx)

	// Enqueue project events (#845) still waiting in memory.
	if err := projectEvents.Wait(shutdownCtx); err != nil {
		slog.Warn("project events still queued at shutdown were dropped", "error", err)
	}

	pool.Close()
	slog.Info("gateway shut down cleanly")
}

// createAdmin creates an initial admin platform user.
// Usage: go run ./cmd/gateway --create-admin email password
func createAdmin() {
	if len(os.Args) < 4 {
		fmt.Fprintf(os.Stderr, "Usage: %s --create-admin <email> <password>\n", os.Args[0])
		os.Exit(1)
	}

	email := os.Args[2]
	password := os.Args[3]

	databaseURL := requireEnv("DATABASE_URL")

	ctx := context.Background()
	pool, err := db.NewPool(ctx, databaseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to connect to database: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()

	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to hash password: %v\n", err)
		os.Exit(1)
	}

	var userID string
	err = pool.QueryRow(ctx,
		`INSERT INTO platform_users (email, password_hash, email_confirmed_at)
		 VALUES ($1, $2, now())
		 ON CONFLICT (email) WHERE email != ''
		 DO UPDATE SET password_hash = EXCLUDED.password_hash
		 RETURNING id`,
		email, string(hash),
	).Scan(&userID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create admin user: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Admin user created: %s (id: %s)\n", email, userID)
}

// requireEnv reads a required environment variable or exits with an error.
func requireEnv(key string) string {
	val := os.Getenv(key)
	if val == "" {
		slog.Error("required environment variable not set", "key", key)
		os.Exit(1)
	}
	return val
}

// parseLogLevel converts a string log level to slog.Level.
func parseLogLevel(level string) slog.Level {
	switch level {
	case "DEBUG", "debug":
		return slog.LevelDebug
	case "WARN", "warn":
		return slog.LevelWarn
	case "ERROR", "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// proPlusCheckoutMode reads PRO_PLUS_CHECKOUT_ENABLED: "true" opens Pro+
// to every account, "allowlist" to accounts with pro_plus_access only;
// unset or "false" keeps it off. Any other value keeps it off and is
// logged (fail closed).
func proPlusCheckoutMode(v string) (on, allowlistOnly bool) {
	return proPlusMode("PRO_PLUS_CHECKOUT_ENABLED", v)
}

// proPlusMode reads a Pro+ switch (PRO_PLUS_CHECKOUT_ENABLED,
// PRO_PLUS_UPGRADE_ENABLED) the same way: "true", "allowlist" (accounts with
// pro_plus_access only), unset / "false" off, anything else off and logged.
func proPlusMode(name, v string) (on, allowlistOnly bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true":
		return true, false
	case "allowlist":
		return true, true
	case "", "false":
		return false, false
	default:
		slog.Error(name+" has an unknown value; it stays off", "value", v)
		return false, false
	}
}

// paidUpgrades adapts upgrade.Service to billing.UpgradeRequester (billing
// can't import upgrade).
type paidUpgrades struct{ svc *upgrade.Service }

func (p paidUpgrades) Preflight(ctx context.Context, projectID, toPlan string) ([]upgradecopy.Finding, error) {
	return p.svc.Preflight(ctx, projectID, toPlan)
}

func (p paidUpgrades) RequestPaidUpgrade(ctx context.Context, checkoutID string) (string, bool, error) {
	id, err := p.svc.RequestPaidUpgrade(ctx, checkoutID)
	refuse := errors.Is(err, upgrade.ErrProjectNotFound) || errors.Is(err, upgrade.ErrAlreadyTeam) ||
		errors.Is(err, upgrade.ErrUpgradeInFlight) || errors.Is(err, upgrade.ErrPayingProject)
	return id, refuse, err
}

func (p paidUpgrades) UpgradeStateForCheckout(ctx context.Context, checkoutID string) (string, error) {
	return p.svc.UpgradeStateForCheckout(ctx, checkoutID)
}
