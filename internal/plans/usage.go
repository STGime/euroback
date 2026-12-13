package plans

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ProjectUsage holds the current resource usage for a project.
type ProjectUsage struct {
	DatabaseSizeMB    float64 `json:"database_size_mb"`
	StorageSizeMB     float64 `json:"storage_size_mb"`
	MAUCount          int     `json:"mau_count"`
	WebhookCount      int     `json:"webhook_count"`
	ProjectCount      int     `json:"project_count"`
	EdgeFunctionCount int     `json:"edge_function_count"`
	// TenantUnavailable: the project's dedicated database couldn't be
	// reached (e.g. still being set up), so DatabaseSizeMB, StorageSizeMB
	// and MAUCount weren't measured and read 0. Not an answer to alert on.
	TenantUnavailable bool `json:"tenant_unavailable,omitempty"`
}

// GetUsage queries the current resource usage for a project.
//
// Tenant-schema queries (db size / storage / MAU) go to the project's
// dedicated database when it has one, else to the shared cluster. A
// dedicated database that can't be reached is never measured on the
// shared cluster: those numbers are skipped and TenantUnavailable set.
// Platform-table queries (webhooks / projects / edge_functions) always
// use the shared pool.
func (s *LimitsService) GetUsage(ctx context.Context, projectID, schemaName string) (*ProjectUsage, error) {
	usage := &ProjectUsage{}
	tenantPool, catalogPool, err := s.tenantPools(ctx, projectID)
	if err != nil {
		// A dedicated database that isn't serving: never measure the
		// shared cluster instead (no schema there, or a stale copy).
		slog.Warn("get usage: dedicated database unavailable; tenant usage not measured", "project_id", projectID, "error", err)
		usage.TenantUnavailable = true
	} else {
		s.measureTenantUsage(ctx, usage, tenantPool, catalogPool, projectID, schemaName)
	}

	// Webhook count.
	err = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM webhooks WHERE project_id = $1`, projectID,
	).Scan(&usage.WebhookCount)
	if err != nil {
		slog.Error("get usage: webhook count failed", "project_id", projectID, "error", err)
		return nil, fmt.Errorf("failed to count webhooks: %w", err)
	}

	// Project count for the owner.
	err = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM projects WHERE owner_id = (SELECT owner_id FROM projects WHERE id = $1) AND status = 'active'`,
		projectID,
	).Scan(&usage.ProjectCount)
	if err != nil {
		slog.Error("get usage: project count failed", "project_id", projectID, "error", err)
		return nil, fmt.Errorf("failed to count projects: %w", err)
	}

	// Edge function count.
	err = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM edge_functions WHERE project_id = $1`, projectID,
	).Scan(&usage.EdgeFunctionCount)
	if err != nil {
		slog.Error("get usage: edge function count failed", "project_id", projectID, "error", err)
		usage.EdgeFunctionCount = 0
	}

	return usage, nil
}

// measureTenantUsage fills the tenant-schema numbers (database size,
// storage, MAU). Each failure is logged and leaves its number at 0.
func (s *LimitsService) measureTenantUsage(ctx context.Context, usage *ProjectUsage, tenantPool, catalogPool *pgxpool.Pool, projectID, schemaName string) {
	// Database size: sum of all table sizes in the tenant schema.
	var dbSizeBytes int64
	err := catalogPool.QueryRow(ctx,
		`SELECT COALESCE(SUM(pg_total_relation_size(quote_ident(schemaname) || '.' || quote_ident(tablename))), 0)
		 FROM pg_tables WHERE schemaname = $1`, schemaName,
	).Scan(&dbSizeBytes)
	if err != nil {
		slog.Error("get usage: db size query failed", "project_id", projectID, "schema", schemaName, "error", err)
		dbSizeBytes = 0
	}
	usage.DatabaseSizeMB = float64(dbSizeBytes) / (1024 * 1024)

	// Storage size: sum of uploaded file sizes tracked in the tenant
	// storage_objects table. Non-fatal on error — storage is platform-managed
	// and may not be populated yet for a new project.
	escSchema := strings.ReplaceAll(schemaName, `"`, `""`)
	var storageBytes int64
	storageQuery := fmt.Sprintf(`SELECT COALESCE(SUM(size_bytes), 0) FROM "%s".storage_objects`, escSchema)
	if err := tenantPool.QueryRow(ctx, storageQuery).Scan(&storageBytes); err != nil {
		slog.Error("get usage: storage size query failed", "project_id", projectID, "schema", schemaName, "error", err)
		storageBytes = 0
	}
	usage.StorageSizeMB = float64(storageBytes) / (1024 * 1024)

	// MAU count: number of users in the tenant schema.
	mauQuery := fmt.Sprintf(`SELECT count(*) FROM "%s".users`, escSchema)
	if err := tenantPool.QueryRow(ctx, mauQuery).Scan(&usage.MAUCount); err != nil {
		slog.Error("get usage: MAU count failed", "project_id", projectID, "schema", schemaName, "error", err)
		usage.MAUCount = 0
	}
}
