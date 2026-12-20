package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/jackc/pgx/v5"
)

// The subscription swap of a paid upgrade (#685, step 4, PR 2b). The Pro+
// subscription can't exist next to the Pro one before the move (one live
// subscription per project), so the swap happens in two parts:
//
//  1. SwapSubscriptionsAtCutover, inside the upgrade's cutover
//     transaction (the one that flips the project onto its own database
//     and to Pro+): the credited Pro row is closed (canceled), a Pro+ row
//     is opened (active, paid until a month after the payment), the
//     upgrade invoice is linked to it, the checkout goes swap_pending.
//     The project, its plan and its billing change together or not at
//     all.
//  2. finishUpgradeSwap, from the billing sweep (Mollie can't be called
//     inside that transaction): the Pro subscription is cancelled at
//     Mollie, any Pro renewal charged while the project moved is refunded
//     (Pro+ already pays for that time), the Pro+ subscription is created
//     at Mollie on the upgrade payment's mandate, first charge a month
//     after the payment. Then the checkout is done.
//
// A Pro renewal charged after the cutover lands on a canceled row and is
// refunded by the recurring-payment webhook like any charge on a closed
// subscription. A chargeback after the cutover follows the standard path
// (chargeback.go): the invoice is linked to the Pro+ row, which goes
// past_due and, unless the owner pays, ends like any dedicated plan.

// ErrSwapRefused: the checkout can't be swapped (it isn't upgrading any
// more, its payer has no Mollie customer, another subscription bills the
// project). Nothing in the cutover transaction happened; the upgrade
// worker fails the upgrade cleanly (the project stays on the shared
// cluster) instead of retrying with the project frozen.
var ErrSwapRefused = errors.New("the subscriptions can't be swapped")

// SwapSubscriptionsAtCutover closes the credited Pro subscription and opens
// the Pro+ one for a paid upgrade, inside the cutover transaction (run as
// eurobase_migrator). Idempotent: a checkout already swapped is left as it
// is. The caller locks the checkout row (LockUpgradeCheckout) and then the
// project before calling it, the order the billing webhook uses; the
// subscriptions come last.
// LockUpgradeCheckout takes the checkout's row lock, first in the cutover
// transaction (as the webhook, the cancel and RequestPaidUpgrade do).
func LockUpgradeCheckout(ctx context.Context, tx pgx.Tx, checkoutID string) error {
	var id string
	if err := tx.QueryRow(ctx, `SELECT id FROM public.upgrade_checkouts WHERE id = $1 FOR UPDATE`, checkoutID).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: upgrade checkout %s is gone", ErrSwapRefused, checkoutID)
		}
		return fmt.Errorf("lock upgrade checkout %s: %w", checkoutID, err)
	}
	return nil
}

func SwapSubscriptionsAtCutover(ctx context.Context, tx pgx.Tx, checkoutID, projectID string) error {
	var (
		state, toPlan       string
		cProjectID, ownerID *string
		proSubID, invoiceID *string
		paidAt              *time.Time
		priceCents          int
	)
	err := tx.QueryRow(ctx,
		`SELECT state, to_plan, project_id::text, owner_id::text, pro_subscription_id::text,
		        invoice_id::text, paid_at, price_cents
		   FROM public.upgrade_checkouts WHERE id = $1 FOR UPDATE`, checkoutID).
		Scan(&state, &toPlan, &cProjectID, &ownerID, &proSubID, &invoiceID, &paidAt, &priceCents)
	if err != nil {
		return fmt.Errorf("lock upgrade checkout %s: %w", checkoutID, err)
	}
	switch state {
	case "swap_pending", "done":
		return nil // an earlier attempt swapped
	case "upgrading":
	default:
		return fmt.Errorf("%w: upgrade checkout %s is %s, not upgrading", ErrSwapRefused, checkoutID, state)
	}
	if cProjectID == nil || *cProjectID != projectID {
		return fmt.Errorf("%w: upgrade checkout %s isn't for project %s", ErrSwapRefused, checkoutID, projectID)
	}
	if ownerID == nil || paidAt == nil {
		return fmt.Errorf("%w: upgrade checkout %s has no payer or payment time", ErrSwapRefused, checkoutID)
	}
	var customerID *string
	if err := tx.QueryRow(ctx,
		`SELECT mollie_customer_id FROM public.platform_users WHERE id = $1`, *ownerID).Scan(&customerID); err != nil {
		return fmt.Errorf("load the payer of checkout %s: %w", checkoutID, err)
	}
	if customerID == nil || *customerID == "" {
		return fmt.Errorf("%w: the payer of checkout %s has no Mollie customer", ErrSwapRefused, checkoutID)
	}
	// Paid until: the period the upgrade invoice records (set at payment).
	periodEnd := addMonthClamped(*paidAt)
	if invoiceID != nil {
		var end *time.Time
		if err := tx.QueryRow(ctx, `SELECT period_end FROM public.invoices WHERE id = $1`, *invoiceID).Scan(&end); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read the upgrade invoice: %w", err)
		}
		if end != nil {
			periodEnd = *end
		}
	}
	if proSubID != nil {
		tag, err := tx.Exec(ctx,
			`UPDATE public.subscriptions
			    SET status = 'canceled', canceled_at = COALESCE(canceled_at, now())
			  WHERE id = $1 AND project_id = $2 AND status IN ('active', 'past_due')`,
			*proSubID, projectID)
		if err != nil {
			return fmt.Errorf("close the Pro subscription: %w", err)
		}
		if tag.RowsAffected() == 0 {
			slog.Warn("billing.upgrade.swap_pro_already_closed", "checkout_id", checkoutID, "pro_subscription_id", *proSubID)
		}
	}
	// Nothing else may still bill the project (RequestPaidUpgrade refused
	// other subscriptions; cancel, checkout and handover refuse a project
	// being upgraded). Said plainly rather than as a unique-index error.
	var others int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM public.subscriptions
		  WHERE project_id = $1 AND status IN ('incomplete', 'scheduled', 'active', 'past_due', 'beta_grant')`,
		projectID).Scan(&others); err != nil {
		return fmt.Errorf("check subscriptions: %w", err)
	}
	if others > 0 {
		return fmt.Errorf("%w: project %s has %d other live subscription(s)", ErrSwapRefused, projectID, others)
	}
	var proPlusID string
	if err := tx.QueryRow(ctx,
		`INSERT INTO public.subscriptions
		    (project_id, plan, status, mollie_customer_id, price_cents, currency, billing_interval,
		     started_at, next_charge_at)
		 VALUES ($1, $2, 'active', $3, $4, 'EUR', '1 month', $5, $6)
		 RETURNING id`,
		projectID, toPlan, *customerID, priceCents, *paidAt, periodEnd).Scan(&proPlusID); err != nil {
		return fmt.Errorf("open the %s subscription: %w", PlanDisplayName(toPlan), err)
	}
	if invoiceID != nil {
		if _, err := tx.Exec(ctx, `UPDATE public.invoices SET subscription_id = $2 WHERE id = $1`, *invoiceID, proPlusID); err != nil {
			return fmt.Errorf("link the upgrade invoice: %w", err)
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE public.upgrade_checkouts SET state = 'swap_pending', pro_plus_subscription_id = $2 WHERE id = $1`,
		checkoutID, proPlusID); err != nil {
		return fmt.Errorf("mark checkout swap_pending: %w", err)
	}
	return nil
}

// finishUpgradeSwap does the Mollie half of a swap (state swap_pending):
// Pro cancelled, Pro renewals during the move refunded, Pro+ created.
// Each step is idempotent; an error leaves the checkout swap_pending for
// the next sweep.
func (s *Service) finishUpgradeSwap(ctx context.Context, checkoutID string) error {
	var (
		state                string
		projectID, paymentID *string
		mandateID, proSubID  *string
		proPlusSubID         *string
		paidAt, proPeriodEnd *time.Time
		projectName, toPlan  string
		priceCents           int
	)
	err := s.pool.QueryRow(ctx,
		`SELECT c.state, c.project_id::text, c.mollie_payment_id, c.mollie_mandate_id,
		        c.pro_subscription_id::text, c.pro_plus_subscription_id::text, c.paid_at, c.pro_period_end,
		        coalesce(p.name, ''), c.to_plan, c.price_cents
		   FROM public.upgrade_checkouts c
		   LEFT JOIN public.projects p ON p.id = c.project_id
		  WHERE c.id = $1`, checkoutID).
		Scan(&state, &projectID, &paymentID, &mandateID, &proSubID, &proPlusSubID, &paidAt, &proPeriodEnd, &projectName, &toPlan, &priceCents)
	if err != nil {
		return fmt.Errorf("load checkout: %w", err)
	}
	if state != "swap_pending" {
		return nil
	}
	if projectID == nil || paymentID == nil || proPlusSubID == nil || paidAt == nil {
		return fmt.Errorf("checkout %s is swap_pending without its project, payment or Pro+ subscription", checkoutID)
	}

	// 1. Stop charging Pro.
	if proSubID != nil {
		if err := s.cancelProAtMollie(ctx, *proSubID); err != nil {
			return err
		}
		// 2. Pro renewals charged while the project moved: Pro+ pays
		//    from the upgrade payment on.
		if err := s.refundProRenewalsDuringMove(ctx, checkoutID, *projectID, *proSubID, proPeriodEnd, *paidAt); err != nil {
			return err
		}
	}

	// 3. Start charging Pro+, unless the upgrade payment no longer stands.
	payment, err := s.client.GetPayment(ctx, *paymentID)
	if err != nil {
		return fmt.Errorf("read the upgrade payment: %w", err)
	}
	note := ""
	chargedBackNow := false // no "done" mail: the chargeback mail follows
	fullyRefunded := alreadyRefunded(payment) || (payment.AmountRemaining != nil && payment.AmountRemaining.Cents() == 0)
	if mandateID == nil && payment.MandateID != "" {
		mandateID = &payment.MandateID
	}
	fullChargeback := chargedBackCents(payment) >= payment.Amount.Cents()
	switch {
	case chargedBack(payment) && fullChargeback:
		// The standard path: the invoice (linked to the Pro+ row) is marked
		// charged back and the Pro+ subscription goes past due.
		if _, err := s.processChargeback(ctx, payment); err != nil {
			return err
		}
		chargedBackNow = true
		note = "the upgrade payment was charged back; no Pro+ subscription was started at Mollie"
	case fullyRefunded:
		note = "the upgrade payment was refunded outside the checkout; no Pro+ subscription was started at Mollie"
		s.alertOps("Pro+ upgrade payment refunded after the move",
			fmt.Sprintf("Upgrade checkout %s (project %s): the payment was refunded at Mollie after the project moved. Its Pro+ subscription isn't charged: decide whether the project keeps Pro+.", checkoutID, *projectID))
	case mandateID == nil:
		note = "the upgrade payment left no mandate; no Pro+ subscription was started at Mollie"
		s.alertOps("Pro+ subscription not started",
			fmt.Sprintf("Upgrade checkout %s (project %s): the upgrade payment left no mandate, so the Pro+ subscription can't be started at Mollie. The project is paid until a month after the payment: ask the owner to set up a payment method.", checkoutID, *projectID))
	default:
		if chargedBack(payment) {
			// A partial chargeback: left to ops like any other
			// (processChargeback alerts); Pro+ starts as usual.
			s.alertOps("Pro+ upgrade payment partly charged back",
				fmt.Sprintf("Upgrade checkout %s (project %s): part of the upgrade payment was charged back; the Pro+ subscription starts as usual.", checkoutID, *projectID))
		}
		if refundStarted(payment) {
			// A partial refund (e.g. a goodwill gesture): Pro+ is still
			// charged from next month.
			s.alertOps("Pro+ upgrade payment partly refunded",
				fmt.Sprintf("Upgrade checkout %s (project %s): part of the upgrade payment was refunded at Mollie; the Pro+ subscription starts as usual.", checkoutID, *projectID))
		}
		var live bool
		var held *string
		if err := s.pool.QueryRow(ctx,
			`SELECT status = 'active' AND canceled_at IS NULL, mollie_subscription_id
			   FROM public.subscriptions WHERE id = $1`, *proPlusSubID).Scan(&live, &held); err != nil {
			return fmt.Errorf("read the Pro+ subscription: %w", err)
		}
		if live && held == nil {
			var customerID *string
			if err := s.pool.QueryRow(ctx,
				`SELECT mollie_customer_id FROM public.subscriptions WHERE id = $1`, *proPlusSubID).Scan(&customerID); err != nil {
				return fmt.Errorf("read the Pro+ subscription's customer: %w", err)
			}
			if customerID == nil {
				return fmt.Errorf("checkout %s has no customer for the Pro+ subscription", checkoutID)
			}
			subID, adopted, err := ensureRecurringSubscription(ctx, s.pool, s.client, s.alertOps, recurringSpec{
				rowID:          *proPlusSubID,
				projectID:      *projectID,
				customerID:     *customerID,
				plan:           toPlan,
				priceCents:     priceCents,
				mandateID:      *mandateID,
				webhookURL:     fmt.Sprintf("%s/platform/billing/webhook", s.config.WebhookBaseURL),
				description:    fmt.Sprintf("Eurobase %s — %s", PlanDisplayName(toPlan), projectName),
				paidAt:         *paidAt,
				idempotencyKey: "upgrade-subscription:" + checkoutID,
			})
			if err != nil {
				return err
			}
			if subID == "" {
				// The row changed meanwhile (a chargeback made it past due,
				// or it was linked by a concurrent sweep): look again next
				// time.
				return nil
			}
			slog.Info("billing.upgrade.pro_plus_subscription_started", "checkout_id", checkoutID, "mollie_subscription_id", subID, "adopted", adopted)
			// A chargeback that came in while it was being created found no
			// Mollie subscription to stop: stop it here.
			if again, gerr := s.client.GetPayment(ctx, *paymentID); gerr == nil && chargedBack(again) && chargedBackCents(again) >= again.Amount.Cents() {
				if _, cerr := s.client.CancelSubscription(ctx, *customerID, subID); cerr != nil && !errors.Is(cerr, mollie.ErrNotFound) {
					return fmt.Errorf("cancel Pro+ subscription %s after a chargeback: %w", subID, cerr)
				}
				if _, err := s.processChargeback(ctx, again); err != nil {
					return err
				}
				chargedBackNow = true
				note = "the upgrade payment was charged back while the Pro+ subscription was being started; it was cancelled at Mollie"
			}
		}
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE public.upgrade_checkouts SET state = 'done', error = coalesce(nullif($2, ''), error)
		  WHERE id = $1 AND state = 'swap_pending'`, checkoutID, note)
	if err != nil {
		return fmt.Errorf("mark checkout done: %w", err)
	}
	if tag.RowsAffected() > 0 {
		slog.Info("billing.upgrade.swap_done", "checkout_id", checkoutID, "project_id", *projectID, "note", note)
		// Not after a chargeback or a refund made outside the checkout:
		// the mail's next charge and refund offer wouldn't hold.
		if !chargedBackNow && !fullyRefunded {
			s.sendUpgradeMail(ctx, checkoutID, upgradeMailDone)
		}
	}
	return nil
}

// cancelProAtMollie stops the credited Pro subscription at Mollie (the row
// was closed at cutover). Already stopped or gone is fine.
func (s *Service) cancelProAtMollie(ctx context.Context, proSubID string) error {
	var mollieSub, customerID *string
	err := s.pool.QueryRow(ctx,
		`SELECT mollie_subscription_id, mollie_customer_id FROM public.subscriptions WHERE id = $1`, proSubID).
		Scan(&mollieSub, &customerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the Pro subscription: %w", err)
	}
	if mollieSub == nil || *mollieSub == "" || customerID == nil || *customerID == "" {
		return nil
	}
	if _, cerr := s.client.CancelSubscription(ctx, *customerID, *mollieSub); cerr != nil && !errors.Is(cerr, mollie.ErrNotFound) {
		cur, gerr := s.client.GetSubscription(ctx, *customerID, *mollieSub)
		if gerr != nil || !mollieSubscriptionStopped(cur.Status) {
			return fmt.Errorf("cancel the Pro subscription %s at Mollie: %w", *mollieSub, cerr)
		}
	}
	return nil
}

// refundProRenewalsDuringMove refunds every Pro renewal recorded as paid
// for a period after the one the credit was for (the move can take a
// while, and Pro may renew meanwhile): the Pro+ payment already covers
// that time. A renewal is a Pro invoice that isn't the credited period's
// (period_end = pro_period_end) and either pays from about the end of the
// credited period (a day's slack for Mollie's Amsterdam dates) or was
// paid after the upgrade payment (5 minutes' slack for the clocks of the
// gateway and the database).
func (s *Service) refundProRenewalsDuringMove(ctx context.Context, checkoutID, projectID, proSubID string, proPeriodEnd *time.Time, paidAt time.Time) error {
	rows, err := s.pool.Query(ctx,
		`SELECT id, mollie_payment_id FROM public.invoices
		  WHERE subscription_id = $1 AND status = 'paid' AND mollie_payment_id IS NOT NULL
		    AND period_end IS DISTINCT FROM $2::timestamptz
		    AND (($2::timestamptz IS NOT NULL AND period_start >= $2::timestamptz - interval '1 day')
		         OR paid_at > $3::timestamptz - interval '5 minutes')`, proSubID, proPeriodEnd, paidAt)
	if err != nil {
		return fmt.Errorf("list Pro renewals: %w", err)
	}
	type renewal struct{ invoiceID, paymentID string }
	var list []renewal
	for rows.Next() {
		var r renewal
		if err := rows.Scan(&r.invoiceID, &r.paymentID); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range list {
		p, err := s.client.GetPayment(ctx, r.paymentID)
		if err != nil {
			return fmt.Errorf("read Pro renewal %s: %w", r.paymentID, err)
		}
		if chargedBack(p) {
			continue // the bank returned it; the chargeback path records it
		}
		if !refundStarted(p) {
			if err := s.refundOrphanedPayment(ctx, p, "Pro renewal while the project moved to Pro+"); err != nil {
				return fmt.Errorf("refund Pro renewal %s: %w", r.paymentID, err)
			}
		}
		if _, err := s.pool.Exec(ctx,
			`UPDATE public.invoices SET status = 'refunded' WHERE id = $1 AND status = 'paid'`, r.invoiceID); err != nil {
			return fmt.Errorf("mark Pro renewal refunded: %w", err)
		}
		s.alertOps("Pro renewal refunded after a Pro+ upgrade",
			fmt.Sprintf("Upgrade checkout %s (project %s): Pro renewal %s was charged while the project moved and has been refunded.", checkoutID, projectID, r.paymentID))
	}
	return nil
}

// refundLateProRenewals runs the renewal refund again for a swapped
// checkout: a Pro renewal webhook that read the Pro row before the cutover
// committed can record its invoice after finishUpgradeSwap looked.
func (s *Service) refundLateProRenewals(ctx context.Context, checkoutID string) error {
	var projectID, proSubID *string
	var paidAt, proPeriodEnd *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT project_id::text, pro_subscription_id::text, paid_at, pro_period_end
		   FROM public.upgrade_checkouts WHERE id = $1 AND state = 'done'`, checkoutID).
		Scan(&projectID, &proSubID, &paidAt, &proPeriodEnd); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if projectID == nil || proSubID == nil || paidAt == nil {
		return nil
	}
	return s.refundProRenewalsDuringMove(ctx, checkoutID, *projectID, *proSubID, proPeriodEnd, *paidAt)
}
