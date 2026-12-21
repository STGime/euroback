package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/auth"
	"github.com/go-chi/chi/v5"

	"github.com/eurobase/euroback/internal/billing/mollie"
	"github.com/eurobase/euroback/internal/upgradecopy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Paid upgrades onto a database of its own (#685, step 4): the owner of a
// Free or Pro project pays for Pro+ and the project moves. The payment is
// tracked in upgrade_checkouts (000191) until the upgrade's cutover swaps
// the Pro and Pro+ subscription rows (PR 2b); a failed upgrade is refunded
// in full.
//
// Flow: quote → checkout (Mollie first payment, metadata purpose
// pro_plus_upgrade) → webhook paid → the upgrade starts
// (UpgradeRequester.RequestPaidUpgrade) → … The billing sweep
// (RunUpgradeBillingSweep) resumes every step whose webhook or call
// didn't finish. Database changes first, Mollie calls after, each
// idempotent.

const purposeUpgrade = "pro_plus_upgrade"

// upgradeToPlan is the only plan the upgrade checkout sells today.
const upgradeToPlan = "pro_plus"

var (
	// ErrUpgradeCheckoutDisabled: PRO_PLUS_UPGRADE_ENABLED is off, or no
	// upgrade service is wired.
	ErrUpgradeCheckoutDisabled = errors.New("upgrading to Pro+ isn't available yet")
	// ErrUpgradeNotPossible: the project can't move now (the reason is in
	// the wrapped message).
	ErrUpgradeNotPossible = errors.New("this project can't be upgraded right now")
	// ErrProjectUpgrading: an upgrade is paid for and not finished; plan
	// changes, cancellations, other payments and handovers wait.
	ErrProjectUpgrading = errors.New("the project is being upgraded")
)

// UpgradeRequester starts and observes the upgrade a checkout paid for
// (upgrade.Service, on the developer pool; wired in cmd/gateway).
type UpgradeRequester interface {
	// Preflight runs the upgrade's own checks before anyone pays.
	Preflight(ctx context.Context, projectID, toPlan string) ([]upgradecopy.Finding, error)
	// RequestPaidUpgrade starts the upgrade for a paid checkout
	// (idempotent). refuse: the upgrade can't start for this project;
	// the payment is refunded.
	RequestPaidUpgrade(ctx context.Context, checkoutID string) (upgradeID string, refuse bool, err error)
	// UpgradeStateForCheckout: the state of the upgrade started for a
	// checkout ("" when none).
	UpgradeStateForCheckout(ctx context.Context, checkoutID string) (string, error)
}

// WithUpgrades wires the upgrade service the checkout hands paid upgrades
// to.
func (s *Service) WithUpgrades(u UpgradeRequester) *Service {
	s.upgrades = u
	return s
}

// UpgradeQuote is what the owner sees before paying.
type UpgradeQuote struct {
	ProjectID   string `json:"project_id"`
	FromPlan    string `json:"from_plan"`
	ToPlan      string `json:"to_plan"`
	PriceCents  int    `json:"price_cents"`
	CreditCents int    `json:"credit_cents"`
	CreditDays  int    `json:"credit_days"`
	PeriodDays  int    `json:"period_days,omitempty"`
	AmountCents int    `json:"amount_cents"`
	// Findings from the upgrade's checks; CanUpgrade is false when one
	// blocks.
	Findings   []upgradecopy.Finding `json:"findings"`
	CanUpgrade bool                  `json:"can_upgrade"`
	// Reason: why the project can't be upgraded (billing side), if so.
	Reason string `json:"reason,omitempty"`

	proSubscriptionID string
	proPeriodStart    time.Time
	proPeriodEnd      time.Time
	proPaidCents      int
	projectName       string
}

// upgradeCheckoutOpen reports whether the upgrade checkout is on for this
// account.
func (s *Service) upgradeCheckoutOpen(ctx context.Context, userID string) error {
	if !s.enabled {
		return ErrBillingDisabled
	}
	if !s.config.ProPlusUpgradeEnabled || s.upgrades == nil {
		return ErrUpgradeCheckoutDisabled
	}
	if !s.ProPlusCheckoutOpenFor(ctx, userID) {
		return ErrProPlusAccessRequired
	}
	// The checkout's own allowlist mode has already asked the same question.
	if s.config.ProPlusUpgradeAllowlistOnly && !s.config.ProPlusAllowlistOnly {
		ok, err := s.hasProPlusAccess(ctx, userID)
		if err != nil {
			slog.Error("billing: pro+ access lookup failed", "user_id", userID, "error", err)
			return ErrProPlusAccessRequired
		}
		if !ok {
			return ErrProPlusAccessRequired
		}
	}
	return nil
}

// QuoteUpgrade computes the price, the credit for unused Pro days and the
// upgrade's checks for the owner of projectID.
func (s *Service) QuoteUpgrade(ctx context.Context, userID, projectID string) (*UpgradeQuote, error) {
	if err := s.upgradeCheckoutOpen(ctx, userID); err != nil {
		return nil, err
	}
	return s.quoteUpgrade(ctx, userID, projectID, time.Now())
}

func (s *Service) quoteUpgrade(ctx context.Context, userID, projectID string, now time.Time) (*UpgradeQuote, error) {
	price, err := s.resolvePriceCents(ctx, upgradeToPlan)
	if err != nil {
		return nil, err
	}
	q := &UpgradeQuote{ProjectID: projectID, ToPlan: upgradeToPlan, PriceCents: price}
	// Owner only (the payer is the owner's Mollie customer).
	err = s.pool.QueryRow(ctx,
		`SELECT p.plan, p.name FROM public.projects p
		  WHERE p.id = $1 AND p.owner_id = $2::uuid AND p.status = 'active'`,
		projectID, userID).Scan(&q.FromPlan, &q.projectName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("billing: load project: %w", err)
	}
	if q.FromPlan != "free" && q.FromPlan != "pro" {
		return nil, fmt.Errorf("%w: only Free and Pro projects move to Pro+", ErrPlanNotForProject)
	}
	block := func(reason string) (*UpgradeQuote, error) {
		q.Reason = reason
		q.AmountCents = q.PriceCents - q.CreditCents
		return q, nil
	}
	if busy, err := s.upgradeCheckoutBusy(ctx, projectID); err != nil {
		return nil, err
	} else if busy {
		return block("an upgrade of this project is already paid for and running")
	}
	// Subscriptions. From Free: none at all. From Pro: exactly the one
	// active, uncancelled Pro subscription the owner pays for, with a paid
	// period covering now and its renewal more than 48 h away (so Mollie
	// doesn't charge Pro again while the project moves).
	var others int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM public.subscriptions
		  WHERE project_id = $1 AND status IN ('incomplete', 'scheduled', 'active', 'past_due', 'beta_grant')`,
		projectID).Scan(&others); err != nil {
		return nil, fmt.Errorf("billing: read subscriptions: %w", err)
	}
	if q.FromPlan == "free" {
		if others > 0 {
			return block("the project has a subscription")
		}
	} else {
		var nextCharge *time.Time
		err := s.pool.QueryRow(ctx,
			`SELECT s.id, s.next_charge_at, i.amount_cents, i.period_start, i.period_end
			   FROM public.subscriptions s
			   JOIN public.projects p ON p.id = s.project_id
			   JOIN public.platform_users u ON u.id = p.owner_id
			   JOIN public.invoices i ON i.subscription_id = s.id AND i.status = 'paid'
			                         AND i.period_start <= $2 AND i.period_end > $2
			  WHERE s.project_id = $1 AND s.plan = 'pro' AND s.status = 'active'
			    AND s.canceled_at IS NULL AND s.mollie_subscription_id IS NOT NULL
			    AND s.mollie_customer_id = u.mollie_customer_id
			  ORDER BY i.period_start DESC
			  LIMIT 1`,
			projectID, now).Scan(&q.proSubscriptionID, &nextCharge, &q.proPaidCents, &q.proPeriodStart, &q.proPeriodEnd)
		if errors.Is(err, pgx.ErrNoRows) {
			return block("the project's Pro subscription isn't active and paid for the current period")
		}
		if err != nil {
			return nil, fmt.Errorf("billing: read the Pro subscription: %w", err)
		}
		if others != 1 {
			return block("the project has more than one subscription")
		}
		if nextCharge == nil || !nextCharge.After(now.Add(48*time.Hour)) {
			return block("the Pro subscription renews within 48 hours; upgrade after the renewal")
		}
		c := UpgradeCreditFor(q.proPaidCents, q.proPeriodStart, q.proPeriodEnd, now)
		q.CreditCents, q.CreditDays, q.PeriodDays = c.Cents, c.UnusedDays, c.PeriodDays
		if q.CreditCents == 0 {
			// Not worth a line: nothing to credit in whole euros.
			q.CreditDays = 0
		}
	}
	q.AmountCents = q.PriceCents - q.CreditCents
	findings, err := s.upgrades.Preflight(ctx, projectID, upgradeToPlan)
	if err != nil {
		return nil, fmt.Errorf("billing: upgrade checks: %w", err)
	}
	q.Findings = findings
	q.CanUpgrade = !upgradecopy.Blocking(findings)
	return q, nil
}

// UpgradeCheckoutResult is the checkout's answer to the console.
type UpgradeCheckoutResult struct {
	CheckoutID  string `json:"checkout_id"`
	CheckoutURL string `json:"checkout_url"`
	AmountCents int    `json:"amount_cents"`
}

// StartUpgradeCheckout opens a Mollie checkout for moving projectID to
// Pro+. Refuses before any payment when the project can't move (the
// upgrade's checks run first).
func (s *Service) StartUpgradeCheckout(ctx context.Context, userID, projectID string) (*UpgradeCheckoutResult, error) {
	if err := s.upgradeCheckoutOpen(ctx, userID); err != nil {
		return nil, err
	}
	// A checkout this project already has open: hand back its payment
	// page while it's still open (a double click, a reload, a closed
	// tab), before the quote's checks: what changed since is checked again
	// when the payment arrives (upgradeStillValid) and when the move starts
	// (refunded in full if it can't).
	if res, ok, err := s.reuseOpenUpgradeCheckout(ctx, userID, projectID); err != nil || ok {
		return res, err
	}
	q, err := s.quoteUpgrade(ctx, userID, projectID, time.Now())
	if err != nil {
		return nil, err
	}
	if q.Reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrUpgradeNotPossible, q.Reason)
	}
	if !q.CanUpgrade {
		return nil, fmt.Errorf("%w: %s", ErrUpgradeNotPossible, describeBlocking(q.Findings))
	}
	if err := s.requireProfile(ctx, userID); err != nil {
		return nil, err
	}
	var checkoutID string
	err = s.pool.QueryRow(ctx,
		`INSERT INTO public.upgrade_checkouts
		    (project_id, owner_id, from_plan, to_plan, pro_subscription_id, pro_period_start, pro_period_end,
		     pro_paid_cents, credit_cents, credit_days, period_days, price_cents, amount_cents)
		 SELECT $1, $2::uuid, $3, $4, $5::uuid, $6, $7, $8, $9, $10, $11, $12, $13
		  WHERE EXISTS (SELECT 1 FROM public.projects WHERE id = $1 AND owner_id = $2::uuid AND plan = $3 FOR SHARE)
		 RETURNING id`,
		projectID, userID, q.FromPlan, q.ToPlan, nullIfEmpty(q.proSubscriptionID),
		nullTime(q.proPeriodStart), nullTime(q.proPeriodEnd), nullIfZero(q.proPaidCents),
		q.CreditCents, q.CreditDays, nullIfZero(q.PeriodDays), q.PriceCents, q.AmountCents,
	).Scan(&checkoutID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrPendingCheckoutInFlight
		}
		return nil, fmt.Errorf("billing: insert upgrade checkout: %w", err)
	}
	fail := func(cause error) (*UpgradeCheckoutResult, error) {
		if _, err := s.pool.Exec(context.WithoutCancel(ctx),
			`UPDATE public.upgrade_checkouts SET state = 'expired', error = $2 WHERE id = $1 AND state = 'open'`,
			checkoutID, truncate(cause.Error(), 500)); err != nil {
			slog.Error("billing.upgrade_checkout.expire_failed", "checkout_id", checkoutID, "error", err)
		}
		return nil, cause
	}
	customerID, err := s.ensureMollieCustomer(ctx, userID)
	if err != nil {
		return fail(err)
	}
	payment, err := s.client.CreatePayment(ctx, mollie.PaymentCreateRequest{
		Amount:       mollie.AmountFromCents(q.AmountCents, "EUR"),
		Description:  fmt.Sprintf("Eurobase Pro+ (upgrade) — %s", q.projectName),
		RedirectURL:  fmt.Sprintf("%s/p/%s/billing?status=upgrade", s.config.ConsoleBaseURL, projectID),
		WebhookURL:   fmt.Sprintf("%s/platform/billing/webhook", s.config.WebhookBaseURL),
		CustomerID:   customerID,
		SequenceType: mollie.SequenceTypeFirst,
		Metadata: map[string]string{
			"purpose":             purposeUpgrade,
			"upgrade_checkout_id": checkoutID,
			"project_id":          projectID,
			"plan_code":           upgradeToPlan,
		},
	}, mollie.WithIdempotencyKey("upgrade-checkout:"+checkoutID))
	if err != nil {
		return fail(fmt.Errorf("billing: create mollie payment: %w", err))
	}
	if payment.Links.Checkout == nil || payment.Links.Checkout.Href == "" {
		return fail(fmt.Errorf("billing: mollie returned no checkout URL (payment %s)", payment.ID))
	}
	// The pending invoice with its lines, and the payment on the checkout.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("billing: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var invoiceID string
	if err := tx.QueryRow(ctx,
		`INSERT INTO public.invoices (project_id, mollie_payment_id, amount_cents, currency, status, billed_to_user_id)
		 VALUES ($1, $2, $3, 'EUR', 'pending', $4::uuid) RETURNING id`,
		projectID, payment.ID, q.AmountCents, userID).Scan(&invoiceID); err != nil {
		return nil, fmt.Errorf("billing: insert invoice: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO public.invoice_lines (invoice_id, position, description, amount_cents) VALUES ($1, 1, $2, $3)`,
		invoiceID, fmt.Sprintf("Eurobase Pro+ subscription — %s", q.projectName), q.PriceCents); err != nil {
		return nil, fmt.Errorf("billing: insert invoice line: %w", err)
	}
	if q.CreditCents > 0 {
		if _, err := tx.Exec(ctx,
			`INSERT INTO public.invoice_lines (invoice_id, position, description, amount_cents) VALUES ($1, 2, $2, $3)`,
			invoiceID, fmt.Sprintf("Credit: %d unused days of the current Pro period", q.CreditDays), -q.CreditCents); err != nil {
			return nil, fmt.Errorf("billing: insert credit line: %w", err)
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE public.upgrade_checkouts SET mollie_payment_id = $2, invoice_id = $3 WHERE id = $1`,
		checkoutID, payment.ID, invoiceID); err != nil {
		return nil, fmt.Errorf("billing: record payment: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("billing: commit: %w", err)
	}
	slog.Info("billing: upgrade checkout created", "checkout_id", checkoutID, "project_id", projectID,
		"mollie_payment_id", payment.ID, "amount_cents", q.AmountCents, "credit_cents", q.CreditCents)
	return &UpgradeCheckoutResult{CheckoutID: checkoutID, CheckoutURL: payment.Links.Checkout.Href, AmountCents: q.AmountCents}, nil
}

// reuseOpenUpgradeCheckout returns the payment page of the project's open
// checkout while Mollie still shows it open. An open checkout without a
// payment that is older than 5 minutes (a crash mid-checkout) is expired
// so a new one can start.
func (s *Service) reuseOpenUpgradeCheckout(ctx context.Context, userID, projectID string) (*UpgradeCheckoutResult, bool, error) {
	var id string
	var paymentID *string
	var amount int
	var created time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT c.id, c.mollie_payment_id, c.amount_cents, c.created_at
		   FROM public.upgrade_checkouts c
		   JOIN public.projects p ON p.id = c.project_id AND p.owner_id = $2::uuid
		  WHERE c.project_id = $1 AND c.state = 'open' AND c.owner_id = $2::uuid`, projectID, userID).Scan(&id, &paymentID, &amount, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("billing: read open checkout: %w", err)
	}
	if paymentID == nil {
		if time.Since(created) > 5*time.Minute {
			_, err := s.pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = 'expired', error = 'no payment created' WHERE id = $1 AND state = 'open'`, id)
			return nil, false, err
		}
		return nil, false, ErrPendingCheckoutInFlight
	}
	p, err := s.client.GetPayment(ctx, *paymentID)
	if err != nil {
		return nil, false, fmt.Errorf("billing: read payment: %w", err)
	}
	if p.Status == "open" && p.Links.Checkout != nil && p.Links.Checkout.Href != "" {
		return &UpgradeCheckoutResult{CheckoutID: id, CheckoutURL: p.Links.Checkout.Href, AmountCents: amount}, true, nil
	}
	// Paid, failing or done: the webhook / sweep settles it; nothing new
	// starts meanwhile.
	return nil, false, ErrPendingCheckoutInFlight
}

// upgradeCheckoutBusy reports whether the project has an upgrade that is
// paid for and not finished. While it has, plan changes, cancellations,
// other payments, handovers and project deletion wait (ErrProjectUpgrading).
func (s *Service) upgradeCheckoutBusy(ctx context.Context, projectID string) (bool, error) {
	var busy bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.upgrade_checkouts
		                 WHERE project_id = $1 AND state IN ('paid', 'upgrading', 'swap_pending', 'rollback_pending'))`,
		projectID).Scan(&busy)
	if err != nil {
		return false, fmt.Errorf("billing: read upgrade checkouts: %w", err)
	}
	return busy, nil
}

// refuseWhileUpgrading returns ErrProjectUpgrading while the project's
// paid upgrade isn't finished.
func (s *Service) refuseWhileUpgrading(ctx context.Context, projectID string) error {
	busy, err := s.upgradeCheckoutBusy(ctx, projectID)
	if err != nil {
		return err
	}
	if busy {
		return ErrProjectUpgrading
	}
	return nil
}

func describeBlocking(findings []upgradecopy.Finding) string {
	var parts []string
	for _, f := range findings {
		if f.Blocking {
			parts = append(parts, f.Detail)
		}
	}
	return strings.Join(parts, "; ")
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func nullIfZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// HandleUpgradeQuote is GET /platform/billing/projects/{project_id}/upgrade-quote:
// the price, the credit for unused Pro days and the upgrade's checks.
func HandleUpgradeQuote(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := auth.ClaimsFromContext(r.Context())
		if !ok || claims == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
			return
		}
		projectID := chi.URLParam(r, "project_id")
		q, err := svc.QuoteUpgrade(r.Context(), claims.Subject, projectID)
		if err != nil {
			writeUpgradeError(w, err, claims.Subject, projectID)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(q)
	}
}

// HandleStartUpgradeCheckout is POST /platform/billing/projects/{project_id}/upgrade-checkout:
// opens the Mollie checkout for moving the project to Pro+.
func HandleStartUpgradeCheckout(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := auth.ClaimsFromContext(r.Context())
		if !ok || claims == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
			return
		}
		projectID := chi.URLParam(r, "project_id")
		res, err := svc.StartUpgradeCheckout(r.Context(), claims.Subject, projectID)
		if err != nil {
			writeUpgradeError(w, err, claims.Subject, projectID)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(res)
	}
}

func writeUpgradeError(w http.ResponseWriter, err error, userID, projectID string) {
	switch {
	case errors.Is(err, ErrBillingDisabled):
		writeJSONError(w, http.StatusServiceUnavailable, "billing_disabled", "billing is not enabled in this environment")
	case errors.Is(err, ErrUpgradeCheckoutDisabled):
		writeJSONError(w, http.StatusServiceUnavailable, "pro_plus_upgrade_unavailable", "upgrading to Pro+ isn't available yet")
	case errors.Is(err, ErrProPlusAccessRequired):
		writeJSONError(w, http.StatusForbidden, "pro_plus_access_required", "Pro+ isn't open to this account yet")
	case errors.Is(err, ErrProjectNotFound):
		writeJSONError(w, http.StatusNotFound, "project_not_found", "project not found")
	case errors.Is(err, ErrPlanNotForProject):
		writeJSONError(w, http.StatusConflict, "plan_not_for_project", "only Free and Pro projects can be upgraded to Pro+")
	case errors.Is(err, ErrUpgradeNotPossible):
		writeJSONError(w, http.StatusConflict, "upgrade_not_possible", err.Error())
	case errors.Is(err, ErrPendingCheckoutInFlight):
		writeJSONError(w, http.StatusConflict, "upgrade_checkout_in_flight", "an upgrade checkout for this project is already open")
	case errors.Is(err, ErrBillingProfileRequired):
		writeJSONError(w, http.StatusConflict, "billing_profile_required", "please add your billing details before continuing")
	default:
		slog.Error("billing: upgrade checkout failed", "user_id", userID, "project_id", projectID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "upgrade checkout failed")
	}
}
