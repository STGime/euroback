/**
 * Eurobase API client.
 *
 * Talks to the Go gateway. The platform JWT is stored in localStorage
 * and attached as a Bearer token on every request. Auth is handled by
 * the built-in platform auth system (/platform/auth/*).
 */

import { PUBLIC_API_URL } from '$env/static/public';

export interface ProviderConfig {
	enabled: boolean;
}

export interface OAuthProviderConfig {
	enabled: boolean;
	client_id: string;
	/** Only sent on write when the user actually entered a new secret. Never returned by the API. */
	client_secret?: string;
	/** Returned by the API on read: true if a client_secret is stored in the vault for this provider. */
	secret_set?: boolean;
	/** "unknown" instead of secret_set when the project's vault couldn't be
	 * read (e.g. a Team project's dedicated database is unavailable, #689). */
	secret_status?: 'unknown';
	/** Apple only: Team ID from Apple Developer portal. */
	team_id?: string;
	/** Apple only: Key ID for the Sign In with Apple private key. */
	key_id?: string;
	/** Microsoft only: Entra tenant ID. Empty / "common" / "organizations" / "consumers" for multi-tenant, or a specific tenant GUID / verified domain for single-tenant. */
	tenant_id?: string;
}

/** End-user passkey (WebAuthn) config (#630). */
export interface PasskeyConfig {
	enabled: boolean;
	/** The WebAuthn relying-party id — the registrable domain of the tenant app. */
	rp_id?: string;
	/** Allowed ceremony origins (scheme://host[:port]); each host must be rp_id or a subdomain. */
	origins?: string[];
}

export interface AuthConfig {
	providers: Record<string, ProviderConfig>;
	oauth_providers?: Record<string, OAuthProviderConfig>;
	password_min_length: number;
	require_email_confirmation: boolean;
	session_duration: string;
	redirect_urls: string[];
	/** Browser origins (scheme://host[:port]) that may call this project's API.
	 * Platform origins (eurobase.app, *.eurobase.app) are always allowed; this list is additive. */
	cors_origins?: string[];
	/** Per-project Rate Limits sub-object (#224 umbrella). Absent / null
	 * means "use platform defaults". Each numeric field follows
	 * zero-means-default on the backend (RateLimits.EffectiveRateLimits
	 * merge), so the client can send 0 OR omit a field to reset that knob. */
	rate_limits?: RateLimits;
	/** End-user passkeys (#630). When enabled, `rp_id` is the registrable
	 * domain of the tenant app and `origins` the allowed ceremony origins
	 * (each must be rp_id or a subdomain of it). */
	passkeys?: PasskeyConfig;
	/** URL the verification email links to (#258, part of #257). Must
	 * be a member of `redirect_urls` above or the backend rejects
	 * PATCH. The tenant's page reads the `?token=...` query param and
	 * calls `eb.auth.verifyEmail(token)` to confirm. */
	email_verification_url?: string;
	/** Product name shown to end users in auth emails (subject and body).
	 * Empty / absent = the project name. Max 60 characters. */
	app_name?: string;
	/** Default language of auth emails to app users ("de", "fr", …), used
	 * when neither the user's stored language nor the request names a
	 * supported one; it beats the browser's language. Absent = Automatic
	 * (the browser's language, else English). */
	email_locale?: string;
	/** Send the Welcome template once to each new app user when their
	 * account is ready to use. Absent = off. */
	send_welcome_email?: boolean;
	/** URL the password-reset email links to. Same allowlist rule. */
	password_reset_url?: string;
	/** URL the magic-link email links to. Same allowlist rule. */
	magic_link_url?: string;
	/** Public signup off: password signup, OAuth and phone OTP create no
	 * new users; the Admin users API and import still do. */
	disable_signup?: boolean;
}

/** Per-project rate-limit overrides. Numeric zeros / absent fields fall
 * back to platform defaults on the backend. `trust_proxy` is *bool on
 * the server so explicit `false` and "absent" are distinct (absent →
 * use the platform default). */
export interface RateLimits {
	signup_signin_per_5min_per_ip?: number;
	token_refresh_per_5min_per_ip?: number;
	token_verification_per_5min_per_ip?: number;
	emails_per_hour?: number;
	sms_per_hour?: number;
	trust_proxy?: boolean;
}

/** Platform-side defaults for the Rate Limits surface. Kept here so the
 * console can show placeholder values that match the backend's
 * `DefaultRateLimits()` without an extra API round-trip. If the backend
 * defaults shift, update both sides in lock-step. */
export const DEFAULT_RATE_LIMITS = {
	signup_signin_per_5min_per_ip: 8,
	token_refresh_per_5min_per_ip: 150,
	token_verification_per_5min_per_ip: 30,
	emails_per_hour: 2,
	sms_per_hour: 30,
	trust_proxy: false
} as const;

/** Platform ceilings on rate-limit overrides. Enforced server-side
 *  by tenant.ValidateRateLimits() at auth_config save time. The Svelte
 *  form's `max=` attributes come from here so the two stay in sync;
 *  if you change these, update internal/tenant/auth_config.go's
 *  maxRateLimitsValues() too.
 *
 *  Emails/hour has no cap because the field is hidden until BYO-SMTP
 *  enforcement lands (#235). */
export const MAX_RATE_LIMITS = {
	signup_signin_per_5min_per_ip: 30,
	token_refresh_per_5min_per_ip: 500,
	token_verification_per_5min_per_ip: 150,
	sms_per_hour: 10
} as const;

/** Per-project custom SMTP sender (#235 Part 1). Returned from
 * `GET /platform/projects/{id}/email-sender`; null on the wire (404)
 * when no sender is configured — the client converts that to a
 * Promise<null> in `getProjectEmailSender`.
 *
 * `password` is never returned — it's sealed server-side and only
 * decrypted in the send path. `has_password` tells the UI whether
 * sealed bytes exist so an "Edit" flow can leave the password input
 * blank without losing the saved one. */
export interface ProjectEmailSender {
	project_id: string;
	host: string;
	port: number;
	username?: string;
	from_email: string;
	from_name?: string;
	encryption: 'starttls' | 'tls' | 'none';
	has_password: boolean;
	verified_at?: string;
	last_error?: string;
	last_error_at?: string;
	created_at: string;
	updated_at: string;
	/** Set by the backend when the host matches a known US provider —
	 * surfaced to the operator as an advisory, not a hard block. */
	sovereignty_warning?: string;
}

/** One auth email request (GET /platform/projects/{id}/email-log). The
 * SDK auth endpoints answer "OK" whether or not an email went out; this
 * is what actually happened. `recipient` is masked (p****@example.com). */
export interface EmailLogEntry {
	id: number;
	created_at: string;
	flow: 'verification' | 'password_reset' | 'magic_link' | 'password_changed' | 'welcome';
	recipient: string;
	outcome: 'sent' | 'skipped' | 'failed';
	reason?: string;
	via?: 'platform' | 'custom_smtp';
	message_id?: string;
	detail?: string;
	/** Language the email was sent in (absent for skips and older entries). */
	locale?: string;
}

/** A message in the admin inbox (support ticket or contact request). */
export interface InboxItem {
	kind: 'support' | 'contact';
	id: string;
	created_at: string;
	email: string;
	name?: string;
	subject?: string;
	message: string;
	category?: string;
	priority?: string;
	/** contact requests: where it came from (marketing_site, team_beta_request, …) */
	source?: string;
	project_id?: string;
	project_slug?: string;
	org_id?: string;
	resolved_at?: string;
	resolved_by_email?: string;
	resolution_note?: string;
}

/** One SQL statement sent through the platform
 * (GET /platform/projects/{id}/sql-log, admin): the console SQL editor,
 * MCP / CLI with a token, function bodies, custom policies, migrations. */
export interface SqlLogEntry {
	id: number;
	project_id?: string;
	created_at: string;
	actor_id?: string;
	actor_email?: string;
	pat_id?: string;
	via: 'console' | 'token';
	source: 'sql' | 'sql_transaction' | 'function' | 'policy' | 'migration' | 'cron';
	statement: string;
	statement_len: number;
	sha256: string;
	read_only: boolean;
	outcome: 'ok' | 'error' | 'refused' | 'not_run';
	detail?: string;
	duration_ms?: number;
	row_count?: number;
	ip?: string;
	/** Set when the project was deleted; statement and detail were cleared then. */
	project_deleted_at?: string;
}

export interface SqlLogResponse {
	entries: SqlLogEntry[];
	retention_days: number;
	next_before?: number;
}

/** Payload for PUT /platform/projects/{id}/email-sender. Empty password
 * on an existing sender keeps the stored sealed bytes — the operator
 * can edit other fields without re-typing the secret. */
export interface ProjectEmailSenderUpsert {
	host: string;
	port: number;
	username: string;
	from_email: string;
	from_name: string;
	encryption: 'starttls' | 'tls' | 'none';
	password: string;
}

export interface PlatformProfile {
	id: string;
	email: string;
	display_name: string | null;
	plan: string;
	is_superadmin: boolean;
	created_at: string;
	last_sign_in_at: string | null;
	// Team-tier closed-beta gate (M2). When true, the pricing page
	// shows a live "Create Team project" CTA instead of "Coming soon".
	// Flipped per-user by superadmin via /platform/admin/team-beta.
	team_beta_access: boolean;
	// Legal-Team closed-beta gate. Same shape as team_beta_access.
	// Flipped per-user by superadmin via /platform/admin/legal-team-beta.
	// The two flags are independent — a user can hold one, both, or
	// neither. Onboarding + projects/+page.svelte use this to render
	// the Legal Team plan card; backend CreateProject enforces the
	// same gate (ErrLegalTeamBetaRequired → 403 legal_team_beta_required).
	legal_team_beta_access: boolean;
	// The free Team beta of this account is over (a beta project ran out
	// or switched to paid): further Team projects are bought.
	team_beta_ended?: boolean;
}

export interface TeamBetaEntry {
	user_id: string;
	email: string;
	display_name: string | null;
	granted_at: string | null;
	granted_by_email: string | null;
	active_team_projects: number;
	created_at: string;
}

// SignupUserEntry — one row on the admin "Signup Users" dashboard
// (public-beta launch). Aggregates across a user's projects:
// `plan` is 'pro' if any of their projects has an active/incomplete
// subscription, else 'free'. `mrr_cents` sums price_cents of
// their `active` subscriptions.
export interface SignupUserEntry {
	user_id: string;
	email: string;
	display_name: string | null;
	signup_date: string;
	last_active_at: string | null;
	/** Reflects PAID state — 'pro' only if the user has an
	 *  active subscription. An in-flight checkout keeps this
	 *  'free' and flips checkout_pending. */
	plan: 'free' | 'pro';
	checkout_pending: boolean;
	mrr_cents: number;
	project_count: number;
	team_beta_access: boolean;
	legal_team_beta_access: boolean;
	/** May buy Pro+ while PRO_PLUS_CHECKOUT_ENABLED=allowlist. */
	pro_plus_access: boolean;
	/** Product updates reach this address: verified, not opted out,
	 *  not bounced, not a reserved domain. */
	mailable: boolean;
}

// ContactRequestEntry — one row on the admin "Contact Requests"
// triage view. Populated by the public marketing-site widget
// (POST /platform/public/contact); each row is a message from a
// visitor of eurobase.app. `resolved_by` is the email of the
// superadmin who marked it handled, resolved separately from
// `resolved_by_id` so the UI can render "resolved by alice@..."
// without a second round-trip.
export interface ContactRequestEntry {
	id: string;
	name: string | null;
	email: string;
	message: string;
	source: string;
	user_agent: string | null;
	ip_address: string | null;
	created_at: string;
	resolved_at: string | null;
	resolved_by_id: string | null;
	resolved_by: string | null;
	resolution_note: string | null;
}

/** One enrolled console passkey (#621). No key material is exposed. */
export interface Passkey {
	id: string;
	nickname: string | null;
	created_at: string;
	last_used_at: string | null;
	/** Synced passkey (iCloud Keychain, Google Password Manager, 1Password …). */
	backed_up: boolean;
	transports: string[];
}

/** Begin half of a WebAuthn ceremony: hand `options` to navigator.credentials. */
export interface PasskeyChallenge {
	challenge_id: string;
	// eslint-disable-next-line @typescript-eslint/no-explicit-any
	options: any;
}

/**
 * Sign-in response. With MFA on (the account has a passkey) a correct
 * password returns `mfa_required` + `mfa_token` + `passkey_options`
 * and NO access_token — complete it with `passkeyStepUp`.
 */
export interface PlatformSignInResponse {
	access_token?: string;
	user: { id: string; email: string };
	mfa_required?: boolean;
	mfa_token?: string;
	// eslint-disable-next-line @typescript-eslint/no-explicit-any
	passkey_options?: any;
}

export interface PersonalAccessToken {
	id: string;
	user_id: string;
	name: string;
	prefix: string;
	expires_at: string | null;
	last_used_at: string | null;
	created_at: string;
	/** Project-scoped token (#702): the project and access level. Both
	 *  null for a legacy token that works on all your projects. */
	project_id: string | null;
	role: 'viewer' | 'developer' | 'admin' | null;
}

/**
 * One mailing_preferences row (or the default "no row = opted in" for
 * categories the user has never explicitly touched). Category matches
 * the DB CHECK constraint in migration 000077.
 */
export interface MailingPreference {
	category: 'onboarding' | 'beta_updates' | 'usage_alerts' | 'all';
	label: string;
	description: string;
	opted_out: boolean;
	opted_out_at?: string | null;
	updated_at?: string | null;
}

export interface AdminProject {
	id: string;
	name: string;
	slug: string;
	schema_name: string;
	plan: string;
	status: string;
	owner_id: string;
	owner_email: string;
	created_at: string;
	/** End of the Team beta (14 days from creation); absent = no limit. */
	beta_ends_at?: string;
	/** Set when the beta ending suspended the project. */
	beta_expired_at?: string;
}

export interface AllowlistEntry {
	email: string;
	note: string | null;
	created_at: string;
}

export interface BlockedDomainEntry {
	domain: string;
	reason: string | null;
	created_at: string;
	/** 'manual' (added by an admin) or 'disposable_list' (weekly list sync). */
	source: 'manual' | 'disposable_list';
}

/** Last run of the weekly disposable-domain list sync. */
export interface BlockedDomainSyncStatus {
	last_run_at: string | null;
	last_ok_at: string | null;
	list_size: number | null;
	added: number | null;
	removed: number | null;
	error?: string | null;
}

// One row on GET /platform/admin/broadcast/audience — the deduped
// union of platform_allowlist ∪ platform_users. Fields annotate the
// source(s) so the Compose modal can render "N invited, M signed up,
// K in both" without re-fetching either list.
export interface BroadcastRecipient {
	email: string;
	on_allowlist: boolean;
	has_account: boolean;
	signed_up_at: string | null;
}

// Team-tier backup + restore (M3).

export interface BackupSnapshot {
	id: string;
	project_id: string;
	project_database_id: string;
	provider_snapshot_id: string;
	name: string;
	size_mb: number;
	kind: 'scheduled' | 'ondemand';
	/** Optional user-provided label attached to on-demand snapshots.
	 *  NULL / undefined for scheduled snapshots and untagged on-demand ones. */
	tag?: string | null;
	created_at: string;
	expires_at: string;
}

export type RestoreState =
	| 'pending'
	| 'provisioning'
	| 'verifying'
	| 'cutover'
	| 'complete'
	| 'failed';

export interface ConnectionInfo {
	url: string;
	host: string;
	port: number;
	database: string;
	username: string;
	/** The role the URL grants — always the one requested. While the
	 * read-only role is still being provisioned, a read-only request
	 * fails with 409 code `readonly_pending` and no credential (#698). */
	role: 'readonly' | 'readwrite';
}

/**
 * Response shape for GET /platform/projects/{id}/connection/state.
 * Polled by the console so a tenant whose dedicated DB is still
 * spinning up (or failed) sees a proper banner instead of the raw
 * 409 the /connection endpoint returns for non-active states.
 */
export interface ConnectionState {
	/** dbprovider.State value verbatim; empty string means no row exists. */
	state: '' | 'provisioning' | 'active' | 'restoring' | 'failed' | 'deleting' | 'deleted';
	/** ISO-8601 UTC — when the current row was inserted. Missing when state is "". */
	created_at?: string;
	/** True when the current state means "no working DB, no in-flight
	 *  provisioning" — safe to POST /connection/retry-provision. */
	retryable: boolean;
}

export interface RestoreOperation {
	id: string;
	project_id: string;
	kind: 'snapshot' | 'pitr';
	source_ref: string;
	target_time?: string | null;
	state: RestoreState;
	new_instance_id?: string | null;
	old_instance_id: string;
	error?: string | null;
	requested_by?: string | null;
	created_at: string;
	completed_at?: string | null;
}

/**
 * Monthly restore quota for a Team/Legal-Team project. Returned by
 * `GET /platform/projects/{id}/restore-quota` and derived from
 * `plan_limits.included_restores_per_month` × count of this month's
 * non-failed `restore_operations`. See migration 000108 for the
 * cost-model rationale.
 */
export interface RestoreQuota {
	included: number;
	used: number;
	/** RFC3339 UTC — first of next month. */
	resets_at: string;
	exhausted: boolean;
}

export interface Project {
	id: string;
	name: string;
	slug: string;
	region: string;
	plan: string;
	status: string;
	api_url: string;
	auth_config?: AuthConfig;
	created_at: string;
	public_key?: string;
	secret_key?: string;
	/** Phase B lifecycle (migration 000076). `state = 'paused'` when
	 * a Free project has gone 30 days without a signed request; the
	 * gateway wake middleware flips it back on the next request with
	 * a deliberate ~30 s pause. */
	state?: 'active' | 'paused';
	last_active_at?: string | null;
	/** Grandfather window: while this timestamp is in the future,
	 * existing Free projects keep the pre-Phase-B (higher) numeric
	 * caps. Set to now() + 90 days for every Free project at the
	 * time migration 000076 landed; NULL for fresh signups. */
	grandfathered_until?: string | null;
	/** Legacy-Pro grace window (migration 000080, billing PR 5).
	 * Set on projects that were plan='pro' at the moment
	 * BILLING_ENABLED flipped true; cleared when the user
	 * completes checkout OR the downgrade sweep flips them to
	 * Free. When plan='pro' AND this field is non-null, the
	 * console shows a "add a payment method" conversion modal. */
	legacy_pro_grace_until?: string | null;
	/** Team-tier SSO (migration 000114). Non-null when the project is
	 * owned by an organization — surfaces an "Org" badge in the
	 * project card so users can tell org-visible projects apart. */
	org_id?: string | null;
	/** Convenience: the org name resolved server-side; matches
	 * `org_id` when set. */
	org_name?: string | null;
	/** Set in project listings only for projects the signed-in user
	 * doesn't own: whose project it is. */
	owner_email?: string | null;
	/** A dedicated-database (Team) project whose paid subscription
	 * ended: suspended, and deleted after data_delete_after unless it
	 * is paid for again (000172). */
	subscription_ended_at?: string | null;
	data_delete_after?: string | null;
	/** Team beta window (000159): when it ends, and when it suspended
	 * the project. */
	beta_ends_at?: string | null;
	beta_expired_at?: string | null;
}

export interface ForeignKeyInfo {
	constraint_name: string;
	referenced_table: string;
	referenced_column: string;
}

export interface IndexInfo {
	name: string;
	column: string;
	is_unique: boolean;
}

/**
 * Database trigger attached to a table. Distinct from `FunctionTrigger`
 * (which wires an edge function to a row event). DBTrigger is a
 * native Postgres trigger calling a PL/pgSQL or SQL function.
 */
export interface DBTrigger {
	name: string;
	table: string;
	function_schema: string;
	function_name: string;
	timing: 'BEFORE' | 'AFTER' | 'INSTEAD OF';
	events: ('INSERT' | 'UPDATE' | 'DELETE' | 'TRUNCATE')[];
	level: 'ROW' | 'STATEMENT';
	when_clause?: string | null;
	/** Postgres trigger state: fires for normal writes when 'enabled' or 'always'. */
	enabled?: 'enabled' | 'disabled' | 'replica' | 'always';
}

export interface ColumnInfo {
	name: string;
	data_type: string;
	is_nullable: boolean;
	default_value?: string | null;
	is_primary_key?: boolean;
	is_unique?: boolean;
	foreign_key?: ForeignKeyInfo | null;
}

export interface TableSchema {
	name: string;
	columns: ColumnInfo[];
	row_count: number;
	indexes?: IndexInfo[];
	triggers?: DBTrigger[];
	rls_enabled?: boolean;
	/** FORCE ROW LEVEL SECURITY: the table's owner is subject to the policies too. */
	force_rls?: boolean;
}

export interface FileInfo {
	key: string;
	content_type: string;
	size: number;
	last_modified: string;
}

export type SharedFolderVisibility = 'authenticated' | 'public';

export interface SharedFolder {
	prefix: string;
	visibility: SharedFolderVisibility;
	created_at: string;
}

export interface FileListResponse {
	objects: FileInfo[];
	next_cursor?: string;
	has_more: boolean;
}

export interface SignedUrlResponse {
	url: string;
	expires_at: string;
}

const TOKEN_KEY = 'eurobase_token';

/** Parse raw API error responses into user-friendly messages.
 *
 * PR 8 review fix: the old regex `\{"error":"(.+?)"\}` looked
 * non-greedy but the terminator `"\}` didn't match the actual
 * response shape, which now carries both `error` and `message`
 * fields: `{"error":"code","message":"human"}`. The old pattern
 * would fall through to the raw-body fallback OR capture the
 * wrong span. New regex targets the JSON `error` field
 * specifically and terminates on the first `"` — works for both
 * the old `{"error":"..."}` shape and the newer two-field
 * envelope.
 */
// errorBodyField reads a string field from a JSON error body. Parses the
// JSON (so escaped quotes inside the message survive — a regex stopping at
// the first `"` cut e.g. esbuild's `Expected ";" but found …` to
// `Expected \`, #712), with an escape-aware regex fallback for bodies that
// aren't a single JSON object.
function errorBodyField(body: string, field: string): string | undefined {
	try {
		const v = JSON.parse(body)?.[field];
		if (typeof v === 'string' && v) return v;
	} catch { /* not JSON */ }
	const m = body.match(new RegExp(`"${field}":"((?:[^"\\\\]|\\\\.)*)"`));
	if (!m || !m[1]) return undefined;
	try {
		return JSON.parse(`"${m[1]}"`);
	} catch {
		return m[1];
	}
}

function parseAPIError(status: number, body: string): string {
	const msg = errorBodyField(body, 'error');
	if (msg) {
		return msg.charAt(0).toUpperCase() + msg.slice(1);
	}
	// Fallback: common status codes
	if (status === 403) return 'You do not have permission to access this resource';
	if (status === 404) return 'Resource not found';
	if (status === 429) return 'Too many requests — please try again later';
	if (status === 500) return 'Internal server error — please try again';
	return `Error ${status}: ${body}`;
}

// parseErrorCode extracts the "code" field a Go handler sets alongside
// "error" — e.g. {"error":"…","code":"legal_team_required"} on the 402
// tier-gate paths. Callers use it to branch on machine-readable
// outcomes (upgrade card vs. red banner) without substring-matching
// the human-readable message, which the backend can reword any time.
function parseErrorCode(body: string): string | undefined {
	return errorBodyField(body, 'code');
}

// parseErrorField extracts the "field" name a validation handler
// sets alongside "code" — e.g. {"error":"…","code":"invalid_field",
// "field":"vat_number"}. Callers use it to highlight the exact
// input that failed. Same regex shape as parseErrorCode so a body
// with unusual whitespace / key ordering still works.
function parseErrorField(body: string): string | undefined {
	return errorBodyField(body, 'field');
}

/**
 * APIError is the typed rejection thrown by every EurobaseAPI method.
 * Carrying `status` + `code` alongside the human message lets callers
 * branch deterministically — e.g. `err.code === 'legal_team_required'`
 * → render the upgrade card, without regex-matching the message text.
 *
 * Backwards-compatible with plain `Error` catches (`.message` still
 * populated); new callers can `instanceof APIError` to reach the
 * structured fields.
 */
export class APIError extends Error {
	readonly status: number;
	readonly code?: string;
	readonly field?: string;
	readonly body: string;
	constructor(status: number, body: string) {
		super(parseAPIError(status, body));
		this.name = 'APIError';
		this.status = status;
		this.code = parseErrorCode(body);
		this.field = parseErrorField(body);
		this.body = body;
	}
}

export class EurobaseAPI {
	private baseURL: string;

	constructor(baseURL?: string) {
		this.baseURL = baseURL ?? PUBLIC_API_URL ?? '/api';
	}

	// ---- token helpers ----

	getToken(): string | null {
		if (typeof localStorage === 'undefined') return null;
		return localStorage.getItem(TOKEN_KEY);
	}

	setToken(token: string): void {
		localStorage.setItem(TOKEN_KEY, token);
	}

	clearToken(): void {
		localStorage.removeItem(TOKEN_KEY);
	}

	// ---- internal fetch wrapper ----

	private async fetch<T>(path: string, options: RequestInit = {}): Promise<T> {
		const token = this.getToken();
		const headers: Record<string, string> = {
			'Content-Type': 'application/json',
			...(options.headers as Record<string, string> | undefined)
		};
		if (token) {
			headers['Authorization'] = `Bearer ${token}`;
		}

		const res = await fetch(`${this.baseURL}${path}`, {
			...options,
			headers
		});

		if (!res.ok) {
			if (res.status === 401) {
				this.clearToken();
				if (typeof localStorage !== 'undefined') {
					localStorage.removeItem('eurobase_email');
				}
				if (typeof window !== 'undefined' && !window.location.pathname.startsWith('/login') && !window.location.pathname.startsWith('/reset-password')) {
					window.location.href = loginURLReturningHere();
				}
			}
			const body = await res.text().catch(() => '');
			// 403 sso_required_for_org: the target org needs an SSO
			// handshake but the current session is password-authed (or
			// SSO-authed against a different org). Bounce to /login
			// with a hint the login page uses to prefill the SSO flow.
			// Extract the target org id from the request path
			// (/platform/orgs/<id>...) so /login can pass it forward
			// to /platform/auth/sso/init.
			if (res.status === 403 && typeof window !== 'undefined') {
				try {
					const parsed = JSON.parse(body);
					// Creating a project into an org is refused in place (the
					// create dialog shows the message), not bounced away.
					const isCreate = (options?.method ?? 'GET').toUpperCase() === 'POST' &&
						(path === '/v1/tenants' || path.startsWith('/platform/billing/checkout/new-project'));
					if (parsed?.code === 'sso_required_for_org' && !isCreate && !window.location.pathname.startsWith('/login')) {
						// The gateway names the org (#710); older responses only
						// had it in /platform/orgs/<id> paths.
						const orgMatch = path.match(/\/platform\/orgs\/([0-9a-f-]{36})/i);
						const targetOrg: string = parsed.org_id || (orgMatch ? orgMatch[1] : '');
						const q = new URLSearchParams();
						if (targetOrg) q.set('sso_required_for', targetOrg);
						else q.set('sso_required', '1');
						// Come back to this page after the SSO sign-in.
						q.set('redirect', window.location.pathname + window.location.search);
						window.location.href = `/login?${q.toString()}`;
					}
				} catch { /* not a JSON error body */ }
			}
			throw new APIError(res.status, body || res.statusText);
		}

		emitAPIWarnings(res);

		// Handle 204 No Content
		if (res.status === 204) return undefined as unknown as T;

		return res.json() as Promise<T>;
	}

	/**
	 * Raw fetch that returns the Response object directly.
	 * Used for non-JSON endpoints (file upload, download).
	 */
	private async rawFetch(path: string, options: RequestInit = {}): Promise<Response> {
		const token = this.getToken();
		const headers: Record<string, string> = {
			...(options.headers as Record<string, string> | undefined)
		};
		if (token) {
			headers['Authorization'] = `Bearer ${token}`;
		}

		const res = await fetch(`${this.baseURL}${path}`, {
			...options,
			headers
		});

		if (!res.ok) {
			if (res.status === 401) {
				this.clearToken();
				if (typeof localStorage !== 'undefined') {
					localStorage.removeItem('eurobase_email');
				}
				if (typeof window !== 'undefined' && !window.location.pathname.startsWith('/login') && !window.location.pathname.startsWith('/reset-password')) {
					window.location.href = loginURLReturningHere();
				}
			}
			const body = await res.text().catch(() => '');
			throw new APIError(res.status, body || res.statusText);
		}

		return res;
	}

	/**
	 * Unauthenticated fetch — no Authorization header, no 401 redirect.
	 */
	private async fetchUnauthed<T>(path: string, options: RequestInit = {}): Promise<T> {
		const headers: Record<string, string> = {
			'Content-Type': 'application/json',
			...(options.headers as Record<string, string> | undefined)
		};

		const res = await fetch(`${this.baseURL}${path}`, {
			...options,
			headers
		});

		if (!res.ok) {
			const body = await res.text().catch(() => '');
			throw new APIError(res.status, body || res.statusText);
		}

		if (res.status === 204) return undefined as unknown as T;
		return res.json() as Promise<T>;
	}

	// ---- public methods ----

	/**
	 * Sign up a new platform user.
	 *
	 * `acceptedDocuments` is the click-through consent for Terms + DPA
	 * (public-beta launch, Phase A). Backend rejects with 400 if the
	 * required set (`terms`, `dpa`) is missing — the console gates the
	 * submit button on both checkboxes, so this list must be present.
	 */
	async signUp(
		email: string,
		password: string,
		acceptedDocuments: Array<{ type: string; version: string }>,
		altcha?: string,
	): Promise<{ access_token?: string; email_verification_required?: boolean; user: { id: string; email: string } }> {
		const resp = await this.fetch<{ access_token?: string; email_verification_required?: boolean; user: { id: string; email: string } }>('/platform/auth/signup', {
			method: 'POST',
			body: JSON.stringify({ email, password, accepted_documents: acceptedDocuments, altcha: altcha || undefined })
		});
		// When email verification is required the backend issues no
		// session — only persist a token if one came back (dev fallback
		// with no email service auto-confirms and returns a token).
		if (resp.access_token) {
			this.setToken(resp.access_token);
		}
		return resp;
	}

	/** URL of the signup proof-of-work challenge (ALTCHA, served by the
	 *  gateway itself). */
	signupChallengeURL(): string {
		return `${this.baseURL}/platform/auth/signup/challenge`;
	}

	/** URL that starts developer-account OAuth sign-in for a provider
	 *  ("github" / "google"). A plain link (GET redirect) — not fetch, so
	 *  the browser follows the provider round-trip and lands back on
	 *  /login with the session (or an error) in the URL fragment. */
	oauthStartURL(provider: string): string {
		return `${this.baseURL}/platform/auth/oauth/${provider}`;
	}

	/** Which OAuth providers the gateway has configured. Empty list (or a
	 *  network error) hides the buttons. */
	async oauthProviders(): Promise<string[]> {
		try {
			const res = await fetch(`${this.baseURL}/platform/auth/oauth-providers`, { credentials: 'omit', cache: 'no-store' });
			if (!res.ok) return [];
			const body = await res.json();
			return Array.isArray(body?.providers) ? body.providers : [];
		} catch {
			return [];
		}
	}

	/** Whether signup needs a solved challenge: the endpoint answers 404
	 *  when the check is off. Any other answer (or a network error) counts
	 *  as on, so the widget shows the problem instead of a signup that the
	 *  gateway would refuse. */
	async signupChallengeRequired(): Promise<boolean> {
		try {
			// ?check=1 answers on/off without creating a challenge.
			const res = await fetch(`${this.signupChallengeURL()}?check=1`, { credentials: 'omit', cache: 'no-store' });
			return res.status !== 404;
		} catch {
			return true;
		}
	}

	/** Confirm a platform user's email from the link token. On success the
	 *  backend returns a session (verifying also signs the user in). */
	async verifyEmail(token: string): Promise<{ access_token: string; user: { id: string; email: string } }> {
		const resp = await this.fetchUnauthed<{ access_token: string; user: { id: string; email: string } }>('/platform/auth/verify-email', {
			method: 'POST',
			body: JSON.stringify({ token })
		});
		this.setToken(resp.access_token);
		return resp;
	}

	/** Resend the verification email for an unconfirmed account. Always
	 *  resolves (the backend returns 200 regardless, to avoid leaking
	 *  whether the address is registered). */
	async resendVerification(email: string): Promise<{ status: string }> {
		return this.fetchUnauthed('/platform/auth/resend-verification', {
			method: 'POST',
			body: JSON.stringify({ email })
		});
	}

	/** Sign in an existing platform user. */
	async signIn(email: string, password: string): Promise<PlatformSignInResponse> {
		const resp = await this.fetch<PlatformSignInResponse>('/platform/auth/signin', {
			method: 'POST',
			body: JSON.stringify({ email, password })
		});
		// MFA step-up responses carry no token yet.
		if (resp.access_token) this.setToken(resp.access_token);
		return resp;
	}

	// ---- Passkeys (#621) ----

	/** Start a username-less passkey sign-in. */
	async passkeyLoginBegin(): Promise<PasskeyChallenge> {
		return this.fetchUnauthed('/platform/auth/passkey/login/begin', { method: 'POST', body: '{}' });
	}

	/** Finish a username-less passkey sign-in; stores the session token. */
	async passkeyLoginFinish(challengeId: string, credential: unknown): Promise<PlatformSignInResponse> {
		const resp = await this.fetchUnauthed<PlatformSignInResponse>('/platform/auth/passkey/login/finish', {
			method: 'POST',
			body: JSON.stringify({ challenge_id: challengeId, credential })
		});
		if (resp.access_token) this.setToken(resp.access_token);
		return resp;
	}

	/** Complete password → passkey sign-in with the mfa_token from signIn. */
	async passkeyStepUp(mfaToken: string, credential: unknown): Promise<PlatformSignInResponse> {
		const resp = await this.fetchUnauthed<PlatformSignInResponse>('/platform/auth/passkey/step-up', {
			method: 'POST',
			body: JSON.stringify({ mfa_token: mfaToken, credential })
		});
		if (resp.access_token) this.setToken(resp.access_token);
		return resp;
	}

	/** List the current user's passkeys. `mfa_enabled` = at least one. */
	async listPasskeys(): Promise<{ passkeys: Passkey[]; mfa_enabled: boolean }> {
		return this.fetch('/platform/auth/account/passkeys');
	}

	/**
	 * Start enrolling a passkey. `currentPassword` is only required when
	 * the session is older than ~10 minutes — the gateway answers 403
	 * `reauth_required` otherwise.
	 */
	async passkeyRegisterBegin(currentPassword = ''): Promise<PasskeyChallenge> {
		return this.fetch('/platform/auth/account/passkeys/register/begin', {
			method: 'POST',
			body: JSON.stringify({ current_password: currentPassword })
		});
	}

	async passkeyRegisterFinish(challengeId: string, credential: unknown, nickname: string): Promise<Passkey> {
		return this.fetch('/platform/auth/account/passkeys/register/finish', {
			method: 'POST',
			body: JSON.stringify({ challenge_id: challengeId, credential, nickname })
		});
	}

	async renamePasskey(id: string, nickname: string): Promise<{ status: string }> {
		return this.fetch(`/platform/auth/account/passkeys/${id}`, {
			method: 'PATCH',
			body: JSON.stringify({ nickname })
		});
	}

	/** Remove a passkey. Same re-auth rule as passkeyRegisterBegin. */
	async deletePasskey(id: string, currentPassword = ''): Promise<void> {
		return this.fetch(`/platform/auth/account/passkeys/${id}/delete`, {
			method: 'POST',
			body: JSON.stringify({ current_password: currentPassword })
		});
	}

	// ---- Account methods ----

	/** Get the current user's profile. */
	async getProfile(): Promise<PlatformProfile> {
		return this.fetch<PlatformProfile>('/platform/auth/account/profile');
	}

	/** Update the current user's display name. */
	async updateDisplayName(displayName: string): Promise<{ status: string }> {
		return this.fetch('/platform/auth/account/profile', {
			method: 'PATCH',
			body: JSON.stringify({ display_name: displayName })
		});
	}

	/** Change the current user's password. */
	async changePassword(currentPassword: string, newPassword: string): Promise<{ status: string }> {
		return this.fetch('/platform/auth/account/change-password', {
			method: 'POST',
			body: JSON.stringify({ current_password: currentPassword, new_password: newPassword })
		});
	}

	/** Delete the current user's account. */
	async deleteAccount(confirmationEmail: string): Promise<void> {
		return this.fetch('/platform/auth/account/delete', {
			method: 'POST',
			body: JSON.stringify({ confirmation_email: confirmationEmail })
		});
	}

	// ---- Personal Access Tokens ----

	/** List all personal access tokens for the current user. */
	async listPATs(): Promise<PersonalAccessToken[]> {
		return this.fetch<PersonalAccessToken[]>('/platform/auth/account/tokens');
	}

	/**
	 * Create a new personal access token. The plaintext token is returned
	 * in the response and is only shown once — store it immediately.
	 */
	async createPAT(name: string, projectId: string, role: 'viewer' | 'developer' | 'admin'): Promise<{ token: string; pat: PersonalAccessToken }> {
		return this.fetch('/platform/auth/account/tokens', {
			method: 'POST',
			body: JSON.stringify({ name, project_id: projectId, role })
		});
	}

	/** Revoke a personal access token. */
	async revokePAT(id: string): Promise<void> {
		return this.fetch(`/platform/auth/account/tokens/${id}`, { method: 'DELETE' });
	}

	// ---- Mailing preferences ----

	/** List the current user's mailing preferences for every known category. */
	async listMailingPreferences(): Promise<MailingPreference[]> {
		return this.fetch<MailingPreference[]>('/platform/auth/account/mailing-preferences');
	}

	/** Opt in/out of one mailing category. Idempotent. */
	async setMailingPreference(
		category: MailingPreference['category'],
		optedOut: boolean
	): Promise<{ status: string }> {
		return this.fetch('/platform/auth/account/mailing-preferences', {
			method: 'PUT',
			body: JSON.stringify({ category, opted_out: optedOut })
		});
	}

	// ---- Billing (PR 3–7 of the billing stack) ----

	// Cached per-process (the singleton `api` below). Gateway
	// config only changes on redeploy, so callers on the same page
	// load — banner + modal + billing page — can share one request.
	// Failed probes clear the cache so the next call retries.
	private _billingConfigCache: Promise<BillingConfig> | null = null;

	/**
	 * Feature-flag + environment probe. The console reads this on
	 * billing surfaces to decide whether to show the "test mode —
	 * no card is charged" banner AND whether to enable the Upgrade
	 * CTA at all (see PR review: an unknown mode is when we least
	 * want a one-click path to a payment page). Never 503s from the
	 * gateway: returns {enabled: false, mode: ""} when billing is
	 * disabled so the caller can still branch on `enabled` to hide
	 * CTAs. The `''` arm of `mode` is the failed-probe fallback —
	 * do not "simplify" it away.
	 */
	async getBillingConfig(): Promise<BillingConfig> {
		if (!this._billingConfigCache) {
			this._billingConfigCache = this.fetch<BillingConfig>('/platform/billing/config').catch((err) => {
				// Clear on failure so the next caller can retry
				// instead of inheriting the rejected promise.
				this._billingConfigCache = null;
				throw err;
			});
		}
		return this._billingConfigCache;
	}

	/**
	 * Start a Mollie checkout for a project. Returns the Mollie
	 * checkout URL — the console should redirect the browser to
	 * it. Backend returns 409 already_subscribed if a live sub
	 * already exists, 400 invalid_plan for anything except 'pro',
	 * and 503 billing_disabled when BILLING_ENABLED is off.
	 */
	async getUpgradeQuote(projectId: string): Promise<UpgradeQuote> {
		return this.fetch(`/platform/billing/projects/${encodeURIComponent(projectId)}/upgrade-quote`);
	}

	async startUpgradeCheckout(projectId: string): Promise<{ checkout_id: string; checkout_url: string; amount_cents: number }> {
		return this.fetch(`/platform/billing/projects/${encodeURIComponent(projectId)}/upgrade-checkout`, { method: 'POST' });
	}

	async getUpgradeStatus(projectId: string): Promise<UpgradeStatus> {
		return this.fetch(`/platform/billing/projects/${encodeURIComponent(projectId)}/upgrade-status`);
	}

	async startBillingCheckout(
		projectId: string,
		planCode: 'pro' | 'pro_plus' | 'team' = 'pro'
	): Promise<{ subscription_id: string; checkout_url: string; starts_at?: string }> {
		return this.fetch('/platform/billing/checkout', {
			method: 'POST',
			body: JSON.stringify({ project_id: projectId, plan_code: planCode })
		});
	}

	/**
	 * Start a Mollie checkout for a project that DOES NOT YET EXIST.
	 * Payment-first project creation (#406): the backend inserts a
	 * pending_projects row and creates a Mollie payment; the actual
	 * project is created by the webhook once first payment lands.
	 *
	 * Console should redirect the browser to `checkout_url`. Mollie
	 * redirects back to `/projects?status=success&pending=<id>` on
	 * success; the return-handler polls `listProjects` for the
	 * newly-created project (matched by slug) then navigates.
	 *
	 * Only `pro` is supported today — Free doesn't need billing;
	 * Team uses the beta-grant flow via the existing createProject.
	 *
	 * Error codes the console should surface distinctly:
	 *   - 409 slug_taken → "please pick a different name"
	 *   - 409 pending_checkout_in_flight → "another checkout is in
	 *     progress; complete it or wait a few minutes"
	 *   - 400 invalid_plan → the LimitsChecker rejected (over quota,
	 *     unknown plan, missing fields — message is user-facing)
	 *   - 503 billing_disabled → billing turned off in this env
	 */
	async startProjectCheckout(
		req: {
			name: string;
			slug: string;
			region: string;
			/** 'team' / 'pro_plus' only while billing config reports
			 *  team_checkout / pro_plus_checkout. */
			plan_code: 'pro' | 'pro_plus' | 'team';
			/**
			 * Owner picker choice (#610). Three-state:
			 *   - omitted → server auto-attaches to caller's admin org if any
			 *   - null    → force personal
			 *   - string  → attach to that specific org (server verifies admin)
			 * Server persists onto pending_projects and forwards to
			 * CreateProject in the payment-confirmation webhook.
			 */
			org_id?: string | null;
		}
	): Promise<{ pending_project_id: string; checkout_url: string }> {
		return this.fetch('/platform/billing/checkout/new-project', {
			method: 'POST',
			body: JSON.stringify(req)
		});
	}

	/**
	 * Loads the caller's billing profile (Estonian VAT §37 buyer
	 * fields). Returns `null` for 404 profile_not_found — this
	 * lets the caller distinguish "never set" from network error
	 * without a try/catch on every consumer.
	 *
	 * The endpoint works even when billing is disabled so a user
	 * can pre-fill before the launch flip.
	 */
	async getBillingProfile(): Promise<BillingProfile | null> {
		try {
			return await this.fetch<BillingProfile>('/platform/billing/profile');
		} catch (err) {
			if (err instanceof APIError && err.status === 404 && err.code === 'profile_not_found') {
				return null;
			}
			throw err;
		}
	}

	/**
	 * Upserts the caller's billing profile. On 400 invalid_field,
	 * the thrown APIError carries `.field` (the JSON field name to
	 * highlight, e.g. "vat_number") alongside `.code` and `.message`.
	 */
	async upsertBillingProfile(input: BillingProfileInput): Promise<BillingProfile> {
		return this.fetch('/platform/billing/profile', {
			method: 'PUT',
			body: JSON.stringify(input)
		});
	}

	/** List every invoice for every project the caller owns.
	 *  Returns `{ invoices: [] }` when billing is off (503) —
	 *  matches the getProjectSubscription 503-null convention so
	 *  that a page rendering both in one Promise.all can't be
	 *  blanked by a single degraded endpoint (PR #400 review). */
	async listInvoices(): Promise<{ invoices: Invoice[] }> {
		try {
			return await this.fetch<{ invoices: Invoice[] }>('/platform/billing/invoices');
		} catch (err) {
			if (err instanceof APIError && err.status === 503) {
				return { invoices: [] };
			}
			throw err;
		}
	}

	/**
	 * Fetches a short-lived (5 min) presigned S3 URL for an
	 * invoice PDF. Console uses this to open the PDF in a new
	 * tab — the returned URL is signed for direct S3 access
	 * and needs no auth header.
	 *
	 * The old shape was a `<a href>`-friendly URL that the
	 * backend 302-redirected to S3, but the backend endpoint
	 * requires the platform JWT via the Authorization header —
	 * which browsers don't attach on plain link navigation
	 * (JWT lives in localStorage, not a cookie). Every
	 * download errored `missing authorization header`. Fixed
	 * 2026-08-16 by switching to a two-hop: authenticated
	 * fetch returns the URL, browser then navigates directly
	 * to S3.
	 */
	async getInvoicePDFURL(invoiceId: string): Promise<string> {
		const res = await this.fetch<{ url: string }>(`/platform/billing/invoices/${invoiceId}/pdf`);
		return res.url;
	}

	/**
	 * Cancel a subscription. `end_of_period` keeps Pro features
	 * until the current period expires (no refund). `immediate`
	 * flips to Free right away and creates a prorated refund on
	 * Mollie for the unused portion of the current invoice.
	 * Backend defaults to end_of_period if body is empty — this
	 * client always sends the mode explicitly so the console
	 * behaviour matches the button the user clicked.
	 */
	async cancelSubscription(
		subscriptionId: string,
		mode: 'end_of_period' | 'immediate'
	): Promise<{
		mode: 'end_of_period' | 'immediate';
		effective_at: string;
		refunded_cents?: number;
	}> {
		return this.fetch(`/platform/billing/subscriptions/${subscriptionId}/cancel`, {
			method: 'POST',
			body: JSON.stringify({ mode })
		});
	}

	/**
	 * Fetch the live subscription for a project (or null if none).
	 * Returns the subscription ID + status + next_charge_at so
	 * the per-project billing page can render "Pro until <date>"
	 * and the cancel modal knows what to POST against.
	 *
	 * Regression history — read before "simplifying":
	 *   1. Original implementation regex-matched
	 *      `err.message.includes('subscription_not_found')`, broken
	 *      by parseAPIError's capitalize step.
	 *   2. "Fixed" by checking `res.status` after `rawFetch`, but
	 *      rawFetch throws on any non-2xx BEFORE that check can
	 *      run — so the status branch was dead code and Free-tier
	 *      users saw the red error card again (PR #400).
	 *   3. Current shape: use `fetch<T>()`, catch APIError, branch
	 *      on `.status`. 404 (no live sub) and 503 (billing off)
	 *      both return null; 500 still propagates.
	 */
	async getProjectSubscription(projectId: string): Promise<ProjectSubscription | null> {
		// rawFetch throws APIError on every non-2xx (including 404),
		// so the previous "check res.status === 404" branch was
		// unreachable — every Free-tier user's billing page saw a
		// red "Subscription_not_found" banner instead of the upgrade
		// UI. Catch the APIError and branch on .status here.
		try {
			return await this.fetch<ProjectSubscription>(`/platform/billing/projects/${projectId}/subscription`);
		} catch (err) {
			if (err instanceof APIError && (err.status === 404 || err.status === 503)) {
				// 404 = no live subscription (Free tier)
				// 503 = billing feature-flagged off — treat as no subscription
				return null;
			}
			throw err;
		}
	}

	/** The card / PayPal account / bank account the project's
	 * subscription is charged to. Null when there's nothing to show
	 * (no live subscription, paid by a previous owner, billing off). */
	async getPaymentMethod(projectId: string): Promise<PaymentMethod | null> {
		try {
			return await this.fetch<PaymentMethod>(`/platform/billing/projects/${projectId}/payment-method`);
		} catch (err) {
			if (err instanceof APIError && (err.status === 404 || err.status === 409 || err.status === 503)) {
				return null;
			}
			throw err;
		}
	}

	/** Starts a €0 Mollie checkout to add a new card or PayPal account;
	 * the subscription moves to it once completed. Returns the URL to
	 * redirect to. */
	async startPaymentMethodUpdate(projectId: string): Promise<{ checkout_url: string }> {
		return this.fetch(`/platform/billing/projects/${projectId}/payment-method`, { method: 'POST' });
	}

	/** Pay a past-due subscription now with a new payment method; returns the Mollie checkout URL. */
	async startPayNow(projectId: string): Promise<{ checkout_url: string }> {
		return this.fetch(`/platform/billing/projects/${projectId}/pay-now`, { method: 'POST' });
	}

	/** List all projects (tenants) for the authenticated user. */
	async listProjects(): Promise<Project[]> {
		return this.fetch<Project[]>('/v1/tenants');
	}

	/** Get a single project by ID. */
	async getProject(projectId: string): Promise<Project> {
		const projects = await this.fetch<Project[]>('/v1/tenants');
		const project = projects.find((p) => p.id === projectId);
		if (!project) throw new Error('Project not found');
		return project;
	}

	/** Create a new project (tenant).
	 *
	 * org_id encoding (matches CreateProjectRequest server-side):
	 *   - omitted → server auto-attaches to caller's admin org if any
	 *   - null    → force personal (explicit "Personal" picker)
	 *   - string  → attach to that specific org (must be admin)
	 */
	async createProject(data: {
		name: string;
		slug?: string;
		region?: string;
		plan?: string;
		org_id?: string | null;
	}): Promise<Project> {
		return this.fetch<Project>('/v1/tenants', {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}
	/** Delete a project (irreversible). */
	async deleteProject(projectId: string): Promise<void> {
		return this.fetch(`/v1/tenants/${projectId}`, { method: 'DELETE' });
	}

	/** Update a project (e.g. auth_config). */
	async updateProject(projectId: string, data: { auth_config?: AuthConfig }): Promise<Project> {
		return this.fetch<Project>(`/v1/tenants/${projectId}`, {
			method: 'PATCH',
			body: JSON.stringify(data)
		});
	}

	// ── BYO custom SMTP (#235 Part 1) ─────────────────────────────────
	// The password is sealed at rest with the per-tenant HKDF key; the
	// backend never returns it on read. has_password indicates whether
	// the sealed trio is present. An empty password on PUT preserves
	// the existing one so the operator can edit other fields without
	// re-typing the secret.

	async getProjectEmailSender(projectId: string): Promise<ProjectEmailSender | null> {
		try {
			return await this.fetch<ProjectEmailSender>(`/platform/projects/${projectId}/email-sender`);
		} catch (err: any) {
			// 404 → no sender configured (this is the normal initial state).
			if (err?.status === 404) return null;
			throw err;
		}
	}

	async upsertProjectEmailSender(projectId: string, data: ProjectEmailSenderUpsert): Promise<ProjectEmailSender> {
		return this.fetch<ProjectEmailSender>(`/platform/projects/${projectId}/email-sender`, {
			method: 'PUT',
			body: JSON.stringify(data)
		});
	}

	async deleteProjectEmailSender(projectId: string): Promise<void> {
		await this.fetch(`/platform/projects/${projectId}/email-sender`, { method: 'DELETE' });
	}

	async testProjectEmailSender(projectId: string, to: string): Promise<{ status: string; to: string }> {
		return this.fetch<{ status: string; to: string }>(`/platform/projects/${projectId}/email-sender/test`, {
			method: 'POST',
			body: JSON.stringify({ to })
		});
	}

	/** Platform conditions for custom SMTP (outbound SMTP blocked, …). */
	async getEmailSenderStatus(
		projectId: string
	): Promise<{ egress_blocked: boolean; notice?: string; blocked_ports?: number[]; open_port?: number }> {
		return this.fetch<{ egress_blocked: boolean; notice?: string; blocked_ports?: number[]; open_port?: number }>(
			`/platform/projects/${projectId}/email-sender/status`
		);
	}

	/** The project's auth email log, newest first. */
	async getSqlLog(projectId: string, opts: { outcome?: string; before?: number; limit?: number } = {}): Promise<SqlLogResponse> {
		const q = new URLSearchParams();
		if (opts.outcome) q.set('outcome', opts.outcome);
		if (opts.before) q.set('before', String(opts.before));
		q.set('limit', String(opts.limit ?? 100));
		return this.fetch<SqlLogResponse>(`/platform/projects/${projectId}/sql-log?${q}`);
	}

	async getEmailLog(projectId: string, limit = 100): Promise<{ entries: EmailLogEntry[]; retention_days: number }> {
		return this.fetch<{ entries: EmailLogEntry[]; retention_days: number }>(`/platform/projects/${projectId}/email-log?limit=${limit}`);
	}

	/** Get schema change history for a project. */
	async getSchemaChanges(projectId: string): Promise<SchemaChange[]> {
		return this.fetch<SchemaChange[]>(`/platform/projects/${projectId}/schema/changes`);
	}

	/** Get the RLS posture of every user-facing table in a project. */
	async getRLSAudit(projectId: string): Promise<RLSAuditResponse> {
		return this.fetch<RLSAuditResponse>(`/platform/projects/${projectId}/schema/rls-audit`);
	}

	// ---- Database methods ----

	/** Get schema introspection for a project (all tables and columns). */
	async getSchema(projectId: string): Promise<TableSchema[]> {
		return this.fetch<TableSchema[]>(`/platform/projects/${projectId}/schema`);
	}

	/** Create a new table in the project schema. */
	async createTable(
		projectId: string,
		name: string,
		columns: {
			name: string;
			type: string;
			nullable: boolean;
			default_value?: string;
			is_primary_key: boolean;
			is_unique?: boolean;
			foreign_key?: {
				column: string;
				referenced_table: string;
				referenced_column: string;
				on_delete?: string;
			};
		}[]
	): Promise<{ status: string; table: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables`, {
			method: 'POST',
			body: JSON.stringify({ name, columns })
		});
	}

	/** Drop a table from the project schema. */
	async dropTable(projectId: string, tableName: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}`, {
			method: 'DELETE'
		});
	}

	/** Toggle Row-Level Security on a table. */
	async toggleRLS(projectId: string, tableName: string, enabled: boolean): Promise<{ status: string; rls_enabled: boolean }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}/rls`, {
			method: 'POST',
			body: JSON.stringify({ enabled })
		});
	}

	/** List RLS policies for a table. */
	async listPolicies(projectId: string, tableName: string): Promise<RLSPolicy[]> {
		return this.fetch<RLSPolicy[]>(`/platform/projects/${projectId}/schema/tables/${tableName}/policies`);
	}

	/** Apply a preset RLS policy to a table (drops existing policies). */
	async applyPolicyPreset(projectId: string, tableName: string, preset: string, userIdColumn?: string): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}/policies/preset`, {
			method: 'POST',
			body: JSON.stringify({ preset, user_id_column: userIdColumn || 'user_id' })
		});
	}

	/** Create a custom RLS policy. */
	async createPolicy(projectId: string, tableName: string, data: { name: string; command: string; using?: string; with_check?: string }): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}/policies`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	/** Drop an RLS policy. */
	async dropPolicy(projectId: string, tableName: string, policyName: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}/policies/${policyName}`, {
			method: 'DELETE'
		});
	}

	/** Add a column to an existing table. */
	async addColumn(
		projectId: string,
		tableName: string,
		column: { name: string; type: string; nullable: boolean; default_value?: string }
	): Promise<{ status: string; column: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}/columns`, {
			method: 'POST',
			body: JSON.stringify(column)
		});
	}

	/** Drop a column from a table. */
	async dropColumn(projectId: string, tableName: string, columnName: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}/columns/${columnName}`, {
			method: 'DELETE'
		});
	}

	/** Rename a table. */
	async renameTable(projectId: string, tableName: string, newName: string): Promise<{ status: string; old_name: string; new_name: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}`, {
			method: 'PATCH',
			body: JSON.stringify({ new_name: newName })
		});
	}

	/** Alter a column (rename, change type, toggle nullable, set/drop default). */
	async alterColumn(
		projectId: string,
		tableName: string,
		columnName: string,
		changes: {
			new_name?: string;
			new_type?: string;
			nullable?: boolean;
			default_value?: string;
			drop_default?: boolean;
		}
	): Promise<{ status: string; column: string; changes: Record<string, any> }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${tableName}/columns/${columnName}`, {
			method: 'PATCH',
			body: JSON.stringify(changes)
		});
	}

	/** Query rows from a table with optional filtering, sorting, and pagination. */
	async queryTable(
		projectId: string,
		table: string,
		params?: {
			select?: string;
			limit?: number;
			offset?: number;
			order?: string;
			filters?: Record<string, string>;
		}
	): Promise<{ data: any[]; count: number }> {
		const searchParams = new URLSearchParams();
		if (params?.select) searchParams.set('select', params.select);
		if (params?.limit != null) searchParams.set('limit', String(params.limit));
		if (params?.offset != null) searchParams.set('offset', String(params.offset));
		if (params?.order) searchParams.set('order', params.order);
		if (params?.filters) {
			for (const [key, value] of Object.entries(params.filters)) {
				searchParams.set(key, value);
			}
		}
		const qs = searchParams.toString();
		const path = `/platform/projects/${projectId}/data/${table}${qs ? `?${qs}` : ''}`;
		return this.fetch<{ data: any[]; count: number }>(path);
	}

	/** Run an aggregate query on a table. */
	async aggregateTable(
		projectId: string,
		table: string,
		aggregate: string,
		filters?: Record<string, string>
	): Promise<{ result: any }> {
		const searchParams = new URLSearchParams();
		searchParams.set('aggregate', aggregate);
		if (filters) {
			for (const [key, value] of Object.entries(filters)) {
				searchParams.set(key, value);
			}
		}
		const qs = searchParams.toString();
		return this.fetch<{ result: any }>(`/platform/projects/${projectId}/data/${table}?${qs}`);
	}

	/** Insert a new row into a table. */
	async insertRow(
		projectId: string,
		table: string,
		data: Record<string, any>
	): Promise<any> {
		return this.fetch(`/platform/projects/${projectId}/data/${table}`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	/** Update a row by ID. */
	async updateRow(
		projectId: string,
		table: string,
		id: string,
		data: Record<string, any>
	): Promise<any> {
		return this.fetch(`/platform/projects/${projectId}/data/${table}/${id}`, {
			method: 'PATCH',
			body: JSON.stringify(data)
		});
	}

	/** Delete a row by ID. */
	async deleteRow(
		projectId: string,
		table: string,
		id: string
	): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/data/${table}/${id}`, {
			method: 'DELETE'
		});
	}

	/** Bulk delete rows by IDs (max 1000). */
	async bulkDeleteRows(
		projectId: string,
		table: string,
		ids: string[]
	): Promise<{ deleted: number }> {
		return this.fetch(`/platform/projects/${projectId}/data/${table}/bulk-delete`, {
			method: 'POST',
			body: JSON.stringify({ ids })
		});
	}

	// ---- Foreign Key methods ----

	/** Add a foreign key constraint to a column. */
	async addForeignKey(
		projectId: string,
		table: string,
		fk: { column: string; referenced_table: string; referenced_column: string; on_delete?: string }
	): Promise<{ status: string; constraint: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${table}/foreign-keys`, {
			method: 'POST',
			body: JSON.stringify(fk)
		});
	}

	/** Drop a constraint (FK or UNIQUE) from a table. */
	async dropConstraint(
		projectId: string,
		table: string,
		constraintName: string
	): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${table}/constraints/${constraintName}`, {
			method: 'DELETE'
		});
	}

	/** Add a unique constraint to a column. */
	async addUniqueConstraint(
		projectId: string,
		table: string,
		column: string
	): Promise<{ status: string; constraint: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${table}/constraints/unique`, {
			method: 'POST',
			body: JSON.stringify({ column })
		});
	}

	// ---- Index methods ----

	/** Get indexes for a table. */
	async getIndexes(
		projectId: string,
		table: string
	): Promise<IndexInfo[]> {
		return this.fetch<IndexInfo[]>(`/platform/projects/${projectId}/schema/tables/${table}/indexes`);
	}

	/** Create an index on a column. */
	async createIndex(
		projectId: string,
		table: string,
		column: string,
		unique: boolean = false
	): Promise<{ status: string; index: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${table}/indexes`, {
			method: 'POST',
			body: JSON.stringify({ column, unique })
		});
	}

	/** Drop an index. */
	async dropIndex(
		projectId: string,
		table: string,
		indexName: string
	): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${table}/indexes/${indexName}`, {
			method: 'DELETE'
		});
	}

	// ---- Trigger methods ----
	// Database-level triggers (PL/pgSQL functions invoked on row events).
	// Distinct from FunctionTrigger (edge-function webhooks).

	/** List triggers attached to a table. Schema fetch already includes
	 * triggers per table; use this only for a fresh per-table reload. */
	async getTriggers(
		projectId: string,
		table: string
	): Promise<DBTrigger[]> {
		return this.fetch<DBTrigger[]>(`/platform/projects/${projectId}/schema/tables/${table}/triggers`);
	}

	/** Create a trigger on a table. The function must already exist
	 * in the project schema and return `trigger`. */
	async createTrigger(
		projectId: string,
		table: string,
		req: {
			name: string;
			function_name: string;
			timing: 'BEFORE' | 'AFTER' | 'INSTEAD OF';
			events: ('INSERT' | 'UPDATE' | 'DELETE' | 'TRUNCATE')[];
			level: 'ROW' | 'STATEMENT';
			when_clause?: string;
		}
	): Promise<{ status: string; trigger: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${table}/triggers`, {
			method: 'POST',
			body: JSON.stringify(req)
		});
	}

	/** Drop a trigger from a table. */
	async dropTrigger(
		projectId: string,
		table: string,
		triggerName: string
	): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/schema/tables/${table}/triggers/${triggerName}`, {
			method: 'DELETE'
		});
	}

	/** List functions in the schema that return `trigger` — for the
	 * "+ New Trigger" function picker. */
	async listTriggerFunctions(projectId: string): Promise<DBFunction[]> {
		return this.fetch<DBFunction[]>(`/platform/projects/${projectId}/schema/functions/triggers`);
	}

	// ---- SQL Editor methods ----

	/** Execute a raw SQL SELECT query against the project database. */
	async executeSQL(
		projectId: string,
		sql: string,
		limit?: number
	): Promise<{
		columns: string[];
		rows: Record<string, any>[];
		row_count: number;
		execution_time_ms: number;
	}> {
		return this.fetch(`/platform/projects/${projectId}/data/sql`, {
			method: 'POST',
			body: JSON.stringify({ sql, limit: limit ?? 1000 })
		});
	}

	// ---- Storage methods ----

	/** Upload a file to project storage. */
	async uploadFile(
		projectId: string,
		file: File,
		key?: string
	): Promise<{ key: string; content_type: string; size: number }> {
		const formData = new FormData();
		formData.append('file', file);
		if (key) formData.append('key', key);

		const res = await this.rawFetch(`/platform/projects/${projectId}/storage/upload`, {
			method: 'POST',
			body: formData
		});

		return res.json();
	}

	/** Download a file from project storage. */
	async downloadFile(projectId: string, key: string): Promise<Blob> {
		// Encode each path segment individually to preserve slashes
		const encoded = key.split('/').map(encodeURIComponent).join('/');
		const res = await this.rawFetch(`/platform/projects/${projectId}/storage/${encoded}`);
		return res.blob();
	}

	/** Delete a file from project storage. */
	async deleteFile(projectId: string, key: string): Promise<void> {
		const encoded = key.split('/').map(encodeURIComponent).join('/');
		await this.fetch<void>(`/platform/projects/${projectId}/storage/${encoded}`, {
			method: 'DELETE'
		});
	}

	/** List files in project storage. */
	async listFiles(
		projectId: string,
		options?: { prefix?: string; limit?: number; cursor?: string }
	): Promise<FileListResponse> {
		const params = new URLSearchParams();
		if (options?.prefix) params.set('prefix', options.prefix);
		if (options?.limit) params.set('limit', String(options.limit));
		if (options?.cursor) params.set('cursor', options.cursor);
		const qs = params.toString();
		return this.fetch<FileListResponse>(`/platform/projects/${projectId}/storage${qs ? `?${qs}` : ''}`);
	}

	/** Generate a signed URL for a file. */
	async generateSignedUrl(
		projectId: string,
		key: string,
		operation: 'upload' | 'download',
		expiresIn?: number
	): Promise<SignedUrlResponse> {
		return this.fetch<SignedUrlResponse>(`/platform/projects/${projectId}/storage/signed-url`, {
			method: 'POST',
			body: JSON.stringify({ key, operation, expires_in: expiresIn })
		});
	}

	/** Shared storage folders (#697): which prefixes end users may read. */
	async listSharedFolders(projectId: string): Promise<SharedFolder[]> {
		return this.fetch<SharedFolder[]>(`/platform/projects/${projectId}/storage-sharing/`);
	}

	/** Share a folder with signed-in end users ('authenticated') or everyone with the public key ('public'). */
	async setSharedFolder(
		projectId: string,
		prefix: string,
		visibility: SharedFolderVisibility
	): Promise<SharedFolder> {
		return this.fetch<SharedFolder>(`/platform/projects/${projectId}/storage-sharing/`, {
			method: 'PUT',
			body: JSON.stringify({ prefix, visibility })
		});
	}

	/** Stop sharing a folder (its developer files become owner-only again). */
	async removeSharedFolder(projectId: string, prefix: string): Promise<void> {
		await this.fetch<void>(
			`/platform/projects/${projectId}/storage-sharing/?prefix=${encodeURIComponent(prefix)}`,
			{ method: 'DELETE' }
		);
	}

	// ---- End-User management methods ----

	async listEndUsers(projectId: string, params?: { search?: string; limit?: number; offset?: number }): Promise<EndUserList> {
		const searchParams = new URLSearchParams();
		if (params?.search) searchParams.set('search', params.search);
		if (params?.limit != null) searchParams.set('limit', String(params.limit));
		if (params?.offset != null) searchParams.set('offset', String(params.offset));
		const qs = searchParams.toString();
		return this.fetch<EndUserList>(`/platform/projects/${projectId}/users${qs ? `?${qs}` : ''}`);
	}

	async createEndUser(projectId: string, data: { email: string; password?: string; display_name?: string; metadata?: Record<string, any>; email_confirmed?: boolean }): Promise<EndUser> {
		return this.fetch<EndUser>(`/platform/projects/${projectId}/users`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	async updateEndUser(projectId: string, userId: string, data: { email?: string; display_name?: string; metadata?: Record<string, any>; email_confirmed?: boolean; locale?: string }): Promise<EndUser> {
		return this.fetch<EndUser>(`/platform/projects/${projectId}/users/${userId}`, {
			method: 'PATCH',
			body: JSON.stringify(data)
		});
	}

	async deleteEndUser(projectId: string, userId: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/users/${userId}`, { method: 'DELETE' });
	}

	async suspendEndUser(projectId: string, userId: string): Promise<EndUser> {
		return this.fetch<EndUser>(`/platform/projects/${projectId}/users/${userId}/suspend`, { method: 'POST' });
	}

	async unsuspendEndUser(projectId: string, userId: string): Promise<EndUser> {
		return this.fetch<EndUser>(`/platform/projects/${projectId}/users/${userId}/suspend`, { method: 'DELETE' });
	}

	async resetEndUserPassword(projectId: string, userId: string, password: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/users/${userId}/reset-password`, {
			method: 'POST',
			body: JSON.stringify({ password })
		});
	}

	/** GDPR Article 15 — export all personal data for an end-user. */
	async exportEndUserData(projectId: string, userId: string): Promise<Blob> {
		const res = await this.rawFetch(`/platform/projects/${projectId}/users/${userId}/export`);
		return res.blob();
	}

	// ---- Cron Job methods ----

	async listCronJobs(projectId: string): Promise<CronJob[]> {
		return this.fetch<CronJob[]>(`/platform/projects/${projectId}/cron`);
	}

	async createCronJob(projectId: string, data: { name: string; schedule: string; timezone?: string; action_type: string; action: string; run_as?: 'service' | 'none' }): Promise<CronJob> {
		return this.fetch<CronJob>(`/platform/projects/${projectId}/cron`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	async updateCronJob(projectId: string, jobId: string, data: Partial<CronJob>): Promise<CronJob> {
		return this.fetch<CronJob>(`/platform/projects/${projectId}/cron/${jobId}`, {
			method: 'PATCH',
			body: JSON.stringify(data)
		});
	}

	/** Dry run (#645): runs like the scheduled job (project role, run_as) and rolls back. */
	async testCronJob(projectId: string, data: { action_type: 'sql' | 'rpc'; action: string; run_as: 'service' | 'none' }): Promise<{ rows_affected: number; execution_time_ms: number; dry_run: boolean }> {
		return this.fetch(`/platform/projects/${projectId}/cron/test`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	async deleteCronJob(projectId: string, jobId: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/cron/${jobId}`, { method: 'DELETE' });
	}

	async listCronJobRuns(projectId: string, jobId: string): Promise<CronJobRun[]> {
		return this.fetch<CronJobRun[]>(`/platform/projects/${projectId}/cron/${jobId}/runs`);
	}

	// ---- Function methods ----

	async listFunctions(projectId: string): Promise<DBFunction[]> {
		return this.fetch<DBFunction[]>(`/platform/projects/${projectId}/schema/functions`);
	}

	/** A database function with its definition (#820). Pass args to pick one of several overloads. */
	async getFunction(projectId: string, name: string, args?: string): Promise<DBFunction> {
		const qs = args !== undefined ? `?args=${encodeURIComponent(args)}` : '';
		return this.fetch<DBFunction>(`/platform/projects/${projectId}/schema/functions/${encodeURIComponent(name)}${qs}`);
	}

	async createFunction(projectId: string, data: { name: string; body: string; returns?: string; language?: string }): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/schema/functions`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	async dropFunction(projectId: string, name: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/schema/functions/${name}`, { method: 'DELETE' });
	}

	// ---- Webhook methods ----

	async listWebhooks(projectId: string): Promise<Webhook[]> {
		return this.fetch<Webhook[]>(`/platform/projects/${projectId}/webhooks`);
	}

	async createWebhook(projectId: string, data: { url: string; events: string[]; description?: string }): Promise<Webhook> {
		return this.fetch<Webhook>(`/platform/projects/${projectId}/webhooks`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	async updateWebhook(projectId: string, webhookId: string, data: { url?: string; events?: string[]; enabled?: boolean; description?: string }): Promise<Webhook> {
		return this.fetch<Webhook>(`/platform/projects/${projectId}/webhooks/${webhookId}`, {
			method: 'PATCH',
			body: JSON.stringify(data)
		});
	}

	async deleteWebhook(projectId: string, webhookId: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/webhooks/${webhookId}`, { method: 'DELETE' });
	}

	async getWebhookDeliveries(projectId: string, webhookId: string): Promise<WebhookDelivery[]> {
		return this.fetch<WebhookDelivery[]>(`/platform/projects/${projectId}/webhooks/${webhookId}/deliveries`);
	}

	// ---- API Key methods ----

	async listAPIKeys(projectId: string): Promise<APIKey[]> {
		return this.fetch<APIKey[]>(`/platform/projects/${projectId}/api-keys`);
	}

	async regenerateAPIKeys(projectId: string): Promise<{ public_key: string; secret_key: string }> {
		return this.fetch(`/platform/projects/${projectId}/api-keys/regenerate`, { method: 'POST' });
	}

	/** Replace only the secret key; the public key stays. The new key is returned once. */
	async rotateSecretKey(projectId: string): Promise<{ secret_key: string }> {
		return this.fetch(`/platform/projects/${projectId}/api-keys/rotate-secret`, { method: 'POST' });
	}

	/** Get connection info for IDE integration (CLAUDE.md, .cursorrules, .env). */
	async getConnectInfo(projectId: string): Promise<ConnectInfo> {
		return this.fetch<ConnectInfo>(`/platform/projects/${projectId}/connect`);
	}

	// ---- Platform password reset (unauthenticated) ----

	/** Request a platform password reset email. */
	async platformForgotPassword(email: string): Promise<{ status: string }> {
		return this.fetchUnauthed('/platform/auth/forgot-password', {
			method: 'POST',
			body: JSON.stringify({ email })
		});
	}

	/** Reset platform password with token. */
	async platformResetPassword(token: string, password: string): Promise<{ status: string }> {
		return this.fetchUnauthed('/platform/auth/reset-password', {
			method: 'POST',
			body: JSON.stringify({ token, password })
		});
	}

	// ---- Compliance methods ----

	/** Get the full DPA compliance report for a project. */
	async getDPAReport(projectId: string): Promise<DPAReport> {
		return this.fetch<DPAReport>(`/platform/projects/${projectId}/compliance/dpa-report`);
	}

	/** Get active sub-processors for a project. */
	async getSubProcessors(projectId: string): Promise<SubProcessorInfo[]> {
		return this.fetch<SubProcessorInfo[]>(`/platform/projects/${projectId}/compliance/sub-processors`);
	}

	/** Get audit log entries for a project. */
	async getAuditLog(projectId: string, params?: {
		limit?: number;
		offset?: number;
		action?: string;
	}): Promise<AuditLogResult> {
		const qs = new URLSearchParams();
		if (params?.limit) qs.set('limit', String(params.limit));
		if (params?.offset) qs.set('offset', String(params.offset));
		if (params?.action) qs.set('action', params.action);
		const query = qs.toString() ? `?${qs}` : '';
		return this.fetch<AuditLogResult>(`/platform/projects/${projectId}/compliance/audit-log${query}`);
	}

	// ---- DSAR exports ----

	/** Request a full-tenant DSAR export. Returns the created export request row. */
	async requestTenantExport(projectId: string, format: 'json' | 'csv'): Promise<ExportRequestRow> {
		return this.fetch<ExportRequestRow>(`/platform/projects/${projectId}/compliance/export`, {
			method: 'POST',
			body: JSON.stringify({ format }),
		});
	}

	/** Request a per-user DSAR export. */
	async requestUserExport(projectId: string, userId: string, format: 'json' | 'csv'): Promise<ExportRequestRow> {
		return this.fetch<ExportRequestRow>(`/platform/projects/${projectId}/compliance/user-export`, {
			method: 'POST',
			body: JSON.stringify({ user_id: userId, format }),
		});
	}

	/** Paginated history of export requests for a project. */
	async listExports(projectId: string, limit = 20, offset = 0): Promise<{ exports: ExportRequestRow[] }> {
		const qs = new URLSearchParams({ limit: String(limit), offset: String(offset) });
		return this.fetch<{ exports: ExportRequestRow[] }>(`/platform/projects/${projectId}/compliance/exports?${qs}`);
	}

	/** Get a single export by ID. download_url is populated when status === 'completed'. */
	async getExport(projectId: string, exportId: string): Promise<ExportRequestRow> {
		return this.fetch<ExportRequestRow>(`/platform/projects/${projectId}/compliance/exports/${exportId}`);
	}

	// ---- Legal-Team retention (M2b #314 / #330) ----
	//
	// All six calls fail with HTTP 402 (Payment Required) + code
	// "legal_team_required" for projects not on the Legal-Team plan.
	// The Compliance page catches that and swaps in an upgrade card
	// rather than surfacing the raw error — same pattern DSAR uses.

	/** List active retention holds (project scope). Legal-Team only. */
	async listRetentionHolds(projectId: string): Promise<{ holds: RetentionHold[]; total: number }> {
		return this.fetch<{ holds: RetentionHold[]; total: number }>(
			`/platform/projects/${projectId}/compliance/retention-holds`,
		);
	}

	/** Place a retention hold on a row / object / whole table. Legal-Team only. */
	async placeRetentionHold(
		projectId: string,
		body: {
			target_type: RetentionTargetType;
			target_ref: unknown;
			legal_basis: string;
			expires_at: string;
		},
	): Promise<RetentionHold> {
		return this.fetch<RetentionHold>(`/platform/projects/${projectId}/compliance/retention-holds`, {
			method: 'POST',
			body: JSON.stringify(body),
		});
	}

	/** Revoke a retention hold by ID. Legal-Team only. */
	async revokeRetentionHold(projectId: string, holdId: string): Promise<void> {
		await this.fetch(`/platform/projects/${projectId}/compliance/retention-holds/${holdId}`, {
			method: 'DELETE',
		});
	}

	/** List per-prefix storage-object WORM policies. Legal-Team only. */
	async listStorageRetentionPolicies(
		projectId: string,
	): Promise<{ policies: StorageRetentionPolicy[]; total: number }> {
		return this.fetch<{ policies: StorageRetentionPolicy[]; total: number }>(
			`/platform/projects/${projectId}/compliance/storage-retention-policies`,
		);
	}

	/**
	 * Create or update a per-prefix policy. UPSERT keyed by (project, prefix).
	 * Legal-Team only; also refuses if the tenant's bucket wasn't provisioned
	 * with S3 Object Lock (tier-upgraded projects).
	 */
	async upsertStorageRetentionPolicy(
		projectId: string,
		body: {
			prefix: string;
			mode: StorageRetentionMode;
			retention_years: number;
			legal_basis: string;
		},
	): Promise<StorageRetentionPolicy> {
		return this.fetch<StorageRetentionPolicy>(
			`/platform/projects/${projectId}/compliance/storage-retention-policies`,
			{ method: 'POST', body: JSON.stringify(body) },
		);
	}

	/** Remove a policy by prefix. Legal-Team only. */
	async removeStorageRetentionPolicy(projectId: string, prefix: string): Promise<void> {
		const qs = new URLSearchParams({ prefix });
		await this.fetch(
			`/platform/projects/${projectId}/compliance/storage-retention-policies?${qs}`,
			{ method: 'DELETE' },
		);
	}

	// ---- SIEM export destinations (#353) ----
	//
	// Per-tenant webhook / syslog sinks that receive the audit_log
	// stream. All five methods return 402 + code:legal_team_required
	// for non-Legal-Team projects; the Compliance page's typed
	// APIError catch maps that to the upgrade card.
	//
	// The `test` endpoint returns 501 + code:deliverer_not_available
	// until the deliverer PRs (#354 webhook, #355 syslog) land — the
	// UI should render that as "Test (coming soon)" rather than a
	// red error.

	/** List all destinations for a project. Legal-Team only. */
	async listAuditExportDestinations(
		projectId: string,
	): Promise<{ destinations: AuditExportDestination[]; total: number }> {
		return this.fetch<{ destinations: AuditExportDestination[]; total: number }>(
			`/platform/projects/${projectId}/compliance/audit-export`,
		);
	}

	/** Create a new destination. Legal-Team only. */
	async createAuditExportDestination(
		projectId: string,
		body: {
			kind: AuditExportDestinationKind;
			endpoint: string;
			secret_ref?: string | null;
			format?: AuditExportDestinationFormat;
			enabled?: boolean;
		},
	): Promise<AuditExportDestination> {
		return this.fetch<AuditExportDestination>(
			`/platform/projects/${projectId}/compliance/audit-export`,
			{ method: 'POST', body: JSON.stringify(body) },
		);
	}

	/**
	 * Partial update. Only endpoint / secret_ref / format / enabled are
	 * mutable — kind is immutable (defines the deliverer) and
	 * last_cursor is deliverer bookkeeping (resetting would double-
	 * deliver history).
	 */
	async updateAuditExportDestination(
		projectId: string,
		destID: string,
		body: {
			endpoint?: string;
			secret_ref?: string | null;
			format?: AuditExportDestinationFormat;
			enabled?: boolean;
		},
	): Promise<AuditExportDestination> {
		return this.fetch<AuditExportDestination>(
			`/platform/projects/${projectId}/compliance/audit-export/${destID}`,
			{ method: 'PATCH', body: JSON.stringify(body) },
		);
	}

	/** Remove a destination by ID. */
	async removeAuditExportDestination(projectId: string, destID: string): Promise<void> {
		await this.fetch(
			`/platform/projects/${projectId}/compliance/audit-export/${destID}`,
			{ method: 'DELETE' },
		);
	}

	/**
	 * Fire a synthetic audit_export.test event at the destination.
	 * Returns 501 + code:deliverer_not_available until the deliverer
	 * ships — callers should catch APIError with err.status === 501
	 * and render "coming soon" rather than a hard error.
	 */
	async testAuditExportDestination(projectId: string, destID: string): Promise<void> {
		await this.fetch(
			`/platform/projects/${projectId}/compliance/audit-export/${destID}/test`,
			{ method: 'POST' },
		);
	}

	// ---- Team Members ----

	/** List members and pending invitations for a project. */
	async getMembers(projectId: string): Promise<MembersResponse> {
		return this.fetch<MembersResponse>(`/platform/projects/${projectId}/members`);
	}

	/** Invite a new member to the project. */
	async inviteMember(projectId: string, email: string, role: string): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/members/invite`, {
			method: 'POST',
			body: JSON.stringify({ email, role })
		});
	}

	/** Resend an invitation email. */
	async resendInvitation(projectId: string, email: string): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/members/resend`, {
			method: 'POST',
			body: JSON.stringify({ email })
		});
	}

	/** Remove a member from the project. */
	async removeMember(projectId: string, userId: string): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/members/${userId}`, {
			method: 'DELETE'
		});
	}

	/** Change a member's role. */
	async changeMemberRole(projectId: string, userId: string, role: string): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/members/${userId}`, {
			method: 'PATCH',
			body: JSON.stringify({ role })
		});
	}

	/** Accept a project invitation. */
	async acceptInvitation(token: string): Promise<{ status: string; project_id: string; role: string }> {
		return this.fetch('/platform/invitations/accept', {
			method: 'POST',
			body: JSON.stringify({ token })
		});
	}

	// ---- Ownership transfer (#846) ----

	/** Get the pending ownership transfer for a project, if any. */
	async getTransfer(projectId: string): Promise<{ transfer: PendingTransfer | null }> {
		return this.fetch(`/platform/projects/${projectId}/transfer`);
	}

	/**
	 * Start transferring a project to another user. `currentPassword` is
	 * sent when the server asks for re-auth (APIError code "reauth_required").
	 */
	async initiateTransfer(
		projectId: string,
		email: string,
		currentPassword?: string
	): Promise<{ status: string; email: string }> {
		return this.fetch(`/platform/projects/${projectId}/transfer`, {
			method: 'POST',
			body: JSON.stringify({ email, current_password: currentPassword })
		});
	}

	/** Cancel a pending ownership transfer. */
	async cancelTransfer(projectId: string): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/transfer`, {
			method: 'DELETE'
		});
	}

	/** Accept an ownership transfer (recipient, signed in to their own account). */
	async acceptTransfer(
		token: string
	): Promise<{
		status: string;
		project_id: string;
		billing_handover: boolean;
		paid_until?: string | null;
	}> {
		return this.fetch('/platform/transfers/accept', {
			method: 'POST',
			body: JSON.stringify({ token })
		});
	}

	// ---- Edge Functions ----

	/** List all edge functions for a project. */
	async listEdgeFunctions(projectId: string): Promise<EdgeFunction[]> {
		return this.fetch<EdgeFunction[]>(`/platform/projects/${projectId}/functions`);
	}

	/** Get a single edge function with code. */
	async getEdgeFunction(projectId: string, name: string): Promise<EdgeFunction> {
		return this.fetch<EdgeFunction>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}`);
	}

	/** Create a new edge function. */
	async createEdgeFunction(projectId: string, data: { name: string; code: string; verify_jwt?: boolean }): Promise<EdgeFunction> {
		return this.fetch<EdgeFunction>(`/platform/projects/${projectId}/functions`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	/** Update an edge function's code or settings. */
	async updateEdgeFunction(projectId: string, name: string, data: { code?: string; verify_jwt?: boolean; status?: string; env_vars?: Record<string, string> }): Promise<EdgeFunction> {
		return this.fetch<EdgeFunction>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}`, {
			method: 'PUT',
			body: JSON.stringify(data)
		});
	}

	/** Delete an edge function. */
	async deleteEdgeFunction(projectId: string, name: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}`, { method: 'DELETE' });
	}

	/** Get execution logs for an edge function. */
	async getEdgeFunctionLogs(projectId: string, name: string, limit = 50): Promise<EdgeFunctionLog[]> {
		return this.fetch<EdgeFunctionLog[]>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/logs?limit=${limit}`);
	}

	/**
	 * Console Test (#712): invoke a deployed function through the public
	 * invoke path; returns the response and this invocation's log lines.
	 */
	async testEdgeFunction(projectId: string, name: string, req: FunctionTestRequest): Promise<FunctionTestResult> {
		return this.fetch<FunctionTestResult>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/test`, {
			method: 'POST',
			body: JSON.stringify(req)
		});
	}

	/** List triggers for an edge function. */
	async listFunctionTriggers(projectId: string, name: string): Promise<FunctionTrigger[]> {
		return this.fetch<FunctionTrigger[]>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/triggers`);
	}

	/** Create a trigger for an edge function. */
	async createFunctionTrigger(projectId: string, name: string, data: { table_name: string; events: string[] }): Promise<FunctionTrigger> {
		return this.fetch<FunctionTrigger>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/triggers`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	/** Delete a trigger from an edge function. */
	async deleteFunctionTrigger(projectId: string, name: string, triggerId: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/triggers/${triggerId}`, { method: 'DELETE' });
	}

	/** List version history for an edge function. */
	async listFunctionVersions(projectId: string, name: string): Promise<EdgeFunctionVersion[]> {
		return this.fetch<EdgeFunctionVersion[]>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/versions`);
	}

	/** Rollback an edge function to a previous version. */
	async rollbackFunction(projectId: string, name: string, version: number): Promise<EdgeFunction> {
		return this.fetch<EdgeFunction>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/rollback`, {
			method: 'POST',
			body: JSON.stringify({ version })
		});
	}

	/** Get aggregated metrics for an edge function. */
	async getFunctionMetrics(projectId: string, name: string, period = '24h'): Promise<FunctionMetrics> {
		return this.fetch<FunctionMetrics>(`/platform/projects/${projectId}/functions/${encodeURIComponent(name)}/metrics?period=${period}`);
	}

	// ---- Email configuration ----

	/** Check if email sending is configured. */
	async getEmailStatus(): Promise<{ configured: boolean }> {
		return this.fetch('/platform/config/email-status');
	}

	// ---- Email template management ----

	/** List all email templates for a project, as an app user with
	 *  `locale` gets them ('' = the version for all languages). */
	async listEmailTemplates(projectId: string, locale = ''): Promise<EmailTemplate[]> {
		return this.fetch<EmailTemplate[]>(`/platform/projects/${projectId}/email-templates${localeQuery(locale)}`);
	}

	/** Update (upsert) a custom email template in `locale` ('' = all languages). */
	async updateEmailTemplate(projectId: string, type: string, data: { subject: string; body_html: string }, locale = ''): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/email-templates/${type}${localeQuery(locale)}`, {
			method: 'PUT',
			body: JSON.stringify(data)
		});
	}

	/** Delete a custom email template in `locale` ('' = all languages). */
	async deleteEmailTemplate(projectId: string, type: string, locale = ''): Promise<{ status: string }> {
		return this.fetch(`/platform/projects/${projectId}/email-templates/${type}${localeQuery(locale)}`, {
			method: 'DELETE'
		});
	}

	/** Preview a rendered email template in `locale`. */
	async previewEmailTemplate(projectId: string, type: string, data: { subject: string; body_html: string }, locale = ''): Promise<{ subject: string; body: string }> {
		return this.fetch(`/platform/projects/${projectId}/email-templates/${type}/preview${localeQuery(locale)}`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	/** Send a test email: the template an app user with `locale` gets. */
	async testEmailTemplate(projectId: string, type: string, locale = ''): Promise<{ status: string; sent_to: string }> {
		return this.fetch(`/platform/projects/${projectId}/email-templates/${type}/test${localeQuery(locale)}`, {
			method: 'POST'
		});
	}

	// ---- Vault methods ----

	/** List all vault secrets for a project (names + descriptions, no values). */
	async listVaultSecrets(projectId: string): Promise<VaultSecret[]> {
		return this.fetch<VaultSecret[]>(`/platform/projects/${projectId}/vault`);
	}

	/** Get a single decrypted vault secret by name. */
	async getVaultSecret(projectId: string, name: string): Promise<VaultSecret> {
		return this.fetch<VaultSecret>(`/platform/projects/${projectId}/vault/${encodeURIComponent(name)}`);
	}

	/** Create or update a vault secret. */
	async setVaultSecret(projectId: string, data: { name: string; value: string; description?: string }): Promise<VaultSecret> {
		return this.fetch<VaultSecret>(`/platform/projects/${projectId}/vault`, {
			method: 'POST',
			body: JSON.stringify(data)
		});
	}

	/** Update a vault secret's value and/or description. */
	async updateVaultSecret(projectId: string, name: string, data: { value?: string; description?: string }): Promise<VaultSecret> {
		return this.fetch<VaultSecret>(`/platform/projects/${projectId}/vault/${encodeURIComponent(name)}`, {
			method: 'PATCH',
			body: JSON.stringify(data)
		});
	}

	/** Delete a vault secret. */
	async deleteVaultSecret(projectId: string, name: string): Promise<void> {
		return this.fetch(`/platform/projects/${projectId}/vault/${encodeURIComponent(name)}`, { method: 'DELETE' });
	}

	// ---- Plan & Usage ----

	/** Get usage stats and limits for a project. */
	async getUsage(projectId: string): Promise<ProjectUsage> {
		return this.fetch<ProjectUsage>(`/platform/projects/${projectId}/usage`);
	}

	/** Get all available plans and their limits. */
	async getPlans(): Promise<PlanLimits[]> {
		return this.fetch<PlanLimits[]>('/platform/config/plans');
	}

	// ---- Team-tier backup + restore (M3) ----

	/** List backup snapshots for a Team-tier project. */
	async listBackups(projectId: string): Promise<{ backups: BackupSnapshot[]; total: number }> {
		return this.fetch<{ backups: BackupSnapshot[]; total: number }>(
			`/platform/projects/${projectId}/backups`
		);
	}

	/**
	 * Create an on-demand snapshot of the Team-tier project's dedicated
	 * database. Optional `tag` (≤64 printable chars) attaches a
	 * user-visible label to the snapshot for later lookup in the
	 * Backups tab ("pre-migration-v2", "before-cleanup"). Rate-limited
	 * to 5/day/project.
	 *
	 * On-demand snapshots are the intended path for "snapshot before a
	 * risky migration" — take one here, do the migration, restore from
	 * this snapshot if it goes wrong. Restoring costs one of the
	 * included monthly restores (see restoreFromSnapshot).
	 */
	async createBackup(
		projectId: string,
		opts: { tag?: string } = {}
	): Promise<BackupSnapshot> {
		const body: Record<string, string> = {};
		if (opts.tag) body.tag = opts.tag;
		return this.fetch<BackupSnapshot>(`/platform/projects/${projectId}/backups`, {
			method: 'POST',
			body: JSON.stringify(body)
		});
	}

	/**
	 * Fetch the caller's restore-quota for this project. The
	 * console renders `{used}/{included} restores used this month`
	 * on the Backups + PITR pages; when `exhausted` is true, the
	 * restore CTAs are disabled with a support-conversation upsell.
	 * Server enforces the same cap on POST /restore — this endpoint
	 * is display-only so the button state matches what the backend
	 * will accept.
	 */
	async getRestoreQuota(projectId: string): Promise<RestoreQuota> {
		return this.fetch<RestoreQuota>(`/platform/projects/${projectId}/restore-quota`);
	}

	/** Trigger a snapshot restore. Returns the restore-operation id for polling. */
	async restoreFromSnapshot(
		projectId: string,
		snapshotId: string
	): Promise<{ restore_id: string; state: string }> {
		return this.fetch(`/platform/projects/${projectId}/restore`, {
			method: 'POST',
			body: JSON.stringify({ source: 'snapshot', snapshot_id: snapshotId })
		});
	}

	// PITR-to-timestamp was removed in September 2026 alongside
	// Scaleway RDB dropping `instance clone --point-in-time` from
	// their CLI + REST API (see euroback#520). Restore surface is
	// snapshot-only now — take an on-demand snapshot before a risky
	// migration via createBackup() above, then restoreFromSnapshot()
	// if you need to roll back. Method deliberately omitted so a
	// TypeScript miscompile catches stale call sites.

	/** Poll a restore-operation for progress. */
	async getRestoreOperation(projectId: string, restoreId: string): Promise<RestoreOperation> {
		return this.fetch<RestoreOperation>(
			`/platform/projects/${projectId}/restore/${restoreId}`
		);
	}

	// ---- Team-tier direct-DATABASE_URL (M4) ----

	/**
	 * Fetch the project's dedicated-DB connection URL. `role` defaults
	 * to 'readonly'. Every fetch is audited (`team.connection.url_viewed`).
	 */
	async getConnection(
		projectId: string,
		role: 'readonly' | 'readwrite' = 'readonly'
	): Promise<ConnectionInfo> {
		return this.fetch<ConnectionInfo>(
			`/platform/projects/${projectId}/connection?role=${role}`
		);
	}

	/** Rotate the read-write password. Invalidates the old URL immediately. */
	async rotateConnection(projectId: string): Promise<ConnectionInfo> {
		return this.fetch<ConnectionInfo>(
			`/platform/projects/${projectId}/connection/rotate`,
			{ method: 'POST' }
		);
	}

	/**
	 * State of the project's dedicated Postgres — polled every ~5s
	 * while provisioning is in flight so the console can show a live
	 * "provisioning" or "failed" banner instead of the raw 409
	 * getConnection returns for non-active states.
	 *
	 * state=""     — no project_databases row exists (rare: enqueue failed at CreateProject time)
	 * state="provisioning" — Scaleway instance spinning up (2-5 min typical)
	 * state="active"       — ready; getConnection returns the URL
	 * state="restoring"    — mid PITR restore (M3 backups)
	 * state="failed"       — provider rejected or polling timed out
	 * state="deleting"/"deleted" — teardown in flight
	 */
	async getConnectionState(projectId: string): Promise<ConnectionState> {
		return this.fetch<ConnectionState>(
			`/platform/projects/${projectId}/connection/state`
		);
	}

	/**
	 * Re-enqueue the ProvisionTeamDatabaseWorker for a project whose
	 * dedicated DB is in state='failed' or missing entirely. Refuses
	 * (409) if a live row exists — the server-side guard stops a
	 * double-click from creating two Scaleway instances.
	 */
	async retryProvisionConnection(projectId: string): Promise<void> {
		await this.fetch(
			`/platform/projects/${projectId}/connection/retry-provision`,
			{ method: 'POST' }
		);
	}

	// ---- Superadmin ----

	/** List every project across every tenant. Superadmin only. */
	async adminSqlLog(opts: { outcome?: string; before?: number; limit?: number } = {}): Promise<SqlLogResponse> {
		const q = new URLSearchParams();
		if (opts.outcome) q.set('outcome', opts.outcome);
		if (opts.before) q.set('before', String(opts.before));
		q.set('limit', String(opts.limit ?? 100));
		return this.fetch<SqlLogResponse>(`/platform/admin/sql-log?${q}`);
	}

	/** Support tickets and contact / Team-beta requests, in full. Superadmin only. */
	async adminInbox(status: 'open' | 'resolved' | 'all' = 'open'): Promise<{ items: InboxItem[]; open: number; limit: number }> {
		return this.fetch<{ items: InboxItem[]; open: number; limit: number }>(`/platform/admin/inbox?status=${status}`);
	}

	async adminResolveInboxItem(kind: InboxItem['kind'], id: string, note: string): Promise<{ resolved_at: string }> {
		return this.fetch<{ resolved_at: string }>(
			`/platform/admin/inbox/${kind}/${encodeURIComponent(id)}/resolve`,
			{ method: 'POST', body: JSON.stringify({ note }) }
		);
	}

	async adminReopenInboxItem(kind: InboxItem['kind'], id: string): Promise<void> {
		await this.fetch(`/platform/admin/inbox/${kind}/${encodeURIComponent(id)}/resolve`, { method: 'DELETE' });
	}

	async adminListAllProjects(): Promise<{ projects: AdminProject[]; total: number }> {
		return this.fetch<{ projects: AdminProject[]; total: number }>('/platform/admin/projects');
	}

	/** Suspend a project (superadmin): it stops serving until unsuspended. */
	async adminSuspendProject(projectId: string, reason?: string): Promise<{ id: string; status: string }> {
		return this.fetch(`/platform/admin/projects/${encodeURIComponent(projectId)}/suspend`, {
			method: 'POST',
			body: JSON.stringify({ reason: reason ?? '' }),
		});
	}

	/** Extend a project's Team beta by 14 days (superadmin); reactivates it if the beta end had suspended it. */
	async adminExtendTeamBeta(projectId: string): Promise<{ id: string; status: string; beta_ends_at: string; reactivated: boolean }> {
		return this.fetch(`/platform/admin/projects/${encodeURIComponent(projectId)}/beta-extend`, { method: 'POST' });
	}

	async adminUnsuspendProject(projectId: string): Promise<{ id: string; status: string }> {
		return this.fetch(`/platform/admin/projects/${encodeURIComponent(projectId)}/suspend`, { method: 'DELETE' });
	}

	/** List all platform_allowlist entries. Superadmin only. */
	async adminListAllowlist(): Promise<{ entries: AllowlistEntry[]; total: number }> {
		return this.fetch<{ entries: AllowlistEntry[]; total: number }>('/platform/admin/allowlist');
	}

	/** Add an email to the platform allowlist. Superadmin only. */
	async adminAddAllowlist(email: string, note?: string): Promise<{ status: string; email: string }> {
		return this.fetch('/platform/admin/allowlist', {
			method: 'POST',
			body: JSON.stringify({ email, note: note ?? '' })
		});
	}

	/** Remove an email from the platform allowlist. Superadmin only. */
	async adminRemoveAllowlist(email: string): Promise<void> {
		return this.fetch(`/platform/admin/allowlist/${encodeURIComponent(email)}`, {
			method: 'DELETE'
		});
	}

	/** One page of blocked signup domains, newest first; `q` filters by a
	 * substring of the domain. `total` counts the matching rows. Superadmin only. */
	async adminListBlockedDomains(
		opts: { q?: string; limit?: number; offset?: number } = {}
	): Promise<{
		entries: BlockedDomainEntry[];
		total: number;
		limit: number;
		offset: number;
		sync: BlockedDomainSyncStatus;
	}> {
		const params = new URLSearchParams();
		if (opts.q) params.set('q', opts.q);
		if (opts.limit) params.set('limit', String(opts.limit));
		if (opts.offset) params.set('offset', String(opts.offset));
		const qs = params.toString();
		return this.fetch(`/platform/admin/blocked-domains${qs ? `?${qs}` : ''}`);
	}

	/** Add a domain to the signup blocklist. Superadmin only. */
	async adminAddBlockedDomain(domain: string, reason?: string): Promise<{ status: string; domain: string }> {
		return this.fetch('/platform/admin/blocked-domains', {
			method: 'POST',
			body: JSON.stringify({ domain, reason: reason ?? '' })
		});
	}

	/** Remove a domain from the signup blocklist. Superadmin only. */
	async adminRemoveBlockedDomain(domain: string): Promise<void> {
		return this.fetch(`/platform/admin/blocked-domains/${encodeURIComponent(domain)}`, {
			method: 'DELETE'
		});
	}

	// ---- Signup-users dashboard (public-beta launch) ----

	/** List every platform_user with derived plan / MRR / project
	 *  count. Superadmin only. Read-only v1; per-row beta toggles
	 *  reuse the adminGrant/RevokeTeamBeta + LegalTeamBeta methods
	 *  below. */
	async adminListSignupUsers(): Promise<{ users: SignupUserEntry[]; total: number }> {
		return this.fetch<{ users: SignupUserEntry[]; total: number }>('/platform/admin/signup-users');
	}

	/** Delete a platform user + every project they own (including
	 *  Scaleway teardown for Team-tier dedicated instances).
	 *  Superadmin only. Refuses self-delete and refuses to delete
	 *  another superadmin. Response includes projects_deleted count. */
	async adminDeleteUser(
		userId: string,
	): Promise<{ deleted: boolean; email: string; projects_deleted: number }> {
		return this.fetch<{ deleted: boolean; email: string; projects_deleted: number }>(
			`/platform/admin/users/${encodeURIComponent(userId)}`,
			{ method: 'DELETE' },
		);
	}

	// ---- Contact-form triage (marketing-site widget) ----

	/** List contact form submissions. state='unresolved' (default) or
	 *  'all'. Newest-first, capped at 500 rows server-side (see the
	 *  handler's slog.Warn when it approaches the cap). Superadmin only. */
	async adminListContactRequests(
		state: 'unresolved' | 'all' = 'unresolved',
	): Promise<{ requests: ContactRequestEntry[]; total: number; state: string }> {
		const qs = state === 'all' ? '?state=all' : '';
		return this.fetch<{ requests: ContactRequestEntry[]; total: number; state: string }>(
			`/platform/admin/contact-requests${qs}`,
		);
	}

	/** Mark a contact request as handled. Optional short note (≤500
	 *  chars) captured for triage history. Idempotent — a second call
	 *  updates the note and bumps resolved_at to now(). Superadmin only. */
	async adminResolveContactRequest(
		id: string,
		note?: string,
	): Promise<{ id: string; resolved_at: string }> {
		return this.fetch<{ id: string; resolved_at: string }>(
			`/platform/admin/contact-requests/${id}/resolve`,
			{ method: 'POST', body: JSON.stringify({ note: note ?? '' }) },
		);
	}

	// ---- Team-tier closed-beta (Team-tier M2, issue #308) ----

	/** List every platform_user with team_beta_access = true. Superadmin only. */
	async adminListTeamBetaUsers(): Promise<{ entries: TeamBetaEntry[]; total: number }> {
		return this.fetch<{ entries: TeamBetaEntry[]; total: number }>('/platform/admin/team-beta');
	}

	/** Grant Team-tier closed-beta access to a user. Superadmin only. */
	async adminGrantTeamBeta(userId: string): Promise<void> {
		return this.fetch(`/platform/admin/team-beta/${encodeURIComponent(userId)}`, {
			method: 'POST'
		});
	}

	// ---- Free/Pro → Team tier upgrade admin (team-tier/upgrade series) ----

	async adminListUpgrades(): Promise<{ upgrades: UpgradeRecord[] }> {
		return this.fetch<{ upgrades: UpgradeRecord[] }>('/platform/admin/upgrades');
	}

	async adminGetUpgrade(id: string): Promise<UpgradeRecord> {
		return this.fetch<UpgradeRecord>(
			`/platform/admin/upgrades/${encodeURIComponent(id)}`
		);
	}

	async adminRequestUpgrade(
		projectId: string,
		toPlan: 'team' | 'legal_team'
	): Promise<{ id: string; state: string }> {
		return this.fetch<{ id: string; state: string }>('/platform/admin/upgrades', {
			method: 'POST',
			body: JSON.stringify({ project_id: projectId, to_plan: toPlan })
		});
	}

	async adminAbortUpgrade(id: string): Promise<void> {
		return this.fetch(`/platform/admin/upgrades/${encodeURIComponent(id)}/abort`, {
			method: 'POST'
		});
	}

	async adminConfirmUpgrade(id: string): Promise<void> {
		return this.fetch(`/platform/admin/upgrades/${encodeURIComponent(id)}/confirm`, {
			method: 'POST'
		});
	}

	/** Revoke Team-tier closed-beta access. Revocation is prospective —
	 * existing Team projects the user created keep running. Superadmin only. */
	async adminRevokeTeamBeta(userId: string): Promise<void> {
		return this.fetch(`/platform/admin/team-beta/${encodeURIComponent(userId)}`, {
			method: 'DELETE'
		});
	}

	// ---- Legal-Team-tier closed-beta (M2b) ----
	//
	// Wraps the /admin/legal-team-beta endpoints that already exist on
	// the backend. Mirrors the Team-beta trio above shape-for-shape.

	async adminGrantLegalTeamBeta(userId: string): Promise<void> {
		return this.fetch(`/platform/admin/legal-team-beta/${encodeURIComponent(userId)}`, {
			method: 'POST'
		});
	}

	async adminRevokeLegalTeamBeta(userId: string): Promise<void> {
		return this.fetch(`/platform/admin/legal-team-beta/${encodeURIComponent(userId)}`, {
			method: 'DELETE'
		});
	}

	// ---- Pro+ allowlist (PRO_PLUS_CHECKOUT_ENABLED=allowlist) ----

	async adminGrantProPlusAccess(userId: string): Promise<void> {
		return this.fetch(`/platform/admin/pro-plus-access/${encodeURIComponent(userId)}`, {
			method: 'POST'
		});
	}

	async adminRevokeProPlusAccess(userId: string): Promise<void> {
		return this.fetch(`/platform/admin/pro-plus-access/${encodeURIComponent(userId)}`, {
			method: 'DELETE'
		});
	}

	/**
	 * Send an HTML email to one or more recipients. Server validates each
	 * address is either on public.platform_allowlist OR has a
	 * public.platform_users account (widened from the original
	 * allowlist-only rule in the broadcast feature). BCC on >1 recipient.
	 * Superadmin only.
	 *
	 * URL retained (`/allowlist/email`) for backwards-compat; the server
	 * handler was renamed internally but the wire path is stable.
	 */
	async adminSendAllowlistEmail(
		emails: string[],
		subject: string,
		bodyHtml: string
	): Promise<{
		/** Sending runs in the background; the outcome goes to the audit log. */
		status: 'queued';
		recipients: number;
		/** Left out: bounced, reserved, unverified or opted out. */
		skipped?: number;
	}> {
		return this.fetch('/platform/admin/allowlist/email', {
			method: 'POST',
			body: JSON.stringify({ emails, subject, body_html: bodyHtml })
		});
	}

	/**
	 * Deduped union of platform_allowlist ∪ platform_users. Each entry is
	 * annotated with `on_allowlist` / `has_account` / `signed_up_at` so
	 * the Compose Broadcast modal can render a preview count without
	 * client-side merging. Superadmin only.
	 */
	async adminGetBroadcastAudience(): Promise<{
		recipients: BroadcastRecipient[];
		total: number;
		total_allowlist_only: number;
		total_users_only: number;
		total_both: number;
	}> {
		return this.fetch('/platform/admin/broadcast/audience');
	}

	/** Number of accounts a service notice reaches (every verified,
	 *  active account, whatever its mail preferences). Superadmin only. */
	async adminGetServiceNoticeAudience(): Promise<{ recipients: number }> {
		return this.fetch('/platform/admin/service-notice/audience');
	}

	/** Send a service notice (e.g. a change to the Terms) to every
	 *  verified, active account. expectedRecipients is the count the
	 *  operator confirmed; a different live count answers 409. */
	async adminSendServiceNotice(
		subject: string,
		bodyHtml: string,
		expectedRecipients: number
	): Promise<{ status: 'queued'; recipients: number; already_sent?: number }> {
		return this.fetch('/platform/admin/service-notice', {
			method: 'POST',
			body: JSON.stringify({ subject, body_html: bodyHtml, expected_recipients: expectedRecipients })
		});
	}

	/** Get request logs for a project. */
	async getLogs(
		projectId: string,
		params?: {
			limit?: number;
			offset?: number;
			method?: string;
			status_min?: number;
			status_max?: number;
			path?: string;
			from?: string;
			to?: string;
		}
	): Promise<LogsResponse> {
		const searchParams = new URLSearchParams();
		if (params?.limit != null) searchParams.set('limit', String(params.limit));
		if (params?.offset != null) searchParams.set('offset', String(params.offset));
		if (params?.method) searchParams.set('method', params.method);
		if (params?.status_min != null) searchParams.set('status_min', String(params.status_min));
		if (params?.status_max != null) searchParams.set('status_max', String(params.status_max));
		if (params?.path) searchParams.set('path', params.path);
		if (params?.from) searchParams.set('from', params.from);
		if (params?.to) searchParams.set('to', params.to);
		const qs = searchParams.toString();
		return this.fetch<LogsResponse>(`/platform/projects/${projectId}/logs${qs ? `?${qs}` : ''}`);
	}

	// ---- Organizations & SSO (Team-tier) ----

	/**
	 * Kick off an SSO login flow. Given the user's work email, the
	 * backend resolves the matching org (via org_members email match),
	 * signs a short-lived `state` JWT, and returns the IdP's
	 * authorization URL. The console then redirects the browser to
	 * that URL; the IdP posts back to `/platform/auth/sso/callback`,
	 * which redirects to the console with the access_token in the
	 * URL fragment. This endpoint does NOT require an existing
	 * platform session.
	 */
	/** orgId (optional): sign in to that org when the email is an SSO member of it (#710). */
	async initSSO(email: string, orgId?: string): Promise<{ authorization_url: string }> {
		return this.fetch<{ authorization_url: string }>('/platform/auth/sso/init', {
			method: 'POST',
			body: JSON.stringify(orgId ? { email, org_id: orgId } : { email })
		});
	}

	/** List orgs the caller is a member of. */
	async listOrgs(): Promise<{ orgs: OrgWithMembership[]; total: number }> {
		return this.fetch<{ orgs: OrgWithMembership[]; total: number }>('/platform/orgs');
	}

	/** Create a new org. The caller becomes its first admin. */
	async createOrg(name: string): Promise<Org> {
		return this.fetch<Org>('/platform/orgs', {
			method: 'POST',
			body: JSON.stringify({ name })
		});
	}

	/** Get org detail — org meta, caller's role, members, SSO
	 *  config (public shape, secret never returned). */
	async getOrg(orgId: string): Promise<OrgDetail> {
		return this.fetch<OrgDetail>(`/platform/orgs/${orgId}`);
	}

	/** Configure OIDC SSO for an org (admin-only). Provider is
	 * currently a free-form label ("google", "okta", …). The
	 * client_secret is sealed server-side with AES-256-GCM and
	 * never returned in any read. */
	async updateOrgSSO(orgId: string, config: {
		provider: string;
		issuer: string;
		client_id: string;
		client_secret: string;
		redirect_url: string;
	}): Promise<{ status: string }> {
		return this.fetch(`/platform/orgs/${orgId}/sso`, {
			method: 'PATCH',
			body: JSON.stringify(config)
		});
	}

	/** Toggle whether members must sign in via this org's SSO to
	 * access it (admin-only). Server refuses value=true when the org
	 * has no OIDC config configured — the console guard mirrors that
	 * (disables the toggle) but the server is authoritative. */
	async setOrgSSORequired(orgId: string, value: boolean): Promise<{ sso_required: boolean }> {
		return this.fetch(`/platform/orgs/${orgId}/sso-required`, {
			method: 'PATCH',
			body: JSON.stringify({ sso_required: value })
		});
	}

	/** Invite a user to the org by email (admin-only). Role
	 * defaults to "member" if omitted. Creates a pending invitation:
	 * the user becomes a member only when they accept it. */
	async inviteOrgMember(orgId: string, email: string, role: 'admin' | 'member' = 'member'): Promise<{ status: 'pending'; invitation: OrgInvitation }> {
		return this.fetch(`/platform/orgs/${orgId}/members`, {
			method: 'POST',
			body: JSON.stringify({ email, role })
		});
	}

	/** Withdraw a pending invitation (org admin). */
	async revokeOrgInvitation(orgId: string, invitationId: string): Promise<void> {
		await this.fetch(`/platform/orgs/${orgId}/invitations/${invitationId}`, { method: 'DELETE' });
	}

	/** The caller's own pending org invitations. */
	async listMyOrgInvitations(): Promise<{ invitations: OrgInvitation[] }> {
		return this.fetch('/platform/orgs/invitations');
	}

	/** Accept one of the caller's own org invitations. */
	async acceptOrgInvitation(invitationId: string): Promise<{ status: string }> {
		return this.fetch(`/platform/orgs/invitations/${invitationId}/accept`, { method: 'POST' });
	}

	/** Decline one of the caller's own org invitations. */
	async declineOrgInvitation(invitationId: string): Promise<void> {
		await this.fetch(`/platform/orgs/invitations/${invitationId}/decline`, { method: 'POST' });
	}

	/** Remove a member from the org (admin-only). Cannot remove
	 * the last admin. */
	async removeOrgMember(orgId: string, userId: string): Promise<{ status: string }> {
		return this.fetch(`/platform/orgs/${orgId}/members/${userId}`, {
			method: 'DELETE'
		});
	}

	// ---- Team-tier priority support ----

	/**
	 * File a Team-tier priority-support ticket. Backend gates on
	 * team_beta_access and rate-limits per user + per IP. Fires a
	 * Discord webhook to the ops channel (see gateway env chain
	 * DISCORD_SUPPORT_WEBHOOK → DISCORD_ALERTS_WEBHOOK →
	 * DISCORD_SIGNUPS_WEBHOOK) so ops sees new tickets in real time.
	 */
	async submitSupportRequest(body: {
		subject: string;
		message: string;
		category?: 'question' | 'bug' | 'billing' | 'feature' | 'other';
		priority?: 'normal' | 'urgent';
		org_id?: string | null;
		project_id?: string | null;
		// 'signed_documents': open to members of any project with its own
		// database (Pro+ included); other tickets are Team-only.
		kind?: 'signed_documents';
	}): Promise<{ id: string; status: string }> {
		return this.fetch<{ id: string; status: string }>('/platform/support/request', {
			method: 'POST',
			body: JSON.stringify(body),
		});
	}

	/**
	 * Request Team-tier beta access. Sends a one-line description of
	 * the caller's use case; the backend writes it to contact_requests
	 * (source='team_beta_request') and fires a Discord ping so ops
	 * sees the ask in real time. Email + user_id come from the JWT
	 * server-side, so the client only supplies the message.
	 * Rate limit: 1/hour per user.
	 */
	async requestTeamBetaAccess(message: string): Promise<{ id: string; status: string }> {
		return this.fetch<{ id: string; status: string }>('/platform/team-beta-request/', {
			method: 'POST',
			body: JSON.stringify({ message }),
		});
	}
}

/** /login that brings the user back to the current page after signing in
 * (an expired session, an invitation link). The login page only follows
 * same-origin paths. */
export function loginURLReturningHere(): string {
	if (typeof window === 'undefined') return '/login';
	// Keep the hash too (e.g. /account#mail from an email), so sign-in
	// lands on the same section; the login page allows same-site paths only.
	const back = window.location.pathname + window.location.search + window.location.hash;
	return back === '/' ? '/login' : '/login?redirect=' + encodeURIComponent(back);
}

export interface Org {
	id: string;
	name: string;
	primary_email_domain: string | null;
	oidc_configured: boolean;
	/**
	 * When true, sessions from password login are refused at every
	 * org-owned access site — the caller must sign in via this org's
	 * OIDC IdP to see it. Toggled via {@link Api.setOrgSSORequired}
	 * on the org-detail page. See migration 000121 for the server-side
	 * contract.
	 */
	sso_required: boolean;
	created_by_id: string | null;
	created_at: string;
	updated_at: string;
}

export interface OrgWithMembership extends Org {
	role: 'admin' | 'member';
	member_since: string;
}

export interface OrgMember {
	id: string;
	platform_user_id: string;
	email: string;
	role: 'admin' | 'member';
	invited_via: 'manual' | 'sso';
	created_at: string;
}

export interface OIDCConfigPublic {
	provider: string;
	issuer: string;
	client_id: string;
	redirect_url: string;
	client_secret_set: boolean;
}

export interface OrgInvitation {
	id: string;
	org_id: string;
	org_name?: string;
	platform_user_id: string;
	email: string;
	role: 'admin' | 'member';
	invited_by_email?: string;
	created_at: string;
}

export interface OrgDetail {
	org: Org;
	role: 'admin' | 'member';
	members: OrgMember[];
	/** Admins only: invitations not yet accepted (not members). */
	pending_invitations?: OrgInvitation[];
	sso: OIDCConfigPublic | null;
}

export interface VaultSecret {
	id: string;
	name: string;
	value?: string;
	description: string;
	created_at: string;
	updated_at: string;
}

export interface PlanLimits {
	plan: string;
	db_size_mb: number;
	storage_mb: number;
	bandwidth_mb: number;
	mau_limit: number;
	rate_limit_rps: number;
	ws_connections: number;
	upload_size_mb: number;
	webhook_limit: number;
	project_limit: number;
	log_retention_days: number;
	custom_templates: boolean;
	edge_function_limit: number;
	/** Soft-gate (#251 / umbrella #248): when false, the console
	 * hides the Compliance → Data Export tab content and shows an
	 * upgrade card. The underlying API endpoints stay callable —
	 * this is purely a console-render gate. Free = false, Pro = true. */
	dsar_console_ui: boolean;
	/** Phase B binary Pro-only gates (migration 000075). All three
	 * default to false on Free, true on Pro. Enforcement lands in
	 * `internal/plans/enforcement.go`. */
	custom_domain: boolean;
	byo_smtp: boolean;
	quota_alerts: boolean;
}

export interface ProjectUsage {
	usage: {
		database_size_mb: number;
		storage_size_mb: number;
		mau_count: number;
		webhook_count: number;
		project_count: number;
		edge_function_count: number;
		// The project's own database couldn't be reached (e.g. still
		// being set up): database size, storage and MAU weren't measured.
		tenant_unavailable?: boolean;
	};
	limits: PlanLimits;
}

export interface RLSPolicy {
	name: string;
	command: string;
	permissive: boolean;
	qual: string;
	with_check: string;
}

export interface EmailTemplate {
	template_type: string;
	subject: string;
	body_html: string;
	is_custom: boolean;
	/** Where subject / body_html come from for the language asked for:
	 *  a custom version in that language, the custom version for all
	 *  languages, or the built-in template in that language. */
	source: 'language' | 'all_languages' | 'default';
	/** The language described ('' = all languages). */
	locale: string;
	/** Languages with a custom version of their own. */
	custom_locales: string[];
	/** Whether a custom version for all languages exists. */
	has_all_languages: boolean;
}

export interface EndUser {
	id: string;
	email: string | null;
	phone?: string | null;
	display_name: string | null;
	providers: string[];
	metadata: Record<string, any>;
	banned_at: string | null;
	last_sign_in_at: string | null;
	/** null while the email is unconfirmed (#806); absent from older gateways */
	email_confirmed_at?: string | null;
	created_at: string;
	/** Stored language for auth emails ("de", …); null when none is stored. */
	locale?: string | null;
}

export interface EndUserList {
	users: EndUser[];
	total: number;
}

export interface DBFunction {
	name: string;
	language: string;
	return_type: string;
	/** identity arguments, e.g. "team_id uuid" (#820); absent from older gateways */
	arguments?: string;
	security?: 'invoker' | 'definer';
	/** full CREATE OR REPLACE FUNCTION statement — only from getFunction */
	definition?: string;
	/** a platform RLS helper (auth_uid / auth_role / auth_email): read-only — only from getFunction */
	platform?: boolean;
}

export interface CronJobRun {
	id: string;
	job_id: string;
	project_id: string;
	started_at: string;
	finished_at: string | null;
	duration_ms: number | null;
	status: string;
	result: string | null;
	error: string | null;
}

export interface CronJob {
	id: string;
	project_id: string;
	name: string;
	schedule: string;
	/** IANA timezone the schedule is read in; 'UTC' unless set. */
	timezone: string;
	action_type: string;
	action: string;
	enabled: boolean;
	/** RLS identity for sql / rpc jobs (#643): 'service' makes is_service_role() true, so policies that allow the service role apply (project's own tables only). */
	run_as: 'service' | 'none';
	last_run_at: string | null;
	last_error: string | null;
	run_count: number;
	created_at: string;
	updated_at: string;
}

export interface Webhook {
	id: string;
	project_id: string;
	url: string;
	events: string[];
	secret?: string;
	enabled: boolean;
	description: string;
	created_at: string;
}

export interface WebhookDelivery {
	id: string;
	webhook_id: string;
	event: string;
	payload: any;
	status_code: number | null;
	response: string | null;
	attempts: number;
	success: boolean;
	created_at: string;
}

export interface APIKey {
	id: string;
	key_prefix: string;
	type: string;
	created_at: string;
	last_used_at: string | null;
	/** Full public key (public keys only; absent for keys created before
	 *  migration 000132 until they're next used). Secret keys never. */
	public_key?: string;
}

export interface ConnectInfo {
	project_id: string;
	project_name: string;
	slug: string;
	api_url: string;
	region: string;
	plan: string;
	mcp_url: string;
	tables: { name: string; columns: { name: string; data_type: string; nullable: boolean }[] }[];
	claude_md: string;
	codex_md: string;
	cursor_rules: string;
	env_template: string;
	mcp_config: Record<string, string>;
	sample_code: Record<string, string>;
}

export interface SchemaChange {
	id: string;
	project_id: string;
	action: string;
	table_name: string;
	column_name: string | null;
	detail: any;
	sql_text: string | null;
	/** Null for legacy backfill rows whose synthesised timestamps were
	 *  swept by migration 000054 (#120 follow-up). Renders as
	 *  "existed before tracking". */
	created_at: string | null;
}

export interface RLSAuditEntry {
	table_name: string;
	rls_enabled: boolean;
	/** FORCE ROW LEVEL SECURITY: the table's owner is subject to the policies too. */
	force_rls: boolean;
	policy_count: number;
	severity: 'ok' | 'warning' | 'critical';
	message: string;
	/** Estimated nested row-level-security checks when reading the table
	 *  (Docs > Row-level security > Nested policies). */
	nested_checks: number;
	/** high: above half the limit; over: above it; paused: the platform
	 *  paused the table's policies (nested_checks is the estimate they had);
	 *  unknown: not available. */
	nested_checks_level: 'ok' | 'high' | 'over' | 'paused' | 'unknown';
}

/** A view or partitioned table above half the nested-check limit. */
export interface RLSNestedObject {
	name: string;
	kind: 'view' | 'table';
	nested_checks: number;
	nested_checks_level: 'high' | 'over';
}

export interface RLSAuditResponse {
	entries: RLSAuditEntry[];
	warning_count: number;
	critical_count: number;
	/** The limit on nested checks per table (500). */
	nested_check_limit: number;
	/** true on the shared database (changes above the limit are refused);
	 *  false on a database of the project's own (a warning only). */
	nested_check_enforced: boolean;
	nested_check_high_count: number;
	nested_check_over_count: number;
	nested_objects: RLSNestedObject[];
}

export interface RequestLog {
	id: string;
	project_id: string;
	method: string;
	path: string;
	status_code: number;
	latency_ms: number;
	ip_address: string;
	user_agent: string;
	created_at: string;
}

export interface LogStats {
	total_requests: number;
	error_count: number;
	avg_latency_ms: number;
	p95_latency_ms: number;
}

export interface LogsResponse {
	logs: RequestLog[];
	total: number;
	stats: LogStats;
}

export interface SubProcessorInfo {
	id: string;
	name: string;
	legal_entity: string;
	country: string;
	country_code: string;
	jurisdiction: string;
	service: string;
	purpose: string;
	data_categories: string[];
	data_subjects: string;
	transfer_mechanism: string;
	security_certs: string[];
	dpa_url?: string;
	privacy_url?: string;
	cloud_act_risk: boolean;
	added_at: string;
}

export interface ProcessingActivity {
	activity: string;
	legal_basis: string;
	data_categories: string[];
	retention: string;
}

export interface DPAReport {
	generated_at: string;
	version: string;
	eurobase_entity: {
		name: string;
		country: string;
		dpo_email: string;
	};
	customer: {
		project_name: string;
		project_slug: string;
		plan: string;
	};
	sub_processors: SubProcessorInfo[];
	data_flow: {
		storage_location: string;
		encryption_at_rest: boolean;
		encryption_in_transit: boolean;
		cross_border_transfers: boolean;
		cross_border_details?: string;
	};
	processing_activities: ProcessingActivity[];
	summary: {
		total_sub_processors: number;
		eu_only: boolean;
		cloud_act_exposure: boolean;
		cloud_act_details?: string;
	};
}

export interface ProjectMember {
	id: string;
	project_id: string;
	user_id: string;
	email: string;
	role: 'owner' | 'admin' | 'developer' | 'viewer';
	created_at: string;
}

export interface ProjectInvitation {
	id: string;
	project_id: string;
	email: string;
	role: 'admin' | 'developer' | 'viewer';
	invited_by: string;
	sent_at: string;
	expires_at: string;
	accepted_at: string | null;
	created_at: string;
}

export interface MembersResponse {
	members: ProjectMember[];
	invitations: ProjectInvitation[];
}

export interface PendingTransfer {
	email: string;
	sent_at: string;
	expires_at: string;
}

export interface AuditLogEntry {
	id: string;
	project_id: string | null;
	actor_id: string | null;
	actor_email: string;
	action: string;
	target_type: string | null;
	target_id: string | null;
	metadata: Record<string, unknown>;
	ip_address: string | null;
	created_at: string;
}

export interface AuditLogResult {
	entries: AuditLogEntry[];
	total: number;
}

/** DSAR export request row, returned by requestTenantExport / requestUserExport /
 * listExports / getExport. Mirrors compliance.ExportRequest on the Go side. */
export interface ExportRequestRow {
	id: string;
	project_id: string;
	user_id?: string | null;
	status: 'pending' | 'running' | 'completed' | 'failed';
	format: 'json' | 'csv';
	s3_key?: string | null;
	file_size?: number | null;
	error?: string | null;
	requested_by: string;
	requested_by_type: 'platform' | 'enduser';
	download_url?: string;
	/** #654: false when the archive is missing something (see warnings); null for exports made before this was recorded. */
	complete?: boolean | null;
	warnings?: string[];
	started_at?: string | null;
	completed_at?: string | null;
	expires_at?: string | null;
	created_at: string;
}

// ---- Legal-Team retention (M2b) ----

export type RetentionTargetType = 'row' | 'object' | 'table';

export interface RetentionHold {
	id: string;
	project_id: string;
	target_type: RetentionTargetType;
	target_ref: unknown; // JSONB — schema depends on target_type
	legal_basis: string;
	expires_at: string;
	created_by?: string | null;
	created_at: string;
}

export type StorageRetentionMode = 'compliance' | 'governance';

export interface StorageRetentionPolicy {
	id: string;
	project_id: string;
	prefix: string;
	mode: StorageRetentionMode;
	retention_years: number;
	legal_basis: string;
	created_by?: string | null;
	created_at: string;
	updated_at: string;
}

// ---- SIEM export destinations (#353) ----

export type AuditExportDestinationKind = 'webhook' | 'syslog';
export type AuditExportDestinationFormat = 'json' | 'cef';

export interface AuditExportDestination {
	id: string;
	project_id: string;
	kind: AuditExportDestinationKind;
	/**
	 * For `webhook`: full https URL (http rejected by the API — audit
	 * traffic must not travel unencrypted). For `syslog`: host:port
	 * (TLS-only at delivery time). Backend also rejects internal
	 * targets (loopback, RFC1918, link-local incl. 169.254.169.254,
	 * ULA, localhost) — SSRF prevention. See internal/compliance/
	 * audit_destinations.go for the full policy.
	 */
	endpoint: string;
	/**
	 * Name of a vault key that holds the HMAC signing secret (webhook)
	 * or TLS client cert (syslog). Null → deliverer OMITS the
	 * signature header entirely; UI should label the destination
	 * "unauthenticated" so the operator makes the trust choice
	 * knowingly.
	 */
	secret_ref?: string | null;
	format: AuditExportDestinationFormat;
	enabled: boolean;
	/**
	 * audit_log.seq of the last successfully-delivered event. 0 = never
	 * delivered yet; the deliverer starts from 0 on first tick and
	 * fast-forwards past pre-registration history rather than
	 * back-filling. Read-only from the API — resetting via the CRUD
	 * would double-deliver history.
	 */
	last_cursor: number;
	created_by?: string | null;
	created_at: string;
	updated_at: string;
}

export interface EdgeFunction {
	id: string;
	project_id: string;
	name: string;
	code?: string;
	verify_jwt: boolean;
	env_vars?: Record<string, string>;
	/** Set instead of env_vars when the caller may not see the values (below Developer). */
	env_var_names?: string[];
	/** Set when the code is left out for the caller (below Developer). */
	code_withheld?: boolean;
	status: string;
	version: number;
	created_at: string;
	updated_at: string;
}

export interface FunctionTestRequest {
	method: string;
	query?: string;
	headers?: Record<string, string>;
	body?: string;
	/** Run as this end user of the project (ctx.user); empty = no user. */
	user_id?: string;
}

export interface FunctionTestResult {
	status: number;
	headers: Record<string, string>;
	body: string;
	body_truncated?: boolean;
	duration_ms: number;
	logs?: Array<{ level?: string; msg?: string; data?: unknown; ts?: string }> | unknown;
}

export interface EdgeFunctionLog {
	id: string;
	function_id: string;
	project_id: string;
	status: number;
	duration_ms: number;
	error: string | null;
	request_method: string;
	created_at: string;
	// Structured lines the function emitted via ctx.log.* — capped at
	// LOG_OUTPUT_LIMIT (10 KB) per invocation by the runner. Absent when
	// the runner didn't attach the X-Function-Logs header (invocation
	// made no ctx.log.* calls, or the header failed to decode).
	log_lines?: EdgeFunctionLogLine[];
}

export interface EdgeFunctionLogLine {
	level: 'INFO' | 'WARN' | 'ERROR';
	msg: string;
	data?: unknown;
	ts: string;
}

export interface FunctionTrigger {
	id: string;
	function_id: string;
	project_id: string;
	table_name: string;
	events: string[];
	enabled: boolean;
	created_at: string;
}

export interface EdgeFunctionVersion {
	id: string;
	function_id: string;
	version: number;
	code: string;
	created_at: string;
}

export interface FunctionMetrics {
	total_invocations: number;
	error_count: number;
	error_rate: number;
	avg_duration_ms: number;
	p95_duration_ms: number;
	period: string;
}

/** Feature-flag + environment probe returned by
 * GET /platform/billing/config. `mode` is `'test'` or `'live'` when
 * the gateway is reachable; `''` is a client-side sentinel for a
 * failed probe (see api.getBillingConfig()) — treat it as "unknown,
 * do not offer one-click checkout". */
export interface BillingConfig {
	enabled: boolean;
	mode: 'test' | 'live' | '';
	/** Team can be paid for (new projects and beta projects converting). */
	team_checkout?: boolean;
	/** This account can buy a new Pro+ project (PRO_PLUS_CHECKOUT_ENABLED,
	 *  and Pro+ access in allowlist mode). */
	pro_plus_checkout?: boolean;
	/** An existing Pro+ project can be paid for (renewal, subscribing
	 *  again), whatever the allowlist. */
	pro_plus_renewal?: boolean;
	/** This account can move a Free or Pro project to Pro+ (paid upgrade). */
	pro_plus_upgrade?: boolean;
}

/** One of the upgrade's checks (GET …/upgrade-quote). */
export interface UpgradeFinding {
	code: string;
	detail: string;
	blocking: boolean;
}

/** Price, credit and checks for moving a project to Pro+. */
export interface UpgradeQuote {
	project_id: string;
	from_plan: string;
	to_plan: string;
	price_cents: number;
	credit_cents: number;
	credit_days: number;
	period_days?: number;
	amount_cents: number;
	findings: UpgradeFinding[] | null;
	can_upgrade: boolean;
	reason?: string;
}

/** The latest paid upgrade of a project, as its owner sees it. */
export interface UpgradeStatus {
	phase:
		| 'none'
		| 'awaiting_payment'
		| 'payment_failed'
		| 'starting'
		| 'moving'
		| 'finishing'
		| 'done'
		| 'refunding'
		| 'refunded'
		| 'moving_back'
		| 'moved_back';
	step?: 'preparing' | 'copying' | 'switching';
	amount_cents?: number;
	updated_at?: string;
}

/** Live subscription for a project, returned by
 * GET /platform/billing/projects/{id}/subscription. */
export interface ProjectSubscription {
	id: string;
	plan_code: string;
	/** 'scheduled' only when nothing is live and a subscription is
	 * waiting to start (see `scheduled`). */
	status: 'incomplete' | 'active' | 'past_due' | 'scheduled';
	price_cents: number;
	currency: string;
	next_charge_at?: string | null;
	canceled_at?: string | null;
	/** Set while status is 'past_due': when the project drops to Free
	 * unless the payment comes through. */
	downgrade_at?: string | null;
	/** False while a previous owner's subscription runs out after an
	 * ownership transfer. */
	paid_by_you: boolean;
	/** The caller's subscription waiting to take over when this one
	 * ends; nothing is charged before starts_at. */
	scheduled?: {
		id: string;
		plan_code: string;
		price_cents: number;
		currency: string;
		starts_at: string;
	} | null;
}

/** Payment method a subscription is charged to, from
 * GET /platform/billing/projects/{id}/payment-method. */
export interface PaymentMethod {
	method: 'creditcard' | 'paypal' | 'directdebit' | string;
	status: 'valid' | 'pending' | 'invalid' | string;
	card_label?: string;
	card_last4?: string;
	/** YYYY-MM */
	card_expiry?: string;
	account_name?: string;
	account?: string;
	expires_before_next_charge: boolean;
	can_change: boolean;
}

/** Buyer identity + address for Estonian VAT Act §37 invoice
 * compliance. One row per platform_users, upserted via
 * PUT /platform/billing/profile. Registry code + VAT number are
 * optional. All strings on the wire are trimmed + normalised
 * server-side (country + vat_number uppercased). */
export interface BillingProfile {
	id: string;
	platform_user_id: string;
	entity_type: 'individual' | 'business';
	legal_name: string;
	street_address: string;
	postal_code: string;
	city: string;
	/** ISO 3166-1 alpha-2, uppercase. */
	country: string;
	registry_code?: string;
	vat_number?: string;
	created_at: string;
	updated_at: string;
}

/** Write shape for PUT /platform/billing/profile. */
export interface BillingProfileInput {
	entity_type: 'individual' | 'business';
	legal_name: string;
	street_address: string;
	postal_code: string;
	city: string;
	country: string;
	registry_code?: string;
	vat_number?: string;
}

/** Invoice row returned by GET /platform/billing/invoices. */
export interface Invoice {
	id: string;
	/** Display number, format EB-YYYY-NNNNNN. Gap-free monotonic
	 * sequence + year-from-created_at prefix (migration 000082). */
	number: string;
	project_id: string;
	project_name: string;
	/** ISO 8601 timestamps. */
	created_at: string;
	paid_at?: string | null;
	amount_cents: number;
	currency: string;
	/** 'pending' | 'paid' | 'failed' | 'refunded' | 'charged_back'. */
	status: string;
	/** True once the async render has completed. If false, the
	 * download endpoint renders on demand — no separate handling
	 * needed by the client. */
	has_pdf: boolean;
}

// ---- Free/Pro → Team tier upgrade (team-tier/upgrade series) ----
//
// Superadmin-only endpoints under /platform/admin/upgrades. State
// machine: requested → provisioning → copying → cutting_over → live
// → confirmed. Terminal alternate: failed.

export type UpgradeState =
	| 'requested'
	| 'provisioning'
	| 'copying'
	| 'cutting_over'
	| 'live'
	| 'confirmed'
	| 'failed';

export type UpgradePlan = 'free' | 'pro' | 'team' | 'legal_team';

export interface UpgradeRecord {
	id: string;
	project_id: string;
	from_plan: UpgradePlan;
	to_plan: UpgradePlan;
	state: UpgradeState;
	project_database_id?: string | null;
	bytes_copied: number;
	tables_copied: number;
	started_at: string;
	provisioned_at?: string | null;
	copied_at?: string | null;
	cutover_at?: string | null;
	confirmed_at?: string | null;
	failed_at?: string | null;
	error?: string | null;
	triggered_by?: string | null;
	updated_at: string;
}

export const api = new EurobaseAPI();

/** `?locale=xx` for the email template routes; nothing for all languages. */
function localeQuery(locale: string): string {
	return locale ? `?locale=${encodeURIComponent(locale)}` : '';
}

/**
 * One warning the gateway returned next to a successful result. The header
 * carries no text: the console words it (apiWarningText). Code "more" says
 * how many further warnings were left out (in estimate).
 */
export interface APIWarning {
	code: string;
	table?: string;
	estimate?: number;
	message?: string;
}

/** The text shown for a warning. */
export function apiWarningText(w: APIWarning): string {
	switch (w.code) {
		case 'rls_expansion':
			return `Reading ${w.table ?? 'a table'} expands to about ${w.estimate ?? '?'} nested row-level-security checks: its policies read protected tables whose policies read further tables. Queries on it can take a lot of memory to plan. Flatten the chain.`;
		case 'more':
			return `${w.estimate ?? 'Some'} more table${w.estimate === 1 ? '' : 's'} with the same warning.`;
		default:
			return w.message ?? w.code;
	}
}

/** Window event that carries the warnings of a response (ApiWarnings.svelte shows them). */
export const API_WARNINGS_EVENT = 'eurobase:api-warnings';

/**
 * Reads X-Eurobase-Warnings (a JSON array) from a successful response and
 * dispatches it as API_WARNINGS_EVENT. Malformed values are ignored.
 */
export function emitAPIWarnings(res: Response): void {
	if (typeof window === 'undefined') return;
	const raw = res.headers.get('X-Eurobase-Warnings');
	if (!raw) return;
	try {
		const list = JSON.parse(raw) as APIWarning[];
		if (Array.isArray(list) && list.length > 0) {
			window.dispatchEvent(new CustomEvent<APIWarning[]>(API_WARNINGS_EVENT, { detail: list }));
		}
	} catch {
		/* not JSON: ignore */
	}
}
