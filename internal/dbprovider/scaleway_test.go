package dbprovider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newFakeScaleway wires the Scaleway provider to a caller-provided
// fake server so tests can script the RDB endpoints. Mirrors the
// pattern used by internal/billing/mollie/client_test.go.
func newFakeScaleway(t *testing.T, handler http.HandlerFunc) *Scaleway {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return NewScaleway(ScalewayConfig{
		SecretKey:     "scw-secret-test",
		ProjectID:     "scw-proj-test",
		DefaultRegion: "fr-par",
		BaseURL:       srv.URL,
	})
}

// TestScaleway_UnauthorizedWhenNoSecret documents the fail-closed
// shape: a client constructed without a secret refuses every method
// without touching the network.
func TestScaleway_UnauthorizedWhenNoSecret(t *testing.T) {
	p := NewScaleway(ScalewayConfig{}) // no secret, no project

	// Every method should return ErrUnauthorized without hitting the
	// (nonexistent) server.
	ctx := context.Background()
	_, err := p.Provision(ctx, ProvisionOpts{ProjectID: "p", Slug: "s"})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Provision want ErrUnauthorized, got %v", err)
	}
	_, err = p.Health(ctx, "id")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Health want ErrUnauthorized, got %v", err)
	}
	_, err = p.Snapshot(ctx, "id", SnapshotOpts{})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Snapshot want ErrUnauthorized, got %v", err)
	}
	_, err = p.ListSnapshots(ctx, "id")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ListSnapshots want ErrUnauthorized, got %v", err)
	}
	err = p.Delete(ctx, "id")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Delete want ErrUnauthorized, got %v", err)
	}
	// SetBackupSchedule (#457) needs to fail-closed the same way —
	// otherwise a dev environment without SCW_SECRET_KEY would silently
	// accept the call from the reconcile sweeper and log a misleading
	// success. Valid inputs (24h/30d) here so the ErrUnauthorized guard
	// fires before the ErrInvalidRequest floor.
	err = p.SetBackupSchedule(ctx, "id", SetBackupScheduleOpts{FrequencyHours: 24, RetentionDays: 30})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("SetBackupSchedule want ErrUnauthorized, got %v", err)
	}
}

// TestScaleway_ProvisionHappyPath checks the request shape (auth
// header, JSON body) and that the response maps into an Instance.
func TestScaleway_ProvisionHappyPath(t *testing.T) {
	var seenAuth, seenPath string
	var seenBody map[string]any

	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("X-Auth-Token")
		seenPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &seenBody)

		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"id": "rdb-abc-123",
			"name": "eurobase-mysite-aabb",
			"status": "provisioning",
			"engine": "PostgreSQL-16",
			"node_type": "db-gp-s",
			"region": "fr-par",
			"created_at": "2026-08-02T10:00:00Z",
			"endpoints": [
				{"ip": "51.15.1.2", "port": 5432}
			]
		}`))
	})

	got, err := p.Provision(context.Background(), ProvisionOpts{
		ProjectID: "proj-1",
		Slug:      "mysite",
		Size:      SizeMedium,
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if seenAuth != "scw-secret-test" {
		t.Errorf("X-Auth-Token: got %q, want scw-secret-test", seenAuth)
	}
	if !strings.HasPrefix(seenPath, "/rdb/v1/regions/fr-par/instances") {
		t.Errorf("path: got %q, want /rdb/v1/regions/fr-par/instances", seenPath)
	}
	if got.ProviderID != "rdb-abc-123" {
		t.Errorf("ProviderID: got %q", got.ProviderID)
	}
	if got.Host != "51.15.1.2" || got.Port != 5432 {
		t.Errorf("endpoint: got %s:%d", got.Host, got.Port)
	}
	if got.State != StateProvisioning {
		t.Errorf("State: got %s, want provisioning", got.State)
	}
	if got.Username != "eurobase_owner" || got.Password == "" {
		t.Errorf("credentials not populated: user=%q, password empty=%v", got.Username, got.Password == "")
	}
	// Body should carry our node_type + tags.
	if seenBody["node_type"] != "db-gp-s" {
		t.Errorf("node_type in body: got %v", seenBody["node_type"])
	}
	if seenBody["project_id"] != "scw-proj-test" {
		t.Errorf("project_id in body: got %v", seenBody["project_id"])
	}
	// Engine in the wire request must match the constant the code
	// uses. Without this, reverting scalewayEngine to an old major
	// leaves the suite green — the changed test-double response
	// alone doesn't bind the wire request to the constant. Regression
	// guard for the PG-15 → PG-16 bump (issue #382).
	if seenBody["engine"] != scalewayEngine {
		t.Errorf("engine in body: got %v, want %s", seenBody["engine"], scalewayEngine)
	}
}

// TestScaleway_ProvisionUnknownSize covers the input-validation
// branch: bad size hint short-circuits before any HTTP call.
// TestScaleway_VolumeSizeMeetsTeamPlanQuota guards the invariant
// spotted during eurobase#56 review: the provisioned Postgres volume
// must be ≥ the Team plan's advertised db_size_mb quota (100 GB per
// migration 000085), otherwise a customer inside their plan quota
// hits Postgres disk-full while the console still shows headroom.
//
// This test asserts the DefaultTeamSize entry (Team-tier default per
// workers/provision_team_db.go) is at least the plan quota (100 GB).
// Quotas are alerted on, not enforced, so a smaller volume fills up
// before the customer reaches their plan's database size.
func TestScaleway_VolumeSizeMeetsTeamPlanQuota(t *testing.T) {
	t.Parallel()
	const minStartingGB = 100 // Team plan_limits.db_size_mb (102400 MB)
	got := scalewayVolumeSizeGB[DefaultTeamSize]
	if got < minStartingGB {
		t.Fatalf("scalewayVolumeSizeGB[DefaultTeamSize] = %d GB, want ≥ %d GB — "+
			"Team plan_limits.db_size_mb is 100 GB (migration 000085); a smaller starter volume "+
			"lets a customer hit disk-full inside their plan quota. See eurobase#56 review.",
			got, minStartingGB)
	}
}

func TestScaleway_ProvisionUnknownSize(t *testing.T) {
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("must not call Scaleway on invalid size")
	})
	_, err := p.Provision(context.Background(), ProvisionOpts{
		ProjectID: "p", Slug: "s", Size: Size("xxl-unlisted"),
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("want ErrInvalidRequest, got %v", err)
	}
}

func TestScaleway_Health(t *testing.T) {
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("Health should be GET, got %s", r.Method)
		}
		_, _ = w.Write([]byte(`{"id":"rdb-1","status":"ready","endpoints":[]}`))
	})
	state, err := p.Health(context.Background(), "rdb-1")
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if state != StateActive {
		t.Errorf("state: got %s, want active", state)
	}
}

func TestScaleway_StatusMapping(t *testing.T) {
	cases := map[string]State{
		"ready":         StateActive,
		"READY":         StateActive,
		"provisioning":  StateProvisioning,
		"initializing":  StateProvisioning,
		"configuring":   StateProvisioning,
		"snapshotting":  StateProvisioning,
		"restarting":    StateActive,
		"deleting":      StateDeleting,
		"error":         StateFailed,
		"locked":        StateFailed,
		"impossible":    StateUnknown,
		"":              StateUnknown,
	}
	for in, want := range cases {
		if got := mapScalewayStatus(in); got != want {
			t.Errorf("mapScalewayStatus(%q): got %s, want %s", in, got, want)
		}
	}
}

func TestScaleway_Snapshot(t *testing.T) {
	var seenBody map[string]any
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "/backups") {
			t.Errorf("expected POST .../backups, got %s %s", r.Method, r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &seenBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"id":"bkp-1","instance_id":"rdb-1","name":"eurobase-ondemand-abcdef",
			"status":"exporting","size":10485760,"created_at":"2026-08-02T10:00:00Z",
			"expires_at":"2026-08-09T10:00:00Z","same_region":true
		}`))
	})
	snap, err := p.Snapshot(context.Background(), "rdb-1", SnapshotOpts{})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.ProviderID != "bkp-1" || snap.Kind != SnapshotKindOnDemand {
		t.Errorf("unexpected: %+v", snap)
	}
	if snap.SizeMB != 10 {
		t.Errorf("SizeMB: got %d, want 10", snap.SizeMB)
	}
	// merged_bug_001 (retained): request body must carry a non-empty
	// database_name, and — when the caller passes zero Retention —
	// must still omit expires_at so Scaleway doesn't 400 or
	// immediately expire the backup. The zero-Retention path is
	// legal for dev/tests; handlers pass a plan-derived retention.
	if seenBody["database_name"] != "rdb" {
		t.Errorf("database_name in body: got %v, want \"rdb\"", seenBody["database_name"])
	}
	if v, ok := seenBody["expires_at"]; ok {
		t.Errorf("expires_at should be omitted when zero (else Scaleway may 400 or immediately expire), got %v", v)
	}
}

// TestScaleway_SnapshotSendsExpiresAtWhenRetentionSet — closes the
// "backups accumulate indefinitely" hole. When the handler passes a
// non-zero Retention (plan_limits.backup_retention_days for Team),
// the Scaleway request body MUST carry a matching expires_at so the
// provider deletes it on schedule. Regression coverage: without
// this, a code path that silently drops the retention would let
// on-demand backups pile up (150/month per project at the 5/day
// cap × unbounded time × storage cost) before anyone noticed.
func TestScaleway_SnapshotSendsExpiresAtWhenRetentionSet(t *testing.T) {
	var seenBody map[string]any
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &seenBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"id":"bkp-2","instance_id":"rdb-1","name":"eurobase-ondemand-xyz",
			"status":"exporting","size":10485760,"created_at":"2026-08-02T10:00:00Z",
			"expires_at":"2026-09-01T10:00:00Z","same_region":true
		}`))
	})
	before := time.Now()
	_, err := p.Snapshot(context.Background(), "rdb-1", SnapshotOpts{
		Retention: 30 * 24 * time.Hour, // Team plan default
	})
	after := time.Now()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	raw, ok := seenBody["expires_at"].(string)
	if !ok || raw == "" {
		t.Fatalf("expires_at missing from request body, want a timestamp derived from now+Retention. body=%v", seenBody)
	}
	got, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatalf("expires_at not RFC3339: %v (raw=%q)", err, raw)
	}
	// Must fall within [before + 30d, after + 30d] to prove it was
	// derived from the caller's clock at request time, not a
	// stale/wrong value.
	minExp := before.Add(30 * 24 * time.Hour).Add(-time.Second)
	maxExp := after.Add(30 * 24 * time.Hour).Add(time.Second)
	if got.Before(minExp) || got.After(maxExp) {
		t.Errorf("expires_at = %s, want within [%s, %s]", got, minExp, maxExp)
	}
}

// TestScaleway_SetBackupSchedule_HappyPath — the schedule is set through
// UpdateInstance: PATCH /rdb/v1/regions/{region}/instances/{id} with
// backup_schedule_frequency / backup_schedule_retention /
// is_backup_schedule_disabled. Regression guard on the wire shape: the
// earlier POST .../set-backup-schedule (no such action) 404ed in prod.
func TestScaleway_SetBackupSchedule_HappyPath(t *testing.T) {
	var seenPath, seenMethod string
	var seenBody map[string]any
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenMethod = r.Method
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &seenBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"rdb-1","status":"ready","backup_schedule":{"frequency":24,"retention":30,"disabled":false},"endpoints":[]}`))
	})
	err := p.SetBackupSchedule(context.Background(), "rdb-1", SetBackupScheduleOpts{
		FrequencyHours: 24,
		RetentionDays:  30,
	})
	if err != nil {
		t.Fatalf("SetBackupSchedule: %v", err)
	}
	if seenMethod != http.MethodPatch {
		t.Errorf("method: got %s, want PATCH", seenMethod)
	}
	wantPath := "/rdb/v1/regions/fr-par/instances/rdb-1"
	if seenPath != wantPath {
		t.Errorf("path: got %q, want %q", seenPath, wantPath)
	}
	// JSON numbers unmarshal into float64.
	if seenBody["backup_schedule_frequency"] != float64(24) {
		t.Errorf("backup_schedule_frequency in body: got %v, want 24", seenBody["backup_schedule_frequency"])
	}
	if seenBody["backup_schedule_retention"] != float64(30) {
		t.Errorf("backup_schedule_retention in body: got %v, want 30", seenBody["backup_schedule_retention"])
	}
	if seenBody["is_backup_schedule_disabled"] != false {
		t.Errorf("is_backup_schedule_disabled in body: got %v, want false", seenBody["is_backup_schedule_disabled"])
	}
	if len(seenBody) != 3 {
		t.Errorf("body has %d fields, want exactly the 3 schedule fields (an UpdateInstance must not touch anything else): %v", len(seenBody), seenBody)
	}
}

// TestScaleway_SetBackupSchedule_RejectsZero — the whole feature
// exists to end reliance on Scaleway defaults, so the provider
// method itself refuses zero-value inputs even before hitting the
// network. Handlers + workers ALSO check upstream (double-layer);
// this is the last line of defence.
func TestScaleway_SetBackupSchedule_RejectsZero(t *testing.T) {
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("must not call Scaleway when inputs are zero")
	})
	cases := []SetBackupScheduleOpts{
		{FrequencyHours: 0, RetentionDays: 30},   // zero frequency
		{FrequencyHours: 24, RetentionDays: 0},   // zero retention (the DEFAULT-0 hazard)
		{FrequencyHours: -1, RetentionDays: 30},  // negative frequency
		{FrequencyHours: 24, RetentionDays: -1},  // negative retention
	}
	for _, opts := range cases {
		err := p.SetBackupSchedule(context.Background(), "rdb-1", opts)
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("opts=%+v: want ErrInvalidRequest, got %v", opts, err)
		}
	}
}

// TestScaleway_ProvisionPassesIdempotencyKey — bug_002 fix: the
// Idempotency-Key header must land on the create request so that a
// River retry lands on the same billed instance rather than
// spinning up a duplicate.
func TestScaleway_ProvisionPassesIdempotencyKey(t *testing.T) {
	var seenKey string
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("Idempotency-Key")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"rdb-1","status":"provisioning","endpoints":[]}`))
	})
	_, err := p.Provision(context.Background(), ProvisionOpts{
		ProjectID:      "proj-1",
		Slug:           "site",
		Size:           SizeMedium,
		IdempotencyKey: "provision-42",
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if seenKey != "provision-42" {
		t.Errorf("Idempotency-Key header: got %q, want provision-42", seenKey)
	}
}

// TestScaleway_ProvisionOmitsIdempotencyKeyWhenEmpty — belt-and-
// suspenders: an empty IdempotencyKey means no header at all
// (rather than sending an empty-string one, which Scaleway may
// reject).
func TestScaleway_ProvisionOmitsIdempotencyKeyWhenEmpty(t *testing.T) {
	var sawHeader bool
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Idempotency-Key"]; ok {
			sawHeader = true
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"rdb-1","status":"provisioning","endpoints":[]}`))
	})
	_, _ = p.Provision(context.Background(), ProvisionOpts{
		ProjectID: "p", Slug: "s", Size: SizeMedium,
	})
	if sawHeader {
		t.Error("empty IdempotencyKey should not send the header at all")
	}
}

func TestScaleway_ListSnapshotsKindClassification(t *testing.T) {
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"total_count":2,
			"backups":[
				{"id":"b1","instance_id":"i","name":"autobackup_2026-08-01","size":0,"created_at":"2026-08-01T00:00:00Z"},
				{"id":"b2","instance_id":"i","name":"eurobase-ondemand-xxx","size":0,"created_at":"2026-08-02T00:00:00Z"}
			]
		}`))
	})
	got, err := p.ListSnapshots(context.Background(), "i")
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d snapshots, want 2", len(got))
	}
	if got[0].Kind != SnapshotKindScheduled {
		t.Errorf("autobackup: kind=%s, want scheduled", got[0].Kind)
	}
	if got[1].Kind != SnapshotKindOnDemand {
		t.Errorf("ondemand: kind=%s, want ondemand", got[1].Kind)
	}
}

func TestScaleway_DeleteIdempotentOn404(t *testing.T) {
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"type":"not_found","message":"already gone"}`))
	})
	if err := p.Delete(context.Background(), "rdb-vanished"); err != nil {
		t.Errorf("Delete on 404 should succeed, got %v", err)
	}
}

func TestScaleway_ClassifyStatus(t *testing.T) {
	cases := map[int]error{
		404: ErrNotFound,
		401: ErrUnauthorized,
		403: ErrUnauthorized,
		429: ErrRateLimited,
		400: ErrInvalidRequest,
		422: ErrInvalidRequest,
		500: ErrProviderUnavailable,
		503: ErrProviderUnavailable,
	}
	for status, want := range cases {
		got := classifyStatus(status, []byte("body"))
		if !errors.Is(got, want) {
			t.Errorf("status %d: got %v, want %v", status, got, want)
		}
	}
}

// TestScaleway_CreateRestoreTarget: the target copies the source's
// node type, engine, volume type and size, asks for encryption at rest,
// uses the given owner password, and keeps the name within Scaleway's
// 63-char limit for a worst-case source name.
func TestScaleway_CreateRestoreTarget(t *testing.T) {
	var seenBody map[string]any
	longSrcName := strings.Repeat("a", 40) + "-" + strings.Repeat("b", 17) // 58 chars, worst-case Provision output
	getCalls := 0
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCalls++
			_, _ = w.Write([]byte(`{
				"id":"rdb-src","name":"` + longSrcName + `","status":"ready",
				"node_type":"db-dev-s","engine":"PostgreSQL-16","endpoints":[],
				"volume":{"type":"sbs_5k","size":35000000000}
			}`))
		case http.MethodPost:
			if !strings.HasSuffix(r.URL.Path, "/instances") {
				t.Fatalf("unexpected POST %s", r.URL.Path)
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &seenBody)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"rdb-new","status":"provisioning","endpoints":[]}`))
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	})
	inst, err := p.CreateRestoreTarget(context.Background(), "rdb-src", RestoreTargetOpts{ProjectID: "p1", OwnerPassword: "Old-Pass-1"})
	if err != nil {
		t.Fatalf("CreateRestoreTarget: %v", err)
	}
	if inst.ProviderID != "rdb-new" || inst.Username != "eurobase_owner" || inst.Password != "" {
		t.Errorf("returned instance = %+v", inst)
	}
	if getCalls != 1 {
		t.Errorf("expected 1 GET (source lookup), got %d", getCalls)
	}
	for k, want := range map[string]any{
		"node_type": "db-dev-s", "engine": "PostgreSQL-16", "volume_type": "sbs_5k",
		"volume_size": float64(35000000000), "user_name": "eurobase_owner", "password": "Old-Pass-1",
	} {
		if seenBody[k] != want {
			t.Errorf("%s = %v, want %v", k, seenBody[k], want)
		}
	}
	if enc, _ := seenBody["encryption"].(map[string]any); enc["enabled"] != true {
		t.Errorf("encryption = %v, want enabled", seenBody["encryption"])
	}
	name, _ := seenBody["name"].(string)
	if name == "" || len(name) > scalewayMaxInstanceName || strings.HasSuffix(name, "-") {
		t.Errorf("bad target name %q (len %d)", name, len(name))
	}
}

func TestScaleway_CreateRestoreTargetValidation(t *testing.T) {
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("must not call Scaleway on invalid input")
	})
	ctx := context.Background()
	if _, err := p.CreateRestoreTarget(ctx, "", RestoreTargetOpts{OwnerPassword: "x"}); !errors.Is(err, ErrInvalidRestoreSource) {
		t.Errorf("empty source: want ErrInvalidRestoreSource, got %v", err)
	}
	if _, err := p.CreateRestoreTarget(ctx, "rdb-1", RestoreTargetOpts{}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty password: want ErrInvalidRequest, got %v", err)
	}
	if err := p.RestoreSnapshot(ctx, "", "rdb-1"); !errors.Is(err, ErrInvalidRestoreSource) {
		t.Errorf("empty snapshot: want ErrInvalidRestoreSource, got %v", err)
	}
	if err := p.RestoreSnapshot(ctx, "bkp-1", ""); !errors.Is(err, ErrInvalidRestoreSource) {
		t.Errorf("empty target: want ErrInvalidRestoreSource, got %v", err)
	}
}

// TestScaleway_RestoreSnapshot: the restore names the target instance
// (the API refuses a restore without one) and the project database.
func TestScaleway_RestoreSnapshot(t *testing.T) {
	var seenPath string
	var seenBody map[string]any
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &seenBody)
		_, _ = w.Write([]byte(`{"id":"bkp-1","status":"restoring"}`))
	})
	if err := p.RestoreSnapshot(context.Background(), "bkp-1", "rdb-new"); err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	if !strings.HasSuffix(seenPath, "/backups/bkp-1/restore") {
		t.Errorf("path = %s", seenPath)
	}
	if seenBody["instance_id"] != "rdb-new" || seenBody["database_name"] != "rdb" {
		t.Errorf("body = %v", seenBody)
	}
}

func TestScaleway_SnapshotRestoring(t *testing.T) {
	status := "restoring"
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"bkp-1","status":"` + status + `"}`))
	})
	ctx := context.Background()
	if got, err := p.SnapshotRestoring(ctx, "bkp-1"); err != nil || !got {
		t.Errorf("restoring: got %v, %v", got, err)
	}
	status = "ready"
	if got, err := p.SnapshotRestoring(ctx, "bkp-1"); err != nil || got {
		t.Errorf("ready: got %v, %v", got, err)
	}
	status = "error"
	if _, err := p.SnapshotRestoring(ctx, "bkp-1"); err == nil {
		t.Error("error state: want an error")
	}
}

func TestScaleway_SanitizeSlug(t *testing.T) {
	cases := map[string]string{
		"hello":         "hello",
		"Hello_World":   "hello-world",
		"MySite-2026!": "mysite-2026",
		"":             "project",
		"$$$":          "project",
		strings.Repeat("a", 100): strings.Repeat("a", 40),
	}
	for in, want := range cases {
		if got := sanitizeSlug(in); got != want {
			t.Errorf("sanitizeSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

// Team instances: the production node class (#1055) and encryption at
// rest requested at create; the instance read back reports it.
func TestScaleway_ProvisionTeamDefaults(t *testing.T) {
	var body map[string]any
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id": "rdb-enc", "status": "provisioning", "node_type": "db-play2-nano",
			"encryption": {"enabled": true}, "endpoints": [{"ip": "51.15.1.2", "port": 5432}]}`))
	})
	got, err := p.Provision(context.Background(), ProvisionOpts{ProjectID: "p", Slug: "s", Size: DefaultTeamSize})
	if err != nil {
		t.Fatal(err)
	}
	if body["node_type"] != "db-play2-nano" {
		t.Errorf("node_type = %v, want db-play2-nano", body["node_type"])
	}
	enc, _ := body["encryption"].(map[string]any)
	if enc == nil || enc["enabled"] != true {
		t.Errorf("encryption in create body = %v, want {enabled: true}", body["encryption"])
	}
	if !got.Encrypted {
		t.Error("instance with encryption.enabled read back as not encrypted")
	}
	if inst := mapScalewayInstance(&scalewayInstance{ID: "x"}, "fr-par", "", ""); inst.Encrypted {
		t.Error("instance without an encryption field read as encrypted")
	}
}

func TestScaleway_EnableEncryption(t *testing.T) {
	var method, path string
	var body map[string]any
	p := newFakeScaleway(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, _ = w.Write([]byte(`{"id": "rdb-1", "status": "initializing"}`))
	})
	if err := p.EnableEncryption(context.Background(), "rdb-1"); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPost || path != "/rdb/v1/regions/fr-par/instances/rdb-1/upgrade" || body["enable_encryption"] != true {
		t.Errorf("request = %s %s %v, want POST …/instances/rdb-1/upgrade {enable_encryption: true}", method, path, body)
	}
	if err := p.EnableEncryption(context.Background(), ""); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty id: %v, want ErrInvalidRequest", err)
	}
}

// TestSizeForPlan: Pro+ gets db-dev-s with a volume that holds its plan's
// database size (plan_limits.db_size_mb 25 GB, migration 000177); every
// other plan keeps the Team default.
func TestSizeForPlan(t *testing.T) {
	t.Parallel()
	for plan, want := range map[string]Size{
		"pro_plus":   SizeDev,
		"team":       DefaultTeamSize,
		"legal_team": DefaultTeamSize,
		"":           DefaultTeamSize,
	} {
		if got := SizeForPlan(plan); got != want {
			t.Errorf("SizeForPlan(%q) = %q, want %q", plan, got, want)
		}
	}
	if got := scalewayNodeType[SizeDev]; got != "db-dev-s" {
		t.Errorf("scalewayNodeType[SizeDev] = %q, want db-dev-s", got)
	}
	gb := scalewayVolumeSizeGB[SizeDev]
	if gb < 25 || gb%5 != 0 {
		t.Errorf("scalewayVolumeSizeGB[SizeDev] = %d GB, want ≥ 25 and a multiple of 5 (sbs step)", gb)
	}
}
