package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/billing/mollie"
)

// ResumePendingActivation finishes a new-project checkout whose activation
// never completed. The webhook answers Mollie 200 even when the activation
// fails (no retry storm), so a failure after the payment (a database error
// between creating the project and recording its subscription, a crash)
// would otherwise leave a paid project without a subscription, or a paid
// checkout without a project, until someone noticed. The pending sweep
// calls this for pending rows that hold a payment and are older than a
// webhook round trip.
//
// It reads the payment from Mollie and acts like a delivery would:
// a paid first payment is activated (idempotent: the activation lock, the
// "subscription already recorded" guard and project adoption make a
// repeat safe), a failed / cancelled / expired one drops the pending row,
// an open one is left for later. A refunded or charged-back payment is
// never activated: the row is dropped and ops are told.
func (s *Service) ResumePendingActivation(ctx context.Context, pendingID, paymentID string) error {
	payment, err := s.client.GetPayment(ctx, paymentID)
	if err != nil {
		if errors.Is(err, mollie.ErrNotFound) {
			slog.Error("billing.pending_resume.payment_not_found", "pending_project_id", pendingID, "mollie_payment_id", paymentID)
			return nil
		}
		return fmt.Errorf("fetch payment %s: %w", paymentID, err)
	}
	if got := payment.Metadata["pending_project_id"]; got != pendingID {
		slog.Error("billing.pending_resume.payment_for_other_pending_row",
			"pending_project_id", pendingID, "mollie_payment_id", paymentID, "payment_pending_project_id", got)
		return nil
	}
	switch payment.Status {
	case "failed", "canceled", "expired":
		return s.markPaymentFailure(ctx, payment)
	case "paid":
	default:
		return nil // still open at Mollie
	}
	if payment.SequenceType != mollie.SequenceTypeFirst {
		return nil
	}
	// Paid moments ago: the webhook is on its way.
	if payment.PaidAt != nil && time.Since(*payment.PaidAt) < pendingResumeMinAge {
		return nil
	}
	if refundStarted(payment) || payment.AmountChargedBack != nil {
		slog.Warn("billing.pending_resume.payment_reversed_not_activating",
			"pending_project_id", pendingID, "mollie_payment_id", paymentID)
		s.dropPendingProject(ctx, pendingID)
		s.alertOps("Unfinished checkout dropped",
			fmt.Sprintf("The new-project checkout for payment `%s` never finished and the payment was refunded or charged back since, so no project is activated. Check for a project left without a subscription.", paymentID))
		return nil
	}
	slog.Warn("billing.pending_resume.activating", "pending_project_id", pendingID, "mollie_payment_id", paymentID)
	if err := s.activateNewProjectFromFirstPayment(ctx, payment, pendingID); err != nil {
		return err
	}
	// The activation also returns nil when a concurrent delivery holds
	// it; only report one that finished (row gone).
	var stillPending bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.pending_projects WHERE id = $1)`, pendingID,
	).Scan(&stillPending); err != nil || stillPending {
		return err
	}
	s.alertOps("Unfinished checkout completed",
		fmt.Sprintf("The new-project checkout for payment `%s` hadn't finished after the webhook; the billing sweep completed it (project activated, or the payment refunded when that wasn't possible).", paymentID))
	return nil
}
