package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Missing recurring subscriptions. A new project bought through checkout
// is created by the payment webhook, which then asks Mollie for the
// recurring subscription. If Mollie refuses (outage, a mandate not yet
// valid), the project is still recorded — the owner paid the first month —
// but its subscription row has no mollie_subscription_id, so nothing would
// ever charge it again. The webhook alerts ops; the hourly sweep below
// retries until Mollie has a subscription for it.

// missingSubscriptionMinAge keeps the sweep away from a webhook that is
// still creating the subscription.
const missingSubscriptionMinAge = 15 * time.Minute

// missingSubscriptionAlertAfter: a row still unrepaired this long after it
// was created gets a second ops alert (once, on the sweep tick that crosses
// it).
const missingSubscriptionAlertAfter = 24 * time.Hour

type missingSubscription struct {
	id, projectID, customerID, paymentID, plan string
	priceCents                                 int
	startedAt                                  time.Time
}

// errFirstPaymentNotHeld: the first payment no longer stands (refunded,
// charged back, invoice not paid): never start charging on its mandate.
var errFirstPaymentNotHeld = errors.New("first payment no longer stands")

// repairMissingSubscriptions gives every live subscription row without a
// Mollie subscription one: it adopts a running Mollie subscription the
// webhook did create for the project (the response was lost), else creates
// one on the first payment's mandate. Best-effort per row. Only rows whose
// project is still on the subscription's plan and not comped.
func (s *DowngradeService) repairMissingSubscriptions(ctx context.Context) {
	if s.client == nil {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT s.id, s.project_id, s.mollie_customer_id, s.mollie_payment_id, s.plan, s.price_cents, s.started_at
		   FROM public.subscriptions s
		   JOIN public.projects p ON p.id = s.project_id
		  WHERE s.status = 'active'
		    AND s.canceled_at IS NULL
		    AND s.mollie_subscription_id IS NULL
		    AND s.mollie_customer_id IS NOT NULL
		    AND s.mollie_payment_id IS NOT NULL
		    AND s.price_cents > 0
		    AND s.started_at < now() - $1::interval
		    AND p.plan = s.plan
		    AND (p.comped_until IS NULL OR p.comped_until < now())
		  ORDER BY s.started_at DESC
		  LIMIT 50`,
		fmt.Sprintf("%d minutes", int(missingSubscriptionMinAge.Minutes())),
	)
	if err != nil {
		slog.Error("billing: missing-subscription query failed", "error", err)
		return
	}
	var list []missingSubscription
	for rows.Next() {
		var m missingSubscription
		if err := rows.Scan(&m.id, &m.projectID, &m.customerID, &m.paymentID, &m.plan, &m.priceCents, &m.startedAt); err != nil {
			rows.Close()
			slog.Error("billing: missing-subscription scan failed", "error", err)
			return
		}
		list = append(list, m)
	}
	rows.Close()

	for _, m := range list {
		mollieSubID, adopted, err := s.repairOne(ctx, m)
		if err != nil {
			slog.Error("billing: recurring subscription still missing",
				"subscription_id", m.id, "project_id", m.projectID, "error", err)
			// Alert on the tick that crosses a day (a restart may add or
			// skip a tick: at most one alert more or less).
			age := time.Since(m.startedAt)
			if age >= missingSubscriptionAlertAfter && age < missingSubscriptionAlertAfter+downgradeInterval {
				s.alertOps("Recurring subscription still missing",
					fmt.Sprintf("Project `%s` (%s) has had no Mollie subscription for %s, so it isn't charged. Retrying hourly; last error: %v",
						m.projectID, PlanDisplayName(m.plan), age.Round(time.Hour), err))
			}
			continue
		}
		if mollieSubID == "" {
			continue // the row changed meanwhile; nothing to do
		}
		how := "created"
		if adopted {
			how = "found at Mollie and linked"
		}
		slog.Info("billing: recurring subscription repaired",
			"subscription_id", m.id, "project_id", m.projectID, "mollie_subscription_id", mollieSubID, "adopted", adopted)
		s.alertOps("Recurring subscription repaired",
			fmt.Sprintf("Project `%s` (%s) had no Mollie subscription; `%s` was %s.", m.projectID, PlanDisplayName(m.plan), mollieSubID, how))
	}
}

// repairOne returns the Mollie subscription now linked to the row ("" when
// the row no longer needs one, or another sweep linked it) and whether it
// already existed at Mollie.
func (s *DowngradeService) repairOne(ctx context.Context, m missingSubscription) (string, bool, error) {
	// Never charge on a first payment that no longer stands: refunded (ops
	// refunds in the Mollie dashboard touch no row), charged back (the
	// chargeback webhook may not have arrived yet), or an invoice that
	// isn't paid any more.
	payment, err := s.client.GetPayment(ctx, m.paymentID)
	if err != nil {
		return "", false, fmt.Errorf("fetch first payment %s: %w", m.paymentID, err)
	}
	if payment.Status != "paid" || (payment.AmountRefunded != nil && payment.AmountRefunded.Cents() > 0) || payment.AmountChargedBack != nil {
		return "", false, fmt.Errorf("%w: payment %s status %s, refunded %v, charged back %v",
			errFirstPaymentNotHeld, m.paymentID, payment.Status, payment.AmountRefunded != nil, payment.AmountChargedBack != nil)
	}
	var invoicePaid bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.invoices WHERE mollie_payment_id = $1 AND status = 'paid')`, m.paymentID,
	).Scan(&invoicePaid); err != nil {
		return "", false, fmt.Errorf("check first invoice: %w", err)
	}
	if !invoicePaid {
		return "", false, fmt.Errorf("%w: invoice for %s isn't paid", errFirstPaymentNotHeld, m.paymentID)
	}

	if sub, err := findUnheldMollieSubscription(ctx, s.pool, s.client, m.customerID, m.projectID, m.plan, m.priceCents, m.id); err != nil {
		return "", false, err
	} else if sub != nil {
		linked, err := linkMollieSubscription(ctx, s.pool, m.id, sub)
		if err != nil || !linked {
			return "", true, err
		}
		return sub.ID, true, nil
	}

	if payment.MandateID == "" {
		return "", false, fmt.Errorf("first payment %s has no mandate", m.paymentID)
	}
	// The first payment was created with our webhook URL; the
	// subscription's charges go to the same endpoint.
	if payment.WebhookURL == "" {
		return "", false, fmt.Errorf("first payment %s has no webhook URL", m.paymentID)
	}
	// The first payment covered a month from when it was paid; Mollie
	// refuses a start date in the past, so a late repair charges today.
	paidAt := m.startedAt
	if payment.PaidAt != nil {
		paidAt = *payment.PaidAt
	}
	start := mollie.DefaultRecurringStartDate(paidAt)
	if today := mollie.TodayInAmsterdam(time.Now()); start < today {
		start = today
	}
	sub, err := s.client.CreateSubscription(ctx, m.customerID, mollie.SubscriptionCreateRequest{
		Amount:      mollie.AmountFromCents(m.priceCents, "EUR"),
		Interval:    "1 month",
		StartDate:   start,
		Description: payment.Description,
		MandateID:   payment.MandateID,
		WebhookURL:  payment.WebhookURL,
		Metadata: map[string]string{
			"subscription_id": m.id,
			"project_id":      m.projectID,
			"plan_code":       m.plan,
		},
	}, mollie.WithIdempotencyKey("repair-subscription:"+m.id))
	if err != nil {
		return "", false, fmt.Errorf("create mollie subscription: %w", err)
	}
	linked, err := linkMollieSubscription(ctx, s.pool, m.id, sub)
	if err != nil {
		return "", false, err
	}
	if !linked {
		s.dropUnlinkedSubscription(ctx, m, sub)
		return "", false, nil
	}
	return sub.ID, false, nil
}

// dropUnlinkedSubscription handles a Mollie subscription the sweep created
// but couldn't link because the row changed meanwhile. If the row now holds
// exactly this subscription, a concurrent sweep (same idempotency key, same
// subscription) linked it: keep it. Otherwise (row ended or gone, or linked
// to another subscription) it would charge with nothing tracking it: cancel.
func (s *DowngradeService) dropUnlinkedSubscription(ctx context.Context, m missingSubscription, sub *mollie.Subscription) {
	var held *string
	err := s.pool.QueryRow(ctx,
		`SELECT mollie_subscription_id FROM public.subscriptions WHERE id = $1`, m.id,
	).Scan(&held)
	if err == nil && held != nil && *held == sub.ID {
		return
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		// Can't tell: leave it to ops rather than cancel a linked one.
		slog.Error("billing: repair could not re-read its row", "subscription_id", m.id, "error", err)
		s.alertOps("Check a Mollie subscription",
			fmt.Sprintf("Subscription `%s` (customer `%s`) was created for project `%s` but couldn't be linked, and the row couldn't be re-read: check whether a row holds it, else cancel it in Mollie.",
				sub.ID, m.customerID, m.projectID))
		return
	}
	if _, cerr := s.client.CancelSubscription(ctx, m.customerID, sub.ID); cerr != nil && !errors.Is(cerr, mollie.ErrNotFound) {
		slog.Error("billing: could not cancel an unneeded repair subscription",
			"mollie_subscription_id", sub.ID, "project_id", m.projectID, "error", cerr)
		s.alertOps("Unneeded Mollie subscription",
			fmt.Sprintf("Subscription `%s` (customer `%s`) was created for project `%s`, whose subscription changed meanwhile, and could not be cancelled: cancel it in Mollie.",
				sub.ID, m.customerID, m.projectID))
	}
}

// findUnheldMollieSubscription returns a running Mollie subscription of the
// customer made for this project, plan and price that no subscription row
// holds, or nil. rowID, when set, also accepts one made for that row and
// skips ones made for other rows.
func findUnheldMollieSubscription(ctx context.Context, pool *pgxpool.Pool, client *mollie.Client,
	customerID, projectID, plan string, priceCents int, rowID string) (*mollie.Subscription, error) {
	subs, err := client.ListSubscriptions(ctx, customerID)
	if err != nil {
		return nil, fmt.Errorf("list subscriptions of %s: %w", customerID, err)
	}
	for i := range subs {
		sub := &subs[i]
		if mollieSubscriptionStopped(sub.Status) || sub.Metadata["project_id"] != projectID ||
			sub.Metadata["plan_code"] != plan || sub.Amount.Cents() != priceCents {
			continue
		}
		if id := sub.Metadata["subscription_id"]; id != "" && id != rowID {
			continue // made for another subscription row
		}
		var held bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM public.subscriptions WHERE mollie_subscription_id = $1)`, sub.ID,
		).Scan(&held); err != nil {
			return nil, fmt.Errorf("check mollie subscription %s: %w", sub.ID, err)
		}
		if !held {
			return sub, nil
		}
	}
	return nil, nil
}

// linkMollieSubscription records the Mollie subscription on the row if it
// still needs one. false = the row changed (cancelled, ended, or linked by
// a concurrent sweep).
func linkMollieSubscription(ctx context.Context, pool *pgxpool.Pool, rowID string, sub *mollie.Subscription) (bool, error) {
	tag, err := pool.Exec(ctx,
		`UPDATE public.subscriptions
		    SET mollie_subscription_id = $2, next_charge_at = COALESCE($3, next_charge_at)
		  WHERE id = $1 AND status = 'active' AND canceled_at IS NULL AND mollie_subscription_id IS NULL`,
		rowID, sub.ID, firstChargeDate(sub),
	)
	if err != nil {
		return false, fmt.Errorf("link mollie subscription %s: %w", sub.ID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// WithOpsAlerts posts the sweep's billing alerts to a Discord webhook.
// Empty disables them (logged only).
func (s *DowngradeService) WithOpsAlerts(discordWebhookURL string) *DowngradeService {
	if discordWebhookURL != "" {
		s.opsAlert = discordAlert(discordWebhookURL)
	}
	return s
}

func (s *DowngradeService) alertOps(title, description string) {
	if s.opsAlert != nil {
		s.opsAlert(title, description)
	}
}
