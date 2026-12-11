package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pro+ allowlist admin handlers (000185). With
// PRO_PLUS_CHECKOUT_ENABLED=allowlist, only accounts with
// platform_users.pro_plus_access can see and buy Pro+ projects. Same
// shape as the Legal-Team beta handlers; kept as a file of its own so
// "who can buy Pro+" stays one search.

// UserHasProPlusAccess reads platform_users.pro_plus_access. A missing
// user has no access.
func UserHasProPlusAccess(ctx context.Context, pool *pgxpool.Pool, userID string) (bool, error) {
	if userID == "" {
		return false, nil
	}
	var granted bool
	err := pool.QueryRow(ctx,
		`SELECT COALESCE(pro_plus_access, false) FROM public.platform_users WHERE id = $1::uuid`,
		userID,
	).Scan(&granted)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return granted, err
}

// AdminListProPlusAccessUsers lists every account with Pro+ access and
// the number of active Pro+ projects it owns. Superadmin only (gated
// upstream).
func AdminListProPlusAccessUsers(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := pool.Query(r.Context(),
			`SELECT u.id, u.email, u.display_name, u.pro_plus_access_granted_at,
			        grantor.email, u.created_at,
			        COALESCE(
			          (SELECT count(*) FROM public.projects p
			             WHERE p.owner_id = u.id
			               AND p.plan = 'pro_plus'
			               AND p.status = 'active'),
			          0)
			   FROM public.platform_users u
			   LEFT JOIN public.platform_users grantor
			          ON grantor.id = u.pro_plus_access_granted_by
			  WHERE u.pro_plus_access = true
			  ORDER BY u.pro_plus_access_granted_at DESC NULLS LAST, u.created_at DESC
			  LIMIT 500`,
		)
		if err != nil {
			http.Error(w, `{"error":"query failed"}`, http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		out := make([]TeamBetaEntry, 0)
		for rows.Next() {
			var e TeamBetaEntry
			if err := rows.Scan(&e.UserID, &e.Email, &e.DisplayName, &e.GrantedAt,
				&e.GrantedByEmail, &e.CreatedAt, &e.ActiveTeamProjects); err != nil {
				http.Error(w, `{"error":"scan failed"}`, http.StatusInternalServerError)
				return
			}
			out = append(out, e)
		}
		if err := rows.Err(); err != nil {
			http.Error(w, `{"error":"query failed"}`, http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"entries": out,
			"total":   len(out),
		})
	}
}

// AdminGrantProPlusAccess sets pro_plus_access on an account, records
// who granted it and when, and audits.
func AdminGrantProPlusAccess(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := strings.TrimSpace(chi.URLParam(r, "id"))
		if userID == "" {
			http.Error(w, `{"error":"user id required"}`, http.StatusBadRequest)
			return
		}
		tag, err := pool.Exec(r.Context(),
			`UPDATE public.platform_users
			    SET pro_plus_access            = true,
			        pro_plus_access_granted_at = now(),
			        pro_plus_access_granted_by = NULLIF($2, '')::uuid
			  WHERE id = $1::uuid`,
			userID, actorUserID(r))
		if err != nil {
			http.Error(w, `{"error":"update failed"}`, http.StatusInternalServerError)
			return
		}
		if tag.RowsAffected() == 0 {
			http.Error(w, `{"error":"user not found"}`, http.StatusNotFound)
			return
		}
		writeAudit(r, audit.ActionProPlusAccessGranted, userID)
		w.WriteHeader(http.StatusNoContent)
	}
}

// AdminRevokeProPlusAccess clears pro_plus_access. Only new purchases
// are affected: the account's Pro+ projects keep running and can still
// renew.
func AdminRevokeProPlusAccess(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := strings.TrimSpace(chi.URLParam(r, "id"))
		if userID == "" {
			http.Error(w, `{"error":"user id required"}`, http.StatusBadRequest)
			return
		}
		tag, err := pool.Exec(r.Context(),
			`UPDATE public.platform_users SET pro_plus_access = false WHERE id = $1::uuid`,
			userID)
		if err != nil {
			http.Error(w, `{"error":"update failed"}`, http.StatusInternalServerError)
			return
		}
		if tag.RowsAffected() == 0 {
			http.Error(w, `{"error":"user not found"}`, http.StatusNotFound)
			return
		}
		writeAudit(r, audit.ActionProPlusAccessRevoked, userID)
		w.WriteHeader(http.StatusNoContent)
	}
}
