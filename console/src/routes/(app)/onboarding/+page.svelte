<script lang="ts">
	import { goto } from '$app/navigation';
	import { onMount } from 'svelte';
	import { page } from '$app/stores';
	import { api, APIError, type Project, type AuthConfig, type PlanLimits, type OrgWithMembership } from '$lib/api.js';
	import { loadProjects, user } from '$lib/stores.js';
	import { get } from 'svelte/store';
	import { defaultProjectOwner } from '$lib/session';
	import { teamOffer, TEAM_PRICE_LABEL, type TeamOffer } from '$lib/teamOffer.js';
	import { PRO_PLUS_PRICE_LABEL, isDedicatedPlan } from '$lib/plans';

	// State
	let projectName = $state('');
	let plan = $state('free');
	let creating = $state(false);
	let createError = $state('');
	let planData = $state<PlanLimits[]>([]);

	// Team-tier closed-beta gate (M2). Populated on mount from the
	// profile endpoint; controls whether the Team option appears on
	// this first-project picker. Mirrors the pattern on
	// routes/(app)/projects/+page.svelte so a user granted
	// team_beta_access sees the Team option on BOTH create paths
	// (onboarding + subsequent "New Project" modal). Without this,
	// a granted user's first project could only be Free/Pro and
	// they'd have to create-then-upgrade — reported by the founder
	// after grant-then-onboarding didn't show Team.
	let hasTeamBeta = $state(false);
	// Legal-Team closed-beta gate. Symmetric with hasTeamBeta —
	// populated from profile.legal_team_beta_access. Backend
	// CreateProject enforces the same gate (ErrLegalTeamBetaRequired
	// → 403 legal_team_beta_required), so this control just decides
	// UI visibility; a user without access sending the plan directly
	// still gets a clean 403.
	let hasLegalTeamBeta = $state(false);
	// Which Team card to show ($lib/teamOffer): free beta, paid checkout,
	// a request-access button, or none.
	let teamChoice = $state<TeamOffer>('request');
	// Plans bought through Mollie before the project exists.
	let isPaidPlan = $derived(plan === 'pro' || plan === 'pro_plus' || (plan === 'team' && teamChoice === 'paid'));

	// Owner picker: orgs the caller ADMINS. Only admin-role orgs
	// appear because the server-side auto-attach rule keeps a plain
	// member's project personal by default; the picker mirrors that
	// (a member with no admin org sees no picker at all). Ported from
	// routes/(app)/projects/+page.svelte:36-37, which shipped in
	// PR #599 to a modal that turned out to be unreachable — every
	// "New Project" button on that page now hrefs to /onboarding.
	// Without this here, an admin creating a new project has no way
	// to choose "personal" — the server silently auto-attaches every
	// project to their org.
	//
	// newOwner encodes the selection:
	//   'personal' → send org_id: null (forces personal, skips auto-attach).
	//   '<org-id>' → attach to that specific org (server verifies admin).
	// Default = first admin org if any, else 'personal' — matches
	// the pre-picker auto-attach behaviour so the common case is
	// one-click, and picking "Personal" is a single click.
	let adminOrgs = $state<OrgWithMembership[]>([]);
	let newOwner = $state<string>('personal');

	// Team-tier beta-access request modal — mirrors the pricing page
	// pattern (see console/src/routes/pricing/+page.svelte). Signed-in
	// non-beta users clicking the Team card open this instead of
	// selecting the plan (which would 403 on submit anyway).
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
		try {
			const [plans, profile, orgsRes, billingCfg] = await Promise.all([
				api.getPlans(),
				api.getProfile().catch(() => null),
				// listOrgs failure is non-fatal — the picker just
				// collapses (no orgs → no picker), matching the
				// pre-picker behaviour for org-less users.
				api.listOrgs().catch(() => null),
				api.getBillingConfig().catch(() => null),
			]);
			planData = plans;
			if (profile) {
				hasTeamBeta = !!profile.team_beta_access;
				hasLegalTeamBeta = !!profile.legal_team_beta_access;
				teamChoice = teamOffer(profile, billingCfg);
			}
			if (orgsRes?.orgs) {
				adminOrgs = orgsRes.orgs
					.filter((o) => o.role === 'admin')
					.sort((a, b) => a.name.localeCompare(b.name));
				// Default to the first admin org this session can open
				// (#710: never an SSO-required org from a password session).
				newOwner = defaultProjectOwner(adminOrgs, get(user)?.token);
			}
		} catch {
			// Fallbacks handle the empty/errored cases — cards show
			// hardcoded copy, Team stays hidden if profile failed.
		}

		// Resume-from-profile-form: /billing/profile?next=
		// /onboarding?resume_checkout=1 lands here after the user
		// saved the billing details we needed for the Pro checkout.
		// Restore the intent from sessionStorage and call the Mollie
		// checkout directly — DO NOT re-fire handleCreate() from live
		// state (round-1 review on #617). onMount above just reset
		// newOwner to the first admin org, so any handleCreate call
		// here would read the default org instead of the user's
		// original picker choice. Reading straight from the stored
		// intent (via startProCheckoutFromIntent) preserves the
		// user's actual pick.
		const resumeCheckout = $page.url.searchParams.get('resume_checkout');
		if (resumeCheckout === '1') {
			const raw = sessionStorage.getItem(PROFILE_RESUME_KEY);
			if (raw) {
				try {
					const intent = JSON.parse(raw) as ProCheckoutIntent;
					projectName = intent.name;
					plan = intent.plan;
					sessionStorage.removeItem(PROFILE_RESUME_KEY);
					if (typeof window !== 'undefined') {
						const url = new URL(window.location.href);
						url.searchParams.delete('resume_checkout');
						window.history.replaceState({}, '', url.toString());
					}
					// Fire the checkout directly from the stored intent —
					// picker choice included. queueMicrotask is unnecessary
					// (we don't depend on any reactive state mutations
					// completing first) but the tick delay is harmless.
					queueMicrotask(() => void startProCheckoutFromIntent(intent));
					return;
				} catch {
					// Fall through to the normal create step.
					sessionStorage.removeItem(PROFILE_RESUME_KEY);
				}
			}
		}

		// Resume-from-payment: /projects Mollie return handler
		// navigates here with ?resume=<projectId> when the intent
		// carried returnTo='/onboarding' (Pro checkout started
		// from the wizard). Load that project, jump to step 2 so
		// the wizard continues as if the create had been
		// synchronous. Failure silently falls through to the
		// normal create step — user can start fresh from there.
		const resumeId = $page.url.searchParams.get('resume');
		if (resumeId) {
			try {
				const project = await api.getProject(resumeId);
				createdProject = project;
				projectName = project.name;
				plan = project.plan;
				// Resumed Pro path: gate the key-display panels on
				// success step, since we can't retrieve the
				// server-generated keys. See isResumedPro doc
				// comment.
				isResumedPro = project.plan === 'pro' || project.plan === 'pro_plus' || project.plan === 'team';
				step = 'auth';
				// Tidy the URL — ?resume is a one-shot handoff, no
				// value in leaving it in the address bar after the
				// project is loaded.
				if (typeof window !== 'undefined') {
					const url = new URL(window.location.href);
					url.searchParams.delete('resume');
					window.history.replaceState({}, '', url.toString());
				}
			} catch {
				// project fetch failed — either wrong ID or a race
				// with a slow webhook. Land on the normal create
				// step and let user try again.
			}
		}
	});

	let freePlan = $derived(planData.find(p => p.plan === 'free'));
	let proPlan = $derived(planData.find(p => p.plan === 'pro'));
	// Listed by GET /platform/config/plans only while Pro+ can be bought
	// (PRO_PLUS_CHECKOUT_ENABLED), so its card shows exactly then.
	let proPlusPlan = $derived(planData.find(p => p.plan === 'pro_plus'));
	let teamPlan = $derived(planData.find(p => p.plan === 'team'));
	let legalTeamPlan = $derived(planData.find(p => p.plan === 'legal_team'));

	// 4 visible tiers → 2×2 grid; 3 → 3-col; ≤2 → 2-col. Team is now
	// always visible (non-beta users get a "Request access" affordance
	// on the card instead of a working radio), so it's counted
	// unconditionally.
	// Cards shown: Free, Pro, Pro+ (while listed), Team (unless
	// teamChoice is 'none'), Legal Team (beta access). Four → 2×2,
	// otherwise up to three per row.
	let planCardCount = $derived(
		2 + Number(!!proPlusPlan) + Number(teamChoice !== 'none') + Number(hasLegalTeamBeta)
	);
	let planGridClass = $derived(
		planCardCount === 4
			? 'grid-cols-1 sm:grid-cols-2 lg:grid-cols-2'
			: 'grid-cols-1 sm:grid-cols-2 lg:grid-cols-3'
	);

	function formatLimit(mb: number): string {
		if (mb >= 1024) return (mb / 1024).toFixed(0) + ' GB';
		return mb + ' MB';
	}
	let createdProject = $state<Project | null>(null);
	let step = $state<'create' | 'auth' | 'success'>('create');

	// A project with its own database (Pro+, Team, Legal Team) exists before
	// that database does: it takes a few minutes to set up. Step 3 says so
	// until the database is active, instead of calling the project ready.
	let dbSetup = $state<'none' | 'provisioning' | 'ready' | 'failed'>('none');
	$effect(() => {
		const p = createdProject;
		if (step !== 'success' || !p || !isDedicatedPlan(p.plan)) {
			dbSetup = 'none';
			return;
		}
		let stopped = false;
		let timer: ReturnType<typeof setTimeout> | null = null;
		// No database row yet is normal for a moment after payment (the
		// provisioning job hasn't inserted it), so only call it failed
		// after a grace period.
		let emptySince: number | null = null;
		dbSetup = 'provisioning';
		const check = async () => {
			try {
				const st = await api.getConnectionState(p.id);
				if (stopped) return;
				if (st.state === 'active') {
					dbSetup = 'ready';
					return;
				}
				if (st.state === 'failed') {
					dbSetup = 'failed';
					return;
				}
				if (st.state === '' && st.retryable) {
					emptySince ??= Date.now();
					if (Date.now() - emptySince > 2 * 60_000) {
						dbSetup = 'failed';
						return;
					}
				} else {
					emptySince = null;
				}
			} catch {
				// keep polling on transient errors
			}
			if (!stopped) timer = setTimeout(check, 5000);
		};
		check();
		return () => {
			stopped = true;
			if (timer) clearTimeout(timer);
		};
	});

	// Resumed-Pro projects can't display API keys on the success
	// step: the webhook created the project server-side and
	// discarded the plaintext keys, so `createdProject.public_key`
	// / `secret_key` are undefined on a fetched-back-later load
	// (getProject uses the list endpoint, which doesn't include
	// keys anyway — only the CreateProject response ever carries
	// them, and the webhook never returned that response to a
	// caller). Rather than render a blank "here are your keys"
	// panel, we branch on this flag to render an honest "keys
	// live on the API tab, regenerate to reveal" panel.
	// See #410 review 🟡.
	let isResumedPro = $state(false);

	// Auth config state (Step 2)
	let emailPasswordEnabled = $state(true);
	let magicLinkEnabled = $state(false);
	let phoneEnabled = $state(false);
	let requireEmailConfirmation = $state(false);
	let passwordMinLength = $state(8);
	let sessionDuration = $state('168h');
	let redirectUrls = $state('http://localhost:3000');
	let emailVerificationUrl = $state('');
	let savingAuth = $state(false);
	let authError = $state('');

	// Post-creation UI
	let activeTab = $state<'quickstart' | 'curl' | 'ide'>('quickstart');
	let showSecretKey = $state(false);
	let copiedField = $state('');

	// Derived
	let slug = $derived(
		projectName
			.toLowerCase()
			.replace(/[^a-z0-9\s-]/g, '')
			.replace(/\s+/g, '-')
			.replace(/-+/g, '-')
			.replace(/^-|-$/g, '')
	);

	let publicKey = $derived(createdProject?.public_key ?? '');
	let secretKey = $derived(createdProject?.secret_key ?? '');
	let projectSlug = $derived(createdProject?.slug ?? slug);
	let projectId = $derived(createdProject?.id ?? '');
	let apiUrl = $derived(createdProject?.api_url ?? `https://${slug}.eurobase.app`);

	const sessionOptions = [
		{ value: '1h', label: '1 hour' },
		{ value: '24h', label: '24 hours' },
		{ value: '168h', label: '7 days' },
		{ value: '720h', label: '30 days' }
	];

	// Shared sessionStorage key with /projects (the Mollie return
	// handler lives on /projects and reads this to resolve the
	// created project after payment). See #406.
	const PENDING_KEY = 'eurobase.pending_project_checkout';

	// Separate key for the BEFORE-Mollie profile-form round trip
	// (PR #443). Distinct from PENDING_KEY so a post-payment resume
	// and a post-profile-form resume can't collide: PENDING_KEY
	// carries a real Mollie pending_project_id, this one carries
	// only the intent to be reused when the user comes back from
	// filling in their billing details.
	const PROFILE_RESUME_KEY = 'eurobase.onboarding_pending_checkout';

	// Intent shape shared between the initial checkout call and the
	// billing-profile detour's resume path. Extracted as an explicit
	// type after round-1 review on #617 flagged that the older
	// {name, slug, region, plan, returnTo} shape silently dropped the
	// picker choice on resume — which reintroduced the exact
	// "picked Personal, got the org anyway" bug this PR closes.
	type ProCheckoutIntent = {
		name: string;
		slug: string;
		region: string;
		plan: string;
		returnTo?: string;
		picker_rendered: boolean;
		picked_org_id: string | null;
	};

	// Fires the Mollie checkout from a fully-materialised intent
	// object. Persists PENDING_KEY, redirects to Mollie. Same shape
	// used by both the direct-click path in handleCreate and the
	// billing-profile-detour resume path in onMount. The point of
	// factoring this out is that the resume path MUST NOT re-read
	// picker state from live component state — onMount has already
	// reset newOwner to the first admin org by then, so the caller's
	// original pick would be lost. The intent carries picker_rendered
	// + picked_org_id explicitly so the checkout call uses the
	// user's actual choice regardless of when it runs.
	async function startProCheckoutFromIntent(intent: ProCheckoutIntent) {
		const checkoutReq: Parameters<typeof api.startProjectCheckout>[0] = {
			name: intent.name,
			slug: intent.slug,
			region: intent.region,
			plan_code: intent.plan === 'team' ? 'team' : intent.plan === 'pro_plus' ? 'pro_plus' : 'pro',
		};
		// Include org_id only when the picker rendered at intent-create
		// time. Sending null unconditionally would silently convert an
		// org admin's Pro checkout to personal any time listOrgs failed
		// — same three-state trap the sync path avoids.
		if (intent.picker_rendered) {
			checkoutReq.org_id = intent.picked_org_id;
		}
		const res = await api.startProjectCheckout(checkoutReq);
		sessionStorage.setItem(
			PENDING_KEY,
			JSON.stringify({ pendingId: res.pending_project_id, ...intent })
		);
		window.location.href = res.checkout_url;
	}

	async function handleCreate() {
		if (!projectName.trim()) return;
		creating = true;
		createError = '';
		try {
			// Compute the picker's Owner choice once — used by both
			// the Pro (Mollie) branch and the sync Free/Team/Legal-Team
			// branch below. Three-state contract:
			//   pickerRendered=false → omit org_id (server auto-attach)
			//   'personal' → send null (force personal)
			//   <uuid>     → send the uuid (attach to that org)
			// Post-#610 the picker is rendered on Pro too because
			// pending_projects now carries org_id + org_id_explicit.
			const pickerRendered = adminOrgs.length > 0;
			const pickedOrgID: string | null | undefined = pickerRendered
				? (newOwner === 'personal' ? null : newOwner)
				: undefined;

			if (isPaidPlan) {
				// Payment-first flow (#406). Stash returnTo so the
				// /projects Mollie return handler navigates BACK to
				// the wizard instead of dashboard — user continues
				// with step 2 (auth config) as if the project had
				// been created synchronously. See the ?resume=<id>
				// branch in onMount below for the pickup.
				//
				// The intent MUST carry the picker choice too — round-1
				// review on #617 caught that omitting it here silently
				// reintroduced the "picked Personal, got the org anyway"
				// bug on the billing-profile detour: onMount resets
				// newOwner to adminOrgs[0].id, so a resume that fires
				// handleCreate off live state would read the default
				// org, not the user's original pick.
				const intent = {
					name: projectName.trim(),
					slug: slug,
					region: 'fr-par',
					plan: plan,
					returnTo: '/onboarding',
					// picker_rendered=false → send no org_id (auto-attach).
					// picker_rendered=true  → send picked_org_id (may be null
					//                          for "force personal").
					picker_rendered: pickerRendered,
					picked_org_id: pickedOrgID ?? null,
				};
				// Client-side gate: no billing profile ⇒ persist the
				// intent under PROFILE_RESUME_KEY and bounce to the
				// form. Backend also enforces (409 → catch below); the
				// two together are belt-and-braces against a stale
				// tab. Distinct from PENDING_KEY so a post-payment
				// resume and this post-profile-form resume can't
				// collide (see key comments above).
				const profile = await api.getBillingProfile();
				if (!profile) {
					sessionStorage.setItem(PROFILE_RESUME_KEY, JSON.stringify(intent));
					await goto('/billing/profile?next=' + encodeURIComponent('/onboarding?resume_checkout=1'));
					return;
				}
				await startProCheckoutFromIntent(intent);
				return; // redirect in flight — don't reset `creating`
			}

			// Free / Team / Legal Team — synchronous 3-step wizard.
			// Both Team and Legal Team are Beta·free during closed
			// beta (price_cents NULL on both plan_limits rows), so
			// no Mollie checkout. When Legal Team ships paid, mirror
			// the pro branch (plan_code:'legal_team').
			const req: Parameters<typeof api.createProject>[0] = {
				name: projectName.trim(),
				slug: slug,
				region: 'fr-par',
				plan: plan,
			};
			if (pickerRendered) {
				req.org_id = pickedOrgID as string | null;
			}
			const project = await api.createProject(req);
			createdProject = project;
			await loadProjects();
			step = 'auth';
		} catch (err) {
			createError = mapCreateError(err);
		} finally {
			creating = false;
		}
	}

	// mapCreateError translates both classic createProject errors
	// and the new Pro-checkout error codes into user-facing copy.
	// Branches on APIError.code (machine-readable field from the
	// standard {"error", "code"} envelope) rather than
	// substring-matching err.message. Free/Team slug-clash still
	// auto-renames via applyAutoRenameOnSlugClash — kept as a
	// separate side-effecting helper so this mapper stays pure.
	// Pro slug-clash returns 409 slug_taken and shows explicit
	// copy rather than silently mutating a name after payment
	// intent.
	function mapCreateError(err: unknown): string {
		if (err instanceof APIError) {
			switch (err.code) {
				case 'slug_taken':
					return 'That project name is already in use — please choose another.';
				case 'pending_checkout_in_flight':
					return 'Another checkout is already in progress for your account. Complete it or wait a few minutes and try again.';
				case 'billing_disabled':
					return 'Paid plans are temporarily unavailable. Create a Free project or contact support.';
				case 'pro_plus_checkout_unavailable':
					return 'Pro+ projects can\'t be bought right now. Please try again later or write to contact@eurobase.app.';
				case 'pro_plus_access_required':
					return 'Pro+ is open to selected accounts for now. Write to contact@eurobase.app if you\'d like to try it.';
				case 'team_checkout_unavailable':
					return 'Team projects can\'t be bought right now. Please try again later or write to contact@eurobase.app.';
				case 'team_beta_ended':
					return 'Your Team evaluation has ended. Write to contact@eurobase.app to continue with Team.';
				case 'billing_profile_required':
					// Unreachable via the click handler (which gates on
					// getBillingProfile first). Kept as a race backstop.
					return 'Add your billing details first, then try again.';
			}
		}
		const msg = err instanceof Error ? err.message : 'Failed to create project';
		// Free/Team slug clash — no code today (tenant handler
		// doesn't set one on the 23505 branch), so fall back to
		// substring match on the message.
		if (msg.includes('409') || msg.includes('already taken')) {
			applyAutoRenameOnSlugClash();
			return `That project URL was taken. We've updated the name — click Create Project to try again, or edit it.`;
		}
		if ((err instanceof APIError && err.code === 'free_project_limit') || (!(err instanceof APIError && err.code) && msg.includes('limited to') && msg.includes('project'))) {
			return `You already have the most Free projects your account can have (${freePlan?.project_limit ?? 2}, or 10 while you also have a paid project). Create this one as Pro — there's no limit on paid projects — or delete a Free project you no longer need.`;
		}
		return msg;
	}

	// applyAutoRenameOnSlugClash appends a random 4-char suffix
	// to projectName so a re-submit doesn't hit the same 23505.
	// Side-effecting on purpose — extracted from mapCreateError so
	// the mapper itself stays pure (a mapper named like a mapper
	// shouldn't quietly mutate form state).
	function applyAutoRenameOnSlugClash(): void {
		const suffix = Math.random().toString(36).slice(2, 6);
		projectName = projectName.trim() + '-' + suffix;
	}

	async function handleSaveAuthConfig() {
		if (!createdProject) return;
		savingAuth = true;
		authError = '';
		try {
			const redirects = redirectUrls.split('\n').map(u => u.trim()).filter(Boolean);
			const verifyUrl = requireEmailConfirmation ? emailVerificationUrl.trim() : '';
			// The verification URL must be an allowed redirect URL; add it for them.
			if (verifyUrl && !redirects.includes(verifyUrl)) redirects.push(verifyUrl);
			const config: AuthConfig = {
				providers: { email_password: { enabled: emailPasswordEnabled }, magic_link: { enabled: magicLinkEnabled }, phone: { enabled: phoneEnabled } },
				password_min_length: passwordMinLength,
				require_email_confirmation: requireEmailConfirmation,
				session_duration: sessionDuration,
				redirect_urls: redirects,
				...(verifyUrl ? { email_verification_url: verifyUrl } : {})
			};
			await api.updateProject(createdProject.id, { auth_config: config });
			step = 'success';
		} catch (err) {
			// project_not_active surfaces from the new middleware
			// branch (internal/tenant/context.go) when the project's
			// row exists but its status isn't 'active' — most often
			// because the async S3 bucket worker's markFailed set
			// status='provisioning_failed'. The old server response
			// was a blanket "project not found" 404, which sent the
			// user chasing a phantom deletion. Show the actual
			// situation + the recovery path; the wizard only ever
			// hits this on a fresh-create, so provisioning_failed is
			// the realistic value.
			if (err instanceof APIError && err.code === 'project_not_active') {
				const statusMatch = err.body.match(/"status":"([^"]+)"/);
				const projStatus = statusMatch?.[1] ?? '';
				if (projStatus === 'provisioning_failed') {
					authError = 'Provisioning failed for this project (usually a storage-bucket collision from a prior attempt with the same name). Delete this project and try again with a different name.';
				} else {
					authError = `This project is not yet active (status: ${projStatus || 'unknown'}). Try again in a moment, or delete and recreate.`;
				}
			} else {
				authError = err instanceof Error ? err.message : 'Failed to save auth config';
			}
		} finally {
			savingAuth = false;
		}
	}

	function handleSkipAuth() {
		step = 'success';
	}

	function goToDashboard() {
		if (createdProject) {
			goto(`/p/${createdProject.id}`);
		} else {
			goto('/projects');
		}
	}

	async function copyToClipboard(text: string, field: string) {
		try {
			await navigator.clipboard.writeText(text);
			copiedField = field;
			setTimeout(() => { copiedField = ''; }, 2000);
		} catch {
			// Fallback — silently fail
		}
	}

	const sdkPkg = '@eurobase/sdk';
	let quickStartCode = $derived(`import { createClient } from '${sdkPkg}'

const eb = createClient({
  url: '${apiUrl}',
  apiKey: '${publicKey}'
})

const { data } = await eb.db.from('todos').select('*')
console.log(data)
// => [
//   { id: "...", title: "Learn about Eurobase", completed: true },
//   { id: "...", title: "Build my first EU-sovereign app", completed: false },
//   { id: "...", title: "Deploy to production", completed: false }
// ]`);

	let curlCommand = $derived(`curl -s '${apiUrl}/v1/db/todos' \\
  -H 'Authorization: Bearer ${publicKey}' | jq .`);

	let envTemplate = $derived(`EUROBASE_URL=${apiUrl}
EUROBASE_PUBLIC_KEY=${publicKey}
EUROBASE_SECRET_KEY=${secretKey}`);

	let stepNumber = $derived(step === 'create' ? 1 : step === 'auth' ? 2 : 3);
	let stepLabel = $derived(step === 'create' ? 'Create' : step === 'auth' ? 'Authentication' : 'Get Started');
</script>

<svelte:head>
	<title>Create your first project - Eurobase Console</title>
</svelte:head>

<div class="mx-auto max-w-3xl">
	<!-- Step indicator -->
	<div class="mb-6 text-center">
		<p class="text-xs font-medium text-gray-400 uppercase tracking-wider">Step {stepNumber} of 3 &middot; {stepLabel}</p>
		<div class="mt-2 flex justify-center gap-2">
			{#each [1, 2, 3] as s}
				<div class="h-1 w-16 rounded-full transition-colors {s <= stepNumber ? 'bg-eurobase-600' : 'bg-gray-200'}"></div>
			{/each}
		</div>
	</div>

	{#if step === 'create'}
		<!-- STEP 1: CREATE PROJECT -->
		<div>
			<h1 class="text-2xl font-bold text-gray-900">Create your project</h1>
			<p class="mt-2 text-sm text-gray-500 leading-relaxed">
				A project is your backend — database, file storage, and API — all hosted in the EU.
			</p>

			{#if createError}
				<div class="mt-5 rounded-lg bg-red-50 border border-red-200 p-3.5 text-sm text-red-700 flex items-start gap-2">
					<svg class="h-4 w-4 mt-0.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m9-.75a9 9 0 1 1-18 0 9 9 0 0 1 18 0Zm-9 3.75h.008v.008H12v-.008Z" />
					</svg>
					{createError}
				</div>
			{/if}

			<div class="mt-6 space-y-5">
				<!-- Project Name -->
				<div>
					<label for="onb-name" class="block text-sm font-medium text-gray-700">Project name</label>
					<input
						id="onb-name"
						type="text"
						bind:value={projectName}
						placeholder="My Awesome App"
						class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 text-sm text-gray-900 shadow-sm placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
					/>
					{#if slug}
						<p class="mt-1.5 text-xs text-gray-400 font-mono">{slug}.eurobase.app</p>
					{/if}
				</div>

				<!-- Owner picker: attach to an org the caller admins, or keep personal.
				     Hidden only when the caller doesn't admin any org — a
				     one-option picker is worse than none for the common
				     per-user case. Pro-plan carve-out is gone as of #610:
				     pending_projects now carries org_id + org_id_explicit
				     through the Mollie round-trip so the picker's choice
				     survives payment. Mirrors routes/(app)/projects/+page.svelte:643-663. -->
				{#if adminOrgs.length > 0}
					<div>
						<label for="onb-owner" class="block text-sm font-medium text-gray-700">Owner</label>
						<select
							id="onb-owner"
							bind:value={newOwner}
							class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
						>
							{#each adminOrgs as org}
								<option value={org.id}>{org.name} (organization)</option>
							{/each}
							<option value="personal">Personal (not attached to any org)</option>
						</select>
						<p class="mt-1.5 text-xs text-gray-400">
							Org projects are visible to all org members. Personal projects are yours alone until you attach them.
						</p>
					</div>
				{/if}

				<!-- Region selector -->
				<div>
					<label for="onb-region" class="block text-sm font-medium text-gray-700">Region</label>
					<div class="relative mt-1.5">
						<select
							id="onb-region"
							disabled
							class="block w-full appearance-none rounded-lg border border-gray-300 bg-gray-50 px-3.5 py-2.5 pl-9 text-sm text-gray-500 shadow-sm cursor-not-allowed"
						>
							<option>EU West -- Paris, France</option>
						</select>
						<span class="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-base" aria-hidden="true">
							&#127466;&#127482;
						</span>
					</div>
					<p class="mt-1 text-xs text-gray-400">Additional EU regions coming soon</p>
				</div>

				<!-- Plan selector -->
				<fieldset>
					<legend class="block text-sm font-medium text-gray-700">Plan for this project</legend>
					<p class="text-xs text-gray-400 mt-0.5">Each project is billed independently. You can mix Free and Pro projects. <a href="/pricing" class="text-eurobase-600 hover:text-eurobase-700 underline">See full comparison</a></p>
					<div class="mt-2 grid gap-3 {planGridClass}">
						<label class="cursor-pointer">
							<input type="radio" name="onb-plan" value="free" bind:group={plan} class="peer sr-only" />
							<div class="rounded-xl border-2 p-4 transition-all peer-checked:border-eurobase-600 peer-checked:bg-eurobase-50/50 peer-checked:shadow-sm border-gray-200 hover:border-gray-300">
								<div class="flex items-center justify-between">
									<p class="text-sm font-semibold text-gray-900">Free</p>
									<span class="text-xs font-medium text-gray-400">$0/mo</span>
								</div>
								<p class="mt-1.5 text-xs text-gray-500">Personal, learning &amp; development. Non-commercial only.</p>
								<ul class="mt-2.5 space-y-1 text-xs text-gray-500">
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-gray-400 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										{freePlan ? formatLimit(freePlan.db_size_mb) : '500 MB'} database, {freePlan ? formatLimit(freePlan.storage_mb) : '1 GB'} file storage
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-gray-400 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										{freePlan ? (freePlan.mau_limit / 1000).toFixed(0) + 'k' : '10k'} auth users
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-gray-400 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										Up to 100 concurrent realtime connections
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-gray-400 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										50 edge functions, 2 cron jobs, 3 webhooks
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-gray-400 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										24h log retention
									</li>
								</ul>
							</div>
						</label>
						<label class="cursor-pointer">
							<input type="radio" name="onb-plan" value="pro" bind:group={plan} class="peer sr-only" />
							<div class="rounded-xl border-2 p-4 transition-all peer-checked:border-eurobase-600 peer-checked:bg-eurobase-50/50 peer-checked:shadow-sm border-gray-200 hover:border-gray-300">
								<div class="flex items-center justify-between">
									<p class="text-sm font-semibold text-gray-900">Pro</p>
									<span class="text-sm font-semibold text-eurobase-700">&euro;25/mo per project</span>
								</div>
								<p class="mt-1.5 text-xs text-gray-500">Commercial use — production apps, agencies, internal tools.</p>
								<ul class="mt-2.5 space-y-1 text-xs text-gray-500">
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										{proPlan ? formatLimit(proPlan.db_size_mb) : '5 GB'} database, {proPlan ? formatLimit(proPlan.storage_mb) : '50 GB'} file storage
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										{proPlan ? (proPlan.mau_limit / 1000).toFixed(0) + 'k' : '100k'} auth users
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										Up to 10,000 concurrent realtime connections
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										500 edge functions, unlimited cron &amp; webhooks
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										30-day log retention, custom email templates
									</li>
								</ul>
							</div>
						</label>
						{#if proPlusPlan}
							<!-- Pro+: Pro with a database of its own, bought through
							     checkout. Shown only while the plan list includes it. -->
							<label class="cursor-pointer">
								<input type="radio" name="onb-plan" value="pro_plus" bind:group={plan} class="peer sr-only" />
								<div class="rounded-xl border-2 p-4 transition-all peer-checked:border-eurobase-600 peer-checked:bg-eurobase-50/50 peer-checked:shadow-sm border-gray-200 hover:border-gray-300">
									<div class="flex items-center justify-between">
										<p class="text-sm font-semibold text-gray-900">Pro+</p>
										<span class="text-sm font-semibold text-eurobase-700">{PRO_PLUS_PRICE_LABEL} per project</span>
									</div>
									<p class="mt-1.5 text-xs text-gray-500">Pro with its own dedicated Postgres database.</p>
									<ul class="mt-2.5 space-y-1 text-xs text-gray-500">
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										Dedicated Postgres, direct connection URL, daily backups
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										{formatLimit(proPlusPlan.db_size_mb)} database, {formatLimit(proPlusPlan.storage_mb)} file storage
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										{(proPlusPlan.mau_limit / 1000).toFixed(0)}k auth users
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										Up to {proPlusPlan.ws_connections.toLocaleString('en-US')} concurrent realtime connections
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										{formatLimit(proPlusPlan.bandwidth_mb)} egress per month
									</li>
									<li class="flex items-center gap-1.5">
										<svg class="h-3.5 w-3.5 text-eurobase-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
										Everything in Pro
									</li>
									</ul>
								</div>
							</label>
						{/if}
						<!--
							Team card — always visible so non-beta users can
							see what they'd get and click through to request
							access. hasTeamBeta gates the interactive shape:
							  * granted → real radio input, selectable, no gate
							            on submit (backend accepts plan=team).
							  * not granted → button that opens the
							                  request-access modal; the radio
							                  is skipped so the user can't
							                  submit plan=team and get a 403.
							Emerald styling matches projects/+page.svelte's New
							Project modal so the two create paths look the
							same to a granted user.

							Hardcoded fallback numbers (100 GB / 500 GB /
							1000k) mirror plan_limits' team row (migration
							000085). Divergence is a manual sync — flagged in
							review whenever plan_limits changes.
						-->
						{#if teamChoice === 'beta' || teamChoice === 'paid'}
							<label class="cursor-pointer">
								<input type="radio" name="onb-plan" value="team" bind:group={plan} class="peer sr-only" />
								<div class="rounded-xl border-2 p-4 transition-all peer-checked:border-emerald-600 peer-checked:bg-emerald-50/50 peer-checked:shadow-sm border-emerald-200 hover:border-emerald-300">
									<div class="flex items-center justify-between">
										<p class="text-sm font-semibold text-gray-900">Team</p>
										<span class="text-xs font-semibold text-emerald-700">{teamChoice === 'paid' ? TEAM_PRICE_LABEL : 'Beta · free'}</span>
									</div>
									<p class="mt-1.5 text-xs text-gray-500">Dedicated Postgres, direct <code class="rounded bg-gray-100 px-1 text-[10px]">DATABASE_URL</code>, daily backups + on-demand snapshots.</p>
									<ul class="mt-2.5 space-y-1 text-xs text-gray-500">
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											{teamPlan ? formatLimit(teamPlan.db_size_mb) : '100 GB'} dedicated database, {teamPlan ? formatLimit(teamPlan.storage_mb) : '500 GB'} file storage
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											{teamPlan ? (teamPlan.mau_limit / 1000).toFixed(0) + 'k' : '1000k'} auth users
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											Direct <code class="rounded bg-gray-100 px-1 text-[10px]">postgres://</code> URL — Payload, Prisma, Drizzle, psql
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											Daily scheduled backups (7d retention Team / 30d Legal Team) + on-demand snapshots
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											Provisioning takes 2–5 min after Create
										</li>
										{#if teamChoice === 'paid'}
											<li class="flex items-center gap-1.5">
												<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
												Billed monthly, card or PayPal; created once the first payment is confirmed
											</li>
										{/if}
									</ul>
								</div>
							</label>
						{:else if teamChoice === 'request'}
							<button type="button" onclick={openTeamBetaRequest} class="text-left cursor-pointer">
								<div class="rounded-xl border-2 border-emerald-200 bg-emerald-50/30 hover:border-emerald-400 hover:bg-emerald-50/60 transition-all p-4">
									<div class="flex items-center justify-between">
										<p class="text-sm font-semibold text-gray-900">Team</p>
										<span class="text-xs font-semibold text-emerald-700">Closed beta</span>
									</div>
									<p class="mt-1.5 text-xs text-gray-500">Dedicated Postgres, direct <code class="rounded bg-gray-100 px-1 text-[10px]">DATABASE_URL</code>, daily backups + on-demand snapshots.</p>
									<ul class="mt-2.5 space-y-1 text-xs text-gray-500">
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											100 GB dedicated database, 500 GB file storage
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											SSO (OIDC) + Organizations
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-emerald-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											Direct <code class="rounded bg-gray-100 px-1 text-[10px]">postgres://</code> URL — Payload, Prisma, Drizzle, psql
										</li>
									</ul>
									<div class="mt-3 rounded-md bg-emerald-600 px-3 py-1.5 text-center text-xs font-semibold text-white">
										Request beta access →
									</div>
								</div>
							</button>
						{/if}
						{#if hasLegalTeamBeta}
							<!-- Legal-Team closed-beta option. Separate SKU
							     from Team — same dedicated-Postgres infra
							     (per migration 000087, price_cents NULL
							     during beta = Beta·free treatment) plus
							     German legal-tech compliance features
							     (WORM S3 Object Lock, §257 HGB / §50 BRAO
							     / §147 AO retention, 10y audit log).

							     Amber styling matches the /pricing and
							     /legal pages so a granted user recognises
							     the same tier across surfaces. Fallback
							     numbers mirror the team plan's numeric
							     caps (both provision dedicated Postgres). -->
							<label class="cursor-pointer">
								<input type="radio" name="onb-plan" value="legal_team" bind:group={plan} class="peer sr-only" />
								<div class="rounded-xl border-2 p-4 transition-all peer-checked:border-amber-600 peer-checked:bg-amber-50/50 peer-checked:shadow-sm border-amber-200 hover:border-amber-300">
									<div class="flex items-center justify-between">
										<p class="text-sm font-semibold text-gray-900">Legal Team</p>
										<span class="text-xs font-semibold text-amber-700">Beta · free</span>
									</div>
									<p class="mt-1.5 text-xs text-gray-500">Dedicated Postgres + German legal-tech retention (§257 HGB / §50 BRAO / §147 AO).</p>
									<ul class="mt-2.5 space-y-1 text-xs text-gray-500">
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-amber-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											{legalTeamPlan ? formatLimit(legalTeamPlan.db_size_mb) : '100 GB'} dedicated database, {legalTeamPlan ? formatLimit(legalTeamPlan.storage_mb) : '500 GB'} file storage
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-amber-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											WORM per-prefix retention + ad-hoc holds
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-amber-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											10-year audit log retention
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-amber-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											Daily scheduled backups (7d retention Team / 30d Legal Team) + on-demand snapshots
										</li>
										<li class="flex items-center gap-1.5">
											<svg class="h-3.5 w-3.5 text-amber-500 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" /></svg>
											DSAR erasure respects legal holds
										</li>
									</ul>
								</div>
							</label>
						{/if}
					</div>
				</fieldset>
			</div>

			<!-- Create button -->
			<div class="mt-8">
				<button
					onclick={handleCreate}
					disabled={creating || !projectName.trim()}
					class="inline-flex w-full items-center justify-center gap-2 rounded-lg bg-eurobase-600 px-5 py-3 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer"
				>
					{#if creating}
						<svg class="h-4 w-4 animate-spin" fill="none" viewBox="0 0 24 24">
							<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
							<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
						</svg>
						Creating project...
					{:else}
						{isPaidPlan ? 'Continue to payment' : 'Create Project'}
					{/if}
				</button>
			</div>
		</div>

	{:else if step === 'auth'}
		<!-- STEP 2: AUTH CONFIGURATION -->
		<div>
			<h1 class="text-2xl font-bold text-gray-900">Configure Authentication</h1>
			<p class="mt-2 text-sm text-gray-500 leading-relaxed">
				Choose how your users will sign in. You can change this later in Settings.
			</p>

			{#if authError}
				<div class="mt-5 rounded-lg bg-red-50 border border-red-200 p-3.5 text-sm text-red-700 flex items-start gap-2">
					<svg class="h-4 w-4 mt-0.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m9-.75a9 9 0 1 1-18 0 9 9 0 0 1 18 0Zm-9 3.75h.008v.008H12v-.008Z" />
					</svg>
					{authError}
				</div>
			{/if}

			<div class="mt-6 space-y-6">
				<!-- Auth Methods -->
				<div>
					<h3 class="text-sm font-semibold text-gray-900">Auth Methods</h3>
					<div class="mt-3 space-y-3">
						<!-- Email + Password -->
						<div class="flex items-center justify-between rounded-lg border border-gray-200 px-4 py-3">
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

						<!-- Magic Links -->
						<div class="flex items-center justify-between rounded-lg border border-gray-200 px-4 py-3">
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

						<!-- Phone (SMS OTP) -->
						<div class="flex items-center justify-between rounded-lg border border-gray-200 px-4 py-3">
							<div>
								<p class="text-sm font-medium text-gray-900">Phone (SMS OTP)</p>
								<p class="text-xs text-gray-500">Sign in with phone number via SMS code</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={phoneEnabled}
								onclick={() => phoneEnabled = !phoneEnabled}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {phoneEnabled ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {phoneEnabled ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>

						<!-- Passkeys: need the app's domain, so set up after creation -->
						<div class="rounded-lg border border-gray-200 px-4 py-3">
							<div>
								<p class="text-sm font-medium text-gray-900">Passkeys for your app's users</p>
								<p class="text-xs text-gray-500">Your users sign in with Face ID, Touch ID or a security key. Turn on after project creation in Auth settings (needs your app's domain).</p>
							</div>
						</div>

						<!-- Social Login -->
						<div class="rounded-lg border border-gray-200 px-4 py-3">
							<div>
								<p class="text-sm font-medium text-gray-900">Social Login (Google, GitHub, LinkedIn, Apple)</p>
								<p class="text-xs text-gray-500">Configure OAuth providers after project creation in Auth settings</p>
							</div>
						</div>
					</div>
				</div>

				<!-- Settings -->
				<div>
					<h3 class="text-sm font-semibold text-gray-900">Settings</h3>
					<div class="mt-3 space-y-4">
						<!-- Require email confirmation -->
						<div class="flex items-start justify-between">
							<div>
								<p class="text-sm font-medium text-gray-700">Require email confirmation</p>
								<p class="text-xs text-gray-400 mt-0.5">New users click a link in an email before they can sign in.</p>
							</div>
							<button
								type="button"
								role="switch"
								aria-checked={requireEmailConfirmation}
								onclick={() => requireEmailConfirmation = !requireEmailConfirmation}
								class="relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 {requireEmailConfirmation ? 'bg-eurobase-600' : 'bg-gray-200'}"
							>
								<span class="pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out {requireEmailConfirmation ? 'translate-x-5' : 'translate-x-0'}"></span>
							</button>
						</div>

						{#if requireEmailConfirmation}
							<div>
								<label for="verify-url" class="block text-sm font-medium text-gray-700">Email verification URL</label>
								<p class="text-xs text-gray-400 mt-0.5">The page in your app the confirmation link opens. Sign-ups are refused until it's set; you can also add it later in Auth settings.</p>
								<input
									id="verify-url"
									type="url"
									bind:value={emailVerificationUrl}
									placeholder="https://yourapp.example/verify"
									class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
								/>
							</div>
						{/if}

						<!-- Minimum password length -->
						<div>
							<label for="pwd-min" class="block text-sm font-medium text-gray-700">Minimum password length</label>
							<input
								id="pwd-min"
								type="number"
								min="8"
								max="128"
								bind:value={passwordMinLength}
								class="mt-1.5 block w-24 rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
							/>
						</div>

						<!-- Session duration -->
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

						<!-- Allowed redirect URLs -->
						<div>
							<label for="redirect-urls" class="block text-sm font-medium text-gray-700">Allowed redirect URLs</label>
							<p class="text-xs text-gray-400 mt-0.5">One URL per line</p>
							<textarea
								id="redirect-urls"
								bind:value={redirectUrls}
								rows="2"
								class="mt-1.5 block w-full rounded-lg border border-gray-300 px-3 py-2 text-sm text-gray-900 shadow-sm font-mono focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
							></textarea>
						</div>
					</div>
				</div>
			</div>

			<!-- Actions -->
			<div class="mt-8 space-y-3">
				<button
					onclick={handleSaveAuthConfig}
					disabled={savingAuth}
					class="inline-flex w-full items-center justify-center gap-2 rounded-lg bg-eurobase-600 px-5 py-3 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer"
				>
					{#if savingAuth}
						<svg class="h-4 w-4 animate-spin" fill="none" viewBox="0 0 24 24">
							<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
							<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
						</svg>
						Saving...
					{:else}
						Continue
					{/if}
				</button>
				<button
					onclick={handleSkipAuth}
					class="w-full text-center text-sm text-gray-500 hover:text-gray-700 transition-colors cursor-pointer py-1"
				>
					Use defaults and continue &rarr;
				</button>
			</div>
		</div>

	{:else}
		<!-- STEP 3: SUCCESS / GET STARTED -->
		<div>
			<div class="text-center">
				<div class="mx-auto flex h-14 w-14 items-center justify-center rounded-2xl bg-emerald-50">
					<svg class="h-7 w-7 text-emerald-600" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M9 12.75 11.25 15 15 9.75M21 12c0 1.268-.63 2.39-1.593 3.068a3.745 3.745 0 0 1-1.043 3.296 3.745 3.745 0 0 1-3.296 1.043A3.745 3.745 0 0 1 12 21c-1.268 0-2.39-.63-3.068-1.593a3.746 3.746 0 0 1-3.296-1.043 3.745 3.745 0 0 1-1.043-3.296A3.745 3.745 0 0 1 3 12c0-1.268.63-2.39 1.593-3.068a3.745 3.745 0 0 1 1.043-3.296 3.746 3.746 0 0 1 3.296-1.043A3.746 3.746 0 0 1 12 3c1.268 0 2.39.63 3.068 1.593a3.746 3.746 0 0 1 3.296 1.043 3.745 3.745 0 0 1 1.043 3.296A3.745 3.745 0 0 1 21 12Z" />
					</svg>
				</div>
				{#if dbSetup === 'provisioning'}
					<h1 class="mt-4 text-2xl font-bold text-gray-900">{createdProject?.name} is being set up</h1>
					<p class="mt-2 text-sm text-gray-500 leading-relaxed inline-flex items-center gap-2">
						<svg class="h-4 w-4 animate-spin text-eurobase-600" fill="none" viewBox="0 0 24 24">
							<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
							<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
						</svg>
						Your dedicated database takes 2–5 minutes. Tables, SQL and SDK calls work once it's ready; this page updates by itself.
					</p>
				{:else if dbSetup === 'failed'}
					<h1 class="mt-4 text-2xl font-bold text-gray-900">{createdProject?.name} was created</h1>
					<p class="mt-2 text-sm text-red-700 leading-relaxed">
						Setting up your dedicated database didn't complete. Open the project and click <strong>Retry</strong> on its Connect page; if it fails again, contact support.
					</p>
				{:else}
					<h1 class="mt-4 text-2xl font-bold text-gray-900">{createdProject?.name} is ready!</h1>
					<p class="mt-2 text-sm text-gray-500 leading-relaxed">
						Your database has a sample <code class="rounded bg-gray-100 px-1 py-0.5 text-xs font-mono">todos</code> table with 3 rows. Try the quickstart below.
					</p>
				{/if}
			</div>

			{#if isResumedPro}
				<!-- Resumed Pro path (#410 review 🟡). The webhook
				     created this project server-side and discarded
				     the plaintext keys, so we can't display them
				     here honestly. Point the user at the API tab
				     where they can regenerate a fresh pair
				     deliberately. Avoids the "here are your keys:
				     <blank>" footgun. -->
				<div class="mt-6 rounded-lg border border-eurobase-200 bg-eurobase-50 px-4 py-3 flex items-start gap-2.5">
					<svg class="h-5 w-5 shrink-0 text-eurobase-600 mt-0.5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M2.25 18 9 11.25l4.306 4.307a11.95 11.95 0 0 1 5.814-5.518l2.74-1.22m0 0-5.94-2.281m5.94 2.28-2.28 5.941" />
					</svg>
					<div>
						<p class="text-sm font-medium text-eurobase-800">Generate your API keys when you're ready</p>
						<p class="text-xs text-eurobase-700 mt-0.5">
							Because your project was created by a webhook after payment, no keys were returned to the browser. Head to
							<a href="/p/{projectId}/settings" class="underline hover:no-underline">Project Settings → API Keys</a>
							and click Regenerate to mint a fresh pair — copy them somewhere safe as soon as they appear (the secret is only shown once).
						</p>
					</div>
				</div>
			{:else}
			<!-- Keys warning -->
			<div class="mt-6 rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 flex items-start gap-2.5 animate-[pulse-warn_3s_ease-in-out_infinite]">
			<style>
				@keyframes pulse-warn {
					0%, 100% { background-color: rgb(255 251 235); border-color: rgb(253 230 138); }
					50% { background-color: rgb(254 215 170); border-color: rgb(251 191 36); }
				}
			</style>
				<svg class="h-5 w-5 shrink-0 text-amber-500 mt-0.5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m-9.303 3.376c-.866 1.5.217 3.374 1.948 3.374h14.71c1.73 0 2.813-1.874 1.948-3.374L13.949 3.378c-.866-1.5-3.032-1.5-3.898 0L2.697 16.126ZM12 15.75h.007v.008H12v-.008Z" />
				</svg>
				<div>
					<p class="text-sm font-medium text-amber-800">Save your secret key now — it won't be shown again</p>
					<p class="text-xs text-amber-700 mt-0.5">Copy it to a safe place or download the .env file below. The public key stays visible in project Settings. You can regenerate keys there later, but the current ones will be invalidated.</p>
				</div>
			</div>

			<!-- API Keys -->
			<div class="mt-4 grid grid-cols-1 gap-3 sm:grid-cols-2">
				<div class="rounded-xl border border-gray-200 bg-white p-4 shadow-sm">
					<div class="flex items-center justify-between">
						<p class="text-sm font-medium text-gray-700">Public Key</p>
						<button
							onclick={() => copyToClipboard(publicKey, 'public')}
							class="text-xs text-gray-500 hover:text-gray-700 transition-colors cursor-pointer"
						>
							{copiedField === 'public' ? 'Copied!' : 'Copy'}
						</button>
					</div>
					<code class="mt-1.5 block truncate rounded-lg bg-gray-50 border border-gray-100 px-3 py-2 text-xs font-mono text-gray-900">{publicKey}</code>
					<p class="mt-1 text-xs text-gray-400">Safe for client-side code</p>
				</div>
				<div class="rounded-xl border border-gray-200 bg-white p-4 shadow-sm">
					<div class="flex items-center justify-between">
						<div class="flex items-center gap-2">
							<p class="text-sm font-medium text-gray-700">Secret Key</p>
							<button
								onclick={() => showSecretKey = !showSecretKey}
								class="text-xs text-gray-400 hover:text-gray-600 transition-colors cursor-pointer"
							>
								{showSecretKey ? 'Hide' : 'Show'}
							</button>
						</div>
						<button
							onclick={() => copyToClipboard(secretKey, 'secret')}
							class="text-xs text-gray-500 hover:text-gray-700 transition-colors cursor-pointer"
						>
							{copiedField === 'secret' ? 'Copied!' : 'Copy'}
						</button>
					</div>
					<code class="mt-1.5 block truncate rounded-lg bg-gray-50 border border-gray-100 px-3 py-2 text-xs font-mono text-gray-900">
						{showSecretKey ? secretKey : '*'.repeat(38)}
					</code>
					<p class="mt-1 text-xs text-red-500">Never expose in client-side code</p>
				</div>
			</div>
			{/if}

			<!-- IDE Setup -->
			<a
				href="/p/{projectId}/connect"
				class="mt-4 flex items-center gap-4 rounded-xl border border-eurobase-200 bg-eurobase-50/50 p-4 hover:bg-eurobase-50 transition-colors group"
			>
				<div class="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg bg-eurobase-600 text-white">
					<svg class="h-5 w-5" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M17.25 6.75 22.5 12l-5.25 5.25m-10.5 0L1.5 12l5.25-5.25m7.5-3-4.5 16.5" />
					</svg>
				</div>
				<div class="flex-1">
					<p class="text-sm font-semibold text-gray-900 group-hover:text-eurobase-700 transition-colors">Set up your IDE</p>
					<p class="text-xs text-gray-500">Download pre-configured files for Claude Code, Cursor, Windsurf, or any AI coding tool</p>
				</div>
				<svg class="h-5 w-5 text-gray-400 group-hover:text-eurobase-500 transition-colors shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="m8.25 4.5 7.5 7.5-7.5 7.5" />
				</svg>
			</a>

			{#if !isResumedPro}
			<!-- Tabs — gated on !isResumedPro because every snippet
			     (Quick Start / curl / .env) embeds publicKey /
			     secretKey which are blank for the resumed-Pro
			     path. See isResumedPro doc comment. Resumed users
			     get pointed at the API tab in the panel above and
			     the Connect tab via the IDE Setup link, which is
			     enough — they'll find the copy-paste snippets
			     there once they've generated a key pair. -->
			<div class="mt-6 border-b border-gray-200">
				<nav class="tab-strip flex gap-6 overflow-x-auto whitespace-nowrap" aria-label="Tabs">
					<button
						onclick={() => activeTab = 'quickstart'}
						class="border-b-2 pb-3 text-sm font-medium transition-colors cursor-pointer {activeTab === 'quickstart' ? 'border-eurobase-600 text-eurobase-700' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
					>
						Quick Start
					</button>
					<button
						onclick={() => activeTab = 'curl'}
						class="border-b-2 pb-3 text-sm font-medium transition-colors cursor-pointer {activeTab === 'curl' ? 'border-eurobase-600 text-eurobase-700' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
					>
						cURL
					</button>
					<button
						onclick={() => activeTab = 'ide'}
						class="border-b-2 pb-3 text-sm font-medium transition-colors cursor-pointer {activeTab === 'ide' ? 'border-eurobase-600 text-eurobase-700' : 'border-transparent text-gray-500 hover:text-gray-700 hover:border-gray-300'}"
					>
						.env
					</button>
				</nav>
			</div>

			<!-- Tab content -->
			<div class="mt-4">
				{#if activeTab === 'quickstart'}
					<div class="relative rounded-xl border border-gray-200 bg-gray-900 overflow-hidden">
						<div class="flex items-center justify-between border-b border-gray-700 px-4 py-2.5">
							<span class="text-xs text-gray-400 font-mono">index.ts</span>
							<button
								onclick={() => copyToClipboard(`npm install ${sdkPkg}\n\n${quickStartCode}`, 'quickstart')}
								class="inline-flex items-center gap-1.5 rounded-md bg-gray-800 px-2.5 py-1 text-xs text-gray-300 hover:bg-gray-700 transition-colors cursor-pointer"
							>
								{copiedField === 'quickstart' ? 'Copied!' : 'Copy'}
							</button>
						</div>
						<pre class="p-4 text-sm text-gray-100 font-mono overflow-x-auto leading-relaxed"><code>npm install {sdkPkg}

{quickStartCode}</code></pre>
					</div>

				{:else if activeTab === 'curl'}
					<div class="relative rounded-xl border border-gray-200 bg-gray-900 overflow-hidden">
						<div class="flex items-center justify-between border-b border-gray-700 px-4 py-2.5">
							<span class="text-xs text-gray-400 font-mono">terminal</span>
							<button
								onclick={() => copyToClipboard(curlCommand, 'curl')}
								class="inline-flex items-center gap-1.5 rounded-md bg-gray-800 px-2.5 py-1 text-xs text-gray-300 hover:bg-gray-700 transition-colors cursor-pointer"
							>
								{copiedField === 'curl' ? 'Copied!' : 'Copy'}
							</button>
						</div>
						<pre class="p-4 text-sm text-gray-100 font-mono overflow-x-auto leading-relaxed"><code>{curlCommand}</code></pre>
					</div>

				{:else if activeTab === 'ide'}
					<div class="relative rounded-xl border border-gray-200 bg-gray-900 overflow-hidden">
						<div class="flex items-center justify-between border-b border-gray-700 px-4 py-2.5">
							<span class="text-xs text-gray-400 font-mono">.env</span>
							<button
								onclick={() => copyToClipboard(envTemplate, 'env')}
								class="inline-flex items-center gap-1.5 rounded-md bg-gray-800 px-2.5 py-1 text-xs text-gray-300 hover:bg-gray-700 transition-colors cursor-pointer"
							>
								{copiedField === 'env' ? 'Copied!' : 'Copy'}
							</button>
						</div>
						<pre class="p-4 text-sm text-gray-100 font-mono overflow-x-auto leading-relaxed"><code>{envTemplate}</code></pre>
					</div>
				{/if}
			</div>
			{/if}

			<!-- Actions -->
			<div class="mt-6">
				<button
					onclick={goToDashboard}
					class="inline-flex w-full items-center justify-center gap-2 rounded-lg bg-eurobase-600 px-5 py-3 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors cursor-pointer"
				>
					Go to Dashboard
					<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
						<path stroke-linecap="round" stroke-linejoin="round" d="M13.5 4.5 21 12m0 0-7.5 7.5M21 12H3" />
					</svg>
				</button>
			</div>

			<p class="mt-4 text-center text-xs text-gray-400">
				Need to change auth settings?
				<a href="/p/{projectId}/auth" class="text-eurobase-600 hover:text-eurobase-500">Configure in Auth settings</a>
			</p>
		</div>
	{/if}
</div>

<!-- Team-tier beta-access request modal — same shape as the pricing
     page's modal (see console/src/routes/pricing/+page.svelte). Opens
     from the Team card in the plan selector for non-beta users. -->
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
					<label for="onb-team-beta-message" class="block text-sm font-medium text-gray-700">
						What are you building?
					</label>
					<textarea
						id="onb-team-beta-message"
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
