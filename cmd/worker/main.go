// Package main is the entrypoint for the Eurobase River worker process.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"time"
	// Embed IANA tzdata so time.LoadLocation works in the alpine runtime
	// image, which ships no /usr/share/zoneinfo (cron schedule timezones).
	_ "time/tzdata"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/audit/export"
	"github.com/eurobase/euroback/internal/compliance"
	"github.com/eurobase/euroback/internal/cron"
	"github.com/eurobase/euroback/internal/db"
	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/email"
	"github.com/eurobase/euroback/internal/functions"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/k8sapi"
	"github.com/eurobase/euroback/internal/pgbouncerconf"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/eurobase/euroback/internal/storage"
	"github.com/eurobase/euroback/internal/tenant"
	"github.com/eurobase/euroback/internal/tenantlogin"
	"github.com/eurobase/euroback/internal/upgrade"
	"github.com/eurobase/euroback/internal/vault"
	"github.com/eurobase/euroback/internal/workers"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

func main() {
	// ── Check for --migrate-only flag ──
	migrateOnly := len(os.Args) > 1 && os.Args[1] == "--migrate-only"

	// ── Load configuration from environment variables ──
	databaseURL := requireEnv("DATABASE_URL")

	// ── Set up structured logging ──
	logLevel := parseLogLevel(os.Getenv("LOG_LEVEL"))
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: logLevel,
	}))
	slog.SetDefault(logger)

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

	// developerPool is wired to eurobase_developer (member of
	// eurobase_migrator with INHERIT) so workers that need
	// SET LOCAL ROLE eurobase_migrator can elevate. Used by the
	// upgrade confirm sweeper (team-tier/upgrade series) — the
	// gateway pool is eurobase_gateway which is NOT a member of
	// migrator and can't SET ROLE. Falls back to `pool` in dev.
	developerPool := pool
	if devURL := os.Getenv("DATABASE_URL_DEVELOPER"); devURL != "" {
		dp, err := db.NewPool(ctx, devURL, db.WithSessionReset())
		if err != nil {
			slog.Error("failed to connect to developer database", "error", err)
			os.Exit(1)
		}
		developerPool = dp
		defer dp.Close()
		slog.Info("developer database connection pool established")
	} else {
		slog.Warn("DATABASE_URL_DEVELOPER not set — falling back to gateway pool; upgrade confirm sweeper will fail in prod (gateway role can't SET ROLE migrator)")
	}

	// ── Run River schema migrations ──
	slog.Info("running river schema migrations")
	// As eurobase_migrator (developer login + SET ROLE): River's migrator
	// reads the catalog (information_schema), which the runtime role can't,
	// and River's tables are migrator-owned, with the runtime role's DML
	// from the migrator's default privileges.
	riverMigratePool, rmpErr := riverMigrationPool(ctx, pool, developerPool)
	if rmpErr != nil {
		slog.Error("failed to open the river migration pool", "error", rmpErr)
		os.Exit(1)
	}
	migrator, err := rivermigrate.New(riverpgxv5.New(riverMigratePool), nil)
	if err != nil {
		slog.Error("failed to create river migrator", "error", err)
		os.Exit(1)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		slog.Error("failed to run river migrations", "error", err)
		os.Exit(1)
	}
	if riverMigratePool != pool {
		riverMigratePool.Close()
	}
	slog.Info("river schema migrations complete")

	if migrateOnly {
		slog.Info("migrate-only mode, exiting")
		pool.Close()
		return
	}

	// ── Load remaining config ──
	s3Endpoint := requireEnv("S3_ENDPOINT")
	s3AccessKey := requireEnv("S3_ACCESS_KEY")
	s3SecretKey := requireEnv("S3_SECRET_KEY")
	_ = os.Getenv("REDIS_URL") // reserved for cache layer

	s3Region := os.Getenv("S3_REGION")
	if s3Region == "" {
		s3Region = "fr-par"
	}

	slog.Info("starting eurobase worker")

	// ── Initialize Scaleway S3 client ──
	s3Client, err := storage.NewS3Client(s3Endpoint, s3Region, s3AccessKey, s3SecretKey)
	if err != nil {
		slog.Error("failed to initialize s3 client", "error", err)
		os.Exit(1)
	}
	slog.Info("s3 client initialized")

	// ── Set up outbound email + unsubscribe signer (Phase C) ──
	// Same TEM client + platform-JWT-derived unsubscribe secret as
	// the gateway uses. Missing TEM creds is a soft warning: the
	// drip worker's SendRaw will log-only, but the audit table
	// still lands the send-attempt row.
	consoleURL := strings.TrimRight(os.Getenv("CONSOLE_URL"), "/")
	if consoleURL == "" {
		consoleURL = "https://console.eurobase.app"
	}
	baseURL := strings.TrimRight(os.Getenv("GATEWAY_BASE_URL"), "/")
	if baseURL == "" {
		baseURL = "https://api.eurobase.app"
	}
	docsURL := consoleURL + "/docs"

	// Drip sender falls back to `hello@eurobase.app` if no explicit
	// env override (the persona split `hello@` drip vs `noreply@`
	// transactional). Replies go to EMAIL_REPLY_TO (WithReplyTo below).
	emailClient := email.NewEmailClient(
		os.Getenv("SCW_TEM_SECRET_KEY"),
		os.Getenv("SCW_TEM_REGION"),
		coalesceEnv("SCW_TEM_PROJECT_ID", "SCW_PROJECT_ID"),
		firstNonEmpty(os.Getenv("EMAIL_FROM_ADDRESS_DRIP"), "hello@eurobase.app"),
		firstNonEmpty(os.Getenv("EMAIL_FROM_NAME_DRIP"), "Eurobase"),
	)
	emailService := email.NewEmailService(emailClient, pool, consoleURL)
	// The onboarding series goes out from the bulk sender when
	// EMAIL_FROM_ADDRESS_BULK is set (see email.WithBulkSender); other
	// worker mail keeps the address above.
	emailService.WithBulkSender(os.Getenv("EMAIL_FROM_ADDRESS_BULK"), firstNonEmpty(os.Getenv("EMAIL_FROM_NAME_BULK"), os.Getenv("EMAIL_FROM_NAME_DRIP")))
	emailService.WithReplyTo(email.ReplyToFromEnv())
	if !emailClient.Configured() {
		slog.Warn("email client not configured — drip sends will log-only")
	}
	unsubSigner := email.NewUnsubscribeSigner(requireEnv("PLATFORM_JWT_SECRET"))

	// ── Team-tier database provider registry (M1) ──
	// Wire the Scaleway managed-PG provider if a secret is present.
	// Empty secret is legal — the provider returns ErrUnauthorized
	// on every method call, matching the pattern the vault + mollie
	// packages use for dev environments without production secrets.
	providerRegistry := dbprovider.NewRegistry()
	scwSecret := os.Getenv("SCW_SECRET_KEY")
	scwProject := os.Getenv("SCW_PROJECT_ID")
	scw := dbprovider.NewScaleway(dbprovider.ScalewayConfig{
		SecretKey:     scwSecret,
		ProjectID:     scwProject,
		DefaultRegion: firstNonEmpty(os.Getenv("SCW_RDB_REGION"), "fr-par"),
	})
	providerRegistry.Register(scw)
	if !scw.Configured() {
		slog.Warn("scaleway managed-PG provider not configured — Team-tier provisioning will fail with ErrUnauthorized until SCW_SECRET_KEY + SCW_PROJECT_ID are set")
	}

	// Password cipher for project_databases. Reuses the vault master
	// key so ops have one secret to rotate. Follows the same
	// dev-vs-prod pattern as cmd/gateway/main.go:303-317 — required
	// in production (any environment that will actually run Team-tier
	// provisioning), soft warning in dev/CI so the worker binary
	// still starts without secrets that pre-M1 dev environments
	// never needed.
	var cipher *dbprovider.Cipher
	if vaultKey := os.Getenv("VAULT_ENCRYPTION_KEY"); vaultKey != "" {
		var cErr error
		cipher, cErr = dbprovider.NewCipher(vaultKey, dbprovider.CipherVersion)
		if cErr != nil {
			slog.Error("failed to construct dbprovider cipher", "error", cErr)
			if isProdEnv() {
				os.Exit(1)
			}
		}
	} else if isProdEnv() {
		slog.Error("FATAL: VAULT_ENCRYPTION_KEY required in production for Team-tier provisioning")
		os.Exit(1)
	} else {
		slog.Warn("VAULT_ENCRYPTION_KEY not set — Team-tier provisioning will fail at seal time (dev mode)")
	}
	providerRepo := dbprovider.NewRepo(pool)

	// Credential cipher step 2 (dbprovider/cipher.go): move Team
	// credentials sealed with the raw master key to the domain-separated
	// version. Hourly too, so rows sealed by pods still on the old image
	// during a rollout are picked up. Idempotent; a no-op once done.
	if cipher != nil {
		go func() {
			reseal := func() {
				n, failed, err := providerRepo.ResealLegacy(ctx, cipher)
				switch {
				case err != nil:
					slog.Error("credential reseal failed", "error", err)
				case failed > 0:
					slog.Error("credential reseal: some rows failed", "resealed", n, "failed", failed)
				case n > 0:
					slog.Info("credential reseal: moved Team credentials to the current cipher version", "rows", n)
				}
			}
			reseal()
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					reseal()
				}
			}
		}()
	}

	// ── Register River workers ──
	riverWorkers := river.NewWorkers()
	alertsWebhook := os.Getenv("DISCORD_ALERTS_WEBHOOK")
	river.AddWorker(riverWorkers, &workers.ProvisionProjectWorker{
		S3:     s3Client,
		DBPool: pool,
		OnEncryptionFailure: func(ctx context.Context, projectID, slug string, err error) {
			msg := err.Error()
			if len(msg) > 200 {
				msg = msg[:200] + "…"
			}
			tenant.PostDiscordAlert(alertsWebhook, "bucket_encryption_failed", map[string]any{
				"title":       "🟠 Bucket encryption could not be switched on",
				"description": fmt.Sprintf("**%s** (`%s`): the project is up, but its bucket `eurobase-%s` is not encrypted. Switch SSE-ONE on by hand (`aws s3api put-bucket-encryption`), then rewrite any objects already uploaded (copy in place, metadata kept): switching it on doesn't encrypt them.\n`%s`", slug, projectID, slug, msg),
				"color":       0xf59e0b,
			})
		},
	})
	// Exports read tenant tables as eurobase_developer itself (no SET
	// ROLE): it owns the tables legacy MCP DDL created and, via INHERIT,
	// has the privileges of eurobase_migrator, <schema>_ddl and
	// eurobase_gateway — every tenant table's owner — so RLS written for
	// end users can't hide rows from the export (#654). Without a
	// developer pool (dev), exports read on `pool` and report RLS-limited
	// tables as not exported.
	var exportData compliance.ExportSource
	if developerPool != pool {
		exportData = compliance.ExportSource{Pool: developerPool}
	}
	// A Team-tier project's tenant data lives on its dedicated database,
	// not the shared cluster (#663): exports read it there as the owner.
	// Always wired (the repo always exists), so a Team project never falls
	// back to the shared cluster — without a cipher its export fails.
	exportDedicated := func(ctx context.Context, projectID string) (*pgxpool.Pool, error) {
		p, err := dbprovider.OpenOwnerPool(ctx, providerRepo, cipher, projectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return p, err
	}
	river.AddWorker(riverWorkers, &workers.TenantExportWorker{
		DBPool:    pool,
		S3:        s3Client,
		Data:      exportData,
		Dedicated: exportDedicated,
	})
	river.AddWorker(riverWorkers, &workers.UserExportWorker{
		DBPool:    pool,
		S3:        s3Client,
		Data:      exportData,
		Dedicated: exportDedicated,
	})
	river.AddWorker(riverWorkers, &workers.SendDripEmailWorker{
		DBPool:     pool,
		Emails:     emailService,
		Signer:     unsubSigner,
		BaseURL:    baseURL,
		ConsoleURL: consoleURL,
		DocsURL:    docsURL,
	})
	// Shared secret for deterministic eurobase_gateway password
	// derivation on the dedicated instance (M2.5 part 2b + backfill).
	// HMAC-SHA256(secret, project_database_id) ensures every runner
	// (provision retry, backfill sweeper, future rotate) sets the
	// same live password so Scaleway and the persisted ciphertext
	// can't diverge.
	//
	// Empty is legal (dev) — workers skip the bootstrap step and
	// leave the runtime slot NULL; instance stays usable via the
	// owner credential. A too-short secret (< 32 bytes) is a
	// configuration bug: HMAC-SHA256 keys shorter than the block
	// size are silently zero-padded, weakening the primitive.
	// Fail closed rather than silently derive from a weak key —
	// mirrors the analogous DDL_PASSWORD_SECRET requirement in
	// CLAUDE.md.
	const runtimePwSecretMinLen = 32
	runtimePwSecret := []byte(os.Getenv("RUNTIME_PASSWORD_SECRET"))
	switch {
	case len(runtimePwSecret) == 0:
		slog.Warn("RUNTIME_PASSWORD_SECRET not set — Team-tier bootstrap step will skip; runtime credential slot stays NULL")
	case len(runtimePwSecret) < runtimePwSecretMinLen:
		slog.Error("RUNTIME_PASSWORD_SECRET too short — must be at least 32 bytes",
			"len", len(runtimePwSecret), "min", runtimePwSecretMinLen)
		os.Exit(1)
	}

	// ── Per-tenant function-role logins (stage B phase 1a) ──
	// Makes every shared-cluster `<schema>_func` role loginable with a
	// derived password so the functions runner can connect as the tenant
	// instead of switching roles on a shared connection. Off (no-op) until
	// FUNC_PASSWORD_SECRET is set; too-short secret fails startup, same
	// rule as RUNTIME_PASSWORD_SECRET / DDL_PASSWORD_SECRET.
	// funcEnsurer: also used by the upgrade rollback to reopen a project's
	// shared logins at once.
	var funcEnsurer *tenantlogin.Ensurer
	if fnCfg, err := pgx.ParseConfig(databaseURL); err != nil {
		slog.Error("parse DATABASE_URL for tenant function logins", "error", err)
	} else if ensurer, err := tenantlogin.NewEnsurer(developerPool, fnCfg.Database, []byte(os.Getenv("FUNC_PASSWORD_SECRET"))); err != nil {
		slog.Error("tenant function logins misconfigured", "error", err)
		os.Exit(1)
	} else if ensurer == nil {
		slog.Warn("FUNC_PASSWORD_SECRET not set — functions runner keeps the shared-connection role switch")
	} else {
		funcEnsurer = ensurer
		go func() {
			// Team projects (#676): the function role on each dedicated
			// instance, through a short-lived owner pool (never PoolCache).
			openDedicated := func(ctx context.Context, projectID string) (*pgxpool.Pool, tenantlogin.DedicatedDB, error) {
				rec, err := providerRepo.GetLiveByProject(ctx, projectID)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return nil, tenantlogin.DedicatedDB{}, nil
					}
					return nil, tenantlogin.DedicatedDB{}, err
				}
				p, err := dbprovider.OpenOwnerPoolFor(ctx, rec, cipher)
				if err != nil {
					return nil, tenantlogin.DedicatedDB{}, err
				}
				return p, tenantlogin.DedicatedDB{ID: rec.ID, Database: rec.DatabaseName}, nil
			}
			// Instances bootstrapped before #676 have no function role yet.
			// Only created when missing: never re-grant what a Team customer
			// revoked on their own database.
			ensurer.PrepareDedicated = func(ctx context.Context, pool *pgxpool.Pool, schema string) error {
				// pgcrypto + ext_pgcrypto (as on the shared cluster), for
				// instances bootstrapped before it was part of the bootstrap.
				// Only when the schema is missing; a failure doesn't hold up
				// the function role's login.
				if ok, err := dbprovider.PgcryptoReady(ctx, pool); err != nil {
					slog.Warn("dedicated: could not check for ext_pgcrypto", "schema", schema, "error", err)
				} else if !ok {
					if err := dbprovider.EnsurePgcrypto(ctx, pool); err != nil {
						slog.Error("dedicated: pgcrypto not installed", "schema", schema, "error", err)
					} else {
						slog.Info("dedicated: pgcrypto installed", "schema", schema)
					}
				}
				// System-table columns newer than the instance's bootstrap
				// (email_tokens.attempts: phone sign-in codes).
				if ok, err := dbprovider.SystemColumnsReady(ctx, pool, schema); err != nil {
					slog.Warn("dedicated: could not check system-table columns", "schema", schema, "error", err)
				} else if !ok {
					if err := dbprovider.EnsureSystemColumns(ctx, pool, schema); err != nil {
						slog.Error("dedicated: system-table columns not added", "schema", schema, "error", err)
					} else {
						slog.Info("dedicated: system-table columns added", "schema", schema)
					}
				}
				// The read-only login reads every row and finds the project's
				// tables unqualified, for instances bootstrapped before that
				// was part of the bootstrap. Only what's missing; never what
				// the customer changed.
				if ok, err := dbprovider.ReadonlyAccessReady(ctx, pool, schema); err != nil {
					slog.Warn("dedicated: could not check the read-only login's access", "schema", schema, "error", err)
				} else if !ok {
					if err := dbprovider.EnsureReadonlyAccess(ctx, pool, schema); err != nil {
						slog.Error("dedicated: read-only login access not applied", "schema", schema, "error", err)
					} else {
						slog.Info("dedicated: read-only login access applied", "schema", schema)
					}
				}
				ready, err := dbprovider.FuncRoleReady(ctx, pool, schema)
				if err != nil || ready {
					return err
				}
				return dbprovider.EnsureFuncRole(ctx, pool, schema)
			}
			// CONNECT for the function role comes from the provider (a SQL
			// GRANT by the owner is a no-op on Scaleway's rdb database);
			// the lockdown then strips whatever else its readwrite grants.
			ensurer.GrantDedicatedConnect = func(ctx context.Context, projectID, schema string, pool *pgxpool.Pool) error {
				rec, err := providerRepo.GetLiveByProject(ctx, projectID)
				if err != nil {
					return err
				}
				provider, err := providerRegistry.Get(rec.Provider)
				if err != nil {
					return err
				}
				granter, ok := provider.(dbprovider.PrivilegeGranter)
				if !ok {
					return fmt.Errorf("provider %s can't grant CONNECT", rec.Provider)
				}
				if err := granter.SetPrivilege(ctx, rec.ProviderInstanceID, rec.DatabaseName, tenantlogin.FuncRole(schema), "readwrite"); err != nil {
					return err
				}
				return dbprovider.EnsureFuncRole(ctx, pool, schema)
			}
			run := func() {
				n, err := ensurer.EnsureAll(ctx)
				if err != nil {
					slog.Error("tenant function logins: some roles failed", "ensured", n, "error", err)
				} else {
					slog.Info("tenant function logins ensured", "roles", n)
				}
				if n, err := ensurer.EnsureTeam(ctx, openDedicated); err != nil {
					slog.Error("tenant function logins (Team): some roles failed", "ensured", n, "error", err)
				} else if n > 0 {
					slog.Info("tenant function logins ensured (Team)", "roles", n)
				}
			}
			run()
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					run()
				}
			}
		}()
	}

	// Persistent `<schema>_ddl` logins (step 6 of per-project SQL logins):
	// with DDL_PERSISTENT_LOGIN=1 (set it on the gateway too) every
	// shared-cluster tenant's DDL role stays loginable with its derived
	// password, a connection limit and access to its own schema, so the
	// gateway can run platform SQL as the project's own role. Off by
	// default: tenant migrations then keep switching the login per run.
	// A misconfiguration here is logged and the keeper skipped (the gateway
	// does the same): the worker's other jobs must keep running.
	var ddlEnsurer *tenantlogin.DDLEnsurer
	if tenantlogin.PersistentDDLLogin() {
		ddlCfg, err := pgx.ParseConfig(databaseURL)
		if err == nil {
			ddlEnsurer, err = tenantlogin.NewDDLEnsurer(developerPool, ddlCfg.Database, []byte(os.Getenv("DDL_PASSWORD_SECRET")))
		}
		if err != nil || ddlEnsurer == nil {
			slog.Error("DDL_PERSISTENT_LOGIN is set but the DDL login keeper can't start (DDL_PASSWORD_SECRET, developer pool?) — skipping it", "error", err)
			ddlEnsurer = nil
		}
	}
	if ddlEnsurer != nil {
		go func() {
			run := func() {
				if n, err := ddlEnsurer.EnsureAll(ctx); err != nil {
					slog.Error("tenant DDL logins: some roles failed", "ensured", n, "error", err)
				} else {
					slog.Info("tenant DDL logins ensured", "roles", n)
				}
			}
			run()
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					run()
				}
			}
		}()
	}

	// Publish the runner pooler's tenant userlist (#653): SCRAM verifiers
	// derived here, so the pooler pod — reachable from tenant code — needs
	// neither FUNC_PASSWORD_SECRET nor a database URL. Every 5 s (a new
	// project's tenant becomes poolable within ~15 s incl. the pooler's
	// 10 s sync); writes on change and every 5 min.
	if name := os.Getenv("PGB_USERLIST_SECRET"); name != "" {
		secret := []byte(os.Getenv("FUNC_PASSWORD_SECRET"))
		kc, kerr := k8sapi.InCluster()
		// The runner pooler connects where the runner's own login does.
		upURL := os.Getenv("DATABASE_URL_FUNCTION_RUNNER")
		if upURL == "" {
			upURL = databaseURL
		}
		upstream, uerr := pgbouncerconf.UpstreamOf(upURL)
		switch {
		case len(secret) < tenantlogin.MinSecretLen:
			slog.Error("pgbouncer userlist publisher: FUNC_PASSWORD_SECRET missing or too short")
		case kerr != nil:
			slog.Error("pgbouncer userlist publisher: no in-cluster API access", "error", kerr)
		case uerr != nil:
			slog.Error("pgbouncer userlist publisher: upstream", "error", uerr)
		default:
			pub := &pgbouncerconf.Publisher{Store: pgbouncerconf.SecretStore{Client: kc, Name: name}, Secret: secret, Upstream: upstream}
			go func() {
				// Log state changes, not every 5 s failure.
				failing := false
				publish := func() {
					pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
					defer cancel()
					var wrote bool
					// Lists tenant schemas from the catalog: the developer
					// pool (the runtime role has no catalog access).
					conn, err := developerPool.Acquire(pctx)
					if err == nil {
						wrote, err = pub.Publish(pctx, conn.Conn())
						conn.Release()
					}
					switch {
					case err != nil && !failing:
						failing = true
						slog.Error("pgbouncer userlist publish failing (logged once until it recovers)", "error", err)
					case err == nil && failing:
						failing = false
						slog.Info("pgbouncer userlist publish recovered", "secret", name)
					}
					if wrote {
						slog.Info("pgbouncer tenant userlist published", "secret", name)
					}
				}
				publish()
				t := time.NewTicker(5 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						publish()
					}
				}
			}()
		}
	}

	// Shared plans.LimitsService — resolves plan_limits from the
	// projects join for workers that need retention days /
	// dedicated-DB flags. Currently used by the provision worker's
	// backup-schedule step (#457) and the reconcile-backup-schedule
	// worker. In-memory cached per plan for process lifetime.
	limitsService := plans.NewLimitsService(pool).WithCatalogPool(developerPool)

	provisionTeamDBWorker := &workers.ProvisionTeamDatabaseWorker{
		Registry:              providerRegistry,
		Cipher:                cipher,
		Repo:                  providerRepo,
		RuntimePasswordSecret: runtimePwSecret,
		FuncPasswordSecret:    funcPasswordSecretForTeam(),
		Limits:                limitsService,
		// Ops alert when a Team database can't be created for good.
		OnFinalFailure: tenant.TeamDatabaseFailedAlert(pool, os.Getenv("DISCORD_ALERTS_WEBHOOK")),
	}
	river.AddWorker(riverWorkers, provisionTeamDBWorker)
	river.AddWorker(riverWorkers, &workers.DeprovisionTeamDatabaseWorker{
		Registry: providerRegistry,
		Repo:     providerRepo,
	})
	// M3 follow-up (#457) — reconcile-backup-schedule worker.
	// Enqueued by StartBackupScheduleSweeper for rows where
	// project_databases.backup_schedule_applied_at IS NULL.
	river.AddWorker(riverWorkers, &workers.ReconcileBackupScheduleWorker{
		Registry: providerRegistry,
		Repo:     providerRepo,
		Limits:   limitsService,
	})
	// M3 restore worker — same cipher + registry + repo as
	// provisioning, plus the pool for state-machine writes on
	// restore_operations.
	river.AddWorker(riverWorkers, &workers.RestoreTeamDatabaseWorker{
		Pool:     pool,
		Registry: providerRegistry,
		Cipher:   cipher,
		Repo:     providerRepo,
		// The restored instance gets the platform logins, grants and
		// backup schedule a new one gets.
		Setup: provisionTeamDBWorker,
		// The cutover also rolls back tenant-migration history, which
		// needs the migrator (nil in dev without a developer login).
		MigratorPool: restoreMigratorPool(pool, developerPool),
	})

	// M2.5 part 2b backfill — runs BootstrapDedicated against
	// Team-tier projects provisioned before part 2b (runtime slot
	// empty). Fanned out one-per-project by BackfillSweeper below.
	river.AddWorker(riverWorkers, &workers.BackfillRuntimeCredentialWorker{
		Cipher:                cipher,
		Repo:                  providerRepo,
		Registry:              providerRegistry,
		RuntimePasswordSecret: runtimePwSecret,
	})

	// Team-tier Free/Pro → Team upgrade orchestrator worker. Uses
	// ProvisionTeamDatabaseWorker.Ensure() (via the shared instance
	// constructed above) so upgrade + create-time-Team share every
	// bit of the provisioning path — cipher unwrap, Scaleway
	// idempotency, runtime + readonly credential bootstrap.
	// Developer pool: project_upgrades is revoked from eurobase_gateway
	// (000117) and the writes SET ROLE eurobase_migrator (#673).
	upgradeAlertURL := os.Getenv("DISCORD_ALERTS_WEBHOOK")
	upgradeWorker := &workers.UpgradeProjectWorker{
		Pool:        developerPool,
		Provisioner: provisionTeamDBWorker,
		Repo:        providerRepo,
		Cipher:      cipher,
		Audit:       audit.NewService(pool),
		Alert: func(title, description string) {
			tenant.PostDiscordAlert(upgradeAlertURL, "upgrade", map[string]any{
				"title": "🔴 " + title, "description": description, "color": 0xdc2626,
			})
		},
	}
	if s3Client != nil {
		upgradeWorker.EncryptBucket = s3Client.EnableDefaultEncryption
		upgradeWorker.EncryptObjects = func(ctx context.Context, bucket string) error {
			_, err := s3Client.EncryptExistingObjects(ctx, bucket)
			return err
		}
	}
	if err := upgradeWorker.Preflight(ctx); err != nil {
		slog.Error("Team-tier upgrades will fail: the upgrade worker's pool lacks the privileges it needs", "error", err)
	}
	river.AddWorker(riverWorkers, upgradeWorker)
	// Rollback (admin, within 7 days) and the purge of a confirmed
	// upgrade's shared copy (#685).
	// Without the function-login keeper (FUNC_PASSWORD_SECRET unset)
	// ReopenShared stays nil and every rollback is refused before anything
	// changes, instead of flipping the routing and failing after.
	rollbackWorker := &workers.RollbackUpgradeWorker{Up: upgradeWorker}
	if funcEnsurer != nil {
		rollbackWorker.ReopenShared = func(ctx context.Context, schema string) error {
			if err := funcEnsurer.EnsureOne(ctx, schema); err != nil {
				return fmt.Errorf("function login: %w", err)
			}
			if ddlEnsurer != nil {
				if err := ddlEnsurer.EnsureOne(ctx, schema); err != nil {
					return fmt.Errorf("DDL login: %w", err)
				}
			}
			return nil
		}
	}
	river.AddWorker(riverWorkers, rollbackWorker)
	river.AddWorker(riverWorkers, &workers.PurgeUpgradeSourceWorker{Up: upgradeWorker})

	// #354 audit webhook deliverer. Vault is used to resolve the
	// tenant's HMAC signing secret (secret_ref → vault key name).
	// Nil vault is fine — destinations with secret_ref=NULL just
	// deliver unsigned (see #356 "unauthenticated" semantics).
	var vaultSvc *vault.VaultService
	if vaultKey := os.Getenv("VAULT_ENCRYPTION_KEY"); vaultKey != "" {
		vs, err := vault.NewVaultService(pool, vaultKey)
		if err != nil {
			slog.Warn("worker vault init failed, webhook signing disabled", "error", err)
		} else {
			vaultSvc = vs
		}
	} else {
		slog.Warn("VAULT_ENCRYPTION_KEY not set, webhook signing disabled — destinations with secret_ref will fail to deliver")
	}
	river.AddWorker(riverWorkers, &workers.DeliverAuditWebhookWorker{
		Pool:        pool,
		Deliverer:   export.NewDeliverer(export.ClientConfig{}),
		Vault:       vaultSvc,
		TenantVault: workers.NewTenantVaultResolver(providerRepo, cipher),
	})

	// #355 audit syslog deliverer. Same SSRF-safe dial semantics
	// as the webhook worker, but writes RFC 5424 frames over TLS
	// instead of HMAC-signed HTTPS. Vault holds the optional TLS
	// client cert PEM bundle for mutual-TLS to the sink.
	river.AddWorker(riverWorkers, &workers.DeliverAuditSyslogWorker{
		Pool:        pool,
		Deliverer:   export.NewSyslogDeliverer(),
		Vault:       vaultSvc,
		TenantVault: workers.NewTenantVaultResolver(providerRepo, cipher),
	})

	// Functions runner, for cron `function` schedules (issue #112) and
	// function triggers (#845). Optional — without it those fail fast
	// with a clear message; SQL/RPC schedules keep working. Same env
	// vars as the gateway.
	var fnInvoker *cron.FunctionInvoker
	if fnRunnerURL := os.Getenv("FUNCTION_RUNNER_URL"); fnRunnerURL != "" {
		var signer *functions.Signer
		if secret := os.Getenv("FUNCTIONS_RUNNER_HMAC_SECRET"); secret != "" {
			s, err := functions.NewSigner(secret)
			if err != nil {
				slog.Error("FUNCTIONS_RUNNER_HMAC_SECRET invalid for worker", "error", err)
				os.Exit(1)
			}
			signer = s
		}
		fnInvoker = &cron.FunctionInvoker{
			RunnerURL: fnRunnerURL,
			// Free projects' runs go to the functions-free pool when set.
			FreeRunnerURL: os.Getenv("FUNCTION_RUNNER_URL_FREE"),
			Signer:        signer,
			Client:        &http.Client{Timeout: 65 * time.Second},
			// Scheduled and triggered runs go to the function's invocation
			// log like HTTP calls (the gateway's runtime role may INSERT).
			Record: functions.NewService(pool, nil).LogInvocation,
		}
	}

	// Project events (#845): customer webhooks and function triggers,
	// enqueued by the gateway on the project_events queue.
	river.AddWorker(riverWorkers, &workers.DeliverProjectWebhookWorker{
		Pool:   pool,
		Client: workers.NewWebhookDeliveryClient(),
	})
	river.AddWorker(riverWorkers, &workers.InvokeFunctionTriggerWorker{
		Pool:    pool,
		Invoker: fnInvoker,
	})

	// ── Create River client in worker mode ──
	riverClient, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		// The reindexer looks indexes up in pg_catalog and REINDEXes River's
		// tables, neither of which the runtime role can do (no catalog
		// access, not the tables' owner): off.
		ReindexerSchedule: river.NeverSchedule(),
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: 10},
			// Customer endpoints can be slow; their own pool keeps them
			// from holding up platform jobs.
			jobs.ProjectEventsQueue: {MaxWorkers: 20},
		},
		Workers: riverWorkers,
	})
	if err != nil {
		slog.Error("failed to create river client", "error", err)
		os.Exit(1)
	}

	// ── Start River client ──
	if err := riverClient.Start(ctx); err != nil {
		slog.Error("failed to start river client", "error", err)
		os.Exit(1)
	}
	slog.Info("river worker started")

	// ── Start cron executor ──
	cronSvc := cron.NewCronService(pool)
	cronExec := cron.NewExecutor(cronSvc, pool)
	// sql / rpc schedules run as the tenant's own `<schema>_func` login,
	// same as edge-function SQL. Without FUNC_PASSWORD_SECRET they fail.
	if cronBase, err := pgx.ParseConfig(databaseURL); err != nil {
		slog.Error("parse DATABASE_URL for cron tenant logins", "error", err)
	} else if secret := os.Getenv("FUNC_PASSWORD_SECRET"); len(secret) >= tenantlogin.MinSecretLen {
		// Team projects run on their dedicated instance (#677), never the
		// shared cluster. The developer pool may execute
		// public.runner_get_tenant_db; without DATABASE_URL_DEVELOPER (dev)
		// the lookup is refused and sql/rpc jobs fail rather than guess.
		cronExec = cronExec.WithTenantSQL(cronBase, []byte(secret), developerPool)
		if ok, err := dbprovider.CanResolveTenantDB(ctx, developerPool); err != nil || !ok {
			slog.Error("cron: this worker can't resolve projects' databases (public.runner_get_tenant_db) — every sql/rpc cron job will fail; set DATABASE_URL_DEVELOPER",
				"can_execute", ok, "error", err)
		}
	} else {
		slog.Warn("FUNC_PASSWORD_SECRET not set — sql/rpc cron schedules will fail")
	}

	if fnInvoker != nil {
		cronExec = cronExec.WithFunctionInvoker(*fnInvoker)
		slog.Info("cron executor wired to functions runner", "url", fnInvoker.RunnerURL, "signed", fnInvoker.Signer != nil)
	} else {
		slog.Warn("FUNCTION_RUNNER_URL not set on worker — `function` schedules will fail-fast")
	}
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := cronExec.RunDueJobs(ctx); err != nil {
					slog.Error("cron executor error", "error", err)
				}
			}
		}
	}()
	slog.Info("cron executor started (60s interval)")

	// ── Audit retention worker (#171) ──
	// Daily housekeeping: roll forward data_access_log monthly
	// partitions, drop ones past the retention horizon, optionally
	// prune audit_log row tails. Tuned via env vars; see
	// internal/workers/audit_retention.go.
	workers.StartAuditRetention(ctx, pool)

	// ── Edge function logs retention (follow-up from #492) ──
	// Daily sweep of public.edge_function_logs. With log_lines JSONB
	// (up to 10 KB/row) the table grew unbounded. Default 30-day
	// window; set EDGE_FUNCTION_LOGS_RETENTION_DAYS=0 to disable.
	workers.StartEdgeFunctionLogsRetention(ctx, pool)

	// ── Webhook deliveries retention (#845) ──
	workers.StartWebhookDeliveriesRetention(ctx, pool)

	// ── Email bounce suppression ──
	// Hourly: records platform recipients whose mail failed permanently
	// (from the email provider), so bulk announcements and the onboarding
	// series skip them.
	workers.StartEmailBounceSync(ctx, pool, emailClient)

	// ── Disposable email domains (000163) ──
	// Weekly: adds new domains from a public list of disposable email
	// providers to the signup blocklist and drops ones the list removed
	// (DISPOSABLE_DOMAINS_URL; unset = off). Manual entries and domains an
	// admin unblocked are left alone; a suspicious list is refused.
	workers.StartDisposableDomainSync(ctx, pool)

	// ── Team beta window (000159) ──
	// Hourly: reminds owners 4 days before their Team beta ends and
	// suspends the project when it has ended (data kept; an admin
	// extension in Admin → Projects reactivates it).
	(&tenant.TeamBetaExpiry{
		Pool:       pool,
		Mailer:     emailService,
		Audit:      audit.NewService(pool),
		OpsWebhook: os.Getenv("DISCORD_ALERTS_WEBHOOK"),
		AdminURL:   consoleURL + "/admin",
		ConsoleURL: consoleURL,
	}).Start(ctx, time.Hour)

	// ── End of a paid Team subscription (000172) ──
	// Hourly: billing suspends a Team project whose subscription ended
	// and sets data_delete_after (30 days); this reminds the owner 7 days
	// before and then deletes the project (dedicated instance, storage,
	// project row). Paying again before then clears the date.
	{
		endedSvc := tenant.NewTenantService(pool)
		endedSvc.SetProviderRegistry(providerRegistry)
		if s3Client != nil {
			endedSvc.SetBucketDeleter(s3Client.DeleteBucket)
		}
		(&tenant.TeamEndedCleanup{
			Pool:       pool,
			Delete:     endedSvc.DeleteProject,
			Mailer:     emailService,
			Audit:      audit.NewService(pool),
			OpsWebhook: os.Getenv("DISCORD_ALERTS_WEBHOOK"),
		}).Start(ctx, time.Hour)
	}

	// ── Backup sweeper (M3) ──
	// 6-hour ticker: refreshes backup_snapshots cache from
	// Provider.ListSnapshots for every Team project, prunes rows
	// past expires_at.
	workers.StartBackupSweeper(ctx, pool, providerRegistry)

	// ── Deprovision sweeper (M3) ──
	// Hourly ticker: fans out DeprovisionTeamDatabaseArgs jobs
	// (100/tick) for project_databases rows past the 7-day
	// rollback window (deleted_at IS NOT NULL AND deleted_at <
	// now() - 7d). Without this, every restore permanently leaves
	// the OLD Scaleway RDB instance running (~€60/mo each) —
	// the DeprovisionTeamDatabaseWorker exists but nothing was
	// enqueuing jobs against it. Idempotent via ByArgs
	// uniqueness + worker-side rollback-window guard + provider
	// 404-as-success.
	workers.StartDeprovisionSweeper(ctx, pool, riverClient)

	// ── Disk usage of dedicated databases ──
	// Hourly: alert ops when a Pro+ / Team / Legal Team database fills
	// 80 % (and 90 %) of its volume, which doesn't grow on its own.
	{
		alertURL := os.Getenv("DISCORD_ALERTS_WEBHOOK")
		workers.StartDedicatedDiskCheck(ctx, pool, providerRepo, providerRegistry, cipher, func(title, description string, critical bool) {
			icon, color := "🟠 ", 0xf59e0b
			if critical {
				icon, color = "🔴 ", 0xdc2626
			}
			tenant.PostDiscordAlert(alertURL, "dedicated_disk", map[string]any{
				"title": icon + title, "description": description, "color": color,
			})
		})
	}

	// ── Missing dedicated database ──
	// Hourly: a Pro+ / Team / Legal Team project whose provisioning job
	// was never queued (CreateProject only logs a failed enqueue) gets it
	// queued now, and ops get an alert.
	{
		alertURL := os.Getenv("DISCORD_ALERTS_WEBHOOK")
		workers.StartMissingDatabaseSweeper(ctx, pool, riverClient, func(title, description string) {
			tenant.PostDiscordAlert(alertURL, "missing_db", map[string]any{
				"title": "🟠 " + title, "description": description, "color": 0xf59e0b,
			})
		})
	}

	// ── Upgrade sweeper (#685) ──
	// Every 10 min: re-enqueue a live upgrade whose job is gone (a worker
	// killed mid-upgrade), and tell ops about one frozen for too long.
	// Developer pool: project_upgrades is revoked from eurobase_gateway.
	{
		alertURL := os.Getenv("DISCORD_ALERTS_WEBHOOK")
		workers.StartUpgradeSweeper(ctx, developerPool, riverClient, func(title, description string) {
			tenant.PostDiscordAlert(alertURL, "upgrade", map[string]any{
				"title": "🟠 " + title, "description": description, "color": 0xf59e0b,
			})
		})
	}

	// ── Backup-schedule reconcile sweeper (M3 follow-up, #457) ──
	// Hourly ticker: fans out ReconcileBackupScheduleArgs jobs
	// (100/tick) for project_databases rows where
	// backup_schedule_applied_at IS NULL. Two feed sources:
	//   1. Instances provisioned BEFORE #457 landed (defaults
	//      leaked from Scaleway; we never called set-backup-
	//      schedule). First sweep after deploy drains these.
	//   2. New provisions where the inline SetBackupSchedule call
	//      failed transiently (Scaleway warmup rejection). Sweeper
	//      is the self-heal path — otherwise a warmup race would
	//      permanently leave that instance on provider defaults.
	// Idempotent via ByArgs uniqueness + provider-side idempotency
	// on the backup-schedule update.
	workers.StartBackupScheduleSweeper(ctx, pool, riverClient)

	// ── Backfill sweeper (M2.5 part 2b) ──
	// Hourly ticker: fans out BackfillRuntimeCredentialArgs jobs
	// (25/tick) for Team-tier projects still missing a non-owner
	// runtime credential. Idempotent — once the runtime slot is
	// populated, the WHERE filter excludes the row. Naturally
	// stops firing once the backlog drains.
	workers.StartBackfillSweeper(ctx, pool, riverClient)

	// ── Upgrade confirm sweeper (Team-tier upgrade series) ──
	// Hourly ticker: transitions live upgrades past the 7-day
	// rollback window to `confirmed`. Actual source-data purge
	// lands in a follow-up PR alongside the copy work — this
	// sweeper only advances the state.
	//
	// Uses developerPool because ConfirmUpgrade runs SET LOCAL
	// ROLE eurobase_migrator; the gateway pool would 500 on that
	// every tick (see #563 review — reviewer caught the wrong-pool
	// bug pre-merge).
	upgrade.NewConfirmSweeper(upgrade.NewService(developerPool, riverClient)).StartLoop(ctx)

	// ── Retention hold sweeper (Legal-Team M2b, #314) ──
	// Daily ticker: purges expired retention_holds rows so the
	// erasure path stops finding stale hold matches and the table
	// doesn't grow without bound. The hold *itself* is what gets
	// deleted — the underlying data referenced by target_ref is
	// separately erasable via the normal DSAR / delete-user paths
	// once no matching hold exists.
	workers.StartRetentionHoldSweeper(ctx, pool)

	// Daily dumper: drain public.audit_log_archive to a platform-
	// managed S3 bucket with S3 Object Lock, then purge the
	// archived rows. Closes the retention loop the prune path
	// depended on. Disabled (worker logs "not configured") if
	// AUDIT_ARCHIVE_EXPORT_BUCKET is unset — archive rows keep
	// accumulating in the DB until ops flips it on.
	workers.StartAuditArchiveExporter(ctx, pool, s3Client)

	// #354 + #355 SIEM delivery scheduler: enqueue one River job
	// per enabled destination every 30s. Kind-aware — webhook rows
	// get DeliverAuditWebhookArgs, syslog rows get
	// DeliverAuditSyslogArgs. UniqueOpts on both prevent duplicates
	// for slow sinks; River's exponential backoff handles per-attempt
	// retry math.
	workers.StartAuditDeliveryScheduler(ctx, pool, riverClient)

	// ── Graceful shutdown ──
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigCh
	slog.Info("received shutdown signal", "signal", sig.String())

	cancel()

	if err := riverClient.Stop(context.Background()); err != nil {
		slog.Error("failed to stop river client gracefully", "error", err)
		os.Exit(1)
	}

	pool.Close()
	slog.Info("worker shut down cleanly")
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

// coalesceEnv returns the first non-empty value from the given env
// var keys. Used to fall back from a service-specific setting to a
// shared one (e.g. SCW_TEM_PROJECT_ID → SCW_PROJECT_ID).
func coalesceEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// firstNonEmpty returns the first non-empty string from the args.
// Handy for "prefer specific, fall back to shared" patterns where
// the values are already-resolved strings rather than env keys.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// isProdEnv reports whether the current environment looks like
// production — mirrors the shape used at cmd/gateway/main.go:288-290
// so the two binaries fail-closed on the same criteria. Any of:
//   - ENV=production or ENV=prod (case-insensitive)
//   - DOMAIN_SUFFIX ending in eurobase.app
func isProdEnv() bool {
	env := strings.ToLower(os.Getenv("ENV"))
	if env == "production" || env == "prod" {
		return true
	}
	return strings.HasSuffix(strings.ToLower(os.Getenv("DOMAIN_SUFFIX")), "eurobase.app")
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

// funcPasswordSecretForTeam returns FUNC_PASSWORD_SECRET for the Team
// provisioning worker (#676), or nil if unset / too short (the worker's
// tenantlogin pass reports that case).
func funcPasswordSecretForTeam() []byte {
	s := os.Getenv("FUNC_PASSWORD_SECRET")
	if len(s) < tenantlogin.MinSecretLen {
		return nil
	}
	return []byte(s)
}

// riverMigrationPool opens a short-lived pool on the developer login that
// runs as eurobase_migrator, for River's schema migrations. Without a
// separate developer pool (local dev) it returns the runtime pool, as
// before.
func riverMigrationPool(ctx context.Context, pool, developerPool *pgxpool.Pool) (*pgxpool.Pool, error) {
	if developerPool == nil || developerPool == pool {
		return pool, nil
	}
	cfg := developerPool.Config()
	cfg.MaxConns = 2
	cfg.MinConns = 0
	cfg.AfterRelease = nil
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE eurobase_migrator")
		return err
	}
	return pgxpool.NewWithConfig(ctx, cfg)
}

// restoreMigratorPool: the developer pool when it is its own login (it
// can SET ROLE eurobase_migrator), else nil.
func restoreMigratorPool(pool, developerPool *pgxpool.Pool) *pgxpool.Pool {
	if developerPool == pool {
		return nil
	}
	return developerPool
}
