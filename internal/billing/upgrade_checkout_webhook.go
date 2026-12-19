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

// processUpgradeWebhook handles a payment made through the upgrade
// checkout (metadata purpose pro_plus_upgrade). Database first, under the
// checkout's row lock; Mollie (refund) and the upgrade start after the
// commit. Every outcome is idempotent: the billing sweep repeats it for a
// webhook that didn't finish.
func (s *Service) processUpgradeWebhook(ctx context.Context, payment *mollie.Payment) error {
	checkoutID := payment.Metadata["upgrade_checkout_id"]
	if checkoutID == "" {
		return fmt.Errorf("upgrade payment %s has no upgrade_checkout_id", payment.ID)
	}
	var next string // what to do after the commit: "start", "refund", ""
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var c struct {
			state, fromPlan    string
			projectID, ownerID *string
			proSubID, payID    *string
			invoiceID          *string
			amount             int
		}
		err := tx.QueryRow(ctx,
			`SELECT state, from_plan, project_id::text, owner_id::text, pro_subscription_id::text,
			        mollie_payment_id, invoice_id::text, amount_cents
			   FROM public.upgrade_checkouts WHERE id = $1 FOR UPDATE`, checkoutID).
			Scan(&c.state, &c.fromPlan, &c.projectID, &c.ownerID, &c.proSubID, &c.payID, &c.invoiceID, &c.amount)
		if errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("billing.upgrade_webhook.unknown_checkout", "checkout_id", checkoutID, "mollie_payment_id", payment.ID)
			return nil
		}
		if err != nil {
			return err
		}
		if c.payID == nil || *c.payID != payment.ID {
			return fmt.Errorf("payment %s doesn't belong to upgrade checkout %s", payment.ID, checkoutID)
		}
		setState := func(state, reason string) error {
			_, err := tx.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = $2, error = coalesce(nullif($3, ''), error) WHERE id = $1`,
				checkoutID, state, reason)
			return err
		}
		switch payment.Status {
		case "paid":
		case "failed", "canceled", "expired":
			if c.state == "open" {
				if c.invoiceID != nil {
					if _, err := tx.Exec(ctx, `UPDATE public.invoices SET status = 'failed' WHERE id = $1 AND status = 'pending'`, *c.invoiceID); err != nil {
						return err
					}
				}
				return setState("failed_payment", "payment "+payment.Status)
			}
			return nil
		default:
			return nil // open / pending / authorized: wait
		}

		// Paid.
		if refundStarted(payment) || chargedBack(payment) {
			// Never start an upgrade for money that is going back.
			switch c.state {
			case "refund_pending":
				// Our own refund (its record lost in a crash) or one made
				// by hand: refundUpgradeCheckout records it.
				next = "refund"
				return nil
			case "open", "paid", "expired", "failed_payment":
				return setState("reversed", "payment refunded or charged back")
			case "upgrading", "swap_pending", "done":
				if chargedBack(payment) {
					// The move is under way or done: ops decide (the
					// standard dedicated end, or a rollback within 7 days).
					next = "alert_chargeback"
				}
			}
			return nil
		}
		switch c.state {
		case "open":
		case "paid":
			next = "start" // resume
			return nil
		case "expired", "failed_payment":
			// Paid after the checkout was given up: refund.
			next = "refund"
			return setState("refund_pending", "paid after the checkout expired")
		case "refund_pending":
			next = "refund"
			return nil
		default:
			return nil // already handled
		}
		// Still the same project, owner, plan and (from Pro) the same
		// running Pro subscription the credit was for?
		reason, err := s.upgradeStillValid(ctx, tx, c.projectID, c.ownerID, c.fromPlan, c.proSubID, payment)
		if err != nil {
			return err
		}
		if reason == "" && (payment.Amount.Currency != "EUR" || payment.Amount.Cents() != c.amount) {
			reason = fmt.Sprintf("the payment (%s %s) isn't the checkout's amount", payment.Amount.Value, payment.Amount.Currency)
		}
		if reason != "" {
			next = "refund"
			return setState("refund_pending", reason)
		}
		now := time.Now()
		periodEnd := addMonthClamped(now)
		if _, err := tx.Exec(ctx,
			`UPDATE public.upgrade_checkouts SET state = 'paid', paid_at = $2, mollie_mandate_id = $3 WHERE id = $1`,
			checkoutID, now, nullIfEmpty(payment.MandateID)); err != nil {
			return err
		}
		if c.invoiceID != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE public.invoices SET status = 'paid', paid_at = $2, period_start = $2, period_end = $3 WHERE id = $1`,
				*c.invoiceID, now, periodEnd); err != nil {
				return err
			}
		}
		next = "start"
		return nil
	})
	if err != nil {
		return err
	}
	switch next {
	case "alert_chargeback":
		s.alertOps("Chargeback on a Pro+ upgrade payment",
			fmt.Sprintf("Upgrade checkout %s, payment %s was charged back while the project moves or after it moved. Decide: the standard end of a dedicated plan, or a rollback within 7 days.", checkoutID, payment.ID))
	case "start":
		s.startPaidUpgrade(ctx, checkoutID)
	case "refund":
		if err := s.refundUpgradeCheckout(ctx, checkoutID); err != nil {
			slog.Error("billing.upgrade_webhook.refund_failed", "checkout_id", checkoutID, "error", err)
		}
	}
	return nil
}

// upgradeStillValid re-checks, at payment, what the checkout was opened
// for. A non-empty reason refunds the payment.
func (s *Service) upgradeStillValid(ctx context.Context, tx pgx.Tx, projectID, ownerID *string, fromPlan string, proSubID *string, payment *mollie.Payment) (string, error) {
	if projectID == nil || ownerID == nil {
		return "the project or its owner is gone", nil
	}
	var plan, owner string
	var ownerCustomer *string
	err := tx.QueryRow(ctx,
		`SELECT p.plan, p.owner_id::text, u.mollie_customer_id
		   FROM public.projects p JOIN public.platform_users u ON u.id = p.owner_id
		  WHERE p.id = $1 AND p.status = 'active' FOR SHARE OF p`, *projectID).Scan(&plan, &owner, &ownerCustomer)
	if errors.Is(err, pgx.ErrNoRows) {
		return "the project is no longer active", nil
	}
	if err != nil {
		return "", err
	}
	if owner != *ownerID {
		return "the project changed owner", nil
	}
	if plan != fromPlan {
		return fmt.Sprintf("the project moved from %s to %s meanwhile", fromPlan, plan), nil
	}
	if ownerCustomer == nil || payment.CustomerID != *ownerCustomer {
		return "the payment wasn't made by the owner's account", nil
	}
	if fromPlan == "pro" {
		// Locked, like CancelSubscription's guard: a cancel that comes after
		// this payment waits for it and then refuses (project_upgrading). A
		// cancel that passed its guard just before is caught at cutover,
		// which re-checks the credited subscription.
		var one int
		err := tx.QueryRow(ctx,
			`SELECT 1 FROM public.subscriptions
			  WHERE id = $1 AND project_id = $2 AND status = 'active' AND canceled_at IS NULL
			  FOR UPDATE`, proSubID, *projectID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return "the Pro subscription the credit was for ended meanwhile", nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", nil
}

// startPaidUpgrade hands a paid checkout to the upgrade service. A refusal
// (the project can't be upgraded any more) refunds the payment; any other
// error leaves the checkout 'paid' for the sweep to try again.
func (s *Service) startPaidUpgrade(ctx context.Context, checkoutID string) {
	if s.upgrades == nil {
		slog.Error("billing.upgrade.no_upgrade_service", "checkout_id", checkoutID)
		return
	}
	upgradeID, refuse, err := s.upgrades.RequestPaidUpgrade(ctx, checkoutID)
	if refuse {
		reason := "the upgrade couldn't start"
		if err != nil {
			reason = "the upgrade couldn't start: " + err.Error()
		}
		if _, uerr := s.pool.Exec(ctx,
			`UPDATE public.upgrade_checkouts SET state = 'refund_pending', error = $2 WHERE id = $1 AND state = 'paid'`,
			checkoutID, truncate(reason, 500)); uerr != nil {
			slog.Error("billing.upgrade.mark_refund_failed", "checkout_id", checkoutID, "error", uerr)
			return
		}
		if rerr := s.refundUpgradeCheckout(ctx, checkoutID); rerr != nil {
			slog.Error("billing.upgrade.refund_failed", "checkout_id", checkoutID, "error", rerr)
		}
		return
	}
	if err != nil {
		slog.Error("billing.upgrade.start_failed", "checkout_id", checkoutID, "error", err)
		return
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE public.upgrade_checkouts SET state = 'upgrading' WHERE id = $1 AND state = 'paid'`, checkoutID); err != nil {
		slog.Error("billing.upgrade.mark_upgrading_failed", "checkout_id", checkoutID, "error", err)
		return
	}
	slog.Info("billing.upgrade.started", "checkout_id", checkoutID, "upgrade_id", upgradeID)
}

// refundUpgradeCheckout refunds a checkout in refund_pending in full, once:
// the refund is created with an idempotency key per checkout and recorded
// on the row; a recorded refund isn't repeated.
func (s *Service) refundUpgradeCheckout(ctx context.Context, checkoutID string) error {
	var state string
	var paymentID, refundID, invoiceID, projectID, reason *string
	var amount int
	err := s.pool.QueryRow(ctx,
		`SELECT state, mollie_payment_id, refund_mollie_id, invoice_id::text, project_id::text, error, amount_cents
		   FROM public.upgrade_checkouts WHERE id = $1`, checkoutID).
		Scan(&state, &paymentID, &refundID, &invoiceID, &projectID, &reason, &amount)
	if err != nil {
		return err
	}
	if state != "refund_pending" {
		return nil
	}
	if paymentID == nil {
		return fmt.Errorf("checkout %s has no payment to refund", checkoutID)
	}
	refunded := amount
	if refundID == nil {
		// A refund may already exist: ours, its record lost in a crash
		// between Mollie and the database, or one made by hand. Record it
		// rather than asking Mollie for another.
		p, err := s.client.GetPayment(ctx, *paymentID)
		if err != nil {
			return fmt.Errorf("read payment: %w", err)
		}
		if refundStarted(p) {
			if p.AmountRefunded != nil && p.AmountRefunded.Cents() > 0 {
				refunded = p.AmountRefunded.Cents()
			}
			return s.recordUpgradeRefund(ctx, checkoutID, nil, refunded, invoiceID, projectID, reason, "already refunded at Mollie")
		}
	}
	if refundID == nil {
		ref, err := s.client.CreateRefund(ctx, *paymentID, mollie.RefundCreateRequest{
			Amount:      mollie.AmountFromCents(amount, "EUR"),
			Description: "Eurobase Pro+ upgrade refunded",
			Metadata:    map[string]string{"upgrade_checkout_id": checkoutID},
		}, mollie.WithIdempotencyKey("upgrade-refund:"+checkoutID))
		if err != nil {
			return fmt.Errorf("create refund: %w", err)
		}
		id := ref.ID
		refundID = &id
	}
	return s.recordUpgradeRefund(ctx, checkoutID, refundID, refunded, invoiceID, projectID, reason, "")
}

// recordUpgradeRefund marks a checkout refunded (refundID nil: a refund we
// didn't create, or whose id was lost) and alerts ops.
func (s *Service) recordUpgradeRefund(ctx context.Context, checkoutID string, refundID *string, cents int,
	invoiceID, projectID, reason *string, note string) error {
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE public.upgrade_checkouts
			    SET state = 'refunded', refund_mollie_id = $2, refunded_cents = $3, refunded_at = now()
			  WHERE id = $1 AND state = 'refund_pending'`, checkoutID, refundID, cents); err != nil {
			return err
		}
		if invoiceID != nil {
			if _, err := tx.Exec(ctx, `UPDATE public.invoices SET status = 'refunded' WHERE id = $1`, *invoiceID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	why := strOr(reason, "")
	if note != "" {
		why += " (" + note + ")"
	}
	s.alertOps("Pro+ upgrade refunded",
		fmt.Sprintf("Upgrade checkout %s (project %s): %s refunded (%s).", checkoutID, strOr(projectID, "deleted"),
			formatEUR(cents, "EUR"), why))
	slog.Warn("billing.upgrade.refunded", "checkout_id", checkoutID, "refund_id", strOr(refundID, ""), "amount_cents", cents, "reason", why)
	return nil
}

// RunUpgradeBillingSweep finishes what a webhook or a call left half done:
//   - open checkouts whose payment is 15 minutes old: read the payment and
//     act like a webhook (paid, failed, expired); without a payment after
//     their expiry: expired;
//   - paid: start the upgrade again;
//   - upgrading: the upgrade failed → refund in full;
//   - refund_pending: refund.
func (s *Service) RunUpgradeBillingSweep(ctx context.Context) {
	if !s.enabled {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, state, mollie_payment_id, created_at < now() - interval '15 minutes', expires_at < now()
		   FROM public.upgrade_checkouts
		  WHERE state IN ('open', 'paid', 'upgrading', 'refund_pending')
		  ORDER BY created_at`)
	if err != nil {
		slog.Error("billing.upgrade_sweep.list_failed", "error", err)
		return
	}
	type item struct {
		id, state      string
		paymentID      *string
		settled, stale bool
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.state, &it.paymentID, &it.settled, &it.stale); err != nil {
			rows.Close()
			slog.Error("billing.upgrade_sweep.scan_failed", "error", err)
			return
		}
		items = append(items, it)
	}
	rows.Close()
	for _, it := range items {
		switch it.state {
		case "open":
			if it.paymentID == nil {
				if it.stale {
					if _, err := s.pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = 'expired' WHERE id = $1 AND state = 'open'`, it.id); err != nil {
						slog.Error("billing.upgrade_sweep.expire_failed", "checkout_id", it.id, "error", err)
					}
				}
				continue
			}
			if !it.settled {
				continue // the webhook's turn first
			}
			p, err := s.client.GetPayment(ctx, *it.paymentID)
			if err != nil {
				slog.Error("billing.upgrade_sweep.payment_read_failed", "checkout_id", it.id, "error", err)
				continue
			}
			if err := s.processUpgradeWebhook(ctx, p); err != nil {
				slog.Error("billing.upgrade_sweep.resume_failed", "checkout_id", it.id, "error", err)
			}
		case "paid":
			s.startPaidUpgrade(ctx, it.id)
		case "upgrading":
			if s.upgrades == nil {
				continue
			}
			st, err := s.upgrades.UpgradeStateForCheckout(ctx, it.id)
			if err != nil {
				slog.Error("billing.upgrade_sweep.upgrade_state_failed", "checkout_id", it.id, "error", err)
				continue
			}
			if st == "failed" {
				if _, err := s.pool.Exec(ctx,
					`UPDATE public.upgrade_checkouts SET state = 'refund_pending', error = 'the upgrade failed' WHERE id = $1 AND state = 'upgrading'`,
					it.id); err != nil {
					slog.Error("billing.upgrade_sweep.mark_refund_failed", "checkout_id", it.id, "error", err)
					continue
				}
				if err := s.refundUpgradeCheckout(ctx, it.id); err != nil {
					slog.Error("billing.upgrade_sweep.refund_failed", "checkout_id", it.id, "error", err)
				}
			}
		case "refund_pending":
			if err := s.refundUpgradeCheckout(ctx, it.id); err != nil {
				slog.Error("billing.upgrade_sweep.refund_failed", "checkout_id", it.id, "error", err)
			}
		}
	}
}

// StartUpgradeBillingSweep runs RunUpgradeBillingSweep every 2 minutes
// (whatever the flag says: checkouts opened before it was switched off
// must still finish).
func (s *Service) StartUpgradeBillingSweep(ctx context.Context) {
	go func() {
		t := time.NewTicker(2 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.RunUpgradeBillingSweep(ctx)
			}
		}
	}()
}

func (s *Service) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func chargedBack(p *mollie.Payment) bool {
	return p.AmountChargedBack != nil && p.AmountChargedBack.Cents() > 0
}

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}
