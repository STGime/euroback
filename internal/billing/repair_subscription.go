package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/eurobase/euroback/internal/billing/mollie"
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

// repairMissingSubscriptions gives every live subscription row without a
// Mollie subscription one: it adopts a running Mollie subscription the
// webhook did create for the project (the response was lost), else creates
// one on the first payment's mandate. Best-effort per row.
func (s *DowngradeService) repairMissingSubscriptions(ctx context.Context) {
	if s.client == nil {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, project_id, mollie_customer_id, mollie_payment_id, plan, price_cents, started_at
		   FROM public.subscriptions
		  WHERE status = 'active'
		    AND canceled_at IS NULL
		    AND mollie_subscription_id IS NULL
		    AND mollie_customer_id IS NOT NULL
		    AND mollie_payment_id IS NOT NULL
		    AND price_cents > 0
		    AND started_at < now() - $1::interval
		  ORDER BY started_at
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
// the row no longer needs one) and whether it already existed at Mollie.
func (s *DowngradeService) repairOne(ctx context.Context, m missingSubscription) (string, bool, error) {
	if sub, err := s.findMollieSubscriptionFor(ctx, m); err != nil {
		return "", false, err
	} else if sub != nil {
		linked, err := s.linkMollieSubscription(ctx, m, sub)
		if err != nil || !linked {
			return "", true, err
		}
		return sub.ID, true, nil
	}

	payment, err := s.client.GetPayment(ctx, m.paymentID)
	if err != nil {
		return "", false, fmt.Errorf("fetch first payment %s: %w", m.paymentID, err)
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
	linked, err := s.linkMollieSubscription(ctx, m, sub)
	if err != nil {
		return "", false, err
	}
	if !linked {
		// Cancelled or ended while we were creating it: don't leave a
		// Mollie subscription that nothing tracks.
		if _, cerr := s.client.CancelSubscription(ctx, m.customerID, sub.ID); cerr != nil && !errors.Is(cerr, mollie.ErrNotFound) {
			slog.Error("billing: could not cancel an unneeded repair subscription",
				"mollie_subscription_id", sub.ID, "project_id", m.projectID, "error", cerr)
			s.alertOps("Unneeded Mollie subscription",
				fmt.Sprintf("Subscription `%s` (customer `%s`) was created for project `%s`, whose subscription ended meanwhile, and could not be cancelled: cancel it in Mollie.",
					sub.ID, m.customerID, m.projectID))
		}
		return "", false, nil
	}
	return sub.ID, false, nil
}

// findMollieSubscriptionFor returns a running Mollie subscription the
// webhook created for this project and plan that no subscription row
// holds, or nil.
func (s *DowngradeService) findMollieSubscriptionFor(ctx context.Context, m missingSubscription) (*mollie.Subscription, error) {
	subs, err := s.client.ListSubscriptions(ctx, m.customerID)
	if err != nil {
		return nil, fmt.Errorf("list subscriptions of %s: %w", m.customerID, err)
	}
	for i := range subs {
		sub := &subs[i]
		if mollieSubscriptionStopped(sub.Status) || sub.Metadata["project_id"] != m.projectID ||
			sub.Metadata["plan_code"] != m.plan || sub.Amount.Cents() != m.priceCents {
			continue
		}
		if id := sub.Metadata["subscription_id"]; id != "" && id != m.id {
			continue // made for another subscription row
		}
		var held bool
		if err := s.pool.QueryRow(ctx,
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
func (s *DowngradeService) linkMollieSubscription(ctx context.Context, m missingSubscription, sub *mollie.Subscription) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE public.subscriptions
		    SET mollie_subscription_id = $2, next_charge_at = COALESCE($3, next_charge_at)
		  WHERE id = $1 AND status = 'active' AND canceled_at IS NULL AND mollie_subscription_id IS NULL`,
		m.id, sub.ID, firstChargeDate(sub),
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
