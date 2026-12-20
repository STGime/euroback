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
			proPeriodEnd       *time.Time
			refundedAt         *time.Time
			amount             int
		}
		err := tx.QueryRow(ctx,
			`SELECT state, from_plan, project_id::text, owner_id::text, pro_subscription_id::text,
			        mollie_payment_id, invoice_id::text, pro_period_end, amount_cents, refunded_at
			   FROM public.upgrade_checkouts WHERE id = $1 FOR UPDATE`, checkoutID).
			Scan(&c.state, &c.fromPlan, &c.projectID, &c.ownerID, &c.proSubID, &c.payID, &c.invoiceID, &c.proPeriodEnd, &c.amount, &c.refundedAt)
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
				if chargedBack(payment) {
					// The money went back through the bank: nothing to
					// refund any more.
					next = "alert_reversed"
					return s.reverseCheckout(ctx, tx, checkoutID, c.invoiceID, payment)
				}
				// Our own refund (its record lost in a crash) or one made
				// by hand: refundUpgradeCheckout records it.
				next = "refund"
				return nil
			case "open", "paid", "expired", "failed_payment":
				// From paid, the upgrade may already be queued: ops check
				// it (the alert names the checkout).
				next = "alert_reversed"
				return s.reverseCheckout(ctx, tx, checkoutID, c.invoiceID, payment)
			case "upgrading":
				if chargedBack(payment) {
					// The move is under way: if it completes, the swap
					// finds the chargeback and the standard path follows
					// (finishUpgradeSwap); if it fails, nothing is refunded
					// (the bank returned the money).
					next = "alert_chargeback"
				}
			case "rolled_back", "rollback_pending":
				if chargedBack(payment) && (c.state == "rolled_back" || c.refundedAt != nil) {
					// Refunded already, and now the bank returns it too.
					next = "alert_chargeback_after_refund"
				}
			case "swap_pending", "done":
				if chargedBack(payment) {
					// After the move: the invoice is linked to the Pro+
					// subscription, so the standard chargeback path applies
					// (past due, then the end of a dedicated plan).
					next = "chargeback_after_move"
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
		case "swap_pending", "done", "reversed":
			// A chargeback that was reversed (the merchant won): the
			// invoice goes back to paid, like any other payment's. For a
			// reversed checkout (e.g. a rolled-back upgrade that was
			// charged back) ops are told the payment is ours again.
			next = "reversal_check"
			if c.state == "reversed" {
				next = "reversal_check_reversed"
			}
			return nil
		default:
			return nil // already handled
		}
		// Still the same project, owner, plan and (from Pro) the same
		// running Pro subscription the credit was for?
		reason, err := s.upgradeStillValid(ctx, tx, c.projectID, c.ownerID, c.fromPlan, c.proSubID, c.proPeriodEnd, payment)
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
	case "alert_reversed":
		s.alertOps("Pro+ upgrade payment reversed",
			fmt.Sprintf("Upgrade checkout %s, payment %s was refunded or charged back before the move was under way. Check that no upgrade runs for it.", checkoutID, payment.ID))
	case "alert_chargeback":
		s.alertOps("Chargeback on a Pro+ upgrade payment",
			fmt.Sprintf("Upgrade checkout %s, payment %s was charged back while the project moves. If the move completes, its Pro+ subscription goes past due and ends like any dedicated plan unless the owner pays; if it fails, nothing is refunded.", checkoutID, payment.ID))
	case "alert_chargeback_after_refund":
		s.alertOps("Chargeback on a refunded Pro+ upgrade payment",
			fmt.Sprintf("Upgrade checkout %s, payment %s was refunded after a rollback and has now been charged back too: dispute the chargeback in the Mollie dashboard (the refund is the evidence).", checkoutID, payment.ID))
	case "chargeback_after_move":
		// Errors make Mollie call again (nothing is written before the
		// Mollie cancel in processChargeback).
		if _, err := s.processChargeback(ctx, payment); err != nil {
			return err
		}
	case "reversal_check":
		if _, err := s.processChargebackReversal(ctx, payment); err != nil {
			return err
		}
	case "reversal_check_reversed":
		handled, err := s.processChargebackReversal(ctx, payment)
		if err != nil {
			return err
		}
		if handled {
			s.alertOps("Chargeback reversed on a reversed Pro+ upgrade",
				fmt.Sprintf("Upgrade checkout %s, payment %s: the chargeback was reversed, so the payment is ours again. If the upgrade was rolled back, refund it (a rollback is refunded in full).", checkoutID, payment.ID))
		}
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
func (s *Service) upgradeStillValid(ctx context.Context, tx pgx.Tx, projectID, ownerID *string, fromPlan string, proSubID *string, proPeriodEnd *time.Time, payment *mollie.Payment) (string, error) {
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
		// this payment waits for it and then refuses (project_upgrading); a
		// cancel that came first has given the checkout up (expired), so
		// this payment is refunded before getting here.
		var nextCharge *time.Time
		err := tx.QueryRow(ctx,
			`SELECT next_charge_at FROM public.subscriptions
			  WHERE id = $1 AND project_id = $2 AND status = 'active' AND canceled_at IS NULL
			  FOR UPDATE`, proSubID, *projectID).Scan(&nextCharge)
		if errors.Is(err, pgx.ErrNoRows) {
			return "the Pro subscription the credit was for ended meanwhile", nil
		}
		if err != nil {
			return "", err
		}
		// The credit is for the rest of the period paid when the quote was
		// made: a payment that comes after that period (Pro renewed
		// meanwhile, or is about to) would credit days already used.
		limit := time.Now().Add(time.Hour)
		if proPeriodEnd == nil || !proPeriodEnd.After(limit) || nextCharge == nil || !nextCharge.After(limit) {
			return "the Pro period the credit was for ended or renews before the payment arrived", nil
		}
	}
	return "", nil
}

// reverseCheckout records that a checkout's payment went back (refunded
// outside our refund path, or charged back): state reversed, its invoice
// marked to match.
func (s *Service) reverseCheckout(ctx context.Context, tx pgx.Tx, checkoutID string, invoiceID *string, payment *mollie.Payment) error {
	if _, err := tx.Exec(ctx,
		`UPDATE public.upgrade_checkouts SET state = 'reversed', error = 'payment refunded or charged back' WHERE id = $1`,
		checkoutID); err != nil {
		return err
	}
	// A rollback's restored Pro (not restarted at Mollie): it runs to its
	// renewal date, already paid for, and ends there.
	if _, err := tx.Exec(ctx,
		`UPDATE public.subscriptions SET canceled_at = COALESCE(canceled_at, now())
		  WHERE id = (SELECT restored_pro_subscription_id FROM public.upgrade_checkouts WHERE id = $1)
		    AND status = 'active' AND mollie_subscription_id IS NULL`, checkoutID); err != nil {
		return err
	}
	if invoiceID == nil {
		return nil
	}
	status := "refunded"
	if chargedBack(payment) {
		status = "charged_back"
	}
	_, err := tx.Exec(ctx,
		`UPDATE public.invoices SET status = $2 WHERE id = $1 AND status IN ('pending', 'paid')`, *invoiceID, status)
	return err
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
	tag, err := s.pool.Exec(ctx,
		`UPDATE public.upgrade_checkouts SET state = 'upgrading' WHERE id = $1 AND state = 'paid'`, checkoutID)
	if err != nil {
		slog.Error("billing.upgrade.mark_upgrading_failed", "checkout_id", checkoutID, "error", err)
		return
	}
	if tag.RowsAffected() > 0 {
		// Once, when the upgrade has really started (never for a payment
		// that is refunded instead).
		s.sendUpgradeMail(ctx, checkoutID, upgradeMailStarted)
	}
	slog.Info("billing.upgrade.started", "checkout_id", checkoutID, "upgrade_id", upgradeID)
}

// refundUpgradeCheckout refunds a checkout in refund_pending (or, once its
// rollback's Mollie steps are done, rollback_pending) in full, once:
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
	if state != "refund_pending" && state != "rollback_pending" {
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
		if chargedBack(p) {
			// Charged back while waiting for our refund: the bank returned
			// the money, a refund on top would be refused or pay twice.
			if err := s.inTx(ctx, func(tx pgx.Tx) error {
				return s.reverseCheckout(ctx, tx, checkoutID, invoiceID, p)
			}); err != nil {
				return err
			}
			s.alertOps("Pro+ upgrade payment charged back",
				fmt.Sprintf("Upgrade checkout %s (project %s) was charged back while its refund was pending; no refund was made.", checkoutID, strOr(projectID, "deleted")))
			return nil
		}
		if refundStarted(p) {
			if p.AmountRefunded != nil && p.AmountRefunded.Cents() > 0 {
				refunded = p.AmountRefunded.Cents()
			}
			note := "already refunded at Mollie"
			if refunded < amount {
				note = fmt.Sprintf("only %s of %s refunded at Mollie; refund the rest by hand", formatEUR(refunded, "EUR"), formatEUR(amount, "EUR"))
			}
			return s.recordUpgradeRefund(ctx, checkoutID, nil, refunded, invoiceID, projectID, reason, note)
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

// recordUpgradeRefund marks a checkout refunded (a rollback's stays
// rollback_pending until Pro is restored; finishRollback ends it) (refundID
// nil: a refund we
// didn't create, or whose id was lost) and alerts ops.
func (s *Service) recordUpgradeRefund(ctx context.Context, checkoutID string, refundID *string, cents int,
	invoiceID, projectID, reason *string, note string) error {
	recorded := false
	newState := ""
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`UPDATE public.upgrade_checkouts
			    SET state = CASE WHEN state = 'refund_pending' THEN 'refunded' ELSE state END,
			        refund_mollie_id = $2, refunded_cents = $3, refunded_at = now()
			  WHERE id = $1 AND (state = 'refund_pending' OR (state = 'rollback_pending' AND refunded_at IS NULL))
			  RETURNING state`, checkoutID, refundID, cents).Scan(&newState)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // another caller recorded it
		}
		if err != nil {
			return err
		}
		recorded = true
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
	if !recorded {
		return nil
	}
	why := strOr(reason, "")
	if note != "" {
		why += " (" + note + ")"
	}
	s.alertOps("Pro+ upgrade refunded",
		fmt.Sprintf("Upgrade checkout %s (project %s): %s refunded (%s).", checkoutID, strOr(projectID, "deleted"),
			formatEUR(cents, "EUR"), why))
	slog.Warn("billing.upgrade.refunded", "checkout_id", checkoutID, "refund_id", strOr(refundID, ""), "amount_cents", cents, "reason", why)
	if newState == "refunded" {
		// A rollback's refund is told in the rolled-back mail.
		s.sendUpgradeMail(ctx, checkoutID, upgradeMailRefunded)
	}
	return nil
}

// RunUpgradeBillingSweep finishes what a webhook or a call left half done:
//   - open checkouts whose payment is 15 minutes old: read the payment and
//     act like a webhook (paid, failed, expired); without a payment after
//     their expiry: expired;
//   - paid: start the upgrade again;
//   - paid for over 30 minutes without an upgrade: alert ops (once);
//   - upgrading: the upgrade failed or was rolled back → refund in full;
//   - swap_pending: the Mollie half of the subscription swap
//     (finishUpgradeSwap); not done after an hour: alert ops (once);
//   - rollback_pending: the Mollie half of a rollback (finishRollback):
//     Pro+ stopped, Pro restored, the payment refunded; alert after an hour;
//   - done (for 3 days): Pro renewals recorded after the swap finished
//     (a renewal webhook that read the Pro row just before the cutover)
//     are refunded;
//   - refund_pending: refund.
func (s *Service) RunUpgradeBillingSweep(ctx context.Context) {
	if !s.enabled {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, state, mollie_payment_id, created_at < now() - interval '15 minutes', expires_at < now(),
		        (state = 'paid' AND paid_at <= now() - interval '30 minutes' AND paid_at > now() - interval '34 minutes')
		        OR (state IN ('swap_pending', 'rollback_pending') AND updated_at <= now() - interval '60 minutes' AND updated_at > now() - interval '64 minutes')
		   FROM public.upgrade_checkouts
		  WHERE state IN ('open', 'paid', 'upgrading', 'swap_pending', 'rollback_pending', 'refund_pending')
		     OR (state = 'done' AND pro_subscription_id IS NOT NULL AND updated_at > now() - interval '3 days')
		  ORDER BY created_at`)
	if err != nil {
		slog.Error("billing.upgrade_sweep.list_failed", "error", err)
		return
	}
	type item struct {
		id, state      string
		paymentID      *string
		settled, stale bool
		stuck          bool
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.state, &it.paymentID, &it.settled, &it.stale, &it.stuck); err != nil {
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
			if it.stuck {
				// Rows in this 4-minute band get one alert or two (2-minute
				// sweep); afterwards the log keeps saying it.
				s.alertOps("Pro+ upgrade paid but not started",
					fmt.Sprintf("Upgrade checkout %s was paid 30 minutes ago and its upgrade hasn't started (see billing.upgrade.start_failed). Start it or refund it.", it.id))
			}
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
			var why string
			switch st {
			case "failed":
				why = "the upgrade failed"
			case "rolled_back":
				// Back on the shared cluster: the full refund the owner
				// was promised for a rollback.
				why = "the upgrade was rolled back"
			case "":
				slog.Error("billing.upgrade_sweep.no_upgrade", "checkout_id", it.id)
			case "live", "confirmed":
				// The cutover swaps the subscriptions in its own
				// transaction: a moved project with its checkout still
				// upgrading means that didn't happen.
				slog.Error("billing.upgrade_sweep.moved_without_swap", "checkout_id", it.id, "upgrade_state", st)
			}
			if why != "" {
				if _, err := s.pool.Exec(ctx,
					`UPDATE public.upgrade_checkouts SET state = 'refund_pending', error = $2 WHERE id = $1 AND state = 'upgrading'`,
					it.id, why); err != nil {
					slog.Error("billing.upgrade_sweep.mark_refund_failed", "checkout_id", it.id, "error", err)
					continue
				}
				if err := s.refundUpgradeCheckout(ctx, it.id); err != nil {
					slog.Error("billing.upgrade_sweep.refund_failed", "checkout_id", it.id, "error", err)
				}
			}
		case "swap_pending":
			if it.stuck {
				s.alertOps("Pro+ subscription swap not finished",
					fmt.Sprintf("Upgrade checkout %s moved its project an hour ago, but the Pro subscription hasn't been stopped or the Pro+ one started at Mollie (see billing.upgrade_sweep.swap_failed).", it.id))
			}
			if err := s.finishUpgradeSwap(ctx, it.id); err != nil {
				slog.Error("billing.upgrade_sweep.swap_failed", "checkout_id", it.id, "error", err)
			}
		case "rollback_pending":
			if it.stuck {
				s.alertOps("Pro+ upgrade rollback billing not finished",
					fmt.Sprintf("Upgrade checkout %s was rolled back an hour ago, but Pro+ hasn't been stopped, Pro restored or the payment refunded at Mollie (see billing.upgrade_sweep.rollback_failed).", it.id))
			}
			if err := s.finishRollback(ctx, it.id); err != nil {
				slog.Error("billing.upgrade_sweep.rollback_failed", "checkout_id", it.id, "error", err)
			}
		case "done":
			if err := s.refundLateProRenewals(ctx, it.id); err != nil {
				slog.Error("billing.upgrade_sweep.late_renewal_check_failed", "checkout_id", it.id, "error", err)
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
