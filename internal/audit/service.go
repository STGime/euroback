// Package audit provides a lightweight audit trail for sensitive platform
// operations. Log entries are written to public.audit_log and surfaced in
// the console's Compliance → Audit Log tab.
package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Action constants used across the codebase.
const (
	ActionAuthConfigUpdated   = "auth_config.updated"
	ActionAPIKeysRegenerated  = "api_keys.regenerated"
	ActionAPISecretKeyRotated = "api_keys.secret_rotated"
	ActionProjectCreated      = "project.created"
	ActionProjectDeleted      = "project.deleted"
	// Ownership transfer (#846): initiated by the current owner, accepted
	// by the recipient, or cancelled before acceptance.
	ActionTransferInitiated    = "project.transfer_initiated"
	ActionOwnershipTransferred = "project.ownership_transferred"
	ActionTransferCancelled    = "project.transfer_cancelled"
	ActionVaultSecretSet       = "vault.secret_set"
	ActionVaultSecretUpdated   = "vault.secret_updated"
	ActionVaultSecretDeleted   = "vault.secret_deleted"
	ActionVaultSecretAccessed  = "vault.secret_accessed"
	ActionVaultRekeyed         = "vault.rekeyed"
	ActionOAuthSecretSet       = "oauth.secret_set"
	ActionDataExported         = "data.exported"
	ActionMemberInvited        = "member.invited"
	ActionMemberRemoved        = "member.removed"
	ActionMemberRoleChanged    = "member.role_changed"
	ActionFunctionCreated      = "function.created"
	ActionFunctionDeleted      = "function.deleted"
	ActionAllowlistAdded       = "allowlist.added"
	ActionAllowlistRemoved     = "allowlist.removed"
	ActionBlockedDomainAdded   = "blocked_domain.added"
	ActionBlockedDomainRemoved = "blocked_domain.removed"
	ActionCustomDomainAdded    = "custom_domain.added"
	ActionCustomDomainRemoved  = "custom_domain.removed"
	ActionCustomDomainVerified = "custom_domain.verified"
	// ActionAllowlistEmailed is the legacy action for the pre-widening
	// send flow that only reached rows on public.platform_allowlist.
	// Retained so historical audit rows keep parsing; new sends log
	// ActionBroadcastEmailed instead.
	ActionAllowlistEmailed = "allowlist.emailed"
	// ActionBroadcastEmailed covers the widened audience (allowlist ∪
	// platform_users, deduped by lower(email)). Distinct from the
	// legacy action so an operator can filter historical narrow sends
	// separately from broadcast sends.
	ActionBroadcastEmailed = "broadcast.emailed"
	// Team-tier closed-beta grants (Team-tier M2, milestone #2).
	// Superadmin flips team_beta_access on a specific platform_user
	// so they can create Team-tier projects during the closed beta.
	ActionTeamBetaGranted     = "team_beta.granted"
	ActionTeamBetaRevoked     = "team_beta.revoked"
	ActionUserSuspended       = "user.suspended"
	ActionUserUnsuspended     = "user.unsuspended"
	ActionProjectSuspended    = "project.suspended"
	ActionProjectUnsuspended  = "project.unsuspended"
	ActionProjectBetaExtended = "project.beta_extended"

	// Upgrade onto a database of its own (#685), written by the upgrade
	// worker: started (past the checks), live (cut over) or failed
	// (before cutover; the project stays on the shared cluster).
	ActionProjectUpgradeStarted = "project.upgrade.started"
	ActionProjectUpgradeLive    = "project.upgrade.live"
	ActionProjectUpgradeFailed  = "project.upgrade.failed"

	// ActionUserDeleted is emitted when a superadmin deletes a
	// platform user + all of their projects via
	// DELETE /platform/admin/users/{id} (superadmin-only). The
	// self-service path (POST /platform/auth/account/delete)
	// requires the caller to delete their projects first, so it
	// doesn't need its own audit action — the individual project
	// deletes are already logged. This action captures the "ops
	// swept a signup + everything they had" case, which the
	// self-service path can't do.
	ActionUserDeleted = "user.deleted"

	// A project's end users (its app's accounts, not platform users),
	// changed by an admin from the console or by the project's server
	// with the secret key (/v1/auth/admin/users). Key-authenticated
	// entries carry metadata via=secret_key and no actor id.
	ActionEndUserCreated     = "end_user.created"
	ActionEndUserUpdated     = "end_user.updated"
	ActionEndUserDeleted     = "end_user.deleted"
	ActionEndUserSuspended   = "end_user.suspended"
	ActionEndUserUnsuspended = "end_user.unsuspended"
	ActionEndUserPasswordSet = "end_user.password_set"
	ActionEndUserSignedOut   = "end_user.signed_out"

	// Legal-Team-tier closed-beta grants (Team-tier M2b).
	// Separate flag from team_beta_access — Legal Team is a premium
	// tier bundling the German legal-tech compliance pack (§203 /
	// §43e docs, retention holds, GoBD export, 10y audit retention).
	ActionLegalTeamBetaGranted = "legal_team_beta.granted"
	ActionLegalTeamBetaRevoked = "legal_team_beta.revoked"
	ActionProPlusAccessGranted = "pro_plus_access.granted"
	ActionProPlusAccessRevoked = "pro_plus_access.revoked"

	// Retention-hold lifecycle (M2b, hard blocker #3).
	// Written every time a Legal-Team tenant places, revokes, or
	// lets expire a retention hold. Cross-refs into audit_log so
	// the DSAR "retained not exported" reason is verifiable.
	ActionRetentionHoldPlaced  = "retention_hold.placed"
	ActionRetentionHoldRevoked = "retention_hold.revoked"
	ActionRetentionHoldExpired = "retention_hold.expired"

	// Storage-retention-policy lifecycle (M2b follow-on, #330).
	// Per-prefix WORM policy set / removed by a Legal-Team operator.
	// Object-lock enforcement itself is silent (Scaleway refuses the
	// delete); these events cover the policy management surface.
	ActionStorageRetentionPolicySet     = "storage_retention_policy.set"
	ActionStorageRetentionPolicyRemoved = "storage_retention_policy.removed"

	// SIEM export destination lifecycle (#353). Customer-facing
	// SIEM sinks (webhook / syslog) get their own audit trail so a
	// regulator can verify that a "we're forwarding your audit log
	// to $VENDOR" claim matches when the destination was actually
	// registered / disabled / changed.
	ActionAuditExportDestinationCreated = "audit_export_destination.created"
	ActionAuditExportDestinationUpdated = "audit_export_destination.updated"
	ActionAuditExportDestinationRemoved = "audit_export_destination.removed"

	// GoBD export (M2b, hard blocker #4). Distinct from
	// ActionExportRequested so operators can grep tax-audit
	// exports separately from DSAR exports.
	ActionGoBDExportRequested = "compliance.gobd_export.requested"

	// Staff secrecy declarations (M2b, hard blocker #1).
	ActionStaffSecrecyDeclarationAdded   = "staff_secrecy.declaration_added"
	ActionStaffSecrecyDeclarationRevoked = "staff_secrecy.declaration_revoked"
	// Compliance / DSAR export lifecycle. Closes #100. Tenant +
	// per-user exports run on the platform admin path; self-serve
	// is an end-user-initiated export of their own data.
	ActionExportRequested     = "compliance.export.requested"
	ActionExportSelfRequested = "compliance.export.self_requested"
	ActionExportCompleted     = "compliance.export.completed"
	ActionExportFailed        = "compliance.export.failed"

	// Breach register lifecycle — Closes #172. Every write to
	// public.breach_register also emits an audit_log entry so a tampered
	// register can be cross-checked against the chained audit log.
	ActionBreachOpened             = "breach.opened"
	ActionBreachUpdated            = "breach.updated"
	ActionBreachNotifiedCustomers  = "breach.notified_customers"
	ActionBreachNotifiedAuthority  = "breach.notified_authority"
	ActionBreachNotifiedSubjects   = "breach.notified_subjects"
	ActionBreachClosed             = "breach.closed"
	ActionBreachSubjectsIdentified = "breach.subjects_identified"

	// MCP server lifecycle — Closes #165. The platform SQL handler
	// can be called either from the console (full access) or via
	// the MCP server's runSQL tool (read-only by default). The
	// audit-log entry distinguishes them via metadata.source='mcp'
	// so operators can filter for MCP-origin traffic and notice
	// unusual patterns (e.g. a Cursor session that queried
	// `vault_secrets` before the policy gated it).
	ActionMCPSQLExecuted         = "mcp.sql.executed"
	ActionMCPSQLRejectedReadOnly = "mcp.sql.rejected_write_in_readonly"

	// Team-tier direct-DATABASE_URL surface (M4).
	// Every URL view is audited so an operator can see who fetched
	// the connection string and when — the URL is a bearer credential
	// once revealed. Rotation is audited separately so ops can
	// confirm password changes landed.
	ActionConnectionURLViewed         = "team.connection.url_viewed"
	ActionConnectionURLRotated        = "team.connection.url_rotated"
	ActionConnectionRetryProvisioning = "team.connection.retry_provisioning"

	// Console passkey MFA (#621). Platform-level (project_id NULL →
	// global chain). Sign-in entries carry metadata.mode =
	// "passkey" (username-less) | "password_step_up".
	ActionPasskeyRegistered      = "platform_auth.passkey_registered"
	ActionPasskeyRemoved         = "platform_auth.passkey_removed"
	ActionPasskeySignIn          = "platform_auth.passkey_signin"
	ActionPasskeySignInFailed    = "platform_auth.passkey_signin_failed"
	ActionPasskeysClearedByReset = "platform_auth.passkeys_cleared_by_reset"
)

// Entry represents a single audit log row.
type Entry struct {
	ID         string          `json:"id"`
	ProjectID  *string         `json:"project_id"`
	ActorID    *string         `json:"actor_id"`
	ActorEmail string          `json:"actor_email"`
	Action     string          `json:"action"`
	TargetType *string         `json:"target_type"`
	TargetID   *string         `json:"target_id"`
	Metadata   json.RawMessage `json:"metadata"`
	IPAddress  *string         `json:"ip_address"`
	CreatedAt  time.Time       `json:"created_at"`
}

// ListParams controls filtering and pagination for audit log queries.
type ListParams struct {
	Limit  int
	Offset int
	Action string // optional: filter to a specific action
}

// ListResult is the paginated response from List.
type ListResult struct {
	Entries []Entry `json:"entries"`
	Total   int     `json:"total"`
}

// Service provides audit log read/write operations.
type Service struct {
	pool *pgxpool.Pool
}

// NewService creates a new audit service.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// Log writes an audit entry. This is fire-and-forget: errors are logged but
// never returned to the caller, because audit failures must not break the
// operation being audited.
func (s *Service) Log(ctx context.Context, projectID, actorID, actorEmail, action string, opts ...LogOption) {
	o := logOptions{}
	for _, fn := range opts {
		fn(&o)
	}

	if patID, _ := ctx.Value(patCtxKey{}).(string); patID != "" {
		// A copy: the caller's map isn't ours to change.
		m := make(map[string]interface{}, len(o.metadata)+1)
		for k, v := range o.metadata {
			m[k] = v
		}
		if _, set := m["pat_id"]; !set {
			m["pat_id"] = patID
		}
		o.metadata = m
	}

	metaJSON := []byte("{}")
	if o.metadata != nil {
		if b, err := json.Marshal(o.metadata); err == nil {
			metaJSON = b
		}
	}

	// The row is linked into a per-project hash chain (migration 000058).
	// row_hash = SHA-256(prev_hash || canonical(row)), prev_hash = the
	// current chain head's hash. To keep the read-head-then-append atomic
	// under concurrent writes, serialize per-project with a transaction
	// advisory lock; the hash itself is computed in SQL by
	// public.audit_row_hash so it is byte-identical to Verify().
	//
	// Trade-off vs the previous single Exec: audited write latency is now
	// lock-bound per project — a burst of audited operations on the same
	// project serializes. Acceptable because audit writes are low-frequency
	// (sensitive admin actions), not a hot path.
	chainKey := projectID
	if chainKey == "" {
		chainKey = "__global__" // NULL-project rows share one chain
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		slog.Error("audit log write failed", "action", action, "project_id", projectID, "actor", actorEmail, "error", err)
		return
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, chainKey); err != nil {
		slog.Error("audit log write failed (lock)", "action", action, "project_id", projectID, "error", err)
		return
	}

	_, err = tx.Exec(ctx,
		`INSERT INTO public.audit_log
		   (project_id, actor_id, actor_email, action, target_type, target_id, metadata, ip_address, created_at, prev_hash, row_hash)
		 SELECT v.project_id, v.actor_id, v.actor_email, v.action, v.target_type, v.target_id, v.metadata, v.ip_address, v.created_at,
		        p.h,
		        public.audit_row_hash(p.h, v.project_id, v.actor_id, v.actor_email, v.action,
		                              v.target_type, v.target_id, v.metadata, v.ip_address, v.created_at)
		 FROM (
		     SELECT NULLIF($1,'')::uuid AS project_id, NULLIF($2,'')::uuid AS actor_id,
		            $3::text AS actor_email, $4::text AS action, $5::text AS target_type,
		            $6::text AS target_id, $7::jsonb AS metadata, $8::text AS ip_address, now() AS created_at
		 ) v
		 LEFT JOIN LATERAL (
		     SELECT row_hash AS h FROM public.audit_log
		     WHERE project_id IS NOT DISTINCT FROM NULLIF($1,'')::uuid
		     ORDER BY seq DESC LIMIT 1
		 ) p ON true`,
		projectID, actorID, actorEmail, action,
		o.targetType, o.targetID, metaJSON, o.ipAddress,
	)
	if err != nil {
		slog.Error("audit log write failed",
			"action", action,
			"project_id", projectID,
			"actor", actorEmail,
			"error", err,
		)
		return
	}

	if err := tx.Commit(ctx); err != nil {
		slog.Error("audit log write failed (commit)", "action", action, "project_id", projectID, "error", err)
	}
}

// List returns paginated audit entries for a project.
func (s *Service) List(ctx context.Context, projectID string, params ListParams) (*ListResult, error) {
	if params.Limit <= 0 || params.Limit > 200 {
		params.Limit = 50
	}

	// Count total.
	countQ := `SELECT count(*) FROM public.audit_log WHERE project_id = $1`
	args := []interface{}{projectID}
	if params.Action != "" {
		countQ += ` AND action = $2`
		args = append(args, params.Action)
	}
	var total int
	if err := s.pool.QueryRow(ctx, countQ, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count audit entries: %w", err)
	}

	// Fetch page.
	dataQ := `SELECT id, project_id, actor_id, actor_email, action,
	                 target_type, target_id, COALESCE(metadata, '{}'::jsonb),
	                 ip_address, created_at
	          FROM public.audit_log
	          WHERE project_id = $1`
	dataArgs := []interface{}{projectID}
	if params.Action != "" {
		dataQ += ` AND action = $2`
		dataArgs = append(dataArgs, params.Action)
	}
	dataQ += fmt.Sprintf(` ORDER BY created_at DESC LIMIT %d OFFSET %d`, params.Limit, params.Offset)

	rows, err := s.pool.Query(ctx, dataQ, dataArgs...)
	if err != nil {
		return nil, fmt.Errorf("query audit entries: %w", err)
	}
	defer rows.Close()

	entries := make([]Entry, 0)
	for rows.Next() {
		var e Entry
		if err := rows.Scan(
			&e.ID, &e.ProjectID, &e.ActorID, &e.ActorEmail, &e.Action,
			&e.TargetType, &e.TargetID, &e.Metadata, &e.IPAddress, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan audit entry: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audit entries: %w", err)
	}

	return &ListResult{Entries: entries, Total: total}, nil
}

// logOptions holds optional fields set via LogOption funcs.
type logOptions struct {
	targetType *string
	targetID   *string
	metadata   map[string]interface{}
	ipAddress  *string
}

// ── Context helpers ──
// The audit service is stored in the request context by the router so that
// any handler can call audit.FromContext(ctx).Log(...) without needing the
// service injected into its constructor.

type ctxKey struct{}
type actorCtxKey struct{}

type actor struct {
	ID    string
	Email string
}

// WithContext stores the audit service in the context.
func WithContext(ctx context.Context, svc *Service) context.Context {
	return context.WithValue(ctx, ctxKey{}, svc)
}

// WithActor stores the authenticated actor's ID and email in the context
// so downstream packages (like query) can emit audit entries without
// importing the auth package. Called by the platform auth middleware
// or the audit injection middleware in the router.
func WithActor(ctx context.Context, id, email string) context.Context {
	return context.WithValue(ctx, actorCtxKey{}, &actor{ID: id, Email: email})
}

type patCtxKey struct{}

// WithActorToken records the personal access token the request used (#702),
// so audit entries show which token — e.g. which MCP tool — acted. Log adds
// it to the entry's metadata as pat_id (inside the hash chain).
func WithActorToken(ctx context.Context, patID string) context.Context {
	if patID == "" {
		return ctx
	}
	return context.WithValue(ctx, patCtxKey{}, patID)
}

// ActorTokenFromContext returns the personal access token ID recorded by
// WithActorToken, or "" for a console session.
func ActorTokenFromContext(ctx context.Context) string {
	id, _ := ctx.Value(patCtxKey{}).(string)
	return id
}

// ActorFromContext retrieves the actor ID and email from the context.
// Returns empty strings if not set.
func ActorFromContext(ctx context.Context) (id, email string) {
	a, _ := ctx.Value(actorCtxKey{}).(*actor)
	if a == nil {
		return "", ""
	}
	return a.ID, a.Email
}

// FromContext retrieves the audit service from the context. Returns nil if
// not set — callers must nil-check before calling Log.
func FromContext(ctx context.Context) *Service {
	svc, _ := ctx.Value(ctxKey{}).(*Service)
	return svc
}

// LogOption configures optional fields on an audit log entry.
type LogOption func(*logOptions)

// WithTarget sets the target_type and target_id on the entry (e.g. "api_key", "abc-123").
func WithTarget(targetType, targetID string) LogOption {
	return func(o *logOptions) {
		o.targetType = &targetType
		o.targetID = &targetID
	}
}

// WithMetadata attaches arbitrary key-value pairs to the entry.
func WithMetadata(m map[string]interface{}) LogOption {
	return func(o *logOptions) {
		o.metadata = m
	}
}

// WithIP records the client IP address.
func WithIP(ip string) LogOption {
	return func(o *logOptions) {
		if ip != "" {
			o.ipAddress = &ip
		}
	}
}
