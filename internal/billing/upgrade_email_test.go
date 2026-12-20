package billing

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRenderUpgradeMail(t *testing.T) {
	next := time.Date(2027, 1, 20, 9, 0, 0, 0, time.UTC)
	base := upgradeMailData{projectID: "pid", projectName: "Shop <b>", fromPlan: "pro", toPlan: "pro_plus", amountCents: 4400}
	cases := []struct {
		kind    upgradeMailKind
		d       func(d upgradeMailData) upgradeMailData
		subject string
		want    []string
		not     []string
	}{
		{upgradeMailStarted, nil, "moving Shop <b> to Pro+", []string{"€44", "503", "refund the full payment", "cron runs that fall in that window are skipped"}, []string{"Nothing is lost"}},
		{upgradeMailDone, func(d upgradeMailData) upgradeMailData { d.proPlusNextCharge = &next; return d },
			"now runs on Pro+", []string{"own database", "replaced by Pro+", "20 January 2027"}, []string{"7 days", "move the project back"}},
		{upgradeMailDone, func(d upgradeMailData) upgradeMailData { d.fromPlan = "free"; return d },
			"now runs on Pro+", nil, []string{"replaced by", "next Pro+ charge"}},
		{upgradeMailRefunded, nil, "wasn't moved; payment refunded", []string{"€44", "Nothing about your project has changed"}, nil},
		{upgradeMailRefunded, func(d upgradeMailData) upgradeMailData { d.refundedCents = 2000; return d },
			"wasn't moved", []string{"€20", "remaining €24"}, []string{"let you know"}},
		{upgradeMailRolledBack, func(d upgradeMailData) upgradeMailData { d.refundedCents = 2000; return d },
			"back on Pro", []string{"€20", "remaining €24"}, nil},
		{upgradeMailRolledBack, func(d upgradeMailData) upgradeMailData { d.restoredNextCharge = &next; return d },
			"back on Pro; payment refunded", []string{"€44", "continues as before", "20 January 2027"}, nil},
		{upgradeMailRolledBack, func(d upgradeMailData) upgradeMailData {
			d.restoredNextCharge = &next
			d.restoredEnds = true
			return d
		}, "back on Pro", []string{"runs until", "isn't renewed"}, nil},
	}
	for _, c := range cases {
		d := base
		if c.d != nil {
			d = c.d(d)
		}
		subject, body := renderUpgradeMail(c.kind, d)
		if !strings.Contains(subject, c.subject) {
			t.Errorf("%s: subject %q, want %q in it", c.kind, subject, c.subject)
		}
		if strings.Contains(body, "Shop <b>") || !strings.Contains(body, "Shop &lt;b&gt;") {
			t.Errorf("%s: project name not escaped in the body", c.kind)
		}
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: body lacks %q", c.kind, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(body, w) {
				t.Errorf("%s: body has %q", c.kind, w)
			}
		}
		if strings.Contains(body, "Scaleway") {
			t.Errorf("%s: provider name in a customer mail", c.kind)
		}
	}
}

// Each mail goes out once, from the step that causes it.
func TestUpgradeMail_Sent(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	subjects := func(m *fakeInvoiceMailer) []string {
		var out []string
		for _, s := range m.sends {
			out = append(out, s.subject)
		}
		return out
	}

	t.Run("started, done, rolled back: one each", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		mailer := &fakeInvoiceMailer{}
		svc.invoiceMailer = mailer
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil { // redelivery
			t.Fatal(err)
		}
		svc.RunUpgradeBillingSweep(ctx)
		if got := subjects(mailer); len(got) != 1 || !strings.Contains(got[0], "moving") {
			t.Fatalf("after the payment: %v; want one 'moving' mail", got)
		}
		cutover(t, pool, id, fx.projectID, false)
		svc.RunUpgradeBillingSweep(ctx)
		svc.RunUpgradeBillingSweep(ctx)
		if got := subjects(mailer); len(got) != 2 || !strings.Contains(got[1], "now runs on") {
			t.Fatalf("after the swap: %v; want the 'now runs on' mail once", got)
		}
		if !strings.Contains(mailer.sends[1].body, "next Pro+ charge") {
			t.Errorf("done mail lacks the next charge")
		}
		if err := rollBack(t, pool, id, fx.projectID, "pro", false); err != nil {
			t.Fatal(err)
		}
		svc.RunUpgradeBillingSweep(ctx)
		svc.RunUpgradeBillingSweep(ctx)
		got := subjects(mailer)
		if len(got) != 3 || !strings.Contains(got[2], "back on Pro") {
			t.Fatalf("after the rollback: %v; want one 'back on Pro' mail and no separate refund mail", got)
		}
		for _, s := range mailer.sends {
			if s.to == "" || !strings.HasSuffix(s.to, "@eurobase.app") {
				t.Errorf("mail to %q, want the owner", s.to)
			}
		}
	})

	t.Run("a failed upgrade: the refund mail, once", func(t *testing.T) {
		stub := &stubUpgrades{}
		svc, fake := upgradeService(t, pool, stub)
		mailer := &fakeInvoiceMailer{}
		svc.invoiceMailer = mailer
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		paidUpgrade(t, svc, fake, fx, nil)
		stub.state = "failed"
		svc.RunUpgradeBillingSweep(ctx)
		svc.RunUpgradeBillingSweep(ctx)
		got := subjects(mailer)
		if len(got) != 2 || !strings.Contains(got[1], "wasn't moved") {
			t.Errorf("mails %v; want 'moving' then one refund mail", got)
		}
	})

	t.Run("refused at the start: only the refund mail", func(t *testing.T) {
		stub := &stubUpgrades{refuse: true}
		svc, fake := upgradeService(t, pool, stub)
		mailer := &fakeInvoiceMailer{}
		svc.invoiceMailer = mailer
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		res, err := svc.StartUpgradeCheckout(ctx, fx.owner, fx.projectID)
		if err != nil {
			t.Fatal(err)
		}
		var payID string
		_ = pool.QueryRow(ctx, `SELECT mollie_payment_id FROM public.upgrade_checkouts WHERE id = $1`, res.CheckoutID).Scan(&payID)
		setUpgradePayment(fake, fx, res.CheckoutID, payID, res.AmountCents, nil)
		if err := svc.processPaymentWebhook(ctx, payID); err != nil {
			t.Fatal(err)
		}
		if got := subjects(mailer); len(got) != 1 || !strings.Contains(got[0], "wasn't moved") {
			t.Errorf("mails %v; want only the refund mail", got)
		}
	})

	t.Run("refunded outside the checkout after the move: no done mail", func(t *testing.T) {
		svc, fake := upgradeService(t, pool, &stubUpgrades{})
		mailer := &fakeInvoiceMailer{}
		svc.invoiceMailer = mailer
		fx := seedUpgrade(t, pool, "pro", 20*24*time.Hour)
		id, payID := paidUpgrade(t, svc, fake, fx, nil)
		cutover(t, pool, id, fx.projectID, false)
		var cents int
		_ = pool.QueryRow(ctx, `SELECT amount_cents FROM public.upgrade_checkouts WHERE id = $1`, id).Scan(&cents)
		value := fmt.Sprintf("%d.%02d", cents/100, cents%100)
		setUpgradePayment(fake, fx, id, payID, cents, map[string]any{"amountRefunded": map[string]any{"value": value, "currency": "EUR"}})
		svc.RunUpgradeBillingSweep(ctx)
		if got := subjects(mailer); len(got) != 1 {
			t.Errorf("mails %v; want only the 'moving' mail", got)
		}
	})
}
