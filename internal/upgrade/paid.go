package upgrade

import (
	"context"
	"errors"
	"fmt"

	"github.com/eurobase/euroback/internal/jobs"
	"github.com/eurobase/euroback/internal/plans"
	"github.com/eurobase/euroback/internal/upgradecopy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Paid upgrades (#685, step 4): the billing package starts an upgrade the
// owner paid for (an upgrade_checkouts row). These run on the developer
// pool like the rest of the service: project_upgrades is revoked from the
// gateway (000117).

// Preflight runs the checks the upgrade worker runs first (platform state,
// schema contents against the plan's database size), before the owner
// pays, so nobody pays for a move that would be refused. A running
// subscription isn't a finding here: the checkout handles the Pro one.
func (s *Service) Preflight(ctx context.Context, projectID, toPlan string) ([]upgradecopy.Finding, error) {
	if !plans.IsDedicatedPlan(toPlan) {
		return nil, ErrUnsupportedPlan
	}
	var schema *string
	if err := s.pool.QueryRow(ctx, `SELECT schema_name FROM public.projects WHERE id = $1`, projectID).Scan(&schema); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("load project: %w", err)
	}
	if schema == nil || *schema == "" {
		return []upgradecopy.Finding{{Code: "no_schema", Blocking: true, Detail: "the project has no schema on the shared cluster"}}, nil
	}
	findings, err := upgradecopy.CheckProject(ctx, s.pool, projectID, "")
	if err != nil {
		return nil, err
	}
	var limitBytes int64
	var sizeMB *int
	if err := s.pool.QueryRow(ctx, `SELECT db_size_mb FROM public.plan_limits WHERE plan = $1`, toPlan).Scan(&sizeMB); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("read plan size: %w", err)
	}
	if sizeMB != nil && *sizeMB > 0 {
		limitBytes = int64(*sizeMB) << 20
	}
	rep, err := upgradecopy.Inspect(ctx, s.pool, *schema, upgradecopy.InspectOptions{LimitBytes: limitBytes})
	if err != nil {
		return nil, err
	}
	return append(findings, rep.Findings...), nil
}

// ActiveUpgrade reports whether the project has an upgrade that isn't
// finished (anything but confirmed / failed / rolled_back).
func (s *Service) ActiveUpgrade(ctx context.Context, projectID string) (bool, error) {
	var active bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.project_upgrades
		                 WHERE project_id = $1 AND state NOT IN `+terminalStatesSQL+`)`, projectID).Scan(&active)
	return active, err
}

// UpgradeStateForCheckout returns the state of the upgrade started for a
// checkout ("" when none was started).
func (s *Service) UpgradeStateForCheckout(ctx context.Context, checkoutID string) (string, error) {
	var state string
	err := s.pool.QueryRow(ctx, `SELECT state FROM public.project_upgrades WHERE checkout_id = $1`, checkoutID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return state, err
}

// RequestPaidUpgrade starts the upgrade an owner paid for (checkoutID, an
// upgrade_checkouts row in state 'paid'). Idempotent on the checkout: a
// second call returns the upgrade already started for it. Unlike the
// admin RequestUpgrade it accepts one running subscription: the Pro
// subscription the checkout credited, which cutover replaces.
// Errors the caller refunds on: ErrProjectNotFound, ErrAlreadyTeam,
// ErrUpgradeInFlight, ErrPayingProject (another subscription runs).
func (s *Service) RequestPaidUpgrade(ctx context.Context, checkoutID string) (upgradeID string, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE eurobase_migrator`); err != nil {
		return "", fmt.Errorf("set role: %w", err)
	}
	// The checkout's row lock serialises two callers (the webhook and the
	// sweep, two gateway pods): the second sees the first's upgrade here
	// instead of failing on the one-live-upgrade index (which a caller
	// would take for a refusal and refund a running upgrade).
	var locked string
	if err := tx.QueryRow(ctx, `SELECT id FROM public.upgrade_checkouts WHERE id = $1 FOR UPDATE`, checkoutID).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrProjectNotFound
		}
		return "", fmt.Errorf("lock checkout: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT id FROM public.project_upgrades WHERE checkout_id = $1`, checkoutID).Scan(&upgradeID); err == nil {
		return upgradeID, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("look up upgrade: %w", err)
	}
	var projectID *string
	var toPlan, state, currentPlan string
	var proSubID *string
	err = tx.QueryRow(ctx,
		`SELECT c.project_id, c.to_plan, c.state, c.pro_subscription_id, p.plan
		   FROM public.upgrade_checkouts c
		   JOIN public.projects p ON p.id = c.project_id
		  WHERE c.id = $1
		  FOR UPDATE OF p`, checkoutID).Scan(&projectID, &toPlan, &state, &proSubID, &currentPlan)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrProjectNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load checkout: %w", err)
	}
	if state != "paid" {
		return "", fmt.Errorf("checkout %s is %s, not paid", checkoutID, state)
	}
	if currentPlan != "free" && currentPlan != "pro" {
		return "", ErrAlreadyTeam
	}
	// Any running subscription other than the credited Pro one: billing
	// would keep charging it after the move.
	var others bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM public.subscriptions
		                 WHERE project_id = $1 AND status IN ('incomplete', 'scheduled', 'active', 'past_due', 'beta_grant')
		                   AND id IS DISTINCT FROM $2)`,
		*projectID, proSubID).Scan(&others); err != nil {
		return "", fmt.Errorf("check subscriptions: %w", err)
	}
	if others {
		return "", ErrPayingProject
	}
	if err := tx.QueryRow(ctx,
		`INSERT INTO public.project_upgrades (project_id, from_plan, to_plan, state, checkout_id)
		 VALUES ($1, $2, $3, 'requested', $4) RETURNING id`,
		*projectID, currentPlan, toPlan, checkoutID).Scan(&upgradeID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "ux_project_upgrades_active" {
			return "", ErrUpgradeInFlight
		}
		return "", fmt.Errorf("insert project_upgrades: %w", err)
	}
	if _, err := s.riverClient.InsertTx(ctx, tx, jobs.UpgradeProjectArgs{UpgradeID: upgradeID}, nil); err != nil {
		return "", fmt.Errorf("enqueue upgrade job: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	return upgradeID, nil
}
