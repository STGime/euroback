<script lang="ts">
	import { getContext, onMount } from 'svelte';
	import { isPaidPlan } from '$lib/plans';
	import { api, DEFAULT_RATE_LIMITS, MAX_RATE_LIMITS, type AuthConfig, type EmailLogEntry, type EmailTemplate, type ProjectEmailSender, type RateLimits } from '$lib/api.js';

	const projectCtx: { id: string; project: import('$lib/api.js').Project | null; updateProject: (p: import('$lib/api.js').Project) => void } = getContext('projectId');

	// Tab state
	let activeTab = $state<'settings' | 'templates' | 'rate_limits' | 'smtp' | 'email_log'>('settings');

	// Email status
	let emailConfigured = $state<boolean | null>(null);

	onMount(async () => {
		try {
			const status = await api.getEmailStatus();
			emailConfigured = status.configured;
		} catch {
			emailConfigured = false;
		}
	});

	// ---- Settings tab state ----

	const defaults: AuthConfig = {
		providers: { email_password: { enabled: true } },
		password_min_length: 8,
		require_email_confirmation: false,
		session_duration: '168h',
		redirect_urls: ['http://localhost:3000'],
		cors_origins: []
	};

	function loadConfig(): AuthConfig {
		const cfg = projectCtx.project?.auth_config;
		if (!cfg || !cfg.providers) return { ...defaults };
		return {
			providers: cfg.providers ?? defaults.providers,
			password_min_length: cfg.password_min_length || defaults.password_min_length,
			require_email_confirmation: cfg.require_email_confirmation ?? defaults.require_email_confirmation,
			session_duration: cfg.session_duration || defaults.session_duration,
			redirect_urls: cfg.redirect_urls?.length ? cfg.redirect_urls : defaults.redirect_urls,
			cors_origins: cfg.cors_origins ?? []
		};
	}

	let emailPasswordEnabled = $state(true);
	let magicLinkEnabled = $state(false);
	let phoneEnabled = $state(false);
	// #329: SMS auth is a paid-plan-only channel because every send
	// costs real GatewayAPI money. Free projects see the toggle
	// grayed out with an "available on paid plans" note; the backend
	// mirrors the gate at PATCH-time (402 paid_plan_required) so a
	// direct API call can't bypass the UI.
	let phonePaidGate = $derived(!isPaidPlan(projectCtx.project?.plan));
	let requireEmailConfirmation = $state(false);
	let allowSignups = $state(true);
	let passwordMinLength = $state(8);
	let sessionDuration = $state('168h');
	let redirectUrls = $state('http://localhost:3000');
	let corsOrigins = $state('');
	// #260 email-flow redirect URLs (part of #257). Each must be a member
	// of the redirect_urls list above or the backend rejects PATCH.
	let emailVerificationUrl = $state('');
	let appName = $state('');
	let emailLocale = $state('');
	let sendWelcomeEmail = $state(false);
	let passwordResetUrl = $state('');
	let magicLinkUrl = $state('');
	// #630: end-user passkeys (per-project WebAuthn relying party).
	let passkeyEnabled = $state(false);
	let passkeyRpId = $state('');
	let passkeyOrigins = $state('');
	let googleEnabled = $state(false);
	let googleClientId = $state('');
	let googleClientSecret = $state('');
	let googleSecretSet = $state(false);
	// Some provider's secret status couldn't be read (the project's vault
	// database is unavailable, #689) — don't imply secrets are missing.
	let secretStatusUnknown = $state(false);
	let googleSecretDirty = $state(false);
	let githubEnabled = $state(false);
	let githubClientId = $state('');
	let githubClientSecret = $state('');
	let githubSecretSet = $state(false);
	let githubSecretDirty = $state(false);
	let linkedinEnabled = $state(false);
	let linkedinClientId = $state('');
	let linkedinClientSecret = $state('');
	let linkedinSecretSet = $state(false);
	let linkedinSecretDirty = $state(false);
	let appleEnabled = $state(false);
	let appleClientId = $state('');
	let appleTeamId = $state('');
	let appleKeyId = $state('');
	let applePrivateKey = $state('');
	let appleSecretSet = $state(false);
	let appleSecretDirty = $state(false);
	let microsoftEnabled = $state(false);
	let microsoftClientId = $state('');
	let microsoftClientSecret = $state('');
	let microsoftTenantId = $state('');
	let microsoftSecretSet = $state(false);
	let microsoftSecretDirty = $state(false);
	let saving = $state(false);
	let saveMessage = $state('');
	let saveError = $state('');

	// ---- Rate Limits tab state (#229, umbrella #224) ----
	//
	// The five numeric knobs are kept as strings so an empty input maps
	// cleanly to "use platform default" — saving an empty value omits
	// the field from the payload, and the backend's
	// EffectiveRateLimits merge fills in the default. Placeholder text
	// shows the current default so the form is self-explanatory.
	//
	// trust_proxy is a plain bool toggle; saving always persists an
	// explicit value (the project owner has "chosen" once they touch
	// the page). A future "Reset to defaults" button could clear the
	// override; out of scope for #229.
	let rlEmailsPerHour = $state<string | number | null>('');
	let rlSmsPerHour = $state<string | number | null>('');
	let rlTokenRefresh = $state<string | number | null>('');
	let rlTokenVerify = $state<string | number | null>('');
	let rlSignupSignin = $state<string | number | null>('');
	let rlTrustProxy = $state<boolean>(DEFAULT_RATE_LIMITS.trust_proxy);
	// `rlTrustProxyTouched` distinguishes "the user clicked the toggle
	// this session" from "the toggle reflects the saved value". Numeric
	// fields use empty-string-means-default as their "absent" signal; a
	// bool toggle has no equivalent representation, so we use a sidecar
	// flag. Without it, every save would persist an explicit `false`
	// for trust_proxy — silently opting the project out of any future
	// platform-default flip (the *bool semantic in #237 / #238 exists
	// specifically to distinguish "absent → use default" from "explicit
	// false → stay false even if the default changes").
	let rlTrustProxyTouched = $state(false);
	let rlSaving = $state(false);
	let rlSaveMessage = $state('');
	let rlSaveError = $state('');

	// ---- SMTP tab state (#235 Part 1, BYO custom SMTP) ----
	//
	// We keep `existing` separate from the form state so the
	// form bind:value can mutate freely without losing the
	// "what's saved" view (verified_at, last_error, has_password
	// indicator). hydrateSmtp populates both on load.
	//
	// `smtpPassword` is treated specially:
	//   - blank + existing.has_password → backend preserves the
	//     stored sealed bytes — only while host, port and username stay
	//     the same (otherwise the backend asks for the password again)
	//   - blank + no existing password   → refused (a login is required)
	//   - non-blank                       → backend re-seals
	let smtpLoading = $state(true);
	let smtpExisting = $state<ProjectEmailSender | null>(null);
	let smtpHost = $state('');
	let smtpPort = $state('587');
	const SMTP_PORTS = ['587', '465', '2525'];
	let smtpUsername = $state('');
	let smtpFromEmail = $state('');
	let smtpFromName = $state('');
	let smtpEncryption = $state<'starttls' | 'tls' | 'none'>('starttls'); // 'none' only in configs saved before it was refused
	let smtpPassword = $state('');
	let smtpSaving = $state(false);
	let smtpSaveMessage = $state('');
	let smtpSaveError = $state('');
	let smtpTestTo = $state('');
	let smtpTesting = $state(false);
	let smtpTestError = $state('');
	let smtpTestMessage = $state('');

	// Plan-gated features on this page (Pro and up): custom SMTP
	// (plan_limits.byo_smtp) and custom templates (custom_templates).
	// null = not known yet or the lookup failed: the forms stay usable and
	// the API decides. Loaded once, when the SMTP or templates tab opens.
	let smtpPlanAllowed = $state<boolean | null>(null);
	let templatesPlanAllowed = $state<boolean | null>(null);
	let planLimitsLoad: Promise<void> | null = null;
	// true once the plan is known, the lookup failed, or 5 s passed — the
	// templates tab renders its content only then (no editor flash on Free).
	let planChecked = $state(false);

	function loadPlanLimits(): Promise<void> {
		if (!planLimitsLoad) {
			planChecked = false; // also on a retry after a failed lookup
			setTimeout(() => (planChecked = true), 5000);
		}
		planLimitsLoad ??= api.getUsage(projectCtx.id)
			.then((u) => {
				smtpPlanAllowed = u.limits?.byo_smtp ?? null;
				templatesPlanAllowed = u.limits?.custom_templates ?? null;
			})
			.catch(() => {
				planLimitsLoad = null; // retry next time
			})
			.finally(() => (planChecked = true));
		return planLimitsLoad;
	}

	// ---- Email log tab: what happened to each auth email request ----
	let emailLog = $state<EmailLogEntry[]>([]);
	let emailLogLoading = $state(false);
	let emailLogError = $state('');
	let emailLogRetention = $state(14);

	async function loadEmailLog() {
		emailLogLoading = true;
		emailLogError = '';
		try {
			const res = await api.getEmailLog(projectCtx.id, 200);
			emailLog = res.entries;
			emailLogRetention = res.retention_days;
		} catch (err) {
			const status = (err as { status?: number })?.status;
			emailLogError = status === 403
				? 'The email log needs the Developer role or higher — it names end users.'
				: err instanceof Error ? err.message : 'Failed to load the email log';
		} finally {
			emailLogLoading = false;
		}
	}

	const FLOW_LABELS: Record<EmailLogEntry['flow'], string> = {
		verification: 'Email confirmation',
		password_reset: 'Password reset',
		magic_link: 'Magic link',
		password_changed: 'Password changed notice',
		welcome: 'Welcome'
	};

	// Why an email wasn't sent, in words. Keep in sync with the reasons in
	// internal/email/delivery_log.go and internal/email/bounce_blocks.go.
	const REASON_TEXT: Record<string, string> = {
		no_user: 'No user with this email in the project. Magic links, password resets and confirmation resends only go to existing users — sign the user up first.',
		already_confirmed: 'This email address is already confirmed.',
		redirect_rejected: "The request's redirect URL isn't in the project's Allowed redirect URLs (Settings).",
		no_redirect_configured: 'No URL is set for this email type under Email-flow redirect URLs (Settings).',
		email_not_configured: 'Email sending is not configured on this Eurobase environment.',
		custom_smtp_failed: "Your SMTP server didn't take the message.",
		platform_failed: "Eurobase's email service didn't take the message.",
		internal_error: "The email couldn't be prepared.",
		reserved_address: "Not sent: a reserved test domain (example.com, .test, …) can't receive mail. Use a real mailbox you control for testing.",
		address_bounced: "Not sent: mail to this address failed recently, so Eurobase's email service skips it for up to 30 days to keep delivery working for everyone. Use a real mailbox, or your own SMTP sender (Pro)."
	};

	const EMAIL_LANGUAGE: Record<string, string> = {
		en: 'English', de: 'German', fr: 'French', nl: 'Dutch', sv: 'Swedish', es: 'Spanish', nb: 'Norwegian'
	};

	function emailLogExplanation(e: EmailLogEntry): string {
		const lang = e.locale ? ` Language: ${EMAIL_LANGUAGE[e.locale] ?? e.locale}.` : '';
		if (e.outcome === 'sent') {
			return (e.via === 'custom_smtp' ? 'Handed to your SMTP server.' : "Handed to Eurobase's email service (Scaleway TEM).") + lang;
		}
		const base = (e.reason && REASON_TEXT[e.reason]) || e.reason || '';
		if (e.reason === 'redirect_rejected' && e.detail) return `${base} Requested: ${e.detail}`;
		return e.detail && e.reason !== 'redirect_rejected' ? `${base} ${e.detail}`.trim() : base;
	}

	// Platform-side notice for custom SMTP (outbound SMTP blocked).
	let smtpNotice = $state('');
	// Ports the hosting provider blocks right now, and the one that works.
	let smtpBlockedPorts = $state<number[]>([]);
	let smtpOpenPort = $state<number | null>(null);
	const smtpPortBlocked = $derived(smtpBlockedPorts.includes(parseInt(smtpPort, 10)));

	async function loadSmtp() {
		smtpLoading = true;
		// The plan decides what this tab shows: wait for it (no form flash),
		// at most 5 s — a stalled lookup shows the form and the API decides.
		const planLoad = Promise.race([loadPlanLimits(), new Promise<void>((r) => setTimeout(r, 5000))]);
		smtpSaveMessage = '';
		smtpSaveError = '';
		smtpTestError = '';
		// Awaited before the form fills: while some ports are blocked, a new
		// sender starts on the port that works.
		const statusLoad = api
			.getEmailSenderStatus(projectCtx.id)
			.then((st) => {
				smtpNotice = st.egress_blocked ? (st.notice ?? '') : '';
				smtpBlockedPorts = st.egress_blocked ? (st.blocked_ports ?? []) : [];
				smtpOpenPort = st.egress_blocked ? (st.open_port ?? null) : null;
			})
			.catch(() => {
				smtpNotice = '';
				smtpBlockedPorts = [];
				smtpOpenPort = null;
			});
		try {
			const s = await api.getProjectEmailSender(projectCtx.id);
			await statusLoad;
			hydrateSmtp(s);
		} catch (err) {
			smtpSaveError = err instanceof Error ? err.message : 'Failed to load SMTP config';
		} finally {
			await planLoad;
			smtpLoading = false;
		}
	}

	function hydrateSmtp(s: ProjectEmailSender | null) {
		smtpExisting = s;
		smtpHost = s?.host ?? '';
		smtpPort = s ? String(s.port) : String(smtpOpenPort ?? 587);
		smtpUsername = s?.username ?? '';
		smtpFromEmail = s?.from_email ?? '';
		smtpFromName = s?.from_name ?? '';
		smtpEncryption = s?.encryption ?? 'starttls';
		smtpPassword = '';
		// Default the test-to field to the from_email so a single
		// click verifies the round-trip without further typing.
		smtpTestTo = s?.from_email ?? '';
	}

	// Returns whether the save succeeded (used by "Save and send test").
	async function handleSaveSmtp(): Promise<boolean> {
		smtpSaving = true;
		smtpSaveError = '';
		smtpSaveMessage = '';
		try {
			const portNum = parseInt(smtpPort, 10);
			if (Number.isNaN(portNum)) {
				smtpSaveError = 'Port must be a number';
				return false;
			}
			const updated = await api.upsertProjectEmailSender(projectCtx.id, {
				host: smtpHost.trim(),
				port: portNum,
				username: smtpUsername.trim(),
				from_email: smtpFromEmail.trim(),
				from_name: smtpFromName.trim(),
				encryption: smtpEncryption,
				password: smtpPassword
			});
			hydrateSmtp(updated);
			smtpSaveMessage = 'SMTP saved. Run a test send to verify before the project will use it.';
			return true;
		} catch (err) {
			smtpSaveError = err instanceof Error ? err.message : 'Failed to save SMTP config';
			return false;
		} finally {
			smtpSaving = false;
		}
	}

	async function handleDeleteSmtp() {
		if (!confirm('Disconnect custom SMTP? The project will fall back to the platform sender.')) return;
		smtpSaving = true;
		smtpSaveError = '';
		smtpSaveMessage = '';
		try {
			await api.deleteProjectEmailSender(projectCtx.id);
			hydrateSmtp(null);
			smtpSaveMessage = 'Custom SMTP disconnected — using platform sender.';
		} catch (err) {
			smtpSaveError = err instanceof Error ? err.message : 'Failed to disconnect SMTP';
		} finally {
			smtpSaving = false;
		}
	}

	// Save, then send a test to the From address (hydrateSmtp sets it as
	// the test recipient). The sender is used only after a test passes.
	async function handleSaveAndTestSmtp() {
		smtpTestError = '';
		smtpTestMessage = '';
		if (!(await handleSaveSmtp())) return;
		smtpSaveMessage = '';
		if (!smtpTestTo) {
			smtpTestError = 'Enter a recipient for the test email.';
			return;
		}
		await handleTestSmtp();
	}

	async function handleTestSmtp() {
		smtpTesting = true;
		smtpTestError = '';
		smtpTestMessage = '';
		try {
			await api.testProjectEmailSender(projectCtx.id, smtpTestTo);
			smtpTestMessage = `Test email delivered to ${smtpTestTo}. Sender is now marked verified — auth emails will start routing through it.`;
			// Refresh existing so verified_at + cleared last_error reflect.
			const s = await api.getProjectEmailSender(projectCtx.id);
			smtpExisting = s;
		} catch (err) {
			smtpTestError = err instanceof Error ? err.message : 'Test send failed';
			// Refresh so the new last_error / last_error_at are visible.
			try {
				const s = await api.getProjectEmailSender(projectCtx.id);
				smtpExisting = s;
			} catch { /* ignore secondary fetch error */ }
		} finally {
			smtpTesting = false;
		}
	}

	function hydrateRateLimits(rl: RateLimits | undefined) {
		rlEmailsPerHour = rl?.emails_per_hour ? String(rl.emails_per_hour) : '';
		rlSmsPerHour = rl?.sms_per_hour ? String(rl.sms_per_hour) : '';
		rlTokenRefresh = rl?.token_refresh_per_5min_per_ip ? String(rl.token_refresh_per_5min_per_ip) : '';
		rlTokenVerify = rl?.token_verification_per_5min_per_ip ? String(rl.token_verification_per_5min_per_ip) : '';
		rlSignupSignin = rl?.signup_signin_per_5min_per_ip ? String(rl.signup_signin_per_5min_per_ip) : '';
		// trust_proxy: undefined → platform default; explicit value → use it.
		rlTrustProxy = rl?.trust_proxy ?? DEFAULT_RATE_LIMITS.trust_proxy;
		// Reset on hydrate (initial load + post-save reload). The
		// project's persisted choice is now what the toggle reflects;
		// the next save should NOT pin trust_proxy unless the user
		// clicks again.
		rlTrustProxyTouched = false;
	}

	// The fields are <input type="number">: hydrate writes a string, but
	// once edited Svelte binds a number (or null when cleared) — #805.
	function parseIntOrUndef(v: string | number | null | undefined): number | undefined {
		if (v === null || v === undefined) return undefined;
		if (typeof v === 'number') return Number.isInteger(v) && v >= 0 ? v : undefined;
		const t = v.trim();
		if (!t) return undefined;
		const n = parseInt(t, 10);
		if (Number.isNaN(n) || n < 0) return undefined;
		return n;
	}

	async function handleSaveRateLimits() {
		rlSaving = true;
		rlSaveMessage = '';
		rlSaveError = '';
		try {
			const rl: RateLimits = {
				signup_signin_per_5min_per_ip: parseIntOrUndef(rlSignupSignin),
				token_refresh_per_5min_per_ip: parseIntOrUndef(rlTokenRefresh),
				token_verification_per_5min_per_ip: parseIntOrUndef(rlTokenVerify),
				emails_per_hour: parseIntOrUndef(rlEmailsPerHour),
				sms_per_hour: parseIntOrUndef(rlSmsPerHour)
			};
			// Only persist trust_proxy when the user explicitly touched
			// the toggle. Otherwise leave it absent so the backend's
			// *bool merge picks up the platform default — including any
			// future #238 default flip. A no-op save must not silently
			// pin an explicit `false`.
			if (rlTrustProxyTouched) {
				rl.trust_proxy = rlTrustProxy;
			}

			// Merge the rate_limits sub-object into the existing
			// auth_config so we don't blow away other fields (providers,
			// CORS, etc). The backend PATCH replaces auth_config wholesale,
			// so we have to send the full struct.
			const existing = projectCtx.project?.auth_config;
			if (!existing) {
				throw new Error('Auth config not loaded yet — wait for the project to finish loading.');
			}
			const merged: AuthConfig = { ...existing, rate_limits: rl };
			const updated = await api.updateProject(projectCtx.id, { auth_config: merged });
			if (updated) {
				projectCtx.updateProject(updated);
				hydrateRateLimits(updated.auth_config?.rate_limits);
			}
			rlSaveMessage = 'Rate limits saved.';
			setTimeout(() => { rlSaveMessage = ''; }, 3000);
		} catch (err) {
			rlSaveError = err instanceof Error ? err.message : 'Failed to save';
		} finally {
			rlSaving = false;
		}
	}

	const sessionOptions = [
		{ value: '1h', label: '1 hour' },
		{ value: '24h', label: '24 hours' },
		{ value: '168h', label: '7 days' },
		{ value: '720h', label: '30 days' }
	];

	$effect(() => {
		if (projectCtx.project) {
			const cfg = loadConfig();
			emailPasswordEnabled = cfg.providers?.email_password?.enabled ?? true;
			magicLinkEnabled = cfg.providers?.magic_link?.enabled ?? false;
			// #329: force phoneEnabled=false on gated (Free) plans so
			// aria-checked and the toggle position match the enforced
			// state. A churned Pro project may still have the stale
			// true in its stored auth_config; save() strips it on the
			// next save.
			const storedPhoneEnabled = cfg.providers?.phone?.enabled ?? false;
			const isGated = !isPaidPlan(projectCtx.project.plan);
			phoneEnabled = isGated ? false : storedPhoneEnabled;
			requireEmailConfirmation = cfg.require_email_confirmation;
			allowSignups = !projectCtx.project?.auth_config?.disable_signup;
			passwordMinLength = cfg.password_min_length;
			sessionDuration = cfg.session_duration;
			redirectUrls = cfg.redirect_urls.join('\n');
			corsOrigins = (cfg.cors_origins ?? []).join('\n');
			emailVerificationUrl = projectCtx.project?.auth_config?.email_verification_url ?? '';
			appName = projectCtx.project?.auth_config?.app_name ?? '';
			emailLocale = projectCtx.project?.auth_config?.email_locale ?? '';
			sendWelcomeEmail = projectCtx.project?.auth_config?.send_welcome_email ?? false;
			passwordResetUrl = projectCtx.project?.auth_config?.password_reset_url ?? '';
			magicLinkUrl = projectCtx.project?.auth_config?.magic_link_url ?? '';

			// Read straight from the stored auth_config (not `cfg`, whose
			// loadConfig() whitelist drops passkeys) — same source as the
			// email-URL / oauth fields above/below. Hydrating from `cfg`
			// would always see undefined and then wipe passkeys on the next
			// unrelated save (full-replace PATCH).
			const passkeyCfg = projectCtx.project?.auth_config?.passkeys;
			passkeyEnabled = passkeyCfg?.enabled ?? false;
			passkeyRpId = passkeyCfg?.rp_id ?? '';
			passkeyOrigins = (passkeyCfg?.origins ?? []).join('\n');

			const oauthCfg = projectCtx.project?.auth_config?.oauth_providers;
			secretStatusUnknown = Object.values(oauthCfg ?? {}).some((p) => p?.secret_status === 'unknown');
			if (oauthCfg?.google) {
				googleEnabled = oauthCfg.google.enabled ?? false;
				googleClientId = oauthCfg.google.client_id ?? '';
				googleSecretSet = oauthCfg.google.secret_set ?? false;
				googleClientSecret = '';
				googleSecretDirty = false;
			}
			if (oauthCfg?.github) {
				githubEnabled = oauthCfg.github.enabled ?? false;
				githubClientId = oauthCfg.github.client_id ?? '';
				githubSecretSet = oauthCfg.github.secret_set ?? false;
				githubClientSecret = '';
				githubSecretDirty = false;
			}
			if (oauthCfg?.linkedin) {
				linkedinEnabled = oauthCfg.linkedin.enabled ?? false;
				linkedinClientId = oauthCfg.linkedin.client_id ?? '';
				linkedinSecretSet = oauthCfg.linkedin.secret_set ?? false;
				linkedinClientSecret = '';
				linkedinSecretDirty = false;
			}
			if (oauthCfg?.apple) {
				appleEnabled = oauthCfg.apple.enabled ?? false;
				appleClientId = oauthCfg.apple.client_id ?? '';
				appleTeamId = oauthCfg.apple.team_id ?? '';
				appleKeyId = oauthCfg.apple.key_id ?? '';
				appleSecretSet = oauthCfg.apple.secret_set ?? false;
				applePrivateKey = '';
				appleSecretDirty = false;
			}
			if (oauthCfg?.microsoft) {
				microsoftEnabled = oauthCfg.microsoft.enabled ?? false;
				microsoftClientId = oauthCfg.microsoft.client_id ?? '';
				microsoftTenantId = oauthCfg.microsoft.tenant_id ?? '';
				microsoftSecretSet = oauthCfg.microsoft.secret_set ?? false;
				microsoftClientSecret = '';
				microsoftSecretDirty = false;
			}

			hydrateRateLimits(projectCtx.project?.auth_config?.rate_limits);
		}
	});

	/** Case-insensitive scheme+host, case-sensitive path/query/fragment
	 * — mirrors the backend's `urlsMatch` in internal/tenant/auth_config.go
	 * so the frontend doesn't reject URLs the backend would accept
	 * (e.g. a redirect list containing `https://App.Example.com/verify`
	 * matched against `https://app.example.com/verify`). Falls back to
	 * case-insensitive plain compare when either side won't parse
	 * (custom-scheme tenants like `myapp://verify`).
	 */
	function urlInAllowlist(candidate: string, list: string[]): boolean {
		const cTrim = candidate.trim();
		for (const raw of list) {
			const listTrim = raw.trim();
			if (cTrim === listTrim) return true;
			try {
				const a = new URL(cTrim);
				const b = new URL(listTrim);
				if (a.protocol.toLowerCase() !== b.protocol.toLowerCase()) continue;
				if (a.host.toLowerCase() !== b.host.toLowerCase()) continue;
				if (a.pathname !== b.pathname) continue;
				if (a.search !== b.search) continue;
				if (a.hash !== b.hash) continue;
				return true;
			} catch {
				// One side isn't a parseable URL — fall back to plain
				// case-insensitive compare so custom-scheme tenants
				// still work.
				if (cTrim.toLowerCase() === listTrim.toLowerCase()) return true;
			}
		}
		return false;
	}

	async function handleSave() {
		saveMessage = '';
		saveError = '';

		// #260 client-side gate — runs BEFORE `saving = true` so a
		// rejection doesn't flash the button spinner (review nit).
		// The backend runs the same check; catching it here spares
		// the round-trip and puts the error next to the offending
		// field.
		const redirectList = redirectUrls.split('\n').map(u => u.trim()).filter(Boolean);
		const inAllowlist = (u: string) => !u || urlInAllowlist(u, redirectList);
		const evuTrim = emailVerificationUrl.trim();
		const pruTrim = passwordResetUrl.trim();
		const mluTrim = magicLinkUrl.trim();
		if (!inAllowlist(evuTrim)) {
			saveError = 'Email verification URL must appear in the redirect URLs list above.';
			return;
		}
		if (!inAllowlist(pruTrim)) {
			saveError = 'Password reset URL must appear in the redirect URLs list above.';
			return;
		}
		if (!inAllowlist(mluTrim)) {
			saveError = 'Magic link URL must appear in the redirect URLs list above.';
			return;
		}
		// Extra guard: if the user turned on email confirmation but
		// hasn't set a verification URL, the backend will 400 on the
		// first signup. Fail loud in the UI so the operator knows.
		if (requireEmailConfirmation && !evuTrim) {
			saveError = 'Email verification is enabled but no verification URL is configured. Set one below or turn off "require email confirmation".';
			return;
		}

		saving = true;
		try {
			// #260 client-side gate. The backend runs the same allowlist
			// check and rejects the PATCH with a clear error; catching
			// it here just spares the round-trip and gives an inline
			// message next to the offending field.
			const redirectList = redirectUrls.split('\n').map(u => u.trim()).filter(Boolean);
			const inAllowlist = (u: string) => !u || redirectList.includes(u);
			const evuTrim = emailVerificationUrl.trim();
			const pruTrim = passwordResetUrl.trim();
			const mluTrim = magicLinkUrl.trim();
			if (!inAllowlist(evuTrim)) {
				saveError = 'Email verification URL must appear in the redirect URLs list above.';
				saving = false;
				return;
			}
			if (!inAllowlist(pruTrim)) {
				saveError = 'Password reset URL must appear in the redirect URLs list above.';
				saving = false;
				return;
			}
			if (!inAllowlist(mluTrim)) {
				saveError = 'Magic link URL must appear in the redirect URLs list above.';
				saving = false;
				return;
			}
			// Extra guard: if the user turned on email confirmation but
			// hasn't set a verification URL, the backend will 400 on the
			// first signup with `require_email_confirmation=true`. Fail
			// loud in the UI so the operator knows.
			if (requireEmailConfirmation && !evuTrim) {
				saveError = 'Email verification is enabled but no verification URL is configured. Set one below or turn off "require email confirmation".';
				saving = false;
				return;
			}
			// Only send client_secret when the user actually typed a new value —
			// otherwise the backend leaves whatever is already in the vault alone.
			const googleProvider: Record<string, any> = {
				enabled: googleEnabled,
				client_id: googleClientId
			};
			if (googleSecretDirty && googleClientSecret) {
				googleProvider.client_secret = googleClientSecret;
			}
			const githubProvider: Record<string, any> = {
				enabled: githubEnabled,
				client_id: githubClientId
			};
			if (githubSecretDirty && githubClientSecret) {
				githubProvider.client_secret = githubClientSecret;
			}

			const linkedinProvider: Record<string, any> = {
				enabled: linkedinEnabled,
				client_id: linkedinClientId
			};
			if (linkedinSecretDirty && linkedinClientSecret) {
				linkedinProvider.client_secret = linkedinClientSecret;
			}
			const appleProvider: Record<string, any> = {
				enabled: appleEnabled,
				client_id: appleClientId,
				team_id: appleTeamId,
				key_id: appleKeyId
			};
			if (appleSecretDirty && applePrivateKey) {
				appleProvider.client_secret = applePrivateKey;
			}
			const microsoftProvider: Record<string, any> = {
				enabled: microsoftEnabled,
				client_id: microsoftClientId,
				tenant_id: microsoftTenantId
			};
			if (microsoftSecretDirty && microsoftClientSecret) {
				microsoftProvider.client_secret = microsoftClientSecret;
			}

			// #329: on a gated (Free) plan, force phone.enabled=false in
			// the save payload so a downgraded Pro project — where the
			// stored config may still carry the legacy phone.enabled=true
			// from Pro days — flushes the stale flag on first save and
			// the persisted config matches the grayed-out UI. Without
			// this, every save would re-post the stale true and the
			// backend transition gate would still allow it (matches
			// current state), but the stored config never converges.
			const effectivePhoneEnabled = phonePaidGate ? false : phoneEnabled;
			// The backend replaces auth_config wholesale, so start from the
			// stored config: fields this form doesn't manage (rate_limits,
			// set on the Rate Limits tab) must survive a save. Fields it
			// manages but may clear are dropped first and re-added below.
			const {
				email_verification_url: _evu,
				password_reset_url: _pru,
				magic_link_url: _mlu,
				passkeys: _pk,
				...kept
			} = (projectCtx.project?.auth_config ?? {}) as Partial<AuthConfig>;
			const config: AuthConfig = {
				...kept,
				disable_signup: !allowSignups,
				providers: { email_password: { enabled: emailPasswordEnabled }, magic_link: { enabled: magicLinkEnabled }, phone: { enabled: effectivePhoneEnabled } },
				oauth_providers: {
					google: googleProvider as any,
					github: githubProvider as any,
					linkedin: linkedinProvider as any,
					apple: appleProvider as any,
					microsoft: microsoftProvider as any
				},
				password_min_length: passwordMinLength,
				require_email_confirmation: requireEmailConfirmation,
				session_duration: sessionDuration,
				redirect_urls: redirectUrls.split('\n').map(u => u.trim()).filter(Boolean),
				cors_origins: corsOrigins.split('\n').map(u => u.trim()).filter(Boolean),
				// undefined drops the key, so clearing the field falls back to the project name.
				app_name: appName.trim() || undefined,
				email_locale: emailLocale || undefined,
				// undefined drops the key: off is the default.
				send_welcome_email: sendWelcomeEmail || undefined
			};
			// #630: passkeys. Send the block when the toggle is on or there's
			// leftover config; the backend validates (origin host must be
			// rp_id or a subdomain) and 400s an enabled-but-incomplete config.
			const pkOrigins = passkeyOrigins.split('\n').map(o => o.trim()).filter(Boolean);
			if (passkeyEnabled || passkeyRpId.trim() || pkOrigins.length) {
				config.passkeys = { enabled: passkeyEnabled, rp_id: passkeyRpId.trim(), origins: pkOrigins };
			}
			// #260 email-flow URLs. Trimmed; empty string sent as `undefined`
			// so the backend receives "field absent" and stores NULL — matches
			// the "no default configured" resolver branch on the backend.
			const evu = emailVerificationUrl.trim();
			const pru = passwordResetUrl.trim();
			const mlu = magicLinkUrl.trim();
			if (evu) config.email_verification_url = evu;
			if (pru) config.password_reset_url = pru;
			if (mlu) config.magic_link_url = mlu;
			const updated = await api.updateProject(projectCtx.id, { auth_config: config });

			// Update the project context so navigation within the same project
			// picks up the saved auth_config without a full reload.
			if (updated) {
				projectCtx.updateProject(updated);
			}

			// Refresh secret_set from the server response so the UI reflects the
			// new state (and clear the form fields so the user doesn't see their
			// just-entered secret lingering).
			const oauthCfg = updated?.auth_config?.oauth_providers;
			secretStatusUnknown = Object.values(oauthCfg ?? {}).some((p) => p?.secret_status === 'unknown');
			if (oauthCfg?.google) {
				googleSecretSet = oauthCfg.google.secret_set ?? googleSecretSet;
			}
			if (oauthCfg?.github) {
				githubSecretSet = oauthCfg.github.secret_set ?? githubSecretSet;
			}
			if (oauthCfg?.linkedin) {
				linkedinSecretSet = oauthCfg.linkedin.secret_set ?? linkedinSecretSet;
			}
			if (oauthCfg?.apple) {
				appleSecretSet = oauthCfg.apple.secret_set ?? appleSecretSet;
			}
			if (oauthCfg?.microsoft) {
				microsoftSecretSet = oauthCfg.microsoft.secret_set ?? microsoftSecretSet;
			}
			googleClientSecret = '';
			googleSecretDirty = false;
			githubClientSecret = '';
			githubSecretDirty = false;
			linkedinClientSecret = '';
			linkedinSecretDirty = false;
			applePrivateKey = '';
			appleSecretDirty = false;
			microsoftClientSecret = '';
			microsoftSecretDirty = false;

			saveMessage = 'Auth configuration saved.';
			setTimeout(() => { saveMessage = ''; }, 3000);
		} catch (err) {
			saveError = err instanceof Error ? err.message : 'Failed to save';
		} finally {
			saving = false;
		}
	}

	// ---- Templates tab state ----

	const templateTypes = [
		{ type: 'verification', label: 'Email Verification' },
		{ type: 'password_reset', label: 'Password Reset' },
		{ type: 'magic_link', label: 'Magic Link' },
		{ type: 'welcome', label: 'Welcome' },
		{ type: 'password_changed', label: 'Password Changed' }
	];

	const templateVars = ['{{.UserEmail}}', '{{.ProjectName}}', '{{.ActionURL}}', '{{.ExpiresIn}}'];

	let templates = $state<EmailTemplate[]>([]);
	let templatesLoading = $state(false);
	let editingType = $state<string | null>(null);
	let editSubject = $state('');
	let editBodyHtml = $state('');
	let templateSaving = $state(false);
	let templateMessage = $state('');
	let templateError = $state('');
	let previewHtml = $state('');
	let previewSubject = $state('');
	let testSendingType = $state<string | null>(null);
	// Language of the templates shown and edited ('' = the version for
	// all languages without one of their own).
	let templateLocale = $state('');
	let editingLocale = $state('');

	function languageName(l: string): string {
		return l ? (EMAIL_LANGUAGE[l] ?? l) : 'all languages';
	}

	function templateStatus(tmpl: EmailTemplate | undefined): string {
		if (!tmpl) return 'Default template';
		if (!templateLocale) {
			return tmpl.is_custom
				? 'Custom template, used for every language without a version of its own'
				: "Default template, sent in each user's language";
		}
		const name = languageName(templateLocale);
		if (tmpl.source === 'language') return `Custom template in ${name}`;
		if (tmpl.source === 'all_languages') return `No ${name} version: uses your template for all languages`;
		return `Default template in ${name}`;
	}

	// Whether the language shown has a custom version that can be removed.
	function hasOwnVersion(tmpl: EmailTemplate | undefined): boolean {
		if (!tmpl) return false;
		return templateLocale ? tmpl.source === 'language' : tmpl.has_all_languages;
	}

	// Only the newest list request may fill the list: switching languages
	// quickly must not show (and let you edit) one language's templates
	// under another.
	let templatesRequest = 0;

	async function loadTemplates() {
		const req = ++templatesRequest;
		const lang = templateLocale;
		templatesLoading = true;
		try {
			const list = await api.listEmailTemplates(projectCtx.id, lang);
			if (req !== templatesRequest) return;
			templates = list;
		} catch (err) {
			if (req === templatesRequest) templateError = err instanceof Error ? err.message : 'Failed to load templates';
		} finally {
			if (req === templatesRequest) templatesLoading = false;
		}
	}

	function startEditing(tmpl: EmailTemplate) {
		// Starts from what users of this language get today; saving
		// creates (or updates) the version in this language.
		editingType = tmpl.template_type;
		editingLocale = templateLocale;
		editSubject = tmpl.subject;
		editBodyHtml = tmpl.body_html;
		previewHtml = '';
		previewSubject = '';
		templateMessage = '';
		templateError = '';
	}

	function cancelEditing() {
		editingType = null;
		previewHtml = '';
		previewSubject = '';
	}

	async function saveTemplate() {
		if (!editingType) return;
		templateSaving = true;
		templateMessage = '';
		templateError = '';
		try {
			await api.updateEmailTemplate(projectCtx.id, editingType, {
				subject: editSubject,
				body_html: editBodyHtml
			}, editingLocale);
			templateMessage = editingLocale ? `Template saved for ${languageName(editingLocale)}.` : 'Template saved for all languages.';
			setTimeout(() => { templateMessage = ''; }, 3000);
			await loadTemplates();
			editingType = null;
		} catch (err) {
			templateError = err instanceof Error ? err.message : 'Failed to save template';
		} finally {
			templateSaving = false;
		}
	}

	async function resetTemplate(type: string) {
		templateMessage = '';
		templateError = '';
		try {
			await api.deleteEmailTemplate(projectCtx.id, type, templateLocale);
			templateMessage = templateLocale
				? `${languageName(templateLocale)} version removed.`
				: 'Template for all languages removed.';
			setTimeout(() => { templateMessage = ''; }, 3000);
			await loadTemplates();
			if (editingType === type) editingType = null;
		} catch (err) {
			templateError = err instanceof Error ? err.message : 'Failed to reset template';
		}
	}

	async function previewTemplate() {
		if (!editingType) return;
		try {
			const result = await api.previewEmailTemplate(projectCtx.id, editingType, {
				subject: editSubject,
				body_html: editBodyHtml
			}, editingLocale);
			previewSubject = result.subject;
			previewHtml = result.body;
		} catch (err) {
			templateError = err instanceof Error ? err.message : 'Preview failed';
		}
	}

	async function sendTestEmail(type: string) {
		testSendingType = type;
		templateMessage = '';
		templateError = '';
		try {
			const result = await api.testEmailTemplate(projectCtx.id, type, templateLocale);
			templateMessage = `Test email sent to ${result.sent_to}`;
			setTimeout(() => { templateMessage = ''; }, 5000);
		} catch (err) {
			templateError = err instanceof Error ? err.message : 'Failed to send test email';
		} finally {
			testSendingType = null;
		}
	}

	// Load templates when switching to templates tab
	$effect(() => {
		if (activeTab === 'templates' && templates.length === 0) {
			loadTemplates();
		}
		if (activeTab === 'templates') loadPlanLimits();
	});
</script>

<svelte:head>
	<title>Auth - {projectCtx.project?.name ?? 'Project'} - Eurobase Console</title>
</svelte:head>

<div class="max-w-3xl">
	<h2 class="text-xl font-bold text-gray-900">Authentication</h2>
	<p class="mt-1 text-sm text-gray-500">Configure how your end-users authenticate.</p>

	<!-- Email status banner -->
	{#if emailConfigured === false}
		<div class="mt-4 rounded-lg bg-amber-50 border border-amber-200 px-4 py-3 text-sm text-amber-700">
			Configure Scaleway TEM environment variables to enable email features (verification, password reset).
		</div>
	{/if}

	<!-- Tab navigation -->
	<div class="mt-6 border-b border-gray-200">
		<nav class="tab-strip -mb-px flex gap-6 overflow-x-auto whitespace-nowrap">
			<button
				onclick={() => activeTab = 'settings'}
				class="pb-3 text-sm font-medium border-b-2 transition-colors cursor-pointer {activeTab === 'settings' ? 'border-eurobase-600 text-eurobase-600' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
			>
				Settings
			</button>
			<button
				onclick={() => activeTab = 'templates'}
				class="pb-3 text-sm font-medium border-b-2 transition-colors cursor-pointer {activeTab === 'templates' ? 'border-eurobase-600 text-eurobase-600' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
			>
				Email Templates
			</button>
			<button
				onclick={() => activeTab = 'rate_limits'}
				class="pb-3 text-sm font-medium border-b-2 transition-colors cursor-pointer {activeTab === 'rate_limits' ? 'border-eurobase-600 text-eurobase-600' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
			>
				Rate Limits
			</button>
			<button
				onclick={() => { activeTab = 'smtp'; loadSmtp(); }}
				class="pb-3 text-sm font-medium border-b-2 transition-colors cursor-pointer {activeTab === 'smtp' ? 'border-eurobase-600 text-eurobase-600' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
			>
				SMTP
			</button>
			<button
				onclick={() => { activeTab = 'email_log'; loadEmailLog(); }}
				class="pb-3 text-sm font-medium border-b-2 transition-colors cursor-pointer {activeTab === 'email_log' ? 'border-eurobase-600 text-eurobase-600' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
			>
				Email log
			</button>
		</nav>
	</div>

	{#if saveMessage || templateMessage || rlSaveMessage}
		<div class="mt-4 rounded-lg bg-emerald-50 border border-emerald-200 px-4 py-3 text-sm text-emerald-700">
			{saveMessage || templateMessage || rlSaveMessage}
		</div>
	{/if}

	{#if saveError || templateError || rlSaveError}
		<div class="mt-4 rounded-lg bg-red-50 border border-red-200 px-4 py-3 text-sm text-red-700">
			{saveError || templateError || rlSaveError}
		</div>
	{/if}

	<!-- Settings Tab -->
	{#if activeTab === 'settings'}
		<div class="mt-6 space-y-6">
			<!-- Auth Methods -->
			<div>
				<h3 class="text-sm font-semibold text-gray-900">Signups</h3>
				<div class="mt-3 rounded-lg border border-gray-200 px-4 py-3">
					<div class="flex items-center justify-between">
						<div>
							<p class="text-sm font-medium text-gray-900">Allow new signups</p>
							<p class="text-xs text-gray-500">
								{#if allowSignups}
									Anyone can create an account with your app's sign-up, OAuth or phone sign-in.
								{:else}
									Invitation only: sign-up, OAuth and phone sign-in don't create new users. Existing users sign in as usual; add users from the Users tab or your server (Admin API).
								{/if}
							</p>
						</div>
						<button
							type="button"
							role="switch"
							aria-label="Allow new signups"
							aria-checked={allowSignups}
							onclick={() => allowSignups = !allowSignups}
							class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {allowSignups ? 'bg-eurobase-600' : 'bg-gray-200'}"
						>
							<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {allowSignups ? 'translate-x-5' : 'translate-x-0'}"></span>
						</button>
					</div>
				</div>
			</div>

			<div>
				<h3 class="text-sm font-semibold text-gray-900">Auth Methods</h3>
				{#if secretStatusUnknown}
					<div class="mt-3 rounded-md border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900">
						We couldn't check which OAuth client secrets are stored — the project's database isn't reachable
						right now. Leave the secret fields blank to keep any secret that's already set.
					</div>
				{/if}
				<div class="mt-3 space-y-3">
					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">Email + Password</p>
								<p class="text-xs text-gray-500">Users sign in with email and password</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={emailPasswordEnabled}
								onclick={() => emailPasswordEnabled = !emailPasswordEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {emailPasswordEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {emailPasswordEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if emailPasswordEnabled}
							<div class="mt-3 space-y-3 border-t border-gray-100 pt-3">
								<div class="flex items-start justify-between">
									<div>
										<p class="text-xs font-medium text-gray-700">Require email confirmation</p>
										{#if emailConfigured === false}
											<p class="text-[10px] text-amber-500 mt-0.5">Requires email sending to be configured</p>
										{:else}
											<p class="text-[10px] text-gray-400 mt-0.5">Users must verify their email before signing in</p>
										{/if}
									</div>
									<button
										type="button"
										role="switch"
										aria-checked={requireEmailConfirmation}
										onclick={() => requireEmailConfirmation = !requireEmailConfirmation}
										class="relative inline-flex h-5 w-9 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {requireEmailConfirmation ? 'bg-eurobase-600' : 'bg-gray-200'}"
									>
										<span class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {requireEmailConfirmation ? 'translate-x-4' : 'translate-x-0'}"></span>
									</button>
								</div>
								<div>
									<label for="pwd-min" class="block text-xs font-medium text-gray-700">Minimum password length</label>
									<input
										id="pwd-min"
										type="number"
										min="8"
										max="128"
										bind:value={passwordMinLength}
										class="mt-1 block w-20 rounded-lg border border-gray-300 px-2.5 py-1.5 text-xs text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									/>
								</div>
							</div>
						{/if}
					</div>

					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">Magic Links</p>
								<p class="text-xs text-gray-500">Passwordless sign-in via email link</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={magicLinkEnabled}
								onclick={() => magicLinkEnabled = !magicLinkEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {magicLinkEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {magicLinkEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if magicLinkEnabled}
							<div class="mt-3 rounded-lg bg-eurobase-50 border border-eurobase-100 p-3 space-y-2">
								<p class="text-xs font-medium text-eurobase-800">How Magic Links work</p>
								<p class="text-xs text-eurobase-700 leading-relaxed">Users enter their email and receive a sign-in link. Clicking the link signs them in instantly — no password needed. Links expire after 15 minutes and can only be used once. Email is automatically verified on first use.</p>
								<p class="text-xs font-medium text-eurobase-800 mt-2">SDK usage</p>
								<div class="rounded-md bg-gray-900 p-2.5 font-mono text-[11px] text-green-400 leading-relaxed overflow-x-auto">
									<div class="text-gray-500">// 1. Request a magic link email</div>
									<div>await eb.auth.requestMagicLink('user@example.com')</div>
									<div class="mt-2 text-gray-500">// 2. User clicks email link → your app receives the token</div>
									<div class="text-gray-500">// Extract from URL: /auth/callback?token=abc123</div>
									<div>const token = new URL(location.href).searchParams.get('token')</div>
									<div class="mt-2 text-gray-500">// 3. Exchange token for session</div>
									<div>const {"{"} data, error {"}"} = await eb.auth.signInWithMagicLink(token)</div>
								</div>
								<p class="text-xs font-medium text-eurobase-800 mt-2">REST API</p>
								<div class="rounded-md bg-gray-900 p-2.5 font-mono text-[11px] text-green-400 leading-relaxed overflow-x-auto">
									<div><span class="text-amber-400">POST</span> /v1/auth/request-magic-link</div>
									<div class="text-gray-400">Body: {"{"}"email": "user@example.com"{"}"}</div>
									<div class="mt-1.5"><span class="text-amber-400">POST</span> /v1/auth/signin-magic-link</div>
									<div class="text-gray-400">Body: {"{"}"token": "abc123..."{"}"}</div>
								</div>
								<p class="text-[11px] text-eurobase-600 mt-1">Customize the email template in the Email Templates tab.</p>
							</div>
						{/if}
					</div>

					<!-- Phone Auth (SMS OTP) -->
					<div class="rounded-lg border border-gray-200 px-4 py-3 {phonePaidGate ? 'opacity-60' : ''}">
						<div class="flex items-center justify-between">
							<div>
								<div class="flex items-center gap-2">
									<p class="text-sm font-medium text-gray-900">Phone (SMS OTP)</p>
									{#if phonePaidGate}
										<span class="inline-flex items-center rounded-full bg-amber-100 px-2 py-0.5 text-[10px] font-medium text-amber-800 uppercase tracking-wide">Paid plan</span>
									{/if}
								</div>
								<p class="text-xs text-gray-500">Sign in with phone number via SMS verification code</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={phoneEnabled}
								disabled={phonePaidGate}
								title={phonePaidGate ? 'SMS auth is available on paid plans. Upgrade to Pro or higher to enable.' : ''}
								onclick={() => { if (!phonePaidGate) phoneEnabled = !phoneEnabled; }}
								class="relative inline-flex h-6 w-11 shrink-0 rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {phonePaidGate ? 'cursor-not-allowed bg-gray-200' : 'cursor-pointer ' + (phoneEnabled ? 'bg-eurobase-600' : 'bg-gray-200')}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {phoneEnabled && !phonePaidGate ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if phonePaidGate}
							<div class="mt-3 rounded-lg bg-amber-50 border border-amber-200 p-3">
								<p class="text-xs text-amber-800 leading-relaxed">
									SMS authentication is available on <span class="font-medium">paid plans</span>.
									Every OTP send incurs a per-message cost, so we limit this channel to Pro and above.
									<a href="/p/{projectCtx.id}/billing" class="font-medium underline hover:text-amber-900">Upgrade this project</a>
									to enable phone sign-in.
								</p>
							</div>
						{:else if phoneEnabled}
							<div class="mt-3 rounded-lg bg-eurobase-50 border border-eurobase-100 p-3 space-y-2">
								<p class="text-xs text-eurobase-700 leading-relaxed">Users enter their phone number and receive a 6-digit code via SMS. The code expires after 10 minutes. Phone-only users are created without an email address.</p>
								<p class="text-xs font-medium text-eurobase-800 mt-2">REST API</p>
								<div class="rounded-md bg-gray-900 p-2.5 font-mono text-[11px] text-green-400 leading-relaxed overflow-x-auto">
									<div><span class="text-amber-400">POST</span> /v1/auth/phone/send-otp</div>
									<div class="text-gray-400">Body: {"{"}"phone": "+33612345678"{"}"}</div>
									<div class="mt-1.5"><span class="text-amber-400">POST</span> /v1/auth/phone/verify</div>
									<div class="text-gray-400">Body: {"{"}"phone": "+33612345678", "code": "123456"{"}"}</div>
								</div>
								<p class="text-[11px] text-eurobase-600 mt-1">Requires GATEWAYAPI_TOKEN environment variable on the gateway. SMS is sent via GatewayAPI (EU-based, Denmark).</p>
							</div>
						{/if}
					</div>

					<!-- Passkeys (#630) -->
					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">Passkeys</p>
								<p class="text-xs text-gray-500">Passwordless sign-in with WebAuthn</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={passkeyEnabled}
								onclick={() => passkeyEnabled = !passkeyEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {passkeyEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {passkeyEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if passkeyEnabled}
							<div class="mt-3 space-y-3">
								<div>
									<label for="passkey-rp-id" class="block text-xs font-medium text-gray-700">Relying Party ID (your app's domain)</label>
									<input id="passkey-rp-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={passkeyRpId} placeholder="app.example.com" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
									<p class="mt-1 text-[11px] text-gray-500">The registrable domain where your app runs (e.g. <code>app.example.com</code>, or <code>localhost</code> for local dev). Passkeys are bound to this &mdash; changing it later invalidates every enrolled passkey.</p>
								</div>
								<div>
									<label for="passkey-origins" class="block text-xs font-medium text-gray-700">Allowed origins (one per line)</label>
									<textarea id="passkey-origins" rows="2" bind:value={passkeyOrigins} placeholder="https://app.example.com" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors font-mono"></textarea>
									<p class="mt-1 text-[11px] text-gray-500">Each origin's host must equal the Relying Party ID or be a subdomain of it.</p>
								</div>
							</div>
						{/if}
					</div>

					<!-- Google OAuth -->
					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">Google</p>
								<p class="text-xs text-gray-500">Sign in with Google account</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={googleEnabled}
								onclick={() => googleEnabled = !googleEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {googleEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {googleEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if googleEnabled}
							<div class="mt-3 space-y-3">
								<div>
									<label for="google-client-id" class="block text-xs font-medium text-gray-700">Client ID</label>
									<input id="google-client-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={googleClientId} placeholder="123456789.apps.googleusercontent.com" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
								</div>
								<div>
									<label for="google-client-secret" class="block text-xs font-medium text-gray-700">
										Client Secret
										{#if googleSecretSet && !googleSecretDirty}
											<span class="ml-2 inline-flex items-center gap-1 rounded-full bg-green-50 px-2 py-0.5 text-[10px] font-medium text-green-700 border border-green-200">
												<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="2.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
												Encrypted in vault
											</span>
										{/if}
									</label>
									<input
										id="google-client-secret"
										type="password" autocomplete="new-password" data-1p-ignore data-lpignore="true" readonly onfocus={(e) => e.currentTarget.removeAttribute('readonly')}
										bind:value={googleClientSecret}
										oninput={() => googleSecretDirty = true}
										placeholder={googleSecretSet ? '•••••••••••••• (leave blank to keep current)' : 'GOCSPX-...'}
										class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									/>
								</div>
								<div class="rounded-lg bg-eurobase-50 border border-eurobase-100 p-3">
									<p class="text-xs font-medium text-eurobase-800">Setup instructions</p>
									<ol class="mt-1 text-xs text-eurobase-700 list-decimal list-inside space-y-1">
										<li>Go to <a href="https://console.cloud.google.com/apis/credentials" target="_blank" rel="noopener" class="underline">Google Cloud Console</a></li>
										<li>Create OAuth 2.0 credentials (Web application)</li>
										<li>Add this as an authorized redirect URI:
											<code class="mt-1 block bg-eurobase-100 px-2 py-1 rounded text-[11px] break-all select-all">{projectCtx.project?.api_url}/v1/auth/oauth/google/callback</code>
										</li>
										<li>Copy the Client ID and Client Secret here</li>
									</ol>
								</div>
							</div>
						{/if}
					</div>

					<!-- GitHub OAuth -->
					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">GitHub</p>
								<p class="text-xs text-gray-500">Sign in with GitHub account</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={githubEnabled}
								onclick={() => githubEnabled = !githubEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {githubEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {githubEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if githubEnabled}
							<div class="mt-3 space-y-3">
								<div>
									<label for="github-client-id" class="block text-xs font-medium text-gray-700">Client ID</label>
									<input id="github-client-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={githubClientId} placeholder="Iv1.abc123..." class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
								</div>
								<div>
									<label for="github-client-secret" class="block text-xs font-medium text-gray-700">
										Client Secret
										{#if githubSecretSet && !githubSecretDirty}
											<span class="ml-2 inline-flex items-center gap-1 rounded-full bg-green-50 px-2 py-0.5 text-[10px] font-medium text-green-700 border border-green-200">
												<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="2.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
												Encrypted in vault
											</span>
										{/if}
									</label>
									<input
										id="github-client-secret"
										type="password" autocomplete="new-password" data-1p-ignore data-lpignore="true" readonly onfocus={(e) => e.currentTarget.removeAttribute('readonly')}
										bind:value={githubClientSecret}
										oninput={() => githubSecretDirty = true}
										placeholder={githubSecretSet ? '•••••••••••••• (leave blank to keep current)' : 'secret_...'}
										class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									/>
								</div>
								<div class="rounded-lg bg-eurobase-50 border border-eurobase-100 p-3">
									<p class="text-xs font-medium text-eurobase-800">Setup instructions</p>
									<ol class="mt-1 text-xs text-eurobase-700 list-decimal list-inside space-y-1">
										<li>Go to <a href="https://github.com/settings/developers" target="_blank" rel="noopener" class="underline">GitHub Developer Settings</a></li>
										<li>Create a new OAuth App</li>
										<li>Set Authorization callback URL to:
											<code class="mt-1 block bg-eurobase-100 px-2 py-1 rounded text-[11px] break-all select-all">{projectCtx.project?.api_url}/v1/auth/oauth/github/callback</code>
										</li>
										<li>Copy the Client ID and Client Secret here</li>
									</ol>
								</div>
							</div>
						{/if}
					</div>

					<!-- LinkedIn OAuth -->
					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">LinkedIn</p>
								<p class="text-xs text-gray-500">Sign in with LinkedIn account</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={linkedinEnabled}
								onclick={() => linkedinEnabled = !linkedinEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {linkedinEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {linkedinEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if linkedinEnabled}
							<div class="mt-3 space-y-3">
								<div>
									<label for="linkedin-client-id" class="block text-xs font-medium text-gray-700">Client ID</label>
									<input id="linkedin-client-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={linkedinClientId} placeholder="77abc123def456" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
								</div>
								<div>
									<label for="linkedin-client-secret" class="block text-xs font-medium text-gray-700">
										Client Secret
										{#if linkedinSecretSet && !linkedinSecretDirty}
											<span class="ml-2 inline-flex items-center gap-1 rounded-full bg-green-50 px-2 py-0.5 text-[10px] font-medium text-green-700 border border-green-200">
												<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="2.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
												Encrypted in vault
											</span>
										{/if}
									</label>
									<input
										id="linkedin-client-secret"
										type="password" autocomplete="new-password" data-1p-ignore data-lpignore="true" readonly onfocus={(e) => e.currentTarget.removeAttribute('readonly')}
										bind:value={linkedinClientSecret}
										oninput={() => linkedinSecretDirty = true}
										placeholder={linkedinSecretSet ? '•••••••••••••• (leave blank to keep current)' : 'secret_...'}
										class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									/>
								</div>
								<div class="rounded-lg bg-eurobase-50 border border-eurobase-100 p-3">
									<p class="text-xs font-medium text-eurobase-800">Setup instructions</p>
									<ol class="mt-1 text-xs text-eurobase-700 list-decimal list-inside space-y-1">
										<li>Go to <a href="https://www.linkedin.com/developers/apps" target="_blank" rel="noopener" class="underline">LinkedIn Developer Portal</a></li>
										<li>Create a new app and request the "Sign In with LinkedIn using OpenID Connect" product</li>
										<li>Under OAuth 2.0 settings, add this as an authorized redirect URL:
											<code class="mt-1 block bg-eurobase-100 px-2 py-1 rounded text-[11px] break-all select-all">{projectCtx.project?.api_url}/v1/auth/oauth/linkedin/callback</code>
										</li>
										<li>Copy the Client ID and Client Secret here</li>
									</ol>
								</div>
							</div>
						{/if}
					</div>

					<!-- Apple OAuth -->
					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">Apple</p>
								<p class="text-xs text-gray-500">Sign in with Apple</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={appleEnabled}
								onclick={() => appleEnabled = !appleEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {appleEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {appleEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if appleEnabled}
							<div class="mt-3 space-y-3">
								<div>
									<label for="apple-client-id" class="block text-xs font-medium text-gray-700">Service ID (Client ID)</label>
									<input id="apple-client-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={appleClientId} placeholder="com.example.myapp" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
								</div>
								<div>
									<label for="apple-team-id" class="block text-xs font-medium text-gray-700">Team ID</label>
									<input id="apple-team-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={appleTeamId} placeholder="ABCDE12345" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
								</div>
								<div>
									<label for="apple-key-id" class="block text-xs font-medium text-gray-700">Key ID</label>
									<input id="apple-key-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={appleKeyId} placeholder="ABC123DEFG" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
								</div>
								<div>
									<label for="apple-private-key" class="block text-xs font-medium text-gray-700">
										Private Key (ES256 .p8 file contents)
										{#if appleSecretSet && !appleSecretDirty}
											<span class="ml-2 inline-flex items-center gap-1 rounded-full bg-green-50 px-2 py-0.5 text-[10px] font-medium text-green-700 border border-green-200">
												<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="2.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
												Encrypted in vault
											</span>
										{/if}
									</label>
									<textarea
										id="apple-private-key"
										autocomplete="off" spellcheck="false" autocapitalize="off" data-1p-ignore data-lpignore="true"
										bind:value={applePrivateKey}
										oninput={() => appleSecretDirty = true}
										rows="4"
										placeholder={appleSecretSet ? '•••••••••••••• (leave blank to keep current)' : '-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----'}
										class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									></textarea>
								</div>
								<div class="rounded-lg bg-eurobase-50 border border-eurobase-100 p-3">
									<p class="text-xs font-medium text-eurobase-800">Setup instructions</p>
									<ol class="mt-1 text-xs text-eurobase-700 list-decimal list-inside space-y-1">
										<li>Go to <a href="https://developer.apple.com/account/resources" target="_blank" rel="noopener" class="underline">Apple Developer Portal</a></li>
										<li>Register a Services ID (this is the Client ID)</li>
										<li>Enable "Sign In with Apple" and configure the return URL to:
											<code class="mt-1 block bg-eurobase-100 px-2 py-1 rounded text-[11px] break-all select-all">{projectCtx.project?.api_url}/v1/auth/oauth/apple/callback</code>
										</li>
										<li>Create a private key for Sign In with Apple — download the .p8 file</li>
										<li>Copy your Team ID (top-right of developer portal), the Key ID, and paste the private key contents here</li>
									</ol>
								</div>
								<div class="rounded-lg bg-amber-50 border border-amber-200 p-3">
									<p class="text-xs text-amber-700">Apple only sends the user's name on first authorization. If the user has already authorized your app, their name may not appear in Eurobase. Apple may also use a private relay email address.</p>
								</div>
							</div>
						{/if}
					</div>

					<!-- Microsoft / Office 365 OAuth -->
					<div class="rounded-lg border border-gray-200 px-4 py-3">
						<div class="flex items-center justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">Microsoft</p>
								<p class="text-xs text-gray-500">Sign in with Microsoft / Office 365 / Entra ID</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={microsoftEnabled}
								onclick={() => microsoftEnabled = !microsoftEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {microsoftEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {microsoftEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>
						{#if microsoftEnabled}
							<div class="mt-3 space-y-3">
								<div>
									<label for="microsoft-client-id" class="block text-xs font-medium text-gray-700">Application (client) ID</label>
									<input id="microsoft-client-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={microsoftClientId} placeholder="00000000-0000-0000-0000-000000000000" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors" />
								</div>
								<div>
									<label for="microsoft-tenant-id" class="block text-xs font-medium text-gray-700">
										Tenant ID
										<span class="ml-1 text-gray-400 font-normal">(leave blank for multi-tenant + personal accounts)</span>
									</label>
									<input id="microsoft-tenant-id" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={microsoftTenantId} placeholder="common  |  organizations  |  consumers  |  &lt;tenant-guid&gt;" class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors font-mono" />
									<p class="mt-1 text-xs text-gray-500">Use a specific tenant GUID to restrict sign-in to a single organisation (enterprise SSO).</p>
								</div>
								<div>
									<label for="microsoft-client-secret" class="block text-xs font-medium text-gray-700">
										Client secret
										{#if microsoftSecretSet && !microsoftSecretDirty}
											<span class="ml-2 inline-flex items-center gap-1 rounded-full bg-green-50 px-2 py-0.5 text-[10px] font-medium text-green-700 border border-green-200">
												<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="2.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
												Encrypted in vault
											</span>
										{/if}
									</label>
									<input
										id="microsoft-client-secret"
										type="password" autocomplete="new-password" data-1p-ignore data-lpignore="true" readonly onfocus={(e) => e.currentTarget.removeAttribute('readonly')}
										bind:value={microsoftClientSecret}
										oninput={() => microsoftSecretDirty = true}
										placeholder={microsoftSecretSet ? '•••••••••••••• (leave blank to keep current)' : 'Client secret value (not the secret ID)'}
										class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									/>
								</div>
								<div class="rounded-lg bg-eurobase-50 border border-eurobase-100 p-3">
									<p class="text-xs font-medium text-eurobase-800">Setup instructions</p>
									<ol class="mt-1 text-xs text-eurobase-700 list-decimal list-inside space-y-1">
										<li>Go to <a href="https://portal.azure.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade" target="_blank" rel="noopener" class="underline">Azure Portal → App registrations</a> and create a new registration</li>
										<li>Set the redirect URI (type: Web): your Eurobase API URL + <code class="bg-eurobase-100 px-1 rounded">/v1/auth/oauth/microsoft/callback</code></li>
										<li>Copy the <strong>Application (client) ID</strong> into the field above</li>
										<li>Copy the <strong>Directory (tenant) ID</strong> if restricting to one organisation, otherwise leave blank</li>
										<li>Under <em>Certificates &amp; secrets</em> → <em>New client secret</em>, copy the <strong>Value</strong> (not the Secret ID) into the field above</li>
										<li>Under <em>API permissions</em>, ensure the delegated permissions <code class="bg-eurobase-100 px-1 rounded">openid</code>, <code class="bg-eurobase-100 px-1 rounded">email</code>, <code class="bg-eurobase-100 px-1 rounded">profile</code>, <code class="bg-eurobase-100 px-1 rounded">offline_access</code> are granted</li>
									</ol>
								</div>
								<div class="rounded-lg bg-amber-50 border border-amber-200 p-3">
									<p class="text-xs text-amber-700">Sign-in redirects transit Microsoft infrastructure. User records and application data remain in Eurobase (Scaleway fr-par). For strict EU-only authentication, restrict to a single Entra tenant hosted in the EU geo.</p>
								</div>
							</div>
						{/if}
					</div>

					{#if googleEnabled || githubEnabled || linkedinEnabled || appleEnabled || microsoftEnabled}
						<div class="rounded-lg bg-blue-50 border border-blue-200 px-4 py-3">
							<p class="text-xs text-blue-700">Social login uses third-party providers only to verify user identity. No application data is shared. All user records remain in EU infrastructure.</p>
						</div>
					{/if}
				</div>
			</div>

			<!-- Settings -->
			<div>
				<h3 class="text-sm font-semibold text-gray-900">Session Settings</h3>
				<div class="mt-3 space-y-4">
					<div>
						<label for="session-dur" class="block text-sm font-medium text-gray-700">Session duration</label>
						<select
							id="session-dur"
							bind:value={sessionDuration}
							class="mt-1.5 block w-48 rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						>
							{#each sessionOptions as opt}
								<option value={opt.value}>{opt.label}</option>
							{/each}
						</select>
					</div>

					<div>
						<label for="redirect-urls" class="block text-sm font-medium text-gray-700">Allowed redirect URLs</label>
						<p class="text-xs text-gray-400 mt-0.5">URLs where users can be redirected after authentication (e.g. email verification, password reset, OAuth callbacks). Add one URL per line. Include both your development and production URLs. Must include scheme and host (e.g. https://myapp.com/callback).</p>
						<textarea
							id="redirect-urls"
							bind:value={redirectUrls}
							rows="3"
							placeholder="http://localhost:3000&#10;https://myapp.com"
							class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						></textarea>
					</div>

					<div>
						<label for="cors-origins" class="block text-sm font-medium text-gray-700">Allowed CORS origins</label>
						<p class="text-xs text-gray-400 mt-0.5">Browser origins permitted to call this project's API. One per line, in the form <code class="bg-gray-100 border border-gray-200 rounded px-1">scheme://host[:port]</code> with no path or trailing slash (e.g. <code class="bg-gray-100 border border-gray-200 rounded px-1">http://localhost:3000</code>, <code class="bg-gray-100 border border-gray-200 rounded px-1">https://app.example.com</code>). Eurobase platform origins (<code class="bg-gray-100 border border-gray-200 rounded px-1">*.eurobase.app</code>) are always allowed — this list is additive for your own apps. Leave empty if you only call the API from a server.</p>
						<p class="text-xs text-gray-400 mt-1">💡 <strong>Local dev on a shifting port?</strong> Add <code class="bg-gray-100 border border-gray-200 rounded px-1">http://localhost:*</code> to match any port. Also works for <code class="bg-gray-100 border border-gray-200 rounded px-1">http://127.0.0.1:*</code> and <code class="bg-gray-100 border border-gray-200 rounded px-1">http://[::1]:*</code> — each spelling is a distinct browser origin, so add whichever your tool uses. Wildcards are loopback-only; a non-loopback host with <code class="bg-gray-100 border border-gray-200 rounded px-1">:*</code> is rejected.</p>
						<textarea
							id="cors-origins"
							bind:value={corsOrigins}
							rows="3"
							placeholder="http://localhost:*&#10;https://app.example.com"
							class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						></textarea>
					</div>

					<!-- Name shown in auth emails -->
					<div class="mt-4">
						<label for="app-name" class="block text-sm font-medium text-gray-700">App name in emails</label>
						<p class="text-xs text-gray-400 mt-0.5">Shown to your users in sign-in, confirmation and password emails. Leave empty to use the project name ({projectCtx.project?.name}).</p>
						<input
							id="app-name"
							type="text"
							maxlength="60"
							bind:value={appName}
							placeholder={projectCtx.project?.name ?? 'My App'}
							class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						/>
					</div>

					<!-- Default language of auth emails -->
					<div class="mt-4">
						<label for="email-locale" class="block text-sm font-medium text-gray-700">Default email language</label>
						<p class="text-xs text-gray-400 mt-0.5">Each user gets auth emails in the language stored for them (from your app's <code class="bg-gray-100 rounded px-1">locale</code>). Otherwise: <strong>Automatic</strong> uses their browser's language, a chosen language is used for everyone. Custom email templates can be written per language in the Email Templates tab.</p>
						<select
							id="email-locale"
							bind:value={emailLocale}
							class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						>
							<option value="">Automatic (browser language, else English)</option>
							<option value="en">English</option>
							<option value="de">Deutsch</option>
							<option value="fr">Français</option>
							<option value="nl">Nederlands</option>
							<option value="sv">Svenska</option>
							<option value="es">Español</option>
							<option value="nb">Norsk (bokmål)</option>
						</select>
					</div>

					<!-- Welcome email -->
					<div class="mt-4 flex items-start justify-between gap-4">
						<div>
							<p class="text-sm font-medium text-gray-700">Send a welcome email</p>
							<p class="text-xs text-gray-400 mt-0.5">Once to each new user, when their account is ready: right after sign-up, or when they confirm their email address if confirmation is required, and on their first sign-in with a social provider. Uses the Welcome template (Email Templates tab). Users who are already confirmed, suspended users, users without an email address and users you add as confirmed don't get it. Without email confirmation, it goes to whatever address someone signs up with, so turn on confirmation if you want it to reach proven addresses only.</p>
						</div>
						<button
							type="button"
							role="switch"
							aria-checked={sendWelcomeEmail}
							aria-label="Send a welcome email"
							onclick={() => sendWelcomeEmail = !sendWelcomeEmail}
							class="relative mt-0.5 inline-flex h-5 w-9 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {sendWelcomeEmail ? 'bg-eurobase-600' : 'bg-gray-200'}"
						>
							<span class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {sendWelcomeEmail ? 'translate-x-4' : 'translate-x-0'}"></span>
						</button>
					</div>

					<!-- Email-flow redirect URLs (#260, part of #257) -->
					<div class="mt-4 rounded-lg border border-gray-200 bg-gray-50 p-4">
						<h3 class="text-sm font-semibold text-gray-900">Email-flow redirect URLs</h3>
						<p class="mt-1 text-xs text-gray-500">
							Where the verification / password-reset / magic-link emails send your users. Each URL must appear in the <strong>Allowed redirect URLs</strong> list above (same allowlist). Your app reads the <code class="bg-white border border-gray-200 rounded px-1">?token=...</code> query parameter and calls the matching SDK method (<code class="bg-white border border-gray-200 rounded px-1">eb.auth.verifyEmail</code>, <code class="bg-white border border-gray-200 rounded px-1">eb.auth.resetPassword</code>, <code class="bg-white border border-gray-200 rounded px-1">eb.auth.signInWithMagicLink</code>). Leave blank if you're not using that flow.
						</p>

						<div class="mt-3 space-y-3">
							<div>
								<label for="verify-url" class="block text-xs font-medium text-gray-700">Email verification URL {#if requireEmailConfirmation}<span class="text-red-600">*</span>{/if}</label>
								<input
									id="verify-url"
									type="url"
									bind:value={emailVerificationUrl}
									placeholder="https://yourapp.example/verify"
									class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-1.5 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
								/>
								{#if requireEmailConfirmation && !emailVerificationUrl.trim()}
									<p class="mt-1 text-xs text-red-600">Required — email confirmation is enabled above.</p>
								{/if}
							</div>

							<div>
								<label for="reset-url" class="block text-xs font-medium text-gray-700">Password reset URL</label>
								<input
									id="reset-url"
									type="url"
									bind:value={passwordResetUrl}
									placeholder="https://yourapp.example/reset-password"
									class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-1.5 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
								/>
							</div>

							<div>
								<label for="magic-url" class="block text-xs font-medium text-gray-700">Magic link URL {#if magicLinkEnabled}<span class="text-amber-600">*</span>{/if}</label>
								<input
									id="magic-url"
									type="url"
									bind:value={magicLinkUrl}
									placeholder="https://yourapp.example/magic-link"
									class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-1.5 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
								/>
								{#if magicLinkEnabled && !magicLinkUrl.trim()}
									<p class="mt-1 text-xs text-amber-600">Recommended — magic link auth is enabled but requests will silently no-op until this is set.</p>
								{/if}
							</div>
						</div>
					</div>
				</div>
			</div>
		</div>

		<div class="mt-8">
			<button
				onclick={handleSave}
				disabled={saving}
				class="inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-5 py-2.5 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer"
			>
				{#if saving}
					<svg class="h-4 w-4 animate-spin" fill="none" viewBox="0 0 24 24">
						<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
						<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
					</svg>
					Saving...
				{:else}
					Save Changes
				{/if}
			</button>
		</div>
	{/if}

	<!-- Email Templates Tab -->
	{#if activeTab === 'templates'}
		<div class="mt-6 space-y-4">
			{#if templatesPlanAllowed === false}
				<div class="rounded-lg border border-eurobase-200 bg-eurobase-50 px-4 py-3 text-sm text-gray-800">
					<p class="font-medium">Custom email templates are part of the Pro plan.</p>
					<p class="mt-1 text-xs text-gray-600">
						On this plan, auth emails use Eurobase's default templates. Templates saved earlier are kept and used again after an upgrade. <a href="/billing" class="font-medium text-eurobase-700 hover:underline">Upgrade the project</a> to use your own.
					</p>
				</div>
			{/if}
			{#if templatesPlanAllowed === false}
				<!-- Off-plan: the notice only — templates can't be saved or used
				     on this plan. -->
			{:else if templatesLoading || !planChecked}
				<p class="text-sm text-gray-500">Loading templates...</p>
			{:else if editingType}
				<!-- Template editor -->
				{@const typeLabel = templateTypes.find(t => t.type === editingType)?.label ?? editingType}
				<div class="space-y-4">
					<div class="flex items-center justify-between">
						<h3 class="text-sm font-semibold text-gray-900">Editing: {typeLabel} <span class="font-normal text-gray-500">({editingLocale ? languageName(editingLocale) : 'all languages'})</span></h3>
						<button onclick={cancelEditing} class="text-sm text-gray-500 hover:text-gray-700 cursor-pointer">Cancel</button>
					</div>

					<!-- Variable reference -->
					<div class="rounded-lg bg-gray-50 border border-gray-200 px-4 py-3">
						<p class="text-xs font-medium text-gray-600 mb-2">Template variables — automatically replaced when the email is sent (click to copy):</p>
						<div class="flex flex-wrap gap-2 mb-2">
							{#each templateVars as v}
								<button
									type="button"
									onclick={() => { navigator.clipboard.writeText(v); }}
									title="Click to copy"
									class="text-xs bg-white border border-gray-200 rounded px-2 py-0.5 text-gray-700 font-mono cursor-pointer hover:bg-eurobase-50 hover:border-eurobase-300 transition-colors"
								>{v}</button>
							{/each}
						</div>
						<div class="text-[11px] text-gray-400 space-y-0.5">
							<p><strong class="text-gray-500">UserEmail</strong> — the end-user's email address</p>
							<p><strong class="text-gray-500">ProjectName</strong> — the app name in emails (Settings tab), or your project name</p>
							<p><strong class="text-gray-500">ActionURL</strong> — the verification or reset link (auto-generated with token)</p>
							<p><strong class="text-gray-500">ExpiresIn</strong> — how long the link is valid (e.g. "24 hours")</p>
						</div>
					</div>

					<div>
						<label for="tpl-subject" class="block text-sm font-medium text-gray-700">Subject</label>
						<input
							id="tpl-subject"
							type="text"
							bind:value={editSubject}
							class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						/>
					</div>

					<div>
						<label for="tpl-body" class="block text-sm font-medium text-gray-700">HTML Body</label>
						<textarea
							id="tpl-body"
							bind:value={editBodyHtml}
							rows="16"
							class="mt-1 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm font-mono bg-gray-900 text-green-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						></textarea>
					</div>

					<div class="flex items-center gap-3">
						<button
							onclick={saveTemplate}
							disabled={templateSaving}
							class="inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 transition-colors disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer"
						>
							{templateSaving ? 'Saving...' : 'Save Template'}
						</button>
						<button
							onclick={previewTemplate}
							class="inline-flex items-center rounded-lg border border-gray-300 px-4 py-2 text-sm font-medium text-gray-700 shadow-sm hover:bg-gray-50 transition-colors cursor-pointer"
						>
							Preview
						</button>
					</div>

					{#if previewHtml}
						<div class="space-y-2">
							<h4 class="text-sm font-medium text-gray-700">Preview</h4>
							<p class="text-xs text-gray-500">Subject: {previewSubject}</p>
							<div class="rounded-lg border border-gray-200 overflow-hidden">
								{@html previewHtml}
							</div>
						</div>
					{/if}
				</div>
			{:else}
				<!-- Language of the templates shown -->
				<div class="rounded-lg border border-gray-200 bg-gray-50 px-4 py-3">
					<label for="tpl-locale" class="block text-sm font-medium text-gray-700">Language</label>
					<select
						id="tpl-locale"
						bind:value={templateLocale}
						onchange={() => loadTemplates()}
						class="mt-1 block w-full max-w-xs rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
					>
						<option value="">All languages</option>
						{#each Object.entries(EMAIL_LANGUAGE) as [code, name]}
							<option value={code}>{name}</option>
						{/each}
					</select>
					<p class="mt-2 text-xs text-gray-500">
						Each user gets an email in their language (see <button type="button" class="text-eurobase-600 hover:underline cursor-pointer" onclick={() => activeTab = 'settings'}>Default email language</button>): your template in that language if you wrote one, else your template for all languages, else Eurobase's default template in their language.
						{#if !templateLocale}Remove the template for all languages to use the default translations for languages you haven't written.{/if}
					</p>
				</div>
				<!-- Template list -->
				{#each templateTypes as tt}
					{@const tmpl = templates.find(t => t.template_type === tt.type)}
					<div class="rounded-lg border border-gray-200 px-4 py-4">
						<div class="flex items-start justify-between">
							<div>
								<p class="text-sm font-medium text-gray-900">{tt.label}</p>
								<p class="text-xs text-gray-500 mt-0.5">{templateStatus(tmpl)}</p>
								{#if tmpl}
									<p class="text-xs text-gray-400 mt-1">Subject: {tmpl.subject}</p>
									{#if !templateLocale && tmpl.custom_locales.length > 0}
										<p class="text-xs text-gray-400 mt-0.5">Own versions: {tmpl.custom_locales.map(languageName).join(', ')}</p>
									{/if}
								{/if}
								{#if tt.type === 'welcome' && !(projectCtx.project?.auth_config?.send_welcome_email)}
									<p class="text-xs text-amber-600 mt-0.5">Not sent: switch on "Send a welcome email" in Settings.</p>
								{/if}
							</div>
							<div class="flex items-center gap-2">
								{#if emailConfigured}
									<button
										onclick={() => sendTestEmail(tt.type)}
										disabled={testSendingType !== null}
										title="Sends test email to your account email"
										class="text-xs text-gray-500 hover:text-gray-700 cursor-pointer disabled:opacity-50"
									>
										{testSendingType === tt.type ? 'Sending...' : 'Send Test'}
									</button>
								{/if}
								{#if hasOwnVersion(tmpl)}
									<button
										onclick={() => resetTemplate(tt.type)}
										title={templateLocale ? `Remove the ${languageName(templateLocale)} version` : 'Remove the template for all languages'}
										class="text-xs text-red-500 hover:text-red-700 cursor-pointer"
									>
										Reset
									</button>
								{/if}
								<button
									onclick={() => tmpl && startEditing(tmpl)}
									class="text-xs text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer"
								>
									Edit
								</button>
							</div>
						</div>
					</div>
				{/each}
			{/if}
		</div>
	{/if}

	<!-- Rate Limits Tab (#229 / umbrella #224) -->
	{#if activeTab === 'rate_limits'}
		<div class="mt-6 space-y-6 max-w-2xl">
			<div>
				<h3 class="text-sm font-semibold text-gray-900">Rate Limits</h3>
				<p class="mt-1 text-xs text-gray-500">
					Safeguard against bursts of incoming traffic to prevent abuse and protect your project's email/SMS budget. Empty fields use the platform default shown in the placeholder.
				</p>
			</div>

			<div class="rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 text-xs text-amber-800">
				<strong>Launch or migration day?</strong> When many users sign up or sign in at once, set sign-up / sign-in to <strong>30</strong> and token verification to <strong>150</strong> (the maximums) beforehand.
			</div>

			<!-- BYO-SMTP interaction. The one thing custom SMTP actually
			     bypasses is the platform email-delivery ceiling (currently
			     hidden pending #235). Everything shown below is per-IP
			     anti-abuse or SMS — none of it is affected by SMTP choice.
			     Spell that out so a customer configuring BYO SMTP for
			     high-volume auth emails doesn't wonder why the per-IP
			     throttles below are still there. -->
			<div class="rounded-md border border-blue-200 bg-blue-50 px-4 py-3 text-xs text-blue-900">
				<div class="flex items-start gap-2">
					<svg class="w-4 h-4 shrink-0 mt-0.5" viewBox="0 0 20 20" fill="currentColor" aria-hidden="true"><path fill-rule="evenodd" d="M18 10a8 8 0 11-16 0 8 8 0 0116 0zm-7-4a1 1 0 11-2 0 1 1 0 012 0zM9 9a1 1 0 000 2v3a1 1 0 001 1h1a1 1 0 100-2v-3a1 1 0 00-1-1H9z" clip-rule="evenodd" /></svg>
					<div>
						<div class="font-medium">Using <a href="#smtp" onclick={() => (activeTab = 'smtp')} class="underline">custom SMTP</a>?</div>
						<div class="mt-1 leading-snug">
							Auth emails (verification, password reset, magic link) route through your SMTP provider —
							<strong>your provider's limits apply, not ours</strong>. The per-IP throttles below still apply
							as anti-abuse safeguards on the signup / signin / verify endpoints, and SMS is a separate channel with its own cap.
						</div>
					</div>
				</div>
			</div>

			<!-- Rate limit fields, modeled on the Supabase Rate Limits page -->
			<div class="rounded-lg border border-gray-200 bg-white divide-y divide-gray-200">

				<!-- Emails / hour is hidden until enforcement lands with
				     BYO-SMTP (#235). The rlEmailsPerHour state variable
				     is still loaded + saved so an existing project's
				     stored value isn't clobbered on the next save
				     (round-trip parity preserved). -->

				<!-- SMS / hour -->
				<div class="flex items-start gap-4 p-4">
					<div class="flex-1">
						<label for="rl-sms" class="text-sm font-medium text-gray-900">Rate limit for sending SMS messages</label>
						<p class="mt-0.5 text-xs text-gray-500">
							Number of SMS one-time codes that can be sent per hour from your project. Over-quota sends are silently skipped server-side; the operator log shows the cap-hit.
							<span class="block mt-0.5 text-gray-400">Max {MAX_RATE_LIMITS.sms_per_hour} — contact support for enterprise headroom.</span>
						</p>
					</div>
					<div class="flex items-center gap-2 shrink-0">
						<input
							id="rl-sms"
							type="number"
							min="0"
							max={MAX_RATE_LIMITS.sms_per_hour}
							bind:value={rlSmsPerHour}
							placeholder={String(DEFAULT_RATE_LIMITS.sms_per_hour)}
							class="w-24 rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600"
						/>
						<span class="text-xs text-gray-500">sms/h</span>
					</div>
				</div>

				<!-- Token refresh / 5 min / IP -->
				<div class="flex items-start gap-4 p-4">
					<div class="flex-1">
						<label for="rl-refresh" class="text-sm font-medium text-gray-900">Rate limit for token refreshes</label>
						<p class="mt-0.5 text-xs text-gray-500">
							Number of <code class="text-[11px] bg-gray-100 px-1 rounded">/v1/auth/refresh</code> calls allowed in a 5-minute interval per IP address. Higher because legitimate SDK clients refresh proactively.
							<span class="block mt-0.5 text-gray-400">Max {MAX_RATE_LIMITS.token_refresh_per_5min_per_ip}.</span>
						</p>
						{#if parseIntOrUndef(rlTokenRefresh)}
							<p class="mt-0.5 text-[11px] text-gray-400">≈ {(parseIntOrUndef(rlTokenRefresh) ?? 0) * 12} requests/hour</p>
						{/if}
					</div>
					<div class="flex items-center gap-2 shrink-0">
						<input
							id="rl-refresh"
							type="number"
							min="0"
							max={MAX_RATE_LIMITS.token_refresh_per_5min_per_ip}
							bind:value={rlTokenRefresh}
							placeholder={String(DEFAULT_RATE_LIMITS.token_refresh_per_5min_per_ip)}
							class="w-24 rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600"
						/>
						<span class="text-xs text-gray-500">/5 min</span>
					</div>
				</div>

				<!-- Token verification / 5 min / IP -->
				<div class="flex items-start gap-4 p-4">
					<div class="flex-1">
						<label for="rl-verify" class="text-sm font-medium text-gray-900">Rate limit for token verifications</label>
						<p class="mt-0.5 text-xs text-gray-500">
							Number of OTP, magic-link, and email-verify attempts allowed in a 5-minute interval per IP. Throttles brute-force against 6-digit phone OTPs.
							<span class="block mt-0.5 text-gray-400">Max {MAX_RATE_LIMITS.token_verification_per_5min_per_ip}.</span>
						</p>
						{#if parseIntOrUndef(rlTokenVerify)}
							<p class="mt-0.5 text-[11px] text-gray-400">≈ {(parseIntOrUndef(rlTokenVerify) ?? 0) * 12} requests/hour</p>
						{/if}
					</div>
					<div class="flex items-center gap-2 shrink-0">
						<input
							id="rl-verify"
							type="number"
							min="0"
							max={MAX_RATE_LIMITS.token_verification_per_5min_per_ip}
							bind:value={rlTokenVerify}
							placeholder={String(DEFAULT_RATE_LIMITS.token_verification_per_5min_per_ip)}
							class="w-24 rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600"
						/>
						<span class="text-xs text-gray-500">/5 min</span>
					</div>
				</div>

				<!-- Sign-up + sign-in / 5 min / IP -->
				<div class="flex items-start gap-4 p-4">
					<div class="flex-1">
						<label for="rl-signup" class="text-sm font-medium text-gray-900">Rate limit for sign-ups and sign-ins</label>
						<p class="mt-0.5 text-xs text-gray-500">
							Combined volume cap on signup and signin requests per IP, per 5 minutes. The per-account brute-force counter (signin failures by email) is a separate axis at platform defaults.
							<span class="block mt-0.5 text-gray-400">Max {MAX_RATE_LIMITS.signup_signin_per_5min_per_ip} — keeps a single IP from bot-farming mass account creation.</span>
						</p>
						{#if parseIntOrUndef(rlSignupSignin)}
							<p class="mt-0.5 text-[11px] text-gray-400">≈ {(parseIntOrUndef(rlSignupSignin) ?? 0) * 12} requests/hour</p>
						{/if}
					</div>
					<div class="flex items-center gap-2 shrink-0">
						<input
							id="rl-signup"
							type="number"
							min="0"
							max={MAX_RATE_LIMITS.signup_signin_per_5min_per_ip}
							bind:value={rlSignupSignin}
							placeholder={String(DEFAULT_RATE_LIMITS.signup_signin_per_5min_per_ip)}
							class="w-24 rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600"
						/>
						<span class="text-xs text-gray-500">/5 min</span>
					</div>
				</div>

			</div>

			<!-- IP Address Forwarding -->
			<div>
				<h3 class="text-sm font-semibold text-gray-900">IP Address Forwarding</h3>
				<p class="mt-1 text-xs text-gray-500">Control how the rate limiter determines the source IP address.</p>
			</div>

			<div class="rounded-lg border border-gray-200 bg-white p-4">
				<div class="flex items-start gap-4">
					<div class="flex-1">
						<label for="rl-trust-proxy" class="text-sm font-medium text-gray-900">Trust X-Forwarded-For</label>
						<p class="mt-0.5 text-xs text-gray-500">
							When <strong>on</strong>, the limiter picks the <code class="text-[11px] bg-gray-100 px-1 rounded">X-Forwarded-For</code> entry at index <code class="text-[11px] bg-gray-100 px-1 rounded">len(entries) − trusted_proxy_hops</code> (the real client IP written by the last trusted hop). Anything to the left of that index is caller-controlled and discarded — safe against header forgery.
						</p>
						<p class="mt-0.5 text-xs text-gray-500">
							When <strong>off</strong> (default), the limiter uses the connection's address.
						</p>
						<p class="mt-0.5 text-xs text-amber-700">
							Leave it off unless Eurobase support asks you to turn it on.
						</p>
					</div>
					<div class="shrink-0 pt-1">
						<button
							id="rl-trust-proxy"
							onclick={() => { rlTrustProxy = !rlTrustProxy; rlTrustProxyTouched = true; }}
							role="switch"
							aria-checked={rlTrustProxy}
							class="relative inline-flex h-6 w-11 items-center rounded-full transition-colors {rlTrustProxy ? 'bg-eurobase-600' : 'bg-gray-300'}"
						>
							<span class="inline-block h-4 w-4 transform rounded-full bg-white transition-transform {rlTrustProxy ? 'translate-x-6' : 'translate-x-1'}"></span>
						</button>
					</div>
				</div>
			</div>

			<div class="flex justify-end">
				<button
					type="button"
					onclick={handleSaveRateLimits}
					disabled={rlSaving}
					class="rounded-md bg-eurobase-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-eurobase-700 disabled:opacity-60 disabled:cursor-not-allowed transition-colors"
				>
					{rlSaving ? 'Saving…' : 'Save changes'}
				</button>
			</div>
		</div>
	{/if}

	<!-- Email log Tab (000135) -->
	{#if activeTab === 'email_log'}
		<div class="mt-6 space-y-4">
			<div class="flex items-start justify-between gap-4">
				<div>
					<h3 class="text-sm font-semibold text-gray-900">Email log</h3>
					<p class="mt-1 text-xs text-gray-500 max-w-2xl">
						Every confirmation, password-reset and magic-link request, and what happened to it. The auth API answers “OK” either way, so it never reveals which addresses have accounts — this is where you see whether an email actually went out, and why not. Addresses are shortened; entries are kept {emailLogRetention} days.
					</p>
				</div>
				<button
					onclick={loadEmailLog}
					disabled={emailLogLoading}
					class="shrink-0 rounded-md border border-gray-200 px-3 py-1.5 text-xs font-medium text-gray-600 hover:bg-gray-50 disabled:opacity-50 cursor-pointer"
				>{emailLogLoading ? 'Loading…' : 'Refresh'}</button>
			</div>

			{#if emailLogError}
				<div class="rounded-lg bg-red-50 border border-red-200 px-4 py-3 text-sm text-red-700">{emailLogError}</div>
			{:else if emailLogLoading && emailLog.length === 0}
				<div class="text-sm text-gray-500">Loading…</div>
			{:else if emailLog.length === 0}
				<div class="rounded-lg border border-dashed border-gray-200 px-4 py-8 text-center text-sm text-gray-500">No auth emails requested in the last {emailLogRetention} days.</div>
			{:else}
				<div class="overflow-x-auto rounded-lg border border-gray-200">
					<table class="min-w-full divide-y divide-gray-200 text-xs">
						<thead class="bg-gray-50 text-left text-gray-500">
							<tr>
								<th class="px-3 py-2 font-medium">Time</th>
								<th class="px-3 py-2 font-medium">Email</th>
								<th class="px-3 py-2 font-medium">To</th>
								<th class="px-3 py-2 font-medium">Result</th>
								<th class="px-3 py-2 font-medium">Details</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-gray-100 bg-white">
							{#each emailLog as e (e.id)}
								<tr class="align-top">
									<td class="px-3 py-2 whitespace-nowrap text-gray-500">{new Date(e.created_at).toLocaleString()}</td>
									<td class="px-3 py-2 whitespace-nowrap text-gray-900">{FLOW_LABELS[e.flow] ?? e.flow}</td>
									<td class="px-3 py-2 whitespace-nowrap font-mono text-gray-700">{e.recipient}</td>
									<td class="px-3 py-2 whitespace-nowrap">
										{#if e.outcome === 'sent'}
											<span class="rounded-full bg-emerald-100 px-2 py-0.5 font-medium text-emerald-700">Sent</span>
										{:else if e.outcome === 'skipped'}
											<span class="rounded-full bg-gray-100 px-2 py-0.5 font-medium text-gray-700">Not sent</span>
										{:else}
											<span class="rounded-full bg-red-100 px-2 py-0.5 font-medium text-red-700">Failed</span>
										{/if}
									</td>
									<td class="px-3 py-2 text-gray-700">
										{emailLogExplanation(e)}
										{#if e.message_id}<div class="mt-0.5 font-mono text-[11px] text-gray-400">id {e.message_id}</div>{/if}
									</td>
								</tr>
							{/each}
						</tbody>
					</table>
				</div>
				<p class="text-xs text-gray-500">“Sent” means the email service accepted the message. If it still doesn't arrive, check the recipient's spam folder, then ask their mail provider — include the time and id.</p>
			{/if}
		</div>
	{/if}

	<!-- SMTP Tab (#235 Part 1, BYO custom SMTP) -->
	{#if activeTab === 'smtp'}
		<div class="mt-6 space-y-6 max-w-2xl">
			<div>
				<h3 class="text-sm font-semibold text-gray-900">Custom SMTP sender</h3>
				<p class="mt-1 text-xs text-gray-500">
					Bring your own SMTP provider for auth emails (verification, password reset, magic link). When configured + verified, this project's emails route through your provider instead of the shared Eurobase sender — useful for higher deliverability and owning your sender reputation. Leave blank to keep using the platform sender.
				</p>
			</div>

			{#if smtpPlanAllowed === false}
				<div class="rounded-lg border border-eurobase-200 bg-eurobase-50 px-4 py-3 text-sm text-gray-800">
					<p class="font-medium">Custom SMTP is part of the Pro plan.</p>
					<p class="mt-1 text-xs text-gray-600">
						On this plan, auth emails go out through Eurobase's sender. <a href="/billing" class="font-medium text-eurobase-700 hover:underline">Upgrade the project</a> to send them from your own SMTP server.
						{#if smtpExisting}After upgrading, run a test send to use the sender saved earlier.{/if}
					</p>
				</div>
			{/if}

			{#if smtpNotice}
				<div class="rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 text-xs text-amber-800">{smtpNotice}</div>
			{/if}

			{#if smtpLoading}
				<div class="text-sm text-gray-500">Loading…</div>
			{:else if smtpPlanAllowed === false}
				<!-- Off-plan: no settings form (nothing here can be used on this
				     plan); only a sender saved earlier can be removed. -->
				{#if smtpExisting}
					<div class="flex items-center justify-between gap-4 rounded-lg border border-gray-200 bg-gray-50 p-4 text-xs text-gray-700">
						<span>A sender saved earlier (<span class="font-mono">{smtpExisting.host}</span>) is kept but not used on this plan.</span>
						<button type="button" onclick={handleDeleteSmtp} disabled={smtpSaving}
							class="shrink-0 rounded-md border border-gray-300 px-3 py-1.5 font-medium text-gray-700 hover:bg-white disabled:opacity-50 cursor-pointer">Remove</button>
					</div>
				{/if}
				{#if smtpSaveMessage}<div class="text-xs text-emerald-700">{smtpSaveMessage}</div>{/if}
				{#if smtpSaveError}<div class="text-xs text-red-700">{smtpSaveError}</div>{/if}
			{:else}
				{#if smtpExisting}
					<div class="rounded-lg border border-gray-200 bg-gray-50 p-4 text-xs space-y-1.5">
						<div class="flex items-center gap-2">
							{#if smtpExisting.verified_at}
								<span class="inline-flex items-center gap-1.5 rounded-full bg-emerald-100 text-emerald-700 px-2 py-0.5 font-medium">
									<span class="w-1.5 h-1.5 rounded-full bg-emerald-500"></span>
									Verified
								</span>
								<span class="text-gray-500">Last verified {new Date(smtpExisting.verified_at).toLocaleString()}</span>
							{:else}
								<span class="inline-flex items-center gap-1.5 rounded-full bg-amber-100 text-amber-800 px-2 py-0.5 font-medium">
									<span class="w-1.5 h-1.5 rounded-full bg-amber-500"></span>
									Not verified
								</span>
								<span class="text-gray-500">Run a test send below — the project keeps using the platform sender until then.</span>
							{/if}
						</div>
						{#if smtpExisting.last_error}
							<div class="text-red-700 mt-1">
								<span class="font-medium">Last error:</span> {smtpExisting.last_error}
								{#if smtpExisting.last_error_at}
									<span class="text-gray-500">· {new Date(smtpExisting.last_error_at).toLocaleString()}</span>
								{/if}
							</div>
						{/if}
						{#if smtpExisting.sovereignty_warning}
							<div class="text-amber-800 mt-1">⚠ {smtpExisting.sovereignty_warning}</div>
						{/if}
					</div>
				{/if}

				<div class="rounded-lg border border-gray-200 bg-white divide-y divide-gray-200">
					<div class="p-4 space-y-3">
						<div class="grid grid-cols-3 gap-3">
							<div class="col-span-2">
								<label for="smtp-host" class="block text-xs font-medium text-gray-700 mb-1">Host</label>
								<input id="smtp-host" type="text" bind:value={smtpHost} placeholder="smtp.example.com"
									class="w-full rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600" />
							</div>
							<div>
								<label for="smtp-port" class="block text-xs font-medium text-gray-700 mb-1">Port</label>
								<!-- Only the submission ports the gateway accepts (internal/email/smtp.go allowedSMTPPorts). -->
								<select id="smtp-port" bind:value={smtpPort}
									onchange={() => (smtpEncryption = smtpPort === '465' ? 'tls' : 'starttls')}
									class="w-full rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600">
									{#if !SMTP_PORTS.includes(smtpPort)}
										<option value={smtpPort}>{smtpPort} (not accepted, choose another)</option>
									{/if}
									<option value="587">587 (STARTTLS)</option>
									<option value="465">465 (TLS)</option>
									<option value="2525">2525 (STARTTLS)</option>
								</select>
								{#if smtpPortBlocked}
									<p class="mt-1 text-xs text-amber-700">
										Port {smtpPort} is blocked by our hosting provider right now.{#if smtpOpenPort} Use {smtpOpenPort} with STARTTLS if your provider offers it.{/if}
									</p>
								{/if}
							</div>
						</div>
						<div>
							<label for="smtp-encryption" class="block text-xs font-medium text-gray-700 mb-1">Encryption</label>
							<select id="smtp-encryption" bind:value={smtpEncryption}
								class="w-full rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600">
								<!-- While 465/587 are blocked, the open port (2525) comes first. -->
								<option value="starttls">STARTTLS (port {smtpOpenPort ? `${smtpOpenPort} or 587` : '587 or 2525'}, recommended)</option>
								<option value="tls">TLS / SMTPS (port 465)</option>
							</select>
						</div>
					</div>

					<div class="p-4 space-y-3">
						<div>
							<label for="smtp-username" class="block text-xs font-medium text-gray-700 mb-1">Username</label>
							<input id="smtp-username" type="text" autocomplete="off" data-1p-ignore data-lpignore="true" bind:value={smtpUsername} placeholder="apikey or you@example.com"
								class="w-full rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600" />
						</div>
						<div>
							<label for="smtp-password" class="block text-xs font-medium text-gray-700 mb-1">
								Password
								{#if smtpExisting?.has_password}
									<span class="text-gray-400 font-normal">(leave blank to keep the saved one — unless you change host, port or username)</span>
								{/if}
							</label>
							<input id="smtp-password" type="password" autocomplete="new-password" data-1p-ignore data-lpignore="true" readonly onfocus={(e) => e.currentTarget.removeAttribute('readonly')} bind:value={smtpPassword} placeholder={smtpExisting?.has_password ? '••••••••' : 'SMTP password'}
								class="w-full rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600" />
							<p class="mt-1 text-[11px] text-gray-500">Stored encrypted at rest with your project's per-tenant key. Never returned by the API after save.</p>
						</div>
					</div>

					<div class="p-4 space-y-3">
						<div>
							<label for="smtp-from-email" class="block text-xs font-medium text-gray-700 mb-1">From address</label>
							<input id="smtp-from-email" type="email" bind:value={smtpFromEmail} placeholder="noreply@yourdomain.com"
								class="w-full rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600" />
						</div>
						<div>
							<label for="smtp-from-name" class="block text-xs font-medium text-gray-700 mb-1">From name <span class="text-gray-400 font-normal">(optional)</span></label>
							<input id="smtp-from-name" type="text" bind:value={smtpFromName} placeholder="Your Product"
								class="w-full rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600" />
						</div>
					</div>
				</div>

				<div class="flex items-center justify-between gap-3">
					{#if smtpExisting}
						<button type="button" onclick={handleDeleteSmtp} disabled={smtpSaving}
							class="rounded-md px-3 py-1.5 text-sm text-red-600 hover:bg-red-50 disabled:opacity-50 transition-colors">
							Disconnect
						</button>
					{:else}
						<div></div>
					{/if}
					<div class="flex items-center gap-2">
						<button type="button" onclick={handleSaveSmtp} disabled={smtpSaving || smtpTesting}
							class="rounded-md border border-gray-300 px-4 py-2 text-sm font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-60 disabled:cursor-not-allowed transition-colors">
							{smtpSaving ? 'Saving…' : 'Save'}
						</button>
						<button type="button" onclick={handleSaveAndTestSmtp} disabled={smtpSaving || smtpTesting || !smtpFromEmail.trim()}
							title="Saves the settings and sends a test email to the From address"
							class="rounded-md bg-eurobase-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-eurobase-700 disabled:opacity-60 disabled:cursor-not-allowed transition-colors">
							{smtpSaving ? 'Saving…' : smtpTesting ? 'Sending test…' : 'Save and send test'}
						</button>
					</div>
				</div>
				<p class="-mt-1 text-xs text-gray-500 text-right">Auth emails go through your provider only after a test email has been delivered. Until then the Eurobase sender is used.</p>

				<!-- Test send -->
				{#if smtpExisting}
					<div class="rounded-lg border border-gray-200 bg-white p-4 space-y-3">
						<div>
							<h4 class="text-sm font-semibold text-gray-900">Send test</h4>
							<p class="mt-1 text-xs text-gray-500">A successful test marks the sender verified. Until then auth emails fall back to the platform sender.</p>
						</div>
						<div class="flex gap-2">
							<input type="email" bind:value={smtpTestTo} placeholder="you@example.com"
								class="flex-1 rounded-md border border-gray-300 px-3 py-1.5 text-sm focus:border-eurobase-600 focus:outline-none focus:ring-1 focus:ring-eurobase-600" />
							<button type="button" onclick={handleTestSmtp} disabled={smtpTesting || !smtpTestTo}
								class="rounded-md border border-gray-300 px-4 py-1.5 text-sm font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-50 transition-colors">
								{smtpTesting ? 'Sending…' : 'Send test'}
							</button>
						</div>
						{#if smtpTestMessage}
							<div class="rounded-md bg-emerald-50 border border-emerald-200 px-3 py-2 text-xs text-emerald-700">{smtpTestMessage}</div>
						{/if}
						{#if smtpTestError}
							<div class="rounded-md bg-red-50 border border-red-200 px-3 py-2 text-xs text-red-700">{smtpTestError}</div>
						{/if}
					</div>
				{/if}

				{#if smtpSaveMessage}
					<div class="rounded-md bg-emerald-50 border border-emerald-200 px-3 py-2 text-sm text-emerald-700">{smtpSaveMessage}</div>
				{/if}
				{#if smtpSaveError}
					<div class="rounded-md bg-red-50 border border-red-200 px-3 py-2 text-sm text-red-700">{smtpSaveError}</div>
				{/if}
			{/if}
		</div>
	{/if}
</div>
