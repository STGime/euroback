package workers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/jobs"
)

// TestRestoreTeamDatabaseWorker_Timeout guards against the same
// latent bug fixed on ProvisionTeamDatabaseWorker: River's 1-minute
// default JobTimeout kills pollUntilActive well before the restored
// Scaleway RDB instance finishes WAL replay + reaches `ready`. The
// invariant is `Timeout() >= defaultRestorePollTimeout + restoreSlack`.
func TestRestoreTeamDatabaseWorker_Timeout(t *testing.T) {
	w := &RestoreTeamDatabaseWorker{}
	got := w.Timeout(stubJob(jobs.RestoreTeamDatabaseArgs{}, 1))
	want := defaultRestorePollTimeout + defaultEncryptTimeout + restoreSlack
	if got < want {
		t.Fatalf("Timeout() = %v; want >= defaultRestorePollTimeout + defaultEncryptTimeout + restoreSlack (%v) so outer River deadline outlasts pollUntilActive plus surrounding work",
			got, want)
	}
}

// waitForRestore returns the instance once the snapshot has been seen
// restoring and is done, and the instance is ready with an endpoint.
func TestWaitForRestore_Finishes(t *testing.T) {
	reads := 0
	m := &mockProvider{
		snapshotRestoringFn: func(context.Context, string) (bool, error) {
			reads++
			return reads < 3, nil // restoring, restoring, done
		},
		describeFn: func(context.Context, string) (*dbprovider.Instance, error) {
			return &dbprovider.Instance{ProviderID: "new", State: dbprovider.StateActive, Settled: true, Host: "h", Port: 5432}, nil
		},
	}
	inst, err := waitForRestore(context.Background(), m, "bkp", "new", time.Millisecond, time.Second, slog.Default())
	if err != nil || inst == nil || inst.Host != "h" {
		t.Fatalf("got %+v, %v", inst, err)
	}
	if reads != 3 {
		t.Errorf("snapshot reads = %d, want 3", reads)
	}
}

// A "not restoring" read before the restore was ever seen running
// doesn't end the wait inside the start grace.
func TestWaitForRestore_StartGrace(t *testing.T) {
	old := restoreStartGrace
	restoreStartGrace = 50 * time.Millisecond
	defer func() { restoreStartGrace = old }()
	start := time.Now()
	m := &mockProvider{
		snapshotRestoringFn: func(context.Context, string) (bool, error) { return false, nil },
		describeFn: func(context.Context, string) (*dbprovider.Instance, error) {
			return &dbprovider.Instance{State: dbprovider.StateActive, Settled: true, Host: "h", Port: 1}, nil
		},
	}
	if _, err := waitForRestore(context.Background(), m, "bkp", "new", time.Millisecond, time.Second, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Errorf("returned after %s, before the start grace", time.Since(start))
	}
}

// A snapshot in the provider's error state ends the wait with an error;
// an instance that isn't settled keeps it waiting until the timeout.
func TestWaitForRestore_Failures(t *testing.T) {
	m := &mockProvider{
		snapshotRestoringFn: func(context.Context, string) (bool, error) {
			return false, fmt.Errorf("%w: boom", dbprovider.ErrRestoreFailed)
		},
	}
	if _, err := waitForRestore(context.Background(), m, "bkp", "new", time.Millisecond, time.Second, slog.Default()); !errors.Is(err, dbprovider.ErrRestoreFailed) {
		t.Errorf("error state: got %v", err)
	}
	m = &mockProvider{
		snapshotRestoringFn: func(context.Context, string) (bool, error) { return false, nil },
		describeFn: func(context.Context, string) (*dbprovider.Instance, error) {
			return &dbprovider.Instance{State: dbprovider.StateActive, Settled: false, Host: "h", Port: 1}, nil
		},
	}
	old := restoreStartGrace
	restoreStartGrace = 0
	defer func() { restoreStartGrace = old }()
	if _, err := waitForRestore(context.Background(), m, "bkp", "new", time.Millisecond, 30*time.Millisecond, slog.Default()); err == nil {
		t.Error("unsettled instance: want a timeout error")
	}
}
