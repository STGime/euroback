<script lang="ts">
	import { PRO_PLUS_PRICE_LABEL } from '$lib/plans';
	import { onMount } from 'svelte';
	import { api, type PlanLimits } from '$lib/api.js';

	let limits: PlanLimits[] = $state([]);
	let loading = $state(true);
	let signedIn = $state(false);
	// Team-tier closed-beta gate (M2). When true, the Team column
	// swaps its "Coming soon" copy for a live "Create Team project"
	// CTA that deep-links into /projects?new=team.
	let hasTeamBeta = $state(false);

	// Team-tier beta-access request modal (opens when a signed-in
	// user without team_beta_access clicks "Request beta access" on
	// the Team card). Submits to /platform/team-beta-request/, which
	// writes contact_requests + fires the Discord ping.
	let requestOpen = $state(false);
	let requestMessage = $state('');
	let requestBusy = $state(false);
	let requestSuccess = $state(false);
	let requestError = $state<string | null>(null);

	function openTeamBetaRequest() {
		requestMessage = '';
		requestError = null;
		requestSuccess = false;
		requestBusy = false;
		requestOpen = true;
	}

	function closeTeamBetaRequest() {
		if (requestBusy) return;
		requestOpen = false;
	}

	async function submitTeamBetaRequest(e: Event) {
		e.preventDefault();
		if (requestBusy || requestSuccess) return;
		if (requestMessage.trim().length < 10) {
			requestError = 'Tell us a little about your use case (at least 10 characters).';
			return;
		}
		requestBusy = true;
		requestError = null;
		try {
			await api.requestTeamBetaAccess(requestMessage.trim());
			requestSuccess = true;
		} catch (err: unknown) {
			requestError = err instanceof Error ? err.message : 'Request failed.';
		} finally {
			requestBusy = false;
		}
	}

	onMount(async () => {
		// Only fetch live limits when the visitor is already signed in.
		// /platform/config/plans is auth-gated; calling it anonymously
		// would 401 and the api wrapper's 401 handler force-redirects
		// to /login — fatal on a public marketing page. Anonymous
		// visitors see the static defaults inline below.
		signedIn = !!api.getToken();
		if (!signedIn) {
			loading = false;
			return;
		}
		try {
			// Load plans + profile in parallel so the Team CTA
			// resolves at the same time as the limits.
			const [plansRes, profile] = await Promise.all([
				api.getPlans(),
				api.getProfile().catch(() => null)
			]);
			limits = plansRes;
			if (profile) hasTeamBeta = !!profile.team_beta_access;
		} catch {
			// Falls back to the hard-coded defaults below.
		} finally {
			loading = false;
		}
	});

	let freePlan = $derived(limits.find(p => p.plan === 'free'));
	let proPlan = $derived(limits.find(p => p.plan === 'pro'));
	// Team + Legal Team live-fetched from plan_limits so the pricing
	// page tracks migration 000085 / 000087 exactly and can never
	// drift into promising a limit the platform doesn't enforce.
	// Fallbacks below match the values seeded by those migrations at
	// the time this page was written; if the DB says otherwise, the
	// DB wins.
	let teamPlan = $derived(limits.find(p => p.plan === 'team'));
	// Listed by GET /platform/config/plans only while Pro+ can be bought,
	// so its card and column appear exactly then.
	let proPlusPlan = $derived(limits.find(p => p.plan === 'pro_plus'));
	let legalPlan = $derived(limits.find(p => p.plan === 'legal_team'));

	// Unlimited-sentinel resolver: several fields on plan_limits use
	// 0 as an "unlimited" marker (webhooks, cron). Preserve that
	// semantic here so a live-fetched 0 renders as "Unlimited" and
	// only a real numeric limit renders as itself.
	function limitOrUnlimited(n: number | undefined, fallback: string): string {
		if (n === undefined) return fallback;
		if (n === 0) return 'Unlimited';
		return String(n);
	}

	function fmt(mb: number | undefined, fallback: string): string {
		if (mb === undefined) return fallback;
		if (mb >= 1024) return (mb / 1024).toFixed(0) + ' GB';
		return mb + ' MB';
	}

	function kmau(n: number | undefined, fallback: string): string {
		if (n === undefined) return fallback;
		if (n >= 1000) return (n / 1000).toFixed(0) + 'k';
		return String(n);
	}

	// Rows in the comparison table. `free`/`pro`/`team` render verbatim
	// (strings) or as check/dash (booleans). Team column values are
	// mostly `'Coming soon'` — Team tier is planned per the monetization
	// proposal but not shipped yet, so the column signals intent without
	// falsely advertising availability. `category` groups consecutive
	// rows under a sub-header.
	//
	// Phase B tightening (migration 000075) halves four Free caps —
	// MAU / storage / bandwidth / realtime cxns. The fallback strings
	// below reflect the NEW (post-migration) values so anonymous
	// visitors see the tight numbers even before the live-fetch runs.
	//
	// Team column status legend (post-#579 / #584 / #585 / this PR):
	//   - `true`  — shipped in closed beta, working today for anyone
	//               with team_beta_access granted.
	//   - specific value — shipped, matches the Pro row's shape.
	//   - 'Coming soon' — genuinely not shipped (SAML, RBAC, SOC 2,
	//                     custom domain, uptime SLA, quota alerts).
	//   Do NOT flip a row to `true` without a visible feature behind
	//   it — customers cross-check the docs page and any dishonest
	//   cell erodes trust fast.
	let rows = $derived([
		{ category: 'Database & storage' },
		{ label: 'Database size', free: fmt(freePlan?.db_size_mb, '500 MB'), pro: fmt(proPlan?.db_size_mb, '5 GB'), team: fmt(teamPlan?.db_size_mb, '100 GB'), legal: fmt(legalPlan?.db_size_mb, '100 GB') },
		{ label: 'File storage', free: fmt(freePlan?.storage_mb, '500 MB'), pro: fmt(proPlan?.storage_mb, '50 GB'), team: fmt(teamPlan?.storage_mb, '500 GB'), legal: fmt(legalPlan?.storage_mb, '500 GB') },
		{ label: 'Egress bandwidth', free: fmt(freePlan?.bandwidth_mb, '2 GB') + '/mo', pro: fmt(proPlan?.bandwidth_mb, '100 GB') + '/mo', team: fmt(teamPlan?.bandwidth_mb, '1 TB') + '/mo', legal: fmt(legalPlan?.bandwidth_mb, '1 TB') + '/mo' },
		{ label: 'Upload size', free: (freePlan?.upload_size_mb ?? 10) + ' MB', pro: (proPlan?.upload_size_mb ?? 50) + ' MB', team: (teamPlan?.upload_size_mb ?? 500) + ' MB', legal: (legalPlan?.upload_size_mb ?? 500) + ' MB' },
		{ label: 'Dedicated Postgres instance', free: false, pro: false, team: true, legal: true },
		{ label: 'Daily backups + on-demand snapshots (7-day retention)', free: false, pro: false, team: true, legal: true },

		{ category: 'Auth & API' },
		{ label: 'Monthly active users', free: kmau(freePlan?.mau_limit, '5k'), pro: kmau(proPlan?.mau_limit, '100k'), team: kmau(teamPlan?.mau_limit, '1M'), legal: kmau(legalPlan?.mau_limit, '1M') },
		{ label: 'API rate limit', free: (freePlan?.rate_limit_rps ?? 100) + ' rps', pro: (proPlan?.rate_limit_rps ?? 1000) + ' rps', team: (teamPlan?.rate_limit_rps ?? 5000) + ' rps', legal: (legalPlan?.rate_limit_rps ?? 5000) + ' rps' },
		{ label: 'Realtime concurrent connections (up to)', free: String(freePlan?.ws_connections ?? 50), pro: kmau(proPlan?.ws_connections, '10k'), team: kmau(teamPlan?.ws_connections, '50k'), legal: kmau(legalPlan?.ws_connections, '50k') },
		{ label: 'Email + password, magic links, social login (Google / GitHub / LinkedIn / Apple)', free: true, pro: true, team: true, legal: true },
		{ label: 'Phone (SMS OTP) sign-in', free: false, pro: true, team: true, legal: true },
		{ label: 'Passkey multi-factor authentication for console sign-in (Face ID, Touch ID, Windows Hello, security keys)', free: true, pro: true, team: true, legal: true },
		{ label: 'SSO (OIDC) for console sign-in — Google Workspace, Microsoft Entra ID, Okta, Authentik, any OIDC IdP', free: false, pro: false, team: true, legal: true },
		{ label: 'SSO (SAML) for console sign-in', free: false, pro: false, team: 'Coming soon', legal: 'Coming soon' },
		{ label: 'Organizations — invite teammates, org-level admin / member roles', free: false, pro: false, team: true, legal: true },
		{ label: 'Email notification on org invite', free: false, pro: false, team: true, legal: true },
		{ label: 'Enforce SSO for org members (password sessions cannot reach org projects)', free: false, pro: false, team: true, legal: true },
		{ label: 'Mix Team / Pro / Free projects under one org', free: false, pro: false, team: true, legal: true },
		{ label: 'Project RBAC (Owner / Admin / Developer / Read-only)', free: false, pro: false, team: 'Coming soon', legal: 'Coming soon' },

		{ category: 'Automation & integrations' },
		{ label: 'Edge functions', free: String(freePlan?.edge_function_limit ?? 50), pro: String(proPlan?.edge_function_limit ?? 500), team: limitOrUnlimited(teamPlan?.edge_function_limit, 'Unlimited'), legal: limitOrUnlimited(legalPlan?.edge_function_limit, 'Unlimited') },
		{ label: 'Scheduled jobs (cron)', free: '2', pro: 'Unlimited', team: 'Unlimited', legal: 'Unlimited' },
		{ label: 'Webhooks', free: String(freePlan?.webhook_limit ?? 3), pro: limitOrUnlimited(proPlan?.webhook_limit, 'Unlimited'), team: limitOrUnlimited(teamPlan?.webhook_limit, 'Unlimited'), legal: limitOrUnlimited(legalPlan?.webhook_limit, 'Unlimited') },
		{ label: 'Custom email templates', free: false, pro: true, team: !!(teamPlan?.custom_templates ?? true), legal: !!(legalPlan?.custom_templates ?? true) },
		{ label: 'Custom domain (CNAME your own domain)', free: false, pro: 'Coming soon', team: 'Coming soon', legal: 'Coming soon' },
		{ label: 'Bring-your-own SMTP for auth mail', free: false, pro: true, team: !!(teamPlan?.byo_smtp ?? true), legal: !!(legalPlan?.byo_smtp ?? true) },
		{ label: 'Slack / webhook quota alerts', free: false, pro: 'Coming soon', team: 'Coming soon', legal: 'Coming soon' },

		{ category: 'Lifecycle' },
		{ label: 'Idle-project pause after 30 days', free: 'Auto', pro: 'Never', team: 'Never', legal: 'Never' },

		{ category: 'Operations' },
		{ label: 'Log retention', free: (freePlan?.log_retention_days ?? 1) + ' day', pro: (proPlan?.log_retention_days ?? 30) + ' days', team: (teamPlan?.log_retention_days ?? 90) + ' days', legal: (legalPlan?.log_retention_days ?? 90) + ' days' },
		{ label: 'Projects per account', free: String(freePlan?.project_limit ?? 2), pro: limitOrUnlimited(proPlan?.project_limit, 'Unlimited') + ' (+ 10 Free)', team: limitOrUnlimited(teamPlan?.project_limit, 'Unlimited') + ' (+ 10 Free)', legal: limitOrUnlimited(legalPlan?.project_limit, 'Unlimited') },
		{ label: 'Priority email support (24 h SLA)', free: false, pro: false, team: 'Coming soon', legal: 'Coming soon' },
		{ label: 'Uptime SLA (99.9 %)', free: false, pro: false, team: 'Coming soon', legal: 'Coming soon' },

		{ category: 'Sovereignty & compliance' },
		{ label: 'EU-hosted infrastructure (Scaleway, France)', free: true, pro: true, team: true, legal: true },
		{ label: 'GDPR by design', free: true, pro: true, team: true, legal: true },
		{ label: 'DPA report (Article 30)', free: true, pro: true, team: true, legal: true },
		{ label: 'Audit log', free: true, pro: true, team: true, legal: true },
		{ label: 'DSAR API (Article 15 + 20 export endpoints)', free: 'API', pro: 'API', team: 'API', legal: 'API' },
		{ label: 'DSAR console — one-click export', free: false, pro: true, team: true, legal: true },
		{ label: 'SOC 2 Type II attestation', free: false, pro: false, team: 'Coming soon', legal: 'Coming soon' },

		{ category: 'German legal-tech retention' },
		// Legal Team ships these today for beta users; GA pricing
		// TBD. Row cells show "Beta" so a buyer cross-checking the
		// /legal page (which describes them present-tense) doesn't
		// see a "Coming soon" that contradicts the pitch. See #417
		// review 🟡.
		{ label: 'WORM per-prefix retention (S3 Object Lock)', free: false, pro: false, team: false, legal: 'Beta' },
		{ label: 'Ad-hoc retention holds (row / object)', free: false, pro: false, team: false, legal: 'Beta' },
		{ label: 'DSAR erasure respects legal holds', free: false, pro: false, team: false, legal: 'Beta' },
		{ label: 'Audit-log retention', free: '90 days', pro: '90 days', team: '1 year', legal: '10 years' },
		{ label: '§50 BRAO / §257 HGB / §147 AO ready', free: false, pro: false, team: false, legal: 'Beta' },
	]);

	// Pro+ column: Pro's value except where Pro+ differs (its own
	// database and the limits from plan_limits). Shown only while
	// proPlusPlan is listed.
	let proPlusOverrides = $derived<Record<string, string | boolean>>({
		'Database size': fmt(proPlusPlan?.db_size_mb, '25 GB'),
		'File storage': fmt(proPlusPlan?.storage_mb, '200 GB'),
		'Egress bandwidth': fmt(proPlusPlan?.bandwidth_mb, '500 GB') + '/mo',
		'Dedicated Postgres instance': true,
		'Daily backups + on-demand snapshots (7-day retention)': true,
		'Monthly active users': kmau(proPlusPlan?.mau_limit, '250k'),
		'Realtime concurrent connections (up to)': kmau(proPlusPlan?.ws_connections, '25k'),
		// The rest from the pro_plus row too, so the column follows
		// plan_limits if the row ever stops matching Pro's.
		'Upload size': (proPlusPlan?.upload_size_mb ?? 50) + ' MB',
		'API rate limit': (proPlusPlan?.rate_limit_rps ?? 1000) + ' rps',
		'Edge functions': String(proPlusPlan?.edge_function_limit ?? 500),
		'Webhooks': limitOrUnlimited(proPlusPlan?.webhook_limit, 'Unlimited'),
		'Log retention': (proPlusPlan?.log_retention_days ?? 30) + ' days',
		'Projects per account': limitOrUnlimited(proPlusPlan?.project_limit, 'Unlimited') + ' (+ 10 Free)',
	});
	let tableRows = $derived(
		rows.map((r) =>
			'label' in r && r.label !== undefined
				? { ...r, proplus: r.label in proPlusOverrides ? proPlusOverrides[r.label] : r.pro }
				: r
		) as Array<(typeof rows)[number] & { proplus?: string | boolean }>
	);
</script>

<svelte:head>
	<title>Pricing — Eurobase · EU-sovereign backend, GDPR-compliant, legal-tech ready</title>
	<meta name="description" content="Eurobase pricing: Free for personal + development use, €25/mo Pro for commercial, Team for SMBs with dedicated Postgres + SSO (OIDC) + organizations, Legal Team for German legal-tech startups needing §257 HGB / §50 BRAO / §147 AO retention. EU-sovereign Backend-as-a-Service hosted in France, made in Berlin. GDPR by design, DSAR built-in, no US CLOUD Act exposure." />
	<meta name="keywords" content="EU sovereign BaaS, GDPR compliant backend, DSGVO Backend-as-a-Service, Backend Deutschland, legal-tech backend, Kanzlei-Software Hosting, §257 HGB retention, WORM Object Storage, Rechtsanwalt SaaS DSGVO, EU alternative Firebase, EU alternative Supabase, EU SSO OIDC, Google Workspace SSO, Microsoft Entra ID SSO" />
	<meta property="og:title" content="Eurobase — EU-sovereign backend for GDPR-conscious startups, including German legal-tech" />
	<meta property="og:description" content="Free to start, €25/mo Pro, Team with dedicated Postgres + SSO (OIDC) + organizations, WORM retention + §257 HGB / §50 BRAO / §147 AO compliance on Legal Team. Made in Berlin. Hosted in France. Zero DevOps." />
	<meta property="og:type" content="website" />
	<link rel="canonical" href="https://eurobase.app/pricing" />
</svelte:head>

<div class="min-h-screen bg-gray-50">
	<!-- Top bar (minimal — no nav on this public page) -->
	<header class="border-b border-gray-200 bg-white">
		<div class="mx-auto flex max-w-6xl items-center justify-between px-6 py-4">
			<a href="/" class="text-lg font-bold text-gray-900">Eurobase</a>
			<div class="flex items-center gap-3 text-sm">
				<a href="/docs" class="text-gray-600 hover:text-gray-900">Docs</a>
				{#if signedIn}
					<a href="/projects" class="rounded-lg bg-eurobase-600 px-4 py-2 font-semibold text-white shadow-sm hover:bg-eurobase-700 transition-colors">Back to dashboard</a>
				{:else}
					<a href="/login" class="text-gray-600 hover:text-gray-900">Sign in</a>
					<a href="/login" class="rounded-lg bg-eurobase-600 px-4 py-2 font-semibold text-white shadow-sm hover:bg-eurobase-700 transition-colors">Get started</a>
				{/if}
			</div>
		</div>
	</header>

	<!-- Hero -->
	<section class="mx-auto max-w-6xl px-6 pt-16 pb-6 text-center">
		<h1 class="text-4xl font-bold tracking-tight text-gray-900 sm:text-5xl">Simple, transparent pricing.</h1>
		<p class="mt-4 text-lg text-gray-600">The EU-sovereign Backend-as-a-Service, made in Berlin. Free to start; €25/mo when you go to production; Team for SMBs; a dedicated Legal Team tier for German legal-tech startups is on the way.</p>
	</section>

	<!-- Why Eurobase — the differentiators, right under the hero -->
	<section class="mx-auto max-w-6xl px-6 pb-6">
		<div class="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
			<div class="rounded-xl border border-gray-200 bg-white p-5">
				<div class="flex items-center gap-2 text-eurobase-700">
					<svg class="h-5 w-5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M13 10V3L4 14h7v7l9-11h-7z"/></svg>
					<p class="text-sm font-semibold text-gray-900">Zero DevOps</p>
				</div>
				<p class="mt-2 text-sm text-gray-600">Postgres, storage, auth, edge functions, cron, webhooks — all wired up and monitored. You write app code; we run the boring parts.</p>
			</div>
			<div class="rounded-xl border border-gray-200 bg-white p-5">
				<div class="flex items-center gap-2 text-eurobase-700">
					<svg class="h-5 w-5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M3 12l9-9 9 9M4 10v10a1 1 0 001 1h5v-6h4v6h5a1 1 0 001-1V10"/></svg>
					<p class="text-sm font-semibold text-gray-900">EU-sovereign</p>
				</div>
				<p class="mt-2 text-sm text-gray-600">All data on Scaleway (France). No US cloud, no CLOUD Act exposure. Sub-processor list published; DPA (Article 30) report generated per project.</p>
			</div>
			<div class="rounded-xl border border-gray-200 bg-white p-5">
				<div class="flex items-center gap-2 text-eurobase-700">
					<svg class="h-5 w-5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M9 12l2 2 4-4m5.618-4.016A11.955 11.955 0 0112 2.944a11.955 11.955 0 01-8.618 3.04A12.02 12.02 0 003 9c0 5.591 3.824 10.29 9 11.622 5.176-1.332 9-6.03 9-11.622 0-1.042-.133-2.052-.382-3.016z"/></svg>
					<p class="text-sm font-semibold text-gray-900">GDPR by design</p>
				</div>
				<p class="mt-2 text-sm text-gray-600">DSAR export API (Articles 15 + 20) open on every tier — even Free. One-click console export from Pro up. Audit log on every project.</p>
			</div>
			<div class="rounded-xl border border-gray-200 bg-white p-5">
				<div class="flex items-center gap-2 text-eurobase-700">
					<svg class="h-5 w-5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M12 6v6m0 0v6m0-6h6m-6 0H6"/></svg>
					<p class="text-sm font-semibold text-gray-900">Open export</p>
				</div>
				<p class="mt-2 text-sm text-gray-600">Your data is yours. <code class="rounded bg-gray-100 px-1 text-[11px]">eurobase db dump</code> gives you a standard <code class="rounded bg-gray-100 px-1 text-[11px]">pg_dump</code> you can migrate anywhere. No lock-in.</p>
			</div>
		</div>
	</section>

	<!-- NEW — recent shipments -->
	<section class="mx-auto max-w-6xl px-6 pb-6">
		<div class="rounded-xl border border-emerald-200 bg-emerald-50/60 p-5 sm:p-6">
			<div class="flex items-center gap-2">
				<span class="rounded-full bg-emerald-600 px-2 py-0.5 text-[10px] font-bold uppercase tracking-wider text-white">New</span>
				<h2 class="text-base font-semibold text-emerald-900">Recent shipments</h2>
			</div>
			<ul class="mt-3 grid grid-cols-1 gap-2 text-sm text-emerald-900 sm:grid-cols-2 lg:grid-cols-4">
				<li class="flex gap-2"><span class="text-emerald-600">✓</span><span><strong>SSO (OIDC) for Team</strong> — Google Workspace, Microsoft Entra ID, Okta, Authentik. Organizations + org-level admin / member roles.</span></li>
				<li class="flex gap-2"><span class="text-emerald-600">✓</span><span><strong>Dedicated Postgres on {proPlusPlan ? 'Pro+ and Team' : 'Team'}</strong> — direct <code class="rounded bg-white/60 px-1 text-[11px]">DATABASE_URL</code> for Payload, Prisma, Drizzle.</span></li>
				<li class="flex gap-2"><span class="text-emerald-600">✓</span><span><strong>Payment-first Pro checkout</strong> — pay via Mollie, project auto-provisions on webhook.</span></li>
				<li class="flex gap-2"><span class="text-emerald-600">✓</span><span><strong>Legal Team preview</strong> — WORM retention + §257 HGB / §50 BRAO / §147 AO holds. <a href="/legal" class="underline hover:no-underline">See the legal-tech page</a>.</span></li>
			</ul>
		</div>
	</section>

	<!-- Who it's for — one honest sentence -->
	<section class="mx-auto max-w-6xl px-6 pb-10 text-center">
		<p class="text-sm text-gray-600">
			<span class="font-semibold text-gray-800">Built for</span>
			indie developers shipping side projects,
			startups going to production without hiring a DevOps engineer,
			agencies handing off EU-hosted backends to their clients,
			and
			<a href="/legal" class="text-eurobase-700 hover:text-eurobase-800 underline decoration-eurobase-300 underline-offset-2 font-medium">legal-tech startups in Germany</a>
			that need §257 HGB / §50 BRAO / §147 AO-grade retention on top of a modern developer stack.
		</p>
	</section>

	<!-- Tier cards -->
	<section class="mx-auto max-w-6xl px-6 pb-12">
		<div class="grid grid-cols-1 gap-6 md:grid-cols-2 {proPlusPlan ? 'lg:grid-cols-3' : 'lg:grid-cols-4'}">
			<!-- Free -->
			<div class="rounded-2xl border border-gray-200 bg-white p-8 shadow-sm">
				<h2 class="text-xl font-semibold text-gray-900">Free</h2>
				<p class="mt-1 text-sm text-gray-500">For personal projects, learning, and development. Non-commercial use only.</p>
				<div class="mt-6 flex items-baseline gap-1">
					<span class="text-4xl font-bold text-gray-900">€0</span>
					<span class="text-sm text-gray-500">/mo</span>
				</div>
				<a href="/login" class="mt-6 block rounded-lg border border-gray-300 bg-white px-4 py-2.5 text-center text-sm font-semibold text-gray-700 shadow-sm hover:bg-gray-50 transition-colors">Start free</a>
				<ul class="mt-6 space-y-2 text-sm text-gray-700">
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>{fmt(freePlan?.db_size_mb, '500 MB')} database, {fmt(freePlan?.storage_mb, '500 MB')} file storage</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>{kmau(freePlan?.mau_limit, '5k')} monthly active users</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>Up to {freePlan?.ws_connections ?? 50} realtime connections</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>{freePlan?.edge_function_limit ?? 50} edge functions, {freePlan?.webhook_limit ?? 3} webhooks</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>{freePlan?.project_limit ?? 2} Free projects per account</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>EU-hosted, GDPR-by-design</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span class="text-xs italic text-amber-600">Projects auto-pause after 30 days idle</span></li>
				</ul>
			</div>

			<!-- Pro -->
			<div class="relative rounded-2xl border-2 border-eurobase-600 bg-white p-8 shadow-lg">
				<span class="absolute -top-3 right-6 rounded-full bg-eurobase-600 px-3 py-1 text-xs font-semibold text-white shadow">For production</span>
				<h2 class="text-xl font-semibold text-gray-900">Pro</h2>
				<p class="mt-1 text-sm text-gray-500">Commercial use — production apps, side businesses, agency work, internal tools.</p>
				<div class="mt-6 flex items-baseline gap-1">
					<span class="text-4xl font-bold text-gray-900">€25</span>
					<span class="text-sm text-gray-500">/mo per project</span>
				</div>
				<a href="/login" class="mt-6 block rounded-lg bg-eurobase-600 px-4 py-2.5 text-center text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 transition-colors">Get Pro</a>
				<ul class="mt-6 space-y-2 text-sm text-gray-700">
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>{fmt(proPlan?.db_size_mb, '5 GB')} database, {fmt(proPlan?.storage_mb, '50 GB')} file storage</span></li>
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>{kmau(proPlan?.mau_limit, '100k')} MAU, {(proPlan?.rate_limit_rps ?? 1000)} rps</span></li>
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>Up to {kmau(proPlan?.ws_connections, '10k')} realtime connections</span></li>
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>{proPlan?.edge_function_limit ?? 500} edge functions, unlimited cron &amp; webhooks</span></li>
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>{proPlan?.log_retention_days ?? 30}-day log retention, custom email templates</span></li>
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>BYO SMTP for auth mail</span></li>
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span><strong>Never pauses</strong> — Free projects idle-pause after 30 days</span></li>
					<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span><strong>One-click DSAR exports</strong> (Article 15 + 20) — audit-trailed, EU-only</span></li>
				</ul>
			</div>

			{#if proPlusPlan}
				<!-- Pro+: Pro with a database of its own. -->
				<div class="rounded-2xl border border-eurobase-300 bg-white p-8 shadow-sm">
					<h2 class="text-xl font-semibold text-gray-900">Pro+</h2>
					<p class="mt-1 text-sm text-gray-500">Pro with its own dedicated Postgres database.</p>
					<div class="mt-6 flex items-baseline gap-1">
						<span class="text-4xl font-bold text-gray-900">{PRO_PLUS_PRICE_LABEL.replace('/mo', '')}</span>
						<span class="text-sm text-gray-500">/mo per project</span>
					</div>
					<a href="/projects?new=pro_plus" class="mt-6 block rounded-lg border border-eurobase-600 bg-white px-4 py-2.5 text-center text-sm font-semibold text-eurobase-700 shadow-sm hover:bg-eurobase-50 transition-colors">Get Pro+</a>
					<ul class="mt-6 space-y-2 text-sm text-gray-700">
						<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>Everything in Pro</span></li>
						<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span><strong>Dedicated Postgres</strong> with a direct connection URL, encrypted at rest</span></li>
						<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>Daily backups (7 days) and on-demand snapshots</span></li>
						<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>{fmt(proPlusPlan.db_size_mb, '25 GB')} database, {fmt(proPlusPlan.storage_mb, '200 GB')} file storage</span></li>
						<li class="flex gap-2"><span class="text-eurobase-500">✓</span><span>{kmau(proPlusPlan.mau_limit, '250k')} MAU, up to {kmau(proPlusPlan.ws_connections, '25k')} realtime connections</span></li>
					</ul>
				</div>
			{/if}

			<!--
				Team card — closed-beta gate (Team-tier M2).
				  * hasTeamBeta = true  → live "Create Team project" CTA,
				                          "Closed beta, by invitation" note (no free trial).
				  * hasTeamBeta = false → "Coming soon" pill, muted price,
				                          no CTA (existing pre-M2 behaviour).
				The card structure stays the same either way so the grid
				doesn't visually reflow between granted and non-granted
				users.
			-->
			<div class="relative rounded-2xl border {hasTeamBeta ? 'border-2 border-emerald-500 shadow-lg' : 'border-2 border-emerald-300 shadow-sm'} bg-white p-8">
				<span class="absolute -top-3 right-6 rounded-full bg-emerald-600 px-3 py-1 text-xs font-semibold text-white shadow">Closed beta</span>
				<h2 class="text-xl font-semibold text-gray-900">Team</h2>
				<p class="mt-1 text-sm text-gray-500">For SMBs running production on Eurobase.</p>
				<div class="mt-6">
					<div class="flex items-baseline gap-1">
						<span class="text-4xl font-bold text-gray-900">€149</span>
						<span class="text-sm text-gray-500">/mo per Team project</span>
					</div>
					<p class="mt-1 text-xs text-emerald-700 font-medium">Closed beta, by invitation. No free trial.</p>
					<p class="mt-2 text-xs text-gray-500">Each Team project has its own dedicated Postgres. Your other projects keep their own plan: <strong>€25/mo</strong> Pro (shared cluster, plenty for internal tooling) or Free.</p>
				</div>
				{#if hasTeamBeta}
					<a href="/projects?new=team" class="mt-6 block rounded-lg bg-emerald-600 px-4 py-2.5 text-center text-sm font-semibold text-white shadow-sm hover:bg-emerald-700 transition-colors">
						Create Team project
					</a>
				{:else if signedIn}
					<button
						type="button"
						onclick={openTeamBetaRequest}
						class="mt-6 block w-full rounded-lg bg-emerald-600 px-4 py-2.5 text-center text-sm font-semibold text-white shadow-sm hover:bg-emerald-700 transition-colors cursor-pointer"
					>
						Request beta access
					</button>
				{:else}
					<a href="/login?signup=1" class="mt-6 block rounded-lg bg-emerald-600 px-4 py-2.5 text-center text-sm font-semibold text-white shadow-sm hover:bg-emerald-700 transition-colors">
						Sign up to request access
					</a>
				{/if}
				<ul class="mt-6 space-y-2 text-sm text-gray-600">
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>Everything in Pro, plus:</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>Dedicated Postgres instance</strong> — direct <code class="rounded bg-gray-100 px-1 py-0.5 text-[11px] font-mono">DATABASE_URL</code> for Payload / Prisma / Drizzle</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>Daily backups + on-demand snapshots (7-day retention) — 1 restore/month included</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>High availability (standby node) — €199/mo per Team project <span class="text-xs italic text-amber-600">coming soon</span></span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>SSO (OIDC)</strong> — Google Workspace, Microsoft Entra ID, Okta, Authentik, or any OIDC IdP</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>SSO (SAML) <span class="text-xs italic text-amber-600">coming soon</span></span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>Organizations</strong> — invite teammates by email, org-level admin / member roles, org-owned projects (mix Team + Pro + Free under one org)</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>Enforce SSO for members</strong> — org-level switch: password sessions can't reach org projects, members are sent to your IdP</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>Priority email support (24 h SLA)</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>SOC 2 Type II attestation <span class="text-xs italic text-amber-600">coming later</span></span></li>
				</ul>
			</div>

			<!--
				Legal Team card — separate SKU for German legal-tech
				startups needing WORM-enforced statutory retention on
				top of the Team stack. Closed-beta pricing TBD;
				"Contact us" CTA for now. Cross-links to the dedicated
				/legal marketing page for SEO landing traffic.
			-->
			<div class="relative rounded-2xl border border-dashed border-gray-300 bg-white p-8 shadow-sm">
				<span class="absolute -top-3 right-6 rounded-full bg-amber-500/20 text-amber-700 border border-amber-400/60 px-3 py-1 text-xs font-semibold shadow">Closed beta</span>
				<h2 class="text-xl font-semibold text-gray-900">Legal Team</h2>
				<p class="mt-1 text-sm text-gray-500">For German legal-tech startups needing statutory retention.</p>
				<div class="mt-6 flex items-baseline gap-1">
					<span class="text-4xl font-bold text-gray-400">Contact us</span>
				</div>
				<a href="/legal" class="mt-6 block rounded-lg border border-gray-300 bg-white px-4 py-2.5 text-center text-sm font-semibold text-gray-700 shadow-sm hover:bg-gray-50 transition-colors">
					Learn more &rarr;
				</a>
				<ul class="mt-6 space-y-2 text-sm text-gray-600">
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>Everything in Team, plus:</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>Per-prefix WORM retention</strong> via S3 Object Lock — audit-defensible, admin-key-proof</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>Ad-hoc retention holds</strong> — pin rows or objects when a customer cites a legal basis mid-lifetime</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>Honest DSAR erasure</strong> — held items refused with basis + purgeable-after date, not silent no-op</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span><strong>10-year audit-log retention</strong> matching the statutory data window</span></li>
					<li class="flex gap-2"><span class="text-gray-400">•</span><span>Ready for §50 BRAO, §257 HGB, §147 AO</span></li>
				</ul>
			</div>
		</div>
	</section>

	<!-- How Team billing works -->
	<section class="mx-auto max-w-6xl px-6 pb-12">
		<div class="rounded-2xl border border-emerald-200 bg-white p-6 sm:p-8">
			<h2 class="text-xl font-semibold text-gray-900">How Team billing works</h2>
			<p class="mt-2 text-sm text-gray-600 max-w-3xl">
				Every project has its own plan and is billed on its own. A <strong>Team project costs €149/mo</strong> and runs on its own dedicated Postgres;
				the organisation features (SSO, invites, roles) come with it at no extra cost. Next to your Team projects you can run as many
				<strong>Pro projects (€25/mo)</strong> as you need, and up to <strong>10 Free projects</strong> (2 without a paid project).
			</p>
			<div class="mt-6 grid grid-cols-1 gap-4 sm:grid-cols-3">
				<div class="rounded-xl border border-gray-200 bg-gray-50/60 p-5">
					<p class="text-xs font-semibold uppercase tracking-wide text-gray-500">Example bill</p>
					<p class="mt-2 text-sm text-gray-700">1 Team project + 2 Free projects for staging and demos</p>
					<p class="mt-3 text-2xl font-bold text-gray-900">€149<span class="text-sm font-normal text-gray-500">/mo</span></p>
					<p class="mt-1 text-xs text-gray-500">€149 Team; Free projects cost nothing</p>
				</div>
				<div class="rounded-xl border border-gray-200 bg-gray-50/60 p-5">
					<p class="text-xs font-semibold uppercase tracking-wide text-gray-500">Example bill</p>
					<p class="mt-2 text-sm text-gray-700">1 Team project + 3 Pro projects for internal tooling</p>
					<p class="mt-3 text-2xl font-bold text-gray-900">€224<span class="text-sm font-normal text-gray-500">/mo</span></p>
					<p class="mt-1 text-xs text-gray-500">€149 Team + 3 × €25 Pro</p>
				</div>
				<div class="rounded-xl border border-gray-200 bg-gray-50/60 p-5">
					<p class="text-xs font-semibold uppercase tracking-wide text-gray-500">Example bill</p>
					<p class="mt-2 text-sm text-gray-700">2 Team projects (both need a dedicated database) + 1 Pro</p>
					<p class="mt-3 text-2xl font-bold text-gray-900">€323<span class="text-sm font-normal text-gray-500">/mo</span></p>
					<p class="mt-1 text-xs text-gray-500">2 × €149 Team + €25 Pro</p>
				</div>
			</div>
			<p class="mt-4 text-xs text-gray-500 max-w-3xl">
				{#if proPlusPlan}
					Rule of thumb: Pro for everyday apps (up to 100 k MAU); Pro+ when a project needs its own Postgres; Team when you also need SSO and organizations.
				{:else}
					Rule of thumb: a Team project only where you actually need a dedicated Postgres — everyday internal tooling (up to 100 k MAU) fits Pro.
				{/if}
				Each project is a separate subscription and a separate line on your invoices.
			</p>
		</div>
	</section>

	<!-- Comparison table -->
	<section class="mx-auto max-w-6xl px-6 pb-16">
		<h2 class="text-2xl font-semibold text-gray-900 mb-4">Full comparison</h2>
		<div class="overflow-x-auto rounded-xl border border-gray-200 bg-white shadow-sm">
			<table class="w-full text-sm">
				<thead class="bg-gray-50">
					<tr>
						<th class="px-6 py-3 text-left font-medium text-gray-700"></th>
						<th class="px-6 py-3 text-center font-medium text-gray-700 w-24">Free</th>
						<th class="px-6 py-3 text-center font-medium text-gray-700 w-24">Pro</th>
						{#if proPlusPlan}
							<th class="px-6 py-3 text-center font-medium text-gray-700 w-24">Pro+</th>
						{/if}
						<th class="px-6 py-3 text-center font-medium text-gray-700 w-24">Team <span class="ml-1 text-[10px] uppercase tracking-wide text-emerald-700">Beta</span></th>
						<th class="px-6 py-3 text-center font-medium text-gray-700 w-32">Legal Team <span class="ml-1 text-[10px] uppercase tracking-wide text-emerald-700">Beta</span></th>
					</tr>
				</thead>
				<tbody class="divide-y divide-gray-200">
					{#each tableRows as r}
						{#if r.category}
							<tr class="bg-gray-50">
								<td colspan={proPlusPlan ? 6 : 5} class="px-6 py-2 text-xs font-semibold uppercase tracking-wide text-gray-500">{r.category}</td>
							</tr>
						{:else}
							<tr>
								<td class="px-6 py-3 text-gray-700">{r.label}</td>
								<td class="px-6 py-3 text-center text-gray-600">
									{#if typeof r.free === 'boolean'}
										{#if r.free}<span class="text-emerald-500">✓</span>{:else}<span class="text-gray-300">—</span>{/if}
									{:else if r.free === 'Coming soon'}
										<span class="text-xs italic text-amber-600">{r.free}</span>
									{:else}
										{r.free}
									{/if}
								</td>
								<td class="px-6 py-3 text-center text-gray-900 font-medium">
									{#if typeof r.pro === 'boolean'}
										{#if r.pro}<span class="text-eurobase-600">✓</span>{:else}<span class="text-gray-300">—</span>{/if}
									{:else if r.pro === 'Coming soon'}
										<span class="text-xs italic text-amber-600">{r.pro}</span>
									{:else}
										{r.pro}
									{/if}
								</td>
								{#if proPlusPlan}
									<td class="px-6 py-3 text-center text-gray-900 font-medium">
										{#if typeof r.proplus === 'boolean'}
											{#if r.proplus}<span class="text-eurobase-600">✓</span>{:else}<span class="text-gray-300">—</span>{/if}
										{:else if r.proplus === 'Coming soon'}
											<span class="text-xs italic text-amber-600">{r.proplus}</span>
										{:else}
											{r.proplus}
										{/if}
									</td>
								{/if}
								<td class="px-6 py-3 text-center text-gray-500">
									{#if typeof r.team === 'boolean'}
										{#if r.team}<span class="text-emerald-500">✓</span>{:else}<span class="text-gray-300">—</span>{/if}
									{:else if r.team === 'Coming soon'}
										<span class="text-xs italic text-amber-600">{r.team}</span>
									{:else}
										{r.team}
									{/if}
								</td>
								<td class="px-6 py-3 text-center text-gray-500">
									{#if typeof r.legal === 'boolean'}
										{#if r.legal}<span class="text-emerald-500">✓</span>{:else}<span class="text-gray-300">—</span>{/if}
									{:else if r.legal === 'Coming soon'}
										<span class="text-xs italic text-amber-600">{r.legal}</span>
									{:else if r.legal === 'Beta'}
										<span class="text-xs italic text-emerald-700">{r.legal}</span>
									{:else}
										{r.legal}
									{/if}
								</td>
							</tr>
						{/if}
					{/each}
				</tbody>
			</table>
		</div>
		{#if loading}
			<p class="mt-3 text-xs text-gray-400">Loading live limits…</p>
		{/if}
	</section>

	<!-- Sovereignty footer -->
	<section class="border-t border-gray-200 bg-white">
		<div class="mx-auto max-w-5xl px-6 py-12 text-center">
			<h2 class="text-2xl font-semibold text-gray-900">Made in Berlin. Hosted in France.</h2>
			<p class="mt-3 text-sm text-gray-600 max-w-2xl mx-auto">All Eurobase data lives in EU jurisdiction (Scaleway, France). GDPR by design — DPA report (Article 30), sub-processor list, audit log, and DSAR exports (Article 15 + 20) are built in. <a href="/docs/compliance" class="text-eurobase-600 hover:text-eurobase-700 underline">Read the docs</a>.</p>
			<div class="mt-6 flex items-center justify-center gap-4 text-sm">
				<a href="https://bsky.app/profile/eurobasebaas.bsky.social" target="_blank" rel="noopener noreferrer" class="inline-flex items-center gap-2 text-gray-600 hover:text-eurobase-700 transition-colors">
					<svg class="h-4 w-4" viewBox="0 0 600 530" fill="currentColor" aria-hidden="true">
						<path d="M135.72 44.03C202.216 93.951 273.74 195.17 300 249.49c26.262-54.316 97.782-155.54 164.28-205.46C512.26 8.009 590-19.862 590 68.825c0 17.712-10.155 148.79-16.111 170.07-20.703 73.984-96.144 92.854-163.25 81.433 117.3 19.964 147.14 86.092 82.697 152.22-122.39 125.59-175.91-31.511-189.63-71.766-2.514-7.38-3.69-10.832-3.708-7.896-.017-2.936-1.193.516-3.707 7.896-13.714 40.255-67.233 197.36-189.63 71.766-64.444-66.128-34.605-132.26 82.697-152.22-67.108 11.421-142.55-7.45-163.25-81.433C20.156 217.613 10 86.535 10 68.825c0-88.687 77.742-60.816 125.72-24.795z"/>
					</svg>
					Follow on Bluesky
				</a>
			</div>
		</div>
	</section>
</div>

<!-- Request Team-tier beta access modal. Opens from the Team card
     CTA for signed-in users without team_beta_access. Submits to
     /platform/team-beta-request/ (auth-required) which writes a row
     into contact_requests with source='team_beta_request' + fires a
     Discord ping so ops see the ask in real time. -->
{#if requestOpen}
	<div class="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4">
		<div class="w-full max-w-md rounded-xl bg-white shadow-xl">
			<div class="border-b border-gray-200 px-5 py-3">
				<h3 class="text-base font-semibold text-gray-900">Request Team-tier beta access</h3>
				<p class="mt-1 text-xs text-gray-500">Team is currently a closed beta — free while we finish billing wiring. We'll email you when your slot opens.</p>
			</div>
			{#if requestSuccess}
				<div class="px-5 py-6 text-center">
					<div class="inline-flex h-12 w-12 items-center justify-center rounded-full bg-emerald-100">
						<svg class="h-6 w-6 text-emerald-700" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
							<path stroke-linecap="round" stroke-linejoin="round" d="M4.5 12.75l6 6 9-13.5" />
						</svg>
					</div>
					<h4 class="mt-4 text-base font-semibold text-gray-900">Thanks — we'll be in touch</h4>
					<p class="mt-1 text-sm text-gray-600">We got your request and pinged the team. Expect a reply within a couple of business days.</p>
					<button
						type="button"
						onclick={closeTeamBetaRequest}
						class="mt-6 rounded-md bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 cursor-pointer"
					>
						Close
					</button>
				</div>
			{:else}
				<form onsubmit={submitTeamBetaRequest} class="px-5 py-4 space-y-3">
					<label for="team-beta-message" class="block text-sm font-medium text-gray-700">
						What are you building?
					</label>
					<textarea
						id="team-beta-message"
						bind:value={requestMessage}
						disabled={requestBusy}
						rows="4"
						minlength="10"
						maxlength="5000"
						required
						placeholder="A short paragraph about your project + why you need dedicated Postgres, orgs / SSO, or backups. Helps us prioritise your slot."
						class="w-full rounded-md border border-gray-300 px-3 py-2 text-sm placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none disabled:opacity-50"
					></textarea>
					{#if requestError}
						<p class="text-sm text-red-700">{requestError}</p>
					{/if}
					<div class="flex items-center justify-end gap-2 pt-1">
						<button
							type="button"
							onclick={closeTeamBetaRequest}
							disabled={requestBusy}
							class="rounded-md border border-gray-300 bg-white px-3 py-1.5 text-sm text-gray-700 hover:bg-gray-50 cursor-pointer disabled:opacity-50"
						>
							Cancel
						</button>
						<button
							type="submit"
							disabled={requestBusy || requestMessage.trim().length < 10}
							class="rounded-md bg-emerald-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-emerald-700 disabled:cursor-not-allowed disabled:opacity-40 cursor-pointer"
						>
							{requestBusy ? 'Sending…' : 'Request access'}
						</button>
					</div>
				</form>
			{/if}
		</div>
	</div>
{/if}
