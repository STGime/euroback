package tenant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

// Project represents a provisioned tenant project.
type Project struct {
	ID         string          `json:"id"`
	OwnerID    string          `json:"owner_id"`
	Name       string          `json:"name"`
	Slug       string          `json:"slug"`
	SchemaName string          `json:"schema_name"`
	S3Bucket   string          `json:"s3_bucket"`
	Region     string          `json:"region"`
	Plan       string          `json:"plan"`
	Status     string          `json:"status"`
	APIURL     string          `json:"api_url"`
	AuthConfig json.RawMessage `json:"auth_config,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	// PublicKey and SecretKey are only populated on creation. The secret key
	// is shown only then; the public key is also listed later (api-keys).
	PublicKey string `json:"public_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
	// Phase B lifecycle columns (migration 000076). Nullable in JSON
	// so old clients don't break; console consults them to render the
	// paused-state banner + the grandfather-window countdown.
	State              string     `json:"state,omitempty"`
	LastActiveAt       *time.Time `json:"last_active_at,omitempty"`
	GrandfatheredUntil *time.Time `json:"grandfathered_until,omitempty"`
	// Billing legacy-Pro grace window (migration 000080, PR 5).
	// Set for existing beta-Pro projects at the moment
	// BILLING_ENABLED flips true; cleared when the user completes
	// checkout (PR 4 webhook activate) OR the downgrade sweep sets
	// the project to Free. The console consults this — combined
	// with plan='pro' — to render the "add a payment method"
	// modal for the 1% of beta users on Pro at billing-flip time.
	LegacyProGraceUntil *time.Time `json:"legacy_pro_grace_until,omitempty"`
	// Team-tier org ownership (migration 000114). Nullable; NULL
	// means the project is per-user-owned. When set, org_members of
	// this org can see the project through the additive access path.
	OrgID   *string `json:"org_id,omitempty"`
	OrgName *string `json:"org_name,omitempty"`
	// OwnerEmail is set in project listings only, and only for projects
	// the caller doesn't own, so the console can show whose project it
	// is. The caller can already see it under Settings → Members.
	OwnerEmail *string `json:"owner_email,omitempty"`
	// Why a project is suspended and what happens next, for the
	// console's banner: its paid subscription ended (deleted after
	// DataDeleteAfter, 000172) or its Team beta ran out (000159).
	SubscriptionEndedAt *time.Time `json:"subscription_ended_at,omitempty"`
	DataDeleteAfter     *time.Time `json:"data_delete_after,omitempty"`
	BetaEndsAt          *time.Time `json:"beta_ends_at,omitempty"`
	BetaExpiredAt       *time.Time `json:"beta_expired_at,omitempty"`
}

// SecretStore is the minimal interface the tenant package needs to persist
// OAuth client secrets. It matches vault.VaultService so we can wire the
// real vault in without a hard import.
type SecretStore interface {
	SetRaw(ctx context.Context, schemaName, name, value string) error
	GetRaw(ctx context.Context, schemaName, name string) (string, error)
	DeleteRaw(ctx context.Context, schemaName, name string) error
	HasRaw(ctx context.Context, schemaName, name string) (bool, error)
	Configured() bool
}

// BetaGrantRecorder is the subset of billing.Service that
// CreateProject needs to record a Team-tier closed-beta subscription
// (M2). Matched by *billing.Service.RecordBetaGrant. Optional — if
// nil, CreateProject just skips the subscription row and logs a
// warning; the project itself still provisions.
type BetaGrantRecorder interface {
	RecordBetaGrant(ctx context.Context, projectID, planCode string) (string, error)
}

// TenantService encapsulates database operations for tenant/project management.
type TenantService struct {
	pool        *pgxpool.Pool
	riverClient *river.Client[pgx.Tx]
	secrets     SecretStore
	betaGrants  BetaGrantRecorder
	// providerRegistry lets DeleteProject best-effort tear down
	// dedicated Scaleway instances synchronously (in addition to
	// hard-deleting the project_databases rows). Optional — when nil,
	// DeleteProject still succeeds by hard-deleting the rows, but a
	// leaked provider instance stays until manual ops cleanup.
	providerRegistry *dbprovider.Registry
	// developerPool is the platform-authenticated pool used for reads
	// on tables the gateway pool has no grants on — chiefly
	// public.organizations and public.org_members (migration 000114
	// REVOKEs both from eurobase_gateway; see CLAUDE.md convention).
	// Optional: when nil, org-attach paths that depend on org_members
	// visibility fall back to leaving projects.org_id NULL.
	developerPool *pgxpool.Pool
	// funcLogins gives a new project's `<schema>_func` role its login
	// right after provisioning, so its edge functions can reach the DB
	// immediately (stage B phase 1b — the runner has no shared-login
	// fallback any more). Optional; the worker's periodic pass catches
	// up within minutes when nil or when this call fails.
	funcLogins FuncLoginEnsurer
	// ddlLogins does the same for the `<schema>_ddl` role when its login
	// is persistent (DDL_PERSISTENT_LOGIN). Optional, like funcLogins.
	ddlLogins FuncLoginEnsurer
	// vaultCtx puts the project's vault database on ctx for reads made
	// outside a project-scoped request (project listings, org change,
	// settings responses) — a Team project's dedicated database, never
	// the shared cluster's copy (#689). Error = can't tell right now.
	// Nil = every project's vault is on the shared cluster (dev/tests).
	vaultCtx func(ctx context.Context, projectID string) (context.Context, error)
	// subscriptionCanceller cancels a project's billing subscription at
	// the START of DeleteProject. The subscriptions FK is ON DELETE
	// CASCADE, so deleting the project row drops the row holding the
	// Mollie subscription id — orphaning a live subscription (charges keep
	// running) with no handle left to cancel it. Fail-closed: DeleteProject
	// aborts if this errors, before anything is torn down. Optional
	// (dev/tests without billing); nil = skip.
	subscriptionCanceller func(ctx context.Context, projectID string) error

	// upgradeInProgress reports whether an upgrade onto a database of the
	// project's own is running; nil uses upgradeRunning. Tests replace it.
	upgradeInProgress func(ctx context.Context, projectID string) (bool, error)
	// bucketDeleter deletes a project's S3 bucket and its objects during
	// DeleteProject — deprovision_tenant drops the schema but not storage,
	// so without this a "permanent delete" leaves customer files in S3.
	// Best-effort (logged on failure, like the provider teardown); nil =
	// skip.
	bucketDeleter func(ctx context.Context, bucket string) error
}

// SetSubscriptionCanceller wires how DeleteProject cancels a project's
// billing subscription before dropping the project (so no further charges
// occur and the Mollie handle isn't lost to the FK cascade).
func (s *TenantService) SetSubscriptionCanceller(fn func(ctx context.Context, projectID string) error) {
	s.subscriptionCanceller = fn
}

// SetBucketDeleter wires how DeleteProject tears down a project's S3 bucket.
func (s *TenantService) SetBucketDeleter(fn func(ctx context.Context, bucket string) error) {
	s.bucketDeleter = fn
}

// SetVaultRouting sets how vault reads for a project outside its own
// request context find the project's database (#689).
func (s *TenantService) SetVaultRouting(fn func(ctx context.Context, projectID string) (context.Context, error)) {
	s.vaultCtx = fn
}

// FuncLoginEnsurer is satisfied by *tenantlogin.Ensurer.
type FuncLoginEnsurer interface {
	EnsureOne(ctx context.Context, schema string) error
}

// SetFuncLoginEnsurer wires the per-tenant function login setup.
func (s *TenantService) SetFuncLoginEnsurer(e FuncLoginEnsurer) {
	s.funcLogins = e
}

// SetDDLLoginEnsurer wires the per-tenant DDL login setup
// (*tenantlogin.DDLEnsurer; only with a persistent DDL login).
func (s *TenantService) SetDDLLoginEnsurer(e FuncLoginEnsurer) {
	s.ddlLogins = e
}

// NewTenantService creates a new TenantService backed by the given connection pool.
// The River client is used to enqueue async provisioning jobs.
func NewTenantService(pool *pgxpool.Pool) *TenantService {
	// Create a River client in insert-only mode (no workers — the worker process handles those).
	riverClient, err := river.NewClient(riverpgxv5.New(pool), &river.Config{})
	if err != nil {
		slog.Error("failed to create river client for tenant service", "error", err)
		// Continue without River — CreateProject will fall back to synchronous-only.
		return &TenantService{pool: pool}
	}

	return &TenantService{
		pool:        pool,
		riverClient: riverClient,
	}
}

// SetSecretStore wires an optional secret store (typically the vault service)
// into the tenant service. When set, OAuth client secrets from auth_config
// are routed through the store instead of being persisted to the
// projects.auth_config JSONB column.
func (s *TenantService) SetSecretStore(store SecretStore) {
	s.secrets = store
}

// SetProviderRegistry wires an optional dbprovider.Registry into the
// tenant service. When set, DeleteProject best-effort tears down any
// dedicated Scaleway instances tied to the project synchronously
// before hard-deleting the project_databases rows. Optional — when
// nil, DeleteProject still hard-deletes the rows (unblocking the
// projects.id FK), but a leaked provider instance stays for manual
// cleanup via the Scaleway console.
func (s *TenantService) SetProviderRegistry(reg *dbprovider.Registry) {
	s.providerRegistry = reg
}

// ErrOrgAttachForbidden is returned when the caller tries to attach
// a project to an org they are not an admin of. Handler maps to 403.
var ErrOrgAttachForbidden = errors.New("caller is not an admin of the target organization")

// CanDeleteProject reports whether the caller is authorised to delete
// the given project. Two paths grant permission:
//
//  1. Direct project owner (project_members.role='owner') — the
//     pre-org-plumbing model. Runs on the gateway pool.
//  2. Admin of the org the project belongs to (org_members.role='admin'
//     AND org_id = projects.org_id). Runs on the developer pool because
//     gateway has REVOKE-ALL on org tables (migration 000114). Skipped
//     when the project is personal (org_id NULL) or when the developer
//     pool isn't wired (dev / partial-config), matching the "owner-only"
//     pre-#593 shape as a safe fallback.
//
// Returns (false, nil) for "not authorised" — a distinct signal from
// "lookup failed." Callers translate the false → 403 in the handler.
//
// The org-sso_required check is applied by the calling handler via
// EnforceOrgSSOForProject before this method is reached; keeping it
// out of the authz path makes the two failure modes (auth vs. SSO)
// distinguishable in the handler for accurate error codes.
func (s *TenantService) CanDeleteProject(ctx context.Context, projectID, platformUserID string) (bool, error) {
	ok, err := OwnerOrOrgAdmin(ctx, s.developerPool, s.pool, platformUserID, projectID)
	if err != nil {
		return false, fmt.Errorf("check delete permission: %w", err)
	}
	return ok, nil
}

// ErrOrgAttachTargetGone is returned when SetProjectOrg / auto-attach
// try to point projects.org_id at an org that no longer exists — a
// race with DeleteOrg between the membership check and the write.
// Handler maps to 409 so clients can retry (with a fresh org lookup)
// rather than seeing a 500.
var ErrOrgAttachTargetGone = errors.New("target organization no longer exists")

// SetProjectOrg attaches a project to an org (orgID non-nil) or
// detaches it (orgID nil, "personal" state). Only the project's
// owner can move it. If orgID is set, the caller must also be a
// member of the target org — enforced via developerPool since
// migration 000114 REVOKEs org_members from the gateway pool.
//
// Returns ErrProjectNotFound if the project doesn't exist or isn't
// owned by the caller; ErrOrgAttachForbidden if the caller lacks
// membership in the target org.
func (s *TenantService) SetProjectOrg(ctx context.Context, projectID, platformUserID string, orgID *string) error {
	// Verify the caller owns the project. Using the gateway pool is
	// fine — projects.owner_id is grant-visible.
	var ownerID string
	err := s.pool.QueryRow(ctx,
		`SELECT owner_id::text FROM public.projects WHERE id = $1::uuid`,
		projectID,
	).Scan(&ownerID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("lookup project owner: %w", err)
	}
	if ownerID != platformUserID {
		// Same 404 shape as "doesn't exist" — don't leak existence to
		// non-owners.
		return ErrProjectNotFound
	}

	// If attaching, verify org membership via the developer pool.
	// Detach (orgID nil) needs no org lookup — the owner can always
	// remove their project from any org they moved it into.
	if orgID != nil {
		if s.developerPool == nil {
			// Dev / partial-config: refuse rather than silently no-op,
			// since a "attach" request that lands as personal would
			// surprise the caller.
			return fmt.Errorf("org attach unavailable: developer pool not configured")
		}
		var one int
		err := s.developerPool.QueryRow(ctx,
			`SELECT 1 FROM public.org_members
			 WHERE org_id = $1::uuid AND platform_user_id = $2::uuid`,
			*orgID, platformUserID,
		).Scan(&one)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrOrgAttachForbidden
			}
			return fmt.Errorf("check org membership: %w", err)
		}
	}

	// Apply. If a concurrent DeleteOrg between the membership check
	// above and this UPDATE removed the target org, the FK raises
	// 23503 (ON DELETE SET NULL only nulls existing children on
	// parent-delete; a fresh UPDATE pointing at a gone parent
	// errors). Surface as ErrOrgAttachTargetGone → 409 so the
	// client can retry with a fresh org list rather than seeing 500.
	if orgID != nil {
		_, err = s.pool.Exec(ctx,
			`UPDATE public.projects SET org_id = $1::uuid WHERE id = $2::uuid`,
			*orgID, projectID)
	} else {
		_, err = s.pool.Exec(ctx,
			`UPDATE public.projects SET org_id = NULL WHERE id = $1::uuid`,
			projectID)
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" &&
			pgErr.ConstraintName == "projects_org_id_fkey" {
			return ErrOrgAttachTargetGone
		}
		return fmt.Errorf("update project org_id: %w", err)
	}
	return nil
}

// SetDeveloperPool wires the platform-authenticated pool so paths
// that need to read org tables (public.organizations,
// public.org_members) can bypass the gateway pool's REVOKE-ALL from
// migration 000114. Chief users: CreateProject's org auto-attach,
// ListProjects's org-membership union, PATCH project's org-attach
// membership check. Optional in dev — when nil, project-org
// attachment is skipped and org-owned projects don't surface via
// ListProjects for members-only-via-org callers.
func (s *TenantService) SetDeveloperPool(devPool *pgxpool.Pool) {
	s.developerPool = devPool
}

// CreateProjectForBilling is the adapter that satisfies
// billing.ProjectCreator. Called from the billing webhook's
// new-project-first-payment branch after Mollie confirms payment
// (issue #406). Wraps CreateProject with a primitives-only
// signature so the billing package doesn't have to import
// tenant.CreateProjectRequest.
//
// orgID + orgIDExplicit thread the wizard's Owner picker choice
// through from the pending_projects row (#610). Three-state
// contract matches CreateProjectRequest exactly:
//   - orgIDExplicit=false, orgID=nil → auto-attach to caller's admin
//     org if any (pre-#610 behaviour).
//   - orgIDExplicit=true,  orgID=nil → force personal.
//   - orgIDExplicit=true,  orgID=<>  → attach to that org (server
//     re-verifies admin membership).
//
// Returns the newly-created project's ID string. The webhook uses
// it to insert the corresponding subscriptions + invoices rows in
// the same transaction as the project creation.
func (s *TenantService) CreateProjectForBilling(ctx context.Context, ownerID, email, name, slug, region, plan string, orgID *string, orgIDExplicit bool) (string, error) {
	proj, err := s.CreateProject(ctx, ownerID, email, CreateProjectRequest{
		Name:          name,
		Slug:          slug,
		Region:        region,
		Plan:          plan,
		OrgID:         orgID,
		OrgIDExplicit: orgIDExplicit,
		Paid:          true,
	})
	// Two mid-payment races that both contradict option A's "user
	// keeps their paid project; no lost money" promise unless we
	// retry as personal (#610 option A, #617 round-1 + round-2 fix):
	//
	//   * ErrOrgAttachForbidden — caller was admin of the target org
	//     at checkout-start time but got demoted before Mollie
	//     confirmed payment. Org still exists; explicit-attach branch
	//     of CreateProject re-checks admin membership and refuses.
	//   * ErrOrgAttachTargetGone — the target org was deleted in the
	//     millisecond window between the webhook's SELECT of
	//     pp.org_id and CreateProject's INSERT of the projects row.
	//     ON DELETE SET NULL on pending_projects.org_id closes the
	//     wider race (any deletion before the SELECT nulls the FK
	//     and personal-fallback fires in the webhook), but not this
	//     sub-second sliver — the SELECT already latched the UUID
	//     and the INSERT's own FK check raises 23503.
	//
	// Retry once as (nil, true) → force personal. The retry lands in
	// CreateProject's explicit-personal branch which does no org
	// lookup, so it cannot re-raise either error. Any other failure
	// still propagates to the webhook's refund path. The race column
	// (requested_org_id on pending_projects) carries the intended-
	// but-lost org id — a future console banner (adjacent to #609's
	// Owner UI) can walk the audit log and prompt re-attach.
	if errors.Is(err, ErrOrgAttachForbidden) || errors.Is(err, ErrOrgAttachTargetGone) {
		slog.Warn("CreateProjectForBilling: org attach failed mid-payment; falling back to personal",
			"owner_id", ownerID, "slug", slug, "requested_org_id", derefString(orgID), "reason", err.Error())
		proj, err = s.CreateProject(ctx, ownerID, email, CreateProjectRequest{
			Name:          name,
			Slug:          slug,
			Region:        region,
			Plan:          plan,
			OrgID:         nil,
			OrgIDExplicit: true, // force personal
			Paid:          true,
		})
	}
	if err != nil {
		return "", err
	}
	return proj.ID, nil
}

// derefString safely dereferences a *string for logging — nil → "".
// Extracted so the fallback log above doesn't crash on the (unlikely)
// nil-orgID + ErrOrgAttachForbidden combination.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// SetBetaGrantRecorder wires an optional beta-grant recorder
// (typically *billing.Service) into the tenant service. When set,
// CreateProject with plan=team writes a beta_grant subscription row
// so the console shows an accurate billing state. Optional — nil
// causes the project to still provision, just without the
// bookkeeping row.
func (s *TenantService) SetBetaGrantRecorder(r BetaGrantRecorder) {
	s.betaGrants = r
}

// ErrTeamBetaRequired is returned by CreateProject when a caller
// asks for plan=team but doesn't have the closed-beta flag set on
// their platform_user row. Handlers should surface this as HTTP 403
// with a code the console can map to a "join the waitlist" prompt.
var ErrTeamBetaRequired = errors.New("team plan requires closed-beta access")

// ErrCheckoutRequired is returned by CreateProject for a plan that is only
// ever bought (Pro+) when the request isn't a paid one from checkout.
var ErrCheckoutRequired = errors.New("this plan is bought through checkout")

// ErrTeamBetaEnded: the caller's Team evaluation ended (a Team project of
// theirs was suspended by the beta window), so no new Team project until
// it is extended (team_beta_window.go).
var ErrTeamBetaEnded = errors.New("your Team evaluation has ended")

// ErrAccountSuspended is returned when a suspended platform user tries to
// create a project (defence-in-depth: sign-in is already refused, but an
// existing JWT stays valid until it expires).
var ErrAccountSuspended = errors.New("this account has been suspended")

// ErrLegalTeamBetaRequired is the M2b analog: caller asked for
// plan=legal_team but doesn't have legal_team_beta_access. Separate
// flag from Team so ops can hand them out independently.
var ErrLegalTeamBetaRequired = errors.New("legal team plan requires closed-beta access")

// CreateProject provisions a new project for the given owner within a transaction.
// It upserts the platform_user, inserts the project, calls provision_tenant(),
// and updates the status to 'active' or 'provisioning_failed'.
// The platformUserID is the platform_users.id (UUID), and email is the user's email.
//
// Team-tier dispatch (M2): if req.Plan == "team":
//  1. Verify the platform_user has team_beta_access = true. If not,
//     return ErrTeamBetaRequired (the beta window is admin-managed —
//     users must be granted via the admin panel first).
//  2. Provision the shared-cluster tenant schema like any other
//     project (SDK / REST still land there for M2; gateway routing
//     to the dedicated instance is a follow-up).
//  3. After the tx commits, enqueue ProvisionTeamDatabaseArgs so
//     the worker (internal/workers/provision_team_db.go) spins up
//     the per-project dedicated managed-PG instance.
//  4. Also enqueue a beta_grant subscription via billing.RecordBetaGrant
//     so the console's /billing screen shows the "Team (closed beta)"
//     status instead of "no active subscription."
func (s *TenantService) CreateProject(ctx context.Context, platformUserID, email string, req CreateProjectRequest) (*Project, error) {
	// Pro+ only exists paid: created by the billing webhook (Paid), never
	// as a free project.
	if req.Plan == "pro_plus" && !req.Paid {
		return nil, ErrCheckoutRequired
	}
	// A suspended account can't create a project (closes the re-plant gap
	// even on a still-valid session). Fail closed on a lookup error.
	var suspended bool
	if err := s.pool.QueryRow(ctx, `SELECT suspended_at IS NOT NULL FROM platform_users WHERE id = $1`, platformUserID).Scan(&suspended); err != nil {
		return nil, fmt.Errorf("check account status: %w", err)
	}
	if suspended {
		return nil, ErrAccountSuspended
	}

	slug := req.Slug
	if slug == "" {
		slug = slugify(req.Name)
	}

	// Team-plan / Legal-Team-plan gates — verify beta access BEFORE
	// opening the tx so a rejected user doesn't waste a schema-create
	// round trip. Each plan reads its own beta flag so ops can hand
	// out Team and Legal-Team grants independently. Both use the
	// exported *_BetaAccess helpers so the CreateProject path and the
	// admin-lookup path can't drift on the query shape (M2 review
	// minor #1 + M2b addition).
	// A paid project (checkout) was checked when the checkout started;
	// the beta gates and the beta window are for free beta projects.
	betaPlan := req.Plan
	if req.Paid {
		betaPlan = ""
	}
	switch betaPlan {
	case "team":
		granted, err := UserHasTeamBetaAccess(ctx, s.pool, platformUserID)
		if err != nil {
			return nil, fmt.Errorf("check team beta access: %w", err)
		}
		if !granted {
			return nil, ErrTeamBetaRequired
		}
	case "legal_team":
		granted, err := UserHasLegalTeamBetaAccess(ctx, s.pool, platformUserID)
		if err != nil {
			return nil, fmt.Errorf("check legal-team beta access: %w", err)
		}
		if !granted {
			return nil, ErrLegalTeamBetaRequired
		}
	}
	if betaPlan == "team" || betaPlan == "legal_team" {
		if ended, err := teamBetaEndedFor(ctx, s.pool, platformUserID); err != nil {
			return nil, fmt.Errorf("check team beta window: %w", err)
		} else if ended {
			return nil, ErrTeamBetaEnded
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Resolve the owner — platformUserID is the platform_users.id (UUID).
	var ownerID string
	err = tx.QueryRow(ctx,
		`SELECT id FROM platform_users WHERE id = $1::uuid`,
		platformUserID,
	).Scan(&ownerID)
	if err != nil {
		return nil, fmt.Errorf("resolve platform user: %w", err)
	}

	// Org attachment. Three input states from CreateProjectRequest,
	// resolved here into a single orgID that goes into the INSERT:
	//
	//  1. Explicit personal (OrgIDExplicit=true, OrgID=nil) — caller
	//     ticked "Personal" in the console picker. Skip auto-attach;
	//     project lands with org_id NULL regardless of any org
	//     membership the caller has.
	//  2. Explicit org (OrgIDExplicit=true, OrgID!=nil) — caller
	//     chose a specific org in the picker. Verify they admin it
	//     via developer pool before honouring the choice; otherwise
	//     ErrOrgAttachForbidden.
	//  3. Auto-attach (OrgIDExplicit=false) — legacy behaviour.
	//     Attach to the caller's admin'd org if they have one, else
	//     personal. Admin-scoped (not member-scoped) so a member's
	//     project stays personal by default. Deterministic tiebreak:
	//     prefer the org the caller CREATED (own > invited-admin),
	//     then the oldest invited-admin org.
	//
	// Runs on the developer pool because migration 000114 REVOKEs
	// ALL from the gateway pool on organizations / org_members. Nil
	// pool (dev / partial-config) → skip auto-attach entirely; on
	// the explicit-attach path a nil pool returns an error rather
	// than silently landing personal, because "I asked for org X"
	// should never silently become "personal."
	//
	// A concurrent DeleteOrg racing between the membership check
	// and the INSERT below will raise SQLSTATE 23503 on
	// projects_org_id_fkey — ON DELETE SET NULL only nulls EXISTING
	// children, not fresh inserts naming a gone parent. Handled
	// below and mapped to ErrOrgAttachTargetGone → 409 retry.
	var orgID *string
	switch {
	case req.OrgIDExplicit && req.OrgID == nil:
		// Explicit personal — no attach.
	case req.OrgIDExplicit && req.OrgID != nil:
		if s.developerPool == nil {
			return nil, fmt.Errorf("org attach unavailable: developer pool not configured")
		}
		var ssoRequired bool
		err := s.developerPool.QueryRow(ctx,
			`SELECT o.sso_required FROM public.org_members om
			   JOIN public.organizations o ON o.id = om.org_id
			 WHERE om.org_id = $1::uuid AND om.platform_user_id = $2::uuid AND om.role = 'admin'`,
			*req.OrgID, platformUserID,
		).Scan(&ssoRequired)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrOrgAttachForbidden
			}
			return nil, fmt.Errorf("check org admin membership: %w", err)
		}
		// Creating into an SSO-required org from a session that can't
		// open its projects: refuse, naming the org, so the console can
		// start that org's SSO sign-in (#710). No session (billing
		// webhook): the checkout was started from a valid one.
		if req.Session != nil && !SessionSatisfiesSSOFor(req.Session.LoginVia, req.Session.SsoOrgID, *req.OrgID, ssoRequired) {
			// Superadmin passkey bypass (ClaimsSatisfySSOFor), for an
			// explicitly chosen org only — never by auto-attach below.
			bypass := SuperadminPasskeyBypass(req.Session.IsSuperadmin, req.Session.LoginVia) &&
				superadminBypassVerifier(ctx, s.developerPool, platformUserID)
			if !bypass {
				return nil, &SSORequiredError{OrgID: *req.OrgID}
			}
			noteSuperadminSSOBypass(ctx, &auth.Claims{Subject: platformUserID, Email: email, LoginVia: req.Session.LoginVia},
				*req.OrgID, "", true, map[string]interface{}{"action": "create project in org", "slug": req.Slug, "requested": true})
		}
		orgID = req.OrgID
	default:
		// Auto-attach.
		if s.developerPool != nil {
			// Only orgs whose projects this session can open (#710): an
			// SSO-required org only for a session SSO-signed-in to that
			// org (SessionSatisfiesSSOFor). Otherwise the new project would
			// be unreachable at once (every request 403, the console
			// bouncing to /login). No session (billing) = not SSO.
			loginVia, ssoOrgID := "", ""
			if req.Session != nil {
				loginVia, ssoOrgID = req.Session.LoginVia, req.Session.SsoOrgID
			}
			var id string
			err := s.developerPool.QueryRow(ctx,
				`SELECT o.id::text
				 FROM public.organizations o
				 JOIN public.org_members om ON om.org_id = o.id
				 WHERE om.platform_user_id = $1::uuid AND om.role = 'admin'
				   AND (NOT o.sso_required OR ($2 = $4 AND o.id::text = $3))
				 ORDER BY (o.created_by = $1::uuid) DESC, o.created_at ASC
				 LIMIT 1`,
				platformUserID, loginVia, ssoOrgID, auth.LoginViaSSO,
			).Scan(&id)
			if err == nil {
				orgID = &id
			} else if !errors.Is(err, pgx.ErrNoRows) {
				slog.Warn("project org auto-attach: developer-pool query failed; project will land as personal",
					"error", err, "platform_user_id", platformUserID)
			}
		}
	}

	// Derive temporary schema_name and s3_bucket.
	tempSchemaName := fmt.Sprintf("tenant_%s", strings.ReplaceAll(slug, "-", "_"))
	s3Bucket := fmt.Sprintf("eurobase-%s", slug)

	// Insert the project with status='provisioning'. org_id is
	// nullable — NULL for the personal / no-org case, set for
	// auto-attach.
	var projectID string
	var createdAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, org_id, beta_ends_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8::uuid,
		         -- Team tiers are a free beta for TeamBetaDays (TeamBetaExpiry),
		         -- one window per owner: a further Team project ends with
		         -- the owner's earliest running window.
		         CASE WHEN $7 IN ('team', 'legal_team') AND NOT $10 THEN LEAST(
		             now() + make_interval(days => $9),
		             (SELECT min(o.beta_ends_at) FROM projects o
		               WHERE o.owner_id = $1 AND o.beta_ends_at IS NOT NULL
		                 AND o.status IN ('active', 'provisioning')))
		         END)
		 RETURNING id, created_at`,
		ownerID, req.Name, slug, tempSchemaName, s3Bucket, req.Region, req.Plan, orgID, TeamBetaDays, req.Paid,
	).Scan(&projectID, &createdAt)
	if err != nil {
		// Auto-attach race: the org we looked up above was deleted
		// before this INSERT landed. FK's ON DELETE SET NULL only
		// nulls existing children, not fresh inserts pointing at a
		// gone parent — that's why we see 23503 rather than a
		// silently-nulled row. Surface as ErrOrgAttachTargetGone so
		// the caller can retry.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" &&
			pgErr.ConstraintName == "projects_org_id_fkey" {
			return nil, ErrOrgAttachTargetGone
		}
		return nil, fmt.Errorf("insert project: %w", err)
	}

	slog.Info("project record inserted", "project_id", projectID, "slug", slug)

	// Team-tier / Legal-Team tenant schemas live on the dedicated
	// Scaleway instance, not the platform DB. The async
	// ProvisionTeamDatabaseWorker calls provision_tenant() on the
	// dedicated instance via BootstrapDedicated once the instance is
	// up. Creating a duplicate schema on the platform DB here would
	// diverge from the dedicated copy the moment SDK / console traffic
	// routes there — silent data loss.
	skipPlatformSchema := plans.IsDedicatedPlan(req.Plan)

	if !skipPlatformSchema {
		// Call provision_tenant to create the isolated tenant schema on
		// the platform DB (Free / Pro live here). provision_tenant()
		// also overwrites projects.schema_name with the projectID-based
		// derivation (`tenant_<projectID_with_underscores>`) as its
		// final step — the slug-based value inserted above is a
		// placeholder.
		_, err = tx.Exec(ctx,
			`SELECT provision_tenant($1, $2, $3)`,
			projectID, req.Name, req.Plan,
		)
	} else {
		// Team-tier: mirror provision_tenant()'s final UPDATE so
		// projects.schema_name matches the projectID-based name the
		// dedicated-instance provision_tenant() will create. Keeps a
		// single source of truth for the schema name across every
		// downstream reader (usage tracker, console handlers, etc.).
		_, err = tx.Exec(ctx,
			`UPDATE public.projects
			    SET schema_name = 'tenant_' || replace(id::text, '-', '_')
			  WHERE id = $1`,
			projectID,
		)
	}

	var status string
	var publicKey, secretKey string
	if err != nil {
		slog.Error("provision_tenant failed", "error", err, "project_id", projectID)
		// Mark as failed.
		_, updateErr := tx.Exec(ctx,
			`UPDATE projects SET status = 'provisioning_failed' WHERE id = $1`,
			projectID,
		)
		if updateErr != nil {
			return nil, fmt.Errorf("provision_tenant failed and could not update status: provision=%w, update=%v", err, updateErr)
		}
		status = "provisioning_failed"
	} else {
		// Generate API keys synchronously (pure crypto, microseconds).
		var publicKeyHash, secretKeyHash string
		publicKey, secretKey, publicKeyHash, secretKeyHash, err = GenerateAPIKeyPair()
		if err != nil {
			return nil, fmt.Errorf("generate api keys: %w", err)
		}

		publicKeyPrefix := publicKey[:14]
		secretKeyPrefix := secretKey[:14]

		if err := StoreAPIKeys(ctx, tx, projectID, publicKey, publicKeyHash, publicKeyPrefix, secretKeyHash, secretKeyPrefix); err != nil {
			return nil, fmt.Errorf("store api keys: %w", err)
		}

		// Mark as active immediately — only S3 bucket creation stays async.
		_, err = tx.Exec(ctx,
			`UPDATE projects SET status = 'active' WHERE id = $1`,
			projectID,
		)
		if err != nil {
			return nil, fmt.Errorf("update project status: %w", err)
		}
		status = "active"
	}

	// Read back the final schema_name (provision_tenant may have updated it).
	var schemaName string
	err = tx.QueryRow(ctx,
		`SELECT schema_name FROM projects WHERE id = $1`,
		projectID,
	).Scan(&schemaName)
	if err != nil {
		return nil, fmt.Errorf("read back schema_name: %w", err)
	}

	// Insert owner membership row so role-based access checks work from
	// the moment the project is created. Uses ON CONFLICT for idempotency
	// in case the migration backfill already ran.
	_, err = tx.Exec(ctx,
		`INSERT INTO project_members (project_id, user_id, role)
		 VALUES ($1, $2, 'owner')
		 ON CONFLICT (project_id, user_id) DO NOTHING`,
		projectID, ownerID,
	)
	if err != nil {
		return nil, fmt.Errorf("insert owner membership: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit transaction: %w", err)
	}

	// Give the new tenant's function role its login now rather than at
	// the worker's next pass. Best effort: the project is created either
	// way, and the worker retries.
	if status == "active" && !skipPlatformSchema && s.funcLogins != nil {
		// Detached from the request: a client that disconnects right after
		// the create must not leave the project waiting for the worker.
		// EnsureOne bounds itself (15 s, lock_timeout 3 s).
		if err := s.funcLogins.EnsureOne(context.WithoutCancel(ctx), schemaName); err != nil {
			slog.Error("tenant function login not set at provisioning; worker will retry",
				"error", err, "project_id", projectID, "schema", schemaName)
		}
	}
	if status == "active" && !skipPlatformSchema && s.ddlLogins != nil {
		if err := s.ddlLogins.EnsureOne(context.WithoutCancel(ctx), schemaName); err != nil {
			slog.Error("tenant DDL login not set at provisioning; worker will retry",
				"error", err, "project_id", projectID, "schema", schemaName)
		}
	}

	// Enqueue async provisioning job (S3 bucket only) if schema provisioning succeeded.
	if status == "active" && s.riverClient != nil {
		_, err := s.riverClient.Insert(ctx, jobs.ProvisionProjectArgs{
			ProjectID: projectID,
			Slug:      slug,
			Plan:      req.Plan,
		}, nil)
		if err != nil {
			slog.Error("failed to enqueue provision job", "error", err, "project_id", projectID)
		} else {
			slog.Info("async provision job enqueued (s3 bucket)", "project_id", projectID, "slug", slug)
		}
	}

	// Team + Legal-Team: enqueue the dedicated managed-PG provisioning
	// worker (M1). Runs in parallel with the S3 bucket job above — the
	// two don't interact. If enqueue fails, we log loudly and continue
	// — ops can manually enqueue via a river-cli command; the project
	// row is already 'active' with a NULL project_databases row that
	// the console can render as "provisioning pending."
	//
	// Both tiers get identical infra provisioning; the compliance
	// features that differentiate Legal-Team from Team are gated at
	// endpoint time via plans.CheckLegalTeamTier, not at provision
	// time.
	if status == "active" && plans.IsDedicatedPlan(req.Plan) && s.riverClient != nil {
		_, err := s.riverClient.Insert(ctx, jobs.ProvisionTeamDatabaseArgs{
			ProjectID: projectID,
			Slug:      slug,
			Provider:  "scaleway",
			Region:    "fr-par",
			Size:      string(dbprovider.SizeForPlan(req.Plan)),
		}, nil)
		if err != nil {
			slog.Error("failed to enqueue team-database provision job",
				"error", err, "project_id", projectID, "plan", req.Plan)
		} else {
			slog.Info("team-database provision job enqueued", "project_id", projectID, "slug", slug, "plan", req.Plan)
		}

		// Record the closed-beta subscription so /billing shows a
		// coherent state (free beta projects only: a paid project's
		// subscription is written by the billing webhook). Missing recorder or duplicate row (race)
		// is non-fatal; the project still provisions.
		if s.betaGrants != nil && !req.Paid && plans.IsTeamTier(req.Plan) {
			_, err := s.betaGrants.RecordBetaGrant(ctx, projectID, req.Plan)
			if err != nil {
				slog.Warn("failed to record beta_grant subscription",
					"error", err, "project_id", projectID, "plan", req.Plan)
			}
		}
	}

	slog.Info("project provisioned",
		"project_id", projectID,
		"slug", slug,
		"schema_name", schemaName,
		"status", status,
	)

	return &Project{
		ID:         projectID,
		OwnerID:    ownerID,
		Name:       req.Name,
		Slug:       slug,
		SchemaName: schemaName,
		S3Bucket:   s3Bucket,
		Region:     req.Region,
		Plan:       req.Plan,
		Status:     status,
		APIURL:     fmt.Sprintf("https://%s.eurobase.app", slug),
		CreatedAt:  createdAt,
		PublicKey:  publicKey,
		SecretKey:  secretKey,
		OrgID:      orgID,
	}, nil
}

// GetProject retrieves a single project by its ID.
func (s *TenantService) GetProject(ctx context.Context, projectID string) (*Project, error) {
	var p Project
	err := s.pool.QueryRow(ctx,
		`SELECT id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status,
		        auth_config, created_at, state, last_active_at, grandfathered_until,
		        legacy_pro_grace_until, org_id::text,
		        subscription_ended_at, data_delete_after, beta_ends_at, beta_expired_at
		 FROM projects WHERE id = $1`,
		projectID,
	).Scan(&p.ID, &p.OwnerID, &p.Name, &p.Slug, &p.SchemaName, &p.S3Bucket, &p.Region, &p.Plan, &p.Status,
		&p.AuthConfig, &p.CreatedAt, &p.State, &p.LastActiveAt, &p.GrandfatheredUntil, &p.LegacyProGraceUntil, &p.OrgID,
		&p.SubscriptionEndedAt, &p.DataDeleteAfter, &p.BetaEndsAt, &p.BetaExpiredAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("project not found: %s", projectID)
		}
		return nil, fmt.Errorf("query project: %w", err)
	}
	p.APIURL = fmt.Sprintf("https://%s.eurobase.app", p.Slug)
	p.AuthConfig = s.annotateAuthConfig(ctx, p.ID, p.SchemaName, p.AuthConfig)
	return &p, nil
}

// annotateAuthConfig strips any stale client_secret values from auth_config
// and decorates each OAuth provider with a "secret_set" boolean based on the
// project's own vault — a Team project's dedicated database (#689). When
// that can't be read the providers get secret_status "unknown" instead of
// a false "not set". Safe to call when the vault is not configured — the
// result will simply report secret_set=false for every provider.
func (s *TenantService) annotateAuthConfig(ctx context.Context, projectID, schemaName string, raw []byte) []byte {
	// Bounded: an unreachable dedicated host must not stall a whole
	// project listing (pools connect lazily) — it reads as "unknown".
	ctx, cancel := context.WithTimeout(ctx, annotateTimeout)
	defer cancel()
	vctx, failed := ctx, false
	if s.vaultCtx != nil {
		var err error
		if vctx, err = s.vaultCtx(ctx, projectID); err != nil {
			slog.Warn("oauth secret status unknown: project's vault database unavailable", "project_id", projectID, "error", err)
			failed = true
		}
	}
	return AnnotateOAuthSecretStatus(raw, func(provider string) (bool, bool) {
		if failed {
			return false, false
		}
		set, known := s.oauthClientSecretStatus(vctx, schemaName, provider)
		if !known {
			failed = true // don't wait on the same database again for the next provider
		}
		return set, known
	})
}

// annotateTimeout bounds one project's OAuth secret-status lookup.
const annotateTimeout = 3 * time.Second

// annotateAll decorates a listing — after its rows are closed, so no
// platform connection is held while vaults are read.
func (s *TenantService) annotateAll(ctx context.Context, projects []Project) {
	for i := range projects {
		p := &projects[i]
		p.AuthConfig = s.annotateAuthConfig(ctx, p.ID, p.SchemaName, p.AuthConfig)
	}
}

// ListProjects returns all projects the given platform user is a member of
// (owner, admin, developer, or viewer) PLUS all projects owned by any
// org the user is a member of.
//
// Split-pool implementation (re-lands the Phase-2 work reverted after
// #536): the direct-member query runs on the gateway pool as before
// (`project_members` is grant-visible). The org-membership branch
// runs on the developer pool because migration 000114 REVOKEs ALL
// from eurobase_gateway on both org tables (security property: org
// membership is NOT SDK-facing). Results are merged in Go and
// deduped by project id — a user who is both directly added AND an
// org member sees the row once, not twice.
//
// When developerPool is unset (dev / partial-config), the org branch
// is skipped and behaviour matches the pre-#536 hotfix rollback.
// Never emits SQLSTATE 42501 on org_members even when the org pool
// is nil.
func (s *TenantService) ListProjects(ctx context.Context, claims *auth.Claims) (out []Project, outErr error) {
	if claims == nil {
		return nil, fmt.Errorf("ListProjects: nil claims")
	}
	// A project-scoped token lists only its project (#702).
	defer func() {
		if claims.PATProjectID == "" || outErr != nil {
			return
		}
		kept := out[:0]
		for _, p := range out {
			if p.ID == claims.PATProjectID {
				kept = append(kept, p)
			}
		}
		out = kept
	}()
	// A session from an org's SSO lists only that org's projects.
	defer func() {
		if claims.LoginVia != auth.LoginViaSSO || outErr != nil {
			return
		}
		kept := out[:0]
		for _, p := range out {
			if p.OrgID != nil && SSOSessionInScope(claims, *p.OrgID) {
				kept = append(kept, p)
			}
		}
		out = kept
	}()
	// A project-scoped token: only its own project, looked up directly
	// (no need to enumerate — and annotate — every project of its
	// creator). The deferred filter above stays as a backstop.
	if claims.PATProjectID != "" && s.developerPool != nil {
		role, err := CallerProjectRole(ctx, s.developerPool, s.pool, claims, claims.PATProjectID)
		if err != nil {
			return nil, err
		}
		if role == "" {
			return []Project{}, nil
		}
		ps, err := s.listProjectsByIDs(ctx, []string{claims.PATProjectID})
		if err == nil {
			s.enrichOrgNames(ctx, ps)
		}
		return ps, err
	}
	platformUserID := claims.Subject
	// Direct-member branch. Runs on gateway pool as today.
	projects, err := s.listDirectMemberProjects(ctx, platformUserID)
	if err != nil {
		return nil, err
	}

	// Org-membership branch. Skipped when developerPool is nil; when
	// present, fetches ids the user reaches via org_members and
	// enriches with the same project columns. Deduped against the
	// direct set by project id.
	//
	// SSO enforcement (migration 000121): for each org-only project
	// (i.e. the caller reaches it purely via org_members, not via a
	// direct project_members row), we check the target org's
	// sso_required flag against the session's login_via/sso_org_id
	// claims. If the org requires SSO and the session isn't
	// SSO-backed for that org, we drop the project from the response.
	// This prevents a password-authenticated session from seeing
	// (and clicking into) org-owned projects the customer paid for
	// SSO enforcement on.
	if s.developerPool != nil {
		orgProjects, err := s.listOrgProjectRowsForUser(ctx, platformUserID)
		if err != nil {
			// Log but don't fail the whole call — the direct-member set
			// is already a useful answer. Under-count is a UX bug, not
			// a security issue.
			slog.Warn("ListProjects org branch failed; returning direct-member set only",
				"error", err, "platform_user_id", platformUserID)
			return projects, nil
		}
		if len(orgProjects) > 0 {
			seen := make(map[string]struct{}, len(projects))
			for _, p := range projects {
				seen[p.ID] = struct{}{}
			}
			// Filter out sso_required orgs the session can't satisfy,
			// then dedupe against direct-member set.
			missing := make([]string, 0, len(orgProjects))
			satisfies := ssoChecker(ctx, s.developerPool, claims) // account check at most once
			for _, r := range orgProjects {
				if _, dup := seen[r.projectID]; dup {
					continue
				}
				if !satisfies(r.orgID, r.ssoRequired) {
					// Session isn't SSO-backed for this org — omit
					// the org-only row. Direct-member rows are
					// unaffected (they were already in `projects`).
					continue
				}
				missing = append(missing, r.projectID)
			}
			if len(missing) > 0 {
				extra, err := s.listProjectsByIDs(ctx, missing)
				if err != nil {
					slog.Warn("ListProjects org-projects fetch failed; returning direct-member set only",
						"error", err, "platform_user_id", platformUserID)
					return projects, nil
				}
				projects = append(projects, extra...)
				// Merge sort: each branch is newest-first, but
				// concatenation leaves two sorted runs — a newer
				// org-only project would land below an older direct-
				// member project. Restore global newest-first so the
				// console's assumption holds.
				sort.SliceStable(projects, func(i, j int) bool {
					return projects[i].CreatedAt.After(projects[j].CreatedAt)
				})
			}
		}
	}

	// Enrich org-attached projects with their org name so the
	// console can render "Org: LexVault" on the project card
	// instead of the anonymous "Org" badge. Runs on the developer
	// pool because organizations is REVOKE-ALL from eurobase_gateway
	// (migration 000114). Nil developer pool → leave OrgName unset;
	// client's `project.org_name ?? 'Org'` fallback still renders.
	//
	// One round-trip regardless of how many projects — a single
	// SELECT ... WHERE id = ANY($1) gathers every distinct org_id.
	if s.developerPool != nil {
		s.enrichOrgNames(ctx, projects)
	}
	s.enrichOwnerEmails(ctx, projects, platformUserID)

	return projects, nil
}

// enrichOwnerEmails sets OwnerEmail on every project the caller doesn't
// own, in one round-trip. Silent on failure — the card then just doesn't
// name the owner.
func (s *TenantService) enrichOwnerEmails(ctx context.Context, projects []Project, callerID string) {
	ids := make([]string, 0)
	seen := make(map[string]struct{})
	for _, p := range projects {
		if p.OwnerID == "" || p.OwnerID == callerID {
			continue
		}
		if _, dup := seen[p.OwnerID]; dup {
			continue
		}
		seen[p.OwnerID] = struct{}{}
		ids = append(ids, p.OwnerID)
	}
	if len(ids) == 0 {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, email FROM public.platform_users WHERE id = ANY($1::uuid[])`,
		ids,
	)
	if err != nil {
		slog.Warn("ListProjects owner-email enrichment failed", "error", err)
		return
	}
	defer rows.Close()
	emails := make(map[string]string, len(ids))
	for rows.Next() {
		var id, email string
		if err := rows.Scan(&id, &email); err != nil {
			slog.Warn("ListProjects owner-email enrichment scan failed", "error", err)
			return
		}
		emails[id] = email
	}
	if err := rows.Err(); err != nil {
		slog.Warn("ListProjects owner-email enrichment iterate failed", "error", err)
		return
	}
	for i := range projects {
		if projects[i].OwnerID == callerID {
			continue
		}
		if e, ok := emails[projects[i].OwnerID]; ok {
			e := e
			projects[i].OwnerEmail = &e
		}
	}
}

// enrichOrgNames populates OrgName on every project with a set
// OrgID by looking up organizations.name in one round-trip on the
// developer pool. Silent on lookup failure — the "Org" fallback
// on the client is a valid, if less informative, render.
func (s *TenantService) enrichOrgNames(ctx context.Context, projects []Project) {
	if len(projects) == 0 {
		return
	}
	seen := make(map[string]struct{})
	orgIDs := make([]string, 0)
	for _, p := range projects {
		if p.OrgID == nil || *p.OrgID == "" {
			continue
		}
		if _, dup := seen[*p.OrgID]; dup {
			continue
		}
		seen[*p.OrgID] = struct{}{}
		orgIDs = append(orgIDs, *p.OrgID)
	}
	if len(orgIDs) == 0 {
		return
	}
	rows, err := s.developerPool.Query(ctx,
		`SELECT id::text, name FROM public.organizations WHERE id = ANY($1::uuid[])`,
		orgIDs,
	)
	if err != nil {
		slog.Warn("ListProjects org-name enrichment failed; badges will render 'Org'",
			"error", err, "org_id_count", len(orgIDs))
		return
	}
	defer rows.Close()
	names := make(map[string]string, len(orgIDs))
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			slog.Warn("ListProjects org-name enrichment scan failed",
				"error", err)
			return
		}
		names[id] = name
	}
	if err := rows.Err(); err != nil {
		slog.Warn("ListProjects org-name enrichment iterate failed",
			"error", err)
		return
	}
	for i := range projects {
		if projects[i].OrgID == nil {
			continue
		}
		if n, ok := names[*projects[i].OrgID]; ok {
			nameCopy := n
			projects[i].OrgName = &nameCopy
		}
	}
}

// listDirectMemberProjects returns projects where the caller has a
// project_members row directly. Gateway-pool query — matches the
// current (post-#536 hotfix) behaviour.
func (s *TenantService) listDirectMemberProjects(ctx context.Context, platformUserID string) ([]Project, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT p.id, p.owner_id, p.name, p.slug, p.schema_name, p.s3_bucket,
		        p.region, p.plan, p.status, p.auth_config, p.created_at,
		        p.state, p.last_active_at, p.grandfathered_until,
		        p.legacy_pro_grace_until,
		        p.org_id::text,
		        p.subscription_ended_at, p.data_delete_after, p.beta_ends_at, p.beta_expired_at
		 FROM projects p
		 JOIN project_members pm ON pm.project_id = p.id
		 WHERE pm.user_id = $1::uuid
		 ORDER BY p.created_at DESC`,
		platformUserID,
	)
	if err != nil {
		return nil, fmt.Errorf("query projects: %w", err)
	}
	defer rows.Close()

	projects := make([]Project, 0)
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.OwnerID, &p.Name, &p.Slug, &p.SchemaName, &p.S3Bucket, &p.Region, &p.Plan, &p.Status,
			&p.AuthConfig, &p.CreatedAt, &p.State, &p.LastActiveAt, &p.GrandfatheredUntil, &p.LegacyProGraceUntil,
			&p.OrgID, &p.SubscriptionEndedAt, &p.DataDeleteAfter, &p.BetaEndsAt, &p.BetaExpiredAt); err != nil {
			return nil, fmt.Errorf("scan project row: %w", err)
		}
		p.APIURL = fmt.Sprintf("https://%s.eurobase.app", p.Slug)
		projects = append(projects, p)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project rows: %w", err)
	}
	rows.Close()
	s.annotateAll(ctx, projects)

	return projects, nil
}

// orgProjectRow holds one (project id, org id, sso_required) triple
// from the org-branch of ListProjects. Enforcement code in
// ListProjects filters on ssoRequired against session claims before
// enriching the project rows.
type orgProjectRow struct {
	projectID   string
	orgID       string
	ssoRequired bool
}

// listOrgProjectRowsForUser returns (project_id, org_id, sso_required)
// for every project the caller reaches via org_members. Runs on the
// developer pool — gateway pool has REVOKE-ALL on both org tables.
//
// Returning the flag with the id (rather than a second lookup) lets
// ListProjects apply sso_required enforcement without an extra round
// trip per row — the JOIN to organizations for the flag is cheap and
// keyed on the same indexes we already hit.
func (s *TenantService) listOrgProjectRowsForUser(ctx context.Context, platformUserID string) ([]orgProjectRow, error) {
	rows, err := s.developerPool.Query(ctx,
		`SELECT p.id::text, p.org_id::text, o.sso_required
		 FROM public.projects p
		 JOIN public.org_members om ON om.org_id = p.org_id
		 JOIN public.organizations o ON o.id = p.org_id
		 WHERE om.platform_user_id = $1::uuid AND p.org_id IS NOT NULL`,
		platformUserID,
	)
	if err != nil {
		return nil, fmt.Errorf("query org projects: %w", err)
	}
	defer rows.Close()

	out := make([]orgProjectRow, 0)
	for rows.Next() {
		var r orgProjectRow
		if err := rows.Scan(&r.projectID, &r.orgID, &r.ssoRequired); err != nil {
			return nil, fmt.Errorf("scan org project row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate org project rows: %w", err)
	}
	return out, nil
}

// listProjectsByIDs enriches a set of project ids into full Project
// rows using the gateway pool. Same column list as
// listDirectMemberProjects so downstream JSON marshaling is uniform.
// Preserves the caller-supplied newest-first ordering by leaning on
// created_at DESC (matches the direct-member branch), so the merged
// list stays in the shape the console expects.
func (s *TenantService) listProjectsByIDs(ctx context.Context, ids []string) ([]Project, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT p.id, p.owner_id, p.name, p.slug, p.schema_name, p.s3_bucket,
		        p.region, p.plan, p.status, p.auth_config, p.created_at,
		        p.state, p.last_active_at, p.grandfathered_until,
		        p.legacy_pro_grace_until,
		        p.org_id::text,
		        p.subscription_ended_at, p.data_delete_after, p.beta_ends_at, p.beta_expired_at
		 FROM projects p
		 WHERE p.id = ANY($1::uuid[])
		 ORDER BY p.created_at DESC`,
		ids,
	)
	if err != nil {
		return nil, fmt.Errorf("query projects by ids: %w", err)
	}
	defer rows.Close()

	projects := make([]Project, 0, len(ids))
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.OwnerID, &p.Name, &p.Slug, &p.SchemaName, &p.S3Bucket, &p.Region, &p.Plan, &p.Status,
			&p.AuthConfig, &p.CreatedAt, &p.State, &p.LastActiveAt, &p.GrandfatheredUntil, &p.LegacyProGraceUntil,
			&p.OrgID, &p.SubscriptionEndedAt, &p.DataDeleteAfter, &p.BetaEndsAt, &p.BetaExpiredAt); err != nil {
			return nil, fmt.Errorf("scan org project row: %w", err)
		}
		p.APIURL = fmt.Sprintf("https://%s.eurobase.app", p.Slug)
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate projects by ids: %w", err)
	}
	rows.Close()
	s.annotateAll(ctx, projects)
	return projects, nil
}

// DeleteProject drops the tenant schema and deletes the project row.
// The caller must verify ownership before calling this.
//
// Team-tier teardown (extends M2 review bug_002): every
// project_databases row tied to this project must go before the
// DELETE FROM projects — the FK is ON DELETE RESTRICT (migration
// 000083) and doesn't care about deleted_at. Failed provisioning
// attempts leave soft-deleted rows (state='deleting', deleted_at
// set) that the 7-day sweeper hasn't yet reaped, and those alone
// were enough to block the projects delete with 23503 for the
// myteam repro. Fix: enumerate every row, best-effort provider
// teardown for any with provider_instance_id, then hard-delete
// all rows for this project.
//
// The 7-day rollback window that deprovision_sweeper enforces is
// the two-instance-restore rollback (M3): restore creates a fresh
// instance and marks the old row deleted; if the restore is bad, ops
// flips deleted_at back within 7 days to re-adopt the original.
// That contract is scoped to a *live* project. User-initiated project
// deletion collapses the entire tenant — there's no project row left
// for a re-adopted row to belong to — so we bypass the window here.
// Slug-confirm in the console is the guard against accidental delete.
//
// Known limitations, tracked as follow-ups (see PR #372 review):
//   - No advisory lock: a provision worker mid-InsertProvisioning
//     could race the list-then-delete. Fix: pg_advisory_xact_lock
//     on hashtext('project:'||projectID) taken by both paths.
//   - Steps 3-5 run as separate implicit txs: a failure between
//     HardDeleteAllByProject and DELETE FROM projects leaks the
//     provider_instance_ids. Fix: wrap in BeginTx.
//   - If ENV=production and providerRegistry is nil (or its
//     provider.Delete returns ErrUnauthorized because SCW_SECRET_KEY
//     is empty), we silently leak Scaleway instances. Fix:
//     fail-closed in production when the teardown path has no
//     working provider.
func (s *TenantService) DeleteProject(ctx context.Context, projectID string) error {
	repo := dbprovider.NewRepo(s.pool)

	// An upgrade onto a database of its own (#685) may be creating an
	// instance or copying the schema: deleting under it would leave the
	// instance or drop the schema mid-copy. project_upgrades is readable
	// on the developer pool only (000117).
	check := s.upgradeInProgress
	if check == nil {
		check = s.upgradeRunning
	}
	upgrading, err := check(ctx, projectID)
	if err != nil {
		return fmt.Errorf("check upgrades before delete: %w", err)
	}
	if upgrading {
		return ErrProjectUpgrading
	}

	// 0. Cancel billing BEFORE anything is torn down. The subscriptions FK
	// is ON DELETE CASCADE on the project, so the DELETE FROM projects at
	// the end drops the row that holds the Mollie subscription id — which
	// would orphan a live subscription (charges keep running) with no
	// handle left to cancel it. Fail-closed: if we can't cancel, abort the
	// whole delete now, while nothing has been destroyed, so the operator
	// can retry. No-op when billing is off or there's no live subscription.
	if s.subscriptionCanceller != nil {
		if err := s.subscriptionCanceller(ctx, projectID); err != nil {
			return fmt.Errorf("cancel subscription before delete: %w", err)
		}
	}

	// Read the S3 bucket name now, before the project row (which holds it)
	// is deleted, so we can tear the bucket down below.
	var s3Bucket string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(s3_bucket, '') FROM projects WHERE id = $1`, projectID).Scan(&s3Bucket); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("project not found")
		}
		return fmt.Errorf("load project for delete: %w", err)
	}

	// 1. Enumerate ALL project_databases rows (live + soft-deleted).
	rows, err := repo.ListAllByProject(ctx, projectID)
	if err != nil {
		return fmt.Errorf("list project_databases: %w", err)
	}

	// 2. Best-effort provider teardown for any row that has an
	// instance ID. Prior worker runs called bestEffortDelete for the
	// failed-provisioning rows, but that path can silently fail
	// (Scaleway 5xx during shutdown, etc.) — a second pass here
	// closes the leak window before we lose the ProviderInstanceID
	// by hard-deleting the row.
	//
	// If the registry isn't wired (dev / tests without SCW creds), or
	// the provider isn't registered, we skip teardown and log the
	// leaked instance IDs so ops can clean up manually. This
	// preserves the ability to delete a project even when the
	// provider layer is unavailable.
	if s.providerRegistry != nil {
		for _, r := range rows {
			if r.ProviderInstanceID == "" {
				continue
			}
			provider, err := s.providerRegistry.Get(r.Provider)
			if err != nil {
				slog.Warn("provider not registered — leaving instance for manual cleanup",
					"project_id", projectID,
					"provider", r.Provider,
					"provider_instance_id", r.ProviderInstanceID,
					"error", err)
				continue
			}
			if err := provider.Delete(ctx, r.ProviderInstanceID); err != nil {
				slog.Warn("best-effort provider delete failed during project delete — instance may be orphaned",
					"project_id", projectID,
					"provider", r.Provider,
					"provider_instance_id", r.ProviderInstanceID,
					"error", err)
			}
		}
	} else if len(rows) > 0 {
		for _, r := range rows {
			if r.ProviderInstanceID != "" {
				slog.Warn("project has provider instance but registry unavailable — instance may leak",
					"project_id", projectID,
					"provider", r.Provider,
					"provider_instance_id", r.ProviderInstanceID)
			}
		}
	}

	// 3. Hard-delete every project_databases row for the project.
	// Bypasses the 7-day sweeper's rollback window (which is a
	// safety net for accidental soft-delete, not for user-initiated
	// project deletion).
	if n, err := repo.HardDeleteAllByProject(ctx, projectID); err != nil {
		return fmt.Errorf("hard-delete project_databases rows: %w", err)
	} else if n > 0 {
		slog.Info("hard-deleted project_databases rows before project drop",
			"project_id", projectID, "row_count", n)
	}

	// 4. Call deprovision_tenant to drop the schema.
	if _, err := s.pool.Exec(ctx, `SELECT deprovision_tenant($1::uuid)`, projectID); err != nil {
		slog.Error("deprovision_tenant failed", "error", err, "project_id", projectID)
		return fmt.Errorf("deprovision tenant: %w", err)
	}

	// 4b. Delete the project's S3 bucket and all its objects. The schema
	// (DB data) is gone; storage would otherwise persist after a
	// "permanent delete" — a data-residue / GDPR gap. Best-effort with a
	// loud log (same posture as the provider teardown above): a leaked
	// bucket is recoverable by ops, and we don't want to strand a project
	// half-deleted on a transient S3 error. The bucket name is logged for
	// manual cleanup if it fails.
	if s.bucketDeleter != nil && s3Bucket != "" {
		if err := s.bucketDeleter(ctx, s3Bucket); err != nil {
			slog.Error("project delete: S3 bucket teardown failed — bucket may be orphaned, clean up manually",
				"project_id", projectID, "bucket", s3Bucket, "error", err)
		} else {
			slog.Info("project delete: S3 bucket removed", "project_id", projectID, "bucket", s3Bucket)
		}
	}

	// 4c. Upgrade history (#685): project_upgrades references the project
	// ON DELETE RESTRICT, so its finished rows would block the delete below
	// after everything else is gone.
	if _, err := s.upgradesPool().Exec(ctx, `DELETE FROM public.project_upgrades WHERE project_id = $1`, projectID); err != nil {
		return fmt.Errorf("delete upgrade history: %w", err)
	}

	// 5. Delete the project row (cascades to api_keys, webhooks,
	// etc.). project_databases is now clear so the RESTRICT FK
	// won't block. superseded_by FK on project_databases is SET
	// NULL, so it never blocked anything either.
	tag, err := s.pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, projectID)
	if err != nil {
		return fmt.Errorf("delete project: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("project not found")
	}

	slog.Info("project deleted", "project_id", projectID)
	return nil
}

// ErrProjectUpgrading: the project can't be deleted while an upgrade onto
// a database of its own is running.
var ErrProjectUpgrading = errors.New("the project is moving to its own database; delete it once the upgrade has finished")

// oauthSecretVaultKey returns the canonical vault key used to store an OAuth
// provider's client_secret for a given project.
func oauthSecretVaultKey(provider string) string {
	return "oauth." + provider + ".client_secret"
}

// UpdateAuthConfig updates the auth_config for a project.
//
// Any client_secret values passed in the incoming config are routed through
// the configured SecretStore (typically the vault) and stripped from the
// persisted JSONB. Values that look like masked placeholders (contain "*")
// are ignored — preserving whatever the vault already holds — so the console
// can safely echo back a masked secret on save without clobbering the real one.
// If the vault is not configured, any attempt to set a new OAuth secret fails
// with a clear error rather than silently falling through to plaintext storage.
// Returns the list of OAuth provider names whose secrets were rotated.
func (s *TenantService) UpdateAuthConfig(ctx context.Context, projectID, ownerID string, config AuthConfig) (rotatedProviders []string, err error) {
	// Resolve project schema up-front — we need it for every vault call.
	// Access control (role check) is done by the handler before calling this
	// method, so we only need to verify the project exists.
	var schemaName string
	err = s.pool.QueryRow(ctx,
		`SELECT schema_name FROM projects WHERE id = $1`,
		projectID,
	).Scan(&schemaName)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("project not found")
		}
		return nil, fmt.Errorf("lookup project schema: %w", err)
	}

	// Walk OAuth providers, route secrets to vault, strip from persisted config.
	for name, provider := range config.OAuthProviders {
		incoming := provider.ClientSecret
		// Always strip the secret from the persisted struct.
		provider.ClientSecret = ""
		config.OAuthProviders[name] = provider

		if incoming == "" || IsMaskedSecret(incoming) {
			// No change — leave vault entry alone.
			continue
		}

		if s.secrets == nil || !s.secrets.Configured() {
			return nil, fmt.Errorf("cannot store oauth secret for %q: vault not configured (set VAULT_ENCRYPTION_KEY)", name)
		}

		if err := s.secrets.SetRaw(ctx, schemaName, oauthSecretVaultKey(name), incoming); err != nil {
			return nil, fmt.Errorf("store oauth secret for %q: %w", name, err)
		}
		rotatedProviders = append(rotatedProviders, name)
	}

	// Validate per-project rate-limit overrides against MaxRateLimits.
	// Refuses values that would exceed platform ceilings (SMS spend,
	// per-IP throttle bypass). Ops override via SQL when a real
	// enterprise case needs headroom. See ValidateRateLimits doc.
	// Only when they changed: limits ops raised above the ceilings by hand
	// come back unchanged with every save of the other settings, and must
	// not make those saves fail.
	if !s.rateLimitsUnchanged(ctx, projectID, config.RateLimits) {
		if err := ValidateRateLimits(config.RateLimits); err != nil {
			return nil, fmt.Errorf("rate limits: %w", err)
		}
	}

	// Marshal the (now secret-free) config and persist to auth_config.
	configJSON, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("marshal auth config: %w", err)
	}

	tag, err := s.pool.Exec(ctx,
		`UPDATE projects SET auth_config = $1 WHERE id = $2`,
		configJSON, projectID,
	)
	if err != nil {
		return nil, fmt.Errorf("update auth config: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, fmt.Errorf("project not found")
	}

	slog.Info("auth config updated", "project_id", projectID)
	return rotatedProviders, nil
}

// GetOAuthClientSecret returns the decrypted OAuth client_secret for a given
// provider by reading it from the vault. Returns an empty string and no error
// if no secret is stored. Used by the auth service during the OAuth code
// exchange.
func (s *TenantService) GetOAuthClientSecret(ctx context.Context, schemaName, providerName string) (string, error) {
	if s.secrets == nil || !s.secrets.Configured() {
		return "", fmt.Errorf("vault not configured")
	}
	return s.secrets.GetRaw(ctx, schemaName, oauthSecretVaultKey(providerName))
}

// HasOAuthClientSecret reports whether a vault entry exists for the given
// provider. Used by AnnotateOAuthSecretStatus to decorate API responses
// with a "secret_set" boolean so the UI can show "Secret configured".
func (s *TenantService) HasOAuthClientSecret(ctx context.Context, schemaName, providerName string) bool {
	set, _ := s.oauthClientSecretStatus(ctx, schemaName, providerName)
	return set
}

// oauthClientSecretStatus is HasOAuthClientSecret that also says whether
// the answer is known: a vault read that fails (e.g. a Team project's
// dedicated database refused, #689) is "unknown", not "not set". No vault
// configured at all is a known "not set".
func (s *TenantService) oauthClientSecretStatus(ctx context.Context, schemaName, providerName string) (set, known bool) {
	if s.secrets == nil || !s.secrets.Configured() {
		return false, true
	}
	has, err := s.secrets.HasRaw(ctx, schemaName, oauthSecretVaultKey(providerName))
	if err != nil {
		return false, false
	}
	return has, true
}

// rateLimitsUnchanged reports whether rl equals the project's stored
// rate_limits (compared as JSON). Any read error counts as changed, so
// the caller validates.
func (s *TenantService) rateLimitsUnchanged(ctx context.Context, projectID string, rl *RateLimits) bool {
	if rl == nil {
		return true
	}
	var stored []byte
	if err := s.pool.QueryRow(ctx,
		`SELECT auth_config->'rate_limits' FROM projects WHERE id = $1`, projectID,
	).Scan(&stored); err != nil || len(stored) == 0 {
		return false
	}
	var storedRL RateLimits
	if err := json.Unmarshal(stored, &storedRL); err != nil {
		return false
	}
	a, errA := json.Marshal(storedRL)
	b, errB := json.Marshal(rl)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// upgradeRunning reports whether project_upgrades has a live row for the
// project, or a paid upgrade checkout isn't finished. project_upgrades is readable on the developer pool only (000117).
func (s *TenantService) upgradeRunning(ctx context.Context, projectID string) (bool, error) {
	var upgrading bool
	err := s.upgradesPool().QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.project_upgrades
		  WHERE project_id = $1 AND state IN ('requested', 'provisioning', 'copying', 'cutting_over', 'rolling_back'))
		     -- a paid upgrade not finished (upgrade_checkouts, 000191): its
		     -- payment would be stranded with nothing to move
		     OR EXISTS (SELECT 1 FROM public.upgrade_checkouts
		  WHERE project_id = $1 AND state IN ('paid', 'upgrading', 'swap_pending', 'rollback_pending'))`,
		projectID).Scan(&upgrading)
	return upgrading, err
}

// upgradesPool is the pool that can read and write project_upgrades.
func (s *TenantService) upgradesPool() *pgxpool.Pool {
	if s.developerPool != nil {
		return s.developerPool
	}
	return s.pool
}
