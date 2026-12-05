package customdomain

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/eurobase/euroback/internal/audit"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/go-chi/chi/v5"
)

// PlanGate reports whether the project's plan includes custom domains
// (plans.LimitsService.CheckCustomDomain). nil = no enforcement (tests).
type PlanGate interface {
	CheckCustomDomain(ctx context.Context, projectID string) error
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// refuseOffPlan answers 403 when the plan doesn't include custom domains,
// or 503 when the plan lookup itself failed. Returns true if it wrote a
// response (caller should stop).
func refuseOffPlan(w http.ResponseWriter, r *http.Request, gate PlanGate, projectID string) bool {
	if gate == nil {
		return false
	}
	if err := gate.CheckCustomDomain(r.Context(), projectID); err != nil {
		if !errors.Is(err, plans.ErrNotOnPlan) {
			slog.Error("custom domain: plan check failed", "project_id", projectID, "error", err)
			writeErr(w, http.StatusServiceUnavailable, "couldn't check the project's plan, try again")
			return true
		}
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "Custom domains are available on the Team plan. Upgrade the project to attach your own domain.",
			"code":  "plan_required",
		})
		return true
	}
	return false
}

// HandleList returns the project's custom domains. Viewer+.
func HandleList(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		domains, err := svc.List(r.Context(), projectID)
		if err != nil {
			slog.Error("custom domain: list failed", "project_id", projectID, "error", err)
			writeErr(w, http.StatusInternalServerError, "couldn't list domains")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"domains": domains})
	}
}

// HandleRegister adds a pending custom domain and returns DNS
// instructions. Admin + plan gate.
func HandleRegister(svc *Service, gate PlanGate) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		if refuseOffPlan(w, r, gate, projectID) {
			return
		}
		var req struct {
			Hostname string `json:"hostname"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid body")
			return
		}
		d, err := svc.Register(r.Context(), projectID, req.Hostname)
		if err != nil {
			switch {
			case errors.Is(err, ErrInvalidHostname):
				writeErr(w, http.StatusBadRequest, err.Error())
			case errors.Is(err, ErrHostnameTaken):
				writeErr(w, http.StatusConflict, "that hostname is already registered")
			default:
				slog.Error("custom domain: register failed", "project_id", projectID, "error", err)
				writeErr(w, http.StatusInternalServerError, "couldn't register the domain")
			}
			return
		}
		auditLog(r, projectID, audit.ActionCustomDomainAdded, d.Hostname)
		writeJSON(w, http.StatusCreated, d)
	}
}

// HandleVerify checks the DNS ownership record and updates status. Admin
// + plan gate.
func HandleVerify(svc *Service, gate PlanGate) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		if refuseOffPlan(w, r, gate, projectID) {
			return
		}
		id := chi.URLParam(r, "domainID")
		d, err := svc.Verify(r.Context(), projectID, id)
		if err != nil {
			switch {
			case errors.Is(err, ErrNotFound):
				writeErr(w, http.StatusNotFound, "domain not found")
			case errors.Is(err, ErrDNSUnavailable):
				writeErr(w, http.StatusServiceUnavailable, "couldn't reach DNS to verify right now, try again")
			default:
				slog.Error("custom domain: verify failed", "project_id", projectID, "domain_id", id, "error", err)
				writeErr(w, http.StatusInternalServerError, "couldn't verify the domain")
			}
			return
		}
		if d.Status == "verified" {
			auditLog(r, projectID, audit.ActionCustomDomainVerified, d.Hostname)
		}
		writeJSON(w, http.StatusOK, d)
	}
}

// HandleDelete removes a custom domain. Admin.
func HandleDelete(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "id")
		id := chi.URLParam(r, "domainID")
		hostname, err := svc.Delete(r.Context(), projectID, id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				writeErr(w, http.StatusNotFound, "domain not found")
				return
			}
			slog.Error("custom domain: delete failed", "project_id", projectID, "domain_id", id, "error", err)
			writeErr(w, http.StatusInternalServerError, "couldn't delete the domain")
			return
		}
		auditLog(r, projectID, audit.ActionCustomDomainRemoved, hostname)
		w.WriteHeader(http.StatusNoContent)
	}
}

func auditLog(r *http.Request, projectID, action, target string) {
	svc := audit.FromContext(r.Context())
	if svc == nil {
		return
	}
	actorID, actorEmail := audit.ActorFromContext(r.Context())
	svc.Log(r.Context(), projectID, actorID, actorEmail, action,
		audit.WithTarget("custom_domain", target),
		audit.WithIP(r.RemoteAddr))
}
