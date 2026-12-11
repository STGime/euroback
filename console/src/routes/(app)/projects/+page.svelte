<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/stores';
	import { api, APIError, type OrgWithMembership, type Project } from '$lib/api.js';
	import { projects, projectsLoading, projectsError, loadProjects, user } from '$lib/stores.js';
	import { get } from 'svelte/store';
	import { defaultProjectOwner } from '$lib/session';
	import { teamOffer, TEAM_PRICE_LABEL, type TeamOffer } from '$lib/teamOffer.js';
	import { PRO_PLUS_PRICE_LABEL, planLabel } from '$lib/plans';

	// Modal state
	let showNewModal = $state(false);
	let newName = $state('');
	let newPlan = $state('free');
	let creating = $state(false);
	let createError = $state('');
	// Team-tier closed-beta gate (M2). Populated on mount from the
	// profile endpoint; controls whether the Team option appears on
	// the plan picker.
	let hasTeamBeta = $state(false);
	let hasLegalTeamBeta = $state(false);
	// Which Team option the picker shows (free beta, paid checkout, or
	// none): see $lib/teamOffer. Never an option the account can't use.
	let teamChoice = $state<TeamOffer>('none');
	let showTeam = $derived(teamChoice === 'beta' || teamChoice === 'paid');
	// Pro+ is offered only while it can be bought (billing config
	// pro_plus_checkout, PRO_PLUS_CHECKOUT_ENABLED on the gateway).
	let showProPlus = $state(false);
	// Plans bought through Mollie before the project exists.
	let isPaidPlan = $derived(newPlan === 'pro' || newPlan === 'pro_plus' || (newPlan === 'team' && teamChoice === 'paid'));
	// More than three plan tiles: a 2×2 grid instead of one row.
	let planGrid = $derived(2 + Number(showProPlus) + Number(showTeam) + Number(hasLegalTeamBeta) > 3);
	// Owner picker: orgs the caller ADMINS (member-role orgs don't
	// show up here — a plain member's project stays personal by
	// default, matching the server-side auto-attach rule). Loaded on
	// mount so the picker doesn't flash the wrong initial state when
	// the modal opens.
	//
	// newOwner encodes the picker's selection:
	//   'personal' → project stays personal (sends org_id: null to
	//                the server, which forces the picker branch and
	//                skips auto-attach).
	//   '<org-id>' → attach to that specific org (server verifies
	//                the caller admins it before honouring).
	//
	// Defaulted to the first admin org (matches pre-picker
	// auto-attach behaviour) so the modal keeps working with one
	// click for the common case; the alternative is a single click
	// to switch to "Personal."
	let adminOrgs = $state<OrgWithMembership[]>([]);
	let newOwner = $state<string>('personal');

	// Derived slug from name
	let newSlug = $derived(
		newName
			.toLowerCase()
			.replace(/[^a-z0-9\s-]/g, '')
			.replace(/\s+/g, '-')
			.replace(/-+/g, '-')
			.replace(/^-|-$/g, '')
	);

	let redirecting = $state(false);

	// Pro-checkout return handling. Mollie redirects to
	// /projects?status=success&pending=<id> on success, ?status=
	// canceled on user-cancel, ?status=failed on payment failure.
	// sessionStorage carries the form state across the Mollie
	// roundtrip so we can restore-and-retry on cancel/fail or
	// navigate to the created project on success. See #406.
	const PENDING_KEY = 'eurobase.pending_project_checkout';
	let checkoutBanner = $state<{ kind: 'polling' | 'canceled' | 'failed' | 'error'; msg: string } | null>(null);

	// returnTo is set by onboarding's Pro-checkout branch so the
	// success path lands the user back in the wizard (step 2)
	// instead of the project dashboard. Absent for /projects
	// modal-started checkouts, which default to the dashboard.
	function readPendingIntent(): {
		pendingId: string;
		name: string;
		slug: string;
		region: string;
		plan: string;
		returnTo?: string;
	} | null {
		if (typeof sessionStorage === 'undefined') return null;
		const raw = sessionStorage.getItem(PENDING_KEY);
		if (!raw) return null;
		try {
			return JSON.parse(raw);
		} catch {
			sessionStorage.removeItem(PENDING_KEY);
			return null;
		}
	}

	function clearPendingIntent(): void {
		if (typeof sessionStorage !== 'undefined') {
			sessionStorage.removeItem(PENDING_KEY);
		}
	}

	// Dismiss the terminal banner (error/canceled/failed). Also
	// strips ?status= / ?pending= from the URL so a refresh
	// doesn't reopen the same banner on the same URL. Uses
	// replaceState instead of goto to avoid a full navigation
	// cycle — we're just cleaning the address bar.
	function dismissCheckoutBanner(): void {
		checkoutBanner = null;
		clearPendingIntent();
		if (typeof window !== 'undefined') {
			const url = new URL(window.location.href);
			url.searchParams.delete('status');
			url.searchParams.delete('pending');
			window.history.replaceState({}, '', url.toString());
		}
	}

	// Poll listProjects for a project matching the pending slug.
	// The webhook creates the project after Mollie confirms — it
	// may lag the redirect by a few seconds. Cap attempts so a
	// webhook-delivery failure doesn't spin forever.
	async function pollForProject(slug: string, maxAttempts = 10): Promise<Project | null> {
		for (let i = 0; i < maxAttempts; i++) {
			try {
				const list = await api.listProjects();
				const found = list.find((p) => p.slug === slug);
				if (found) return found;
			} catch {
				// swallow transient list failures, keep polling
			}
			await new Promise((r) => setTimeout(r, 1500));
		}
		return null;
	}

	async function handleMollieReturn(): Promise<boolean> {
		const status = $page.url.searchParams.get('status');
		const pendingParam = $page.url.searchParams.get('pending');
		if (!status || !pendingParam) return false;

		const intent = readPendingIntent();
		// Missing sessionStorage intent = tab reopened / user cleared
		// storage / different device. We can still poll if we have
		// the pending param, but slug matching needs the slug. Fall
		// back to reloading projects and letting the user see the
		// (possibly-created) list.
		if (!intent) {
			checkoutBanner = { kind: 'error', msg: 'Payment session expired. Refreshing project list.' };
			await loadProjects();
			return true;
		}

		if (status === 'success') {
			// Honest banner language. Mollie's redirect fires whether
			// the user paid, canceled, or bounced — the `?status=`
			// param is hardcoded by our backend, not derived from
			// actual payment state (see #406 debugging session
			// 2026-08-16 when a user picked "Paid" on Mollie's page
			// but Mollie processed it as `open` and we kept
			// insisting "Payment received…" while polling for a
			// project that would never exist). Say "checking
			// status" until polling confirms a project — the
			// project's existence IS proof of paid + webhook fired.
			checkoutBanner = { kind: 'polling', msg: 'Checking payment status…' };
			const found = await pollForProject(intent.slug);
			clearPendingIntent();
			if (found) {
				// Route based on where the checkout was started.
				// Onboarding wizard → continue to step 2 (auth
				// config); modal / other → land on the project
				// dashboard as before.
				if (intent.returnTo === '/onboarding') {
					goto(`/onboarding?resume=${found.id}`);
				} else {
					goto(`/p/${found.id}`);
				}
				return true;
			}
			checkoutBanner = {
				kind: 'error',
				msg: 'We haven\'t received payment confirmation yet. If you completed the payment, it should appear in your list within a minute. If you canceled or the payment failed, please try again.',
			};
			await loadProjects();
			return true;
		}

		if (status === 'canceled') {
			// User closed Mollie's tab or picked cancel. sessionStorage
			// values pre-fill the modal so they can retry without
			// re-typing.
			checkoutBanner = { kind: 'canceled', msg: 'Checkout canceled. No payment was taken.' };
			showNewModal = true;
			newName = intent.name;
			newPlan = intent.plan;
			clearPendingIntent();
			return true;
		}

		if (status === 'failed') {
			checkoutBanner = {
				kind: 'failed',
				msg: 'Payment failed. Please try again with a different card, or contact your bank.',
			};
			showNewModal = true;
			newName = intent.name;
			newPlan = intent.plan;
			clearPendingIntent();
			return true;
		}
		return false;
	}

	onMount(async () => {
		// Load profile + orgs in parallel with projects so the Team
		// option + the owner picker are wired the moment the modal
		// opens. Failures are non-fatal — hasTeamBeta stays false and
		// the owner picker collapses to the "Personal" default.
		const [_, profile, orgsRes, billingCfg] = await Promise.all([
			loadProjects(),
			api.getProfile().catch(() => null),
			api.listOrgs().catch(() => null),
			api.getBillingConfig().catch(() => null)
		]);
		if (profile) {
			hasTeamBeta = !!profile.team_beta_access;
			hasLegalTeamBeta = !!profile.legal_team_beta_access;
		}
		teamChoice = teamOffer(profile, billingCfg);
		showProPlus = !!(billingCfg?.enabled && billingCfg.pro_plus_checkout);
		if (orgsRes?.orgs) {
			// Admin orgs only — matches the server-side auto-attach
			// rule (a plain member's project stays personal). Sorted
			// so the pick list is stable across renders.
			adminOrgs = orgsRes.orgs
				.filter((o) => o.role === 'admin')
				.sort((a, b) => a.name.localeCompare(b.name));
		}

		// Post-Mollie return handling. If we're landing here from a
		// Pro checkout, this either navigates away (success) or shows
		// a banner + reopens the modal (canceled/failed).
		if (await handleMollieReturn()) {
			return;
		}

		// Auto-redirect new users (0 projects) to onboarding.
		if ($projects.length === 0 && !$projectsError) {
			redirecting = true;
			goto('/onboarding');
			return;
		}

		// Deep link from pricing page: /projects?new=team opens the
		// modal pre-set to Team. Only honoured if the user actually
		// has beta access — otherwise silently ignored. Same shape
		// for legal_team.
		const wantNew = $page.url.searchParams.get('new');
		if (wantNew === 'team' && showTeam) {
			openModal('team');
		} else if (wantNew === 'pro_plus' && showProPlus) {
			openModal('pro_plus');
		} else if (wantNew === 'legal_team' && hasLegalTeamBeta) {
			openModal('legal_team');
		}
	});

	function openModal(preselectPlan?: string) {
		newName = '';
		// Only accept preselects the user actually has access to;
		// otherwise fall back to Free to avoid a silent 403 on submit.
		const allowedPreselect =
			preselectPlan === 'team' ? showTeam :
			preselectPlan === 'pro_plus' ? showProPlus :
			preselectPlan === 'legal_team' ? hasLegalTeamBeta :
			preselectPlan !== undefined;
		newPlan = preselectPlan && allowedPreselect ? preselectPlan : 'free';
		// Default owner: first admin'd org this session can open (an
		// SSO-required org only when signed in with its SSO, #710), else
		// Personal — keeps the common case one-click without defaulting
		// to a project the user couldn't open.
		newOwner = defaultProjectOwner(adminOrgs, get(user)?.token);
		createError = '';
		showNewModal = true;
	}

	function closeModal() {
		showNewModal = false;
	}

	async function handleCreate(e: Event) {
		e.preventDefault();
		if (!newName.trim()) return;
		creating = true;
		createError = '';
		try {
			// Owner picker's choice, used by both branches below.
			// Three-state: undefined = omit (auto-attach); null = force
			// personal; string = attach to that org. Pro path threads
			// this through pending_projects since PR #610.
			const pickerRendered = adminOrgs.length > 0;
			const pickedOrgID: string | null | undefined = pickerRendered
				? (newOwner === 'personal' ? null : newOwner)
				: undefined;

			if (isPaidPlan) {
				// Payment-first flow (#406). Start Mollie checkout;
				// project is created by the webhook after payment.
				// sessionStorage the intent so we can restore the
				// modal on cancel/fail or navigate to the created
				// project on success.
				//
				// Intent carries the picker choice too — round-1 review
				// on #617 caught that omitting it on the onboarding side
				// silently reintroduced the "picked Personal, got the
				// org anyway" bug on the billing-profile detour. Same
				// shape here for symmetry, even though /projects's
				// ?resume=1 path is currently unhandled (reopens the
				// modal from scratch; no auto-fire).
				const intent = {
					name: newName.trim(),
					slug: newSlug,
					region: 'fr-par',
					plan: newPlan,
					picker_rendered: pickerRendered,
					picked_org_id: pickedOrgID ?? null,
				};
				// Client-side gate: no billing profile ⇒ persist the
				// intent and bounce to the profile form. On save, the
				// form's ?next redirects the user back to /projects,
				// and this branch picks the intent up from
				// sessionStorage-equivalent (see PENDING_KEY resume
				// path). Backend also enforces (409 → catch below).
				const profile = await api.getBillingProfile();
				if (!profile) {
					sessionStorage.setItem(
						PENDING_KEY,
						JSON.stringify({ pendingId: '', ...intent })
					);
					await goto('/billing/profile?next=' + encodeURIComponent('/projects?resume=1'));
					return;
				}
				const checkoutReq: Parameters<typeof api.startProjectCheckout>[0] = {
					name: intent.name,
					slug: intent.slug,
					region: intent.region,
					plan_code: newPlan === 'team' ? 'team' : newPlan === 'pro_plus' ? 'pro_plus' : 'pro',
				};
				if (pickerRendered) {
					checkoutReq.org_id = pickedOrgID as string | null;
				}
				const res = await api.startProjectCheckout(checkoutReq);
				sessionStorage.setItem(
					PENDING_KEY,
					JSON.stringify({ pendingId: res.pending_project_id, ...intent })
				);
				window.location.href = res.checkout_url;
				return; // don't reset creating — redirect in flight
			}

			// Free / Team / Legal Team — synchronous path. Team +
			// Legal Team are Beta·free during closed beta (price_cents
			// NULL on both plan_limits rows), so no Mollie checkout.
			// When Legal Team ships as a paid SKU, mirror the pro
			// branch above (plan_code:'legal_team').
			//
			// Owner picker (org attach) applies on this sync path.
			// pickerRendered + pickedOrgID computed at the top of
			// handleCreate, shared with the Pro branch above.
			const req: Parameters<typeof api.createProject>[0] = {
				name: newName.trim(),
				slug: newSlug,
				region: 'fr-par',
				plan: newPlan,
			};
			if (pickerRendered) {
				req.org_id = pickedOrgID as string | null;
			}
			await api.createProject(req);
			showNewModal = false;
			await loadProjects();
		} catch (err) {
			createError = mapCreateError(err);
		} finally {
			creating = false;
		}
	}

	// mapCreateError translates both classic createProject error
	// shapes and the new Pro-checkout error codes into user-facing
	// copy. Branches on APIError.code (the machine-readable field
	// set from the standard {"error", "code"} envelope) rather
	// than substring-matching err.message — the message goes
	// through parseAPIError's capitalize step, which used to
	// silently defeat the substring check (#408 review, same class
	// as #400).
	function mapCreateError(err: unknown): string {
		if (err instanceof APIError) {
			switch (err.code) {
				case 'slug_taken':
					return 'That project name is already in use — please choose another.';
				case 'pending_checkout_in_flight':
					return 'Another checkout is already in progress for your account. Complete it or wait a few minutes and try again.';
				case 'billing_disabled':
					return 'Paid plans are temporarily unavailable. Create a Free project or contact support.';
				case 'team_checkout_unavailable':
					return 'Team projects can\'t be bought right now. Please try again later or write to contact@eurobase.app.';
				case 'pro_plus_checkout_unavailable':
					return 'Pro+ projects can\'t be bought right now. Please try again later or write to contact@eurobase.app.';
				case 'pro_plus_access_required':
					return 'Pro+ is open to selected accounts for now. Write to contact@eurobase.app if you\'d like to try it.';
				case 'team_beta_ended':
					return 'Your Team evaluation has ended. Write to contact@eurobase.app to continue with Team.';
				case 'billing_profile_required':
					// Should be unreachable because the click handler
					// gates on getBillingProfile() before hitting this
					// endpoint. Kept as belt-and-braces for a race with
					// profile deletion.
					return 'Add your billing details first, then try again.';
			}
		}
		const msg = err instanceof Error ? err.message : 'Failed to create project';
		if ((err instanceof APIError && err.code === 'free_project_limit') || (!(err instanceof APIError && err.code) && msg.includes('limited to') && msg.includes('project'))) {
			return "You already have the most Free projects your account can have (2, or 10 while you also have a paid project). Create this one as Pro — there's no limit on paid projects — or delete a Free project you no longer need.";
		}
		return msg;
	}

	function statusColor(status: string): string {
		switch (status) {
			case 'active':
				return 'bg-emerald-50 text-emerald-700 ring-emerald-600/20';
			case 'provisioning':
				return 'bg-amber-50 text-amber-700 ring-amber-600/20';
			case 'suspended':
				return 'bg-red-50 text-red-700 ring-red-600/20';
			default:
				return 'bg-gray-50 text-gray-600 ring-gray-500/10';
		}
	}

	function planColor(plan: string): string {
		switch (plan) {
			case 'free':
				return 'bg-gray-50 text-gray-600 ring-gray-500/10';
			case 'pro':
			case 'pro_plus':
				return 'bg-eurobase-50 text-eurobase-700 ring-eurobase-600/20';
			case 'enterprise':
				return 'bg-purple-50 text-purple-700 ring-purple-600/20';
			default:
				return 'bg-gray-50 text-gray-600 ring-gray-500/10';
		}
	}

	function formatDate(dateStr: string): string {
		return new Date(dateStr).toLocaleDateString('en-GB', {
			day: 'numeric',
			month: 'short',
			year: 'numeric'
		});
	}
</script>

<svelte:head>
	<title>Projects - Eurobase Console</title>
</svelte:head>

{#if redirecting}
	<!-- Redirecting to onboarding — show nothing -->
{:else}
<div class="mx-auto max-w-6xl">
	<!-- Mollie checkout return banner (see handleMollieReturn).
	     Dismissable on every kind EXCEPT 'polling' — while we're
	     actively awaiting the webhook, the banner is telling the
	     user something is in progress and closing it would strand
	     them without feedback. Terminal states (error/canceled/
	     failed) are freely dismissable. Dismissal also strips the
	     ?status= URL params so a refresh doesn't reopen the same
	     banner. -->
	{#if checkoutBanner}
		<div
			class="mb-4 flex items-start justify-between gap-3 rounded-md border p-4 text-sm {
				checkoutBanner.kind === 'polling' ? 'border-eurobase-200 bg-eurobase-50 text-eurobase-800'
				: checkoutBanner.kind === 'canceled' ? 'border-gray-200 bg-gray-50 text-gray-800'
				: 'border-red-200 bg-red-50 text-red-800'
			}"
		>
			<div class="flex items-center gap-2">
				{#if checkoutBanner.kind === 'polling'}
					<svg class="h-4 w-4 animate-spin text-eurobase-600" fill="none" viewBox="0 0 24 24">
						<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
						<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
					</svg>
				{/if}
				<span class="font-medium">{checkoutBanner.msg}</span>
			</div>
			{#if checkoutBanner.kind !== 'polling'}
				<button
					type="button"
					aria-label="Dismiss"
					onclick={dismissCheckoutBanner}
					class="rounded-md p-1 text-current opacity-60 hover:bg-black/5 hover:opacity-100 focus:outline-none focus:ring-2 focus:ring-current"
				>
					<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M6 18L18 6M6 6l12 12" />
					</svg>
				</button>
			{/if}
		</div>
	{/if}

	<!-- Page header -->
	<div class="flex items-center justify-between">
		<div>
			<h1 class="text-2xl font-bold text-gray-900">Your Projects</h1>
			<p class="mt-1 text-sm text-gray-500">Manage your EU-sovereign backend projects</p>
		</div>
		<a
			href="/onboarding"
			class="inline-flex shrink-0 whitespace-nowrap items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2.5 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors cursor-pointer"
		>
			<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
				<path stroke-linecap="round" stroke-linejoin="round" d="M12 4.5v15m7.5-7.5h-15" />
			</svg>
			New Project
		</a>
	</div>

	<!-- Loading state -->
	{#if $projectsLoading}
		<div class="mt-16 flex flex-col items-center text-center">
			<svg class="h-10 w-10 animate-spin text-eurobase-600" fill="none" viewBox="0 0 24 24">
				<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
				<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
			</svg>
			<p class="mt-4 text-sm text-gray-500">Loading projects...</p>
		</div>
	{:else if $projectsError}
		<!-- Error state -->
		<div class="mt-16 flex flex-col items-center text-center">
			<div class="flex h-20 w-20 items-center justify-center rounded-2xl bg-red-50">
				<svg class="h-10 w-10 text-red-400" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m9-.75a9 9 0 1 1-18 0 9 9 0 0 1 18 0Zm-9 3.75h.008v.008H12v-.008Z" />
				</svg>
			</div>
			<h3 class="mt-4 text-lg font-semibold text-gray-900">Failed to load projects</h3>
			<p class="mt-2 max-w-sm text-sm text-gray-500">{$projectsError}</p>
			<button
				onclick={() => loadProjects()}
				class="mt-4 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-semibold text-white hover:bg-eurobase-700 transition-colors cursor-pointer"
			>
				Retry
			</button>
		</div>
	{:else if $projects.length === 0 && !redirecting}
		<!-- Empty state -->
		<div class="mt-16 flex flex-col items-center text-center">
			<div class="flex h-20 w-20 items-center justify-center rounded-2xl bg-gray-100">
				<svg class="h-10 w-10 text-gray-400" fill="none" viewBox="0 0 24 24" stroke-width="1" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="M20.25 6.375c0 2.278-3.694 4.125-8.25 4.125S3.75 8.653 3.75 6.375m16.5 0c0-2.278-3.694-4.125-8.25-4.125S3.75 4.097 3.75 6.375m16.5 0v11.25c0 2.278-3.694 4.125-8.25 4.125s-8.25-1.847-8.25-4.125V6.375m16.5 0v3.75m-16.5-3.75v3.75m16.5 0v3.75C20.25 16.153 16.556 18 12 18s-8.25-1.847-8.25-4.125v-3.75m16.5 0c0 2.278-3.694 4.125-8.25 4.125s-8.25-1.847-8.25-4.125" />
				</svg>
			</div>
			<h3 class="mt-4 text-lg font-semibold text-gray-900">No projects yet</h3>
			<p class="mt-2 max-w-sm text-sm text-gray-500">
				Create your first EU-sovereign project. Each project gets its own PostgreSQL database,
				object storage, and API endpoint — all hosted in EU datacenters.
			</p>
			<a
				href="/onboarding"
				class="mt-6 inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-5 py-2.5 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 transition-colors cursor-pointer"
			>
				<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="M12 4.5v15m7.5-7.5h-15" />
				</svg>
				Create your first project
			</a>
		</div>
	{:else}
		<!-- Project cards grid -->
		<div class="mt-6 grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
			{#each $projects as project}
				<a
					href="/p/{project.id}"
					class="group rounded-xl border border-gray-200 bg-white p-5 shadow-sm transition-all hover:border-eurobase-300 hover:shadow-md"
				>
					<div class="flex items-start justify-between">
						<div class="flex h-10 w-10 items-center justify-center rounded-lg bg-eurobase-50 text-eurobase-600 group-hover:bg-eurobase-100 transition-colors">
							<svg class="h-5 w-5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
								<path stroke-linecap="round" stroke-linejoin="round" d="M20.25 6.375c0 2.278-3.694 4.125-8.25 4.125S3.75 8.653 3.75 6.375m16.5 0c0-2.278-3.694-4.125-8.25-4.125S3.75 4.097 3.75 6.375m16.5 0v11.25c0 2.278-3.694 4.125-8.25 4.125s-8.25-1.847-8.25-4.125V6.375m16.5 0v3.75m-16.5-3.75v3.75m16.5 0v3.75C20.25 16.153 16.556 18 12 18s-8.25-1.847-8.25-4.125v-3.75m16.5 0c0 2.278-3.694 4.125-8.25 4.125s-8.25-1.847-8.25-4.125" />
							</svg>
						</div>
						<span class="inline-flex items-center rounded-full px-2 py-1 text-xs font-medium ring-1 ring-inset {statusColor(project.status)}">
							{#if project.status === 'provisioning'}
								<svg class="mr-1 h-3 w-3 animate-spin" fill="none" viewBox="0 0 24 24">
									<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
									<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
								</svg>
							{/if}
							{project.status}
						</span>
					</div>

					<h3 class="mt-3 text-base font-semibold text-gray-900 group-hover:text-eurobase-700 transition-colors">
						{project.name}
					</h3>
					<p class="mt-0.5 text-sm text-gray-500 font-mono">
						{project.slug}.eurobase.app
					</p>

					<div class="mt-4 flex items-center gap-2 flex-wrap">
						<span
							class="inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium ring-1 ring-inset {planColor(project.plan)}"
							title={project.plan === 'free' ? 'Free tier is non-commercial only — upgrade to Pro for commercial use' : undefined}
						>
							{planLabel(project.plan).toLowerCase()}
						</span>
						{#if project.plan === 'free'}
							<span class="text-[11px] text-amber-700" title="Free tier is non-commercial only">
								non-commercial
							</span>
						{/if}
						{#if project.status === 'suspended' && project.data_delete_after}
							<span class="text-[11px] font-medium text-red-700" title="Subscription ended; subscribe again on the Billing tab to keep it">
								deleted on {formatDate(project.data_delete_after)}
							</span>
						{/if}
						{#if project.owner_email}
							<span
								class="inline-flex items-center gap-1 rounded-full bg-violet-50 px-2 py-0.5 text-[11px] font-medium text-violet-700 ring-1 ring-inset ring-violet-600/20"
								title="Someone else owns this project; you have access as a member"
							>
								<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
									<path stroke-linecap="round" stroke-linejoin="round" d="M15 19.128a9.38 9.38 0 0 0 2.625.372 9.337 9.337 0 0 0 4.121-.952 4.125 4.125 0 0 0-7.533-2.493M15 19.128v-.003c0-1.113-.285-2.16-.786-3.07M15 19.128v.106A12.318 12.318 0 0 1 8.624 21c-2.331 0-4.512-.645-6.374-1.766l-.001-.109a6.375 6.375 0 0 1 11.964-3.07M12 6.375a3.375 3.375 0 1 1-6.75 0 3.375 3.375 0 0 1 6.75 0Zm8.25 2.25a2.625 2.625 0 1 1-5.25 0 2.625 2.625 0 0 1 5.25 0Z" />
								</svg>
								Shared
							</span>
						{/if}
						{#if project.org_id}
							<span
								class="inline-flex items-center gap-1 rounded-full bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700 ring-1 ring-inset ring-emerald-600/20"
								title={project.org_name ? `Owned by ${project.org_name}` : 'Owned by an organization'}
							>
								<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
									<path stroke-linecap="round" stroke-linejoin="round" d="M3.75 21h16.5M4.5 3h15M5.25 3v18m13.5-18v18" />
								</svg>
								{project.org_name ? `Org: ${project.org_name}` : 'Org'}
							</span>
						{/if}
						<span class="inline-flex items-center gap-1 text-xs text-gray-400">
							<svg class="h-3 w-3" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
								<path stroke-linecap="round" stroke-linejoin="round" d="M15 10.5a3 3 0 1 1-6 0 3 3 0 0 1 6 0Z" />
								<path stroke-linecap="round" stroke-linejoin="round" d="M19.5 10.5c0 7.142-7.5 11.25-7.5 11.25S4.5 17.642 4.5 10.5a7.5 7.5 0 1 1 15 0Z" />
							</svg>
							{project.region}
						</span>
					</div>

					<div class="mt-3 flex items-center justify-between gap-3 border-t border-gray-100 pt-3">
						<span class="shrink-0 text-xs text-gray-400">Created {formatDate(project.created_at)}</span>
						{#if project.owner_email}
							<span class="min-w-0 truncate text-xs text-gray-500" title="Owner: {project.owner_email}">
								Owner: <span class="font-medium text-gray-700">{project.owner_email}</span>
							</span>
						{/if}
					</div>
				</a>
			{/each}
		</div>
	{/if}
</div>
{/if}

<!-- New Project Modal -->
{#if showNewModal}
	<!-- svelte-ignore a11y_click_events_have_key_events -->
	<!-- svelte-ignore a11y_no_static_element_interactions -->
	<div class="fixed inset-0 z-50 flex items-center justify-center">
		<!-- Backdrop -->
		<div class="absolute inset-0 bg-black/50" onclick={closeModal}></div>

		<!-- Dialog -->
		<div class="relative w-full max-w-md rounded-2xl bg-white p-6 shadow-xl mx-4">
			<h2 class="text-lg font-semibold text-gray-900">Create New Project</h2>
			<p class="mt-1 text-sm text-gray-500">Each project gets its own database, storage, and API endpoint.</p>

			{#if createError}
				<div class="mt-4 rounded-lg bg-red-50 border border-red-200 p-3 text-sm text-red-700">
					{createError}
				</div>
			{/if}

			<form onsubmit={handleCreate} class="mt-5 space-y-4">
				<!-- Project Name -->
				<div>
					<label for="project-name" class="block text-sm font-medium text-gray-700">Project Name</label>
					<input
						id="project-name"
						type="text"
						bind:value={newName}
						required
						placeholder="My Awesome Project"
						class="mt-1 block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 text-sm text-gray-900 shadow-sm placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
					/>
					{#if newSlug}
						<p class="mt-1 text-xs text-gray-400 font-mono">{newSlug}.eurobase.app</p>
					{/if}
				</div>

				<!-- Owner picker: attach to an org the caller admins, or keep personal.
				     Hidden entirely when the caller doesn't admin any org — no picker is
				     better than a one-option picker for the common per-user case. -->
				{#if adminOrgs.length > 0}
					<div>
						<label for="project-owner" class="block text-sm font-medium text-gray-700">Owner</label>
						<select
							id="project-owner"
							bind:value={newOwner}
							class="mt-1 block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						>
							{#each adminOrgs as org}
								<option value={org.id}>{org.name} (organization)</option>
							{/each}
							<option value="personal">Personal (not attached to any org)</option>
						</select>
						<p class="mt-1 text-xs text-gray-400">
							Org projects are visible to all org members. Personal projects are yours alone until you attach them.
						</p>
					</div>
				{/if}

				<!-- Region (locked to Paris) -->
				<div>
					<label for="project-region" class="block text-sm font-medium text-gray-700">Region</label>
					<select
						id="project-region"
						disabled
						class="mt-1 block w-full rounded-lg border border-gray-300 bg-gray-50 px-3.5 py-2.5 text-sm text-gray-500 shadow-sm cursor-not-allowed"
					>
						<option>EU West - Paris</option>
					</select>
					<p class="mt-1 text-xs text-gray-400">Additional EU regions coming soon</p>
				</div>

				<!-- Plan -->
				<fieldset>
					<legend class="block text-sm font-medium text-gray-700">Plan for this project</legend>
					<p class="text-xs text-gray-400 mt-0.5">Each project is billed independently</p>
					<!-- 2×2 grid with more than three tiles; flex row
					     otherwise (up to 3 tiles fit comfortably). -->
					<div class="mt-2 {planGrid ? 'grid grid-cols-2 gap-3' : 'flex gap-3'}">
						<label class="{planGrid ? '' : 'flex-1'} cursor-pointer">
							<input type="radio" name="plan" value="free" bind:group={newPlan} class="peer sr-only" />
							<div class="rounded-lg border-2 p-3 text-center transition-colors peer-checked:border-eurobase-600 peer-checked:bg-eurobase-50 border-gray-200 hover:border-gray-300">
								<p class="text-sm font-semibold text-gray-900">Free</p>
								<p class="text-xs text-gray-500">&euro;0/mo</p>
								<p class="mt-1 text-[10px] text-gray-500 leading-tight">Personal, learning &amp; development. Non-commercial only.</p>
							</div>
						</label>
						<label class="{planGrid ? '' : 'flex-1'} cursor-pointer">
							<input type="radio" name="plan" value="pro" bind:group={newPlan} class="peer sr-only" />
							<div class="rounded-lg border-2 p-3 text-center transition-colors peer-checked:border-eurobase-600 peer-checked:bg-eurobase-50 border-gray-200 hover:border-gray-300">
								<p class="text-sm font-semibold text-gray-900">Pro</p>
								<p class="text-xs text-eurobase-600 font-medium">&euro;25/mo</p>
								<p class="mt-1 text-[10px] text-gray-500 leading-tight">Commercial use &mdash; production apps, agencies, internal tools.</p>
							</div>
						</label>
						{#if showProPlus}
							<!-- Pro+: Pro with a database of its own. Only while
							     it can be bought (pro_plus_checkout). -->
							<label class="{planGrid ? '' : 'flex-1'} cursor-pointer">
								<input type="radio" name="plan" value="pro_plus" bind:group={newPlan} class="peer sr-only" />
								<div class="rounded-lg border-2 p-3 text-center transition-colors peer-checked:border-eurobase-600 peer-checked:bg-eurobase-50 border-gray-200 hover:border-gray-300">
									<p class="text-sm font-semibold text-gray-900">Pro+</p>
									<p class="text-xs text-eurobase-600 font-medium">{PRO_PLUS_PRICE_LABEL}</p>
									<p class="mt-1 text-[10px] text-gray-500 leading-tight">Pro with its own dedicated Postgres database.</p>
								</div>
							</label>
						{/if}
						{#if showTeam}
							<!-- Team: a free beta project, or a paid one once the
							     account's beta is over and Team can be bought
							     (teamOffer). Not shown when neither applies. -->
							<label class="{planGrid ? '' : 'flex-1'} cursor-pointer">
								<input type="radio" name="plan" value="team" bind:group={newPlan} class="peer sr-only" />
								<div class="rounded-lg border-2 p-3 text-center transition-colors peer-checked:border-emerald-600 peer-checked:bg-emerald-50 border-emerald-200 hover:border-emerald-300">
									<p class="text-sm font-semibold text-gray-900">Team</p>
									<p class="text-xs text-emerald-700 font-medium">{teamChoice === 'paid' ? TEAM_PRICE_LABEL : 'Beta · free'}</p>
								</div>
							</label>
						{/if}
						{#if hasLegalTeamBeta}
							<!-- Legal-Team closed-beta option. Same shape as
							     Team; amber styling matches the /pricing +
							     /legal + onboarding surfaces. -->
							<label class="{planGrid ? '' : 'flex-1'} cursor-pointer">
								<input type="radio" name="plan" value="legal_team" bind:group={newPlan} class="peer sr-only" />
								<div class="rounded-lg border-2 p-3 text-center transition-colors peer-checked:border-amber-600 peer-checked:bg-amber-50 border-amber-200 hover:border-amber-300">
									<p class="text-sm font-semibold text-gray-900">Legal Team</p>
									<p class="text-xs text-amber-700 font-medium">Beta · free</p>
								</div>
							</label>
						{/if}
					</div>
					{#if newPlan === 'team' || newPlan === 'legal_team' || newPlan === 'pro_plus'}
						<p class="mt-2 text-xs text-gray-500">
							Provisions a dedicated Postgres instance in fr-par (Scaleway).
							Takes 2–5 min after project creation to reach <code class="rounded bg-gray-100 px-1 py-0.5 text-[11px]">active</code>.
							{#if newPlan === 'pro_plus'}
								Billed monthly ({PRO_PLUS_PRICE_LABEL}, card or PayPal); the project is created once the first payment is confirmed.
								An existing Pro project can't be moved to Pro+: create a new one and move your data.
							{/if}
							{#if newPlan === 'team' && teamChoice === 'paid'}
								Billed monthly ({TEAM_PRICE_LABEL}, card or PayPal); the project is created once the first payment is confirmed.
							{/if}
							{#if newPlan === 'legal_team'}
								Legal Team also enables WORM retention and legal-hold enforcement on storage + audit log.
							{/if}
						</p>
					{/if}
				</fieldset>

				<!-- Actions -->
				<div class="flex justify-end gap-3 pt-2">
					<button
						type="button"
						onclick={closeModal}
						class="rounded-lg border border-gray-300 px-4 py-2 text-sm font-medium text-gray-700 hover:bg-gray-50 transition-colors cursor-pointer"
					>
						Cancel
					</button>
					<button
						type="submit"
						disabled={creating || !newName.trim()}
						class="inline-flex items-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer"
					>
						{#if creating}
							<svg class="h-4 w-4 animate-spin" fill="none" viewBox="0 0 24 24">
								<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
								<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
							</svg>
							Creating...
						{:else}
							{isPaidPlan ? 'Continue to payment' : 'Create Project'}
						{/if}
					</button>
				</div>
			</form>
		</div>
	</div>
{/if}
