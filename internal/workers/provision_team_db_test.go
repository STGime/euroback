package workers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/jobs"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// stubJob wraps a *river.Job[T] with a non-nil embedded *JobRow so
// Worker code that reads job.ID (idempotency key) doesn't dereference
// nil. In production, River always populates JobRow from Postgres —
// this is a test-construction quirk only.
func stubJob[T river.JobArgs](args T, id int64) *river.Job[T] {
	return &river.Job[T]{
		JobRow: &rivertype.JobRow{ID: id},
		Args:   args,
	}
}

// mockProvider is an in-memory Provider used to exercise the worker's
// polling loop, retry classification, and error branches without a
// real network or DB.
//
// Behaviour is controlled by per-method function fields — tests set
// only the ones they need.
type mockProvider struct {
	name                string
	provisionFn         func(ctx context.Context, opts dbprovider.ProvisionOpts) (*dbprovider.Instance, error)
	describeFn          func(ctx context.Context, id string) (*dbprovider.Instance, error)
	deleteFn            func(ctx context.Context, id string) error
	snapshotFn          func(ctx context.Context, id string) (*dbprovider.Snapshot, error)
	listSnapsFn         func(ctx context.Context, id string) ([]dbprovider.Snapshot, error)
	restoreTargetFn     func(ctx context.Context, id string, opts dbprovider.RestoreTargetOpts) (*dbprovider.Instance, error)
	restoreSnapshotFn   func(ctx context.Context, snapshotID, targetID string) error
	snapshotRestoringFn func(ctx context.Context, snapshotID string) (bool, error)
	healthFn            func(ctx context.Context, id string) (dbprovider.State, error)
	setBackupScheduleFn func(ctx context.Context, id string, opts dbprovider.SetBackupScheduleOpts) error
	describeHits        atomic.Int32
	// rawEncryption: Describe returns describeFn's Encrypted as is.
	// Otherwise every described instance reports encryption on, so
	// tests that don't care about it never take the enable path.
	rawEncryption      bool
	enableEncryptionFn func(ctx context.Context, id string) error
	enableEncryptCalls atomic.Int32
}

func (m *mockProvider) EnableEncryption(ctx context.Context, id string) error {
	m.enableEncryptCalls.Add(1)
	if m.enableEncryptionFn == nil {
		return nil
	}
	return m.enableEncryptionFn(ctx, id)
}

func (m *mockProvider) Name() string { return m.name }
func (m *mockProvider) Provision(ctx context.Context, opts dbprovider.ProvisionOpts) (*dbprovider.Instance, error) {
	return m.provisionFn(ctx, opts)
}
func (m *mockProvider) Snapshot(ctx context.Context, id string, _ dbprovider.SnapshotOpts) (*dbprovider.Snapshot, error) {
	return m.snapshotFn(ctx, id)
}
func (m *mockProvider) ListSnapshots(ctx context.Context, id string) ([]dbprovider.Snapshot, error) {
	return m.listSnapsFn(ctx, id)
}
func (m *mockProvider) CreateRestoreTarget(ctx context.Context, id string, opts dbprovider.RestoreTargetOpts) (*dbprovider.Instance, error) {
	return m.restoreTargetFn(ctx, id, opts)
}
func (m *mockProvider) RestoreSnapshot(ctx context.Context, snapshotID, targetID string) error {
	return m.restoreSnapshotFn(ctx, snapshotID, targetID)
}
func (m *mockProvider) SnapshotRestoring(ctx context.Context, snapshotID string) (bool, error) {
	return m.snapshotRestoringFn(ctx, snapshotID)
}
func (m *mockProvider) Delete(ctx context.Context, id string) error {
	return m.deleteFn(ctx, id)
}
func (m *mockProvider) Health(ctx context.Context, id string) (dbprovider.State, error) {
	return m.healthFn(ctx, id)
}
func (m *mockProvider) Describe(ctx context.Context, id string) (*dbprovider.Instance, error) {
	m.describeHits.Add(1)
	inst, err := m.describeFn(ctx, id)
	if err == nil && inst != nil && !m.rawEncryption {
		c := *inst
		c.Encrypted = true
		inst = &c
	}
	return inst, err
}
func (m *mockProvider) SetBackupSchedule(ctx context.Context, id string, opts dbprovider.SetBackupScheduleOpts) error {
	if m.setBackupScheduleFn == nil {
		return nil
	}
	return m.setBackupScheduleFn(ctx, id, opts)
}

// TestPollUntilActive_HappyPath — state=active + endpoint populated
// on the second Describe call.
func TestPollUntilActive_HappyPath(t *testing.T) {
	var calls int32
	m := &mockProvider{
		describeFn: func(ctx context.Context, id string) (*dbprovider.Instance, error) {
			n := atomic.AddInt32(&calls, 1)
			if n < 2 {
				return &dbprovider.Instance{State: dbprovider.StateProvisioning}, nil
			}
			return &dbprovider.Instance{
				State: dbprovider.StateActive,
				Host:  "51.15.1.2",
				Port:  5432,
			}, nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	inst, err := pollUntilActive(ctx, m, "rdb-1", 5*time.Millisecond, testLogger())
	if err != nil {
		t.Fatalf("pollUntilActive: %v", err)
	}
	if inst.Host != "51.15.1.2" || inst.Port != 5432 {
		t.Errorf("endpoint: %+v", inst)
	}
	if calls < 2 {
		t.Errorf("expected at least 2 Describe calls, got %d", calls)
	}
}

// TestPollUntilActive_FailedIsTerminal — provider says failed, loop
// returns error immediately (no more polling).
func TestPollUntilActive_FailedIsTerminal(t *testing.T) {
	m := &mockProvider{
		describeFn: func(ctx context.Context, id string) (*dbprovider.Instance, error) {
			return &dbprovider.Instance{State: dbprovider.StateFailed}, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := pollUntilActive(ctx, m, "rdb-1", 5*time.Millisecond, testLogger())
	if err == nil || err.Error() != "provider reports failed state" {
		t.Errorf("want failed-state error, got %v", err)
	}
}

// TestPollUntilActive_TimeoutOnStuck — provider stays provisioning;
// loop returns context.DeadlineExceeded when the timeout fires.
func TestPollUntilActive_TimeoutOnStuck(t *testing.T) {
	m := &mockProvider{
		describeFn: func(ctx context.Context, id string) (*dbprovider.Instance, error) {
			return &dbprovider.Instance{State: dbprovider.StateProvisioning}, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := pollUntilActive(ctx, m, "rdb-1", 5*time.Millisecond, testLogger())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("want DeadlineExceeded, got %v", err)
	}
}

// TestPollUntilActive_TolerateTransientDescribeErrors — describe
// returning an error is retryable; loop continues.
func TestPollUntilActive_TolerateTransientDescribeErrors(t *testing.T) {
	var calls int32
	m := &mockProvider{
		describeFn: func(ctx context.Context, id string) (*dbprovider.Instance, error) {
			n := atomic.AddInt32(&calls, 1)
			if n == 1 {
				return nil, errors.New("transient blip")
			}
			return &dbprovider.Instance{
				State: dbprovider.StateActive,
				Host:  "h", Port: 5432,
			}, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	inst, err := pollUntilActive(ctx, m, "rdb-1", 5*time.Millisecond, testLogger())
	if err != nil {
		t.Fatalf("want success after retry, got %v", err)
	}
	if inst.Host != "h" {
		t.Errorf("host: got %q", inst.Host)
	}
}

// TestPollUntilActive_ActiveButEmptyEndpointKeepsPolling — some
// providers flip to state=active before the endpoint list is
// populated; the loop keeps polling until both are ready.
func TestPollUntilActive_ActiveButEmptyEndpointKeepsPolling(t *testing.T) {
	var calls int32
	m := &mockProvider{
		describeFn: func(ctx context.Context, id string) (*dbprovider.Instance, error) {
			n := atomic.AddInt32(&calls, 1)
			if n < 3 {
				// active but no endpoint yet
				return &dbprovider.Instance{State: dbprovider.StateActive}, nil
			}
			return &dbprovider.Instance{
				State: dbprovider.StateActive,
				Host:  "h", Port: 5432,
			}, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	inst, err := pollUntilActive(ctx, m, "rdb-1", 5*time.Millisecond, testLogger())
	if err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if inst.Port == 0 {
		t.Error("port not populated on returned instance")
	}
	if calls < 3 {
		t.Errorf("expected at least 3 Describe calls, got %d", calls)
	}
}

// TestIsNonRetryable — the three cancel-worthy errors don't leak
// past the classifier.
func TestIsNonRetryable(t *testing.T) {
	if !isNonRetryable(dbprovider.ErrUnauthorized) {
		t.Error("ErrUnauthorized must be non-retryable")
	}
	if !isNonRetryable(dbprovider.ErrInvalidRequest) {
		t.Error("ErrInvalidRequest must be non-retryable")
	}
	if !isNonRetryable(dbprovider.ErrProviderNotRegistered) {
		t.Error("ErrProviderNotRegistered must be non-retryable")
	}
	if isNonRetryable(dbprovider.ErrRateLimited) {
		t.Error("ErrRateLimited must be retryable — River backs off")
	}
	if isNonRetryable(dbprovider.ErrProviderUnavailable) {
		t.Error("ErrProviderUnavailable must be retryable")
	}
}

// TestProvisionTeamDatabaseWorker_CancelsOnConfigError — non-retryable
// provider errors from Provision return river.JobCancel so the job
// stops after one attempt.
func TestProvisionTeamDatabaseWorker_CancelsOnConfigError(t *testing.T) {
	reg := dbprovider.NewRegistry()
	reg.Register(&mockProvider{
		name: "scaleway",
		provisionFn: func(ctx context.Context, opts dbprovider.ProvisionOpts) (*dbprovider.Instance, error) {
			return nil, dbprovider.ErrUnauthorized
		},
	})
	cipher, _ := dbprovider.NewCipher(testCipherKey, 1)
	// Repo is unused on this path (Provision fails before the row
	// is inserted). nil pool is safe as long as no method is called.
	w := &ProvisionTeamDatabaseWorker{
		Registry: reg,
		Cipher:   cipher,
		Repo:     dbprovider.NewRepo(nil),
	}
	err := w.Work(context.Background(), stubJob(jobs.ProvisionTeamDatabaseArgs{
		ProjectID: "p", Slug: "s", Provider: "scaleway", Region: "fr-par",
	}, 42))
	if err == nil {
		t.Fatal("want error, got nil")
	}
	var cancelErr *river.JobCancelError
	if !errors.As(err, &cancelErr) {
		t.Errorf("want river.JobCancelError, got %T: %v", err, err)
	}
}

// TestProvisionTeamDatabaseWorker_CancelsOnUnknownProvider — a stray
// provider name never touches Provision.
func TestProvisionTeamDatabaseWorker_CancelsOnUnknownProvider(t *testing.T) {
	cipher, _ := dbprovider.NewCipher(testCipherKey, 1)
	w := &ProvisionTeamDatabaseWorker{
		Registry: dbprovider.NewRegistry(),
		Cipher:   cipher,
		Repo:     dbprovider.NewRepo(nil),
	}
	err := w.Work(context.Background(), stubJob(jobs.ProvisionTeamDatabaseArgs{Provider: "unknown"}, 43))
	if err == nil {
		t.Fatal("want error, got nil")
	}
	var cancelErr *river.JobCancelError
	if !errors.As(err, &cancelErr) {
		t.Errorf("want river.JobCancelError, got %T: %v", err, err)
	}
}

// TestProvisionTeamDatabaseWorker_CancelsOnMissingCipher — a
// Team-tier job that lands on a worker that booted without
// VAULT_ENCRYPTION_KEY (dev mode allowed this per M1 fix bug_014)
// must cancel the job rather than segfault or silently loop.
func TestProvisionTeamDatabaseWorker_CancelsOnMissingCipher(t *testing.T) {
	reg := dbprovider.NewRegistry()
	reg.Register(&mockProvider{name: "scaleway"})
	w := &ProvisionTeamDatabaseWorker{
		Registry: reg,
		Cipher:   nil, // dev-mode boot, no VAULT_ENCRYPTION_KEY
		Repo:     dbprovider.NewRepo(nil),
	}
	err := w.Work(context.Background(), stubJob(jobs.ProvisionTeamDatabaseArgs{Provider: "scaleway"}, 1))
	if err == nil {
		t.Fatal("want error, got nil")
	}
	var cancelErr *river.JobCancelError
	if !errors.As(err, &cancelErr) {
		t.Errorf("want river.JobCancelError, got %T: %v", err, err)
	}
}

// TestProvisionTeamDatabaseWorker_Timeout guards against the latent
// bug where River's 1-minute default JobTimeout would guillotine
// pollUntilActive well before Scaleway RDB reaches `ready`. The
// invariant is `Timeout() >= defaultPollTimeout + provisionSlack` —
// a future refactor that raises either constant without touching the
// override, or moves polling under a different constant, fails this
// test rather than silently re-introducing the bug.
func TestProvisionTeamDatabaseWorker_Timeout(t *testing.T) {
	w := &ProvisionTeamDatabaseWorker{}
	got := w.Timeout(stubJob(jobs.ProvisionTeamDatabaseArgs{}, 1))
	want := defaultPollTimeout + defaultEncryptTimeout + provisionSlack
	if got < want {
		t.Fatalf("Timeout() = %v; want >= defaultPollTimeout + defaultEncryptTimeout + provisionSlack (%v) so outer River deadline outlasts pollUntilActive plus surrounding work",
			got, want)
	}
}

const testCipherKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=" // 32 zero bytes

// testLogger builds a discard-level slog logger for tests so log
// output doesn't clutter -v runs.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// ensureEncrypted: an encrypted instance passes untouched; one without
// encryption gets it switched on and is returned once the provider reports
// it active and encrypted; one that never gets there is an error (the
// instance must not be used).
func TestEnsureEncrypted(t *testing.T) {
	active := func(enc bool) *dbprovider.Instance {
		return &dbprovider.Instance{ProviderID: "rdb-1", State: dbprovider.StateActive, Host: "h", Port: 5432, Encrypted: enc, Settled: true}
	}

	t.Run("already encrypted", func(t *testing.T) {
		m := &mockProvider{rawEncryption: true}
		inst, err := ensureEncrypted(context.Background(), m, active(true), time.Millisecond, testLogger())
		if err != nil || inst == nil || m.enableEncryptCalls.Load() != 0 {
			t.Fatalf("err %v, enable calls %d; want no call", err, m.enableEncryptCalls.Load())
		}
	})

	t.Run("switched on", func(t *testing.T) {
		var n atomic.Int32
		m := &mockProvider{rawEncryption: true, describeFn: func(context.Context, string) (*dbprovider.Instance, error) {
			// Encrypted at once (as Scaleway reports it), then a restart
			// in between ready reads: only three settled reads in a row count.
			switch k := n.Add(1); {
			case k == 1:
				return &dbprovider.Instance{ProviderID: "rdb-1", State: dbprovider.StateProvisioning, Encrypted: true}, nil
			case k == 3:
				r := active(true)
				r.Settled = false // "restarting" maps to StateActive
				return r, nil
			}
			return active(true), nil
		}}
		inst, err := ensureEncrypted(context.Background(), m, active(false), time.Millisecond, testLogger())
		if err != nil || !inst.Encrypted || m.enableEncryptCalls.Load() != 1 {
			t.Fatalf("err %v, inst %+v, enable calls %d; want encrypted after one call", err, inst, m.enableEncryptCalls.Load())
		}
		if got := n.Load(); got < 6 { // 1 provisioning, 2 ready, 3 restarting, 4–6 ready
			t.Errorf("returned after %d reads, want ≥ 6 (three settled reads after the restart)", got)
		}
	})

	t.Run("never encrypted", func(t *testing.T) {
		m := &mockProvider{rawEncryption: true, describeFn: func(context.Context, string) (*dbprovider.Instance, error) {
			return active(false), nil
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := ensureEncrypted(ctx, m, active(false), time.Millisecond, testLogger()); err == nil {
			t.Fatal("instance that never got encryption accepted")
		}
	})

	t.Run("enable refused", func(t *testing.T) {
		m := &mockProvider{rawEncryption: true, enableEncryptionFn: func(context.Context, string) error {
			return dbprovider.ErrInvalidRequest
		}}
		if _, err := ensureEncrypted(context.Background(), m, active(false), time.Millisecond, testLogger()); err == nil {
			t.Fatal("refused enable accepted")
		}
	})
}

func TestIsFinalAttempt(t *testing.T) {
	plain := errors.New("poll: timeout")
	cases := []struct {
		err          error
		attempt, max int
		want         bool
	}{
		{plain, 1, 5, false},
		{plain, 5, 5, true},
		{river.JobCancel(plain), 1, 5, true},
		{fmt.Errorf("wrapped: %w", river.JobCancel(plain)), 2, 5, true},
	}
	for _, c := range cases {
		if got := isFinalAttempt(c.err, c.attempt, c.max); got != c.want {
			t.Errorf("isFinalAttempt(%v, %d/%d) = %v, want %v", c.err, c.attempt, c.max, got, c.want)
		}
	}
}
