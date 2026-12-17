// Package dbprovider abstracts over managed Postgres providers used
// for Team-tier (and Legal-Team-tier) projects. Every project on
// those tiers gets its own dedicated instance rather than a schema on
// the base cluster (see CLAUDE.md for the shared-cluster model that
// Free + Pro tiers use).
//
// Scaleway managed PG (fr-par) is the initial implementation. The
// registry allows for other EU-headquartered providers (Aiven FI,
// OVHcloud FR, CleverCloud FR, self-hosted) as follow-ups. US-owned
// providers are refused at registration time — Eurobase's value
// proposition is EU sovereignty; a US provider (Neon, RDS,
// Supabase-hosted, GCP Cloud SQL) would break the story customers
// are paying for.
//
// M1 of the Team-tier plan (docs: milestone #2 on GitHub, plan at
// ~/.claude/plans/zazzy-booping-fountain.md).
package dbprovider

import (
	"context"
	"time"
)

// State is the lifecycle state of a managed-PG instance as reported
// by the underlying provider. Callers map it to
// project_databases.state.
type State string

const (
	StateProvisioning State = "provisioning"
	StateActive       State = "active"
	StateRestoring    State = "restoring"
	StateFailed       State = "failed"
	StateDeleting     State = "deleting"
	// StateStandby is an upgrade's new instance before cutover: created,
	// bootstrapped and being filled, but not the project's database yet.
	// Every route finds a project's database by a row in provisioning /
	// active / restoring, so nothing serves traffic from it; the keepers
	// read active rows only. The upgrade worker flips it to active at
	// cutover (#685).
	StateStandby State = "standby"
	// StateUnknown is returned when the provider reports a state we
	// don't recognise. Callers should treat it as a transient warning
	// and retry Health() with backoff rather than as terminal.
	StateUnknown State = "unknown"
)

// Instance describes a live managed-PG instance owned by a Team-tier
// project. The provider is the only source of truth for ProviderID
// and lifecycle state; the rest is bookkeeping we mirror into
// project_databases.
//
// Password is returned in plaintext exactly once — at Provision time,
// where the caller immediately seals it before writing the row. Every
// subsequent read of an Instance leaves the field empty.
type Instance struct {
	ProviderID string
	Host       string
	Port       int
	DBName     string
	Username   string
	Password   string
	State      State
	Region     string
	CreatedAt  time.Time
	// Encrypted: the provider reports encryption at rest on for the
	// instance's storage. Every Team instance must have it
	// (EnableEncryption when a provider created one without).
	Encrypted bool
	// Settled: the provider reports the instance idle and ready (Scaleway
	// status "ready"), not restarting or reconfiguring. StateActive also
	// covers a restart in progress.
	Settled bool
	// VolumeBytes: size of the instance's storage volume as the provider
	// reports it (0 when unknown). The disk-usage check compares the
	// database size with it.
	VolumeBytes int64
}

// Snapshot is a point-in-time backup on the provider side. Retention
// is provider-defined by default (Scaleway RDB does daily backups
// with 7-day retention on the default plan); on-demand snapshots
// carry an ExpiresAt that the caller sets from
// plan_limits.backup_retention_days.
type Snapshot struct {
	ProviderID string
	InstanceID string
	Name       string
	SizeMB     int64
	CreatedAt  time.Time
	ExpiresAt  time.Time
	Kind       SnapshotKind
}

// SnapshotKind distinguishes scheduled provider backups from
// user-triggered on-demand backups. Used by the UI in M3 to badge
// the two differently.
type SnapshotKind string

const (
	SnapshotKindScheduled SnapshotKind = "scheduled"
	SnapshotKindOnDemand  SnapshotKind = "ondemand"
)

// ProvisionOpts is the caller-supplied set of provisioning inputs.
// SKU / node size / storage are provider-scoped — the Provider
// implementation picks a sensible default from the Size hint.
//
// M1 is single-region (fr-par); region is baked into the Provider
// implementation at construction time (Scaleway.defaultRegion),
// not passed per-call. Multi-region will need to thread region
// through EVERY method on the interface — not just Provision — so
// a plain `Region` field here would be misleading.
type ProvisionOpts struct {
	// ProjectID is the Eurobase project UUID; used to name the
	// instance so it's identifiable in the provider's dashboard.
	ProjectID string
	// Slug is the project slug — human-readable component of the
	// provider-side instance name.
	Slug string
	// Size is a coarse hint: SizeSmall (dev), SizeMedium (default),
	// SizeLarge. Providers map this to their own SKU catalogue.
	Size Size
	// IdempotencyKey, when non-empty, is sent to the provider so a
	// retry (River backoff, transient DB blip) lands on the same
	// instance rather than spinning up a duplicate billed resource.
	// Callers should use a deterministic value keyed on the job or
	// project — e.g. `provision-<job.ID>`. Empty is legal but not
	// recommended in production.
	IdempotencyKey string
}

// SnapshotOpts carries provider-side backup options — currently
// just the retention window. Passed to Provider.Snapshot so the
// application layer (which knows the tenant's plan) can dictate
// how long an on-demand backup persists at the provider.
//
// Retention is duration-typed, not a timestamp, so a lagging
// clock between the caller and the provider doesn't skew expiry.
// Providers translate to whatever their API expects (Scaleway
// takes an absolute expires_at derived from now + Retention).
//
// Zero Retention is a "provider default" signal — meaningful in
// dev / tests, but a real hazard in production because on-demand
// backups then accumulate indefinitely and bill storage forever.
// Handlers must pass a plan-derived Retention.
type SnapshotOpts struct {
	Retention time.Duration

	// Tag is an optional user-provided label attached to an on-demand
	// snapshot ("pre-migration-v2", "before-cleanup"). Persisted in
	// backup_snapshots.tag by the caller for display in the console.
	// Providers embed the tag in the provider-side snapshot name so
	// it's also visible in the Scaleway console, prefixed with the
	// eurobase-ondemand-<hex>- machine ID. Empty string = no tag.
	//
	// Handler-layer validation: ≤64 chars, printable characters only
	// (see internal/tenant/backup_handlers.go HandleCreateBackup).
	Tag string
}

// SetBackupScheduleOpts is the input to Provider.SetBackupSchedule.
// FrequencyHours is the interval between scheduled backups (24 for
// daily, matching Scaleway RDB's default cadence). RetentionDays is
// how long the provider keeps each scheduled backup before deletion.
//
// Callers should derive RetentionDays from
// plan_limits.backup_retention_days — the same source
// HandleCreateBackup uses for on-demand snapshots, so both paths
// enforce the same tenant-visible promise.
//
// Zero RetentionDays is a "provider default" signal — legal at the
// provider layer for dev/tests but a production hazard, since the
// whole point of this method is to end reliance on undocumented
// provider defaults. Callers MUST supply a positive value; the
// provision worker + reconcile sweeper both refuse to call with
// retention <= 0 (matches #456's HandleCreateBackup floor).
type SetBackupScheduleOpts struct {
	FrequencyHours int
	RetentionDays  int
}

// Size is a coarse hint mapped to provider SKUs at Provision time.
type Size string

const (
	SizeSmall Size = "small"
	// SizeDev is Pro+'s instance (Scaleway db-dev-s, 2 vCPU / 2 GB, no HA)
	// with a 30 GB volume.
	SizeDev Size = "dev"
	// SizeStandard is the Team default (#1055): a production node class
	// (Scaleway db-play2-nano, 2 vCPU / 4 GB, HA-capable).
	SizeStandard Size = "standard"
	SizeMedium   Size = "medium"
	SizeLarge    Size = "large"
)

// DefaultTeamSize is the instance size every Team / Legal-Team project gets
// — at project creation and on a Pro→Team upgrade alike (#682). Standard =
// Scaleway db-play2-nano (#1055): a production node class that can run HA,
// unlike db-dev-s (SizeSmall, the development tier), which Team used
// before. Existing instances keep their node until resized.
const DefaultTeamSize = SizeStandard

// SizeForPlan is the instance size a new project on plan gets (create
// and provisioning retry): SizeDev for Pro+, DefaultTeamSize otherwise.
func SizeForPlan(plan string) Size {
	if plan == "pro_plus" {
		return SizeDev
	}
	return DefaultTeamSize
}

// Connection budget on a dedicated instance (#682). Scaleway's PostgreSQL
// max_connections default is 100 on every engine version and node type
// (not hot-configurable on db-dev-s; db-play2-nano defaults to 150); the
// budget below is sized for 100.
const (
	// ReadonlyConnLimit caps eurobase_readonly (the read-only URL on the
	// console Connection page: BI tools, dashboards).
	ReadonlyConnLimit = 10
)

// RestoreTargetOpts shapes the instance a snapshot is restored into.
type RestoreTargetOpts struct {
	// ProjectID tags the new instance like Provision does.
	ProjectID string
	// OwnerPassword is the password the new instance's owner login
	// (eurobase_owner) is created with: the SOURCE instance's, so the
	// sealed credential the project already has keeps working on the
	// restored database, whatever the restore does to the role.
	OwnerPassword string
	// IdempotencyKey: see ProvisionOpts.IdempotencyKey.
	IdempotencyKey string
}

// Provider is the interface every managed-PG backend implements.
// Six methods, in dependency order: provision, snapshot, list,
// restore, delete, health. All are context-aware; all return typed
// errors (see errors.go).
type Provider interface {
	// Name returns the stable identifier used in the registry and in
	// project_databases.provider (e.g. "scaleway"). Must be on the
	// EU-only allow-list (see registry.MustBeEU).
	Name() string

	// Provision creates a fresh instance. Returns once the provider
	// has assigned a resource ID; the instance may still be spinning
	// up (callers poll Health() to reach StateActive).
	Provision(ctx context.Context, opts ProvisionOpts) (*Instance, error)

	// Snapshot triggers an on-demand backup of an existing instance.
	// Returns the provider-assigned snapshot; snapshot itself may
	// still be running (call ListSnapshots to check state).
	//
	// opts.Retention sets the desired provider-side expiry (Scaleway
	// honours this via the /backups create request's expires_at
	// field). Zero means "provider default" — do NOT rely on this
	// path in production; without a caller-supplied retention,
	// on-demand backups accumulate on Scaleway indefinitely and
	// bill storage forever.
	Snapshot(ctx context.Context, instanceID string, opts SnapshotOpts) (*Snapshot, error)

	// ListSnapshots enumerates every snapshot (scheduled +
	// on-demand) for an instance. Pagination is handled internally.
	ListSnapshots(ctx context.Context, instanceID string) ([]Snapshot, error)

	// CreateRestoreTarget creates a NEW, empty instance shaped like
	// the source (node type, volume type, a volume at least as large,
	// encryption at rest) for a snapshot to be restored into. Never
	// touches the source. The instance may still be starting (poll
	// Describe); the caller restores into it with RestoreSnapshot and
	// manages the cutover (restore worker + superseded_by).
	CreateRestoreTarget(ctx context.Context, sourceInstanceID string, opts RestoreTargetOpts) (*Instance, error)

	// RestoreSnapshot starts restoring a snapshot into the project
	// database on targetInstanceID (an instance from
	// CreateRestoreTarget, ready). Asynchronous: poll SnapshotRestoring.
	RestoreSnapshot(ctx context.Context, snapshotID, targetInstanceID string) error

	// SnapshotRestoring reports whether a restore from the snapshot is
	// still running. An error state of the snapshot is returned as an
	// error.
	SnapshotRestoring(ctx context.Context, snapshotID string) (bool, error)

	// Delete removes an instance. Idempotent — a 404 is not an
	// error. Provider-side may schedule delayed deletion (Scaleway
	// keeps deleted instances in cold storage for a short window);
	// the Instance is gone from the caller's view immediately.
	Delete(ctx context.Context, instanceID string) error

	// EnableEncryption switches on encryption at rest for an instance
	// that runs without it. Asynchronous on the provider side (the
	// instance restarts briefly); callers poll Describe until
	// Instance.Encrypted. Only for instances not yet serving a customer:
	// on a live one it means short interruptions.
	EnableEncryption(ctx context.Context, instanceID string) error

	// Health reports current lifecycle state without side effects.
	// Returns StateUnknown on unfamiliar provider states so callers
	// can distinguish transient confusion from terminal failure.
	Health(ctx context.Context, instanceID string) (State, error)

	// Describe returns the full Instance — state, endpoint,
	// username, region, creation time. Password is not returned
	// (never persisted plaintext beyond the Provision return).
	// Used by the provisioning worker to grab the current
	// host/port right at the state=active transition, since some
	// providers populate the endpoint only at that moment.
	Describe(ctx context.Context, instanceID string) (*Instance, error)

	// SetBackupSchedule configures the provider's automatic backup
	// cadence + retention for the instance. Called once at
	// provision time and re-called by the reconcile sweeper for any
	// row where project_databases.backup_schedule_applied_at IS NULL
	// (covers pre-#457 rows + failed inline calls at provision).
	//
	// Idempotent — Scaleway accepts the same schedule value on
	// repeat calls without side effects, so the sweeper can retry
	// safely without a pre-check.
	//
	// This method is what #457 wired up to end reliance on
	// undocumented Scaleway defaults for scheduled backups —
	// prior to it, we called neither this endpoint nor set a
	// backup schedule at all.
	SetBackupSchedule(ctx context.Context, instanceID string, opts SetBackupScheduleOpts) error
}

// PasswordRotator is an optional capability providers CAN implement
// to support direct-DATABASE_URL credential rotation (Team-tier M4).
// Kept as a distinct interface (rather than a required Provider
// method) so a future stub / self-hosted provider can omit it
// without breaking the base Provider contract.
//
// Callers should type-assert on this interface and return 501 if
// the provider doesn't implement it.
type PasswordRotator interface {
	// RotatePassword sets a new password for `username` on
	// `instanceID`. Implementations must invalidate old
	// credentials immediately on the provider side. Success
	// guarantees the new password is live — the caller then
	// re-seals and writes it to project_databases.
	RotatePassword(ctx context.Context, instanceID, username, newPassword string) error
}

// PrivilegeGranter is an optional capability providers CAN implement
// so the bootstrap flow can grant CONNECT + DB-level privileges via
// the provider's control-plane instead of via SQL. Needed by
// providers whose managed database is not owned by the customer-
// visible admin user — Scaleway RDB is one: the `rdb` database is
// owned by `_rdb_superadmin`, so `GRANT CONNECT` from an
// eurobase_owner session is a silent WARNING-not-error no-op. The
// provider's control-plane runs the grant as its superadmin,
// bypassing the ownership limitation.
//
// Providers where the customer admin genuinely owns the DB
// (self-hosted, vanilla docker PG) don't need this — SQL grants
// suffice — and can omit the interface.
//
// Permission values MUST be one of "all" | "readwrite" | "readonly"
// | "none" — providers are free to map these to whatever their API
// expects (Scaleway's API uses these exact strings).
type PrivilegeGranter interface {
	SetPrivilege(ctx context.Context, instanceID, databaseName, userName, permission string) error
}
