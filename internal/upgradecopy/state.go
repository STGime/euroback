package upgradecopy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Finding is one reason a project can't move (Blocking) or something its
// owner should know before it does.
type Finding struct {
	Code     string `json:"code"`
	Detail   string `json:"detail"`
	Blocking bool   `json:"blocking"`
}

func block(code, format string, args ...any) Finding {
	return Finding{Code: code, Detail: fmt.Sprintf(format, args...), Blocking: true}
}

func warn(code, format string, args ...any) Finding {
	return Finding{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Blocking reports whether any finding blocks the move.
func Blocking(fs []Finding) bool {
	for _, f := range fs {
		if f.Blocking {
			return true
		}
	}
	return false
}

// ErrProjectNotFound: no such project.
var ErrProjectNotFound = errors.New("project not found")

// CheckProject reports what in the project's platform state stops it
// from moving to a database of its own now. pool must be able to read the
// platform tables, project_upgrades included (the developer pool; 000117
// revokes it from eurobase_gateway). upgradeID is the upgrade asking
// ("" when none exists yet); every other live upgrade blocks.
//
// It checks the state at one moment. The upgrade worker repeats it at
// the freeze, under the project's row lock, passing its upgradeID: then
// the maintenance mode and the new database the upgrade itself set up
// don't count.
func CheckProject(ctx context.Context, pool *pgxpool.Pool, projectID, upgradeID string) ([]Finding, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("check project: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	return checkProject(ctx, tx, projectID, upgradeID, time.Now())
}

func checkProject(ctx context.Context, tx pgx.Tx, projectID, upgradeID string, now time.Time) ([]Finding, error) {
	var (
		plan, status       string
		maintenance        bool
		billingSuspendedAt *time.Time
		comped             bool
		betaWindow         bool
	)
	err := tx.QueryRow(ctx,
		`SELECT plan, status, maintenance_mode, billing_suspended_at,
		        comped_until IS NOT NULL AND comped_until > $2,
		        beta_ends_at IS NOT NULL
		   FROM public.projects WHERE id = $1`, projectID, now).
		Scan(&plan, &status, &maintenance, &billingSuspendedAt, &comped, &betaWindow)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("check project: %w", err)
	}

	var out []Finding
	switch plan {
	case "free", "pro":
	default:
		out = append(out, block("plan", "the project is on %s; only Free and Pro projects move to a database of their own", plan))
	}
	if status != "active" {
		out = append(out, block("status", "the project is %s, not active", status))
	}
	if billingSuspendedAt != nil {
		out = append(out, block("billing_suspended", "the project is suspended for billing"))
	}
	// The upgrade's own database row (set once it provisioned one).
	var upgradeDB string
	if upgradeID != "" {
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(project_database_id::text, '') FROM public.project_upgrades
			  WHERE id::text = $1 AND project_id = $2`, upgradeID, projectID).Scan(&upgradeDB); err != nil {
			return nil, fmt.Errorf("check project: upgrade %s: %w", upgradeID, err)
		}
	}
	if maintenance && upgradeID == "" {
		out = append(out, block("maintenance", "the project is in maintenance mode"))
	}
	if comped {
		out = append(out, block("comped", "the project is comped; end the comp first"))
	}
	if betaWindow {
		out = append(out, block("beta_window", "the project has a beta window"))
	}

	// Already on a database of its own (or one is being set up).
	var dbID, dbState string
	err = tx.QueryRow(ctx,
		`SELECT id::text, state FROM public.project_databases
		  WHERE project_id = $1 AND deleted_at IS NULL
		    AND state IN ('provisioning', 'active', 'restoring')
		  ORDER BY created_at DESC LIMIT 1`, projectID).Scan(&dbID, &dbState)
	switch {
	case err == nil && upgradeDB != "" && dbID == upgradeDB:
		// The upgrade's own new database.
	case err == nil:
		out = append(out, block("has_database", "the project already has a database of its own (%s)", dbState))
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("check project: project_databases: %w", err)
	}

	// Another upgrade.
	var others int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM public.project_upgrades
		  WHERE project_id = $1 AND state IN ('requested', 'provisioning', 'copying', 'cutting_over', 'rolling_back')
		    AND ($2 = '' OR id::text <> $2)`, projectID, upgradeID).Scan(&others); err != nil {
		return nil, fmt.Errorf("check project: project_upgrades: %w", err)
	}
	if others > 0 {
		out = append(out, block("upgrade_running", "another upgrade of this project is running"))
	}

	// Exports read the tenant schema; one in flight would read a schema
	// that is about to stop being the live copy.
	var exports int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM public.export_requests
		  WHERE project_id = $1 AND status IN ('pending', 'running')`, projectID).Scan(&exports); err != nil {
		return nil, fmt.Errorf("check project: export_requests: %w", err)
	}
	if exports > 0 {
		out = append(out, block("export_running", "a data export of this project is pending or running"))
	}

	// Subscriptions. A Free project has none live; a Pro project exactly
	// one, active and not cancelled. Anything else (past due, set to
	// cancel, a handover waiting, a checkout in progress, a beta record)
	// is settled first.
	rows, err := tx.Query(ctx,
		`SELECT plan, status, canceled_at IS NOT NULL
		   FROM public.subscriptions
		  WHERE project_id = $1
		    AND status IN ('incomplete', 'scheduled', 'active', 'past_due', 'beta_grant')`, projectID)
	if err != nil {
		return nil, fmt.Errorf("check project: subscriptions: %w", err)
	}
	type sub struct {
		plan, status string
		canceled     bool
	}
	var subs []sub
	for rows.Next() {
		var s sub
		if err := rows.Scan(&s.plan, &s.status, &s.canceled); err != nil {
			rows.Close()
			return nil, fmt.Errorf("check project: subscriptions: %w", err)
		}
		subs = append(subs, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("check project: subscriptions: %w", err)
	}
	activePro := 0
	for _, s := range subs {
		switch {
		case s.status == "past_due":
			out = append(out, block("past_due", "the subscription is past due"))
		case s.status == "incomplete":
			out = append(out, block("checkout_pending", "a checkout for this project hasn't finished"))
		case s.status == "scheduled":
			out = append(out, block("handover_pending", "a subscription handover is waiting"))
		case s.status == "beta_grant":
			out = append(out, block("beta_grant", "the project has a beta record"))
		case s.status == "active" && s.canceled:
			out = append(out, block("cancel_pending", "the subscription is set to end at the end of the period"))
		case s.status == "active" && s.plan == "pro":
			activePro++
		case s.status == "active":
			out = append(out, block("subscription_plan", "the active subscription is for %s", s.plan))
		}
	}
	if plan == "pro" && activePro == 0 && !Blocking(out) {
		out = append(out, block("no_subscription", "the project is on Pro without an active subscription"))
	}

	// A disputed payment that hasn't settled.
	var chargebacks int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM public.invoices
		  WHERE project_id = $1 AND status = 'charged_back'
		    AND charged_back_at > $2::timestamptz - interval '90 days'`, projectID, now).Scan(&chargebacks); err != nil {
		return nil, fmt.Errorf("check project: invoices: %w", err)
	}
	if chargebacks > 0 {
		out = append(out, block("chargeback", "a payment for this project was charged back in the last 90 days"))
	}
	return out, nil
}
