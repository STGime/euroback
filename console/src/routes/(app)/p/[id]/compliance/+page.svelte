<script lang="ts">
	import { page } from '$app/stores';
	import { isTeamTier } from '$lib/plans';
	import {
		api,
		APIError,
		type DPAReport,
		type AuditLogEntry,
		type EndUser,
		type StorageRetentionPolicy,
		type StorageRetentionMode,
		type RetentionHold,
		type AuditExportDestination,
		type AuditExportDestinationKind,
		type AuditExportDestinationFormat,
	} from '$lib/api.js';
	import { onMount } from 'svelte';
	import LegalDocumentsCard from '$lib/components/LegalDocumentsCard.svelte';

	let projectId = $derived($page.params.id!);

	// Name and plan for the legal documents card (signed copies on Team).
	let projectName = $state('');
	let projectPlan = $state('');
	async function loadProject() {
		try {
			const p = await api.getProject(projectId);
			projectName = p.name;
			projectPlan = p.plan;
		} catch {
			// The card still shows the document links.
		}
	}

	// Tab state
	let activeTab = $state<'dpa' | 'audit' | 'export' | 'retention'>('dpa');

	// #251 soft-gate state. The Data Export tab is rendered for
	// every tier (so a free-tier admin can still see the value),
	// but its body switches to an "Upgrade to Pro" card when
	// dsar_console_ui is false. The API endpoints stay callable
	// regardless — DSAR is a legal obligation, gating the API
	// would mean "pay to comply with the law" for a free tier on
	// a statutory deadline. See docs/compliance/dsar-soft-gate.md.
	//
	// Initialised to `null` (review #255 low-item): if we defaulted
	// to `true`, a free-tier user who taps "Data Export" before
	// loadDsarGate resolves would briefly see the export controls
	// flash through — effectively previewing the gated feature.
	// The null state renders a small skeleton instead.
	let dsarConsoleEnabled = $state<boolean | null>(null);
	async function loadDsarGate() {
		try {
			const usage = await api.getUsage(projectId);
			dsarConsoleEnabled = usage.limits?.dsar_console_ui ?? true;
		} catch (err) {
			// If the limits lookup fails for any reason, fail OPEN —
			// better to show the tab than block a paying customer
			// from running an export because the plan endpoint is
			// flaky. The API endpoints are the source of truth.
			// Logged so SRE notices recurring usage-endpoint
			// failures (review #255 low-item).
			console.warn('dsar gate failed open: usage lookup error', err);
			dsarConsoleEnabled = true;
		}
	}

	// DPA Report
	let report = $state<DPAReport | null>(null);
	let loading = $state(true);
	let error: string | null = $state(null);

	// Audit Log
	let auditEntries: AuditLogEntry[] = $state([]);
	let auditTotal = $state(0);
	let auditOffset = $state(0);
	let auditLoading = $state(false);
	let auditError: string | null = $state(null);
	let auditActionFilter = $state('');
	const auditPageSize = 50;

	onMount(() => {
		loadReport();
		loadDsarGate();
		loadProject();
		// Stop the export poll loop when the page unmounts.
		return () => {
			if (pollTimer !== null) {
				clearInterval(pollTimer);
				pollTimer = null;
			}
		};
	});

	async function loadReport() {
		loading = true;
		error = null;
		try {
			report = await api.getDPAReport(projectId);
		} catch (err) {
			error = err instanceof Error ? err.message : 'Failed to load compliance report';
		} finally {
			loading = false;
		}
	}

	async function loadAuditLog() {
		auditLoading = true;
		auditError = null;
		try {
			const result = await api.getAuditLog(projectId, {
				limit: auditPageSize,
				offset: auditOffset,
				action: auditActionFilter || undefined
			});
			auditEntries = result.entries;
			auditTotal = result.total;
		} catch (err) {
			auditError = err instanceof Error ? err.message : 'Failed to load audit log';
		} finally {
			auditLoading = false;
		}
	}

	function switchToAudit() {
		activeTab = 'audit';
		if (auditEntries.length === 0) loadAuditLog();
	}

	function auditPrev() {
		if (auditOffset > 0) { auditOffset = Math.max(0, auditOffset - auditPageSize); loadAuditLog(); }
	}
	function auditNext() {
		if (auditOffset + auditPageSize < auditTotal) { auditOffset += auditPageSize; loadAuditLog(); }
	}
	function applyAuditFilter() {
		auditOffset = 0;
		loadAuditLog();
	}

	function formatAction(action: string): string {
		return action.replace(/\./g, ' ').replace(/\b\w/g, c => c.toUpperCase());
	}

	function actionColor(action: string): string {
		if (action.includes('deleted')) return 'bg-red-100 text-red-700';
		if (action.includes('regenerated')) return 'bg-amber-100 text-amber-700';
		if (action.includes('created') || action.includes('set') || action.includes('invited')) return 'bg-green-100 text-green-700';
		return 'bg-blue-100 text-blue-700';
	}

	function downloadJSON() {
		if (!report) return;
		const blob = new Blob([JSON.stringify(report, null, 2)], { type: 'application/json' });
		const url = URL.createObjectURL(blob);
		const a = document.createElement('a');
		a.href = url;
		a.download = `dpa-report-${report.customer.project_slug}-${new Date().toISOString().slice(0, 10)}.json`;
		document.body.appendChild(a);
		a.click();
		document.body.removeChild(a);
		URL.revokeObjectURL(url);
	}

	const countryFlags: Record<string, string> = {
		FR: '\u{1F1EB}\u{1F1F7}',
		NL: '\u{1F1F3}\u{1F1F1}',
		DE: '\u{1F1E9}\u{1F1EA}',
		DK: '\u{1F1E9}\u{1F1F0}',
		US: '\u{1F1FA}\u{1F1F8}',
	};

	function getFlag(code: string): string {
		return countryFlags[code] || '';
	}

	function formatDate(iso: string): string {
		return new Date(iso).toLocaleString('en-GB', {
			year: 'numeric', month: 'short', day: 'numeric',
			hour: '2-digit', minute: '2-digit', timeZoneName: 'short'
		});
	}

	function formatCategories(cats: string[]): string {
		return cats.map(c => c.replace(/_/g, ' ')).join(', ');
	}

	let hasCloudActProviders = $derived(
		report?.sub_processors?.some(sp => sp.cloud_act_risk) ?? false
	);

	// Data Export tab state
	interface ExportEntry {
		id: string;
		status: string;
		format: string;
		user_id?: string;
		file_size?: number;
		download_url?: string;
		// #654: false when the archive is missing something (see warnings);
		// null/absent for exports made before this was recorded.
		complete?: boolean | null;
		warnings?: string[];
		created_at: string;
		completed_at?: string;
		expires_at?: string;
	}

	let exports: ExportEntry[] = $state([]);
	let exportsLoading = $state(false);
	let exportError: string | null = $state(null);
	let exportFormat = $state<'json' | 'csv'>('json');
	let exportRequesting = $state(false);

	// Auto-poll: when any export row is still pending or running, re-fetch
	// the list every 3s until all rows have settled. Stops automatically
	// to avoid a wake-lock when nothing is in flight. Cleared on unmount
	// via the existing onMount cleanup (returned function).
	let pollTimer: ReturnType<typeof setInterval> | null = null;

	function startPollIfNeeded() {
		const anyInFlight = exports.some(e => e.status === 'pending' || e.status === 'running');
		if (anyInFlight && pollTimer === null) {
			pollTimer = setInterval(loadExports, 3000);
		} else if (!anyInFlight && pollTimer !== null) {
			clearInterval(pollTimer);
			pollTimer = null;
		}
	}

	async function loadExports() {
		exportsLoading = true;
		exportError = null;
		try {
			const data = await api.listExports(projectId);
			exports = (data.exports ?? []) as unknown as ExportEntry[];
			startPollIfNeeded();
		} catch (err) {
			exportError = err instanceof Error ? err.message : 'Failed to load exports';
		} finally {
			exportsLoading = false;
		}
	}

	async function requestTenantExport() {
		exportRequesting = true;
		exportError = null;
		try {
			await api.requestTenantExport(projectId, exportFormat);
			await loadExports();
		} catch (err) {
			const msg = err instanceof Error ? err.message : 'Failed to request export';
			// parseAPIError surfaces rate-limit text as a friendly message;
			// keep the explicit hint for the 429 case so the UI is unchanged.
			exportError = /rate.?limit/i.test(msg) ? 'Rate limit: 1 export per hour. Please wait.' : msg;
		} finally {
			exportRequesting = false;
		}
	}

	// ── Per-user DSAR export ────────────────────────────────────────
	//
	// The backend route (POST /platform/projects/{id}/compliance/user-export)
	// has been live since DSAR shipped; the page just never wired a
	// picker for the user_id. Add a debounced search-by-email box that
	// hits the existing list-users endpoint and lets the operator pick.
	let userSearch = $state('');
	let userSearchResults: EndUser[] = $state([]);
	let userSearching = $state(false);
	let selectedUser: EndUser | null = $state(null);
	let userExportFormat = $state<'json' | 'csv'>('json');
	let userExportRequesting = $state(false);
	let userExportError: string | null = $state(null);
	let userSearchTimer: ReturnType<typeof setTimeout> | null = null;

	function onUserSearchChange() {
		// Debounce: list-users is paginated and cheap, but spamming
		// keystrokes is wasteful. 250ms feels instant; tweak if needed.
		if (userSearchTimer !== null) clearTimeout(userSearchTimer);
		userSearchTimer = setTimeout(runUserSearch, 250);
	}

	async function runUserSearch() {
		const query = userSearch.trim();
		if (query === '') {
			userSearchResults = [];
			return;
		}
		userSearching = true;
		try {
			const result = await api.listEndUsers(projectId, { search: query, limit: 10 });
			userSearchResults = result.users;
		} catch (err) {
			userExportError = err instanceof Error ? err.message : 'Failed to search users';
		} finally {
			userSearching = false;
		}
	}

	function pickUser(u: EndUser) {
		selectedUser = u;
		userSearch = u.email ?? u.id;
		userSearchResults = [];
	}

	function clearSelection() {
		selectedUser = null;
		userSearch = '';
		userSearchResults = [];
	}

	async function requestUserExport() {
		if (!selectedUser) {
			userExportError = 'pick a user first';
			return;
		}
		userExportRequesting = true;
		userExportError = null;
		try {
			await api.requestUserExport(projectId, selectedUser.id, userExportFormat);
			clearSelection();
			await loadExports();
		} catch (err) {
			const msg = err instanceof Error ? err.message : 'Failed to request user export';
			userExportError = /rate.?limit/i.test(msg) ? 'Rate limit: 1 user export per 24 hours. Please wait.' : msg;
		} finally {
			userExportRequesting = false;
		}
	}

	async function refreshExportStatus(exportId: string) {
		try {
			const updated = await api.getExport(projectId, exportId);
			exports = exports.map(e => e.id === exportId ? (updated as unknown as ExportEntry) : e);
			startPollIfNeeded();
		} catch { /* ignore */ }
	}

	function formatBytes(bytes?: number): string {
		if (!bytes) return '-';
		if (bytes < 1024) return `${bytes} B`;
		if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
		return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
	}

	// ── Retention tab (Legal-Team M2b, #314 + #330) ────────────────
	//
	// Two lists on one tab, because "retention" is one mental model
	// for the operator even though the DB has two tables. Storage
	// policies are the *default* per-prefix WORM rules (every
	// /invoices/* is retained 10y); retention holds are the *ad-hoc*
	// row/object-scoped exceptions ops files against specific items.
	//
	// The three POST/DELETE endpoints refuse with HTTP 402 +
	// code:legal_team_required on non-Legal-Team projects — the
	// upgrade-card branch below catches that and renders an upsell
	// instead of a raw error. Same soft-gate shape DSAR uses.

	let retentionPolicies: StorageRetentionPolicy[] = $state([]);
	let retentionHolds: RetentionHold[] = $state([]);
	let auditDestinations: AuditExportDestination[] = $state([]);
	let retentionLoading = $state(false);
	let retentionError: string | null = $state(null);
	let retentionGated = $state(false); // true once we know the project isn't Legal-Team

	// New-policy dialog
	let policyDialogOpen = $state(false);
	let policyPrefix = $state('');
	let policyMode = $state<StorageRetentionMode>('compliance');
	let policyYears = $state(10);
	let policyBasis = $state('');
	let policySaving = $state(false);
	let policyDialogError: string | null = $state(null);

	// New-destination dialog (#353)
	let destDialogOpen = $state(false);
	let destKind = $state<AuditExportDestinationKind>('webhook');
	let destEndpoint = $state('');
	let destSecretRef = $state('');
	let destFormat = $state<AuditExportDestinationFormat>('json');
	let destSaving = $state(false);
	let destDialogError: string | null = $state(null);

	async function switchToRetention() {
		activeTab = 'retention';
		if (
			retentionPolicies.length === 0 &&
			retentionHolds.length === 0 &&
			auditDestinations.length === 0 &&
			!retentionError
		) {
			await loadRetention();
		}
	}

	async function loadRetention() {
		retentionLoading = true;
		retentionError = null;
		retentionGated = false;
		try {
			// All three lists share the same 402+legal_team_required
			// gate, so a single Promise.all + one catch keeps the
			// upgrade card decision at one place.
			const [policies, holds, destinations] = await Promise.all([
				api.listStorageRetentionPolicies(projectId),
				api.listRetentionHolds(projectId),
				api.listAuditExportDestinations(projectId),
			]);
			retentionPolicies = policies.policies ?? [];
			retentionHolds = holds.holds ?? [];
			auditDestinations = destinations.destinations ?? [];
		} catch (err) {
			// 402 + code:legal_team_required → upgrade card. The
			// backend can reword the human message any time; the
			// machine-readable code is the contract we branch on.
			if (err instanceof APIError && err.code === 'legal_team_required') {
				retentionGated = true;
			} else {
				retentionError = err instanceof Error ? err.message : String(err);
			}
		} finally {
			retentionLoading = false;
		}
	}

	function openPolicyDialog() {
		policyPrefix = '';
		policyMode = 'compliance';
		policyYears = 10;
		policyBasis = '';
		policyDialogError = null;
		policyDialogOpen = true;
	}

	function closePolicyDialog() {
		policyDialogOpen = false;
	}

	async function savePolicy(e: Event) {
		e.preventDefault();
		policySaving = true;
		policyDialogError = null;
		try {
			await api.upsertStorageRetentionPolicy(projectId, {
				prefix: policyPrefix,
				mode: policyMode,
				retention_years: policyYears,
				legal_basis: policyBasis,
			});
			policyDialogOpen = false;
			await loadRetention();
		} catch (err) {
			policyDialogError = err instanceof Error ? err.message : 'Failed to save policy';
		} finally {
			policySaving = false;
		}
	}

	async function removePolicy(prefix: string) {
		// Confirm because policy deletion means new uploads under that
		// prefix land WITHOUT WORM — a compliance regression the
		// operator should have to opt into. Existing objects keep
		// their S3-side retention (Object Lock is per-object, not
		// per-policy).
		if (!confirm(`Remove policy for prefix "${prefix}"?\n\nNew uploads under this prefix will no longer be retained. Existing objects keep their S3 Object Lock until their individual retain-until dates.`)) return;
		try {
			await api.removeStorageRetentionPolicy(projectId, prefix);
			await loadRetention();
		} catch (err) {
			retentionError = err instanceof Error ? err.message : 'Failed to remove policy';
		}
	}

	async function revokeHold(hold: RetentionHold) {
		// The most consequence-laden action on this page — revoking
		// makes a legally-held item erasable on the next DSAR. Show
		// the exact target so an operator can't confuse it with a
		// neighbouring hold on a different row/object.
		const target = formatTargetRef(hold);
		const msg =
			`Revoke this retention hold?\n\n` +
			`  Target: ${target}\n` +
			`  Type:   ${hold.target_type}\n` +
			`  Basis:  ${hold.legal_basis}\n` +
			`  Expires: ${formatDate(hold.expires_at)}\n\n` +
			`The held item will become erasable again on the next DSAR request.`;
		if (!confirm(msg)) return;
		try {
			await api.revokeRetentionHold(projectId, hold.id);
			await loadRetention();
		} catch (err) {
			retentionError = err instanceof Error ? err.message : 'Failed to revoke hold';
		}
	}

	function formatTargetRef(hold: RetentionHold): string {
		try {
			const ref = hold.target_ref as Record<string, unknown>;
			if (hold.target_type === 'table' && ref?.schema && ref?.table) {
				return `${ref.schema}.${ref.table}`;
			}
			if (hold.target_type === 'object' && ref?.bucket && ref?.key) {
				return `${ref.bucket}/${ref.key}`;
			}
			if (hold.target_type === 'row' && ref?.schema && ref?.table) {
				const pkey = ref.pkey ? ` [${JSON.stringify(ref.pkey)}]` : '';
				return `${ref.schema}.${ref.table}${pkey}`;
			}
			return JSON.stringify(hold.target_ref);
		} catch {
			return String(hold.target_ref);
		}
	}

	// ── SIEM export destinations (#353) ──────────────────────────

	function openDestDialog() {
		destKind = 'webhook';
		destEndpoint = '';
		destSecretRef = '';
		destFormat = 'json';
		destDialogError = null;
		destDialogOpen = true;
	}

	function closeDestDialog() {
		destDialogOpen = false;
	}

	async function saveDest(e: Event) {
		e.preventDefault();
		destSaving = true;
		destDialogError = null;
		try {
			await api.createAuditExportDestination(projectId, {
				kind: destKind,
				endpoint: destEndpoint.trim(),
				// Empty string → null so the backend records "no
				// secret" rather than a literal empty vault key.
				secret_ref: destSecretRef.trim() === '' ? null : destSecretRef.trim(),
				format: destFormat,
				enabled: true,
			});
			destDialogOpen = false;
			await loadRetention();
		} catch (err) {
			destDialogError = err instanceof Error ? err.message : 'Failed to create destination';
		} finally {
			destSaving = false;
		}
	}

	async function toggleDestEnabled(d: AuditExportDestination) {
		try {
			await api.updateAuditExportDestination(projectId, d.id, { enabled: !d.enabled });
			await loadRetention();
		} catch (err) {
			retentionError = err instanceof Error ? err.message : 'Failed to update destination';
		}
	}

	async function removeDest(d: AuditExportDestination) {
		// SIEM destinations are ops-configured and typically feed a
		// compliance auditor's system. Confirming with the endpoint
		// visible avoids clicking Remove on the wrong row.
		if (!confirm(`Remove ${d.kind} destination "${d.endpoint}"?\n\nAudit events already delivered stay on the sink. Future events are no longer forwarded.`)) return;
		try {
			await api.removeAuditExportDestination(projectId, d.id);
			await loadRetention();
		} catch (err) {
			retentionError = err instanceof Error ? err.message : 'Failed to remove destination';
		}
	}

	// Test button surfaces the 501 "deliverer not available" shape as
	// a friendly one-line note rather than the raw APIError. Once
	// #354/#355 land the deliverers will succeed here and this branch
	// falls through to a generic success message.
	let destTestNote: Record<string, string> = $state({}); // dest.id → transient note
	async function testDest(d: AuditExportDestination) {
		destTestNote[d.id] = 'sending…';
		try {
			await api.testAuditExportDestination(projectId, d.id);
			destTestNote[d.id] = '✓ delivered';
		} catch (err) {
			if (err instanceof APIError && err.code === 'deliverer_not_available') {
				destTestNote[d.id] = `not implemented yet (see ${d.kind === 'webhook' ? '#354' : '#355'})`;
			} else if (err instanceof APIError) {
				destTestNote[d.id] = err.message;
			} else {
				destTestNote[d.id] = 'test failed';
			}
		}
		// Clear the note after a few seconds so the UI doesn't
		// permanently show stale state.
		setTimeout(() => { destTestNote[d.id] = ''; }, 6000);
	}
</script>

<div class="space-y-6">
	<LegalDocumentsCard {projectId} {projectName} isTeam={isTeamTier(projectPlan)} />

	<!-- Tab Switcher -->
	<div class="flex gap-1 rounded-lg bg-gray-100 p-1 w-fit">
		<button
			onclick={() => activeTab = 'dpa'}
			class="cursor-pointer rounded-md px-4 py-1.5 text-sm font-medium transition-colors {activeTab === 'dpa' ? 'bg-white text-gray-900 shadow-sm' : 'text-gray-500 hover:text-gray-700'}"
		>
			DPA Report
		</button>
		<button
			onclick={switchToAudit}
			class="cursor-pointer rounded-md px-4 py-1.5 text-sm font-medium transition-colors {activeTab === 'audit' ? 'bg-white text-gray-900 shadow-sm' : 'text-gray-500 hover:text-gray-700'}"
		>
			Audit Log
		</button>
		<button
			onclick={() => { activeTab = 'export'; if (exports.length === 0) loadExports(); }}
			class="cursor-pointer rounded-md px-4 py-1.5 text-sm font-medium transition-colors {activeTab === 'export' ? 'bg-white text-gray-900 shadow-sm' : 'text-gray-500 hover:text-gray-700'}"
		>
			Data Export
		</button>
		<button
			onclick={switchToRetention}
			class="cursor-pointer rounded-md px-4 py-1.5 text-sm font-medium transition-colors {activeTab === 'retention' ? 'bg-white text-gray-900 shadow-sm' : 'text-gray-500 hover:text-gray-700'}"
		>
			Retention
		</button>
	</div>

{#if activeTab === 'dpa'}
	<!-- Header -->
	<div class="flex items-center justify-between">
		<div>
			<h2 class="text-lg font-semibold text-gray-900">GDPR Compliance Report</h2>
			{#if report}
				<p class="mt-1 text-sm text-gray-500">
					Generated {formatDate(report.generated_at)} &middot; Version {report.version}
				</p>
			{/if}
		</div>
		{#if report}
			<button
				onclick={downloadJSON}
				class="cursor-pointer inline-flex items-center gap-2 rounded-md bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors"
			>
				<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="M3 16.5v2.25A2.25 2.25 0 0 0 5.25 21h13.5A2.25 2.25 0 0 0 21 18.75V16.5M16.5 12 12 16.5m0 0L7.5 12m4.5 4.5V3" />
				</svg>
				Download JSON Report
			</button>
		{/if}
	</div>

	{#if loading}
		<div class="space-y-4">
			<div class="h-32 animate-pulse rounded-lg bg-gray-100"></div>
			<div class="h-64 animate-pulse rounded-lg bg-gray-100"></div>
		</div>
	{:else if error}
		<div class="rounded-lg border border-red-200 bg-red-50 px-4 py-3">
			<p class="text-sm text-red-700">{error}</p>
			<button onclick={loadReport} class="cursor-pointer mt-2 text-sm font-medium text-red-600 hover:text-red-800">Retry</button>
		</div>
	{:else if report}
		<!-- CLOUD Act Warning -->
		{#if hasCloudActProviders}
			<div class="rounded-lg border border-amber-300 bg-amber-50 px-4 py-3">
				<div class="flex items-start gap-3">
					<svg class="mt-0.5 h-5 w-5 shrink-0 text-amber-500" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m-9.303 3.376c-.866 1.5.217 3.374 1.948 3.374h14.71c1.73 0 2.813-1.874 1.948-3.374L13.949 3.378c-.866-1.5-3.032-1.5-3.898 0L2.697 16.126ZM12 15.75h.007v.008H12v-.008Z" />
					</svg>
					<div>
						<h3 class="text-sm font-semibold text-amber-800">US CLOUD Act Exposure Detected</h3>
						<p class="mt-1 text-sm text-amber-700">{report.summary.cloud_act_details}</p>
					</div>
				</div>
			</div>
		{/if}

		<!-- Summary Card -->
		<div class="grid grid-cols-1 gap-4 sm:grid-cols-3">
			<div class="rounded-lg border border-gray-200 bg-white p-4">
				<p class="text-sm text-gray-500">Sub-Processors</p>
				<p class="mt-1 text-2xl font-bold text-gray-900">{report.summary.total_sub_processors}</p>
			</div>
			<div class="rounded-lg border border-gray-200 bg-white p-4">
				<p class="text-sm text-gray-500">Data Sovereignty</p>
				<div class="mt-1 flex items-center gap-2">
					{#if report.summary.eu_only}
						<span class="inline-flex items-center rounded-full bg-green-100 px-2.5 py-0.5 text-xs font-medium text-green-700">EU Only</span>
					{:else}
						<span class="inline-flex items-center rounded-full bg-amber-100 px-2.5 py-0.5 text-xs font-medium text-amber-700">Cross-border</span>
					{/if}
				</div>
			</div>
			<div class="rounded-lg border border-gray-200 bg-white p-4">
				<p class="text-sm text-gray-500">CLOUD Act Exposure</p>
				<div class="mt-1 flex items-center gap-2">
					{#if report.summary.cloud_act_exposure}
						<span class="inline-flex items-center rounded-full bg-red-100 px-2.5 py-0.5 text-xs font-medium text-red-700">Exposed</span>
					{:else}
						<span class="inline-flex items-center rounded-full bg-green-100 px-2.5 py-0.5 text-xs font-medium text-green-700">None</span>
					{/if}
				</div>
			</div>
		</div>

		<!-- Sub-Processor Table -->
		<div class="rounded-lg border border-gray-200 bg-white">
			<div class="border-b border-gray-200 px-4 py-3">
				<h3 class="text-sm font-semibold text-gray-900">Active Sub-Processors</h3>
			</div>
			<div class="overflow-x-auto">
				<table class="min-w-full divide-y divide-gray-200">
					<thead class="bg-gray-50">
						<tr>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Name</th>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Country</th>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Purpose</th>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Data Categories</th>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">CLOUD Act</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-gray-200">
						{#each report.sub_processors as sp}
							<tr class="hover:bg-gray-50">
								<td class="whitespace-nowrap px-4 py-3 text-sm font-medium text-gray-900">
									{sp.name}
									{#if sp.security_certs?.length}
										<div class="mt-0.5 flex flex-wrap gap-1">
											{#each sp.security_certs as cert}
												<span class="inline-flex rounded bg-blue-50 px-1.5 py-0.5 text-[10px] font-medium text-blue-600">{cert}</span>
											{/each}
										</div>
									{/if}
								</td>
								<td class="whitespace-nowrap px-4 py-3 text-sm text-gray-600">
									{getFlag(sp.country_code)} {sp.country}
								</td>
								<td class="px-4 py-3 text-sm text-gray-600 max-w-xs">{sp.purpose}</td>
								<td class="px-4 py-3 text-sm text-gray-500 max-w-xs">{formatCategories(sp.data_categories)}</td>
								<td class="whitespace-nowrap px-4 py-3 text-sm">
									{#if sp.cloud_act_risk}
										<span class="inline-flex items-center rounded-full bg-red-100 px-2 py-0.5 text-xs font-medium text-red-700">
											Risk
										</span>
									{:else}
										<span class="inline-flex items-center rounded-full bg-green-100 px-2 py-0.5 text-xs font-medium text-green-700">
											None
										</span>
									{/if}
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		</div>

		<!-- Data Flow Section -->
		<div class="rounded-lg border border-gray-200 bg-white">
			<div class="border-b border-gray-200 px-4 py-3">
				<h3 class="text-sm font-semibold text-gray-900">Data Flow</h3>
			</div>
			<div class="grid grid-cols-1 gap-4 p-4 sm:grid-cols-2">
				<div>
					<p class="text-xs font-medium uppercase tracking-wider text-gray-500">Storage Location</p>
					<p class="mt-1 text-sm text-gray-900">{report.data_flow.storage_location}</p>
				</div>
				<div>
					<p class="text-xs font-medium uppercase tracking-wider text-gray-500">Encryption</p>
					<div class="mt-1 flex gap-3">
						<span class="inline-flex items-center gap-1 text-sm text-gray-700">
							{#if report.data_flow.encryption_at_rest}
								<svg class="h-4 w-4 text-green-500" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M4.5 12.75l6 6 9-13.5" /></svg>
							{:else}
								<svg class="h-4 w-4 text-red-500" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M6 18 18 6M6 6l12 12" /></svg>
							{/if}
							At rest
						</span>
						<span class="inline-flex items-center gap-1 text-sm text-gray-700">
							{#if report.data_flow.encryption_in_transit}
								<svg class="h-4 w-4 text-green-500" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M4.5 12.75l6 6 9-13.5" /></svg>
							{:else}
								<svg class="h-4 w-4 text-red-500" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M6 18 18 6M6 6l12 12" /></svg>
							{/if}
							In transit
						</span>
					</div>
					{#if !report.data_flow.encryption_at_rest}
						<p class="mt-1 text-xs text-gray-500">Encryption at rest is not yet confirmed for every place your data is stored (database and file storage). Data in transit always uses TLS 1.2 or later.</p>
					{/if}
				</div>
				<div class="sm:col-span-2">
					<p class="text-xs font-medium uppercase tracking-wider text-gray-500">Cross-Border Transfers</p>
					{#if report.data_flow.cross_border_transfers}
						<p class="mt-1 text-sm text-amber-700">{report.data_flow.cross_border_details}</p>
					{:else}
						<p class="mt-1 text-sm text-green-700">No cross-border transfers. All data remains within the EU.</p>
					{/if}
				</div>
			</div>
		</div>

		<!-- Processing Activities -->
		<div class="rounded-lg border border-gray-200 bg-white">
			<div class="border-b border-gray-200 px-4 py-3">
				<h3 class="text-sm font-semibold text-gray-900">Processing Activities (Article 30)</h3>
			</div>
			<div class="overflow-x-auto">
				<table class="min-w-full divide-y divide-gray-200">
					<thead class="bg-gray-50">
						<tr>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Activity</th>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Legal Basis</th>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Data Categories</th>
							<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Retention</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-gray-200">
						{#each report.processing_activities as activity}
							<tr class="hover:bg-gray-50">
								<td class="whitespace-nowrap px-4 py-3 text-sm font-medium text-gray-900">{activity.activity}</td>
								<td class="px-4 py-3 text-sm text-gray-600">{activity.legal_basis}</td>
								<td class="px-4 py-3 text-sm text-gray-500">{formatCategories(activity.data_categories)}</td>
								<td class="whitespace-nowrap px-4 py-3 text-sm text-gray-600">{activity.retention}</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		</div>

		<!-- Entity Info -->
		<div class="rounded-lg border border-gray-200 bg-white p-4">
			<h3 class="text-sm font-semibold text-gray-900">Data Controller</h3>
			<p class="mt-2 text-sm text-gray-600">
				<span class="font-medium">{report.eurobase_entity.name}</span> &middot;
				{report.eurobase_entity.country} &middot;
				DPO: <a href="mailto:{report.eurobase_entity.dpo_email}" class="text-eurobase-600 hover:underline">{report.eurobase_entity.dpo_email}</a>
			</p>
		</div>
	{/if}

{:else}
	<!-- Audit Log Tab -->
	<div class="flex items-center justify-between">
		<h2 class="text-lg font-semibold text-gray-900">Audit Log</h2>
	</div>

	<!-- Filter -->
	<div class="flex items-center gap-2 rounded-lg border border-gray-200 bg-gray-50 p-3">
		<select
			bind:value={auditActionFilter}
			class="rounded-lg border border-gray-300 bg-white px-2 py-1.5 text-sm text-gray-700 focus:border-eurobase-500 focus:outline-none cursor-pointer"
		>
			<option value="">All actions</option>
			<option value="auth_config.updated">Auth Config Updated</option>
			<option value="api_keys.regenerated">API Keys Regenerated</option>
			<option value="api_keys.secret_rotated">Secret Key Rotated</option>
			<option value="project.created">Project Created</option>
			<option value="project.deleted">Project Deleted</option>
			<option value="vault.secret_set">Vault Secret Set</option>
			<option value="vault.secret_deleted">Vault Secret Deleted</option>
			<option value="oauth.secret_set">OAuth Secret Set</option>
			<option value="function.created">Function Created</option>
			<option value="function.deleted">Function Deleted</option>
			<option value="schema.create_table">Table Created</option>
			<option value="schema.drop_table">Table Dropped</option>
			<option value="schema.add_column">Column Added</option>
			<option value="schema.drop_column">Column Dropped</option>
			<option value="schema.alter_column">Column Altered</option>
			<option value="schema.rename_table">Table Renamed</option>
			<option value="schema.toggle_rls">RLS Toggled</option>
			<option value="data.exported">Data Exported</option>
		</select>
		<button
			type="button"
			onclick={applyAuditFilter}
			class="cursor-pointer rounded-lg bg-eurobase-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-eurobase-700 transition-colors"
		>
			Apply
		</button>
	</div>

	{#if auditError}
		<div class="rounded-lg border border-red-200 bg-red-50 px-4 py-3 text-sm text-red-600">{auditError}</div>
	{/if}

	<div class="rounded-xl border border-gray-200 bg-white overflow-hidden">
		<div class="overflow-x-auto">
			<table class="w-full text-sm">
				<thead>
					<tr class="border-b border-gray-200 bg-gray-50">
						<th class="px-4 py-2.5 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Timestamp</th>
						<th class="px-4 py-2.5 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Actor</th>
						<th class="px-4 py-2.5 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Action</th>
						<th class="px-4 py-2.5 text-left text-xs font-medium uppercase tracking-wider text-gray-500">Target</th>
						<th class="px-4 py-2.5 text-left text-xs font-medium uppercase tracking-wider text-gray-500">IP</th>
					</tr>
				</thead>
				<tbody>
					{#if auditLoading}
						{#each Array(5) as _}
							<tr class="border-b border-gray-100"><td class="px-4 py-3" colspan="5"><div class="h-4 animate-pulse rounded bg-gray-100 w-full"></div></td></tr>
						{/each}
					{:else if auditEntries.length === 0}
						<tr>
							<td class="px-4 py-8 text-center text-gray-400" colspan="5">
								No audit events recorded yet. Actions like auth config changes, API key regeneration, and project deletion are tracked here automatically.
							</td>
						</tr>
					{:else}
						{#each auditEntries as entry}
							<tr class="border-b border-gray-100 hover:bg-gray-50 transition-colors">
								<td class="px-4 py-2.5 text-xs text-gray-500 font-mono whitespace-nowrap">
									{formatDate(entry.created_at)}
								</td>
								<td class="px-4 py-2.5 text-xs text-gray-700">{entry.actor_email}</td>
								<td class="px-4 py-2.5">
									<span class="inline-flex rounded-full px-2 py-0.5 text-xs font-semibold {actionColor(entry.action)}">
										{formatAction(entry.action)}
									</span>
								</td>
								<td class="px-4 py-2.5 text-xs text-gray-500 font-mono">
									{#if entry.target_type}
										{entry.target_type}{entry.target_id ? `: ${entry.target_id.substring(0, 8)}...` : ''}
									{:else}
										—
									{/if}
								</td>
								<td class="px-4 py-2.5 text-xs text-gray-400 font-mono">{entry.ip_address ?? '—'}</td>
							</tr>
						{/each}
					{/if}
				</tbody>
			</table>
		</div>
	</div>

	<!-- Pagination -->
	<div class="flex items-center justify-between">
		<div class="text-sm text-gray-500">
			{#if auditTotal > 0}
				Showing {auditOffset + 1}–{Math.min(auditOffset + auditPageSize, auditTotal)} of {auditTotal}
			{:else}
				No entries
			{/if}
		</div>
		<div class="flex items-center gap-2">
			<button
				type="button"
				class="cursor-pointer rounded-lg border border-gray-300 bg-white px-3 py-1.5 text-xs font-medium text-gray-600 hover:bg-gray-50 transition-colors disabled:opacity-40 disabled:cursor-not-allowed"
				disabled={auditOffset <= 0}
				onclick={auditPrev}
			>
				Previous
			</button>
			<button
				type="button"
				class="cursor-pointer rounded-lg border border-gray-300 bg-white px-3 py-1.5 text-xs font-medium text-gray-600 hover:bg-gray-50 transition-colors disabled:opacity-40 disabled:cursor-not-allowed"
				disabled={auditOffset + auditPageSize >= auditTotal}
				onclick={auditNext}
			>
				Next
			</button>
		</div>
	</div>
{/if}

{#if activeTab === 'export'}
{#if dsarConsoleEnabled === null}
	<!-- Loading the soft-gate state. Brief skeleton so the gated
	     export controls don't flash through on free tier (review
	     #255 low-item). -->
	<div class="space-y-4">
		<div class="h-7 w-48 rounded bg-gray-100 animate-pulse"></div>
		<div class="h-4 w-80 rounded bg-gray-100 animate-pulse"></div>
		<div class="h-32 rounded-lg border border-gray-200 bg-gray-50 animate-pulse"></div>
	</div>
{:else if !dsarConsoleEnabled}
	<!--
		Soft-gate (#251). Free-tier projects see this card instead of
		the export controls. The DSAR API endpoints stay public — a
		determined free-tier admin can still meet the statutory
		deadline by scripting their own export against the docs. The
		console flow is the upsell.
	-->
	<div class="rounded-lg border-2 border-eurobase-200 bg-eurobase-50/30 p-6 space-y-4">
		<div class="flex items-start gap-3">
			<svg class="h-6 w-6 text-eurobase-600 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
				<path stroke-linecap="round" stroke-linejoin="round" d="M11.48 3.499a.562.562 0 0 1 1.04 0l2.125 5.111a.563.563 0 0 0 .475.345l5.518.442c.499.04.701.663.321.988l-4.204 3.602a.563.563 0 0 0-.182.557l1.285 5.385a.562.562 0 0 1-.84.61l-4.725-2.885a.562.562 0 0 0-.586 0L6.982 20.54a.562.562 0 0 1-.84-.61l1.285-5.386a.562.562 0 0 0-.182-.557l-4.204-3.602a.562.562 0 0 1 .321-.988l5.518-.442a.563.563 0 0 0 .475-.345L11.48 3.5Z" />
			</svg>
			<div class="flex-1">
				<h2 class="text-lg font-semibold text-gray-900">One-click DSAR exports — Pro</h2>
				<p class="mt-1 text-sm text-gray-600 leading-relaxed">
					When a user emails "what do you have on me?" (Article 15) or a customer leaves and asks for their data (Article 20), Pro turns the answer into one click. Audit-trailed, EU-only, no SQL to write each time.
				</p>
			</div>
		</div>

		<ul class="text-sm text-gray-700 space-y-1.5 ml-9">
			<li class="flex gap-2"><span class="text-eurobase-600">✓</span><span>Full project export (Article 20) — every table, JSON or CSV, one zip</span></li>
			<li class="flex gap-2"><span class="text-eurobase-600">✓</span><span>Single-user export (Article 15) — search by email, exports only their rows</span></li>
			<li class="flex gap-2"><span class="text-eurobase-600">✓</span><span>Every request + completion + failure recorded in your Audit Log</span></li>
			<li class="flex gap-2"><span class="text-eurobase-600">✓</span><span>All bytes stay on Scaleway fr-par — zero CLOUD Act exposure</span></li>
		</ul>

		<div class="flex items-center gap-3 pt-2">
			<a
				href="/pricing"
				class="cursor-pointer inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors"
			>
				Upgrade to Pro
				<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M13.5 4.5 21 12m0 0-7.5 7.5M21 12H3" /></svg>
			</a>
			<a href="/docs/compliance" class="text-sm text-eurobase-700 hover:text-eurobase-800 underline">Or use the API on Free</a>
		</div>

		<p class="text-[11px] text-gray-500 mt-2 ml-9">
			On the Free tier, the DSAR API endpoints (<code class="rounded bg-white border border-gray-200 px-1.5 py-0.5 font-mono text-[10px]">POST /platform/projects/{'{'}id{'}'}/compliance/exports</code>) stay callable — Eurobase will not gate a legal obligation behind a paywall. Pro saves you from writing the script.
		</p>
	</div>
{:else}
	<div class="space-y-6">
		<div class="flex items-center justify-between">
			<div>
				<h2 class="text-lg font-semibold text-gray-900">Data Export (DSAR)</h2>
				<p class="mt-1 text-sm text-gray-500">
					Export all project data or a specific user's data for GDPR Article 15/20 compliance.
				</p>
			</div>
		</div>

		<!-- Request new export -->
		<div class="rounded-lg border border-gray-200 p-4 space-y-3">
			<h3 class="text-sm font-semibold text-gray-900">Request Full Project Export</h3>
			<p class="text-xs text-gray-500">Exports all tables, user records, storage manifest, and audit log as a zip file.</p>
			<div class="flex items-center gap-3">
				<select bind:value={exportFormat} class="rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none">
					<option value="json">JSON</option>
					<option value="csv">CSV</option>
				</select>
				<button
					onclick={requestTenantExport}
					disabled={exportRequesting}
					class="cursor-pointer inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
				>
					{#if exportRequesting}
						<svg class="h-4 w-4 animate-spin" fill="none" viewBox="0 0 24 24"><circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle><path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path></svg>
						Requesting...
					{:else}
						Export Project Data
					{/if}
				</button>
			</div>
			{#if exportError}
				<p class="text-xs text-red-600">{exportError}</p>
			{/if}
			<div class="rounded-lg bg-blue-50 border border-blue-200 p-3">
				<p class="text-xs text-blue-700">Exports are processed in the background. Large projects may take a few minutes. Download links expire after 7 days. All data remains in EU infrastructure (Scaleway fr-par).</p>
			</div>
		</div>

		<!-- Request single-user export -->
		<div class="rounded-lg border border-gray-200 p-4 space-y-3">
			<h3 class="text-sm font-semibold text-gray-900">Request Single-User Export</h3>
			<p class="text-xs text-gray-500">
				When an end-user files a GDPR Article 15 Subject Access Request,
				use this to export only their data — rows from every table that
				references their <code class="rounded bg-gray-100 px-1 py-0.5 text-[11px] font-mono text-gray-700">user_id</code>,
				plus their auth record. Rate-limited to 1 export per user per 24 hours.
			</p>

			<!-- Search box -->
			<div class="relative">
				<input
					type="text"
					bind:value={userSearch}
					oninput={onUserSearchChange}
					placeholder="Search by email or paste a user UUID"
					class="w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
				/>
				{#if userSearchResults.length > 0 && !selectedUser}
					<ul class="absolute z-10 mt-1 w-full overflow-hidden rounded-lg border border-gray-200 bg-white shadow-lg max-h-60 overflow-y-auto">
						{#each userSearchResults as u}
							<li>
								<button
									type="button"
									onclick={() => pickUser(u)}
									class="cursor-pointer w-full px-3 py-2 text-left text-sm text-gray-700 hover:bg-eurobase-50 hover:text-eurobase-700 flex items-center justify-between gap-2"
								>
									<span class="truncate">
										<span class="font-medium">{u.email ?? u.phone ?? 'no email'}</span>
										{#if u.display_name}<span class="text-gray-400"> · {u.display_name}</span>{/if}
									</span>
									<span class="shrink-0 font-mono text-[10px] text-gray-400">{u.id.substring(0, 8)}…</span>
								</button>
							</li>
						{/each}
					</ul>
				{:else if userSearch.trim() !== '' && !selectedUser && !userSearching}
					<p class="mt-1 text-xs text-gray-400">No users matched.</p>
				{/if}
			</div>

			{#if selectedUser}
				<div class="rounded-lg border border-eurobase-200 bg-eurobase-50 px-3 py-2 flex items-center justify-between gap-2">
					<div class="text-sm">
						<span class="font-medium text-gray-900">{selectedUser.email ?? selectedUser.phone ?? '(no email)'}</span>
						<span class="font-mono text-[11px] text-gray-500 ml-2">{selectedUser.id}</span>
					</div>
					<button
						onclick={clearSelection}
						class="cursor-pointer text-xs text-gray-500 hover:text-gray-700 font-medium"
					>
						Clear
					</button>
				</div>
			{/if}

			<div class="flex items-center gap-3">
				<select
					bind:value={userExportFormat}
					class="rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
				>
					<option value="json">JSON</option>
					<option value="csv">CSV</option>
				</select>
				<button
					onclick={requestUserExport}
					disabled={userExportRequesting || !selectedUser}
					class="cursor-pointer inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
				>
					{#if userExportRequesting}
						<svg class="h-4 w-4 animate-spin" fill="none" viewBox="0 0 24 24"><circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle><path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path></svg>
						Requesting...
					{:else}
						Export User Data
					{/if}
				</button>
			</div>
			{#if userExportError}
				<p class="text-xs text-red-600">{userExportError}</p>
			{/if}
		</div>

		<!-- Export history -->
		<div class="rounded-lg border border-gray-200 overflow-hidden">
			<div class="px-4 py-3 bg-gray-50 border-b border-gray-200 flex items-center justify-between">
				<h3 class="text-sm font-semibold text-gray-900">Export History</h3>
				<button onclick={loadExports} class="cursor-pointer text-xs text-eurobase-600 hover:text-eurobase-700 font-medium">Refresh</button>
			</div>
			{#if exportsLoading}
				<div class="px-4 py-6 text-center text-sm text-gray-500">Loading...</div>
			{:else if exports.length === 0}
				<div class="px-4 py-6 text-center text-sm text-gray-500">No exports yet.</div>
			{:else}
				<div class="overflow-x-auto">
				<table class="min-w-full divide-y divide-gray-200">
					<thead class="bg-gray-50">
						<tr>
							<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Status</th>
							<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Type</th>
							<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Format</th>
							<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Size</th>
							<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Requested</th>
							<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Action</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-gray-200 bg-white">
						{#each exports as exp}
							<tr>
								<td class="px-4 py-2 text-xs">
									{#if exp.status === 'completed' && exp.complete === false}
										<span class="inline-flex items-center rounded-full bg-amber-100 px-2 py-0.5 text-[10px] font-medium text-amber-800">
											incomplete
										</span>
										{#if exp.warnings?.length}
											<details class="mt-1 max-w-xs">
												<summary class="cursor-pointer text-[11px] text-amber-800">
													{exp.warnings.length} {exp.warnings.length === 1 ? 'item' : 'items'} missing
												</summary>
												<ul class="mt-1 list-disc space-y-0.5 pl-4 text-[11px] text-gray-600">
													{#each exp.warnings as w}
														<li>{w}</li>
													{/each}
												</ul>
											</details>
										{/if}
									{:else}
										<span class="inline-flex items-center rounded-full px-2 py-0.5 text-[10px] font-medium
											{exp.status === 'completed' ? 'bg-green-100 text-green-700' :
											 exp.status === 'failed' ? 'bg-red-100 text-red-700' :
											 exp.status === 'running' ? 'bg-blue-100 text-blue-700' :
											 'bg-gray-100 text-gray-700'}">
											{exp.status}
										</span>
									{/if}
								</td>
								<td class="px-4 py-2 text-xs text-gray-700">
									{#if exp.user_id}
										<span>User</span>
										<span class="ml-1 font-mono text-[10px] text-gray-400">{exp.user_id.substring(0, 8)}…</span>
									{:else}
										Project
									{/if}
								</td>
								<td class="px-4 py-2 text-xs text-gray-700 uppercase">{exp.format}</td>
								<td class="px-4 py-2 text-xs text-gray-700">{formatBytes(exp.file_size)}</td>
								<td class="px-4 py-2 text-xs text-gray-500">{formatDate(exp.created_at)}</td>
								<td class="px-4 py-2 text-xs">
									{#if exp.status === 'completed' && exp.download_url}
										<a href={exp.download_url} target="_blank" rel="noopener" class="text-eurobase-600 hover:text-eurobase-700 font-medium">Download</a>
									{:else if exp.status === 'pending' || exp.status === 'running'}
										<button onclick={() => refreshExportStatus(exp.id)} class="cursor-pointer text-eurobase-600 hover:text-eurobase-700 font-medium">Refresh</button>
									{:else if exp.status === 'failed'}
										<span class="text-red-500">Failed</span>
									{/if}
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
				</div>
			{/if}
		</div>
	</div>
{/if}
{/if}

{#if activeTab === 'retention'}
	<!--
		Retention tab. Two lists, one mental model:
		  • Storage policies (top) — default WORM windows per prefix
		  • Retention holds (bottom) — ad-hoc row/object holds
		Both are Legal-Team-only; a Free/Pro/Team admin sees the
		upgrade card branch below.
	-->

	{#if retentionLoading}
		<div class="space-y-4">
			<div class="h-6 w-40 animate-pulse rounded bg-gray-100"></div>
			<div class="h-32 animate-pulse rounded-lg bg-gray-100"></div>
			<div class="h-32 animate-pulse rounded-lg bg-gray-100"></div>
		</div>
	{:else if retentionGated}
		<div class="rounded-lg border-2 border-eurobase-200 bg-eurobase-50/30 p-6 space-y-4">
			<div class="flex items-start gap-3">
				<svg class="h-6 w-6 text-eurobase-600 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="M12 2.25a.75.75 0 0 1 .53.22l6.72 6.72a.75.75 0 0 1 .22.53v10.28a1.5 1.5 0 0 1-1.5 1.5H6a1.5 1.5 0 0 1-1.5-1.5V3.75a1.5 1.5 0 0 1 1.5-1.5h6ZM9 12a3 3 0 1 1 6 0 3 3 0 0 1-6 0Z" />
				</svg>
				<div class="flex-1">
					<h2 class="text-lg font-semibold text-gray-900">German legal-tech retention — Legal Team tier</h2>
					<p class="mt-1 text-sm text-gray-600 leading-relaxed">
						Per-prefix WORM policies (S3 Object Lock) + row/object-scoped retention holds. Built for tenants subject to §50 BRAO (6y lawyer files), §257 HGB (10y commercial records) or §147 AO (10y tax records).
					</p>
				</div>
			</div>

			<ul class="text-sm text-gray-700 space-y-1.5 ml-9">
				<li class="flex gap-2"><span class="text-eurobase-600">✓</span><span>Default per-prefix policies — every <code class="rounded bg-white border border-gray-200 px-1.5 py-0.5 font-mono text-[11px]">/invoices/*</code> retained 10y under §257 HGB, WORM-enforced by S3</span></li>
				<li class="flex gap-2"><span class="text-eurobase-600">✓</span><span>Ad-hoc retention holds on specific rows / objects / tables when a customer cites a legal basis mid-lifetime</span></li>
				<li class="flex gap-2"><span class="text-eurobase-600">✓</span><span>DSAR erasure refuses held items with a "retained under &lt;basis&gt;, purgeable after &lt;date&gt;" message the requester sees in their export</span></li>
			</ul>

			<div class="flex items-center gap-3 pt-2">
				<a href="/pricing" class="cursor-pointer inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors">
					Upgrade to Legal Team
					<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M13.5 4.5 21 12m0 0-7.5 7.5M21 12H3" /></svg>
				</a>
				<a href="/docs/legal-tech" class="text-sm text-eurobase-700 hover:text-eurobase-800 underline">Read the legal-tech guide</a>
			</div>
		</div>
	{:else}
		<div class="space-y-8">
			{#if retentionError}
				<div class="rounded-lg border border-red-200 bg-red-50 px-4 py-3">
					<p class="text-sm text-red-700">{retentionError}</p>
				</div>
			{/if}

			<!-- Storage retention policies -->
			<section class="space-y-3">
				<div class="flex items-center justify-between">
					<div>
						<h2 class="text-lg font-semibold text-gray-900">Storage retention policies</h2>
						<p class="mt-1 text-sm text-gray-500">
							Per-prefix WORM defaults. New uploads at a matching prefix land under S3 Object Lock for the configured window — even root credentials can't shorten it in compliance mode.
						</p>
					</div>
					<button
						onclick={openPolicyDialog}
						class="cursor-pointer inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors"
					>
						<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M12 4.5v15m7.5-7.5h-15" /></svg>
						Add policy
					</button>
				</div>

				{#if retentionPolicies.length === 0}
					<div class="rounded-lg border border-dashed border-gray-300 bg-gray-50 p-6 text-center text-sm text-gray-500">
						No storage retention policies yet. Common starters:
						<code class="mx-1 rounded bg-white border border-gray-200 px-1.5 py-0.5 font-mono text-[11px]">invoices/</code> 10y §257 HGB,
						<code class="mx-1 rounded bg-white border border-gray-200 px-1.5 py-0.5 font-mono text-[11px]">tax/</code> 10y §147 AO,
						<code class="mx-1 rounded bg-white border border-gray-200 px-1.5 py-0.5 font-mono text-[11px]">mandant/</code> 6y §50 BRAO.
					</div>
				{:else}
					<div class="overflow-x-auto rounded-lg border border-gray-200">
						<table class="min-w-full divide-y divide-gray-200">
							<thead class="bg-gray-50">
								<tr>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Prefix</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Mode</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Retention</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Legal basis</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Updated</th>
									<th class="px-4 py-2 text-right text-xs font-medium text-gray-500 uppercase">Action</th>
								</tr>
							</thead>
							<tbody class="divide-y divide-gray-200 bg-white">
								{#each retentionPolicies as p}
									<tr>
										<td class="px-4 py-2 text-xs font-mono text-gray-900">{p.prefix || '(root)'}</td>
										<td class="px-4 py-2 text-xs">
											<span class="inline-flex items-center rounded-full px-2 py-0.5 text-[10px] font-medium {p.mode === 'compliance' ? 'bg-purple-100 text-purple-700' : 'bg-blue-100 text-blue-700'}">
												{p.mode}
											</span>
										</td>
										<td class="px-4 py-2 text-xs text-gray-700">{p.retention_years}y</td>
										<td class="px-4 py-2 text-xs text-gray-700">{p.legal_basis}</td>
										<td class="px-4 py-2 text-xs text-gray-500">{formatDate(p.updated_at)}</td>
										<td class="px-4 py-2 text-right text-xs">
											<button onclick={() => removePolicy(p.prefix)} class="cursor-pointer text-red-600 hover:text-red-700 font-medium">Remove</button>
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{/if}
			</section>

			<!-- Retention holds -->
			<section class="space-y-3">
				<div>
					<h2 class="text-lg font-semibold text-gray-900">Retention holds</h2>
					<p class="mt-1 text-sm text-gray-500">
						Ad-hoc holds on specific rows, storage objects, or entire tables. DSAR erasure refuses held items until <code class="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-[11px]">expires_at</code> passes. Placed via the API — this list is read-only + revoke.
					</p>
				</div>

				{#if retentionHolds.length === 0}
					<div class="rounded-lg border border-dashed border-gray-300 bg-gray-50 p-6 text-center text-sm text-gray-500">
						No active retention holds.
					</div>
				{:else}
					<div class="overflow-x-auto rounded-lg border border-gray-200">
						<table class="min-w-full divide-y divide-gray-200">
							<thead class="bg-gray-50">
								<tr>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Target</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Type</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Legal basis</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Expires</th>
									<th class="px-4 py-2 text-right text-xs font-medium text-gray-500 uppercase">Action</th>
								</tr>
							</thead>
							<tbody class="divide-y divide-gray-200 bg-white">
								{#each retentionHolds as h}
									<tr>
										<td class="px-4 py-2 text-xs font-mono text-gray-900">{formatTargetRef(h)}</td>
										<td class="px-4 py-2 text-xs">
											<span class="inline-flex items-center rounded-full bg-gray-100 px-2 py-0.5 text-[10px] font-medium text-gray-700">{h.target_type}</span>
										</td>
										<td class="px-4 py-2 text-xs text-gray-700">{h.legal_basis}</td>
										<td class="px-4 py-2 text-xs text-gray-500">{formatDate(h.expires_at)}</td>
										<td class="px-4 py-2 text-right text-xs">
											<button onclick={() => revokeHold(h)} class="cursor-pointer text-red-600 hover:text-red-700 font-medium">Revoke</button>
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{/if}
			</section>

			<!-- SIEM export destinations (#353) -->
			<section class="space-y-3">
				<div class="flex items-center justify-between">
					<div>
						<h2 class="text-lg font-semibold text-gray-900">SIEM export</h2>
						<p class="mt-1 text-sm text-gray-500">
							Forward every audit event to an external SIEM (webhook or syslog). Complements the platform-managed WORM archive by giving your security team the same stream in real time.
						</p>
					</div>
					<button
						onclick={openDestDialog}
						class="cursor-pointer inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors"
					>
						<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M12 4.5v15m7.5-7.5h-15" /></svg>
						Add destination
					</button>
				</div>

				{#if auditDestinations.length === 0}
					<div class="rounded-lg border border-dashed border-gray-300 bg-gray-50 p-6 text-center text-sm text-gray-500">
						No SIEM destinations configured. <span class="font-mono text-[11px]">webhook</span> (HTTPS POST) or <span class="font-mono text-[11px]">syslog</span> (RFC 5424 over TLS) — pick a sink you already run.
					</div>
				{:else}
					<div class="overflow-x-auto rounded-lg border border-gray-200">
						<table class="min-w-full divide-y divide-gray-200">
							<thead class="bg-gray-50">
								<tr>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Kind</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Endpoint</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Format</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Secret</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Last delivered (seq)</th>
									<th class="px-4 py-2 text-left text-xs font-medium text-gray-500 uppercase">Status</th>
									<th class="px-4 py-2 text-right text-xs font-medium text-gray-500 uppercase">Actions</th>
								</tr>
							</thead>
							<tbody class="divide-y divide-gray-200 bg-white">
								{#each auditDestinations as d}
									<tr>
										<td class="px-4 py-2 text-xs">
											<span class="inline-flex items-center rounded-full bg-gray-100 px-2 py-0.5 text-[10px] font-medium text-gray-700">{d.kind}</span>
										</td>
										<td class="px-4 py-2 text-xs font-mono text-gray-900 max-w-md truncate" title={d.endpoint}>{d.endpoint}</td>
										<td class="px-4 py-2 text-xs uppercase text-gray-700">{d.format}</td>
										<td class="px-4 py-2 text-xs">
											{#if d.secret_ref}
												<span class="text-gray-700">{d.secret_ref}</span>
											{:else}
												<span class="inline-flex items-center rounded-full bg-amber-100 px-2 py-0.5 text-[10px] font-medium text-amber-800" title="No shared secret — the deliverer omits the signature header entirely. The sink cannot authenticate this stream.">unauthenticated</span>
											{/if}
										</td>
										<td class="px-4 py-2 text-xs text-gray-700 font-mono">{d.last_cursor}</td>
										<td class="px-4 py-2 text-xs">
											<button
												onclick={() => toggleDestEnabled(d)}
												class="cursor-pointer inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium {d.enabled ? 'bg-green-100 text-green-700 hover:bg-green-200' : 'bg-gray-200 text-gray-600 hover:bg-gray-300'} transition-colors"
												title="Toggle enabled"
											>
												{d.enabled ? 'enabled' : 'disabled'}
											</button>
										</td>
										<td class="px-4 py-2 text-right text-xs">
											<div class="flex items-center justify-end gap-3">
												{#if destTestNote[d.id]}
													<span class="text-[11px] text-gray-500 italic">{destTestNote[d.id]}</span>
												{/if}
												<button onclick={() => testDest(d)} class="cursor-pointer text-eurobase-600 hover:text-eurobase-700 font-medium">Test</button>
												<button onclick={() => removeDest(d)} class="cursor-pointer text-red-600 hover:text-red-700 font-medium">Remove</button>
											</div>
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{/if}
			</section>
		</div>
	{/if}

	{#if policyDialogOpen}
		<div class="fixed inset-0 z-50 flex items-center justify-center p-4">
			<!-- Button backdrop so click-outside + Escape close, keyboard + a11y clean -->
			<button
				type="button"
				aria-label="Close dialog"
				onclick={closePolicyDialog}
				class="absolute inset-0 bg-black/40 cursor-default"
			></button>
			<form
				onsubmit={savePolicy}
				class="relative w-full max-w-md rounded-lg bg-white p-6 shadow-xl space-y-4"
			>
				<div>
					<h3 class="text-lg font-semibold text-gray-900">Add storage retention policy</h3>
					<p class="mt-1 text-xs text-gray-500">Existing objects keep their current lock. Only new uploads matching the prefix pick this up.</p>
				</div>

				<div class="space-y-3">
					<label class="block">
						<span class="text-xs font-medium text-gray-700">Key prefix</span>
						<input
							type="text"
							bind:value={policyPrefix}
							placeholder="invoices/"
							required
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						/>
						<span class="mt-1 block text-[11px] text-gray-500">Longest-matching prefix wins. Empty string = whole bucket.</span>
					</label>

					<label class="block">
						<span class="text-xs font-medium text-gray-700">Mode</span>
						<select
							bind:value={policyMode}
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						>
							<option value="compliance">Compliance — not even root credentials can shorten (recommended for §257/§147/§50)</option>
							<option value="governance">Governance — override allowed with s3:BypassGovernanceRetention</option>
						</select>
					</label>

					<label class="block">
						<span class="text-xs font-medium text-gray-700">Retention (years)</span>
						<input
							type="number"
							min="1"
							max="100"
							bind:value={policyYears}
							required
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						/>
					</label>

					<label class="block">
						<span class="text-xs font-medium text-gray-700">Legal basis</span>
						<input
							type="text"
							bind:value={policyBasis}
							placeholder="§257 HGB — 10y commercial records"
							required
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						/>
					</label>
				</div>

				{#if policyDialogError}
					<div class="rounded border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700">
						{policyDialogError}
					</div>
				{/if}

				<div class="flex justify-end gap-2 pt-2">
					<button type="button" onclick={closePolicyDialog} class="cursor-pointer rounded-lg border border-gray-300 px-4 py-2 text-sm font-medium text-gray-700 hover:bg-gray-50">Cancel</button>
					<button
						type="submit"
						disabled={policySaving}
						class="cursor-pointer rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 disabled:opacity-50 disabled:cursor-not-allowed"
					>
						{policySaving ? 'Saving…' : 'Save policy'}
					</button>
				</div>
			</form>
		</div>
	{/if}

	{#if destDialogOpen}
		<div class="fixed inset-0 z-50 flex items-center justify-center p-4">
			<button
				type="button"
				aria-label="Close dialog"
				onclick={closeDestDialog}
				class="absolute inset-0 bg-black/40 cursor-default"
			></button>
			<form
				onsubmit={saveDest}
				class="relative w-full max-w-md rounded-lg bg-white p-6 shadow-xl space-y-4"
			>
				<div>
					<h3 class="text-lg font-semibold text-gray-900">Add SIEM destination</h3>
					<p class="mt-1 text-xs text-gray-500">The deliverer starts from the most recent audit event onward — pre-registration history is not back-filled. Existing WORM archive stays authoritative for older records.</p>
				</div>

				<div class="space-y-3">
					<label class="block">
						<span class="text-xs font-medium text-gray-700">Kind</span>
						<select
							bind:value={destKind}
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						>
							<option value="webhook">Webhook — HMAC-signed POST to an https endpoint</option>
							<option value="syslog">Syslog — RFC 5424 over TCP/TLS</option>
						</select>
					</label>

					<label class="block">
						<span class="text-xs font-medium text-gray-700">Endpoint</span>
						<input
							type="text"
							bind:value={destEndpoint}
							placeholder={destKind === 'webhook' ? 'https://siem.example.com/audit' : 'siem.example.com:6514'}
							required
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						/>
						<span class="mt-1 block text-[11px] text-gray-500">
							{destKind === 'webhook'
								? 'https only — plaintext http is rejected.'
								: 'host:port; TLS-only at delivery.'}
							Internal targets (localhost, RFC1918, link-local, cloud metadata IPs) are rejected — SSRF prevention.
						</span>
					</label>

					<label class="block">
						<span class="text-xs font-medium text-gray-700">Vault secret name (optional)</span>
						<input
							type="text"
							bind:value={destSecretRef}
							placeholder={destKind === 'webhook' ? 'siem_hmac_secret' : 'siem_tls_client_cert'}
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						/>
						<span class="mt-1 block text-[11px] text-gray-500">
							{destKind === 'webhook'
								? 'HMAC signing secret. Leave empty to send unsigned — the sink cannot authenticate the stream.'
								: 'Optional TLS client cert vault key. Leave empty for server-cert-only TLS.'}
						</span>
					</label>

					<label class="block">
						<span class="text-xs font-medium text-gray-700">Format</span>
						<select
							bind:value={destFormat}
							class="mt-1 w-full rounded-lg border border-gray-300 px-3 py-2 text-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none"
						>
							<option value="json">JSON (native envelope)</option>
							<option value="cef">CEF (Common Event Format — for ArcSight / Splunk / Elastic)</option>
						</select>
					</label>
				</div>

				{#if destDialogError}
					<div class="rounded border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700">
						{destDialogError}
					</div>
				{/if}

				<div class="flex justify-end gap-2 pt-2">
					<button type="button" onclick={closeDestDialog} class="cursor-pointer rounded-lg border border-gray-300 px-4 py-2 text-sm font-medium text-gray-700 hover:bg-gray-50">Cancel</button>
					<button
						type="submit"
						disabled={destSaving}
						class="cursor-pointer rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 disabled:opacity-50 disabled:cursor-not-allowed"
					>
						{destSaving ? 'Saving…' : 'Add destination'}
					</button>
				</div>
			</form>
		</div>
	{/if}
{/if}
</div>
