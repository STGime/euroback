package billing

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/jackc/pgx/v5"
)

// Rollback of a paid upgrade (#685, step 4, PR 3). An admin rolls a live
// upgrade back within its window (the owner's consent); the owner gets the
// upgrade payment back in full and, coming from Pro, their Pro subscription
// as it was. Like the swap, in two parts:
//
//  1. SwapBackAtRollback, inside the rollback worker's transaction (the one
//     that moves the project back to the shared cluster and its old plan):
//     the Pro+ row is closed, a Pro row restored (same price and customer,
//     next charge on the original renewal date; cancelled at period end if
//     the owner had cancelled Pro+), the checkout goes rollback_pending.
//  2. finishRollback, from the billing sweep: Pro+ cancelled at Mollie, the
//     upgrade payment refunded in full (refundUpgradeCheckout; first, so
//     nothing else holds it back), the restored Pro subscription created
//     at Mollie (on the mandate the old Pro subscription used, from its
//     renewal date), the checkout rolled_back.
//
// A payment that was charged back (in full or in part) gets no refund (the
// bank returned it; ops refund any rest by hand) and Pro isn't restarted
// at Mollie: the restored Pro row runs to its renewal date, which the
// earlier Pro payment covered, then ends (Free unless the owner subscribes
// again). The same when no mandate is left to charge Pro on.

// SwapBackAtRollback undoes a paid upgrade's subscription swap inside the
// rollback transaction (run as eurobase_migrator). The caller locks the
// checkout (LockUpgradeCheckout), then the project. Idempotent; refusals
// are ErrSwapRefused (nothing changed: the rollback is refused).
func SwapBackAtRollback(ctx context.Context, tx pgx.Tx, checkoutID, projectID string) error {
	var (
		state, fromPlan        string
		cProjectID, ownerID    *string
		proSubID, proPlusSubID *string
	)
	if err := tx.QueryRow(ctx,
		`SELECT state, from_plan, project_id::text, owner_id::text, pro_subscription_id::text, pro_plus_subscription_id::text
		   FROM public.upgrade_checkouts WHERE id = $1 FOR UPDATE`, checkoutID).
		Scan(&state, &fromPlan, &cProjectID, &ownerID, &proSubID, &proPlusSubID); err != nil {
		return fmt.Errorf("lock upgrade checkout %s: %w", checkoutID, err)
	}
	switch state {
	case "rollback_pending", "rolled_back":
		return nil // an earlier attempt swapped back
	case "done":
	default:
		return fmt.Errorf("%w: upgrade checkout %s is %s, not done", ErrSwapRefused, checkoutID, state)
	}
	if cProjectID == nil || *cProjectID != projectID || proPlusSubID == nil {
		return fmt.Errorf("%w: upgrade checkout %s isn't this project's or has no Pro+ subscription", ErrSwapRefused, checkoutID)
	}
	var owner string
	if err := tx.QueryRow(ctx, `SELECT owner_id::text FROM public.projects WHERE id = $1`, projectID).Scan(&owner); err != nil {
		return fmt.Errorf("read the project's owner: %w", err)
	}
	if ownerID == nil || *ownerID != owner {
		return fmt.Errorf("%w: the project changed owner since the upgrade", ErrSwapRefused)
	}
	// The Pro+ row: closed (its Mollie subscription is cancelled by the
	// sweep). Whether the owner had cancelled it decides the restored Pro.
	var ppStatus string
	var ppCanceledAt *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT status, canceled_at FROM public.subscriptions WHERE id = $1 AND project_id = $2 FOR UPDATE`,
		*proPlusSubID, projectID).Scan(&ppStatus, &ppCanceledAt); err != nil {
		return fmt.Errorf("%w: read the Pro+ subscription: %v", ErrSwapRefused, err)
	}
	// Cancelled by the owner (at period end) or already ended: the
	// restored Pro doesn't renew either.
	ownerCancelled := ppCanceledAt != nil || (ppStatus != "active" && ppStatus != "past_due")
	if _, err := tx.Exec(ctx,
		`UPDATE public.subscriptions
		    SET status = 'canceled', canceled_at = COALESCE(canceled_at, now())
		  WHERE id = $1 AND status IN ('active', 'past_due')`, *proPlusSubID); err != nil {
		return fmt.Errorf("close the Pro+ subscription: %w", err)
	}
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
	if fromPlan == "pro" && proSubID == nil {
		return fmt.Errorf("%w: the credited Pro subscription of checkout %s is gone", ErrSwapRefused, checkoutID)
	}
	var restoredID *string
	if fromPlan == "pro" {
		var (
			price               int
			customer            *string
			nextCharge, started *time.Time
			proPeriodEnd        *time.Time
		)
		if err := tx.QueryRow(ctx,
			`SELECT s.price_cents, s.mollie_customer_id, s.next_charge_at, s.started_at, c.pro_period_end
			   FROM public.subscriptions s, public.upgrade_checkouts c
			  WHERE s.id = $1 AND c.id = $2`, *proSubID, checkoutID).
			Scan(&price, &customer, &nextCharge, &started, &proPeriodEnd); err != nil {
			return fmt.Errorf("read the credited Pro subscription: %w", err)
		}
		// The credited period's end: the old row's next charge may have
		// moved on with a renewal during the move (refunded since).
		if proPeriodEnd != nil {
			nextCharge = proPeriodEnd
		}
		var id string
		if err := tx.QueryRow(ctx,
			`INSERT INTO public.subscriptions
			    (project_id, plan, status, mollie_customer_id, price_cents, currency, billing_interval,
			     started_at, next_charge_at, canceled_at, predecessor_id)
			 VALUES ($1, 'pro', 'active', $2, $3, 'EUR', '1 month', COALESCE($4, now()), $5,
			         CASE WHEN $6 THEN now() END, $7)
			 RETURNING id`,
			projectID, customer, price, started, nextCharge, ownerCancelled, *proSubID).Scan(&id); err != nil {
			return fmt.Errorf("restore the Pro subscription: %w", err)
		}
		restoredID = &id
	}
	// The end of Pro+ (an immediate cancel) may have suspended the project
	// for deletion as a dedicated plan; back on its old plan that no
	// longer applies.
	if err := reactivateAfterPlanEnd(ctx, tx, projectID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE public.upgrade_checkouts
		    SET state = 'rollback_pending', restored_pro_subscription_id = $2, error = 'the upgrade was rolled back'
		  WHERE id = $1`, checkoutID, restoredID); err != nil {
		return fmt.Errorf("mark checkout rollback_pending: %w", err)
	}
	return nil
}

// finishRollback does the Mollie half of a rollback (rollback_pending).
// Each step is idempotent; an error leaves the checkout for the next sweep.
func (s *Service) finishRollback(ctx context.Context, checkoutID string) error {
	var (
		state                  string
		projectID, paymentID   *string
		invoiceID, mandateID   *string
		proSubID, proPlusSubID *string
		restoredID             *string
		projectName            string
		refundedAt             *time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT c.state, c.project_id::text, c.mollie_payment_id, c.invoice_id::text, c.mollie_mandate_id,
		        c.pro_subscription_id::text, c.pro_plus_subscription_id::text, c.restored_pro_subscription_id::text,
		        coalesce(p.name, ''), c.refunded_at
		   FROM public.upgrade_checkouts c
		   LEFT JOIN public.projects p ON p.id = c.project_id
		  WHERE c.id = $1`, checkoutID).
		Scan(&state, &projectID, &paymentID, &invoiceID, &mandateID, &proSubID, &proPlusSubID, &restoredID, &projectName, &refundedAt)
	if err != nil {
		return fmt.Errorf("load checkout: %w", err)
	}
	if state != "rollback_pending" {
		return nil
	}
	if projectID == nil || paymentID == nil {
		return fmt.Errorf("checkout %s is rollback_pending without its project or payment", checkoutID)
	}

	// 1. Stop charging Pro+.
	if proPlusSubID != nil {
		if err := s.cancelProAtMollie(ctx, *proPlusSubID); err != nil {
			return err
		}
	}

	payment, err := s.client.GetPayment(ctx, *paymentID)
	if err != nil {
		return fmt.Errorf("read the upgrade payment: %w", err)
	}
	// 2. Charged back (in full or in part): nothing is refunded (the bank
	//    returned the money). The restored Pro keeps the period the
	//    earlier Pro payment covered but isn't started at Mollie: it ends
	//    at its renewal date (Free unless the owner subscribes again).
	//    After our refund was recorded, a chargeback is the bank paying
	//    the money back a second time: the owner keeps the restored Pro
	//    and ops dispute it (the webhook alerts them).
	if chargedBack(payment) && refundedAt == nil {
		return s.rollbackChargedBack(ctx, checkoutID, *projectID, invoiceID, payment)
	}

	// 3. The full refund first, so a problem restoring Pro never holds the
	//    owner's money back (refundUpgradeCheckout: once, recorded; a
	//    partial refund made elsewhere is noted for ops). The checkout
	//    stays rollback_pending until Pro is restored.
	if refundedAt == nil {
		if err := s.refundUpgradeCheckout(ctx, checkoutID); err != nil {
			return err
		}
		var st string
		if err := s.pool.QueryRow(ctx, `SELECT state FROM public.upgrade_checkouts WHERE id = $1`, checkoutID).Scan(&st); err != nil {
			return err
		}
		if st == "reversed" {
			// Charged back while the refund was being made (the reverse
			// also ended the restored Pro at its renewal date).
			return nil
		}
	}

	// 4. Restore Pro at Mollie, on the mandate the old Pro subscription
	//    used (else the upgrade payment's).
	note := ""
	if restoredID != nil {
		var (
			live       bool
			held       *string
			customerID *string
			price      int
			nextCharge *time.Time
		)
		if err := s.pool.QueryRow(ctx,
			`SELECT status = 'active' AND canceled_at IS NULL, mollie_subscription_id, mollie_customer_id, price_cents, next_charge_at
			   FROM public.subscriptions WHERE id = $1`, *restoredID).
			Scan(&live, &held, &customerID, &price, &nextCharge); err != nil {
			return fmt.Errorf("read the restored Pro subscription: %w", err)
		}
		if live && held == nil {
			mandate := ""
			if proSubID != nil && customerID != nil {
				var oldSub *string
				if err := s.pool.QueryRow(ctx, `SELECT mollie_subscription_id FROM public.subscriptions WHERE id = $1`, *proSubID).Scan(&oldSub); err == nil && oldSub != nil {
					if sub, gerr := s.client.GetSubscription(ctx, *customerID, *oldSub); gerr == nil {
						mandate = sub.MandateID
					}
				}
			}
			if mandate == "" && mandateID != nil {
				mandate = *mandateID
			}
			if mandate == "" {
				mandate = payment.MandateID
			}
			if customerID == nil || mandate == "" {
				// Nothing to charge Pro on: it runs to its renewal date and
				// ends there (Free unless the owner subscribes again).
				if err := s.endRestoredAtPeriodEnd(ctx, restoredID); err != nil {
					return err
				}
				note = "the restored Pro subscription has no payment method; it ends at its renewal date"
				s.alertOps("Restored Pro not started",
					fmt.Sprintf("Upgrade checkout %s (project %s) was rolled back and refunded, but no mandate was found to restart Pro at Mollie: Pro runs to its renewal date, then the project moves to Free unless the owner subscribes again.", checkoutID, *projectID))
			} else {
				start := mollie.TodayInAmsterdam(time.Now())
				if nextCharge != nil {
					if d := mollieDate(*nextCharge); d > start {
						start = d
					}
				}
				subID, _, err := ensureRecurringSubscription(ctx, s.pool, s.client, s.alertOps, recurringSpec{
					rowID:          *restoredID,
					projectID:      *projectID,
					customerID:     *customerID,
					plan:           "pro",
					priceCents:     price,
					mandateID:      mandate,
					webhookURL:     fmt.Sprintf("%s/platform/billing/webhook", s.config.WebhookBaseURL),
					description:    fmt.Sprintf("Eurobase %s — %s", PlanDisplayName("pro"), projectName),
					startDate:      start,
					idempotencyKey: "upgrade-rollback-pro:" + checkoutID,
				})
				if err != nil {
					// Refunded long ago and Mollie keeps refusing (e.g. a
					// revoked mandate): stop trying; Pro runs to its
					// renewal date and ends there.
					if refundedAt == nil || time.Since(*refundedAt) < rollbackRestoreGiveUp {
						return err
					}
					if eerr := s.endRestoredAtPeriodEnd(ctx, restoredID); eerr != nil {
						return eerr
					}
					note = "Pro couldn't be restarted at Mollie (" + truncate(err.Error(), 200) + "); it ends at its renewal date"
					s.alertOps("Restored Pro not started",
						fmt.Sprintf("Upgrade checkout %s (project %s) was refunded a day ago, but Mollie keeps refusing to restart Pro (%v): Pro runs to its renewal date, then the project moves to Free unless the owner subscribes again.", checkoutID, *projectID, err))
					subID = ""
				}
				if subID == "" && note == "" {
					return nil // the row changed meanwhile: next sweep
				}
				if subID != "" {
					slog.Info("billing.upgrade.pro_restored", "checkout_id", checkoutID, "mollie_subscription_id", subID, "start", start)
				}
			}
		}
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE public.upgrade_checkouts SET state = 'rolled_back', error = coalesce(nullif($2, ''), error)
		  WHERE id = $1 AND state = 'rollback_pending' AND refunded_at IS NOT NULL`, checkoutID, note)
	if err != nil {
		return fmt.Errorf("mark checkout rolled back: %w", err)
	}
	if tag.RowsAffected() > 0 {
		s.sendUpgradeMail(ctx, checkoutID, upgradeMailRolledBack)
	}
	return nil
}

// rollbackChargedBack settles a rollback whose payment was charged back:
// no refund, the checkout reversed, the invoice marked, the restored Pro
// left to end at its renewal date, ops alerted (with what is still owed
// when only part was charged back).
func (s *Service) rollbackChargedBack(ctx context.Context, checkoutID, projectID string, invoiceID *string, payment *mollie.Payment) error {
	// One transaction: the checkout reversed and the restored Pro ended
	// (reverseCheckout does both).
	if err := s.inTx(ctx, func(tx pgx.Tx) error {
		return s.reverseCheckout(ctx, tx, checkoutID, invoiceID, payment)
	}); err != nil {
		return err
	}
	what := "in full"
	if cb, total := chargedBackCents(payment), payment.Amount.Cents(); cb < total {
		what = fmt.Sprintf("in part (%s of %s): refund the other %s by hand", formatEUR(cb, "EUR"), formatEUR(total, "EUR"), formatEUR(total-cb, "EUR"))
	}
	s.alertOps("Rolled-back Pro+ upgrade was charged back",
		fmt.Sprintf("Upgrade checkout %s (project %s) was rolled back and its payment charged back %s. Nothing was refunded; the restored Pro runs to its renewal date and isn't restarted at Mollie.", checkoutID, projectID, what))
	return nil
}

// endRestoredAtPeriodEnd marks a restored Pro row cancelled at period end
// (the downgrade sweep moves the project to Free at its renewal date).
func (s *Service) endRestoredAtPeriodEnd(ctx context.Context, restoredID *string) error {
	if restoredID == nil {
		return nil
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE public.subscriptions SET canceled_at = COALESCE(canceled_at, now())
		  WHERE id = $1 AND status = 'active' AND mollie_subscription_id IS NULL`, *restoredID)
	return err
}

// rollbackRestoreGiveUp: how long after the refund the sweep keeps trying
// to restart Pro at Mollie before letting it end at its renewal date.
const rollbackRestoreGiveUp = 24 * time.Hour

// mollieDate formats t as the yyyy-mm-dd Mollie reads in Amsterdam time.
func mollieDate(t time.Time) string {
	loc, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		loc = time.FixedZone("CET", 3600)
	}
	return t.In(loc).Format("2006-01-02")
}
