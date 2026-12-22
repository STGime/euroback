package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/eurobase/euroback/internal/plans"
	"github.com/gorilla/websocket"
)

const (
	// Connection limits per project by plan.
	freeConnectionLimit = 100
	proConnectionLimit  = 10000
)

// connectionLimit is the per-project realtime connection limit: the
// plan's own limit from plan_limits when it is higher than the built-in
// floor for the plan (100 for Free, 10,000 for paid plans), else the
// floor. Projects never get fewer connections than before plan_limits
// was read.
func connectionLimit(plan string, planLimit int) int {
	limit := freeConnectionLimit
	if plans.IsPaidPlan(plan) {
		limit = proConnectionLimit
	}
	if planLimit > limit {
		limit = planLimit
	}
	return limit
}

// ErrUnauthorized is returned by an Authorize callback when the token
// is missing or invalid. The realtime handler maps it to HTTP 401.
var ErrUnauthorized = errors.New("realtime: unauthorized")

// ErrForbidden is returned when the token is valid but the caller is
// not a member of the requested project. Maps to HTTP 403.
var ErrForbidden = errors.New("realtime: forbidden")

// AuthorizedClient is what the Authorize callback returns. ProjectID
// + Plan drive routing and quota; EndUserID + Service drive the
// per-row filter applied at fan-out time (fail closed — see
// shouldReceive):
//
//   - Service=true sees every row regardless of owner column. Mapped
//     to: eb_sk_* apikey (server-side), platform JWT (console/admin).
//   - EndUserID non-empty filters to rows whose recognised owner column
//     equals this value. Mapped to: end-user JWT.
//   - Both empty: anonymous subscriber (eb_pk_* apikey only). Receives
//     nothing — an anon caller can never be proven to be allowed a row.
type AuthorizedClient struct {
	ProjectID string
	Plan      string
	EndUserID string
	Service   bool
	// DeniedTables are tables whose db:<table> channels this client may
	// not subscribe to (a console Viewer: the internal tables).
	DeniedTables map[string]bool
	// APIKeyHash is the SHA-256 (hex) of the API key the client connected
	// with, "" for JWTs. The hub closes the connection once that key no
	// longer exists (SweepRevokedKeys).
	APIKeyHash string
	// ConnectionLimit is the plan's realtime connection limit
	// (plan_limits.ws_connections), 0 when unknown. It only ever raises
	// the built-in limit for the plan (connectionLimit), never lowers it.
	ConnectionLimit int
	// Recheck, when set, reports whether the token the client connected
	// with still gives it this access (not expired, still a member, …).
	// The hub calls it periodically (SweepSessions) and closes the
	// connection on false; an error means the answer is unknown and the
	// connection stays open. API-key clients use SweepRevokedKeys instead.
	Recheck func(ctx context.Context) (bool, error)
}

// Authorize validates the caller's token for the requested project and
// returns the resolved AuthorizedClient. The ProjectID is what the hub
// keys connections on — it lets an apikey token derive the project
// server-side so the caller can omit the project_id query param.
//
// requestedProjectID is the value of the `?project_id=` query param,
// or "" if absent. Implementations may either return that value back
// (after validating membership), or substitute one derived from the
// token (apikey path).
//
// Return ErrUnauthorized for a bad token, ErrForbidden for a valid
// token without access; any other error maps to 500.
type Authorize func(ctx context.Context, token, requestedProjectID string) (AuthorizedClient, error)

// HandleWebSocket returns an http.HandlerFunc that upgrades connections to
// WebSocket on /v1/realtime and manages client lifecycle. Closes #62 —
// the connection is now keyed on the requested project_id (UUID),
// matching what the SDK publisher emits, so events actually reach
// subscribers.
//
// Credentials (required outside dev mode), first match wins:
//
//	Authorization: Bearer <token>  — server-side clients
//	apikey: <key>                  — server-side clients
//	?token=<token>                 — browsers (they can't set headers on a
//	                                 WebSocket); use the public key or a
//	                                 user token there, never the secret key
//
// A key or JWT in a header stays out of URLs, and so out of access logs.
//
// Query parameters:
//
//	project_id  — project UUID the client wants to subscribe to. Required
//	              for JWTs; resolved from an API key.
//
// devMode skips auth and accepts any project_id (or none — falls back
// to a fixed dev project). Production fences in cmd/gateway/main.go
// fail closed if dev mode leaks out.
//
// originChecker rejects upgrades from disallowed origins; nil in dev
// mode accepts any origin. Closes #47.
func HandleWebSocket(hub *Hub, authorize Authorize, originChecker func(*http.Request) bool, devMode bool) http.HandlerFunc {
	upgrader := websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin: func(r *http.Request) bool {
			if devMode {
				return true
			}
			if originChecker == nil {
				return false
			}
			// Browsers always send Origin on a WebSocket handshake; the
			// check stops another site from using a visitor's browser.
			// A client without Origin isn't a browser (a server, a
			// worker), and authenticates with its own token, so there
			// is nothing for the check to protect.
			if r.Header.Get("Origin") == "" {
				return true
			}
			return originChecker(r)
		},
	}

	return func(w http.ResponseWriter, r *http.Request) {
		requestedProjectID := r.URL.Query().Get("project_id")
		var ac AuthorizedClient

		if devMode {
			ac.ProjectID = requestedProjectID
			if ac.ProjectID == "" {
				ac.ProjectID = "dev-project-001"
			}
			ac.Plan = "pro"
			ac.Service = true // dev mode: act as a service client (sees everything)
			slog.Warn("realtime dev mode: accepting unauthenticated websocket",
				"project_id", ac.ProjectID,
			)
		} else {
			token := requestToken(r)
			if token == "" {
				http.Error(w, `{"error":"missing token: send it as Authorization: Bearer, apikey, or ?token="}`, http.StatusUnauthorized)
				return
			}
			if authorize == nil {
				http.Error(w, `{"error":"auth not configured"}`, http.StatusInternalServerError)
				return
			}

			var err error
			ac, err = authorize(r.Context(), token, requestedProjectID)
			if err != nil {
				switch {
				case errors.Is(err, ErrUnauthorized):
					slog.Warn("realtime auth failed", "project_id", requestedProjectID)
					http.Error(w, `{"error":"invalid token"}`, http.StatusUnauthorized)
				case errors.Is(err, ErrForbidden):
					slog.Warn("realtime forbidden", "project_id", requestedProjectID)
					http.Error(w, `{"error":"not a member of this project"}`, http.StatusForbidden)
				default:
					slog.Error("realtime authorize failed", "error", err, "project_id", requestedProjectID)
					http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
				}
				return
			}
			if ac.ProjectID == "" {
				slog.Error("realtime authorize returned empty project_id", "requested", requestedProjectID)
				http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
				return
			}
		}
		projectID := ac.ProjectID
		plan := ac.Plan

		// Enforce per-project connection limit.
		limit := connectionLimit(plan, ac.ConnectionLimit)
		if hub.ConnectionCount(projectID) >= limit {
			slog.Warn("realtime connection limit reached",
				"project_id", projectID,
				"limit", limit,
				"plan", plan,
			)
			http.Error(w, `{"error":"connection limit reached"}`, http.StatusTooManyRequests)
			return
		}

		// Upgrade to WebSocket.
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			slog.Error("websocket upgrade failed", "error", err)
			return
		}

		client := &Client{
			hub:        hub,
			conn:       conn,
			tenantID:   projectID, // hub still uses "tenantID" internally; semantically it's projectID now
			endUserID:  ac.EndUserID,
			service:    ac.Service,
			denied:     ac.DeniedTables,
			apiKeyHash: ac.APIKeyHash,
			recheck:    ac.Recheck,
			send:       make(chan []byte, 256),
		}

		hub.register <- client

		welcome, _ := json.Marshal(map[string]interface{}{
			"type":       "welcome",
			"project_id": projectID,
			"message":    "connected to eurobase realtime",
		})
		client.trySend(welcome)

		go writePump(client)
		go readPump(client)
	}
}

// requestToken returns the client's credential: the Authorization bearer
// token, else the apikey header, else the token query parameter.
func requestToken(r *http.Request) string {
	if h := strings.TrimSpace(r.Header.Get("Authorization")); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if k := strings.TrimSpace(r.Header.Get("apikey")); k != "" {
		return k
	}
	return r.URL.Query().Get("token")
}
