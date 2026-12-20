package billing

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/go-chi/chi/v5/middleware"
)

// checkoutRequest is the JSON body of POST /platform/billing/checkout.
// Both fields are required. planCode is validated inside the service
// so the same allow-list applies whether the caller is the console
// or a future CLI.
type checkoutRequest struct {
	ProjectID string `json:"project_id"`
	PlanCode  string `json:"plan_code"`
}

// checkoutResponse mirrors CheckoutResult with JSON-friendly field
// names. Kept separate from the service type so an internal rename
// doesn't leak into the console contract.
type checkoutResponse struct {
	SubscriptionID string     `json:"subscription_id"`
	CheckoutURL    string     `json:"checkout_url"`
	StartsAt       *time.Time `json:"starts_at,omitempty"`
}

// HandleCreateCheckout is POST /platform/billing/checkout. Auth-only
// (relies on the outer platform auth middleware to have populated
// claims); the service does the ownership check on the project.
//
// Error → status mapping:
//
//	ErrBillingDisabled     → 503 (billing not enabled in this env)
//	ErrProjectNotFound     → 404 (not-found = not-owned; deliberate)
//	ErrAlreadySubscribed   → 409 (also fired by the unique index race)
//	ErrInvalidPlan         → 400
//	ErrPlanNotForProject   → 409 (plan would move the data between databases)
//	everything else        → 500 + slog.Error with the wrapped chain
//
// The 503 branch fires *before* JSON parsing so an accidental
// enablement-check inversion doesn't leak internal error details in
// a locked-down environment.
func HandleCreateCheckout(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !svc.Enabled() {
			writeJSONError(w, http.StatusServiceUnavailable, "billing_disabled", "billing is not enabled in this environment")
			return
		}

		claims, ok := auth.ClaimsFromContext(r.Context())
		if !ok || claims == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}

		var req checkoutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_body", "request body must be JSON")
			return
		}
		if req.ProjectID == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_project_id", "project_id is required")
			return
		}
		if req.PlanCode == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_plan_code", "plan_code is required")
			return
		}

		res, err := svc.CreateCheckout(r.Context(), claims.Subject, req.ProjectID, strings.ToLower(req.PlanCode))
		if err != nil {
			switch {
			case errors.Is(err, ErrBillingDisabled):
				writeJSONError(w, http.StatusServiceUnavailable, "billing_disabled", "billing is not enabled in this environment")
			case errors.Is(err, ErrProjectNotFound):
				writeJSONError(w, http.StatusNotFound, "project_not_found", "project not found")
			case errors.Is(err, ErrAlreadySubscribed):
				writeJSONError(w, http.StatusConflict, "already_subscribed", "project already has an active or pending subscription")
			case errors.Is(err, ErrAlreadyScheduled):
				writeJSONError(w, http.StatusConflict, "already_scheduled", "a subscription is already set up to start when the current period ends")
			case errors.Is(err, ErrBillingProfileRequired):
				writeJSONError(w, http.StatusConflict, "billing_profile_required", "please add your billing details before continuing")
			case errors.Is(err, ErrInvalidPlan):
				writeJSONError(w, http.StatusBadRequest, "invalid_plan", err.Error())
			case errors.Is(err, ErrTeamCheckoutDisabled):
				writeJSONError(w, http.StatusServiceUnavailable, "team_checkout_unavailable", "Team can't be paid for yet")
			case errors.Is(err, ErrProPlusCheckoutDisabled):
				writeJSONError(w, http.StatusServiceUnavailable, "pro_plus_checkout_unavailable", "Pro+ can't be paid for yet")
			case errors.Is(err, ErrPlanNotForProject):
				writeJSONError(w, http.StatusConflict, "plan_not_for_project", "this project can't switch to that plan: to use it, create a new project on that plan")
			case errors.Is(err, ErrProjectUpgrading):
				writeJSONError(w, http.StatusConflict, "project_upgrading", "the project is being upgraded; try again once the upgrade has finished")
			default:
				// Echo the chi request ID on the 500 body so a
				// user reporting "checkout failed with error X"
				// gives support a token that correlates to a
				// single ingress log line + slog line.
				reqID := middleware.GetReqID(r.Context())
				slog.Error("billing: checkout failed",
					"request_id", reqID,
					"user_id", claims.Subject,
					"project_id", req.ProjectID,
					"plan_code", req.PlanCode,
					"error", err,
				)
				writeJSONErrorWithRequestID(w, http.StatusInternalServerError, "internal_error", "checkout failed", reqID)
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(checkoutResponse{
			SubscriptionID: res.SubscriptionID,
			CheckoutURL:    res.CheckoutURL,
			StartsAt:       res.StartsAt,
		})
	}
}

// newProjectCheckoutRequest is the JSON body of
// POST /platform/billing/checkout/new-project. All fields required.
// name/slug/region are validated + persisted on pending_projects;
// the actual project is created by the webhook once Mollie confirms
// first payment. See issue #406 for the payment-first flow.
type newProjectCheckoutRequest struct {
	Name     string `json:"name"`
	Slug     string `json:"slug"`
	Region   string `json:"region"`
	PlanCode string `json:"plan_code"`
	// OrgID carries the wizard's Owner picker choice through to the
	// webhook (#610). Three-state encoding matches CreateProjectRequest:
	// absent (JSON key omitted) → auto-attach at project-creation
	// time; null → force personal; UUID → attach to that org (handler
	// verifies admin at checkout-start time; webhook re-verifies).
	// The absent-vs-null distinction is preserved by peeking the raw
	// body below, same trick HandleCreateProject uses.
	OrgID *string `json:"org_id,omitempty"`
}

// newProjectCheckoutResponse mirrors NewProjectCheckoutResult with
// JSON-friendly field names.
type newProjectCheckoutResponse struct {
	PendingProjectID string `json:"pending_project_id"`
	CheckoutURL      string `json:"checkout_url"`
}

// HandleNewProjectCheckout is POST /platform/billing/checkout/new-project.
// Called by the console when a user clicks "Create Project" with a
// paid plan selected. Starts a Mollie checkout WITHOUT creating the
// project — the webhook creates the project after payment lands.
//
// Error → status mapping:
//
//	ErrBillingDisabled  → 503
//	ErrInvalidPlan      → 400 (also: missing fields, plan not pro / pro_plus / team)
//	ErrProPlusCheckoutDisabled / ErrTeamCheckoutDisabled → 503
//	ErrPlanNotPriced    → 400 (plan_limits.price_cents is NULL)
//	everything else     → 500 + slog.Error with the wrapped chain
//
// No ownership check (no project to own yet). No ErrAlreadySubscribed
// branch — pending_projects has an in-flight guard inside the service
// that transparently returns the existing checkout URL rather than
// erroring, so a double-click is a no-op instead of a 409.
func HandleNewProjectCheckout(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !svc.Enabled() {
			writeJSONError(w, http.StatusServiceUnavailable, "billing_disabled", "billing is not enabled in this environment")
			return
		}

		claims, ok := auth.ClaimsFromContext(r.Context())
		if !ok || claims == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}

		bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024))
		if err != nil {
			var mbErr *http.MaxBytesError
			if errors.As(err, &mbErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body too large")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "invalid_body", "request body must be JSON")
			return
		}
		var req newProjectCheckoutRequest
		if err := json.Unmarshal(bodyBytes, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_body", "request body must be JSON")
			return
		}
		// Distinguish "org_id absent" from "org_id: null" — same trick
		// HandleCreateProject uses. A *string flattens both to nil, so
		// peek the raw JSON to know which the client actually sent.
		// Present-and-null → force personal; absent → auto-attach.
		var orgIDExplicit bool
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(bodyBytes, &probe); err == nil {
			_, orgIDExplicit = probe["org_id"]
		}
		if req.Name == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_name", "name is required")
			return
		}
		if req.Slug == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_slug", "slug is required")
			return
		}
		if req.Region == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_region", "region is required")
			return
		}
		if req.PlanCode == "" {
			writeJSONError(w, http.StatusBadRequest, "missing_plan_code", "plan_code is required")
			return
		}

		res, err := svc.NewProjectCheckout(r.Context(), claims.Subject, NewProjectCheckoutRequest{
			Name:          req.Name,
			Slug:          req.Slug,
			Region:        req.Region,
			Plan:          strings.ToLower(req.PlanCode),
			OrgIDExplicit: orgIDExplicit,
			OrgID:         req.OrgID,
			LoginVia:      claims.LoginVia,
			SsoOrgID:      claims.SsoOrgID,
			IsSuperadmin:  claims.IsSuperadmin,
		})
		if err != nil {
			switch {
			case errors.Is(err, ErrBillingDisabled):
				writeJSONError(w, http.StatusServiceUnavailable, "billing_disabled", "billing is not enabled in this environment")
			case errors.Is(err, ErrInvalidPlan):
				writeJSONError(w, http.StatusBadRequest, "invalid_plan", err.Error())
			case errors.Is(err, ErrTeamBetaRequired):
				writeJSONError(w, http.StatusForbidden, "team_beta_required", "Team projects are available to accounts with Team beta access")
			case errors.Is(err, ErrTeamCheckoutDisabled):
				writeJSONError(w, http.StatusServiceUnavailable, "team_checkout_unavailable", "Team projects can't be bought yet")
			case errors.Is(err, ErrProPlusCheckoutDisabled):
				writeJSONError(w, http.StatusServiceUnavailable, "pro_plus_checkout_unavailable", "Pro+ projects can't be bought yet")
			case errors.Is(err, ErrProPlusAccessRequired):
				writeJSONError(w, http.StatusForbidden, "pro_plus_access_required", "Pro+ is available to selected accounts for now")
			case errors.Is(err, ErrPlanNotPriced):
				writeJSONError(w, http.StatusBadRequest, "plan_not_priced", "this plan is not available for direct checkout")
			case errors.Is(err, ErrSlugTaken):
				writeJSONError(w, http.StatusConflict, "slug_taken", "this project name is already in use — please choose another")
			case errors.Is(err, ErrPendingCheckoutInFlight):
				writeJSONError(w, http.StatusConflict, "pending_checkout_in_flight", "another checkout is already in progress for your account — please complete it first or wait a few minutes")
			case errors.Is(err, ErrBillingProfileRequired):
				writeJSONError(w, http.StatusConflict, "billing_profile_required", "please add your billing details before continuing")
			case errors.Is(err, ErrOrgAttachForbidden):
				writeJSONError(w, http.StatusForbidden, "org_attach_forbidden", "you must be an admin of the target organization to attach a project to it")
			case errors.As(err, new(*OrgSSORequiredError)):
				var se *OrgSSORequiredError
				errors.As(err, &se)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":  "that organization requires SSO sign-in; sign in with its SSO to create projects in it",
					"code":   "sso_required_for_org",
					"org_id": se.OrgID,
				})
			default:
				reqID := middleware.GetReqID(r.Context())
				slog.Error("billing: new-project checkout failed",
					"request_id", reqID,
					"user_id", claims.Subject,
					"plan_code", req.PlanCode,
					"error", err,
				)
				writeJSONErrorWithRequestID(w, http.StatusInternalServerError, "internal_error", "checkout failed", reqID)
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(newProjectCheckoutResponse{
			PendingProjectID: res.PendingProjectID,
			CheckoutURL:      res.CheckoutURL,
		})
	}
}

// configResponse is the JSON body of GET /platform/billing/config.
// The console reads this once on billing-page mount to decide
// whether to render the "test mode — no card is charged" banner.
type configResponse struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
	// TeamCheckout: Team can be paid for (TEAM_CHECKOUT_ENABLED); the
	// console shows the Team payment buttons only then.
	TeamCheckout bool `json:"team_checkout"`
	// ProPlusCheckout: the caller can buy Pro+ (PRO_PLUS_CHECKOUT_ENABLED,
	// and pro_plus_access in allowlist mode); the console offers Pro+
	// only then.
	ProPlusCheckout bool `json:"pro_plus_checkout"`
	// ProPlusRenewal: an existing Pro+ project can be paid for
	// (PRO_PLUS_CHECKOUT_ENABLED true or allowlist; the allowlist only
	// limits new Pro+ projects). The project billing page uses this.
	ProPlusRenewal bool `json:"pro_plus_renewal"`
	// ProPlusUpgrade: the caller can move a Free or Pro project to Pro+
	// (PRO_PLUS_UPGRADE_ENABLED, and the Pro+ checkout open for them);
	// the project billing page offers the upgrade only then.
	ProPlusUpgrade bool `json:"pro_plus_upgrade"`
}

// HandleGetConfig is GET /platform/billing/config. Returns the
// current billing feature-flag state and Mollie environment so the
// console can render a test-mode banner on billing surfaces. Kept
// deliberately shallow — no secrets; the only per-user field is
// pro_plus_checkout (one indexed lookup in allowlist mode).
//
// Unlike the other billing handlers, this one does NOT 503 when
// billing is disabled — the console needs to know that fact to
// decide whether to show the upgrade button at all. Returns
// {"enabled": false, "mode": ""} when off.
func HandleGetConfig(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(configResponse{
			Enabled:         svc.Enabled(),
			Mode:            svc.Mode(),
			TeamCheckout:    svc.Enabled() && svc.config.TeamCheckoutEnabled,
			ProPlusCheckout: svc.ProPlusListedFor(r),
			ProPlusRenewal:  svc.Enabled() && svc.config.ProPlusCheckoutEnabled,
			ProPlusUpgrade:  svc.ProPlusUpgradeOpenFor(r),
		})
	}
}

// writeJSONError emits the platform's standard error envelope.
// Non-500 responses omit the request ID (the user-facing error is
// already actionable — "invalid_plan", "already_subscribed"); 500
// responses use writeJSONErrorWithRequestID below so support can
// correlate.
//
// Envelope matches the rest of the platform (tenant, auth, etc.):
// `{"error": <human>, "code": <machine>}`. The old shape used the
// opposite convention (`{"error": <code>, "message": <human>}`),
// which broke every console branch that keyed on err.code — the
// parseAPIError regex extracted the code into .message and
// capitalized it, and parseErrorCode found no "code" field so
// .code stayed undefined. Fixed on #408 review; console callers
// now branch on APIError.code correctly.
func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": message,
		"code":  code,
	})
}

// writeJSONErrorWithRequestID emits the standard envelope plus a
// request_id field. Called from the 500 branch so a user pasting
// their error message into support gives us a token that indexes
// straight into slog + the ingress log. Envelope shape matches
// writeJSONError above — see its doc comment.
func writeJSONErrorWithRequestID(w http.ResponseWriter, status int, code, message, requestID string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]string{
		"error": message,
		"code":  code,
	}
	if requestID != "" {
		body["request_id"] = requestID
	}
	_ = json.NewEncoder(w).Encode(body)
}
