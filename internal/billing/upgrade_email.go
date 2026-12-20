package billing

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"time"
)

// Owner emails for a paid upgrade (#685, step 4). Each is sent once, from
// the state change that causes it (the caller only sends when its UPDATE
// changed the row), best-effort: a failure is logged, never returned.
//
//   - started: the payment arrived and the move is about to begin;
//   - done: the project runs on its own database, Pro+ is billed;
//   - refunded: the move couldn't happen (or the payment came too late),
//     the payment went back in full;
//   - rolled back: the project is back on its old plan (on the owner's
//     request), the payment went back in full.
//
// A chargeback gets no mail of its own here (the payment-problem mail
// covers what follows for the subscription).
type upgradeMailKind int

const (
	upgradeMailStarted upgradeMailKind = iota
	upgradeMailDone
	upgradeMailRefunded
	upgradeMailRolledBack
)

func (k upgradeMailKind) String() string {
	switch k {
	case upgradeMailStarted:
		return "started"
	case upgradeMailDone:
		return "done"
	case upgradeMailRefunded:
		return "refunded"
	case upgradeMailRolledBack:
		return "rolled_back"
	}
	return "unknown"
}

// upgradeMailData is what the mails need, read from the checkout.
type upgradeMailData struct {
	projectID, projectName, ownerEmail string
	fromPlan, toPlan                   string
	amountCents, refundedCents         int
	proPlusNextCharge                  *time.Time // nil: Pro+ isn't billed at Mollie
	restoredNextCharge                 *time.Time // a rollback's restored Pro
	restoredEnds                       bool       // the restored Pro ends at that date
}

// sendUpgradeMail tells the payer of a checkout what happened.
func (s *Service) sendUpgradeMail(ctx context.Context, checkoutID string, kind upgradeMailKind) {
	if s.invoiceMailer == nil || reflectIsNil(s.invoiceMailer) {
		return
	}
	var d upgradeMailData
	var refunded *int
	var ppMollie *string
	var ppNext, rNext *time.Time
	var rEnds *bool
	var projectID *string
	err := s.pool.QueryRow(ctx,
		`SELECT c.project_id::text, coalesce(p.name, ''), u.email, c.from_plan, c.to_plan, c.amount_cents, c.refunded_cents,
		        pp.mollie_subscription_id, pp.next_charge_at, r.next_charge_at, r.canceled_at IS NOT NULL
		   FROM public.upgrade_checkouts c
		   JOIN public.platform_users u ON u.id = c.owner_id
		   LEFT JOIN public.projects p ON p.id = c.project_id
		   LEFT JOIN public.subscriptions pp ON pp.id = c.pro_plus_subscription_id
		   LEFT JOIN public.subscriptions r ON r.id = c.restored_pro_subscription_id
		  WHERE c.id = $1`, checkoutID).
		Scan(&projectID, &d.projectName, &d.ownerEmail, &d.fromPlan, &d.toPlan, &d.amountCents, &refunded,
			&ppMollie, &ppNext, &rNext, &rEnds)
	if err != nil {
		slog.Warn("billing: upgrade mail lookup failed", "checkout_id", checkoutID, "kind", kind.String(), "error", err)
		return
	}
	if d.ownerEmail == "" {
		return
	}
	d.projectID = strOr(projectID, "")
	if refunded != nil {
		d.refundedCents = *refunded
	}
	if ppMollie != nil && *ppMollie != "" {
		d.proPlusNextCharge = ppNext
	}
	d.restoredNextCharge = rNext
	if rEnds != nil {
		d.restoredEnds = *rEnds
	}
	subject, body := renderUpgradeMail(kind, d)
	if err := s.invoiceMailer.SendRaw(ctx, d.ownerEmail, subject, body); err != nil {
		slog.Warn("billing: upgrade mail send failed", "checkout_id", checkoutID, "kind", kind.String(), "error", err)
		return
	}
	slog.Info("billing: upgrade mail sent", "checkout_id", checkoutID, "kind", kind.String())
}

func renderUpgradeMail(kind upgradeMailKind, d upgradeMailData) (subject, body string) {
	name := html.EscapeString(d.projectName)
	to := html.EscapeString(PlanDisplayName(d.toPlan))
	from := html.EscapeString(PlanDisplayName(d.fromPlan))
	day := func(t time.Time) string { return t.UTC().Format("2 January 2006") }
	var paras []string
	switch kind {
	case upgradeMailStarted:
		subject = fmt.Sprintf("Eurobase — moving %s to %s", d.projectName, PlanDisplayName(d.toPlan))
		paras = []string{
			fmt.Sprintf("Thanks for your payment of <strong>%s</strong>. We're now moving your project <strong>%s</strong> to %s, onto a database of its own.", formatEUR(d.amountCents, "EUR"), name, to),
			"While its data is copied, usually a few minutes, the project pauses: its API answers 503 (\"maintenance\", retry shortly), the console can read but not change it, function calls fail with an error worth retrying, and cron runs that fall in that window are skipped. Your data is copied in full; everything continues on the new database afterwards.",
			"We'll email you again when the move is done. If it can't be completed, nothing changes for your project and we refund the full payment.",
		}
	case upgradeMailDone:
		subject = fmt.Sprintf("Eurobase — %s now runs on %s", d.projectName, PlanDisplayName(d.toPlan))
		paras = []string{
			fmt.Sprintf("Your project <strong>%s</strong> now runs on its own database with %s. Its API, console, functions and cron jobs work as before; nothing changes in your code or keys.", name, to),
		}
		if d.fromPlan == "pro" {
			paras = append(paras, fmt.Sprintf("Your %s subscription has been replaced by %s, so you're no longer charged for %s.", from, to, from))
		}
		if d.proPlusNextCharge != nil {
			paras = append(paras, fmt.Sprintf("The next %s charge is on <strong>%s</strong>.", to, day(*d.proPlusNextCharge)))
		}
		paras = append(paras, "If something isn't right, write to us within 7 days of the move: we can move the project back to its previous plan and refund the payment in full. Changes made since the move would be lost then.")
	case upgradeMailRefunded:
		subject = fmt.Sprintf("Eurobase — %s wasn't moved; payment refunded", d.projectName)
		amount := d.refundedCents
		if amount == 0 {
			amount = d.amountCents
		}
		paras = []string{
			fmt.Sprintf("We couldn't move your project <strong>%s</strong> to %s this time, so we've refunded your payment of <strong>%s</strong>. It usually reaches your account within a few working days.", name, to, formatEUR(amount, "EUR")),
			"Nothing about your project has changed.",
		}
		if amount < d.amountCents {
			paras[0] = fmt.Sprintf("We couldn't move your project <strong>%s</strong> to %s this time. <strong>%s</strong> of your payment of %s has been refunded so far; we'll refund the remaining %s separately.", name, to, formatEUR(amount, "EUR"), formatEUR(d.amountCents, "EUR"), formatEUR(d.amountCents-amount, "EUR"))
		}
	case upgradeMailRolledBack:
		subject = fmt.Sprintf("Eurobase — %s is back on %s; payment refunded", d.projectName, PlanDisplayName(d.fromPlan))
		refundedTxt := fmt.Sprintf("We've refunded your %s payment of <strong>%s</strong>; it usually reaches your account within a few working days.", to, formatEUR(d.amountCents, "EUR"))
		if d.refundedCents > 0 && d.refundedCents < d.amountCents {
			refundedTxt = fmt.Sprintf("<strong>%s</strong> of your %s payment of %s has been refunded so far; we'll refund the remaining %s separately.", formatEUR(d.refundedCents, "EUR"), to, formatEUR(d.amountCents, "EUR"), formatEUR(d.amountCents-d.refundedCents, "EUR"))
		}
		paras = []string{
			fmt.Sprintf("As requested, your project <strong>%s</strong> is back on %s. %s", name, from, refundedTxt),
		}
		if d.fromPlan == "pro" && d.restoredNextCharge != nil {
			if d.restoredEnds {
				paras = append(paras, fmt.Sprintf("Your %s subscription runs until <strong>%s</strong>, the end of the period you had paid for, and isn't renewed. To keep %s after that, subscribe again on the project's billing page.", from, day(*d.restoredNextCharge), from))
			} else {
				paras = append(paras, fmt.Sprintf("Your %s subscription continues as before; the next charge is on <strong>%s</strong>.", from, day(*d.restoredNextCharge)))
			}
		}
	}
	billing := ""
	if d.projectID != "" {
		billing = fmt.Sprintf(`You can see the project's plan and invoices on <a href="https://console.eurobase.app/p/%s/billing" style="color:#1d4ed8;">its billing page</a>. `, d.projectID)
	}
	var b string
	for _, p := range paras {
		b += `<p style="margin:0 0 16px;font-size:15px;line-height:1.6;color:#374151;">` + p + "</p>\n          "
	}
	body = fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<body style="margin:0;padding:0;background-color:#f3f4f6;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;">
  <table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="background-color:#f3f4f6;padding:24px 0;">
    <tr><td align="center">
      <table role="presentation" width="600" cellpadding="0" cellspacing="0" style="max-width:600px;background:#ffffff;border-radius:12px;">
        <tr><td style="background:#1d4ed8;padding:24px 32px;color:#fff;">
          <p style="margin:0;font-size:20px;font-weight:700;">Eurobase</p>
          <p style="margin:6px 0 0;font-size:14px;color:#bfdbfe;">Plan change</p>
        </td></tr>
        <tr><td style="padding:32px;color:#111827;">
          <p style="margin:0 0 16px;font-size:16px;">Hi,</p>
          %s<p style="margin:0 0 16px;font-size:14px;line-height:1.6;color:#374151;">
            %sIf you have questions, write to <a href="mailto:contact@eurobase.app" style="color:#1d4ed8;">contact@eurobase.app</a>.
          </p>
          <p style="margin:20px 0 6px;font-size:14px;color:#374151;">Thanks,<br><strong>Stefan</strong></p>
        </td></tr>
        <tr><td style="padding:20px 32px 28px;border-top:1px solid #e5e7eb;">
          <p style="margin:0;font-size:12px;color:#9ca3af;">
            Eurobase O&Uuml;, Ahtri 12, Tallinn 15551, Estonia &middot; <a href="https://www.eurobase.app" style="color:#6b7280;">eurobase.app</a>
          </p>
        </td></tr>
      </table>
    </td></tr>
  </table>
</body>
</html>`, b, billing)
	return subject, body
}
