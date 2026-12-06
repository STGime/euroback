package billing

import (
	"context"
	"testing"
	"time"
)

// seedMissingSub inserts a live subscription row without a Mollie
// subscription, the shape the new-project webhook leaves when Mollie
// refuses the recurring subscription. age is how long ago it started.
func seedMissingSub(t *testing.T, fx *paymentFailureFixture, plan string, age time.Duration) string {
	t.Helper()
	var id string
	if err := fx.pool.QueryRow(context.Background(),
		`INSERT INTO public.subscriptions
		    (project_id, mollie_customer_id, mollie_payment_id, plan, price_cents, currency,
		     billing_interval, status, started_at)
		 VALUES ($1, 'cst_repair', $2, $3, 4900, 'EUR', '1 month', 'active', now() - $4::interval)
		 RETURNING id`,
		fx.projectID, fx.molliePaymentID, plan, age.String(),
	).Scan(&id); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	return id
}

func linkedMollieSub(t *testing.T, fx *paymentFailureFixture, id string) string {
	t.Helper()
	var sub *string
	if err := fx.pool.QueryRow(context.Background(),
		`SELECT mollie_subscription_id FROM public.subscriptions WHERE id = $1`, id,
	).Scan(&sub); err != nil {
		t.Fatalf("read subscription: %v", err)
	}
	if sub == nil {
		return ""
	}
	return *sub
}

func repairFixture(t *testing.T) (*paymentFailureFixture, *fakeMollie, *DowngradeService, *[]string) {
	fx := setupPaymentFailureFixture(t)
	fm, client := newFakeMollie(t)
	paidAt := time.Now().Add(-time.Hour).UTC()
	fm.setPayment(fx.molliePaymentID, map[string]any{
		"status": "paid", "amount": map[string]any{"value": "49.00", "currency": "EUR"},
		"customerId": "cst_repair", "mandateId": "mdt_repair", "sequenceType": "first",
		"description": "Eurobase Pro+ — Shop", "webhookUrl": "https://api.test/platform/billing/webhook",
		"paidAt": paidAt.Format(time.RFC3339),
	})
	var alerts []string
	svc := NewDowngradeService(fx.pool, client, nil, "")
	svc.opsAlert = func(title, _ string) { alerts = append(alerts, title) }
	return fx, fm, svc, &alerts
}

// Mollie refused the subscription in the webhook: the sweep creates it on
// the first payment's mandate, starting a month after that payment.
func TestRepairMissingSubscription_Creates(t *testing.T) {
	fx, fm, svc, alerts := repairFixture(t)
	id := seedMissingSub(t, fx, "pro_plus", time.Hour)

	svc.repairMissingSubscriptions(context.Background())

	if got := linkedMollieSub(t, fx, id); got != "sub_new" {
		t.Fatalf("mollie_subscription_id = %q, want sub_new", got)
	}
	if len(fm.createdSubs) != 1 {
		t.Fatalf("created %d subscriptions, want 1", len(fm.createdSubs))
	}
	body := fm.createdSubs[0]
	if body["mandateId"] != "mdt_repair" {
		t.Errorf("mandateId = %v", body["mandateId"])
	}
	wantStart := time.Now().Add(-time.Hour)
	if s := body["startDate"]; s == nil || s.(string) <= wantStart.Format("2006-01-02") {
		t.Errorf("startDate = %v, want about a month after the first payment", s)
	}
	if md, _ := body["metadata"].(map[string]any); md["subscription_id"] != id || md["plan_code"] != "pro_plus" {
		t.Errorf("metadata = %v", body["metadata"])
	}
	if len(*alerts) != 1 || (*alerts)[0] != "Recurring subscription repaired" {
		t.Errorf("alerts = %v", *alerts)
	}

	// Next tick: nothing left to do.
	svc.repairMissingSubscriptions(context.Background())
	if len(fm.createdSubs) != 1 {
		t.Errorf("second sweep created another subscription")
	}
}

// The webhook's create went through but its answer was lost: the running
// Mollie subscription is linked, no second one created.
func TestRepairMissingSubscription_AdoptsExisting(t *testing.T) {
	fx, fm, svc, _ := repairFixture(t)
	id := seedMissingSub(t, fx, "pro_plus", time.Hour)
	fm.listSubs = []map[string]any{
		{"id": "sub_other_project", "status": "active", "amount": map[string]any{"value": "49.00", "currency": "EUR"},
			"metadata": map[string]any{"project_id": "someone-else", "plan_code": "pro_plus"}},
		{"id": "sub_stopped", "status": "canceled", "amount": map[string]any{"value": "49.00", "currency": "EUR"},
			"metadata": map[string]any{"project_id": fx.projectID, "plan_code": "pro_plus"}},
		{"id": "sub_lost", "status": "active", "amount": map[string]any{"value": "49.00", "currency": "EUR"},
			"nextPaymentDate": time.Now().AddDate(0, 1, 0).Format("2006-01-02"),
			"metadata":        map[string]any{"project_id": fx.projectID, "plan_code": "pro_plus"}},
	}

	svc.repairMissingSubscriptions(context.Background())

	if got := linkedMollieSub(t, fx, id); got != "sub_lost" {
		t.Fatalf("mollie_subscription_id = %q, want sub_lost", got)
	}
	if len(fm.createdSubs) != 0 {
		t.Errorf("created %d subscriptions, want 0", len(fm.createdSubs))
	}
}

// A row the webhook may still be working on, and a cancelled one, are
// left alone.
func TestRepairMissingSubscription_SkipsYoungAndCancelled(t *testing.T) {
	fx, fm, svc, _ := repairFixture(t)
	young := seedMissingSub(t, fx, "pro_plus", time.Minute)

	svc.repairMissingSubscriptions(context.Background())
	if linkedMollieSub(t, fx, young) != "" || len(fm.createdSubs) != 0 {
		t.Fatal("a row younger than missingSubscriptionMinAge was repaired")
	}

	if _, err := fx.pool.Exec(context.Background(),
		`UPDATE public.subscriptions SET started_at = now() - interval '1 hour', canceled_at = now() WHERE id = $1`, young,
	); err != nil {
		t.Fatal(err)
	}
	svc.repairMissingSubscriptions(context.Background())
	if linkedMollieSub(t, fx, young) != "" || len(fm.createdSubs) != 0 {
		t.Fatal("a cancelled row was repaired")
	}
}

// Mollie keeps refusing: the row stays as it is, and ops get one alert
// when it has been missing for a day (not on every hourly tick).
func TestRepairMissingSubscription_StillFailing(t *testing.T) {
	fx, fm, svc, alerts := repairFixture(t)
	fm.failCreateSub = true
	id := seedMissingSub(t, fx, "pro_plus", time.Hour)

	svc.repairMissingSubscriptions(context.Background())
	if linkedMollieSub(t, fx, id) != "" {
		t.Fatal("row linked although Mollie refused")
	}
	if len(*alerts) != 0 {
		t.Errorf("alerted on an early failure: %v", *alerts)
	}

	if _, err := fx.pool.Exec(context.Background(),
		`UPDATE public.subscriptions SET started_at = now() - interval '24 hours 10 minutes' WHERE id = $1`, id,
	); err != nil {
		t.Fatal(err)
	}
	svc.repairMissingSubscriptions(context.Background())
	if len(*alerts) != 1 || (*alerts)[0] != "Recurring subscription still missing" {
		t.Errorf("alerts = %v", *alerts)
	}
}
