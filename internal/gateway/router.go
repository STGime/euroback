package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/eurobase/euroback/internal/locale"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/audit/export"
	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/billing"
	"github.com/eurobase/euroback/internal/breach"
	"github.com/eurobase/euroback/internal/clientip"
	"github.com/eurobase/euroback/internal/compliance"
	"github.com/eurobase/euroback/internal/cron"
	"github.com/eurobase/euroback/internal/customdomain"
	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/email"
	"github.com/eurobase/euroback/internal/enduser"
	"github.com/eurobase/euroback/internal/events"
	"github.com/eurobase/euroback/internal/functions"
	"github.com/eurobase/euroback/internal/meta"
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
	"github.com/eurobase/euroback/internal/vault"
	"github.com/eurobase/euroback/internal/webhook"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

// NewRouter creates and configures the chi router.
//
// `pool` is the gateway runtime pool, wired to eurobase_gateway. Used for
// SDK runtime traffic and queries against public.* metadata.
//
// `developerPool` is the platform-authenticated pool, wired to
// eurobase_developer (member of eurobase_migrator). Used only for routes
// that run developer-authored SQL/DDL on tenant schemas. Pass nil to
// fall back to the gateway pool for those routes (acceptable in local
// dev before the eurobase_developer role is bootstrapped; production
// callers should always pass a real pool).
//
// When devMode is true, the platform auth middleware is replaced with a
// pass-through that injects a fixed test user (for local curl/Postman testing).
// devMode must NEVER be enabled in production.
func NewRouter(pool *pgxpool.Pool, developerPool *pgxpool.Pool, migrationExec *query.MigrationExecutor, platformAuth *auth.PlatformAuthMiddleware, platformAuthSvc *auth.PlatformAuthService, limiter *ratelimit.RateLimiter, accessRecorder *audit.AccessRecorder, s3Client *storage.S3Client, hub *realtime.Hub, logCh chan<- LogEntry, subdomainMw *auth.SubdomainMiddleware, emailService *email.EmailService, smsService *sms.Service, limitsSvc *plans.LimitsService, vaultSvc *vault.VaultService, fnRunnerURL string, fnSigner *functions.Signer, fnRunnerHMACSecret string, metricsReg *metrics.Registry, allowedOrigins []string, unsubSigner *email.UnsubscribeSigner, billingSvc *billing.Service, ssoConfig SSOWiring, sovereigntyReg *sovereignty.Registry, upgradeSvc *upgrade.Service, sdkLogin *tenantconn.Resolver, platformDDLLogin query.TenantLoginRunner, projectEvents *events.Emitter, devMode ...bool) chi.Router {
	// Wrap the platform `_ddl` runner once with the 503-mapping adapter, kept
	// nil-safe (a nil runner stays a nil interface — the console-500 lesson).
	var ddlLogin query.TenantLoginRunner
	if platformDDLLogin != nil {
		ddlLogin = ddlTenantLogin{platformDDLLogin}
	}

	// Local dev fallback: if no developer pool is provided, reuse the
	// gateway pool. The engine will still try `SET LOCAL ROLE
	// eurobase_migrator` and fail with a clear error, which is the
	// signal to bootstrap the developer role.
	if developerPool == nil {
		developerPool = pool
	}
	// Catalog reads (pg_catalog, information_schema) about tenant schemas
	// run on the developer pool, never on eurobase_gateway: the gateway
	// runs tenant-defined code (policies, triggers, rpc), so it must not
	// need catalog access.
	catalogPool := developerPool
	// The SDK engine's lookups (table / column / relation / rpc checks on
	// every typed request) get their own small pool, so SDK load can't
	// take the developer pool's connections from console sign-in and
	// platform routes.
	sdkCatalogPool := newSDKCatalogPool(pool, developerPool)
	r := chi.NewRouter()

	// Global middleware.
	// First: decides which client-address headers to believe (only
	// those written by our ingress) before anything reads them.
	r.Use(clientip.IngressRealIP)
	r.Use(middleware.RequestID)
	r.Use(SecurityHeadersMiddleware)
	r.Use(middleware.Recoverer)
	// 30 s per request; edge-function invocations get FunctionInvokeTimeout.
	r.Use(requestTimeout)
	// Project events (#845): handlers that write hand committed changes
	// to the project's webhooks and function triggers through the
	// request context. nil = events off.
	r.Use(events.Middleware(projectEvents))

	// Prometheus request metrics — must run after chi has matched the route
	// so RoutePattern() is populated. chi runs middleware in registration
	// order but records the pattern before invoking the final handler, so
	// wrapping here captures everything.
	if metricsReg != nil {
		r.Use(metricsReg.Middleware)
	}

	// Subdomain resolution — resolves {slug}.eurobase.app to a project context.
	// Must run BEFORE CORS so per-project cors_origins can be looked up
	// during the preflight (browsers strip auth headers on OPTIONS, so
	// the apikey middleware can't be the source of project context for
	// preflight).
	if subdomainMw != nil {
		r.Use(subdomainMw.Handler)
	}

	// CORS — checks origin against the global allowlist, then against
	// the per-project cors_origins from AuthConfig if a subdomain
	// resolved a project. See cors.go for the full layering.
	r.Use(NewCORSMiddleware(allowedOrigins))

	isDev := len(devMode) > 0 && devMode[0]

	// Health check (unauthenticated).
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})

	// Internal storage RPC for the functions runner. Closes #85.
	// Routes are HMAC-authenticated (no apikey, no JWT). The Ingress
	// only exposes /v1, /platform, /health — so this path is unreachable
	// from outside the cluster. Only the functions runner pod has the
	// HMAC secret. Mounted only when both the secret and an S3 client
	// are available.
	// (Mounted below, once the Team-tier pool cache exists — #676.)

	// Tenant service.
	tenantSvc := tenant.NewTenantService(pool)
	// developerPool is REVOKE-ALL'd on organizations / org_members
	// tables (migration 000114) so tenant paths that touch org state
	// (CreateProject auto-attach, ListProjects org-union, PATCH
	// org-attach) must route through the platform-authenticated pool.
	// In dev where developerPool defaults to gateway pool, org-attach
	// paths silently no-op — SetDeveloperPool nil-guards that.
	if developerPool != nil && developerPool != pool {
		tenantSvc.SetDeveloperPool(developerPool)
		// Per-tenant function login for new projects (stage B 1b). The
		// worker validates the secret at startup; here a bad value just
		// leaves new projects to the worker's periodic pass.
		ensurer, err := tenantlogin.NewEnsurer(developerPool, pool.Config().ConnConfig.Database, []byte(os.Getenv("FUNC_PASSWORD_SECRET")))
		if err != nil {
			slog.Error("tenant function logins misconfigured; new projects wait for the worker", "error", err)
		} else if ensurer != nil {
			tenantSvc.SetFuncLoginEnsurer(ensurer)
		}
		// Persistent DDL login (step 6): the same for `<schema>_ddl`.
		if tenantlogin.PersistentDDLLogin() {
			ddlEnsurer, err := tenantlogin.NewDDLEnsurer(developerPool, pool.Config().ConnConfig.Database, []byte(os.Getenv("DDL_PASSWORD_SECRET")))
			if err != nil {
				slog.Error("tenant DDL logins misconfigured; new projects wait for the worker", "error", err)
			} else if ddlEnsurer != nil {
				tenantSvc.SetDDLLoginEnsurer(ddlEnsurer)
			}
		}
	}

	// Audit service — shared across all route groups that need to log actions.
	auditSvc := audit.NewService(pool)
	// SQL log (000139): statements sent via the console, the MCP server or
	// the CLI, plus function bodies, custom policies and migrations. Written
	// on the runtime pool (INSERT only); read on the developer pool.
	sqlLog := sqllog.New(pool)
	if sqlLog != nil {
		consoleURL := os.Getenv("CONSOLE_URL")
		if consoleURL == "" {
			consoleURL = "https://console.eurobase.app"
		}
		sqlLog.OnRefusals = sqllog.DiscordRefusalAlert(os.Getenv("DISCORD_ALERTS_WEBHOOK"), consoleURL)
	}
	// Row-level-security expansion guard (RLS_EXPANSION_GUARD: off, log
	// (default) or enforce). In log mode a change that would be refused is
	// logged and alerted, at most once an hour per project schema.
	{
		alertURL := os.Getenv("DISCORD_ALERTS_WEBHOOK")
		var mu sync.Mutex
		lastAlert := map[string]time.Time{}
		mode := query.RLSExpansionModeFromEnv()
		query.ConfigureRLSExpansionGuard(mode, func(schema string, tables []string) {
			mu.Lock()
			if t, ok := lastAlert[schema]; ok && time.Since(t) < time.Hour {
				mu.Unlock()
				return
			}
			lastAlert[schema] = time.Now()
			mu.Unlock()
			tenant.PostDiscordAlert(alertURL, "rls_expansion", map[string]any{
				"title":       "🟠 Deep row-level security: change would be refused",
				"description": fmt.Sprintf("`%s`: %s (estimate above %d; RLS_EXPANSION_GUARD=log)", schema, strings.Join(tables, ", "), 500),
				"color":       0xf59e0b,
			})
		})
		slog.Info("rls expansion guard configured", "mode", string(mode))
	}
	// Superadmin passkey bypasses of an org's sso_required are audited
	// wherever they're checked (tenant.ClaimsSatisfySSOFor).
	tenant.SetSSOBypassAuditor(auditSvc)
	if vaultSvc != nil && vaultSvc.Configured() {
		tenantSvc.SetSecretStore(vaultSvc)
	}
	// Team-tier closed-beta: wire the billing service as the beta-grant
	// recorder so tenant.CreateProject can drop a `beta_grant`
	// subscription row when a granted user creates their first Team
	// project. Skipped if billing is nil (dev environments without
	// Mollie config); the project still provisions.
	if billingSvc != nil {
		tenantSvc.SetBetaGrantRecorder(billingSvc)
		// DeleteProject cancels the project's Mollie subscription before
		// the project row (and its FK-cascaded subscription row) is
		// dropped — so deleting a project genuinely stops billing and
		// never orphans a live subscription.
		tenantSvc.SetSubscriptionCanceller(billingSvc.CancelSubscriptionForProject)
		// Wire the reverse direction so the billing webhook's
		// payment-first-project-creation branch can call back into
		// tenant.CreateProject once Mollie confirms first payment
		// on a NewProjectCheckout intent. See issue #406.
		billingSvc.WithProjectCreator(tenantSvc)
		billingSvc.WithSSOBypassAudit(tenant.AuditSuperadminSSOBypass)
		// Wire the project-limit checker so NewProjectCheckout
		// enforces the per-owner project cap BEFORE opening a
		// Mollie payment (#407 review 🟡 #4). Nil-safe on the
		// billing side, but limitsSvc is expected to be non-nil
		// here since it's constructed unconditionally upstream.
		if limitsSvc != nil {
			billingSvc.WithLimits(limitsSvc)
		}
	}

	// Team-tier M3 (backup + PITR). Same provider registry shape as
	// cmd/worker/main.go — Scaleway wired against SCW_SECRET_KEY /
	// SCW_PROJECT_ID. Empty secret is legal (dev environments); the
	// provider's methods return ErrUnauthorized without hitting the
	// network, and the backup handlers surface that as 502.
	scwRegion := os.Getenv("SCW_RDB_REGION")
	if scwRegion == "" {
		scwRegion = "fr-par"
	}
	providerRegistry := dbprovider.NewRegistry()
	providerRegistry.Register(dbprovider.NewScaleway(dbprovider.ScalewayConfig{
		SecretKey:     os.Getenv("SCW_SECRET_KEY"),
		ProjectID:     os.Getenv("SCW_PROJECT_ID"),
		DefaultRegion: scwRegion,
	}))
	// Wire the registry into TenantService so DeleteProject can
	// synchronously best-effort tear down any dedicated instances
	// before hard-deleting the project_databases rows. See
	// TenantService.DeleteProject for why we need this — the FK
	// on projects.id is ON DELETE RESTRICT and doesn't respect
	// deleted_at, so soft-deleted rows from prior failed provisioning
	// alone will block the delete.
	tenantSvc.SetProviderRegistry(providerRegistry)

	// Let DeleteProject tear down the project's S3 bucket (deprovision_tenant
	// drops the schema, not storage). Best-effort inside DeleteProject.
	if s3Client != nil {
		tenantSvc.SetBucketDeleter(s3Client.DeleteBucket)
	}

	// Cipher for the direct-DATABASE_URL surface (M4). Reuses the
	// vault master key already required by the vault package.
	// Nil in dev environments without the secret — the connection
	// handlers are omitted from the router in that case (rather
	// than mounted-but-broken).
	var connCipher *dbprovider.Cipher
	if vk := os.Getenv("VAULT_ENCRYPTION_KEY"); vk != "" {
		if c, err := dbprovider.NewCipher(vk, dbprovider.CipherVersion); err != nil {
			slog.Warn("dbprovider cipher init failed — /connection routes disabled", "error", err)
		} else {
			connCipher = c
		}
	} else {
		slog.Warn("VAULT_ENCRYPTION_KEY not set — /connection routes disabled")
	}

	// Per-project pool cache — Team-tier M2.5. Routes SDK tenant
	// traffic to the project's dedicated managed-PG instance when
	// HasDedicatedDB=true. Free/Pro traffic transparently keeps the
	// shared pool. Requires the cipher (uses it to open sealed
	// passwords); without it we ship no routing (fail closed = fall
	// back to shared, which is the pre-M2.5 behaviour).
	//
	// Feature flag TEAM_TIER_ROUTING=1 gates the cache. Ships OFF in
	// prod by default because the *follow-up* work — provisioning the
	// tenant schema + tenant helpers on the dedicated instance at
	// project-create time — is a separate PR. Without that, a
	// dedicated instance is empty; routing SDK queries to it would
	// hit "schema not found" instead of falling back gracefully.
	//
	// ⚠️  DO NOT FLIP THIS ON UNTIL PART 2 SHIPS A NON-OWNER RUNTIME
	// ROLE ON THE DEDICATED INSTANCE. The pool cache currently
	// opens its DSN with rec.Username which is the *owner* role. In
	// Postgres, RLS policies are SKIPPED for a table's owner unless
	// the table has FORCE ROW LEVEL SECURITY. If SDK traffic reaches
	// tenant tables as the owner, `applyRLSContext`'s app.end_user_*
	// GUCs are set but never consulted, and every end-user of a
	// Team-tier app could read/write every other end-user's rows.
	// Part 2 MUST provision a non-owner tenant runtime role
	// (mirroring `eurobase_gateway`'s non-owner status on the shared
	// cluster) and point project_databases.username at it before
	// this flag can be safely flipped. A regression test asserting
	// RLS isolation on the dedicated instance is the safety gate.
	// Create the pool cache whenever the connection cipher is available.
	// The cache is passive — it opens a dedicated pool only when a caller
	// asks for one — so its mere existence does not change SDK-runtime
	// behavior. The SDK-runtime routing (poolResolver below) still gates
	// on TEAM_TIER_ROUTING=1 because that path has the RLS-owner concern
	// documented in the big warning above. Other callers (usage-tracker,
	// #372 follow-up) route unconditionally because they issue platform-
	// side reads (count/sum) that have no RLS-bypass footgun.
	var poolCache *dbprovider.PoolCache
	if connCipher != nil {
		repo := dbprovider.NewRepo(pool)
		poolCache = dbprovider.NewPoolCache(connCipher, repo, 30*time.Minute, 8)
	}
	enableSDKRouting := poolCache != nil && os.Getenv("TEAM_TIER_ROUTING") == "1"

	// Free projects' functions run on the functions-free pool when
	// FUNCTION_RUNNER_URL_FREE is set (its outbound traffic is limited to
	// HTTP/HTTPS); unset, every project runs on fnRunnerURL.
	fnRunners := functions.Runners{Default: fnRunnerURL}
	if fnRunnerURL != "" {
		fnRunners.Free = os.Getenv("FUNCTION_RUNNER_URL_FREE")
	}
	if enableSDKRouting {
		slog.Info("Team-tier SDK routing enabled (TEAM_TIER_ROUTING=1)")
	}

	// Wire the pool cache into LimitsService so tenant-schema queries
	// (db size / storage / MAU) route to the dedicated instance for
	// Team-tier projects. Without this, usage-tracker queries hit the
	// shared platform DB and log SQLSTATE 42P01 ("relation … does not
	// exist") on every poll for every Team-tier project. Returning nil
	// on ErrNoRows lets Free/Pro (no project_databases row) use the shared
	// pool; any other error (a dedicated database that can't be opened)
	// is passed on, so the usage lookup skips it instead of reading shared.
	if poolCache != nil && limitsSvc != nil {
		limitsSvc.WithPoolResolver(func(ctx context.Context, projectID string) (*pgxpool.Pool, error) {
			// GetOwner (not Get): the usage queries in
			// internal/plans/usage.go run bare tenant-schema aggregates
			// (COUNT / SUM on users, storage_objects) with NO
			// RunAsService wrapper — so no app.end_user_role='service'
			// GUC is set. The dedicated RLS policies read
			//   USING (is_service_role() OR id = current_end_user_id())
			// so without the service marker, a non-owner runtime pool
			// returns ZERO ROWS → mau_count / storage_size_mb silently
			// report 0. #377's original Get call was harmless while the
			// runtime slot was NULL (EffectiveCredential fell back to
			// owner and bypassed RLS by ownership) — PR-B's backfill
			// changes that: real runtime creds → real RLS enforcement
			// → silent zero. Owner pool avoids the trap because the
			// owner bypasses RLS for owned tables (which every tenant-
			// schema table is).
			p, err := poolCache.GetOwner(ctx, projectID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, nil // shared-cluster project
				}
				// A dedicated database that can't be opened: the usage
				// lookup skips its numbers, never reads the shared cluster.
				return nil, err
			}
			return p, nil
		})
	}

	// One closure over poolCache.GetOwner used by every console
	// resolver — enduser, storage, PlatformTenantContext (for DDL
	// via TenantPoolFromContext), etc. Same body, three named types
	// (enduser.PoolResolver / tenant.TenantPoolResolver / etc.) —
	// Go's named-type conversion rules mean we can't `cast` a plain
	// closure into each, so we build one closure and let each named
	// type wrap it below.
	//
	// Returns the OWNER pool for consistency with the query engine
	// path: the router-level poolResolver above hands owner pools to
	// console traffic (DeveloperRoleFromContext), so a single
	// console request that touches both the engine (e.g.
	// assertObjectVisible for storage) and a direct h.pool path
	// (e.g. storage_objects INSERT) uses the same role end-to-end.
	// Mixing owner + runtime within one request would be a subtle
	// inconsistency someone would trip over later.
	//
	// Safety: these handlers already run RunAsService / RunAsAuthService
	// which set app.end_user_role='service', so RLS is bypassed by
	// design for platform admin traffic — the owner vs runtime
	// choice doesn't change reachable rows, only who owns any
	// newly-created objects (relevant for future GRANT/RLS
	// invariants on Team-tier).
	//
	// Same nil-on-error contract as the LimitsService resolver above.
	var ownerPoolFor func(ctx context.Context, projectID string) *pgxpool.Pool
	if poolCache != nil {
		ownerPoolFor = func(ctx context.Context, projectID string) *pgxpool.Pool {
			p, err := poolCache.GetOwner(ctx, projectID)
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					slog.Warn("console: dedicated pool unavailable — PlatformTenantContext refuses the request (no shared fallback)",
						"project_id", projectID, "error", err)
				}
				return nil
			}
			return p
		}
	}
	// Vault reads outside a project-scoped request (project listings, org
	// change, settings responses: OAuth secret_set) go to a Team project's
	// dedicated database, or report "unknown" — never the shared
	// cluster's copy (#689).
	tenantSvc.SetVaultRouting(func(ctx context.Context, projectID string) (context.Context, error) {
		var dedicated bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.project_databases
			WHERE project_id = $1 AND state IN ('provisioning', 'active', 'restoring') AND deleted_at IS NULL)`,
			projectID).Scan(&dedicated); err != nil {
			return nil, fmt.Errorf("dedicated database lookup: %w", err)
		}
		if !dedicated {
			return ctx, nil
		}
		if ownerPoolFor == nil {
			return nil, errors.New("Team-tier routing unavailable (no connection cipher)")
		}
		p := ownerPoolFor(ctx, projectID)
		if p == nil {
			return nil, errors.New("the project's dedicated database is unavailable")
		}
		return query.WithDedicatedDB(query.ContextWithTenantPool(ctx, p)), nil
	})

	var enduserPoolResolver enduser.PoolResolver
	var tenantPoolResolver tenant.TenantPoolResolver
	if ownerPoolFor != nil {
		enduserPoolResolver = ownerPoolFor
		tenantPoolResolver = ownerPoolFor
	}

	// SDK-side tenant pool middleware. Analogous to
	// PlatformTenantContext (console path) but for /v1/* routes
	// that don't have a chi {id} URL param — instead reads
	// ProjectContext.HasDedicatedDB (populated by apiKeyMw) and
	// stashes the RUNTIME (non-owner) pool via
	// query.ContextWithTenantPool. Callers like VaultService.
	// tenantPool then pick it up transparently.
	//
	// Runtime pool (not GetOwner) because SDK end-user traffic
	// must have RLS enforced — an owner connection would silently
	// bypass RLS on every owned tenant table. Same rationale as
	// the loud warning in the SDK's poolResolver above.
	//
	// Fails closed (#680): a project with a dedicated DB gets its
	// runtime pool or 503 — also when TEAM_TIER_ROUTING is off or
	// there is no cipher, and never the owner pool. Projects without
	// one (Free/Pro) pass through unchanged. Mounted on /v1/db,
	// /v1/auth, /v1/vault, /v1/storage and the OAuth callbacks, after
	// MaintenanceModeMiddleware so a project in maintenance gets the
	// maintenance response.
	sdkTenantPoolMw := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pc, ok := auth.ProjectFromContext(r.Context())
			if !ok || pc == nil || !pc.HasDedicatedDB {
				next.ServeHTTP(w, r)
				return
			}
			// Team-tier: the runtime pool, or refuse — never the shared
			// cluster (#680). It has no schema for a project created as
			// Team and a stale copy for one upgraded from Pro, so a
			// fallback would sign end users up into, and write storage
			// metadata to, the wrong database. Routing off / no cipher
			// refuses too. Never the owner pool: SDK traffic must stay
			// subject to RLS.
			var (
				p   *pgxpool.Pool
				err = errors.New("Team-tier SDK routing disabled (TEAM_TIER_ROUTING, VAULT_ENCRYPTION_KEY)")
			)
			if enableSDKRouting && poolCache != nil {
				p, err = poolCache.Get(r.Context(), pc.ProjectID)
			}
			if err != nil {
				if errors.Is(err, dbprovider.ErrRuntimeCredMissing) {
					slog.Error("SDK request refused: runtime credential missing on project_databases row (never owner-connect: RLS bypass)",
						"project_id", pc.ProjectID)
				} else {
					slog.Error("SDK request refused: dedicated database unavailable (no shared fallback)",
						"project_id", pc.ProjectID, "error", err)
				}
				http.Error(w, `{"error":"the project's dedicated database is not available right now"}`, http.StatusServiceUnavailable)
				return
			}
			ctx := query.WithDedicatedDB(query.ContextWithTenantPool(r.Context(), p))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}

	// Edge functions' ctx.storage (#85) — mounted here, after the pool
	// cache: a Team project's storage_objects live on its dedicated
	// database (#676). Same rule as sdkTenantPoolMw: the runtime pool
	// (service role inside the handler, like on shared) or refuse —
	// never the shared cluster, and nothing reaches S3 before the pool
	// is resolved.
	if fnRunnerHMACSecret != "" && s3Client != nil {
		ish, err := functions.NewInternalStorageHandler(pool, s3Client, fnRunnerHMACSecret)
		if err != nil {
			slog.Warn("internal storage handler not mounted", "error", err)
		} else {
			ish.TenantPool = func(ctx context.Context, projectID string) (*pgxpool.Pool, error) {
				// Same live-row rule as GetLiveByProject, without loading
				// the row (ciphertexts) on every call.
				var dedicated bool
				if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.project_databases
					WHERE project_id = $1 AND state IN ('provisioning', 'active', 'restoring') AND deleted_at IS NULL)`,
					projectID).Scan(&dedicated); err != nil {
					return nil, fmt.Errorf("dedicated database lookup: %w", err)
				}
				if !dedicated {
					return pool, nil // Free / Pro: shared cluster
				}
				if !enableSDKRouting || poolCache == nil {
					return nil, errors.New("Team-tier routing disabled (TEAM_TIER_ROUTING, VAULT_ENCRYPTION_KEY)")
				}
				return poolCache.Get(ctx, projectID)
			}
			r.Mount("/internal/functions/storage", ish.Routes())
			slog.Info("internal storage RPC enabled at /internal/functions/storage")
		}
	}

	// poolResolver bridges query.PoolResolver → poolCache without
	// dragging auth into the query package (cycle). Consulted at
	// every WithTenantTx call. Returning nil = "use shared pool";
	// the query engine handles the fall-through.
	//
	// Two intents share this resolver:
	//
	//   * SDK traffic — gated on TEAM_TIER_ROUTING=1 because the pool
	//     opens with rec.EffectiveCredential(); if runtime_* is NULL
	//     that falls back to the owner cred, which bypasses RLS (see
	//     the loud warning above and the RUNTIME_PASSWORD_SECRET
	//     bootstrap contract in bootstrap.go). PR-D flips the flag +
	//     ships the isolation regression test.
	//
	//   * Console (platform-authenticated) traffic — routes
	//     unconditionally. Post-PR-A there IS no tenant schema on
	//     the platform DB for Team-tier projects, so the shared pool
	//     hard-fails with 3F000/42P01. The RLS-bypass concern is
	//     absent here: console traffic runs as service-role (see
	//     PlatformTenantContext setting KeyType="secret"), and
	//     applyRLSContext gives it the RLS-bypass branch by design.
	//     query.DeveloperRoleFromContext is the signal — set by
	//     PlatformTenantContext / PlatformStorageContext, never by
	//     APIKeyMiddleware.
	poolResolver := query.PoolResolver(func(ctx context.Context) *pgxpool.Pool {
		consoleTraffic := query.DeveloperRoleFromContext(ctx)
		if !consoleTraffic && !enableSDKRouting {
			return nil
		}
		pc, ok := auth.ProjectFromContext(ctx)
		if !ok || pc == nil || !pc.HasDedicatedDB {
			return nil
		}
		// Credential split matches the shared-cluster invariant:
		//   * Console (DeveloperRole) → OWNER pool. Tables created
		//     via the console SQL editor land as owner-owned, so
		//     runtime (gateway) traffic has RLS enforced against
		//     them. Console is already authorized as admin via
		//     RequireRole → RLS-bypass is intentional.
		//   * SDK → RUNTIME pool. Non-owner (eurobase_gateway) so
		//     RLS binds for end-user traffic. Get() now errors with
		//     ErrRuntimeCredMissing when the runtime slot is NULL
		//     (pre-bootstrap window, bootstrap failure, or
		//     RUNTIME_PASSWORD_SECRET unset). MUST NOT fall back to
		//     owner — that would connect SDK end-user traffic as
		//     the table owner and bypass RLS on every owned tenant
		//     table. Loud 42P01 on the shared pool > silent
		//     cross-user row leak.
		var (
			p   *pgxpool.Pool
			err error
		)
		if consoleTraffic {
			p, err = poolCache.GetOwner(ctx, pc.ProjectID)
		} else {
			p, err = poolCache.Get(ctx, pc.ProjectID)
		}
		if err != nil {
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				// Stale context (project_databases row deleted
				// between middleware and handler). Falling back to
				// shared is fine — the SDK request will still hit
				// a valid tenant surface on shared for pre-Team
				// projects; Team-tier will 42P01 loudly.
			case errors.Is(err, dbprovider.ErrRuntimeCredMissing):
				// SAFETY-CRITICAL: runtime cred not yet populated.
				// Refuse to route. Falling back to shared makes
				// the SDK request 42P01 for a Team-tier project,
				// which is the correct fail-loud behaviour. Do NOT
				// try owner — bypass would leak every end-user's
				// rows to every other end-user.
				slog.Error("SDK routing refused: runtime credential missing on project_databases row — falling back to shared pool (loud failure) rather than owner-connect (silent RLS bypass)",
					"project_id", pc.ProjectID)
			default:
				slog.Error("pool cache: dedicated pool unavailable, falling back to shared",
					"project_id", pc.ProjectID, "error", err)
			}
			return nil
		}
		return p
	})

	// End-user auth service.
	endUserAuthSvc := enduser.NewAuthService(pool)
	if emailService != nil {
		endUserAuthSvc.SetEmailService(emailService)
	}
	if smsService != nil {
		endUserAuthSvc.SetSMSService(smsService)
	}
	if limiter != nil {
		// #227: wires the per-project hourly email + SMS quota checks
		// into the AuthService send paths. Nil is fine (dev without
		// Redis) — quotas just fail open.
		endUserAuthSvc.SetRateLimiter(limiter)
	}
	// OAuth client_secrets live in the vault — route sign-in through the
	// tenant service for decryption. Without this, SignInWithOAuth returns
	// a clear error.
	endUserAuthSvc.SetOAuthSecretLookup(tenantSvc.GetOAuthClientSecret)

	// API key middleware (for SDK / end-user routes).
	apiKeyMw := auth.NewAPIKeyMiddleware(pool)

	// PAT service — shared with platformAuth (via WithPATService in main.go)
	// for token validation, and used directly here by the CRUD handlers.
	// Token creation checks the requested role against the creator's own
	// role in the project — the same lookup every access decision uses.
	patSvc := auth.NewPATService(pool).WithProjectRole(func(ctx context.Context, c *auth.Claims, projectID string) (string, error) {
		role, err := tenant.CallerProjectRole(ctx, developerPool, pool, c, projectID)
		if err != nil || role == "" {
			return role, err
		}
		// A token can't satisfy an SSO-required org: refuse to create
		// one that would be refused on every use.
		tokenClaims := &auth.Claims{Subject: c.Subject, LoginVia: auth.LoginViaPAT}
		if err := tenant.EnforceOrgSSOForProject(ctx, developerPool, tokenClaims, projectID); errors.Is(err, tenant.ErrSSORequiredForOrg) {
			return "", auth.ErrPATProjectRequiresSSO
		}
		return role, nil
	})

	// End-user JWT middleware (optional — anonymous if no token). The ban
	// checker re-verifies suspension on every authenticated data-plane
	// request, so a suspended user's still-valid access token can't keep
	// reading/writing until it expires.
	endUserMw := auth.NewEndUserMiddleware().WithBanChecker(endUserAuthSvc)

	// ── Platform routes ──
	r.Route("/platform", func(r chi.Router) {
		// Unauthenticated: platform auth endpoints.
		// Build rate limiter callback for platform auth (avoids import cycle).
		var platformRateCheck auth.AuthRateLimiter
		if limiter != nil {
			platformRateCheck = func(w http.ResponseWriter, r *http.Request, action, identifier string) bool {
				limits := map[string]struct {
					limit  int
					window time.Duration
				}{
					"platform_signup":              {ratelimit.SignupLimit, ratelimit.SignupWindow},
					"platform_signup_mailbox":      {ratelimit.SignupMailboxLimit, ratelimit.SignupMailboxWindow},
					"platform_signup_challenge":    {ratelimit.SignupChallengeLimit, ratelimit.SignupChallengeWindow},
					"platform_forgot":              {ratelimit.ForgotPasswordLimit, ratelimit.ForgotPasswordWindow},
					"platform_resend_verification": {ratelimit.ResendVerifyLimit, ratelimit.ResendVerifyWindow},
					"signin_fail":                  {ratelimit.SigninFailLimit, ratelimit.SigninFailWindow},
					"signin_fail_record":           {ratelimit.SigninFailLimit, ratelimit.SigninFailWindow},
					// Per-source-IP send ceilings (F3), in addition to the
					// per-email limits above. Keyed on the real client IP
					// (see below; docs/runbooks/rate-limits-ip-source.md).
					"platform_forgot_ip":              {ratelimit.PlatformForgotPasswordIPLimit, ratelimit.PlatformForgotPasswordIPWindow},
					"platform_resend_verification_ip": {ratelimit.PlatformResendVerifyIPLimit, ratelimit.PlatformResendVerifyIPWindow},
				}
				// For *_ip actions, key on the client IP rather than the
				// email the handler passed (auth can't import ratelimit —
				// it imports auth — so the IP is resolved here).
				if strings.HasSuffix(action, "_ip") {
					identifier = ratelimit.ClientIP(r)
				}
				// Limits that count only completed actions: "<action>"
				// reserves a slot (like any other limit), and the handler
				// calls "<action>_release" when the action failed.
				if base, ok := strings.CutSuffix(action, "_release"); ok && (base == "platform_signup_mailbox" || base == "platform_signup") {
					ratelimit.ReleaseAuthRate(limiter, r.Context(), base, identifier)
					return false
				}
				cfg, ok := limits[action]
				if !ok {
					cfg = struct {
						limit  int
						window time.Duration
					}{5, 15 * time.Minute}
				}
				return ratelimit.CheckAuthRate(limiter, w, r.Context(), action, identifier, cfg.limit, cfg.window)
			}
		}
		r.Get("/auth/signup/challenge", auth.HandlePlatformSignupChallenge(platformAuthSvc, platformRateCheck))
		r.Post("/auth/signup", auth.HandlePlatformSignUp(platformAuthSvc, platformRateCheck))
		r.Post("/auth/signin", auth.HandlePlatformSignIn(platformAuthSvc, platformRateCheck))
		r.Post("/auth/forgot-password", auth.HandlePlatformForgotPassword(platformAuthSvc, platformRateCheck))
		r.Post("/auth/reset-password", auth.HandlePlatformResetPassword(platformAuthSvc))
		r.Post("/auth/verify-email", auth.HandlePlatformVerifyEmail(platformAuthSvc))
		r.Post("/auth/resend-verification", auth.HandlePlatformResendVerification(platformAuthSvc, platformRateCheck))

		// Passkey sign-in (#621). login/* is the username-less passkey
		// flow; step-up completes password → passkey for accounts with
		// MFA on (SignIn returned mfa_required + mfa_token). All three
		// answer 503 passkeys_unavailable when WebAuthn isn't wired.
		r.Post("/auth/passkey/login/begin", auth.HandlePasskeyLoginBegin(platformAuthSvc))
		r.Post("/auth/passkey/login/finish", auth.HandlePasskeyLoginFinish(platformAuthSvc))
		r.Post("/auth/passkey/step-up", auth.HandlePasskeyStepUp(platformAuthSvc))

		// Developer-account OAuth sign-in (GitHub #1135 / Google #1136).
		// The redirect starts the flow; the provider calls back here and we
		// hand the session back to the console. No-ops (bounce to login with
		// an error) when the provider isn't configured.
		r.Get("/auth/oauth-providers", auth.HandlePlatformOAuthProviders(platformAuthSvc))
		r.Get("/auth/oauth/{provider}", auth.HandlePlatformOAuthRedirect(platformAuthSvc))
		r.Get("/auth/oauth/{provider}/callback", auth.HandlePlatformOAuthCallback(platformAuthSvc))

		// SSO — Team-tier organizations sign in via their configured
		// OIDC IdP. Both routes are unauthenticated (the whole point
		// of SSO is that the caller has no session yet). The
		// callback verifies via cryptographic id_token signature +
		// signed state, so no session state is needed server-side.
		// Feature-off when ssoConfig.Enabled() is false — routes
		// still register but return 503 so the console can degrade
		// gracefully.
		if ssoConfig.Enabled() {
			r.Post("/auth/sso/init", ssoConfig.SSOHandler.HandleSSOInit())
			r.Get("/auth/sso/callback", ssoConfig.SSOHandler.HandleSSOCallback())
		} else {
			r.Post("/auth/sso/init", ssoDisabledHandler)
			r.Get("/auth/sso/callback", ssoDisabledHandler)
		}

		// Mailing opt-out — unauthenticated (possession of the
		// HMAC-signed token IS the authorisation). GET renders a
		// confirm form so mail scanners (Defender SafeLinks etc.)
		// pre-fetching the URL can't silently opt users out; POST
		// actually performs the write. Also supports RFC 8058
		// One-Click via POST-with-token-in-query. Phase C.
		if unsubSigner != nil {
			handler := email.UnsubscribeHandler(unsubSigner, pool)
			r.Get("/mailing/unsubscribe", handler)
			r.Post("/mailing/unsubscribe", handler)
		}

		// Public marketing-site widgets. Kept in a dedicated /public
		// sub-tree so it's obvious at a glance which routes have NO
		// auth requirement — anything under /platform/public/* is
		// anonymous-facing and must self-defend (rate limit, input
		// bounds, DB grants restricted to INSERT). Migration 000112
		// creates the contact_requests table and grants gateway-pool
		// INSERT only.
		r.Route("/public", func(r chi.Router) {
			r.Post("/contact", tenant.HandlePublicContactRequest(pool, limiter))
			// Platform-wide sub-processor list — the page the DPA
			// (Section 7 + Annex 3), Privacy Policy and Terms cite as
			// /legal/sub-processors; the console renders it server-side
			// from this endpoint. Read-only SELECT on sub_processors
			// (gateway pool has table-wide SELECT, migration 000037),
			// no input, Cache-Control 5 min. Residency config is
			// irrelevant to this list, hence the default.
			r.Get("/sub-processors", compliance.HandlePublicSubProcessors(
				compliance.NewComplianceService(pool, compliance.DefaultResidencyConfig())))
			// CLOUD Act Exposure Checker (Tool 1 of the growth spec,
			// issue #548). Anonymous surface — the checker is a
			// public lead-magnet. Create runs on the gateway pool
			// (INSERT-only per migration 000116); lookup runs on the
			// developer pool (SELECT is developer-only, keeps the
			// historic ledger + PII off the SDK-facing surface).
			if sovereigntyReg != nil {
				sh := &sovereignty.Handler{
					GatewayPool:   pool,
					DeveloperPool: developerPool,
					Registry:      sovereigntyReg,
					Limiter:       limiter,
				}
				r.Route("/sovereignty", func(r chi.Router) {
					r.Post("/report", sh.HandleCreateReport())
					r.Get("/report/{hash}", sh.HandleGetReport())
				})
			}
		})

		// Authenticated: account management.
		r.Route("/auth/account", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			r.Get("/profile", auth.HandleGetProfile(platformAuthSvc))
			r.Patch("/profile", auth.HandleUpdateProfile(platformAuthSvc))
			r.Post("/change-password", auth.HandleChangePassword(platformAuthSvc))
			r.Post("/delete", auth.HandleDeleteAccount(platformAuthSvc))

			// Passkeys (#621). Console JWT sessions only — PATs are
			// refused in-handler. Adding / removing needs a fresh
			// session or the current password.
			r.Get("/passkeys", auth.HandleListPasskeys(platformAuthSvc))
			r.Post("/passkeys/register/begin", auth.HandlePasskeyRegisterBegin(platformAuthSvc, platformRateCheck))
			r.Post("/passkeys/register/finish", auth.HandlePasskeyRegisterFinish(platformAuthSvc))
			r.Patch("/passkeys/{id}", auth.HandleRenamePasskey(platformAuthSvc))
			r.Post("/passkeys/{id}/delete", auth.HandleDeletePasskey(platformAuthSvc, platformRateCheck))

			// Personal Access Tokens.
			r.Get("/tokens", auth.HandleListPATs(patSvc))
			r.Post("/tokens", auth.HandleCreatePAT(patSvc))
			r.Delete("/tokens/{id}", auth.HandleRevokePAT(patSvc))

			// Mailing preferences — the in-console counterpart to
			// the drip-mail unsubscribe link. Categories match the
			// mailing_preferences CHECK constraint (migration 000077).
			r.Get("/mailing-preferences", auth.HandleListMailingPreferences(platformAuthSvc))
			r.Put("/mailing-preferences", auth.HandleSetMailingPreference(platformAuthSvc))
		})

		// Authenticated: accept project invitation (token-based).
		r.Route("/invitations", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			r.With(auth.RequirePersonalSession).Post("/accept", tenant.HandleAcceptInvitation(pool))
		})

		// Authenticated: accept a project ownership transfer (#846).
		// Recipient signs in to their own account; the token carries the
		// offer. Billing + project-limit checks are injected so this
		// package doesn't import billing/plans.
		r.Route("/transfers", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			handover, checkTransferable := transferBillingHooks(billingSvc)
			var checkLimit tenant.CheckOwnerProjectLimit
			if limitsSvc != nil {
				checkLimit = limitsSvc.CheckProjectLimit
			}
			r.With(auth.RequirePersonalSession).Post("/accept", tenant.HandleAcceptTransfer(pool, handover, checkTransferable, checkLimit))
		})

		// Team-tier organizations — CRUD + membership + SSO config.
		// Platform-authenticated (any signed-in user can create an
		// org and list their memberships). Per-handler role gate
		// checks admin for destructive operations.
		//
		// Feature-off when ssoConfig.Orgs is nil (typically a dev
		// env without PLATFORM_ENCRYPTION_KEY). All routes register
		// but return 503 so the console doesn't 404 confusingly.
		r.Route("/orgs", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			if ssoConfig.Orgs != nil {
				h := &tenant.OrgsHandler{Svc: ssoConfig.Orgs, Mailer: emailService}
				// Org settings and membership decide who can access
				// what (incl. SSO sign-in): console sessions only, never
				// a personal access token.
				r.Use(auth.RequireConsoleSession)
				r.With(auth.RequirePersonalSession).Post("/", h.HandleCreateOrg())
				r.Get("/", h.HandleListOrgs())
				// Pending invitations of the caller (static path before {id}).
				r.Get("/invitations", h.HandleListMyInvitations())
				r.With(auth.RequirePersonalSession).Post("/invitations/{invId}/accept", h.HandleAcceptInvitation())
				r.With(auth.RequirePersonalSession).Post("/invitations/{invId}/decline", h.HandleDeclineInvitation())
				r.Get("/{id}", h.HandleGetOrg())
				r.Patch("/{id}/sso", h.HandleSetSSOConfig())
				r.Patch("/{id}/sso-required", h.HandleSetSSORequired())
				r.Post("/{id}/members", h.HandleInviteMember())
				r.Delete("/{id}/members/{userId}", h.HandleRemoveMember())
				r.Delete("/{id}/invitations/{invId}", h.HandleRevokeInvitation())
			} else {
				r.Handle("/*", http.HandlerFunc(ssoDisabledHandler))
			}
		})

		// Team-tier priority-support ticket submit (#537 follow-up).
		// The handler gates on team_beta_access itself + rate-limits
		// per user AND per IP. Runs on the developer pool because
		// support_requests only grants that role (see migration 000115).
		r.Route("/support", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			supportH := &tenant.SupportHandler{Pool: developerPool, Limiter: limiter}
			r.Post("/request", supportH.HandleSubmitSupportRequest())
		})

		// Team-tier beta-access request from the console pricing
		// page. Authenticated (email + user_id come from JWT
		// claims). Writes into public.contact_requests with
		// source='team_beta_request' and fires the Discord webhook
		// with a distinct-coloured embed. Runs on the gateway pool
		// (INSERT-only on contact_requests per migration 000112).
		r.Route("/team-beta-request", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			r.Post("/", tenant.HandleTeamBetaRequest(pool, limiter))
		})

		// Authenticated: billing (Mollie subscription checkout).
		// Feature-flagged behind BILLING_ENABLED — the handler
		// returns 503 when the service reports disabled, so wiring
		// the route unconditionally is safe. Downstream PRs add
		// subscription management + invoice download.
		if billingSvc != nil {
			r.Route("/billing", func(r chi.Router) {
				if isDev {
					r.Use(devAuthMiddleware)
				} else {
					r.Use(platformAuth.Handler)
				}
				r.Get("/config", billing.HandleGetConfig(billingSvc))
				// Billing profile — Estonian VAT Act §37 / Accounting
				// Act need buyer name + address on invoices. These
				// endpoints intentionally work even when billing is
				// off so a user can pre-fill before the launch flip.
				r.With(auth.RequirePersonalSession).Get("/profile", billing.HandleGetBillingProfile(billingSvc))
				r.With(auth.RequirePersonalSession).Put("/profile", billing.HandleUpsertBillingProfile(billingSvc))
				r.With(auth.RequirePersonalSession).Post("/checkout", billing.HandleCreateCheckout(billingSvc))
				r.With(auth.RequirePersonalSession).Post("/checkout/new-project", billing.HandleNewProjectCheckout(billingSvc))
				r.With(auth.RequirePersonalSession).Get("/invoices", billing.HandleListInvoices(billingSvc))
				r.With(auth.RequirePersonalSession).Get("/invoices/{id}/pdf", billing.HandleDownloadInvoicePDF(billingSvc))
				r.With(auth.RequirePersonalSession).Post("/subscriptions/{id}/cancel", billing.HandleCancelSubscription(billingSvc))
				r.With(auth.RequirePersonalSession).Get("/projects/{project_id}/subscription", billing.HandleGetProjectSubscription(billingSvc))
				r.With(auth.RequirePersonalSession).Get("/projects/{project_id}/payment-method", billing.HandleGetPaymentMethod(billingSvc))
				r.With(auth.RequirePersonalSession).Post("/projects/{project_id}/payment-method", billing.HandleStartPaymentMethodUpdate(billingSvc))
				r.With(auth.RequirePersonalSession).Post("/projects/{project_id}/pay-now", billing.HandleStartPayNow(billingSvc))
				// Paying to move a Free / Pro project onto its own database
				// (Pro+, #685); 503 until PRO_PLUS_UPGRADE_ENABLED.
				r.With(auth.RequirePersonalSession).Get("/projects/{project_id}/upgrade-quote", billing.HandleUpgradeQuote(billingSvc))
				r.With(auth.RequirePersonalSession).Post("/projects/{project_id}/upgrade-checkout", billing.HandleStartUpgradeCheckout(billingSvc))
				r.With(auth.RequirePersonalSession).Get("/projects/{project_id}/upgrade-status", billing.HandleUpgradeStatus(billingSvc))
			})

			// UNAUTHENTICATED: Mollie's webhook endpoint. Mollie
			// doesn't sign webhook POSTs — trust rests on the URL
			// being a secret held only by us + Mollie plus the
			// handler GET-ing canonical state back from Mollie's
			// API. A malicious POST with a random ID either hits
			// 404 at Mollie (ErrNotFound → 200 no-op) or lands on
			// an idempotent state that's already applied.
			//
			// Deliberately registered OUTSIDE the platform auth
			// middleware — Mollie is not a Eurobase platform user.
			r.Post("/billing/webhook", billing.HandleMollieWebhook(billingSvc))
		}

		// Authenticated: superadmin-only platform administration.
		// These endpoints manage state that spans every tenant (allowlist,
		// cross-tenant project list). Regular project owners must never
		// reach these.
		r.Route("/admin", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			r.Use(superadminMiddleware(pool))
			// Inject audit service + actor identity.
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := audit.WithContext(r.Context(), auditSvc)
					if claims, ok := auth.ClaimsFromContext(r.Context()); ok && claims != nil {
						ctx = audit.WithActor(ctx, claims.Subject, claims.Email)
						ctx = audit.WithActorToken(ctx, claims.PATID)
					}
					next.ServeHTTP(w, r.WithContext(ctx))
				})
			})

			r.Get("/projects", tenant.AdminListAllProjects(pool))
			r.Post("/projects/{id}/suspend", tenant.AdminSuspendProject(pool))
			r.Delete("/projects/{id}/suspend", tenant.AdminUnsuspendProject(pool))
			r.Post("/projects/{id}/beta-extend", tenant.AdminExtendTeamBeta(pool))
			if developerPool != nil {
				r.Get("/sql-log", sqllog.HandleAdminLog(developerPool))
				// Support tickets and contact / Team-beta requests, in full
				// (both tables are developer-pool only).
				r.Get("/inbox", tenant.AdminListInbox(developerPool))
				r.Post("/inbox/{kind}/{id}/resolve", tenant.AdminResolveInboxItem(developerPool))
				r.Delete("/inbox/{kind}/{id}/resolve", tenant.AdminReopenInboxItem(developerPool))
			}
			r.Get("/allowlist", tenant.AdminListAllowlist(pool))
			r.Post("/allowlist", tenant.AdminAddAllowlist(pool))
			r.Delete("/allowlist/{email}", tenant.AdminRemoveAllowlist(pool))
			r.Post("/allowlist/email", tenant.AdminSendAllowlistEmail(pool, emailService, broadcastUnsubscribeURL(unsubSigner)))
			// Signup domain blocklist (public.platform_blocked_signup_domains),
			// enforced in PlatformAuthService.SignUp.
			r.Get("/blocked-domains", tenant.AdminListBlockedDomains(pool))
			r.Post("/blocked-domains", tenant.AdminAddBlockedDomain(pool))
			r.Delete("/blocked-domains/{domain}", tenant.AdminRemoveBlockedDomain(pool))
			// Broadcast audience — the deduped union of
			// platform_allowlist ∪ platform_users. Used by the
			// Compose Broadcast modal in /admin so a superadmin can
			// see counts + preview before sending. The send itself
			// still goes through /allowlist/email (validation was
			// widened in-place to accept either source).
			r.Get("/broadcast/audience", tenant.AdminListBroadcastAudience(pool))
			// Service notices (e.g. a change to the Terms): every verified,
			// active account, whatever its product-update preferences.
			r.Get("/service-notice/audience", tenant.AdminServiceNoticeAudience(pool))
			r.With(auth.RequireConsoleSession).Post("/service-notice", tenant.AdminSendServiceNotice(pool, serviceNoticeMailer(emailService)))
			// Team-tier closed-beta grants (M2, issue #308).
			r.Get("/team-beta", tenant.AdminListTeamBetaUsers(pool))
			r.Post("/users/{id}/suspend", tenant.AdminSuspendUser(pool))
			r.Delete("/users/{id}/suspend", tenant.AdminUnsuspendUser(pool))
			r.Post("/team-beta/{id}", tenant.AdminGrantTeamBeta(pool))
			r.Delete("/team-beta/{id}", tenant.AdminRevokeTeamBeta(pool))
			// Legal-Team-tier closed-beta grants (M2b).
			r.Get("/legal-team-beta", tenant.AdminListLegalTeamBetaUsers(pool))
			r.Post("/legal-team-beta/{id}", tenant.AdminGrantLegalTeamBeta(pool))
			r.Delete("/legal-team-beta/{id}", tenant.AdminRevokeLegalTeamBeta(pool))
			// Pro+ allowlist (PRO_PLUS_CHECKOUT_ENABLED=allowlist).
			r.Get("/pro-plus-access", tenant.AdminListProPlusAccessUsers(pool))
			r.Post("/pro-plus-access/{id}", tenant.AdminGrantProPlusAccess(pool))
			r.Delete("/pro-plus-access/{id}", tenant.AdminRevokeProPlusAccess(pool))
			// Signup-users dashboard (public-beta launch observability).
			// One row per platform_users + derived plan / MRR / project count.
			r.Get("/signup-users", tenant.AdminListSignupUsers(pool))
			// Superadmin cleanup: delete a platform user + every
			// project they own (including Scaleway teardown for
			// Team-tier dedicated instances). Refuses self-delete,
			// refuses to delete another superadmin, and refuses to
			// delete a sole org admin. Needs the developer pool for
			// the sole-admin org check — org_members is REVOKE-ALL'd
			// from eurobase_gateway (migration 000114).
			r.Delete("/users/{id}", tenant.AdminDeleteUser(pool, developerPool, tenantSvc))

			// Contact-form triage — marketing widget on eurobase.app
			// writes rows into public.contact_requests via
			// /platform/public/contact (unauth). The admin view
			// defaults to unresolved; ?state=all includes handled
			// rows too. Resolve = mark handled + optional short note.
			//
			// Wired to developerPool (not the gateway pool the rest of
			// this admin group uses). contact_requests has an
			// explicit `REVOKE ALL … FROM eurobase_gateway; GRANT
			// INSERT` in migration 000112 to preserve the "SDK-runtime
			// SQLi cannot exfiltrate visitor submissions" property.
			// The admin READ path therefore has to come from a role
			// with SELECT — that's eurobase_developer, which
			// migration 000112 grants SELECT + UPDATE on. Every OTHER
			// admin handler in this group can safely use the gateway
			// pool because their target tables have gateway SELECT
			// via migration 000037's ALTER DEFAULT PRIVILEGES.
			r.Get("/contact-requests", tenant.AdminListContactRequests(developerPool))
			r.Post("/contact-requests/{id}/resolve", tenant.AdminResolveContactRequest(developerPool))

			// Free/Pro → Team tier upgrade admin endpoints
			// (team-tier/upgrade series). Nil-safe: if upgradeSvc
			// isn't wired the routes 404 rather than crash, matching
			// the "gracefully disable" posture of the other optional
			// services in this router.
			if upgradeSvc != nil {
				upgrade.NewHandlers(upgradeSvc).Mount(r)
			}
		})

		// Authenticated: platform config endpoints.
		r.Route("/config", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			if emailService != nil {
				r.Get("/email-status", email.HandleEmailStatus(emailService))
			} else {
				r.Get("/email-status", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]bool{"configured": false})
				})
			}
			if limitsSvc != nil {
				r.Get("/plans", plans.HandleGetPlans(limitsSvc, billingSvc.ProPlusListedFor))
			}
		})

		// Authenticated: project management & schema introspection.
		r.Route("/projects/{id}", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
			} else {
				r.Use(platformAuth.Handler)
			}
			// Verify the authenticated user is a member of this project.
			r.Use(projectMembershipMiddleware(pool, developerPool, isDev))
			if logCh != nil {
				r.Use(RequestLoggingMiddleware(logCh))
			}
			// Inject audit service + actor identity into every request context.
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := audit.WithContext(r.Context(), auditSvc)
					ctx = sqllog.WithContext(ctx, sqlLog)
					if claims, ok := auth.ClaimsFromContext(r.Context()); ok && claims != nil {
						ctx = audit.WithActor(ctx, claims.Subject, claims.Email)
						ctx = audit.WithActorToken(ctx, claims.PATID)
					}
					next.ServeHTTP(w, r.WithContext(ctx))
				})
			})
			// Per-route role gates — closes #50. The mapping mirrors
			// the user-facing Role Permissions table (Members tab):
			//   View data/logs/compliance → viewer
			//   Edit data/schema/functions → developer
			//   Settings/API keys/vault/invites → admin
			//   Delete project / change roles → owner
			r.With(tenant.RequireMinRole("viewer")).Get("/logs", HandleLogs(pool))
			// SQL log (000139): admin only — entries carry statement text,
			// which can contain the project's data.
			if developerPool != nil {
				r.With(tenant.RequireMinRole("admin")).Get("/sql-log", sqllog.HandleProjectLog(developerPool))
			}
			// PlatformTenantContext (#679): the catalog reads go to a Team
			// project's dedicated DB (or 503), else to catalogPool (the
			// developer pool), which also answers the projects /
			// schema_changes lookups on the platform DB.
			r.With(tenant.RequireMinRole("viewer"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver)).Get("/schema", query.HandleSchemaIntrospection(catalogPool))
			// Views, sequences and types (#874); view definitions for developer+.
			r.With(tenant.RequireMinRole("viewer"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver)).Get("/schema/objects", query.HandleSchemaObjects(catalogPool))
			r.With(tenant.RequireMinRole("viewer"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver)).Get("/schema/changes", query.HandleSchemaChanges(catalogPool))
			r.With(tenant.RequireMinRole("viewer"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver)).Get("/schema/rls-audit", query.HandleRLSAudit(catalogPool))
			// DDL on tenant schemas.
			//
			// Free/Pro: the developer pool + SET LOCAL ROLE
			// eurobase_migrator gives DDL the migrator-owned-tables
			// invariant (matches CI-applied migrations); withDeveloperRole
			// carries the flag runDDL reads.
			//
			// Team-tier (PR-D): PlatformTenantContext stashes the
			// dedicated-instance OWNER pool in ctx via
			// query.ContextWithTenantPool. runDDL reads it first, so
			// the DDL runs against the dedicated instance as the
			// owner (no eurobase_migrator role exists there — the
			// role split is preserved by the *connection* role
			// instead of a SET LOCAL ROLE swap). PlatformTenantContext
			// also sets WithDeveloperRole, so withDeveloperRole
			// becomes redundant but kept for defence-in-depth if the
			// context middleware ever gets reordered.
			r.With(tenant.RequireMinRole("developer"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver), withDeveloperRole, attachDDLLogin(ddlLogin)).With(query.WarningsMiddleware).Mount("/schema/tables", query.HandleDDL(developerPool))
			r.With(tenant.RequireMinRole("developer"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver), withDeveloperRole, attachDDLLogin(ddlLogin)).With(query.WarningsMiddleware).Mount("/schema/functions", query.HandleFunctions(developerPool))
			// Tenant-level versioned migrations (#190). Platform auth +
			// developer role; each migration runs under a per-tenant LOGIN
			// role the gateway connects as (see MigrationExecutor), so a
			// malicious body can reach exactly one tenant. Deliberately NOT
			// on /v1: data-plane keys never run DDL. Fails closed (503) when
			// the executor isn't configured (no DDL_PASSWORD_SECRET).
			// The context middleware marks a Team project (dedicated
			// database) and attaches its owner pool: the migration runs
			// there, its history stays on the shared cluster (#684). The
			// settings variant keeps the history (a platform table)
			// readable while the dedicated pool can't be opened; POST then
			// answers 503 — never the shared cluster's schema.
			r.With(tenant.RequireMinRole("developer"), tenant.PlatformTenantContextForSettings(pool, developerPool, tenantPoolResolver)).With(query.WarningsMiddleware).Mount("/migrations", query.HandleTenantMigrations(migrationExec, pool))
			r.With(tenant.RequireMinRole("developer")).Mount("/webhooks", webhook.Routes(pool, limitsSvc))
			cronSvc := cron.NewCronService(pool)
			// Test Run (#645): dry-run as the tenant login, like the worker.
			var cronDry *cron.Executor
			if secret := os.Getenv("FUNC_PASSWORD_SECRET"); len(secret) >= tenantlogin.MinSecretLen {
				// Team projects dry-run on their dedicated instance (#677).
				cronDry = cron.NewExecutor(nil, nil).WithTenantSQL(pool.Config().ConnConfig, []byte(secret), developerPool)
				if ok, err := dbprovider.CanResolveTenantDB(context.Background(), developerPool); err != nil || !ok {
					slog.Error("cron Test Run: this gateway can't resolve projects' databases (public.runner_get_tenant_db) — test runs will fail; set DATABASE_URL_DEVELOPER",
						"can_execute", ok, "error", err)
				}
			}
			r.With(tenant.RequireMinRole("developer")).Mount("/cron", cron.Routes(cronSvc, cronDry))
			r.With(tenant.RequireMinRole("viewer")).Get("/api-keys", tenant.HandleListAPIKeys(pool))
			r.With(tenant.RequireMinRole("admin")).Post("/api-keys/regenerate", tenant.HandleRegenerateAPIKeys(pool))
			r.With(tenant.RequireMinRole("admin")).Post("/api-keys/rotate-secret", tenant.HandleRotateSecretKey(pool))
			r.With(tenant.RequireMinRole("viewer")).Get("/connect", tenant.HandleConnect(pool, catalogPool))

			// Plan usage.
			if limitsSvc != nil {
				r.With(tenant.RequireMinRole("viewer")).Get("/usage", plans.HandleGetUsage(limitsSvc, pool))
			}

			// Email template management.
			if emailService != nil {
				if limitsSvc != nil {
					emailService.WithTemplateGate(limitsSvc)
				}
				tmplHandler := email.NewTemplateHandler(pool, emailService, limitsSvc)
				r.With(tenant.RequireMinRole("viewer")).Get("/email-templates", tmplHandler.HandleList())
				r.With(tenant.RequireMinRole("developer")).Put("/email-templates/{type}", tmplHandler.HandleUpdate())
				r.With(tenant.RequireMinRole("developer")).Delete("/email-templates/{type}", tmplHandler.HandleDelete())
				r.With(tenant.RequireMinRole("developer")).Post("/email-templates/{type}/preview", tmplHandler.HandlePreview())
				r.With(tenant.RequireMinRole("developer")).Post("/email-templates/{type}/test", tmplHandler.HandleTest())
			}

			// Per-project BYO custom SMTP sender (#235 Part 1). Admin-
			// only because the password is platform-trust-equivalent
			// to a bank account number — a viewer must not see the
			// has_password flag, let alone send a test through it.
			// The send-path consults this via emailService.senderSvc,
			// wired in main.go's NewEmailService chain.
			if vaultSvc != nil && vaultSvc.Configured() {
				senderSvc := email.NewSenderService(pool, vaultSvc)
				// Custom SMTP is Pro and up (feature matrix; plans.CheckBYOSMTP).
				var smtpGate email.PlanGate
				if limitsSvc != nil {
					smtpGate = limitsSvc
				}
				if emailService != nil {
					emailService.WithSenderService(senderSvc).WithPlanGate(smtpGate)
				}
				r.With(tenant.RequireMinRole("admin")).Get("/email-sender", email.HandleGetSender(senderSvc))
				r.With(tenant.RequireMinRole("admin")).Put("/email-sender", email.HandlePutSender(senderSvc, smtpGate))
				r.With(tenant.RequireMinRole("admin")).Delete("/email-sender", email.HandleDeleteSender(senderSvc))
				r.With(tenant.RequireMinRole("admin")).Post("/email-sender/test", email.HandleTestSender(senderSvc, smtpGate))
				r.With(tenant.RequireMinRole("admin")).Get("/email-sender/status", email.HandleSenderStatus())
			}

			// Custom domains (#15) — plan-gated (custom_domain; Team). Control
			// plane only: register a hostname, verify ownership via a DNS TXT
			// record, list and delete. Routing a verified host to the project
			// and per-domain TLS are follow-up PRs.
			{
				// Guard like the SMTP block: a nil *plans.LimitsService
				// would become a non-nil PlanGate interface and panic in
				// refuseOffPlan. nil gate = no enforcement.
				var cdGate customdomain.PlanGate
				if limitsSvc != nil {
					cdGate = limitsSvc
				}
				domainSvc := customdomain.NewService(pool)
				r.With(tenant.RequireMinRole("viewer")).Get("/domains", customdomain.HandleList(domainSvc))
				r.With(tenant.RequireMinRole("admin")).Post("/domains", customdomain.HandleRegister(domainSvc, cdGate))
				r.With(tenant.RequireMinRole("admin")).Post("/domains/{domainID}/verify", customdomain.HandleVerify(domainSvc, cdGate))
				r.With(tenant.RequireMinRole("admin")).Delete("/domains/{domainID}", customdomain.HandleDelete(domainSvc))
			}

			// Auth email log (000135): what happened to each verification /
			// reset / magic-link request. Developer and up: it names end
			// users (masked), which developers can already read with SQL.
			// Read on the developer pool: the runtime role may only insert.
			if developerPool != nil {
				r.With(tenant.RequireMinRole("developer")).Get("/email-log", email.HandleDeliveryLog(developerPool))
			}

			// Vault (encrypted secrets storage) — platform-authenticated.
			// PlatformTenantContext stashes the dedicated owner pool
			// via query.ContextWithTenantPool for Team-tier projects,
			// so VaultService.tenantPool(ctx) picks it up (post-PR-A
			// #378 there IS no vault_secrets on the shared platform
			// DB for Team-tier). Free/Pro get pool=nil stashed →
			// tenantPool falls back to shared, unchanged behaviour.
			if vaultSvc != nil && vaultSvc.Configured() {
				r.With(tenant.RequireMinRole("admin"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver)).Mount("/vault", vault.Routes(vaultSvc, pool))
			}

			// Compliance (DPA report, sub-processor registry, DSAR exports).
			//
			// Closes #173: the DPA report's data-flow encryption flags
			// now derive from RESIDENCY_REGION / ENCRYPTION_AT_REST /
			// TLS_MIN env vars, not from hardcoded `true`. Defaults
			// match production today, so a missing env var still
			// renders the report shipped configuration — not "unknown".
			residencyCfg := compliance.LoadResidencyConfigFromEnv()
			complianceSvc := compliance.NewComplianceService(pool, residencyCfg)
			r.With(tenant.RequireMinRole("viewer")).Get("/compliance/dpa-report", compliance.HandleDPAReport(complianceSvc))
			r.With(tenant.RequireMinRole("viewer")).Get("/compliance/sub-processors", compliance.HandleSubProcessors(complianceSvc))

			r.With(tenant.RequireMinRole("viewer")).Get("/compliance/audit-log", audit.HandleList(auditSvc))
			r.With(tenant.RequireMinRole("admin")).Get("/compliance/audit-log/verify", audit.HandleVerify(auditSvc))

			// DSAR exports (tenant-level and per-user). Triggering an
			// export pulls every row from every tenant table, so this
			// is a "settings"-shaped capability — minimum admin per #50.
			// Listing + status are also admin-only since the URLs they
			// hand back are presigned and give the holder the file.
			exportSvc := compliance.NewExportService(pool, s3Client, auditSvc)
			// Team-tier: the user check before a per-user export reads the
			// dedicated database's users table, as its owner (#663). The
			// export itself runs in the worker, which resolves the same way.
			if poolCache != nil {
				exportSvc.WithTenantPoolResolver(func(ctx context.Context, projectID string) *pgxpool.Pool {
					p, err := poolCache.GetOwner(ctx, projectID)
					if err != nil {
						if !errors.Is(err, pgx.ErrNoRows) {
							slog.Warn("export: dedicated pool unavailable", "project_id", projectID, "error", err)
						}
						return nil
					}
					return p
				})
			}
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/export", compliance.HandleRequestTenantExport(exportSvc))
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/user-export", compliance.HandleRequestUserExport(exportSvc))
			r.With(tenant.RequireMinRole("admin")).Get("/compliance/exports", compliance.HandleListExports(exportSvc))
			r.With(tenant.RequireMinRole("admin")).Get("/compliance/exports/{exportId}", compliance.HandleGetExport(exportSvc))

			// Team-tier backup + restore surface (M3).
			// Gated inside each handler on plans.CheckDedicatedDB —
			// 402 for Free/Pro. All routes admin-only in the
			// membership sense (destructive by nature).
			backupSvc := tenant.NewBackupService(pool, providerRegistry, limitsSvc)
			r.With(tenant.RequireMinRole("viewer")).Get("/backups", backupSvc.HandleListBackups())
			// POST /backups — on-demand snapshot with optional tag.
			// Rate-limited to 5/day/project inside the handler.
			// Was temporarily unregistered when the backup cost model
			// bet on PITR-to-just-before (removed in migration 000108),
			// but Scaleway then dropped PITR-to-timestamp from the CLI
			// + API entirely (see euroback#520). On-demand snapshots
			// are re-exposed as the customer-facing "before a risky
			// migration" primitive; migration 000111 adds the tag
			// column that the handler persists here.
			r.With(tenant.RequireMinRole("admin")).Post("/backups", backupSvc.HandleCreateBackup())
			r.With(tenant.RequireMinRole("admin")).Post("/restore", backupSvc.HandleCreateRestore())
			r.With(tenant.RequireMinRole("viewer")).Get("/restore/{restoreId}", backupSvc.HandleGetRestore())
			// Restore quota badge on the console Backups tab
			// (migration 000108 / #457's cost-model rework).
			r.With(tenant.RequireMinRole("viewer")).Get("/restore-quota", backupSvc.HandleGetRestoreQuota())

			// Team-tier direct-DATABASE_URL surface (M4).
			// Emits a real postgres:// URL for Payload / Prisma /
			// Drizzle / psql — the whole reason a customer chooses
			// Team over Pro. Rotation lives on the same service so
			// a leaked URL is a one-click reset. Every URL fetch is
			// audited (ActionConnectionURLViewed) — the URL is a
			// bearer credential once revealed.
			if connCipher != nil {
				// Insert-only River client for the retry-provisioning
				// endpoint. Nil-safe on ConnectionService: if the
				// client fails to construct we log + degrade gracefully
				// (retry endpoint returns 503; every other Connection
				// tab route still works).
				var connRiverClient *river.Client[pgx.Tx]
				if rc, err := river.NewClient(riverpgxv5.New(pool), &river.Config{}); err == nil {
					connRiverClient = rc
				} else {
					slog.Warn("connection retry-provisioning disabled: river insert-only client init failed", "error", err)
				}
				connSvc := tenant.NewConnectionService(pool, providerRegistry, connCipher, limitsSvc).
					WithPoolCache(poolCache).
					WithRiverClient(connRiverClient)
				r.With(tenant.RequireMinRole("admin")).Get("/connection", connSvc.HandleGetConnection())
				r.With(tenant.RequireMinRole("viewer")).Get("/connection/state", connSvc.HandleGetConnectionState())
				r.With(tenant.RequireMinRole("admin")).Post("/connection/rotate", connSvc.HandleRotateConnection())
				r.With(tenant.RequireMinRole("admin")).Post("/connection/retry-provision", connSvc.HandleRetryProvisioning())
			}

			// Legal-Team compliance surface (M2b). Gated by
			// plans.CheckLegalTeamTier inside each handler — returns
			// 402 with code=legal_team_required for non-legal-team
			// projects so the console can render an upgrade prompt.
			holdSvc := compliance.NewHoldService(pool)
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/retention-holds", compliance.HandlePlaceRetentionHold(pool, limitsSvc, holdSvc))
			r.With(tenant.RequireMinRole("viewer")).Get("/compliance/retention-holds", compliance.HandleListRetentionHolds(pool, limitsSvc, holdSvc))
			r.With(tenant.RequireMinRole("admin")).Delete("/compliance/retention-holds/{holdId}", compliance.HandleRevokeRetentionHold(pool, limitsSvc, holdSvc))
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/gobd-export", compliance.HandleGoBDExport(pool, limitsSvc))

			// Storage retention policies (Legal-Team M2b follow-on, #330).
			// Per-prefix WORM defaults that the upload path resolves at
			// PUT time; Scaleway then enforces immutability at rest via
			// S3 Object Lock. The bucket-lock checker refuses new
			// policies against buckets that weren't provisioned with
			// Object Lock (guards tier-upgraded projects — a plain
			// bucket + lock headers on PUT would fail InvalidRequest).
			storageRetentionSvc := compliance.NewStorageRetentionService(pool)
			if s3Client != nil {
				storageRetentionSvc = storageRetentionSvc.WithBucketLockChecker(s3Client)
			}
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/storage-retention-policies", compliance.HandleUpsertStorageRetentionPolicy(pool, limitsSvc, storageRetentionSvc))
			r.With(tenant.RequireMinRole("viewer")).Get("/compliance/storage-retention-policies", compliance.HandleListStorageRetentionPolicies(pool, limitsSvc, storageRetentionSvc))
			r.With(tenant.RequireMinRole("admin")).Delete("/compliance/storage-retention-policies", compliance.HandleRemoveStorageRetentionPolicy(pool, limitsSvc, storageRetentionSvc))

			// SIEM export destinations (#353). Per-tenant sinks —
			// customer registers a webhook or syslog endpoint; the
			// deliverers (#354 / #355) forward each audit_log event.
			// Test endpoint returns 501 until at least one deliverer
			// ships (routes stay registered so console renders
			// "Test (coming soon)" not "not found").
			destSvc := compliance.NewDestinationService(pool)
			// Webhook + syslog deliverers for the Test endpoint
			// (#354 / #355). Same code paths as the scheduled
			// deliverer workers — one implementation per kind.
			webhookDeliverer := export.NewDeliverer(export.ClientConfig{})
			testDelivererAdapter := &webhookTestAdapter{d: webhookDeliverer}
			syslogTestAdapter := &syslogTestAdapter{d: export.NewSyslogDeliverer()}
			// Vault lookup shim for the Test path — closes over
			// vaultSvc without leaking a *vault.VaultService through
			// the compliance package.
			var vaultLookup func(ctx context.Context, schemaName, name string) (string, error)
			if vaultSvc != nil {
				vaultLookup = func(ctx context.Context, schemaName, name string) (string, error) {
					sec, err := vaultSvc.Get(ctx, schemaName, name)
					if err != nil {
						return "", err
					}
					return sec.Value, nil
				}
			}
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/audit-export", compliance.HandleCreateDestination(pool, limitsSvc, destSvc, auditSvc))
			r.With(tenant.RequireMinRole("viewer")).Get("/compliance/audit-export", compliance.HandleListDestinations(pool, limitsSvc, destSvc))
			r.With(tenant.RequireMinRole("admin")).Patch("/compliance/audit-export/{destID}", compliance.HandleUpdateDestination(pool, limitsSvc, destSvc, auditSvc))
			r.With(tenant.RequireMinRole("admin")).Delete("/compliance/audit-export/{destID}", compliance.HandleRemoveDestination(pool, limitsSvc, destSvc, auditSvc))
			// The test reads the destination's secret from the project's
			// vault: a Team project's dedicated database (or 503), never
			// the shared cluster's copy (#689).
			r.With(tenant.RequireMinRole("admin"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver)).Post("/compliance/audit-export/{destID}/test", compliance.HandleTestDestination(pool, limitsSvc, destSvc, testDelivererAdapter, syslogTestAdapter, vaultLookup))

			// Breach register (Tier-1 #4, closes #172). Append-only by
			// migration 000065. Admin-only because the register names
			// affected subjects and triggers customer/authority comms.
			// DPO_EMAIL drives the "point of contact" in templates;
			// defaults to dpo@eurobase.app if unset.
			dpoEmail := os.Getenv("DPO_EMAIL")
			if dpoEmail == "" {
				dpoEmail = "dpo@eurobase.app"
			}
			var breachMailer breach.Mailer
			if emailService != nil {
				breachMailer = &breach.MailerAdapter{Svc: emailService}
			}
			breachSvc := breach.NewService(pool, auditSvc, metricsReg)
			breachH := &breach.Handler{Svc: breachSvc, Pool: pool, Catalog: catalogPool, Mailer: breachMailer, DPOEmail: dpoEmail}
			r.With(tenant.RequireMinRole("admin")).Get("/compliance/breaches", breachH.HandleList())
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/breaches", breachH.HandleOpen())
			r.With(tenant.RequireMinRole("admin")).Get("/compliance/breaches/{incidentId}", breachH.HandleGet())
			r.With(tenant.RequireMinRole("admin")).Patch("/compliance/breaches/{incidentId}", breachH.HandleUpdate())
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/breaches/{incidentId}/close", breachH.HandleClose())
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/breaches/{incidentId}/subjects", breachH.HandleSubjects())
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/breaches/{incidentId}/notify-customers", breachH.HandleNotifyCustomers())
			r.With(tenant.RequireMinRole("admin")).Post("/compliance/breaches/{incidentId}/authority-form", breachH.HandleAuthorityForm())
			r.With(tenant.RequireMinRole("admin")).Get("/compliance/breaches/{incidentId}/sla", breachH.HandleSLAStatus())

			// Team members (invite, remove, change role).
			var sendEmailFn func(ctx context.Context, to, subject, html string) error
			if emailService != nil {
				sendEmailFn = emailService.SendRaw
			}
			// Member CRUD: handler-level RequireRole already enforces
			// these levels via a second DB lookup; the middleware gate
			// short-circuits before that DB call. Belt-and-braces; the
			// inner check stays so the cleanup is a separate follow-up.
			r.With(tenant.RequireMinRole("viewer")).Get("/members", tenant.HandleListMembers(pool))
			// Membership changes decide who can access the project:
			// console sessions only, never a personal access token.
			r.With(auth.RequireConsoleSession, tenant.RequireMinRole("admin")).Post("/members/invite", tenant.HandleInviteMember(pool, sendEmailFn))
			r.With(auth.RequireConsoleSession, tenant.RequireMinRole("admin")).Post("/members/resend", tenant.HandleResendInvitation(pool, sendEmailFn))
			r.With(auth.RequireConsoleSession, tenant.RequireMinRole("admin")).Delete("/members/{userId}", tenant.HandleRemoveMember(pool))
			r.With(auth.RequireConsoleSession, tenant.RequireMinRole("owner")).Patch("/members/{userId}", tenant.HandleChangeRole(pool))

			// Ownership transfer (#846) — owner only, console session.
			// Initiate requires a fresh re-auth (giving the project away).
			_, transferCheck := transferBillingHooks(billingSvc)
			var transferReauth tenant.ReauthFunc
			if platformAuthSvc != nil {
				transferReauth = platformAuthSvc.CheckPasskeyReauth
			}
			r.With(auth.RequireConsoleSession, tenant.RequireMinRole("owner")).Get("/transfer", tenant.HandleGetTransfer(pool))
			r.With(auth.RequireConsoleSession, tenant.RequireMinRole("owner")).Post("/transfer", tenant.HandleInitiateTransfer(pool, transferReauth, transferCheck, sendEmailFn))
			r.With(auth.RequireConsoleSession, tenant.RequireMinRole("owner")).Delete("/transfer", tenant.HandleCancelTransfer(pool))

			// Edge Functions (serverless compute management).
			fnSvc := functions.NewService(pool, vaultSvc)
			fnTrigSvc := functions.NewTriggerService(pool)
			r.Route("/functions", func(r chi.Router) {
				// Reads → viewer; mutations → developer (closes #50). A function's
				// code, versions and invocation logs are developer+ too: they can
				// carry what the function handles (HandleGet withholds the code
				// and env var values below developer).
				r.With(tenant.RequireMinRole("viewer")).Get("/", functions.HandleList(fnSvc))
				r.With(tenant.RequireMinRole("developer")).Post("/", functions.HandleCreate(fnSvc, limitsSvc))
				r.With(tenant.RequireMinRole("viewer")).Get("/{name}", functions.HandleGet(fnSvc))
				r.With(tenant.RequireMinRole("developer")).Put("/{name}", functions.HandleUpdate(fnSvc))
				r.With(tenant.RequireMinRole("developer")).Delete("/{name}", functions.HandleDelete(fnSvc))
				r.With(tenant.RequireMinRole("developer")).Get("/{name}/logs", functions.HandleLogs(fnSvc))
				r.With(tenant.RequireMinRole("viewer")).Get("/{name}/triggers", functions.HandleListTriggers(fnSvc, fnTrigSvc))
				r.With(tenant.RequireMinRole("developer")).Post("/{name}/triggers", functions.HandleCreateTrigger(fnSvc, fnTrigSvc))
				r.With(tenant.RequireMinRole("developer")).Delete("/{name}/triggers/{triggerId}", functions.HandleDeleteTrigger(fnTrigSvc))
				r.With(tenant.RequireMinRole("developer")).Get("/{name}/versions", functions.HandleListVersions(fnSvc))
				r.With(tenant.RequireMinRole("developer")).Post("/{name}/rollback", functions.HandleRollback(fnSvc))
				r.With(tenant.RequireMinRole("viewer")).Get("/{name}/metrics", functions.HandleMetrics(fnSvc))
				// Console Test (#712): invoke through the public invoke path
				// (runner, HMAC, limits, Team routing); developer+, audited.
				r.With(tenant.RequireMinRole("developer"), tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver)).Post("/{name}/test", functions.HandleTestInvoke(pool, fnSvc, fnRunners, fnSigner))
			})

			// Console end-user management — platform-authenticated.
			// End-user admin is a "settings"-shaped capability (closes #50).
			r.Route("/users", func(r chi.Router) {
				r.Use(tenant.RequireMinRole("admin"))
				r.Use(tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver))
				r.Mount("/", enduser.PlatformRoutes(pool, enduserPoolResolver, limiter, catalogPool))
			})

			// Console storage proxy — platform-authenticated access to project storage.
			// Reads → viewer; uploads/deletes → developer (closes #50).
			// We bypass storageHandler.Routes() here so each method gets
			// its own gate; the SDK mount keeps using Routes() unchanged.
			//
			// The QueryEngine + tenantPool BOTH use `developerPool` (not
			// gateway `pool`), symmetric with the /data route below.
			// PlatformStorageContext sets `WithDeveloperRole` which
			// triggers `SET LOCAL ROLE eurobase_migrator` on every tx;
			// the gateway role has no membership in migrator so that
			// statement fails 42501, which surfaces as
			// `assertObjectVisible → 404 "not found"` on every console
			// download/delete. Only the developer role (member of
			// migrator with INHERIT — per CLAUDE.md) can execute the
			// role change. Kept the retention + hold resolvers on `pool`
			// because they only read `public.*` metadata which any role
			// can see.
			if s3Client != nil {
				r.Route("/storage", func(r chi.Router) {
					r.Use(tenant.PlatformStorageContext(pool, developerPool, tenantPoolResolver))
					// Console storage: route metadata reads/writes to
					// the dedicated instance for Team-tier. The inner
					// QueryEngine gets the same resolver so ownership
					// checks (assertObjectVisible) also route.
					storageHandler := storage.NewStorageHandler(s3Client, developerPool, query.NewQueryEngine(developerPool).WithPoolResolver(query.TenantPoolFromContext)).
						WithRetentionResolver(compliance.NewStorageRetentionService(pool)).
						WithHoldChecker(compliance.NewHoldService(pool)).
						WithPoolResolver(func(ctx context.Context, _ string) *pgxpool.Pool { return query.TenantPoolFromContext(ctx) })
					r.With(tenant.RequireMinRole("developer")).Post("/upload", storageHandler.UploadFile)
					r.With(tenant.RequireMinRole("developer")).Post("/signed-url", storageHandler.GenerateSignedURL)
					// Imports from another service (CLI: import supabase storage).
					r.With(tenant.RequireMinRole("developer")).Post("/import", storageHandler.ImportObjects)
					r.With(tenant.RequireMinRole("developer")).Post("/import/complete", storageHandler.CompleteImport)
					r.With(tenant.RequireMinRole("viewer")).Get("/", storageHandler.ListFiles)
					r.With(tenant.RequireMinRole("viewer")).Get("/*", storageHandler.DownloadFile)
					r.With(tenant.RequireMinRole("viewer")).Head("/*", storageHandler.DownloadFile)
					r.With(tenant.RequireMinRole("developer")).Delete("/*", storageHandler.DeleteFile)
				})
			}

			// Console data proxy — platform-authenticated access to project data.
			// Note: {id} here shadows the outer {id} (project ID) which is fine —
			// PlatformTenantContext already resolved the project in middleware.
			//
			// Uses the developer pool: PlatformTenantContext sets the
			// developer-role flag, and the engine elevates each tx to
			// eurobase_migrator so DDL/REFERENCES against migrator-owned
			// tables work for the authenticated developer. The membership
			// check in the middleware (ResolveRole, line 64 of
			// internal/tenant/context.go) still uses the gateway pool —
			// that's a public.* read.
			// Shared storage folders (#697): which key prefixes every
			// signed-in end user ('authenticated') or anyone with the
			// public key ('public') may read. Rules live in the tenant
			// schema (dedicated DB for Team) → PlatformTenantContext +
			// the pool on the request.
			r.Route("/storage-sharing", func(r chi.Router) {
				r.Use(tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver))
				r.With(tenant.RequireMinRole("viewer")).Mount("/", storage.SharedPrefixRoutes(
					query.NewQueryEngine(developerPool).WithPoolResolver(query.TenantPoolFromContext),
					tenant.RequireMinRole("developer")))
			})

			r.Route("/data", func(r chi.Router) {
				r.Use(tenant.PlatformTenantContext(pool, developerPool, tenantPoolResolver))

				// Team-tier (#678): route to the dedicated owner pool that
				// PlatformTenantContext put on the request (it refuses
				// with 503 when a Team project's pool can't be opened,
				// so a nil here means "not a Team project" — never "fall
				// back to shared").
				queryEngine := query.NewQueryEngine(developerPool).WithPoolResolver(query.TenantPoolFromContext)
				// Step 6d: run shared-cluster console/MCP SQL as the tenant's
				// `_ddl` login when configured (nil → migrator path).
				if ddlLogin != nil {
					queryEngine = queryEngine.WithDDLLogin(ddlLogin)
				}
				publisher := realtime.NewEventPublisher(nil, hub)

				// Reads → viewer; mutations + SQL exec → developer
				// (closes #50). HandlePlatformSQL{,Transaction} can run
				// arbitrary SQL including DDL, so they belong in the
				// "Edit data, schema, functions" row.
				r.With(tenant.RequireMinRole("developer"), query.WarningsMiddleware).Post("/sql", query.HandlePlatformSQL(queryEngine))
				r.With(tenant.RequireMinRole("developer"), query.WarningsMiddleware).Post("/sql/transaction", query.HandlePlatformSQLTransaction(queryEngine))
				r.With(tenant.RequireMinRole("viewer")).Get("/{table}", query.HandleTableGet(queryEngine))
				r.With(tenant.RequireMinRole("viewer")).Get("/{table}/{id}", query.HandleTableGetByID(queryEngine))
				r.With(tenant.RequireMinRole("developer")).Post("/{table}", query.HandleTableInsert(queryEngine, publisher))
				r.With(tenant.RequireMinRole("developer")).Post("/{table}/bulk-delete", query.HandleTableBulkDelete(queryEngine, publisher))
				r.With(tenant.RequireMinRole("developer")).Patch("/{table}/{id}", query.HandleTableUpdate(queryEngine, publisher))
				r.With(tenant.RequireMinRole("developer")).Delete("/{table}/{id}", query.HandleTableDelete(queryEngine, publisher))
			})
		})
	})

	// ── Tenant management routes (platform-authenticated) ──
	r.Route("/v1/tenants", func(r chi.Router) {
		if isDev {
			slog.Warn("DEV MODE ENABLED — auth middleware bypassed with test user")
			r.Use(devAuthMiddleware)
		} else {
			r.Use(platformAuth.Handler)
		}
		// Inject audit service + actor identity so tenant CRUD handlers can log.
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := audit.WithContext(r.Context(), auditSvc)
				if claims, ok := auth.ClaimsFromContext(r.Context()); ok && claims != nil {
					ctx = audit.WithActor(ctx, claims.Subject, claims.Email)
					ctx = audit.WithActorToken(ctx, claims.PATID)
				}
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		})

		r.Post("/", tenant.HandleCreateProject(pool, tenantSvc, limitsSvc))
		r.Get("/", tenant.HandleListProjects(pool, tenantSvc))
		// UpdateProject may write OAuth client_secrets to the vault
		// (auth_config → UpdateAuthConfig → secrets.SetRaw).
		// PlatformTenantContext stashes the dedicated owner pool
		// so VaultService.tenantPool routes to the dedicated
		// instance for Team-tier — otherwise Team-tier admins
		// configuring OAuth get 500 on save.
		// ForSettings: an unavailable dedicated DB doesn't lock the
		// owner out of platform-table settings; the vault write refuses
		// on its own (503) rather than touching the shared cluster.
		r.With(upgradeFreezeMiddleware(developerPool), tenant.PlatformTenantContextForSettings(pool, developerPool, tenantPoolResolver)).Patch("/{id}", tenant.HandleUpdateProject(pool, tenantSvc))
		// PATCH /{id}/org attaches/detaches a project to/from an org.
		// Kept as a separate route from PATCH /{id} because the shape
		// + auth check (owner + org membership) is entirely different
		// from the auth_config flow.
		r.With(auth.RequireConsoleSession, tenant.StashCallerRole(developerPool, pool), tenant.RefuseSuspendedProject(pool)).Patch("/{id}/org", tenant.HandleSetProjectOrg(pool, tenantSvc))
		// Deleting a project is owner / org-admin only; a project-scoped
		// token never may (defence in depth: ScopedTokenAllowed already
		// refuses it). Legacy tokens still can (the CLI deletes projects).
		r.With(auth.RefuseScopedTokens, tenant.StashCallerRole(developerPool, pool), tenant.RefuseSuspendedProject(pool)).Delete("/{id}", tenant.HandleDeleteProject(pool, tenantSvc))
	})

	// ── WebSocket realtime route ──
	// Closes #62. Authorize takes (token, project_id) and supports both
	// platform JWTs (verified via platformAuth + project_members
	// membership check) and end-user JWTs (verified against the
	// project's own jwt_secret). Returns the project's plan so the hub
	// can enforce per-project connection limits.
	if hub != nil {
		var authorize realtime.Authorize
		if !isDev {
			// The runtime pool, as for SDK traffic (never the owner pool).
			var tenantPoolFor func(context.Context, string) (*pgxpool.Pool, error)
			if enableSDKRouting && poolCache != nil {
				tenantPoolFor = poolCache.Get
			}
			authorize = buildRealtimeAuthorize(pool, developerPool, platformAuth,
				newRealtimeBanCheck(endUserAuthSvc, tenantPoolFor))
			if limitsSvc != nil {
				authorize = withRealtimeConnectionLimit(authorize, limitsSvc)
			}
		}
		wsHandler := realtime.HandleWebSocket(hub, authorize, BuildOriginChecker(allowedOrigins), isDev)
		// MaintenanceModeMiddleware intentionally not applied here.
		// WebSocket is long-lived, so a mid-connection 503 is
		// meaningless — the hub needs a distinct freeze signal
		// (kick open connections + refuse new). Follow-up PR.
		r.Get("/v1/realtime", wsHandler)
	} else {
		slog.Warn("realtime hub not configured, websocket route disabled")
	}

	// ── SDK routes (API key authenticated) ──
	releaseSvc := meta.NewService()
	r.Route("/v1", func(r chi.Router) {
		// Personal-data access logging (Tier-1 GDPR #4). Stash the recorder and
		// the resolved client IP in the request context so the db/storage/auth
		// handlers below can record reads/exports/downloads without new
		// constructor params. Runs before the auth middleware (which only
		// populate project/end-user context) — both values here are available
		// immediately; handlers read project/user from context at record time.
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := audit.WithAccessRecorder(r.Context(), accessRecorder)
				// #420 review 🟢: route audit through the hardened
				// trusted-hop extractor with platform defaults (trust
				// XFF, expect the single trusted nginx-ingress hop
				// per nginx-ingress-config.yaml). Otherwise
				// audit-logged client IPs are forgeable via
				// `X-Forwarded-For: 1.2.3.4` on forwarded requests —
				// not an enforcement vuln but bad enough that an
				// audit IP cited in an incident might not be the
				// real actor's IP. This middleware runs before the
				// project-context middleware, so we can't consult
				// per-project trust_proxy / hops overrides; the
				// platform default matches the actual prod chain.
				ctx = audit.WithClientIP(ctx, ratelimit.ClientIPForProject(r, true, 1))
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		})

		// OAuth callbacks — no API key needed; project resolved via subdomain.
		// These must be outside the apiKeyMw group because the OAuth provider
		// redirects back without forwarding the apikey query parameter.
		//
		// sdkTenantPoolMw is where the vault routing happens for
		// this path: HandleOAuthCallback → SignInWithOAuth →
		// GetOAuthClientSecret → vaultSvc.GetRaw → tenantPool.
		// Without it the code→token exchange 42P01s on shared for
		// every Team-tier project. Requires the subdomain
		// middleware's LEFT JOIN of project_databases (added in
		// subdomain_middleware.go same-PR); otherwise pc.HasDedicatedDB
		// stays false and the middleware no-ops.
		r.With(MaintenanceModeMiddleware, sdkTenantPoolMw, locale.Middleware).Get("/auth/oauth/{provider}/callback", enduser.HandleOAuthCallback(endUserAuthSvc))
		r.With(MaintenanceModeMiddleware, sdkTenantPoolMw, locale.Middleware).Post("/auth/oauth/{provider}/callback", enduser.HandleOAuthCallback(endUserAuthSvc)) // Apple form_post

		// #809: the project's public key for verifying ES256 end-user
		// tokens locally. Public, no API key; the project comes from the
		// subdomain. No database access beyond the subdomain lookup.
		r.Get(strings.TrimPrefix(auth.EndUserJWKSPath, "/v1"), auth.HandleEndUserJWKS)

		// Latest released SDK and CLI versions, for the console, the
		// marketing site and the CLI's update notice. Public, no API key,
		// any origin; the gateway reads them from npm / GitHub and caches.
		r.Get(strings.TrimPrefix(PublicAnyOriginPath, "/v1"), meta.HandleReleases(releaseSvc))

		// Auth endpoints (only need API key, no end-user JWT).
		// sdkTenantPoolMw stashes the runtime pool for Team-tier
		// projects so the OAuth signin path's GetOAuthClientSecret
		// (via endUserAuthSvc.SetOAuthSecretLookup) → tenantSvc.
		// GetOAuthClientSecret → vaultSvc.GetRaw resolves against
		// the dedicated instance's vault_secrets. Without this,
		// OAuth login is broken for Team-tier end users.
		r.Route("/auth", func(r chi.Router) {
			r.Use(apiKeyMw.Handler)
			r.Use(MaintenanceModeMiddleware) // before the pool: maintenance answers first
			r.Use(sdkTenantPoolMw)
			r.Use(locale.Middleware) // Accept-Language for the auth emails' language
			r.Post("/signup", enduser.HandleSignUp(endUserAuthSvc, limiter))
			r.Post("/signin", enduser.HandleSignIn(endUserAuthSvc, limiter))
			r.Post("/refresh", enduser.HandleRefresh(endUserAuthSvc, limiter))
			r.Post("/signout", enduser.HandleSignOut(endUserAuthSvc))
			r.Post("/forgot-password", enduser.HandleForgotPassword(endUserAuthSvc, limiter))
			r.Post("/reset-password", enduser.HandleResetPassword(endUserAuthSvc, limiter))
			r.Post("/verify-email", enduser.HandleVerifyEmail(endUserAuthSvc, limiter))
			r.Post("/resend-verification", enduser.HandleResendVerification(endUserAuthSvc, limiter))
			r.Post("/request-magic-link", enduser.HandleRequestMagicLink(endUserAuthSvc, limiter))
			r.Post("/signin-magic-link", enduser.HandleSignInWithMagicLink(endUserAuthSvc, limiter))
			r.Get("/oauth/{provider}", enduser.HandleOAuthRedirect(endUserAuthSvc))
			r.Post("/phone/send-otp", enduser.HandleSendPhoneOTP(endUserAuthSvc, limiter))
			r.Post("/phone/verify", enduser.HandleVerifyPhoneOTP(endUserAuthSvc, limiter))

			// #630: passkey sign-in (public key only; discoverable login
			// keyed to the project's own JWT secret). Rate-limited per
			// project+IP like the other public auth endpoints.
			r.Post("/passkey/login/begin", enduser.HandlePasskeyLoginBegin(endUserAuthSvc, limiter))
			r.Post("/passkey/login/finish", enduser.HandlePasskeyLoginFinish(endUserAuthSvc, limiter))

			// User admin API for the developer's server (secret key only;
			// enduser.AdminRoutes refuses any other key with 403). Same
			// handlers as the console's /users; the project comes from the
			// API key, a Team project's pool from sdkTenantPoolMw above (or
			// 503). Rate-limited like /v1/db, audited with the key as actor.
			r.Route("/admin/users", func(r chi.Router) {
				r.Use(enduser.RequireSecretKey)
				if limiter != nil {
					var planRPS ratelimit.PlanRPS
					if limitsSvc != nil {
						planRPS = func(ctx context.Context, plan string) (int, error) {
							l, err := limitsSvc.GetLimits(ctx, plan)
							if err != nil {
								return 0, err
							}
							return l.RateLimitRPS, nil
						}
					}
					r.Use(ratelimit.RateLimitMiddleware(limiter, planRPS))
				}
				r.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						next.ServeHTTP(w, r.WithContext(audit.WithContext(r.Context(), auditSvc)))
					})
				})
				r.Mount("/", enduser.AdminRoutes(pool, limiter))
			})

			// GET /v1/auth/user requires end-user JWT.
			r.Group(func(r chi.Router) {
				r.Use(endUserMw.Handler)
				r.Get("/user", enduser.HandleGetUser(endUserAuthSvc))
				// #808: change the password while signed in (current + new).
				r.Post("/user/password", enduser.HandleChangePassword(endUserAuthSvc, limiter))
				// #630: passkey management — a valid end-user access token
				// (short-lived) gates enrol/list/delete, so a stolen
				// long-lived session can't silently enrol an attacker key.
				r.Post("/passkey/register/begin", enduser.HandlePasskeyRegisterBegin(endUserAuthSvc))
				r.Post("/passkey/register/finish", enduser.HandlePasskeyRegisterFinish(endUserAuthSvc))
				r.Get("/passkey", enduser.HandleListPasskeys(endUserAuthSvc))
				r.Delete("/passkey/{id}", enduser.HandleDeletePasskey(endUserAuthSvc))
				// DSAR self-serve: end-user exports their own data.
				r.Post("/me/export", compliance.HandleSelfServeExport(pool, s3Client, auditSvc))
				r.Get("/me/export/{exportId}", compliance.HandleSelfServeExportStatus(pool, s3Client, auditSvc))
			})
		})

		// Data API routes (API key + optional end-user JWT).
		r.Route("/db", func(r chi.Router) {
			if isDev {
				r.Use(devAuthMiddleware)
				r.Use(tenant.TenantContextMiddleware(pool))
			} else {
				r.Use(apiKeyMw.Handler)
				r.Use(MaintenanceModeMiddleware)
				r.Use(tenant.TenantContextFromProject())
				// #680: a Team project gets its runtime pool or 503 — also
				// with routing off, where the engine's resolver would
				// otherwise fall back to the shared cluster.
				r.Use(sdkTenantPoolMw)
				// After sdkTenantPoolMw so the end-user ban recheck targets
				// the project's real database (the dedicated pool for a Team
				// project); before it, the check would skip for Team.
				// TenantContextFromProject carries no end-user identity, so
				// moving this last is safe for RLS.
				r.Use(endUserMw.Handler)
			}

			// Rate limiting.
			if limiter != nil {
				var planRPS ratelimit.PlanRPS
				if limitsSvc != nil {
					planRPS = func(ctx context.Context, plan string) (int, error) {
						l, err := limitsSvc.GetLimits(ctx, plan)
						if err != nil {
							return 0, err
						}
						return l.RateLimitRPS, nil
					}
				}
				r.Use(ratelimit.RateLimitMiddleware(limiter, planRPS))
			}

			// SDK runtime engine — routes tenant queries to the
			// dedicated pool when the API key resolves to a Team+
			// project with HasDedicatedDB=true (Team-tier M2.5).
			queryEngine := query.NewQueryEngine(pool).WithPoolResolver(poolResolver).WithCatalogPool(sdkCatalogPool)
			// Customer SQL (/sql, /rpc) runs on the project's own
			// `<schema>_func` login when configured — the step-4 security
			// remediation. Typed REST (/{table}) and SDK DDL keep their
			// current pools (moved in later steps). nil / not-configured /
			// flag-off → the SDK paths stay on the pool, unchanged.
			if sdkLogin != nil && sdkLogin.Configured() {
				queryEngine = queryEngine.WithTenantLogin(sdkTenantLogin{resolver: sdkLogin})
			}
			publisher := realtime.NewEventPublisher(nil, hub)

			r.Post("/sql", query.HandleSQL(queryEngine))
			r.Mount("/rpc", query.HandleRPC(queryEngine))

			// Tenant-scoped DDL via SDK. Must be mounted BEFORE the /{table}
			// wildcard routes so chi resolves /schema/tables to the DDL
			// handlers, not HandleTableGet. Requires a secret key (eb_sk_*)
			// since DDL is destructive. The handlers inside HandleDDL expect
			// chi URL param "id" to be the project ID — sdkDDLAdapter injects
			// it from the API-key-authenticated ProjectContext.
			//
			// Routed through developerPool (not the runtime gateway pool) +
			// the developer-role flag so all SDK DDL elevates to
			// eurobase_migrator inside its tx, producing migrator-owned
			// tables identical to the platform/MCP DDL path. Without this,
			// SDK-created tables are gateway-owned and cannot be ALTER/DROP'd
			// from the platform path (and vice versa). See issues #40/#41/#42.
			r.Route("/schema/tables", func(r chi.Router) {
				r.Use(requireSecretKeyForDDL)
				r.Use(sdkDDLAdapter(ownerPoolFor, enableSDKRouting))
				r.Use(attachDDLLogin(ddlLogin))
				r.Mount("/", query.HandleDDL(developerPool))
			})

			r.Get("/{table}", query.HandleTableGet(queryEngine))
			r.Get("/{table}/{id}", query.HandleTableGetByID(queryEngine))
			r.Post("/{table}", query.HandleTableInsert(queryEngine, publisher))
			r.Post("/{table}/bulk-delete", query.HandleTableBulkDelete(queryEngine, publisher))
			r.Patch("/{table}/{id}", query.HandleTableUpdate(queryEngine, publisher))
			r.Delete("/{table}/{id}", query.HandleTableDelete(queryEngine, publisher))
		})

		// Storage routes (API key + optional end-user JWT).
		if s3Client != nil {
			r.Route("/storage", func(r chi.Router) {
				if isDev {
					r.Use(devAuthMiddleware)
				} else {
					r.Use(apiKeyMw.Handler)
					r.Use(MaintenanceModeMiddleware)
					// Key type and schema on the query context, as on /v1/db:
					// a secret key is the service role here too (RLS and the
					// handler's service-caller checks read it from there).
					r.Use(tenant.TenantContextFromProject())
				}

				// SDK storage — same routing story as SDK SQL: tenant
				// metadata lookups go to the dedicated instance when the
				// project has one (M2.5). Legal-Team projects get a
				// retention resolver so per-prefix WORM policies apply
				// to SDK uploads too (not just console uploads), plus a
				// hold checker so post-upload retention_holds refuse
				// SDK deletes with 409 object_locked.
				// #680: storage_objects metadata goes to the runtime pool
				// sdkTenantPoolMw put on the request (503 if a Team
				// project has none), as the engine's resolver does.
				r.Use(sdkTenantPoolMw)
				// End-user ban recheck after sdkTenantPoolMw so it targets
				// the project's real database (the dedicated pool for Team).
				if !isDev {
					r.Use(endUserMw.Handler)
				}
				storageHandler := storage.NewStorageHandler(s3Client, pool, query.NewQueryEngine(pool).WithPoolResolver(query.TenantPoolFromContext).WithCatalogPool(sdkCatalogPool)).
					WithRetentionResolver(compliance.NewStorageRetentionService(pool)).
					WithHoldChecker(compliance.NewHoldService(pool)).
					WithPoolResolver(func(ctx context.Context, _ string) *pgxpool.Pool { return query.TenantPoolFromContext(ctx) })
				r.Mount("/", storageHandler.Routes())
			})
		} else {
			slog.Warn("s3 client not configured, storage routes disabled")
		}

		// Vault routes (API key authenticated, secret key only).
		// sdkTenantPoolMw stashes the runtime pool for Team-tier so
		// VaultService.tenantPool routes to the dedicated instance —
		// post-PR-A #378 vault_secrets doesn't exist on shared for
		// Team-tier.
		if vaultSvc != nil && vaultSvc.Configured() {
			r.Route("/vault", func(r chi.Router) {
				r.Use(apiKeyMw.Handler)
				r.Use(MaintenanceModeMiddleware) // before the pool: maintenance answers first
				r.Use(sdkTenantPoolMw)
				r.Get("/", vault.HandleSDKList(vaultSvc))
				r.Get("/{name}", vault.HandleSDKGet(vaultSvc))
				r.Post("/", vault.HandleSDKSet(vaultSvc, pool))
				r.Delete("/{name}", vault.HandleSDKDelete(vaultSvc))
			})
		}

		// Edge Functions invocation (API key + optional end-user JWT).
		sdkFnSvc := functions.NewService(pool, vaultSvc)
		r.Route("/functions", func(r chi.Router) {
			r.Use(apiKeyMw.Handler)
			r.Use(MaintenanceModeMiddleware)
			r.Use(endUserMw.Handler)
			r.HandleFunc("/{name}", functions.HandleInvoke(pool, sdkFnSvc, fnRunners, fnSigner))
		})

		// Schedules — SDK control-plane for cron jobs. Closes #112.
		// Service-key only: editing schedules is destructive (writes to
		// cron_jobs) and public keys live in client code.
		r.Route("/schedules", func(r chi.Router) {
			r.Use(apiKeyMw.Handler)
			r.Use(MaintenanceModeMiddleware)
			r.Use(requireSecretKeyForSchedules)
			sdkCronSvc := cron.NewCronService(pool)
			r.Mount("/", cron.SDKRoutes(sdkCronSvc))
		})
	})

	return r
}

// projectMembershipMiddleware verifies the authenticated user is a member of
// the project identified by the {id} URL parameter. Returns 404 if not.
//
// developerPool is threaded through so this middleware — which
// guards the entire /platform/projects/{id} group — enforces
// organizations.sso_required (migration 000121) for every route
// underneath. The per-route wrappers PlatformTenantContext /
// PlatformStorageContext still call the same helper (defence in
// depth for the six routes that mount them independently), but the
// group-level call here is what actually covers the connection /
// members / DDL / storage / everything-else routes reviewer
// enumerated in the round-2 audit.
func projectMembershipMiddleware(pool, developerPool *pgxpool.Pool, isDev bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// In dev mode, skip membership check (dev user may not have real membership).
			if isDev {
				next.ServeHTTP(w, r)
				return
			}

			claims, ok := auth.ClaimsFromContext(r.Context())
			if !ok || claims == nil {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}

			projectID := chi.URLParam(r, "id")
			if projectID == "" {
				http.Error(w, `{"error":"missing project id"}`, http.StatusBadRequest)
				return
			}

			// Access via any path — direct project_members OR
			// projects.owner_id OR org_members on projects.org_id.
			// Uses the developer pool because org_members is
			// REVOKE-ALL from eurobase_gateway (migration 000114).
			// Fixes #612: this middleware guards the entire
			// /platform/projects/{id} group, so its ResolveRole-only
			// check was the primary source of "org member sees the
			// project but 404s on click".
			role, err := tenant.CallerProjectRole(r.Context(), developerPool, pool, claims, projectID)
			if err != nil || role == "" {
				http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
				return
			}

			// SSO enforcement (migration 000121). Placed AFTER the
			// membership 404 so a non-member can't distinguish "org
			// requires SSO" from "project doesn't exist" — both are
			// 404 to them. A member of an sso_required org whose
			// session isn't SSO-backed gets 403 with the machine-
			// readable code so the console can bounce.
			if err := tenant.EnforceOrgSSOForProject(r.Context(), developerPool, claims, projectID); err != nil {
				if errors.Is(err, tenant.ErrSSOSessionOutOfScope) {
					tenant.WriteSSOOutOfScope(w)
					return
				}
				if errors.Is(err, tenant.ErrSSORequiredForOrg) {
					tenant.WriteSSORequired(w, err, "this project's organization requires SSO sign-in")
					return
				}
				// ErrProjectNotFound here would only fire on a race
				// with delete between ResolveRole and this lookup;
				// same 404 either way.
				if errors.Is(err, tenant.ErrProjectNotFound) {
					http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
					return
				}
				slog.Error("project membership: sso enforcement", "error", err, "project_id", projectID, "user_id", claims.Subject)
				http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
				return
			}

			// A suspended project (Admin → Projects) answers nothing
			// on its console / MCP / CLI routes. After the membership
			// 404, so a non-member can't tell a suspended project from
			// a missing one.
			// Exception: a project whose subscription ended keeps its
			// connection details until it is deleted.
			if tenant.ProjectSuspended(r.Context(), pool, projectID) &&
				!tenant.SuspendedProjectRouteOpen(r.Context(), pool, projectID, r) {
				http.Error(w, tenant.ErrProjectSuspendedJSON, http.StatusForbidden)
				return
			}

			// While an upgrade copies the project to its own database
			// (#685), nothing may change it: a write to the shared copy
			// would be lost at cutover. Reads keep working.
			if !readOnlyMethod(r.Method) && upgradeFrozen(r.Context(), developerPool, projectID) {
				writeUpgradeFrozen(w)
				return
			}

			// Stash the resolved role on the context so per-route
			// middleware (tenant.RequireMinRole) can gate without a
			// second DB hit. Closes #50.
			next.ServeHTTP(w, r.WithContext(tenant.WithRole(r.Context(), role)))
		})
	}
}

// superadminMiddleware gates routes to platform superadmins only. The flag
// is read from the Claims set by platformAuth.Handler (which in turn gets
// it from the JWT issued at sign-in). For sensitive actions, the handler
// itself should re-verify from platform_users in case the flag was revoked
// after the token was issued.
func superadminMiddleware(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := auth.ClaimsFromContext(r.Context())
			if !ok || claims == nil {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			if !claims.IsSuperadmin {
				http.Error(w, `{"error":"superadmin only"}`, http.StatusForbidden)
				return
			}
			// Re-verify against the DB. A stolen token or stale flag shouldn't
			// grant platform-wide access — the per-request DB hit is cheap
			// compared to the blast radius.
			var stillSuper bool
			if err := pool.QueryRow(r.Context(),
				`SELECT COALESCE(is_superadmin, false) FROM platform_users WHERE id = $1`,
				claims.Subject,
			).Scan(&stillSuper); err != nil || !stillSuper {
				http.Error(w, `{"error":"superadmin only"}`, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// withDeveloperRole flags the request context for eurobase_migrator role
// elevation inside DDL transactions (see internal/query/engine.go
// applyDeveloperRole). Apply to platform-authenticated DDL routes that
// don't already go through tenant.PlatformTenantContext (which sets the
// same flag).
// attachDDLLogin puts the platform `_ddl` runner on the request context so
// runDDL routes schema DDL to the tenant's `_ddl` login (step 6d). Nil runner
// → no-op (ContextWithDDLLogin ignores nil), so the migrator path is kept.
func attachDDLLogin(r query.TenantLoginRunner) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(query.ContextWithDDLLogin(req.Context(), r)))
		})
	}
}

func withDeveloperRole(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(query.WithDeveloperRole(r.Context())))
	})
}

// requireSecretKeyForSchedules gates SDK `/v1/schedules` to secret API
// keys only. Schedules are control-plane state — they fire arbitrary
// edge-function invocations on a recurring cadence. Public keys live in
// client-side code and a leaked public key must not be able to install
// or remove a schedule.
func requireSecretKeyForSchedules(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pc, ok := auth.ProjectFromContext(r.Context())
		if !ok {
			http.Error(w, `{"error":"missing project context"}`, http.StatusUnauthorized)
			return
		}
		if pc.KeyType != "secret" {
			http.Error(w, `{"error":"managing schedules requires a secret API key (eb_sk_*)"}`, http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireSecretKeyForDDL gates SDK DDL routes to secret API keys only.
// Public keys (eb_pk_*) live in client-side code and must not be able to
// run destructive schema operations.
func requireSecretKeyForDDL(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pc, ok := auth.ProjectFromContext(r.Context())
		if !ok {
			http.Error(w, `{"error":"missing project context"}`, http.StatusUnauthorized)
			return
		}
		if pc.KeyType != "secret" {
			http.Error(w, `{"error":"schema DDL requires a secret API key (eb_sk_*)"}`, http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sdkDDLAdapter injects the authenticated ProjectContext.ProjectID as the
// chi URL param "id" that HandleDDL's handlers expect, and flags the
// request context for eurobase_migrator role elevation inside the DDL
// transactions (see internal/query/engine.go applyDeveloperRole).
//
// This lets the same handlers serve both the platform path
// (/platform/projects/{id}/schema/...) where {id} comes from the URL and
// the developer-role flag is set by tenant.PlatformTenantContext, and the
// SDK path (/v1/db/schema/...) where the project is resolved by the API
// key middleware and the dev-role flag is set here. Both paths therefore
// produce uniformly migrator-owned tables.
//
// Team-tier (#679): DDL for a project with a dedicated database runs there,
// on the owner pool (the dedicated-instance counterpart of the shared
// cluster's eurobase_migrator, as for console DDL) — or is refused with 503
// (routing off, no cipher, pool unavailable). Never the shared cluster.
func sdkDDLAdapter(ownerPoolFor func(context.Context, string) *pgxpool.Pool, routingEnabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pc, ok := auth.ProjectFromContext(r.Context())
			if !ok || pc.ProjectID == "" {
				http.Error(w, `{"error":"missing project context"}`, http.StatusUnauthorized)
				return
			}
			if rctx := chi.RouteContext(r.Context()); rctx != nil {
				rctx.URLParams.Add("id", pc.ProjectID)
			}
			ctx := query.WithDeveloperRole(r.Context())
			if pc.HasDedicatedDB {
				ctx = query.WithDedicatedDB(ctx)
				var p *pgxpool.Pool
				if routingEnabled && ownerPoolFor != nil {
					p = ownerPoolFor(ctx, pc.ProjectID)
				}
				if p == nil {
					slog.Error("SDK DDL refused: dedicated database unavailable (no shared fallback)",
						"project_id", pc.ProjectID, "routing_enabled", routingEnabled)
					http.Error(w, `{"error":"the project's dedicated database is not available right now"}`, http.StatusServiceUnavailable)
					return
				}
				ctx = query.ContextWithTenantPool(ctx, p)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// withRealtimeConnectionLimit adds the plan's realtime connection limit
// (plan_limits.ws_connections, cached per plan) to an authorized client.
// A failed lookup leaves it 0: the handler's built-in limit applies.
func withRealtimeConnectionLimit(authorize realtime.Authorize, limitsSvc *plans.LimitsService) realtime.Authorize {
	return func(ctx context.Context, token, requestedProjectID string) (realtime.AuthorizedClient, error) {
		ac, err := authorize(ctx, token, requestedProjectID)
		if err != nil || ac.Plan == "" {
			return ac, err
		}
		if l, lerr := limitsSvc.GetLimits(ctx, ac.Plan); lerr == nil {
			ac.ConnectionLimit = l.WSConnections
		}
		return ac, nil
	}
}

// buildRealtimeAuthorize returns a realtime.Authorize closure that
// validates the WebSocket token. Closes #62 (project routing) and
// extends per #108 to attach the per-row filter identity.
//
// Three token shapes are accepted:
//
//  1. **API key** (`eb_pk_…` / `eb_sk_…`) — resolved server-side to a
//     project. `?project_id=` may be omitted; if provided it must
//     match the apikey's project. `eb_sk_*` is treated as service-role
//     (sees every row); `eb_pk_*` is anonymous and receives no
//     rows (#860).
//  2. **Platform JWT** — validated against the platform secret,
//     subject is a platform user. Requires `?project_id=` and a
//     project_members row. Treated as service-role.
//  3. **End-user JWT** — validated against the project's own
//     jwt_secret. Requires `?project_id=` matching the JWT's claim.
//     The JWT's subject is threaded down as the realtime filter
//     identity so the hub only delivers rows where the owner column
//     matches.
//
// Returns ErrUnauthorized for a bad token, ErrForbidden for a valid
// token without access.
func buildRealtimeAuthorize(pool, developerPool *pgxpool.Pool, platformAuth *auth.PlatformAuthMiddleware, banned realtimeBanCheck) realtime.Authorize {
	return func(ctx context.Context, token, requestedProjectID string) (realtime.AuthorizedClient, error) {
		// 1. API key path — covers the SDK realtime use case.
		if strings.HasPrefix(token, "eb_pk_") || strings.HasPrefix(token, "eb_sk_") {
			pc, err := auth.ResolveAPIKey(ctx, pool, token)
			if err != nil {
				return realtime.AuthorizedClient{}, realtime.ErrUnauthorized
			}
			if requestedProjectID != "" && requestedProjectID != pc.ProjectID {
				return realtime.AuthorizedClient{}, realtime.ErrForbidden
			}
			return realtime.AuthorizedClient{
				ProjectID:  pc.ProjectID,
				Plan:       pc.Plan,
				Service:    pc.KeyType == "secret",
				APIKeyHash: auth.HashAPIKey(token),
			}, nil
		}

		// Beyond the apikey path a project_id is required: the JWT
		// alone doesn't unambiguously pick a project (platform users
		// can be in many projects; end-user JWTs name one explicitly
		// and we cross-check against the query param).
		if requestedProjectID == "" {
			return realtime.AuthorizedClient{}, realtime.ErrUnauthorized
		}

		// 2. Platform JWT path — subject is platform_users.id; require
		//    membership on the requested project. Platform users
		//    are admins for the project, so service=true (they see
		//    every row regardless of owner column).
		// Use ValidatePlatformJWT (not ValidateToken) so we get the
		// full Claims incl. LoginVia / SsoOrgID needed for
		// organizations.sso_required enforcement on the realtime
		// stream. Round-2 review flagged that the previous
		// ValidateToken path only returned the subject and left
		// realtime unenforced — a departed employee could still
		// subscribe to project events on an sso_required org.
		if platformClaims, err := platformAuth.ValidatePlatformJWT(token); err == nil && platformClaims != nil && platformClaims.Subject != "" {
			// Access via any path — direct project_members OR
			// projects.owner_id OR org_members on projects.org_id.
			// Uses developer pool for the org_members join (000114).
			// Fixes #612: without this, an org member's WebSocket
			// subscribe was ErrForbidden even though they saw the
			// project in their list.
			role, accessErr := tenant.CallerProjectRole(ctx, developerPool, pool, platformClaims, requestedProjectID)
			if accessErr != nil {
				return realtime.AuthorizedClient{}, fmt.Errorf("resolve access: %w", accessErr)
			}
			if role == "" {
				return realtime.AuthorizedClient{}, realtime.ErrForbidden
			}
			if err := tenant.EnforceOrgSSOForProject(ctx, developerPool, platformClaims, requestedProjectID); err != nil {
				if errors.Is(err, tenant.ErrSSOSessionOutOfScope) {
					return realtime.AuthorizedClient{}, realtime.ErrForbidden
				}
				if errors.Is(err, tenant.ErrSSORequiredForOrg) {
					return realtime.AuthorizedClient{}, realtime.ErrForbidden
				}
				return realtime.AuthorizedClient{}, fmt.Errorf("realtime sso enforcement: %w", err)
			}
			var plan string
			if err := pool.QueryRow(ctx,
				`SELECT COALESCE(plan, 'free') FROM projects WHERE id = $1 AND status = 'active'`,
				requestedProjectID,
			).Scan(&plan); err != nil {
				return realtime.AuthorizedClient{}, fmt.Errorf("load project plan: %w", err)
			}
			ac := realtime.AuthorizedClient{
				ProjectID: requestedProjectID,
				Plan:      plan,
				Service:   true,
			}
			// Same access as the console data API: below developer, no
			// internal-table channels.
			seesInternal := query.RoleSeesInternalTables(role)
			if !seesInternal {
				ac.DeniedTables = query.InternalTenantTables()
			}
			ac.Recheck = platformRealtimeRecheck(pool, developerPool, platformAuth, token, platformClaims.Subject, requestedProjectID, seesInternal)
			return ac, nil
		}

		// 3. End-user JWT — validated against the requested project's
		//    own jwt_secret. The JWT's project_id claim must match.
		var jwtSecret, plan string
		project := banProject{ID: requestedProjectID}
		err := pool.QueryRow(ctx,
			`SELECT p.jwt_secret, COALESCE(p.plan, 'free'), p.schema_name, `+liveDedicatedDBSQL+`
			   FROM projects p WHERE p.id = $1 AND p.status = 'active'`,
			requestedProjectID,
		).Scan(&jwtSecret, &plan, &project.Schema, &project.Dedicated)
		if err != nil {
			return realtime.AuthorizedClient{}, realtime.ErrUnauthorized
		}
		claims, err := auth.ValidateEndUserJWT(token, jwtSecret)
		if err != nil || claims == nil {
			return realtime.AuthorizedClient{}, realtime.ErrUnauthorized
		}
		if claims.ProjectID != "" && claims.ProjectID != requestedProjectID {
			return realtime.AuthorizedClient{}, realtime.ErrForbidden
		}
		// A suspended app user can't connect. Like the data plane, a
		// failed lookup lets the connection through (logged); the
		// re-checks look again.
		if banned != nil {
			isBanned, err := banned(ctx, project, claims.UserID)
			if err != nil {
				slog.Warn("realtime: app user suspension check failed; allowing", "error", err, "project_id", requestedProjectID)
			} else if isBanned {
				return realtime.AuthorizedClient{}, realtime.ErrForbidden
			}
		}
		return realtime.AuthorizedClient{
			ProjectID: requestedProjectID,
			Plan:      plan,
			EndUserID: claims.UserID,
			Recheck:   endUserRealtimeRecheck(pool, token, claims.UserID, requestedProjectID, banned),
		}, nil
	}
}

// platformRealtimeRecheck re-validates an open realtime connection made
// with a console session: the token hasn't expired, the account isn't
// suspended, it still has a role on the project and still sees the tables
// it saw when it connected,
// the org's SSO rule still admits it, and the project is active. false
// closes the connection; an error leaves it open until the next check.
// The superadmin passkey exception to an org's SSO rule is checked against
// the database and fails closed, so a database error there closes the
// connection (the client reconnects).
func platformRealtimeRecheck(pool, developerPool *pgxpool.Pool, platformAuth *auth.PlatformAuthMiddleware, token, subject, projectID string, seesInternal bool) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		claims, err := platformAuth.ValidatePlatformJWT(token)
		if err != nil || claims == nil || claims.Subject != subject {
			return false, nil
		}
		if developerPool != nil {
			var suspended bool
			err := developerPool.QueryRow(ctx,
				`SELECT suspended_at IS NOT NULL FROM platform_users WHERE id = $1`, subject,
			).Scan(&suspended)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && suspended) {
				return false, nil
			}
			if err != nil {
				return true, err
			}
		}
		role, err := tenant.CallerProjectRole(ctx, developerPool, pool, claims, projectID)
		if err != nil {
			return true, err
		}
		// A role that no longer sees the internal tables the connection
		// may be subscribed to ends it; a promotion doesn't.
		if role == "" || (seesInternal && !query.RoleSeesInternalTables(role)) {
			return false, nil
		}
		if err := tenant.EnforceOrgSSOForProject(ctx, developerPool, claims, projectID); err != nil {
			if errors.Is(err, tenant.ErrSSOSessionOutOfScope) || errors.Is(err, tenant.ErrSSORequiredForOrg) {
				return false, nil
			}
			return true, err
		}
		return projectActive(ctx, pool, projectID)
	}
}

// endUserRealtimeRecheck re-validates an open realtime connection made
// with an app user's token: the project is active, the token is still
// valid for it (not expired, signed with the project's current secret)
// and the app user isn't suspended.
func endUserRealtimeRecheck(pool *pgxpool.Pool, token, userID, projectID string, banned realtimeBanCheck) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		var jwtSecret string
		project := banProject{ID: projectID}
		err := pool.QueryRow(ctx,
			`SELECT p.jwt_secret, p.schema_name, `+liveDedicatedDBSQL+`
			   FROM projects p WHERE p.id = $1 AND p.status = 'active'`, projectID,
		).Scan(&jwtSecret, &project.Schema, &project.Dedicated)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return true, err
		}
		claims, err := auth.ValidateEndUserJWT(token, jwtSecret)
		if err != nil || claims == nil || claims.UserID != userID {
			return false, nil
		}
		if claims.ProjectID != "" && claims.ProjectID != projectID {
			return false, nil
		}
		if banned != nil {
			isBanned, err := banned(ctx, project, userID)
			if err != nil {
				// Not an error for the sweep: one project's unreachable
				// database mustn't count toward the sweep's failure limit
				// and stop the checks of every other connection. The next
				// sweep looks again.
				slog.Warn("realtime: app user suspension re-check failed; keeping the connection", "error", err, "project_id", projectID)
				return true, nil
			}
			if isBanned {
				return false, nil
			}
		}
		return true, nil
	}
}

// banProject is what the suspension check needs about a project, read
// with the connection's own project lookup.
type banProject struct {
	ID        string
	Schema    string
	Dedicated bool // a live project_databases row: data on its own database
}

// liveDedicatedDBSQL is true when project p has a live database of its own
// (the same rule as auth.ResolveAPIKey).
const liveDedicatedDBSQL = `EXISTS (SELECT 1 FROM project_databases pd
	                 WHERE pd.project_id = p.id
	                   AND pd.state IN ('provisioning','active','restoring')
	                   AND pd.deleted_at IS NULL)`

// realtimeBanCheckTimeout bounds one suspension check (an unreachable
// dedicated database would otherwise hold a connect or a re-check for the
// pool's connect timeout).
const realtimeBanCheckTimeout = 3 * time.Second

// realtimeBanCheck reports whether an app user is suspended (banned_at
// set) in a project.
type realtimeBanCheck func(ctx context.Context, project banProject, userID string) (bool, error)

// realtimeBanBackoff is how long a project whose suspension check failed
// is skipped. One project's unreachable database would otherwise cost a
// full realtimeBanCheckTimeout for each of its connections in every sweep
// and use up the sweep's deadline for all other projects. Shorter than the
// sweep interval, so the next sweep tries the project again.
const realtimeBanBackoff = 30 * time.Second

// errRealtimeBanCheckSkipped: the project's check failed moments ago.
var errRealtimeBanCheckSkipped = errors.New("suspension check skipped: an earlier check for this project failed")

// newRealtimeBanCheck builds the suspension check for realtime connections
// made with an app user's token. It asks the same IsBanned the data plane
// uses, on the project's own database: the shared cluster, or for a
// project with a database of its own that database's runtime pool
// (tenantPool), never the shared cluster's copy. Without tenantPool
// (routing off) such a project isn't checked, as on the data plane;
// the token's expiry still ends the connection. After a failed check the
// project is skipped for realtimeBanBackoff (callers keep the connection).
func newRealtimeBanCheck(svc *enduser.AuthService, tenantPool func(context.Context, string) (*pgxpool.Pool, error)) realtimeBanCheck {
	return banCheckWith(svc.IsBanned, tenantPool, time.Now)
}

func banCheckWith(
	isBanned func(ctx context.Context, schema, userID string) (bool, error),
	tenantPool func(context.Context, string) (*pgxpool.Pool, error),
	now func() time.Time,
) realtimeBanCheck {
	var mu sync.Mutex
	failedAt := map[string]time.Time{}
	return func(ctx context.Context, project banProject, userID string) (bool, error) {
		mu.Lock()
		t, recent := failedAt[project.ID]
		if recent && now().Sub(t) >= realtimeBanBackoff {
			delete(failedAt, project.ID)
			recent = false
		}
		mu.Unlock()
		if recent {
			return false, errRealtimeBanCheckSkipped
		}

		ctx, cancel := context.WithTimeout(ctx, realtimeBanCheckTimeout)
		defer cancel()
		banned, err := func() (bool, error) {
			if project.Dedicated {
				if tenantPool == nil {
					return false, nil
				}
				p, err := tenantPool(ctx, project.ID)
				if err != nil {
					return false, err
				}
				ctx = query.WithDedicatedDB(query.ContextWithTenantPool(ctx, p))
			}
			return isBanned(ctx, project.Schema, userID)
		}()
		if err != nil {
			mu.Lock()
			failedAt[project.ID] = now()
			mu.Unlock()
		}
		return banned, err
	}
}

// projectActive reports whether the project exists and is active.
func projectActive(ctx context.Context, pool *pgxpool.Pool, projectID string) (bool, error) {
	var active bool
	err := pool.QueryRow(ctx,
		`SELECT status = 'active' FROM projects WHERE id = $1`, projectID,
	).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	return active, nil
}

// devAuthMiddleware injects a test user for local development.
// An Authorization header must still be present (any value works), so that
// "no auth" requests are correctly rejected with 401.
// This middleware is wired only when DEV_MODE=true, which is fenced at
// startup against production hosts (cmd/gateway/main.go).
//
// Closes #60: subject/email come from env vars (DEV_AUTH_SUBJECT /
// DEV_AUTH_EMAIL) so the binary itself doesn't carry a hardcoded
// backdoor identity. Defaults are kept for ergonomic local dev.
const (
	defaultDevSubject = "00000000-0000-0000-0000-000000000001"
	defaultDevEmail   = "dev@eurobase.eu"
)

func devAuthMiddleware(next http.Handler) http.Handler {
	subject := os.Getenv("DEV_AUTH_SUBJECT")
	if subject == "" {
		subject = defaultDevSubject
	}
	email := os.Getenv("DEV_AUTH_EMAIL")
	if email == "" {
		email = defaultDevEmail
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			http.Error(w, `{"error":"missing authorization header"}`, http.StatusUnauthorized)
			return
		}
		ctx := auth.ContextWithClaims(r.Context(), &auth.Claims{
			Subject: subject,
			Email:   email,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// webhookTestAdapter bridges *export.Deliverer to
// compliance.TestDeliverer. Kept trivial so the compliance package
// doesn't need to import audit/export (the interface stays there so
// the concrete deliverer can move / change without touching the
// handler signature).
type webhookTestAdapter struct {
	d *export.Deliverer
}

func (a *webhookTestAdapter) PostEnvelope(ctx context.Context, endpoint string, secret []byte, body any) (int, error) {
	// Marshal here rather than in the deliverer — the test path
	// hands over an ad-hoc map[string]any (synthetic event), the
	// scheduled path hands over a typed *export.Envelope, and the
	// deliverer's PostEnvelope wants a typed *Envelope. Round-trip
	// through JSON keeps that boundary clean for the test path.
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	var env export.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0, err
	}
	res := a.d.PostEnvelope(ctx, endpoint, secret, &env)
	return res.StatusCode, res.Err
}

// syslogTestAdapter bridges *export.SyslogDeliverer to
// compliance.SyslogTestDeliverer. Parses the vault-stored PEM
// bundle into a tls.Certificate (kept out of compliance to avoid
// the crypto/tls import there) and dials once with a single
// synthetic event.
type syslogTestAdapter struct {
	d *export.SyslogDeliverer
}

func (a *syslogTestAdapter) SendTestEvent(ctx context.Context, endpoint string, pemBundle []byte, action string, projectID string) error {
	var cert *tls.Certificate
	if len(pemBundle) > 0 {
		c, err := loadTLSCertFromRouterPEM(pemBundle)
		if err != nil {
			return fmt.Errorf("parse client cert: %w", err)
		}
		cert = &c
	}
	events := []export.SyslogEvent{
		{
			ID:        "00000000-0000-0000-0000-000000000000",
			ProjectID: projectID,
			Action:    action,
			CreatedAt: time.Now().UTC().Truncate(time.Second),
			Seq:       0,
		},
	}
	_, err := a.d.DialAndSend(ctx, endpoint, cert, events)
	return err
}

// loadTLSCertFromRouterPEM mirrors the worker's PEM parser —
// duplicated (rather than exported from workers) because the
// worker package imports internal/gateway indirectly via chains
// we don't want to invert. Tiny function; keeping both copies
// in lockstep is cheaper than the import gymnastics.
func loadTLSCertFromRouterPEM(bundle []byte) (tls.Certificate, error) {
	var certPEM, keyPEM []byte
	rest := bundle
	for {
		block, remaining := pem.Decode(rest)
		if block == nil {
			break
		}
		switch block.Type {
		case "CERTIFICATE":
			certPEM = append(certPEM, pem.EncodeToMemory(block)...)
		case "PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY":
			keyPEM = pem.EncodeToMemory(block)
		}
		rest = remaining
	}
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return tls.Certificate{}, fmt.Errorf("bundle must contain both CERTIFICATE and PRIVATE KEY blocks")
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

// sdkCatalogMaxConns caps the SDK engine's catalog pool (part of the
// gateway's connection budget).
const sdkCatalogMaxConns = 4

// newSDKCatalogPool opens a small pool with the developer pool's login
// for the SDK engine's catalog lookups. These run only catalog queries (no
// tenant-defined code), so the pool needs no session reset on release.
// Without a separate developer pool (local dev) it returns the gateway
// pool, as before; if the pool can't be created, the developer pool.
func newSDKCatalogPool(pool, developerPool *pgxpool.Pool) *pgxpool.Pool {
	if developerPool == nil || developerPool == pool {
		return pool
	}
	cfg := developerPool.Config()
	cfg.MaxConns = sdkCatalogMaxConns
	cfg.MinConns = 0
	cfg.AfterRelease = nil
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		slog.Warn("SDK catalog pool: using the developer pool", "error", err)
		return developerPool
	}
	return p
}

// broadcastUnsubscribeURL builds an account's signed one-click
// unsubscribe link for product updates (category beta_updates), on the
// same base URL the worker uses for the onboarding series.
func broadcastUnsubscribeURL(signer *email.UnsubscribeSigner) tenant.UnsubscribeURLFunc {
	if signer == nil {
		return nil
	}
	base := strings.TrimRight(os.Getenv("GATEWAY_BASE_URL"), "/")
	if base == "" {
		base = "https://api.eurobase.app"
	}
	return func(userID string) string {
		return email.BuildUnsubscribeURL(signer, base, userID, "beta_updates")
	}
}

// serviceNoticeMailer keeps a nil *email.EmailService a nil interface,
// so the handler answers 503 instead of calling a nil service.
func serviceNoticeMailer(s *email.EmailService) tenant.ServiceNoticeEmailer {
	if s == nil {
		return nil
	}
	return s
}
