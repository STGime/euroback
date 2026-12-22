package cron

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eurobase/euroback/internal/db"
	"github.com/eurobase/euroback/internal/dbprovider"
	"github.com/eurobase/euroback/internal/functions"
	"github.com/eurobase/euroback/internal/query"
	"github.com/eurobase/euroback/internal/tenantconn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FunctionInvoker wires the cron executor to the function-runner HTTP
// service so an `action_type='function'` schedule fires the named Deno
// function with the schedule's `payload` and `headers`. Both fields are
// optional — pass nil to disable function-typed schedules (they will be
// recorded as failures with a clear message).
type FunctionInvoker struct {
	RunnerURL string
	// FreeRunnerURL, when set, runs Free projects' functions on the Free
	// runner pool (functions.Runners); "" = every project on RunnerURL.
	FreeRunnerURL string
	Signer        *functions.Signer
	Client        *http.Client
	// Record, when set, writes each invocation to the function's
	// invocation log (functions.Service.LogInvocation), as the gateway
	// does for HTTP calls, so scheduled and triggered runs show up in
	// the console's function logs. nil = not recorded (tests).
	Record func(ctx context.Context, functionID, projectID string, status, durationMs int, errMsg, method string, logLines []byte)
}

// Executor runs due cron jobs on a schedule.
type Executor struct {
	svc      *CronService
	pool     *pgxpool.Pool
	invoker  *FunctionInvoker
	location *time.Location // fallback timezone when a job's tz fails to load

	// Customer SQL (sql / rpc actions) runs on a connection that logs in
	// as the tenant's own `<schema>_func` role — the same identity as
	// edge-function SQL — never on the shared pool, whose role can reach
	// every tenant schema. Unset => sql / rpc jobs fail (no fallback).
	tenantBase   *pgx.ConnConfig
	tenantSecret []byte

	// routeDB resolves where a project's tenant data lives (#677): nil =
	// every project is on the shared cluster (tests). Production wires a
	// pool that can run public.runner_get_tenant_db (dbprovider.ResolveTenantDB).
	routeDB dbprovider.TenantDBQuerier
}

// WithTenantSQL configures everything customer SQL needs — the tenant
// logins and the per-project routing (#677). The worker, the gateway's
// Test Run and the Team harness all use it, so the harness covers the
// production wiring.
func (e *Executor) WithTenantSQL(base *pgx.ConnConfig, secret []byte, routeDB dbprovider.TenantDBQuerier) *Executor {
	return e.WithTenantLogins(base, secret).WithTenantRouting(routeDB)
}

// WithTenantRouting makes sql / rpc jobs and dry runs of a Team project run
// on its dedicated instance (#677) — as that instance's <schema>_func, with
// the per-instance password — or fail while it isn't serving. Never the
// shared cluster for a Team project. q must be able to execute
// public.runner_get_tenant_db (the developer pool).
func (e *Executor) WithTenantRouting(q dbprovider.TenantDBQuerier) *Executor {
	e.routeDB = q
	return e
}

// WithTenantLogins configures the per-tenant logins used for sql / rpc
// actions: base is the worker's own connection config (host, db, TLS);
// user and password are replaced per job with `<schema>_func` and
// tenantlogin.FuncPassword(secret, schema).
func (e *Executor) WithTenantLogins(base *pgx.ConnConfig, secret []byte) *Executor {
	e.tenantBase = base
	e.tenantSecret = secret
	return e
}

// NewExecutor creates a new cron job executor.
func NewExecutor(svc *CronService, pool *pgxpool.Pool) *Executor {
	return &Executor{svc: svc, pool: pool, location: time.UTC}
}

// WithFunctionInvoker enables `action_type='function'` schedules by
// configuring the HTTP path to the function runner. Pass a Signer from
// the gateway/runner shared secret so the runner accepts the call. Safe
// to call zero times — function schedules then fail-fast with a clear
// message.
func (e *Executor) WithFunctionInvoker(inv FunctionInvoker) *Executor {
	if inv.Client == nil {
		inv.Client = functions.NewRunnerClient()
	}
	e.invoker = &inv
	return e
}

// RunDueJobs checks all enabled cron jobs and executes those whose schedule
// matches the current time (truncated to the minute, evaluated in the
// job's configured timezone).
func (e *Executor) RunDueJobs(ctx context.Context) error {
	jobs, err := e.svc.GetDueJobs(ctx)
	if err != nil {
		return fmt.Errorf("get due jobs: %w", err)
	}

	now := time.Now()
	for _, job := range jobs {
		loc := e.location
		if job.Timezone != "" {
			if l, err := time.LoadLocation(job.Timezone); err == nil {
				loc = l
			} else {
				slog.Warn("cron job has invalid timezone, falling back to UTC",
					"job_id", job.ID, "timezone", job.Timezone, "error", err)
			}
		}
		if !shouldRun(job.Schedule, now.In(loc)) {
			continue
		}

		slog.Info("executing cron job",
			"job_id", job.ID,
			"project_id", job.ProjectID,
			"name", job.Name,
			"action_type", job.ActionType,
		)

		// Insert a running record into cron_job_runs.
		var runID string
		insertErr := e.pool.QueryRow(ctx,
			`INSERT INTO cron_job_runs (job_id, project_id, status)
			 VALUES ($1, $2, 'running')
			 RETURNING id`,
			job.ID, job.ProjectID,
		).Scan(&runID)
		if insertErr != nil {
			slog.Error("failed to insert cron run record",
				"job_id", job.ID,
				"error", insertErr,
			)
		}

		startTime := time.Now()
		execErr := e.executeJob(ctx, job)
		durationMs := int(time.Since(startTime).Milliseconds())

		if execErr != nil {
			slog.Error("cron job execution failed",
				"job_id", job.ID,
				"name", job.Name,
				"error", execErr,
			)
		} else {
			slog.Info("cron job executed successfully",
				"job_id", job.ID,
				"name", job.Name,
			)
		}

		// Update the cron_job_runs record with results.
		if runID != "" {
			status := "success"
			var resultText *string
			var errorText *string
			if execErr != nil {
				status = "error"
				errStr := execErr.Error()
				errorText = &errStr
			} else {
				r := fmt.Sprintf("completed in %dms", durationMs)
				resultText = &r
			}
			_, updateErr := e.pool.Exec(ctx,
				`UPDATE cron_job_runs SET
					finished_at = now(),
					duration_ms = $2,
					status      = $3,
					result      = $4,
					error       = $5
				 WHERE id = $1`,
				runID, durationMs, status, resultText, errorText,
			)
			if updateErr != nil {
				slog.Error("failed to update cron run record",
					"run_id", runID,
					"error", updateErr,
				)
			}
		}

		if recordErr := e.svc.RecordRun(ctx, job.ID, execErr); recordErr != nil {
			slog.Error("failed to record cron run",
				"job_id", job.ID,
				"error", recordErr,
			)
		}
	}

	return nil
}

// executeJob runs a single cron job action within the project's tenant schema.
//
// Closed advisory GHSA-fjjq-cqq9-q793: the previous implementation used
// `pool.Exec(ctx, "SET search_path TO X; <user-sql>")` — pgx's simple
// query protocol ran every `;`-separated statement, the gateway role had
// DML on `public.*` and every tenant schema, and a project member could
// thus issue arbitrary SQL across the platform.
//
// The current path:
//  1. Validates the action (rejects multi-statement, forbidden-schema refs).
//  2. Opens a transaction.
//  3. Sets `search_path` and `statement_timeout` via `SET LOCAL` so they
//     auto-reset on commit/rollback and never leak into other handlers
//     sharing the connection.
//  4. Executes the action with PgConn.ExecParams — the extended query
//     protocol, where the server itself refuses more than one statement
//     (pgx's tx.Exec would fall back to the simple protocol for a query
//     without arguments).
//
// `function` action_type is dispatched out-of-band to the Deno runner
// over HTTP (same HMAC-signed path the SDK uses), so SQL-injection
// concerns don't apply there — the action is the function name.
func (e *Executor) executeJob(ctx context.Context, job DueJob) error {
	err := e.executeJobAction(ctx, job)
	if errors.Is(err, errTenantDBNotReady) || errors.Is(err, errTenantRouting) {
		return fmt.Errorf("%w — the job will retry at its next run", err)
	}
	return err
}

func (e *Executor) executeJobAction(ctx context.Context, job DueJob) error {
	switch job.ActionType {
	case "sql":
		if err := validateCronSQLAction(job.Action, job.SchemaName); err != nil {
			return err
		}
		return e.runInTenantTx(ctx, job.ProjectID, job.SchemaName, job.RunAs, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := execExtended(ctx, tx, job.Action); err != nil {
				return fmt.Errorf("execute sql: %w", err)
			}
			return nil
		})
	case "rpc":
		if err := validateCronRPCName(job.Action); err != nil {
			return err
		}
		return e.runInTenantTx(ctx, job.ProjectID, job.SchemaName, job.RunAs, func(ctx context.Context, tx pgx.Tx) error {
			sql := fmt.Sprintf("SELECT %s()", quoteIdent(job.Action))
			if _, err := execExtended(ctx, tx, sql); err != nil {
				return fmt.Errorf("execute rpc: %w", err)
			}
			return nil
		})
	case "function":
		return e.executeFunctionJob(ctx, job)
	default:
		return fmt.Errorf("unknown action_type: %s", job.ActionType)
	}
}

// executeFunctionJob POSTs to the function runner's /invoke endpoint with
// the same identity headers + HMAC signature the gateway uses for direct
// invocations. The runner enforces tenant isolation via X-Schema-Name on
// its side. Headers + payload from the schedule row are merged with the
// reserved identity headers — reserved keys win.
func (e *Executor) executeFunctionJob(ctx context.Context, job DueJob) error {
	if err := validateFunctionName(job.Action); err != nil {
		return err
	}
	if e.invoker == nil || e.invoker.RunnerURL == "" {
		return fmt.Errorf("function action_type requires functions runner to be configured")
	}

	// Look up function row for X-Function-ID + verify it's active.
	var fnID, fnStatus string
	var fnVersion int
	err := e.pool.QueryRow(ctx,
		`SELECT id, status, version FROM edge_functions WHERE project_id = $1 AND name = $2`,
		job.ProjectID, job.Action).Scan(&fnID, &fnStatus, &fnVersion)
	if err != nil {
		if err == pgx.ErrNoRows {
			return fmt.Errorf("function %q is not deployed", job.Action)
		}
		return fmt.Errorf("look up function: %w", err)
	}
	if fnStatus != "active" {
		return fmt.Errorf("function %q is disabled", job.Action)
	}

	var hdrs map[string]string
	if len(job.Headers) > 0 {
		_ = json.Unmarshal(job.Headers, &hdrs)
	}
	return e.invoker.Invoke(ctx, FunctionCall{
		ProjectID:       job.ProjectID,
		SchemaName:      job.SchemaName,
		Plan:            job.Plan,
		FunctionID:      fnID,
		FunctionName:    job.Action,
		FunctionVersion: fnVersion,
		Body:            job.Payload,
		Headers:         hdrs,
		Reserved:        map[string]string{"X-Cron-Job-ID": job.ID},
		Source:          "CRON",
	})
}

// FunctionCall is one invocation of a deployed edge function without an
// end user (cron schedules, function triggers): the function runs with
// the service identity.
type FunctionCall struct {
	ProjectID       string
	SchemaName      string
	Plan            string // "" = free
	FunctionID      string
	FunctionName    string
	FunctionVersion int
	Body            []byte
	// Headers are caller-chosen (a cron job's configured headers); they
	// go on first, so they can't override the identity headers.
	Headers map[string]string
	// Reserved are platform headers set after the identity headers
	// (e.g. X-Cron-Job-ID).
	Reserved map[string]string
	// Source is what the invocation log shows as the request method
	// for this call ("CRON", "TRIGGER"); "" records "CRON".
	Source string
}

// ErrFunctionStatus is wrapped by Invoke when the function answered with
// a status ≥ 400. A 5xx is worth retrying; a 4xx usually isn't.
type ErrFunctionStatus struct {
	Status int
	Body   string
}

func (e *ErrFunctionStatus) Error() string {
	return fmt.Sprintf("function returned %d: %s", e.Status, e.Body)
}

// Invoke POSTs the call to the runner's /invoke, HMAC-signed like the
// gateway's invoke path, and waits up to 60 s for the function.
func (inv *FunctionInvoker) Invoke(ctx context.Context, call FunctionCall) error {
	if inv == nil || inv.RunnerURL == "" {
		return fmt.Errorf("functions runner is not configured")
	}
	var body io.Reader
	if len(call.Body) > 0 {
		body = bytes.NewReader(call.Body)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 65*time.Second) // above the runner's 60 s on paid plans
	defer cancel()

	runnerURL := functions.Runners{Default: inv.RunnerURL, Free: inv.FreeRunnerURL}.For(call.Plan)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, runnerURL+"/invoke", body)
	if err != nil {
		return fmt.Errorf("build runner request: %w", err)
	}

	// Caller-supplied headers go on first; reserved identity headers
	// overwrite so a malicious schedule can't spoof project_id.
	for k, v := range call.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("X-Project-ID", call.ProjectID)
	req.Header.Set("X-Schema-Name", call.SchemaName)
	req.Header.Set("X-Function-Name", call.FunctionName)
	req.Header.Set("X-Function-ID", call.FunctionID)
	// Runner cache key includes the version so redeploys take effect
	// immediately (closes #200) — same as the gateway invoke path.
	req.Header.Set("X-Function-Version", strconv.Itoa(call.FunctionVersion))
	plan := call.Plan
	if plan == "" {
		plan = "free"
	}
	req.Header.Set("X-Plan", plan)
	for k, v := range call.Reserved {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" && len(call.Body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if inv.Signer != nil {
		inv.Signer.Sign(req.Header, time.Now())
	}

	client := inv.Client
	if client == nil {
		client = functions.NewRunnerClient()
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		inv.record(ctx, call, http.StatusBadGateway, start, err.Error(), nil)
		return fmt.Errorf("invoke function: %w", err)
	}
	defer resp.Body.Close()
	logLines := functions.DecodeFunctionLogsHeader(resp.Header.Get("X-Function-Logs"))
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		body := strings.TrimSpace(string(respBody))
		// Like the gateway's invoke path: keep the body as the error only
		// for 5xx. A 4xx reply is the function's own answer and may echo
		// app data (a trigger's event); its log lines still show what
		// happened.
		errMsg := ""
		if resp.StatusCode >= 500 {
			errMsg = body
		}
		inv.record(ctx, call, resp.StatusCode, start, errMsg, logLines)
		return &ErrFunctionStatus{Status: resp.StatusCode, Body: body}
	}
	// Drain so the connection can be reused by http.Client's transport pool.
	io.Copy(io.Discard, resp.Body)
	inv.record(ctx, call, resp.StatusCode, start, "", logLines)
	return nil
}

// record writes one invocation to the function's log when Record is set.
// ctx is the job's context, not the request's (which may have timed out).
func (inv *FunctionInvoker) record(ctx context.Context, call FunctionCall, status int, start time.Time, errMsg string, logLines []byte) {
	if inv.Record == nil || call.FunctionID == "" {
		return
	}
	method := call.Source
	if method == "" {
		method = "CRON"
	}
	// WithoutCancel: a worker shutting down mid-job still records the
	// run it already made.
	inv.Record(context.WithoutCancel(ctx), call.FunctionID, call.ProjectID, status, int(time.Since(start).Milliseconds()), errMsg, method, logLines)
}

// runInTenantTx runs a cron action as the tenant: a short-lived
// connection logged in as `<schema>_func` (only that schema's grants;
// temp objects and session state die with the connection), inside a
// transaction with `SET LOCAL search_path` and `statement_timeout`.
// search_path does NOT include `public`; qualified references outside
// the tenant are also refused by validateCronSQLAction.
func (e *Executor) runInTenantTx(ctx context.Context, projectID, schemaName, runAs string, fn func(context.Context, pgx.Tx) error) error {
	res := e.tenantResolver()
	if res == nil {
		return fmt.Errorf("sql/rpc cron actions need per-tenant logins (FUNC_PASSWORD_SECRET) on the worker")
	}
	// Cron's session: the tenant schema only (no public — qualified
	// references outside the tenant are refused by validateCronSQLAction),
	// a 30s statement cap, and the service RLS identity when run_as=service
	// (matches a user-less edge-function invocation). standard_conforming_
	// strings is pinned by the resolver.
	//
	// The job's SQL or function may not change the database's extensions:
	// the check's first read goes out with the search_path and timeout (one
	// round trip), the second after the job (skipped on a dedicated
	// database, which has no fingerprint function).
	var chk *db.ExtensionCheck
	setup := func(ctx context.Context, tx pgx.Tx) error {
		prelude := "SET LOCAL search_path TO " + query.TenantSearchPath(schemaName, false) + "; SET LOCAL statement_timeout = '30s'"
		c, err := query.StartExtensionCheck(ctx, tx, "func:"+schemaName, prelude)
		if err != nil {
			return fmt.Errorf("tx setup: %w", err)
		}
		chk = c
		if runAs == RunAsService {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.end_user_role', 'service', true)"); err != nil {
				return fmt.Errorf("set rls role: %w", err)
			}
		}
		return nil
	}
	checked := func(ctx context.Context, tx pgx.Tx) error {
		if chk == nil {
			return errors.New("extension check not started")
		}
		if err := fn(ctx, tx); err != nil {
			return err
		}
		return query.FinishExtensionCheck(ctx, tx, chk)
	}
	err := res.RunInTx(ctx, projectID, schemaName, 45*time.Second, pgx.TxOptions{}, setup, checked)
	// Map the shared package's sentinels to cron's (surfaced, or not, to
	// cron_job_runs by the handler).
	switch {
	case errors.Is(err, tenantconn.ErrNotReady):
		return errTenantDBNotReady
	case errors.Is(err, tenantconn.ErrRouting):
		return errTenantRouting
	case errors.Is(err, tenantconn.ErrConnect), errors.Is(err, tenantconn.ErrNotConfigured):
		return errTenantConnect
	}
	return err
}

// tenantResolver builds the per-project connection resolver from the
// configured logins + routing, or nil if logins aren't set.
func (e *Executor) tenantResolver() *tenantconn.Resolver {
	if e.tenantBase == nil || len(e.tenantSecret) == 0 {
		return nil
	}
	return tenantconn.NewResolver(e.tenantBase, e.tenantSecret, e.routeDB, "eurobase-cron")
}

// execExtended runs sql (no arguments) over the extended query protocol,
// so the server refuses more than one statement.
func execExtended(ctx context.Context, tx pgx.Tx, sql string) (int64, error) {
	res := tx.Conn().PgConn().ExecParams(ctx, sql, nil, nil, nil, nil).Read()
	if res.Err != nil {
		return 0, res.Err
	}
	return res.CommandTag.RowsAffected(), nil
}

// quoteIdent quotes an identifier to prevent SQL injection.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// shouldRun checks if a cron schedule matches the given time.
// Supports: * (any), specific numbers, and */N (step) syntax.
// Fields: minute hour day-of-month month day-of-week
func shouldRun(schedule string, t time.Time) bool {
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return false
	}

	values := []int{
		t.Minute(),
		t.Hour(),
		t.Day(),
		int(t.Month()),
		int(t.Weekday()), // 0 = Sunday
	}

	for i, field := range fields {
		if !fieldMatches(field, values[i]) {
			return false
		}
	}
	return true
}

// fieldMatches checks if a single cron field matches a value.
// Supports: "*", "N", "*/N", and comma-separated lists of these.
func fieldMatches(field string, value int) bool {
	// Handle comma-separated values.
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if partMatches(strings.TrimSpace(part), value) {
			return true
		}
	}
	return false
}

func partMatches(part string, value int) bool {
	if part == "*" {
		return true
	}

	// */N — step
	if strings.HasPrefix(part, "*/") {
		step, err := strconv.Atoi(part[2:])
		if err != nil || step <= 0 {
			return false
		}
		return value%step == 0
	}

	// Exact number
	n, err := strconv.Atoi(part)
	if err != nil {
		return false
	}
	return value == n
}

// dryRunInputError marks a DryRun refusal made before touching the
// database (safe to show the caller).
type dryRunInputError struct{ err error }

func (e *dryRunInputError) Error() string { return e.err.Error() }
func (e *dryRunInputError) Unwrap() error { return e.err }

// errTenantConnect is returned when the tenant login fails; its message is
// generic (the driver error, which names hosts, is logged instead).
var errTenantConnect = errors.New("could not connect as the project's database role; it may still be provisioning — the job will retry at its next run")

// errTenantDBNotReady: a Team project's dedicated database isn't serving
// (provisioning, restoring, upgrading, maintenance).
var errTenantDBNotReady = errors.New("the project's database isn't available right now (provisioning, restoring or maintenance)")

// errTenantRouting: the lookup of where the project's data lives failed —
// a platform problem (e.g. the lookup role lacks EXECUTE on
// public.runner_get_tenant_db), not the project's; details are logged.
var errTenantRouting = errors.New("scheduled jobs can't reach the project's database right now (platform routing unavailable)")

// errDryRunRollback makes runInTenantTx roll back after a dry run.
var errDryRunRollback = errors.New("dry run: rolled back")

// DryRunResult reports what a job would have done.
type DryRunResult struct {
	// RowsAffected is nil for rpc actions (SELECT fn() always "returns" 1).
	RowsAffected *int64 `json:"rows_affected"`
	DurationMs   int64  `json:"execution_time_ms"`
	DryRun       bool   `json:"dry_run"`
}

// DryRun executes a sql / rpc action exactly like a scheduled run — same
// validation, tenant login, run_as and timeouts — and always rolls back.
// Backs the console's Test Run (#645). Not undone: sequence nextval()
// advances (never transactional in Postgres), and any side effect outside
// the database (none are reachable from the tenant role today).
func (e *Executor) DryRun(ctx context.Context, projectID, schemaName, actionType, action, runAs string) (*DryRunResult, error) {
	var sql string
	switch actionType {
	case "sql":
		if err := validateCronSQLAction(action, schemaName); err != nil {
			return nil, &dryRunInputError{err}
		}
		sql = action
	case "rpc":
		if err := validateCronRPCName(action); err != nil {
			return nil, &dryRunInputError{err}
		}
		sql = fmt.Sprintf("SELECT %s()", quoteIdent(action))
	default:
		return nil, &dryRunInputError{fmt.Errorf("dry run supports action_type 'sql' or 'rpc'")}
	}
	if err := validateRunAs(&runAs); err != nil {
		return nil, &dryRunInputError{err}
	}
	start := time.Now()
	var rows int64
	err := e.runInTenantTx(ctx, projectID, schemaName, runAs, func(ctx context.Context, tx pgx.Tx) error {
		// Below the gateway's 30 s request timeout, so a slow statement
		// reports a clear statement-timeout error.
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '25s'"); err != nil {
			return err
		}
		n, err := execExtended(ctx, tx, sql)
		if err != nil {
			return err
		}
		rows = n
		return errDryRunRollback
	})
	if err != nil && !errors.Is(err, errDryRunRollback) {
		return nil, err
	}
	res := &DryRunResult{DurationMs: time.Since(start).Milliseconds(), DryRun: true}
	if actionType == "sql" {
		res.RowsAffected = &rows
	}
	return res, nil
}
