package gateway

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// upgradeFrozenJSON is the answer to a console / MCP / CLI request that
// would change a project while its upgrade copies it (#685).
const upgradeFrozenJSON = `{"error":"project_upgrading","message":"The project is moving to its own database. Changes are paused for a few minutes; reads still work. Retry shortly."}`

// upgradeFreezeStates are the upgrade states in which the project's
// shared copy is being read for the move, or the project is being moved
// back to it (rolling_back): anything written then would be lost.
const upgradeFreezeSQL = `SELECT EXISTS (SELECT 1 FROM public.project_upgrades
	 WHERE project_id = $1 AND state IN ('copying', 'cutting_over', 'rolling_back'))`

// readOnlyMethod reports whether a request can't change anything.
func readOnlyMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// upgradeFrozen reports whether the project is in an upgrade's freeze.
// project_upgrades is revoked from the gateway role (000117), so it is
// read on the developer pool. A failed read counts as frozen: a write
// that lands on the shared copy during the move is lost.
func upgradeFrozen(ctx context.Context, developerPool *pgxpool.Pool, projectID string) bool {
	if developerPool == nil {
		return false
	}
	var frozen bool
	if err := developerPool.QueryRow(ctx, upgradeFreezeSQL, projectID).Scan(&frozen); err != nil {
		slog.Error("upgrade freeze: check failed; refusing the write", "project_id", projectID, "error", err)
		return true
	}
	return frozen
}

// writeUpgradeFrozen answers 503 project_upgrading.
func writeUpgradeFrozen(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "60")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(upgradeFrozenJSON))
}

// upgradeFreezeMiddleware applies the freeze to project routes outside
// /platform/projects/{id} that change the project (PATCH /v1/tenants/{id}
// writes OAuth secrets to the project's vault). The project id is the
// {id} URL parameter.
func upgradeFreezeMiddleware(developerPool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !readOnlyMethod(r.Method) && upgradeFrozen(r.Context(), developerPool, chi.URLParam(r, "id")) {
				writeUpgradeFrozen(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
