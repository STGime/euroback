package dbprovider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// ScaleawyConfig — typo-guard: use ScalewayConfig.

// ScalewayConfig carries the settings NewScaleway needs.
//
// Endpoints target Scaleway's RDB (Relational Database) v1 API. The
// client is a straight HTTP wrapper — no SDK — so the dependency
// footprint stays small and mocking with httptest is trivial.
//
// Reference: https://www.scaleway.com/en/developers/api/managed-database-postgre-mysql/
type ScalewayConfig struct {
	// SecretKey is the Scaleway secret-key used in the X-Auth-Token
	// header. Empty is legal at construction time — the client will
	// refuse every request with ErrUnauthorized without hitting the
	// network, matching the vault + mollie packages' shape.
	SecretKey string

	// ProjectID is the Scaleway project UUID (NOT the Eurobase
	// project ID) that new instances are provisioned into. All
	// Team-tier managed-PG instances land under a single Scaleway
	// project so billing + IAM are unified.
	ProjectID string

	// Region is the Scaleway region (e.g. "fr-par"). Locked to
	// fr-par for M1 but passed through per-instance in ProvisionOpts.
	// If empty, provisioning defaults to fr-par.
	DefaultRegion string

	// BaseURL is the Scaleway API root. Left empty in production
	// (defaults to https://api.scaleway.com); set in tests to point
	// at an httptest server. Trailing slash is trimmed.
	BaseURL string

	// HTTPClient lets tests inject a client with a fake transport.
	// Nil uses a client with a 30-second timeout — provisioning
	// calls are async so the response is fast, but the polling
	// margin is generous.
	HTTPClient *http.Client
}

// Scaleway implements Provider against Scaleway's RDB v1 API.
type Scaleway struct {
	secretKey     string
	projectID     string
	defaultRegion string
	baseURL       string
	httpClient    *http.Client
}

const (
	scalewayDefaultBaseURL = "https://api.scaleway.com"
	// scalewayEngine pins the Scaleway RDB engine version for
	// freshly-provisioned Team-tier / Legal-Team instances. Existing
	// instances stay on their original major — Scaleway major
	// upgrades are a per-instance ops task (their
	// `upgrade-postgresql` action), not driven by this constant.
	//
	// Policy: keep in sync with the newest PostgreSQL-N that the RLS
	// CI harness validates against. Both today:
	//   * .github/workflows/rls-isolation.yml → services.postgres.image
	//   * scripts/ops/run-dedicated-rls-test.sh → PG_IMAGE default
	// Bump this constant and both harness images together — that
	// keeps CI/prod parity as the invariant. The RLS suite is what
	// proves the version's policy grants/RLS shape works; provisioning
	// on a version CI hasn't exercised is how the previous 15/16
	// split ended up silently mismatched. Scaleway lists newer
	// engines at /rdb/v1/regions/fr-par/database-engines (17 GA as
	// of 2026), but we only move once the harness moves.
	//
	// Issue #382 tracks moving this to a self-updating runtime
	// lookup once Team-tier volume justifies the code.
	scalewayEngine = "PostgreSQL-16"
	// scalewayVolumeType — Scaleway Block Storage IOPS-suffixed
	// class. Accepted values per the RDB v1 API docs:
	//   * lssd     — local SSD (per-node, no snapshots)
	//   * bssd     — legacy block SSD (DEPRECATED mid-2026)
	//   * sbs_5k   — Scaleway Block Storage, 5k IOPS class
	//   * sbs_15k  — Scaleway Block Storage, 15k IOPS class
	//
	// The bssd deprecation error was misleading — it said
	// "Please use sbs volume type" but plain `sbs` alone is NOT an
	// accepted value; the API expects one of the IOPS-suffixed
	// forms. Sending `sbs` produced `400 volume_size: "Invalid
	// volume size"` with the argument-name pointing at the wrong
	// field (real cause: volume_type not in enum). Discovered
	// against prod worker logs for fe9fd098… after the two prior
	// fix attempts (#365 bssd→sbs, #367 binary→decimal GB).
	//
	// Picking 5k as the default: cheaper IOPS tier, no beta
	// workload has documented an IOPS need above it. A customer
	// asking for 15k is the trigger for the #366 env-config
	// follow-up — code shape doesn't need to change.
	scalewayVolumeType = "sbs_5k"
	// restoreDatabaseName is the database a snapshot is restored into
	// on the target instance: the project database every dedicated
	// instance uses (mapScalewayInstance's DBName, Snapshot's default).
	restoreDatabaseName = "rdb"
	// scalewayDefaultDB is the maintenance database Scaleway creates
	// on every RDB instance. Also used as the DBName on our Instance
	// returns; app DBs are created via CREATE DATABASE later.
	scalewayDefaultDB = "rdb"
	// scalewayMaxInstanceName is Scaleway's slug limit for RDB
	// instance names. Composed names are capped to this.
	scalewayMaxInstanceName = 63
)

// scalewayNodeType maps our coarse Size hint to a Scaleway RDB node
// type. Node names below are Scaleway's SMB catalogue — check the
// dashboard for the current list before adding new sizes.
var scalewayNodeType = map[Size]string{
	SizeSmall:    "db-dev-s",      // 2 vCPU / 2 GB RAM (Scaleway API, 2026-09-26) — development tier, no HA
	SizeDev:      "db-dev-s",      // Pro+ (SizeForPlan): same node, 30 GB volume
	SizeStandard: "db-play2-nano", // 2 vCPU / 4 GB RAM, HA-capable — Team default (DefaultTeamSize, #1055)
	SizeMedium:   "db-gp-s",       // 8 vCPU / 32 GB RAM (Scaleway API, 2026-09-26) — HA-capable
	SizeLarge:    "db-gp-m",       // larger gp tier — high-traffic Team projects (check specs before use)
}

// scalewayVolumeSizeGB is the initial storage size mapped from the
// Size hint. Scaleway supports online volume resize so this is a
// starting point, not a ceiling.
//
// The Team default (SizeStandard) gets the plan's whole database quota
// (plan_limits.db_size_mb, 100 GB): quotas are alerted on, not enforced,
// so a smaller volume would let a customer inside their plan hit Postgres
// disk-full first. Other sizes keep their earlier starting volume.
// If a future dev tier lands with a real 10 GB ceiling, add it as a new
// Size, don't shrink these.
var scalewayVolumeSizeGB = map[Size]int{
	SizeSmall:    50,
	SizeDev:      30, // Pro+: plan_limits.db_size_mb is 25 GB, plus headroom
	SizeStandard: 100,
	SizeMedium:   50,
	SizeLarge:    200,
}

// NewScaleway constructs a Scaleway provider. Cheap — no network
// calls. Safe to call at server startup even when a Scaleway secret
// isn't yet configured; unconfigured clients return
// ErrUnauthorized on every method.
func NewScaleway(cfg ScalewayConfig) *Scaleway {
	s := &Scaleway{
		secretKey:     strings.TrimSpace(cfg.SecretKey),
		projectID:     strings.TrimSpace(cfg.ProjectID),
		defaultRegion: cfg.DefaultRegion,
		baseURL:       strings.TrimRight(cfg.BaseURL, "/"),
	}
	if s.baseURL == "" {
		s.baseURL = scalewayDefaultBaseURL
	}
	if s.defaultRegion == "" {
		s.defaultRegion = "fr-par"
	}
	s.httpClient = cfg.HTTPClient
	if s.httpClient == nil {
		s.httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return s
}

// Name — see Provider.
func (s *Scaleway) Name() string { return "scaleway" }

// Configured returns true if the client has a secret key + project
// ID. Callers may use this at startup to log a soft warning without
// aborting boot.
func (s *Scaleway) Configured() bool {
	return s.secretKey != "" && s.projectID != ""
}

// ── Wire shapes ────────────────────────────────────────────────────

// scalewayInstance mirrors the shape Scaleway returns for an
// instance resource. Only fields we consume are named; the rest is
// discarded by encoding/json's default behaviour.
type scalewayInstance struct {
	ID         string                    `json:"id"`
	Name       string                    `json:"name"`
	Status     string                    `json:"status"` // ready | provisioning | initializing | error | ...
	Endpoints  []scalewayEndpoint        `json:"endpoints"`
	CreatedAt  time.Time                 `json:"created_at"`
	Region     string                    `json:"region"`
	NodeType   string                    `json:"node_type"`
	Engine     string                    `json:"engine"`
	Tags       []string                  `json:"tags,omitempty"`
	InitSets   []scalewayInstanceSetting `json:"init_settings,omitempty"`
	Encryption *scalewayEncryption       `json:"encryption,omitempty"`
	Volume     *scalewayVolume           `json:"volume,omitempty"`
}

// scalewayVolume is the instance's storage volume (RDB v1 `volume`;
// size in bytes).
type scalewayVolume struct {
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// scalewayEncryption is the instance's encryption at rest (RDB v1
// `encryption.enabled`, on create and in the instance read back).
type scalewayEncryption struct {
	Enabled bool `json:"enabled"`
}

type scalewayEndpoint struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
	Name string `json:"name,omitempty"`
	// Scaleway may return either a plain IP endpoint or a load-
	// balancer hostname; the caller uses whichever is populated.
	Hostname string `json:"hostname,omitempty"`
}

type scalewayInstanceSetting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type scalewayCreateInstanceRequest struct {
	ProjectID        string   `json:"project_id"`
	Name             string   `json:"name"`
	Engine           string   `json:"engine"`
	UserName         string   `json:"user_name"`
	Password         string   `json:"password"`
	NodeType         string   `json:"node_type"`
	IsHaCluster      bool     `json:"is_ha_cluster"`
	DisableBackup    bool     `json:"disable_backup"`
	Tags             []string `json:"tags,omitempty"`
	VolumeType       string   `json:"volume_type"`
	VolumeSize       int64    `json:"volume_size"` // bytes
	BackupSameRegion bool     `json:"backup_same_region"`
	// Encryption at rest, requested at create (the instance can't be
	// read before it is on). Always on for Team instances.
	Encryption *scalewayEncryption `json:"encryption,omitempty"`
}

type scalewayBackup struct {
	ID           string    `json:"id"`
	InstanceID   string    `json:"instance_id"`
	Name         string    `json:"name"`
	Status       string    `json:"status"`
	Size         int64     `json:"size"` // bytes
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	SameRegion   bool      `json:"same_region"`
	DatabaseName string    `json:"database_name"`
}

type scalewayBackupList struct {
	TotalCount int              `json:"total_count"`
	Backups    []scalewayBackup `json:"backups"`
}

type scalewayCreateBackupRequest struct {
	InstanceID string `json:"instance_id"`
	// DatabaseName must be non-empty — Scaleway RDB backups are
	// per-database, not per-instance. Snapshot() defaults to the
	// maintenance DB name `rdb` (mapScalewayInstance also uses
	// this as the DBName) so on-demand snapshots cover the DB
	// that carries the tenant's data.
	DatabaseName string `json:"database_name"`
	Name         string `json:"name"`
	// ExpiresAt is a *time.Time (not time.Time) because
	// encoding/json's omitempty never treats a zero-value struct
	// as empty — a plain time.Time field would always serialise
	// as "0001-01-01T00:00:00Z" and Scaleway would either 400 or
	// interpret it as immediate-expiry. See the pattern used in
	// billing/mollie/types.go for the same reason.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// scalewayRestoreBackupRequest is RDB v1 RestoreDatabaseBackup
// (POST …/backups/{id}/restore): the backup is restored into a
// database on an EXISTING instance (instance_id is required; the API
// can't create one from a backup).
type scalewayRestoreBackupRequest struct {
	InstanceID   string `json:"instance_id"`
	DatabaseName string `json:"database_name,omitempty"`
}

// ── Provider methods ───────────────────────────────────────────────

// Provision creates a new managed-PG instance in this client's
// region. Returns once Scaleway has assigned an ID; caller polls
// Describe/Health to reach StateActive. When opts.IdempotencyKey is
// non-empty, a retry (same key) returns the previously-created
// instance rather than a duplicate — critical for River-retry
// safety since a leaked instance costs ~€50-500/mo of orphan spend.
func (s *Scaleway) Provision(ctx context.Context, opts ProvisionOpts) (*Instance, error) {
	region := s.defaultRegion
	size := opts.Size
	if size == "" {
		// Provider-layer fallback for callers that don't pass a Size
		// (test scripts, one-off tooling). The Team-tier worker
		// (workers/provision_team_db.go) always passes DefaultTeamSize
		// explicitly today; this default only matters if a new
		// caller lands without setting Size. Kept at SizeMedium for
		// backward compat with pre-team-tier callers.
		size = SizeMedium
	}
	nodeType, ok := scalewayNodeType[size]
	if !ok {
		return nil, fmt.Errorf("%w: unknown size %q", ErrInvalidRequest, size)
	}
	volGB := scalewayVolumeSizeGB[size]

	// Instance name doubles as the display name in the Scaleway
	// dashboard. Prefix + slug + short random suffix makes it easy
	// to correlate to the Eurobase project while keeping it unique
	// across the account.
	suffix, err := randomHex(4)
	if err != nil {
		return nil, err
	}
	instanceName := fmt.Sprintf("eurobase-%s-%s", sanitizeSlug(opts.Slug), suffix)

	// Root credentials for the instance. Username is fixed so the
	// gateway knows what to open the DSN with; password meets
	// Scaleway RDB's complexity policy (≥1 upper, lower, digit,
	// special — a plain hex password fails 400 at instance-create,
	// which is how #362 initially bit). The caller seals before
	// writing.
	username := "eurobase_owner"
	password, err := RandomScalewayPassword(32)
	if err != nil {
		return nil, err
	}

	req := scalewayCreateInstanceRequest{
		ProjectID:     s.projectID,
		Name:          instanceName,
		Engine:        scalewayEngine,
		UserName:      username,
		Password:      password,
		NodeType:      nodeType,
		IsHaCluster:   false, // beta default; upgrade path is a follow-up
		DisableBackup: false, // Scaleway daily backups on by default
		Tags:          []string{"eurobase", "team-tier", "project:" + opts.ProjectID},
		VolumeType:    scalewayVolumeType,
		// Scaleway sbs expects volume_size as a decimal-GB multiple
		// (10⁹ bytes / 5-GB step) — not binary GiB (2³⁰). Our
		// previous 50 × 2³⁰ = 53,687,091,200 is NOT a multiple of
		// 5×10⁹ and Scaleway now returns
		// `400 volume_size: "Invalid volume size"`. Reproduced
		// against prod worker logs for fe9fd098… retry attempt
		// after #365's bssd→sbs fix. bssd tolerated binary GiB;
		// sbs doesn't.
		VolumeSize:       int64(volGB) * 1_000_000_000, // decimal GB → bytes
		BackupSameRegion: true,
		Encryption:       &scalewayEncryption{Enabled: true},
	}

	var out scalewayInstance
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances", region)
	if err := s.do(ctx, http.MethodPost, path, req, &out, withIdempotency(opts.IdempotencyKey)); err != nil {
		return nil, err
	}
	return mapScalewayInstance(&out, region, username, password), nil
}

// Health — see Provider.
func (s *Scaleway) Health(ctx context.Context, instanceID string) (State, error) {
	inst, err := s.getInstance(ctx, instanceID, s.defaultRegion)
	if err != nil {
		return StateUnknown, err
	}
	return mapScalewayStatus(inst.Status), nil
}

// Describe — see Provider. Password is not populated on the
// returned Instance (Scaleway does not return credentials on GET);
// caller relies on the sealed row in project_databases for that.
func (s *Scaleway) Describe(ctx context.Context, instanceID string) (*Instance, error) {
	inst, err := s.getInstance(ctx, instanceID, s.defaultRegion)
	if err != nil {
		return nil, err
	}
	// "eurobase_owner" is the fixed username set at Provision time —
	// safe to hardcode here since we don't have another source of
	// truth and the Scaleway GET response doesn't include it.
	return mapScalewayInstance(inst, s.defaultRegion, "eurobase_owner", ""), nil
}

func (s *Scaleway) getInstance(ctx context.Context, instanceID, region string) (*scalewayInstance, error) {
	var out scalewayInstance
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances/%s", region, instanceID)
	if err := s.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Snapshot — see Provider. Creates an on-demand backup of the
// maintenance DB `rdb` (which is where the tenant's schema lives).
//
// opts.Retention → absolute expires_at on the Scaleway request.
// Passing zero omits expires_at, so Scaleway falls back to its
// own default retention (which historically means "keep forever
// until manually deleted" for on-demand backups on managed-PG,
// billing storage indefinitely). Handlers MUST supply a
// plan-derived retention — see internal/tenant/backup_handlers.go
// where plan_limits.backup_retention_days is read.
func (s *Scaleway) Snapshot(ctx context.Context, instanceID string, opts SnapshotOpts) (*Snapshot, error) {
	name, err := randomHex(6)
	if err != nil {
		return nil, err
	}
	// If the caller passed a tag, append a slugged version to the
	// provider-side snapshot name so operators can spot it in the
	// Scaleway console too. Handler-layer already validated the tag
	// (≤64 chars, printable), so we only need to convert unsafe
	// chars for Scaleway's name field — space → dash, keep alnum /
	// dash / underscore / dot.
	providerName := "eurobase-ondemand-" + name
	if slug := scalewayNameSlug(opts.Tag); slug != "" {
		providerName = providerName + "-" + slug
	}
	req := scalewayCreateBackupRequest{
		InstanceID:   instanceID,
		DatabaseName: scalewayDefaultDB,
		Name:         providerName,
	}
	if opts.Retention > 0 {
		// Compute against the caller's clock (not the provider's)
		// so a lagging Scaleway clock doesn't shrink the window.
		// The provider stores the absolute value verbatim.
		expiry := time.Now().Add(opts.Retention).UTC()
		req.ExpiresAt = &expiry
	}
	var out scalewayBackup
	path := fmt.Sprintf("/rdb/v1/regions/%s/backups", s.defaultRegion)
	if err := s.do(ctx, http.MethodPost, path, req, &out); err != nil {
		return nil, err
	}
	return mapScalewayBackup(&out, SnapshotKindOnDemand), nil
}

// ListSnapshots — see Provider.
func (s *Scaleway) ListSnapshots(ctx context.Context, instanceID string) ([]Snapshot, error) {
	var out scalewayBackupList
	path := fmt.Sprintf("/rdb/v1/regions/%s/backups?instance_id=%s&page_size=100", s.defaultRegion, instanceID)
	if err := s.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	snaps := make([]Snapshot, 0, len(out.Backups))
	for i := range out.Backups {
		// Scaleway distinguishes automatic vs manual backups via the
		// Name convention: automatic backups get an "autobackup_"
		// prefix. Ours use "eurobase-ondemand-" — easy to filter.
		kind := SnapshotKindScheduled
		if strings.HasPrefix(out.Backups[i].Name, "eurobase-ondemand-") {
			kind = SnapshotKindOnDemand
		}
		snaps = append(snaps, *mapScalewayBackup(&out.Backups[i], kind))
	}
	return snaps, nil
}

// CreateRestoreTarget — see Provider. Creates an empty instance like
// the source (node type, volume type, the source's volume size or
// more, encryption at rest) with the owner login eurobase_owner and
// opts.OwnerPassword. The name is the source's plus "-r-<hex>".
func (s *Scaleway) CreateRestoreTarget(ctx context.Context, sourceInstanceID string, opts RestoreTargetOpts) (*Instance, error) {
	if sourceInstanceID == "" {
		return nil, fmt.Errorf("%w: source instance id required", ErrInvalidRestoreSource)
	}
	if opts.OwnerPassword == "" {
		return nil, fmt.Errorf("%w: owner password required", ErrInvalidRequest)
	}
	region := s.defaultRegion
	src, err := s.getInstance(ctx, sourceInstanceID, region)
	if err != nil {
		return nil, err
	}
	volType, volBytes := scalewayVolumeType, int64(0)
	if src.Volume != nil {
		if src.Volume.Type != "" {
			volType = src.Volume.Type
		}
		volBytes = src.Volume.Size
	}
	if volBytes <= 0 {
		return nil, fmt.Errorf("%w: source instance reports no volume size", ErrInvalidRequest)
	}

	suffix, err := randomHex(4)
	if err != nil {
		return nil, err
	}
	// Shorter marker (`-r-`) and a cap at Scaleway's 63-char limit:
	// worst-case source names (58 chars per Provision) plus the suffix
	// would overflow it.
	base := strings.TrimSuffix(src.Name, "-")
	name := fmt.Sprintf("%s-r-%s", base, suffix)
	if len(name) > scalewayMaxInstanceName {
		overflow := len(name) - scalewayMaxInstanceName
		trimmed := strings.TrimRight(base[:len(base)-overflow], "-")
		name = fmt.Sprintf("%s-r-%s", trimmed, suffix)
	}

	tags := []string{"eurobase", "team-tier", "restore"}
	if opts.ProjectID != "" {
		tags = append(tags, "project:"+opts.ProjectID)
	}
	req := scalewayCreateInstanceRequest{
		ProjectID:        s.projectID,
		Name:             name,
		Engine:           src.Engine,
		UserName:         "eurobase_owner",
		Password:         opts.OwnerPassword,
		NodeType:         src.NodeType,
		IsHaCluster:      false,
		DisableBackup:    false,
		Tags:             tags,
		VolumeType:       volType,
		VolumeSize:       volBytes,
		BackupSameRegion: true,
		Encryption:       &scalewayEncryption{Enabled: true},
	}
	if req.Engine == "" {
		req.Engine = scalewayEngine
	}
	var out scalewayInstance
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances", region)
	if err := s.do(ctx, http.MethodPost, path, req, &out, withIdempotency(opts.IdempotencyKey)); err != nil {
		return nil, err
	}
	// The password is the caller's (the source's); not returned.
	return mapScalewayInstance(&out, region, "eurobase_owner", ""), nil
}

// RestoreSnapshot — see Provider. Restores the backup into the
// database it was taken from (`rdb`) on the target instance.
func (s *Scaleway) RestoreSnapshot(ctx context.Context, snapshotID, targetInstanceID string) error {
	if snapshotID == "" || targetInstanceID == "" {
		return ErrInvalidRestoreSource
	}
	req := scalewayRestoreBackupRequest{InstanceID: targetInstanceID, DatabaseName: restoreDatabaseName}
	path := fmt.Sprintf("/rdb/v1/regions/%s/backups/%s/restore", s.defaultRegion, snapshotID)
	return s.do(ctx, http.MethodPost, path, req, nil)
}

// SnapshotRestoring — see Provider. The backup reads "restoring" while
// a restore from it runs.
func (s *Scaleway) SnapshotRestoring(ctx context.Context, snapshotID string) (bool, error) {
	if snapshotID == "" {
		return false, ErrInvalidRestoreSource
	}
	var out scalewayBackup
	path := fmt.Sprintf("/rdb/v1/regions/%s/backups/%s", s.defaultRegion, snapshotID)
	if err := s.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return false, err
	}
	switch strings.ToLower(out.Status) {
	case "restoring":
		return true, nil
	case "error":
		return false, fmt.Errorf("%w: snapshot %s is in state error", ErrRestoreFailed, snapshotID)
	}
	return false, nil
}

// EnableEncryption — see Provider. RDB v1 UpgradeInstance with
// `enable_encryption` (POST …/instances/{id}/upgrade); the scw CLI's
// `instance upgrade enable-encryption=true` doesn't send it (2.53 answers
// "Nothing to do" client-side), so it goes through the API directly.
func (s *Scaleway) EnableEncryption(ctx context.Context, instanceID string) error {
	if instanceID == "" {
		return fmt.Errorf("%w: instanceID required", ErrInvalidRequest)
	}
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances/%s/upgrade", s.defaultRegion, instanceID)
	body := struct {
		EnableEncryption bool `json:"enable_encryption"`
	}{true}
	return s.do(ctx, http.MethodPost, path, body, nil)
}

// scalewaySetBackupScheduleRequest is the UpdateInstance body that sets
// the automatic backup schedule: PATCH /rdb/v1/regions/{region}/instances/{id}
// (Scaleway RDB v1 UpdateInstanceRequest; same fields as `scw rdb instance
// update backup-schedule-frequency=… backup-schedule-retention=…
// is-backup-schedule-disabled=…`). There is no separate
// set-backup-schedule action — the earlier POST to one returned 404 in
// prod (2026-09-27, first Team instance), so plan retention was never
// applied and instances kept Scaleway's default (daily, 7 days).
// is_backup_schedule_disabled is sent explicitly so an instance whose
// schedule was switched off gets it back.
type scalewaySetBackupScheduleRequest struct {
	Frequency int  `json:"backup_schedule_frequency"` // hours between backups
	Retention int  `json:"backup_schedule_retention"` // days to keep each backup
	Disabled  bool `json:"is_backup_schedule_disabled"`
}

// SetBackupSchedule — see Provider. Configures Scaleway's automatic
// backup cadence + retention. Called at provision time (once) and
// by the reconcile sweeper for any row where
// project_databases.backup_schedule_applied_at IS NULL.
//
// Idempotent — Scaleway returns the updated schedule on both first
// and subsequent identical calls. That's the property the sweeper
// depends on for "retry until it sticks" semantics.
//
// Empty secret returns ErrUnauthorized without hitting the network,
// matching the pattern of the other methods.
func (s *Scaleway) SetBackupSchedule(ctx context.Context, instanceID string, opts SetBackupScheduleOpts) error {
	if opts.FrequencyHours <= 0 || opts.RetentionDays <= 0 {
		// Guard against the provider hazard the whole feature exists
		// to close. Handlers/workers should be checking before calling,
		// but a bare-metal caller (test, ops CLI) that skipped the
		// check would otherwise send a body Scaleway may either 400
		// on or (worse) interpret as "disable backups." Fail loud.
		return fmt.Errorf("%w: SetBackupSchedule requires FrequencyHours > 0 and RetentionDays > 0 (got %+v)",
			ErrInvalidRequest, opts)
	}
	req := scalewaySetBackupScheduleRequest{
		Frequency: opts.FrequencyHours,
		Retention: opts.RetentionDays,
	}
	// UpdateInstance returns the updated instance body; we don't parse
	// it. A 2xx is all we need.
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances/%s", s.defaultRegion, instanceID)
	return s.do(ctx, http.MethodPatch, path, req, nil)
}

// Delete — see Provider. Idempotent — 404 counts as success.
func (s *Scaleway) Delete(ctx context.Context, instanceID string) error {
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances/%s", s.defaultRegion, instanceID)
	err := s.do(ctx, http.MethodDelete, path, nil, nil)
	if err == nil {
		return nil
	}
	// 404 on delete → already gone. Match ErrNotFound and swallow.
	if isNotFound(err) {
		slog.Info("scaleway: delete on missing instance treated as success", "instance_id", instanceID)
		return nil
	}
	return err
}

// scalewayUpdateUserRequest is the Scaleway RDB PATCH-user body.
// We only ever set the password field; other fields (permissions,
// etc.) are managed at provision time.
type scalewayUpdateUserRequest struct {
	Password string `json:"password"`
}

// RotatePassword — see PasswordRotator. Endpoint:
//
//	PATCH /rdb/v1/regions/{region}/instances/{instance_id}/users/{name}
//
// with `{"password":"..."}`. Scaleway invalidates old credentials
// immediately (documented behaviour of the users API).
func (s *Scaleway) RotatePassword(ctx context.Context, instanceID, username, newPassword string) error {
	if newPassword == "" {
		return fmt.Errorf("%w: newPassword required", ErrInvalidRequest)
	}
	if username == "" {
		return fmt.Errorf("%w: username required", ErrInvalidRequest)
	}
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances/%s/users/%s",
		s.defaultRegion, instanceID, username)
	req := scalewayUpdateUserRequest{Password: newPassword}
	return s.do(ctx, http.MethodPatch, path, req, nil)
}

// scalewaySetPrivilegeRequest is the Scaleway RDB PUT-privilege body.
// Permission values (per Scaleway RDB v1 docs):
//   - "all"       — full CRUD + DDL on all schemas in the database
//   - "readwrite" — CRUD, no DDL
//   - "readonly"  — SELECT only
//   - "none"      — revoke everything (also implies REVOKE CONNECT)
type scalewaySetPrivilegeRequest struct {
	DatabaseName string `json:"database_name"`
	UserName     string `json:"user_name"`
	Permission   string `json:"permission"`
}

// SetPrivilege grants (or revokes, when Permission="none") a role's
// access on a database. The call runs server-side as Scaleway's
// _rdb_superadmin, which is what makes it work AT ALL — the
// customer-visible eurobase_owner user does NOT own the `rdb`
// database (Scaleway's _rdb_superadmin does), so a plain
// `GRANT CONNECT` from an eurobase_owner session is a silent
// WARNING-not-error no-op. Same class of gotcha CLAUDE.md documents
// for the shared cluster's eurobase_migrator DB-CONNECT grant.
//
// Endpoint:
//
//	PUT /rdb/v1/regions/{region}/instances/{instance_id}/privileges
//	{"database_name":"…","user_name":"…","permission":"…"}
//
// The Scaleway user_name parameter accepts ANY role visible in
// pg_roles — SQL-created (CREATE ROLE …) or Scaleway-API-created
// alike — so our existing NOLOGIN-then-ALTER-to-LOGIN roles are
// managed identically to a Scaleway-API-created user.
func (s *Scaleway) SetPrivilege(ctx context.Context, instanceID, databaseName, userName, permission string) error {
	if instanceID == "" {
		return fmt.Errorf("%w: instanceID required", ErrInvalidRequest)
	}
	if databaseName == "" {
		return fmt.Errorf("%w: databaseName required", ErrInvalidRequest)
	}
	if userName == "" {
		return fmt.Errorf("%w: userName required", ErrInvalidRequest)
	}
	switch permission {
	case "all", "readwrite", "readonly", "none":
	default:
		return fmt.Errorf("%w: permission must be all|readwrite|readonly|none, got %q", ErrInvalidRequest, permission)
	}
	path := fmt.Sprintf("/rdb/v1/regions/%s/instances/%s/privileges",
		s.defaultRegion, instanceID)
	req := scalewaySetPrivilegeRequest{
		DatabaseName: databaseName,
		UserName:     userName,
		Permission:   permission,
	}
	return s.do(ctx, http.MethodPut, path, req, nil)
}

// ── Helpers ────────────────────────────────────────────────────────

// requestOption tunes a single request — currently only for the
// idempotency-key header. Variadic option slice on the do() call
// leaves headroom for other per-call headers without needing to
// bump the signature.
type requestOption func(*http.Request)

// withIdempotency attaches Scaleway's Idempotency-Key header when
// key is non-empty. Scaleway caches the response for the key so a
// retry lands on the same instance instead of creating a duplicate.
func withIdempotency(key string) requestOption {
	return func(r *http.Request) {
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
	}
}

// do is the shared request-execution path — same shape as the mollie
// client. Auth via X-Auth-Token, JSON marshalling, structured error
// classification into the sentinels in errors.go.
func (s *Scaleway) do(ctx context.Context, method, path string, body, out any, opts ...requestOption) error {
	if !s.Configured() {
		return ErrUnauthorized
	}
	var reqBody io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("scaleway: marshal request: %w", err)
		}
		reqBody = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("scaleway: build request: %w", err)
	}
	req.Header.Set("X-Auth-Token", s.secretKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, opt := range opts {
		opt(req)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("scaleway: read response: %w", err)
	}
	if resp.StatusCode >= 300 {
		slog.Warn("scaleway: non-2xx response",
			"method", method,
			"path", path,
			"status", resp.StatusCode,
			"body", truncate(string(respBody), 400),
		)
		return classifyStatus(resp.StatusCode, respBody)
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("scaleway: decode response: %w", err)
		}
	}
	return nil
}

// classifyStatus maps HTTP status to a sentinel. The Scaleway API
// returns a structured envelope on 4xx/5xx ({"type":"...","message":"..."})
// but we don't currently parse it — the response body goes into slog
// for debugging and the sentinel drives the retry decision.
func classifyStatus(status int, body []byte) error {
	msg := truncate(strings.TrimSpace(string(body)), 200)
	switch {
	case status == 404:
		return fmt.Errorf("%w (body: %s)", ErrNotFound, msg)
	case status == 401 || status == 403:
		return fmt.Errorf("%w (status %d, body: %s)", ErrUnauthorized, status, msg)
	case status == 429:
		return fmt.Errorf("%w (body: %s)", ErrRateLimited, msg)
	case status >= 400 && status < 500:
		return fmt.Errorf("%w (status %d, body: %s)", ErrInvalidRequest, status, msg)
	case status >= 500:
		return fmt.Errorf("%w (status %d, body: %s)", ErrProviderUnavailable, status, msg)
	}
	return fmt.Errorf("scaleway: unexpected status %d (body: %s)", status, msg)
}

// mapScalewayStatus translates Scaleway's own status strings into
// our State enum. Anything unrecognised becomes StateUnknown so
// callers retry rather than treat as terminal.
//
// Scaleway RDB known states: ready, provisioning, initializing,
// configuring, deleting, error, autohealing, locked, snapshotting,
// restarting.
func mapScalewayStatus(status string) State {
	switch strings.ToLower(status) {
	case "ready":
		return StateActive
	case "provisioning", "initializing", "configuring", "autohealing", "snapshotting":
		return StateProvisioning
	case "restarting":
		// Restart mid-lifecycle counts as active for our purposes —
		// the endpoint is coming back up on the same host.
		return StateActive
	case "deleting":
		return StateDeleting
	case "error", "locked":
		return StateFailed
	}
	return StateUnknown
}

func mapScalewayInstance(in *scalewayInstance, region, username, password string) *Instance {
	host, port := pickEndpoint(in.Endpoints)
	var volumeBytes int64
	if in.Volume != nil {
		volumeBytes = in.Volume.Size
	}
	return &Instance{
		VolumeBytes: volumeBytes,
		Encrypted:   in.Encryption != nil && in.Encryption.Enabled,
		Settled:     strings.EqualFold(in.Status, "ready"),
		ProviderID:  in.ID,
		Host:        host,
		Port:        port,
		DBName:      "rdb", // Scaleway creates the maintenance DB as `rdb`; app DBs are provisioned via CREATE DATABASE later
		Username:    username,
		Password:    password,
		State:       mapScalewayStatus(in.Status),
		Region:      region,
		CreatedAt:   in.CreatedAt,
	}
}

func mapScalewayBackup(in *scalewayBackup, kind SnapshotKind) *Snapshot {
	return &Snapshot{
		ProviderID: in.ID,
		InstanceID: in.InstanceID,
		Name:       in.Name,
		SizeMB:     in.Size / (1024 * 1024),
		CreatedAt:  in.CreatedAt,
		ExpiresAt:  in.ExpiresAt,
		Kind:       kind,
	}
}

// pickEndpoint chooses the first endpoint that has both a
// host/hostname and port. Scaleway may return several (public IP,
// LB name, private) — we take the first usable one.
func pickEndpoint(eps []scalewayEndpoint) (host string, port int) {
	for _, e := range eps {
		if e.Port == 0 {
			continue
		}
		if e.Hostname != "" {
			return e.Hostname, e.Port
		}
		if e.IP != "" {
			return e.IP, e.Port
		}
	}
	return "", 0
}

// isNotFound peels the sentinel out of a wrapped error. classifyStatus
// wraps 404 with %w so errors.Is works directly.
func isNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("scaleway: random: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// sanitizeSlug keeps Scaleway's instance-name rules happy: lowercase
// alphanumerics + hyphens, max 63 chars.
func sanitizeSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteRune('-')
		}
	}
	out := b.String()
	if len(out) > 40 {
		out = out[:40]
	}
	if out == "" {
		return "project"
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// scalewayNameSlug converts a user-provided snapshot tag into a form
// safe to append to Scaleway's backup Name field (lowercase alnum +
// dash, capped at 24 chars so the composed provider name still fits
// under any hard limit Scaleway enforces on backup names).
//
// The handler layer already validated the tag surface (≤64 chars,
// printable), so this only downgrades whitespace + specials into
// dashes for the display name in the Scaleway console. Returning ""
// signals "no suffix" — the caller then uses the bare
// eurobase-ondemand-<hex> name.
func scalewayNameSlug(tag string) string {
	if tag == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range strings.ToLower(tag) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.' || r == ' ':
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 24 {
		out = strings.TrimRight(out[:24], "-")
	}
	return out
}
