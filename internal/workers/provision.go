// Package workers defines River job workers for async provisioning tasks.
package workers

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/eurobase/euroback/internal/storage"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// ProvisionProjectWorker handles async provisioning: S3 bucket creation.
// API key generation has been moved to the synchronous CreateProject flow.
type ProvisionProjectWorker struct {
	river.WorkerDefaults[jobs.ProvisionProjectArgs]
	S3     *storage.S3Client
	DBPool *pgxpool.Pool
	// OnEncryptionFailure is called once when bucket encryption for a
	// plan with its own database still fails on the job's last attempt
	// (ops alert). The project stays active with an unencrypted bucket
	// until ops fixes it. Optional.
	OnEncryptionFailure func(ctx context.Context, projectID, slug string, err error)
}

// Work executes the async provisioning steps for a project.
func (w *ProvisionProjectWorker) Work(ctx context.Context, job *river.Job[jobs.ProvisionProjectArgs]) error {
	args := job.Args
	logger := slog.With("project_id", args.ProjectID, "slug", args.Slug)

	logger.Info("starting async project provisioning (s3 bucket)")

	// Create S3 bucket. Legal-Team-tier projects get Object Lock
	// enabled at bucket-create time so per-object retention headers
	// on PUT are honoured by Scaleway (GoBD §146 Abs. 4 AO WORM). It
	// is a one-time flag — Object Lock cannot be enabled after a
	// bucket exists, so this decision has to be made here at
	// provisioning time. All other tiers create a plain bucket.
	bucketName := fmt.Sprintf("eurobase-%s", args.Slug)
	enableObjectLock := args.Plan == "legal_team"
	logger.Info("creating s3 bucket", "bucket", bucketName, "object_lock", enableObjectLock)
	// A failure here marks the project failed at once (older behaviour,
	// unchanged); the encryption step below never does.
	if err := w.S3.CreateBucketWithObjectLock(ctx, bucketName, enableObjectLock); err != nil {
		logger.Error("failed to create s3 bucket", "error", err)
		w.markFailed(ctx, args.ProjectID)
		return fmt.Errorf("create s3 bucket: %w", err)
	}
	// Plans with a database of their own (Pro+, Team, Legal Team) also
	// get their files encrypted at rest. Run on every attempt, after
	// CreateBucket (which succeeds without doing anything when an
	// earlier attempt created the bucket), so a retry finishes it.
	//
	// A failure never takes the project offline (it is usually paid for
	// by now): River retries the job, and when no attempt is left ops
	// get an alert to switch encryption on by hand.
	if plans.IsDedicatedPlan(args.Plan) {
		if err := w.S3.EnableDefaultEncryption(ctx, bucketName); err != nil {
			logger.Error("failed to enable s3 bucket encryption", "bucket", bucketName,
				"attempt", job.Attempt, "max_attempts", job.MaxAttempts, "error", err)
			if w.OnEncryptionFailure != nil && isFinalAttempt(err, job.Attempt, job.MaxAttempts) {
				w.OnEncryptionFailure(context.WithoutCancel(ctx), args.ProjectID, args.Slug, err)
			}
			return fmt.Errorf("enable s3 bucket encryption: %w", err)
		}
	}

	logger.Info("async project provisioning completed successfully")
	return nil
}

// markFailed updates the project status to 'provisioning_failed'.
func (w *ProvisionProjectWorker) markFailed(ctx context.Context, projectID string) {
	_, err := w.DBPool.Exec(ctx,
		`UPDATE projects SET status = 'provisioning_failed' WHERE id = $1`,
		projectID,
	)
	if err != nil {
		slog.Error("failed to mark project as provisioning_failed",
			"project_id", projectID,
			"error", err,
		)
	}
}
