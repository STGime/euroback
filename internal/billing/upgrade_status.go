package billing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
)

// ProPlusUpgradeOpenFor reports whether the caller may start a paid upgrade
// to Pro+ (the billing config's pro_plus_upgrade).
func (s *Service) ProPlusUpgradeOpenFor(r *http.Request) bool {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok || claims == nil {
		return false
	}
	return s.upgradeCheckoutOpen(r.Context(), claims.Subject) == nil
}

// UpgradeStatus is what the project's owner sees of the latest paid
// upgrade: a phase for the console, not the internal states.
//
//	none           no upgrade to show
//	awaiting_payment the checkout is open at Mollie
//	payment_failed the payment didn't go through (recently)
//	starting       paid, the move is about to start
//	moving         the move runs (step: preparing / copying / switching)
//	finishing      moved; billing is being switched over
//	done           moved and billed as Pro+ (recently)
//	refunding / refunded  the move didn't happen; the payment goes back
//	moving_back / moved_back  an agreed rollback runs / ran (refunded)
type UpgradeStatus struct {
	Phase       string    `json:"phase"`
	Step        string    `json:"step,omitempty"`
	AmountCents int       `json:"amount_cents,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
}

// upgradeStatusRecent: how long a finished upgrade (done, refunded, failed
// payment) is still shown.
const upgradeStatusRecent = 7 * 24 * time.Hour

// UpgradeStatusFor returns the latest paid upgrade of the caller's project
// (owner only). Works whatever the flag says: a checkout opened before it
// was switched off still finishes.
func (s *Service) UpgradeStatusFor(ctx context.Context, userID, projectID string) (*UpgradeStatus, error) {
	if !s.enabled {
		return nil, ErrBillingDisabled
	}
	var owner bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.projects WHERE id = $1 AND owner_id = $2::uuid)`,
		projectID, userID).Scan(&owner); err != nil {
		return nil, err
	}
	if !owner {
		return nil, ErrProjectNotFound
	}
	var id, state string
	var amount int
	var updated time.Time
	var hasPayment bool
	err := s.pool.QueryRow(ctx,
		`SELECT id, state, amount_cents, updated_at, mollie_payment_id IS NOT NULL
		   FROM public.upgrade_checkouts
		  WHERE project_id = $1
		  ORDER BY created_at DESC LIMIT 1`, projectID).Scan(&id, &state, &amount, &updated, &hasPayment)
	if errors.Is(err, pgx.ErrNoRows) {
		return &UpgradeStatus{Phase: "none"}, nil
	}
	if err != nil {
		return nil, err
	}
	st := &UpgradeStatus{AmountCents: amount, UpdatedAt: &updated}
	recent := time.Since(updated) < upgradeStatusRecent
	switch state {
	case "open":
		st.Phase = "awaiting_payment"
		if !hasPayment {
			st.Phase = "none"
		}
	case "expired", "failed_payment":
		st.Phase = "payment_failed"
		if !hasPayment {
			st.Phase = "none" // given up before any payment was made
		}
	case "paid":
		st.Phase = "starting"
	case "upgrading":
		st.Phase = "moving"
		if s.upgrades != nil {
			if u, err := s.upgrades.UpgradeStateForCheckout(ctx, id); err == nil {
				switch u {
				case "requested", "provisioning":
					st.Step = "preparing"
				case "copying":
					st.Step = "copying"
				case "cutting_over":
					st.Step = "switching"
				case "live", "confirmed":
					st.Phase = "finishing"
				case "rolling_back":
					st.Phase = "moving_back"
				case "failed", "rolled_back":
					st.Phase = "refunding"
				case "":
					st.Phase = "starting"
				}
			}
		}
	case "swap_pending":
		st.Phase = "finishing"
	case "done":
		st.Phase = "done"
	case "refund_pending":
		st.Phase = "refunding"
	case "refunded":
		st.Phase = "refunded"
	case "rollback_pending":
		st.Phase = "moving_back"
	case "rolled_back":
		st.Phase = "moved_back"
	default:
		// reversed (charged back): handled by the payment-problem flow.
		st.Phase = "none"
	}
	switch st.Phase {
	case "done", "refunded", "payment_failed", "moved_back":
		if !recent {
			return &UpgradeStatus{Phase: "none"}, nil
		}
	case "none":
		return &UpgradeStatus{Phase: "none"}, nil
	}
	return st, nil
}

// HandleUpgradeStatus is GET /platform/billing/projects/{project_id}/upgrade-status.
func HandleUpgradeStatus(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := auth.ClaimsFromContext(r.Context())
		if !ok || claims == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
			return
		}
		projectID := chi.URLParam(r, "project_id")
		st, err := svc.UpgradeStatusFor(r.Context(), claims.Subject, projectID)
		if err != nil {
			writeUpgradeError(w, err, claims.Subject, projectID)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st)
	}
}
