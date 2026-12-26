<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/stores';
	import { user } from '$lib/stores.js';
	import { api, APIError } from '$lib/api.js';
	import { env } from '$env/dynamic/public';
	import DiscordIcon from '$lib/DiscordIcon.svelte';
	import SignupChallenge from '$lib/SignupChallenge.svelte';
	import ContactWidget from '$lib/ContactWidget.svelte';
	import { DISCORD_DISCLOSURE } from '$lib/discord';
	import { passkeysSupported, getPasskeyAssertion, passkeyErrorMessage } from '$lib/webauthn';

	let email = $state('');
	// Sent here by a 403 sso_required_for_org (#710): the page the user
	// was on belongs to an org that requires SSO sign-in.
	const ssoRequiredFor = $page.url.searchParams.get('sso_required_for') ?? '';
	const ssoRequired = ssoRequiredFor !== '' || $page.url.searchParams.get('sso_required') === '1';
	const SSO_REDIRECT_KEY = 'eurobase_sso_redirect';
	let password = $state('');
	let confirmPassword = $state('');
	let showPassword = $state(false);
	let isSignUp = $state($page.url.searchParams.get('signup') === '1');
	let isForgotPassword = $state(false);
	let forgotPasswordSent = $state(false);
	let submitting = $state(false);
	let error = $state('');
	let waitlisted = $state(false);
	// Email verification (platform signup). After signup the backend
	// issues no session until the emailed link is clicked, so we show a
	// "check your inbox" state. `needsVerification` is the sign-in-blocked
	// case (correct password, unconfirmed email) which offers a resend.
	let verificationSent = $state(false);
	let needsVerification = $state(false);
	let resending = $state(false);
	let resent = $state(false);
	// Developer-account OAuth (GitHub #1135 / Google #1136). Populated from
	// the gateway so only configured providers get a button.
	let oauthProviders = $state<string[]>([]);

	// Minimum length must match PlatformPasswordMinLength on the backend
	// (internal/auth/password_policy.go). The backend is authoritative;
	// this is just a friendly pre-submit hint.
	const PASSWORD_MIN_LENGTH = 12;
	let passwordTooShort = $derived(isSignUp && password.length > 0 && password.length < PASSWORD_MIN_LENGTH);

	async function handleResend() {
		resending = true;
		try {
			await api.resendVerification(email);
			resent = true;
		} catch {
			// resend always 200s server-side; ignore transport errors
			resent = true;
		} finally {
			resending = false;
		}
	}
	// SSO flow (Team-tier). Two-step UX: click "Sign in with SSO" →
	// prompt for work email → POST /platform/auth/sso/init → redirect
	// to the IdP. Post-callback the gateway redirects here with the
	// access_token in the URL fragment (see onMount below).
	let ssoMode = $state(false);
	let ssoSubmitting = $state(false);
	// Click-through acceptance for Terms + DPA (public-beta launch,
	// Phase A). Versions match legal_documents seed rows from migration
	// 000073; if we bump the docs to v3 later, these strings + the
	// checkbox labels update in the same PR.
	// Passkeys (#621). `passkeyAvailable` is resolved on mount so SSR
	// never renders the button for a browser that can't use it.
	// `stepUp` holds the MFA challenge after a correct password on an
	// account that has a passkey — the password alone issues no session.
	let passkeyAvailable = $state(false);
	let passkeyBusy = $state(false);
	// eslint-disable-next-line @typescript-eslint/no-explicit-any
	let stepUp = $state<{ token: string; options: any } | null>(null);

	let acceptedTerms = $state(false);
	let acceptedDPA = $state(false);
	// Mirrors $lib/legal (not imported: it would bundle the .md sources).
	const TERMS_VERSION = '2.2';
	const DPA_VERSION = '2.0';

	// Signup proof-of-work check: on when the gateway serves a challenge
	// (404 = off). The widget solves it while the form is filled in.
	let challengeRequired = $state(false);
	let challengePayload = $state<string | null>(null);
	let challengeWidget = $state<SignupChallenge | null>(null);
	let challengeChecked = false;
	$effect(() => {
		if (!isSignUp || challengeChecked) return;
		challengeChecked = true;
		api.signupChallengeRequired().then((on) => (challengeRequired = on));
	});


	function parseError(raw: string): string {
		const jsonMatch = raw.match(/\{"error":"(.+?)"\}/);
		if (jsonMatch) {
			const msg = jsonMatch[1];
			return msg.charAt(0).toUpperCase() + msg.slice(1);
		}
		const prefixMatch = raw.match(/^API \d+: (.+)/);
		if (prefixMatch) return prefixMatch[1];
		return raw;
	}

	// Only same-site paths (no open redirect via ?redirect=).
	function safeRedirect(u: string | null): string | null {
		if (!u || !u.startsWith('/') || u.startsWith('//') || u.startsWith('/\\')) return null;
		// Resolve like the browser would (it strips tabs/newlines, so
		// "/\t/evil.com" becomes "//evil.com"): same origin only.
		try {
			const url = new URL(u, window.location.origin);
			return url.origin === window.location.origin ? url.pathname + url.search + url.hash : null;
		} catch {
			return null;
		}
	}

	// via: how this sign-in happened. After a bounce from a page that needs
	// SSO, only an SSO session for that org — or a platform administrator's
	// passkey session — can open it; any other sign-in going back there
	// would bounce again (a loop), so it lands on the projects list. The
	// gateway decides; this only avoids sending someone into a loop.
	async function redirectAfterLogin(via: 'password' | 'passkey' | 'sso' = 'password') {
		// ?redirect= survives a password sign-in; the SSO round-trip
		// lands back on bare /login, so it's kept in sessionStorage then.
		let stored: string | null = null;
		try {
			stored = sessionStorage.getItem(SSO_REDIRECT_KEY);
			sessionStorage.removeItem(SSO_REDIRECT_KEY);
		} catch { /* storage unavailable */ }
		let skipRedirect = ssoRequired && via !== 'sso';
		if (skipRedirect && via === 'passkey') {
			try {
				skipRedirect = !(await api.getProfile()).is_superadmin;
			} catch { /* keep skipping */ }
		}
		const redirectUrl = skipRedirect ? null : (safeRedirect($page.url.searchParams.get('redirect')) ?? safeRedirect(stored));
		if (redirectUrl) {
			await goto(redirectUrl);
			return;
		}
		try {
			const list = await api.listProjects();
			await goto(list.length === 0 ? '/onboarding' : '/projects');
		} catch {
			await goto('/projects');
		}
	}

	// SSO callback lands on /login#access_token=...&token_type=bearer&expires_in=...&sso=1
	// (fragment stays client-side, doesn't hit server logs). On error
	// the gateway sends #sso_error=<code>&sso_error_msg=<msg>. This runs on
	// mount, before the form is rendered.
	async function handleSSOFragment(): Promise<boolean> {
		if (typeof window === 'undefined') return false;
		const raw = window.location.hash.replace(/^#/, '');
		if (!raw) return false;
		const params = new URLSearchParams(raw);
		const token = params.get('access_token');
		const errCode = params.get('sso_error');
		if (token) {
			// Set the token first so api.getProfile() picks it up on
			// the next call. Fetch profile to hydrate the email (the
			// fragment doesn't include it, and the user store persists
			// email to localStorage).
			user.set({ token, email: '' });
			try {
				const profile = await api.getProfile();
				user.set({ token, email: profile.email });
			} catch {
				// Non-fatal; fallback keeps token, email = "".
			}
			history.replaceState({}, '', window.location.pathname + window.location.search);
			await redirectAfterLogin('sso');
			return true;
		}
		if (errCode) {
			// A failed SSO attempt doesn't carry its return path over to a
			// later, unrelated sign-in in this tab.
			try {
				sessionStorage.removeItem(SSO_REDIRECT_KEY);
			} catch { /* storage unavailable */ }
			const msg = params.get('sso_error_msg') || errCode;
			error = `SSO sign-in failed: ${msg}`;
			history.replaceState({}, '', window.location.pathname + window.location.search);
			return true;
		}
		// OAuth callback error (GitHub/Google). Success lands via the
		// access_token branch above, same as SSO.
		const oauthErr = params.get('oauth_error');
		if (oauthErr) {
			error = params.get('oauth_error_msg') || 'Sign-in failed — please try again.';
			history.replaceState({}, '', window.location.pathname + window.location.search);
			return true;
		}
		return false;
	}

	onMount(() => {
		passkeyAvailable = passkeysSupported();
		void handleSSOFragment();
		api.oauthProviders().then((p) => { oauthProviders = p; }).catch(() => { /* hide buttons */ });
		if (ssoRequired) {
			ssoMode = true;
			try {
				email = localStorage.getItem('eurobase_email') ?? '';
			} catch { /* storage unavailable */ }
		}
	});

	// A session was just minted by password alone — the account has no
	// passkey yet. The app shell shows a one-time "add a passkey" nudge.
	function flagPasskeyNudge() {
		try {
			if (passkeysSupported()) sessionStorage.setItem('eb_passkey_nudge', '1');
		} catch { /* storage blocked — skip the nudge */ }
	}

	async function finishLogin(token: string, signedInEmail: string, via: 'password' | 'passkey' = 'password') {
		user.set({ token, email: signedInEmail });
		await redirectAfterLogin(via);
	}

	// Username-less sign-in: the browser offers every passkey it holds
	// for the console. Begin is stateless server-side (signed challenge
	// token); single use is enforced when the assertion is verified.
	async function handlePasskeySignIn() {
		error = '';
		passkeyBusy = true;
		try {
			const ch = await api.passkeyLoginBegin();
			const credential = await getPasskeyAssertion(ch.options);
			const res = await api.passkeyLoginFinish(ch.challenge_id, credential);
			await finishLogin(res.access_token!, res.user.email, 'passkey');
		} catch (err) {
			if (err instanceof APIError && err.code === 'email_not_verified') {
				needsVerification = true;
				return;
			}
			error = err instanceof APIError ? parseError(err.message) : passkeyErrorMessage(err);
		} finally {
			passkeyBusy = false;
		}
	}

	// Password was correct; confirm with a passkey. The first attempt is
	// kicked off right after the password submit; the "Use passkey"
	// button retries (some browsers need a fresh user gesture).
	async function handleStepUp() {
		if (!stepUp) return;
		error = '';
		passkeyBusy = true;
		try {
			const credential = await getPasskeyAssertion(stepUp.options);
			const res = await api.passkeyStepUp(stepUp.token, credential);
			stepUp = null;
			await finishLogin(res.access_token!, res.user.email, 'passkey');
		} catch (err) {
			if (err instanceof APIError) {
				// The MFA token is single-use: any server-side failure
				// means starting over from the password.
				stepUp = null;
				password = '';
				error = err.code === 'passkey_challenge_invalid'
					? 'Your sign-in expired. Please enter your password again.'
					: 'Passkey verification failed. Please sign in again.';
			} else {
				// Cancelled / timed out in the browser — the token is
				// still valid, let the user retry.
				error = passkeyErrorMessage(err);
			}
		} finally {
			passkeyBusy = false;
		}
	}

	async function handleSSOSubmit(e: Event) {
		e.preventDefault();
		if (!email.trim()) return;
		error = '';
		ssoSubmitting = true;
		try {
			const back = safeRedirect($page.url.searchParams.get('redirect'));
			try {
				if (back) sessionStorage.setItem(SSO_REDIRECT_KEY, back);
			} catch { /* storage unavailable */ }
			const res = await api.initSSO(email.trim(), ssoRequiredFor || undefined);
			// Full-page redirect to the IdP — do not use goto() (SvelteKit
			// client nav) since the URL is on a different origin.
			window.location.href = res.authorization_url;
		} catch (err) {
			const msg = err instanceof Error ? err.message : 'SSO init failed';
			error = parseError(msg);
			ssoSubmitting = false;
		}
	}

	// Sign up with the solved challenge. If the gateway refuses it
	// (expired, already used), solve a fresh one and try once more.
	async function signUpWithChallenge() {
		const docs = [
			{ type: 'terms', version: TERMS_VERSION },
			{ type: 'dpa', version: DPA_VERSION },
		];
		let failed = false;
		try {
			// No solution yet (still solving, or the widget expired):
			// wait for one instead of refusing the submit.
			let solution = challengePayload;
			if (challengeRequired && !solution && challengeWidget) solution = await challengeWidget.ensure();
			return await api.signUp(email, password, docs, solution ?? undefined);
		} catch (err) {
			failed = true;
			if (!(err instanceof APIError && err.code === 'challenge_failed')) throw err;
			// Shows the widget if the check was switched on after this
			// page loaded (or the probe hadn't answered yet when the form
			// was sent): the widget isn't mounted for this attempt, so the
			// user sees the message once and the next submit carries a
			// solution.
			challengeRequired = true;
			if (!challengeWidget) throw err;
			const fresh = await challengeWidget.refresh();
			if (!fresh) throw err;
			const result = await api.signUp(email, password, docs, fresh);
			failed = false;
			return result;
		} finally {
			// A payload is single use: after a failed signup, solve a new
			// one for the next attempt (a successful one leaves the form).
			challengePayload = null;
			if (failed) void challengeWidget?.refresh();
		}
	}

	async function handleSubmit(e: Event) {
		e.preventDefault();
		error = '';
		if (isSignUp && password !== confirmPassword) {
			error = 'Passwords do not match';
			return;
		}
		if (isSignUp && !(acceptedTerms && acceptedDPA)) {
			error = 'You must accept the Terms of Service and the Data Processing Agreement to sign up';
			return;
		}
		submitting = true;
		try {
			if (isForgotPassword) {
				await api.platformForgotPassword(email);
				forgotPasswordSent = true;
			} else {
				const result = isSignUp
					? await signUpWithChallenge()
					: await api.signIn(email, password);
				// Signup that requires email verification issues no token —
				// show the "check your inbox" state instead of logging in.
				if (isSignUp && !result.access_token) {
					verificationSent = true;
					return;
				}
				// MFA on: the password was right, now the passkey.
				if (!isSignUp && 'mfa_required' in result && result.mfa_required) {
					stepUp = { token: result.mfa_token!, options: result.passkey_options };
					submitting = false;
					void handleStepUp();
					return;
				}
				if (!isSignUp) flagPasskeyNudge();
				await finishLogin(result.access_token!, email);
			}
		} catch (err) {
			// Correct password but unverified email → offer a resend
			// instead of a generic error.
			if (err instanceof APIError && err.code === 'email_not_verified') {
				needsVerification = true;
				error = '';
				return;
			}
			const msg = err instanceof Error ? err.message : 'Authentication failed';
			if (msg.toLowerCase().includes('waitlist')) {
				waitlisted = true;
				error = '';
			} else {
				error = parseError(msg);
			}
		} finally {
			submitting = false;
		}
	}
</script>

<svelte:head>
	<title>{isForgotPassword ? 'Reset Password' : isSignUp ? 'Sign Up' : 'Sign In'} - Eurobase Console</title>
</svelte:head>

<div class="flex min-h-screen">
	<!-- Left panel: branding -->
	<div class="hidden lg:flex lg:w-1/2 bg-eurobase-900 text-white flex-col justify-between p-12">
		<div>
			<div class="flex items-center gap-3">
				<span class="text-2xl font-bold tracking-tight">Eurobase</span>
			</div>
			<p class="mt-4 text-lg text-eurobase-200">EU-Sovereign Backend-as-a-Service</p>
		</div>

		<div class="space-y-8">
			<div class="space-y-4">
				<div class="flex items-start gap-3">
					<div class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-eurobase-700">
						<svg class="h-3.5 w-3.5 text-eurobase-300" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
							<path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" />
						</svg>
					</div>
					<div>
						<p class="font-medium">Zero US CLOUD Act exposure</p>
						<p class="text-sm text-eurobase-300">All infrastructure hosted exclusively within EU member states</p>
					</div>
				</div>
				<div class="flex items-start gap-3">
					<div class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-eurobase-700">
						<svg class="h-3.5 w-3.5 text-eurobase-300" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
							<path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" />
						</svg>
					</div>
					<div>
						<p class="font-medium">GDPR-native by design</p>
						<p class="text-sm text-eurobase-300">Built for compliance-sensitive B2B verticals</p>
					</div>
				</div>
				<div class="flex items-start gap-3">
					<div class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-eurobase-700">
						<svg class="h-3.5 w-3.5 text-eurobase-300" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
							<path stroke-linecap="round" stroke-linejoin="round" d="m4.5 12.75 6 6 9-13.5" />
						</svg>
					</div>
					<div>
						<p class="font-medium">Built-in authentication</p>
						<p class="text-sm text-eurobase-300">EU-sovereign auth for your apps — no external dependencies</p>
					</div>
				</div>
			</div>
		</div>

		<div class="flex items-center gap-2 text-sm text-eurobase-400">
			<svg class="h-4 w-4" viewBox="0 0 24 24" fill="currentColor">
				<circle cx="12" cy="12" r="10" fill="none" stroke="currentColor" stroke-width="1.5"/>
				<circle cx="12" cy="5" r="1" />
				<circle cx="15.5" cy="6.3" r="1" />
				<circle cx="17.7" cy="9.5" r="1" />
				<circle cx="17.7" cy="14.5" r="1" />
				<circle cx="15.5" cy="17.7" r="1" />
				<circle cx="12" cy="19" r="1" />
				<circle cx="8.5" cy="17.7" r="1" />
				<circle cx="6.3" cy="14.5" r="1" />
				<circle cx="6.3" cy="9.5" r="1" />
				<circle cx="8.5" cy="6.3" r="1" />
			</svg>
			<span>Infrastructure powered by Scaleway (Paris, FR)</span>
		</div>
	</div>

	<!-- Right panel: auth -->
	<div class="flex w-full lg:w-1/2 items-center justify-center p-8 pb-24 bg-gray-50">
		<div class="w-full max-w-sm">
			<!-- Mobile logo -->
			<div class="mb-8 lg:hidden text-center">
				<div class="inline-flex items-center gap-2">
					<span class="text-xl font-bold text-gray-900">Eurobase</span>
				</div>
				<p class="mt-1 text-sm text-gray-500">EU-Sovereign Backend-as-a-Service</p>
			</div>

			<div class="rounded-xl border border-gray-200 bg-white p-8 shadow-sm">
				<h2 class="text-xl font-semibold text-gray-900">
					{isForgotPassword ? 'Reset your password' : isSignUp ? 'Create your account' : 'Sign in to your account'}
				</h2>
				<p class="mt-1 text-sm text-gray-500">
					{isForgotPassword ? 'Enter your email to receive a reset link' : isSignUp ? 'Get started with Eurobase' : 'Access your Eurobase console'}
				</p>

				{#if waitlisted}
					<div class="mt-4 rounded-lg bg-eurobase-50 border border-eurobase-200 p-4 text-sm text-eurobase-800">
						<div class="flex items-center gap-2 font-medium">
							<svg class="h-5 w-5 text-eurobase-600 shrink-0" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
								<path stroke-linecap="round" stroke-linejoin="round" d="M12 6v6h4.5m4.5 0a9 9 0 1 1-18 0 9 9 0 0 1 18 0Z" />
							</svg>
							You're on the waitlist
						</div>
						<p class="mt-2 text-eurobase-700">Eurobase is currently in closed beta. We've noted your interest and will notify you at <strong>{email}</strong> when your spot opens up.</p>
						<button onclick={() => { waitlisted = false; isSignUp = false; email = ''; password = ''; confirmPassword = ''; }} class="mt-3 text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer underline">Already have an account? Sign in</button>
					</div>
				{:else if error}
					<div class="mt-4 flex items-start gap-2.5 rounded-lg bg-red-50 border border-red-200 p-3">
						<svg class="h-4 w-4 mt-0.5 shrink-0 text-red-500" fill="none" viewBox="0 0 24 24" stroke-width="2" stroke="currentColor">
							<path stroke-linecap="round" stroke-linejoin="round" d="M12 9v3.75m9-.75a9 9 0 1 1-18 0 9 9 0 0 1 18 0Zm-9 3.75h.008v.008H12v-.008Z" />
						</svg>
						<p class="text-sm text-red-700">{error}</p>
					</div>
				{/if}

				{#if stepUp}
					<!-- MFA step-up (#621): password accepted, confirm with a passkey. -->
					<div class="mt-6 space-y-4">
						<div class="rounded-lg bg-eurobase-50 border border-eurobase-200 p-4 text-sm text-eurobase-800">
							<p class="font-medium">Confirm it's you</p>
							<p class="mt-1 text-eurobase-700">Multi-factor authentication is on for <strong>{email}</strong>. Use one of your passkeys to finish signing in. If no prompt appeared, click <strong>Use passkey</strong>.</p>
						</div>
						<button
							type="button"
							onclick={handleStepUp}
							disabled={passkeyBusy}
							class="w-full inline-flex items-center justify-center gap-2 rounded-lg bg-eurobase-600 px-4 py-2.5 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
						>
							<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.75" stroke="currentColor">
								<path stroke-linecap="round" stroke-linejoin="round" d="M15.75 5.25a3 3 0 0 1 3 3m3 0a6 6 0 0 1-7.029 5.912c-.563-.097-1.159.026-1.563.43L10.5 17.25H8.25v2.25H6v2.25H2.25v-2.818c0-.597.237-1.17.659-1.591l6.499-6.499c.404-.404.527-1 .43-1.563A6 6 0 1 1 21.75 8.25Z" />
							</svg>
							{passkeyBusy ? 'Waiting for your passkey…' : 'Use passkey'}
						</button>
						<p class="text-center text-xs text-gray-500">
							Lost access to all your passkeys?
							<button type="button" onclick={() => { stepUp = null; isForgotPassword = true; error = ''; }} class="text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Reset your password</button>
							— this removes your passkeys.
						</p>
						<div class="text-center">
							<button type="button" onclick={() => { stepUp = null; password = ''; error = ''; }} class="text-xs text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Back to sign in</button>
						</div>
					</div>
				{:else if ssoMode}
					<!-- Team-tier SSO flow: email-only form; backend
					     resolves the org and returns the IdP URL. -->
					<form onsubmit={handleSSOSubmit} class="mt-6 space-y-4">
						{#if ssoRequired}
							<div class="rounded-md border border-amber-200 bg-amber-50 p-3 text-sm text-amber-900">
								The page you opened belongs to an organization that requires single sign-on.
								Sign in with your organization's SSO to continue — a password sign-in doesn't
								give access to it.
							</div>
						{/if}
						<div>
							<label for="sso-email" class="block text-sm font-medium text-gray-700">Work email</label>
							<input
								id="sso-email"
								type="email"
								bind:value={email}
								required
								placeholder="you@company.eu"
								class="mt-1 block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 text-sm text-gray-900 shadow-sm placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
							/>
							<p class="mt-1 text-xs text-gray-400">We'll redirect you to your organization's identity provider. SSO requires a Team-tier organization to have invited you.</p>
						</div>
						<button
							type="submit"
							disabled={ssoSubmitting}
							class="w-full rounded-lg bg-eurobase-600 px-4 py-2.5 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
						>
							{ssoSubmitting ? 'Redirecting…' : 'Continue with SSO'}
						</button>
						{#if ssoRequired && passkeysSupported()}
							<button
								type="button"
								onclick={handlePasskeySignIn}
								disabled={passkeyBusy}
								class="w-full rounded-lg border border-gray-300 bg-white px-4 py-2.5 text-sm font-medium text-gray-700 hover:bg-gray-50 transition-colors cursor-pointer disabled:opacity-50"
							>
								{passkeyBusy ? 'Waiting for passkey…' : 'Platform administrator? Sign in with your passkey'}
							</button>
						{/if}
						<div class="text-center">
							<button type="button" onclick={() => { ssoMode = false; error = ''; }} class="text-xs text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Back to password sign-in</button>
						</div>
					</form>
				{:else if isForgotPassword && forgotPasswordSent}
					<div class="mt-4 rounded-lg bg-emerald-50 border border-emerald-200 p-4 text-sm text-emerald-700">
						<p class="font-medium">Check your inbox</p>
						<p class="mt-1">If an account exists for <strong>{email}</strong>, we've sent a password reset link. If you haven't confirmed your email yet, we've sent the confirmation link instead.</p>
						<p class="mt-2 text-xs">Not there? Also check your spam folder.</p>
					</div>
					<div class="mt-4 text-center">
						<button onclick={() => { isForgotPassword = false; forgotPasswordSent = false; error = ''; }} class="text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Back to sign in</button>
					</div>
				{:else if verificationSent}
					<div class="mt-4 rounded-lg bg-emerald-50 border border-emerald-200 p-4 text-sm text-emerald-700">
						<p class="font-medium">Confirm your email</p>
						<p class="mt-1">We've sent a verification link to <strong>{email}</strong>. Click it to activate your account, then sign in.</p>
						<p class="mt-2 text-xs">Not there? Also check your spam folder.</p>
					</div>
					<div class="mt-4 text-center text-sm text-gray-500">
						Didn't get it?
						<button onclick={handleResend} disabled={resending || resent} class="text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed">
							{resent ? 'Sent — check your inbox' : resending ? 'Sending…' : 'Resend link'}
						</button>
					</div>
					<div class="mt-2 text-center">
						<button onclick={() => { verificationSent = false; isSignUp = false; resent = false; password = ''; confirmPassword = ''; }} class="text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Back to sign in</button>
					</div>
				{:else if needsVerification}
					<div class="mt-4 rounded-lg bg-amber-50 border border-amber-200 p-4 text-sm text-amber-800">
						<p class="font-medium">Email not verified</p>
						<p class="mt-1">Your email <strong>{email}</strong> hasn't been confirmed yet. Please click the verification link we sent you before signing in.</p>
						<p class="mt-2 text-xs">Not there? Also check your spam folder.</p>
					</div>
					<div class="mt-4 text-center text-sm text-gray-500">
						Need a new link?
						<button onclick={handleResend} disabled={resending || resent} class="text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed">
							{resent ? 'Sent — check your inbox' : resending ? 'Sending…' : 'Resend verification email'}
						</button>
					</div>
					<div class="mt-2 text-center">
						<button onclick={() => { needsVerification = false; resent = false; }} class="text-sm text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Back to sign in</button>
					</div>
				{:else}
					<form onsubmit={handleSubmit} class="mt-6 space-y-4">
						{#if ssoRequired && !isSignUp && !isForgotPassword}
							<div class="rounded-md border border-gray-200 bg-gray-50 p-3 text-xs text-gray-600">
								The page you opened needs your organization's SSO. Signing in with your password takes you to your projects instead; platform administrators can open it with a passkey.
							</div>
						{/if}
						<div>
							<label for="email" class="block text-sm font-medium text-gray-700">Email address</label>
							<input
								id="email"
								type="email"
								autocomplete="username"
								bind:value={email}
								required
								placeholder="you@company.eu"
								class="mt-1 block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 text-sm text-gray-900 shadow-sm placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
							/>
						</div>

						{#if !isForgotPassword}
							<div>
								<label for="password" class="block text-sm font-medium text-gray-700">Password</label>
								<div class="relative mt-1">
									<input
										id="password"
										type={showPassword ? 'text' : 'password'}
										autocomplete={isSignUp ? 'new-password' : 'current-password'}
										bind:value={password}
										required
										minlength={isSignUp ? PASSWORD_MIN_LENGTH : 8}
										placeholder={isSignUp ? `At least ${PASSWORD_MIN_LENGTH} characters` : ''}
										class="block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 pr-10 text-sm text-gray-900 shadow-sm placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									/>
									<button
										type="button"
										onclick={() => showPassword = !showPassword}
										class="absolute inset-y-0 right-0 flex items-center pr-3 text-gray-400 hover:text-gray-600 cursor-pointer"
										tabindex="-1"
									>
										{#if showPassword}
											<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M3.98 8.223A10.477 10.477 0 0 0 1.934 12C3.226 16.338 7.244 19.5 12 19.5c.993 0 1.953-.138 2.863-.395M6.228 6.228A10.451 10.451 0 0 1 12 4.5c4.756 0 8.773 3.162 10.065 7.498a10.522 10.522 0 0 1-4.293 5.774M6.228 6.228 3 3m3.228 3.228 3.65 3.65m7.894 7.894L21 21m-3.228-3.228-3.65-3.65m0 0a3 3 0 1 0-4.243-4.243m4.242 4.242L9.88 9.88" /></svg>
										{:else}
											<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" d="M2.036 12.322a1.012 1.012 0 0 1 0-.639C3.423 7.51 7.36 4.5 12 4.5c4.638 0 8.573 3.007 9.963 7.178.07.207.07.431 0 .639C20.577 16.49 16.64 19.5 12 19.5c-4.638 0-8.573-3.007-9.963-7.178Z" /><path stroke-linecap="round" stroke-linejoin="round" d="M15 12a3 3 0 1 1-6 0 3 3 0 0 1 6 0Z" /></svg>
										{/if}
									</button>
								</div>
								{#if isSignUp}
									<p class="mt-1.5 text-xs {passwordTooShort ? 'text-red-600' : 'text-gray-400'}">
										Use at least {PASSWORD_MIN_LENGTH} characters. Avoid common passwords and anything based on your email — a passphrase of a few random words works well.
									</p>
								{/if}
							</div>
							{#if isSignUp}
								<div>
									<label for="confirm-password" class="block text-sm font-medium text-gray-700">Confirm Password</label>
									<input
										id="confirm-password"
										type={showPassword ? 'text' : 'password'}
										autocomplete="new-password"
										bind:value={confirmPassword}
										required
										minlength={PASSWORD_MIN_LENGTH}
										placeholder="Repeat your password"
										class="mt-1 block w-full rounded-lg border border-gray-300 px-3.5 py-2.5 text-sm text-gray-900 shadow-sm placeholder:text-gray-400 focus:border-eurobase-500 focus:ring-2 focus:ring-eurobase-500/20 focus:outline-none transition-colors"
									/>
								</div>

								<!--
									Click-through acceptance for Terms + DPA (public-beta launch,
									Phase A). Backend rejects the signup with 400 if either is
									missing from the `accepted_documents` array — the form-level
									guard in handleSubmit is the client-side mirror of that check.
								-->
								<div class="space-y-2 rounded-lg bg-gray-50 border border-gray-200 px-3.5 py-3">
									<label class="flex items-start gap-2 text-xs text-gray-700 cursor-pointer">
										<input
											type="checkbox"
											bind:checked={acceptedTerms}
											required
											class="mt-0.5 h-4 w-4 rounded border-gray-300 text-eurobase-600 focus:ring-eurobase-500"
										/>
										<span>
											I accept the
											<a href="/legal/terms" target="_blank" rel="noopener noreferrer" class="text-eurobase-600 hover:text-eurobase-700 underline">Terms of Service</a>
											(v{TERMS_VERSION}).
										</span>
									</label>
									<label class="flex items-start gap-2 text-xs text-gray-700 cursor-pointer">
										<input
											type="checkbox"
											bind:checked={acceptedDPA}
											required
											class="mt-0.5 h-4 w-4 rounded border-gray-300 text-eurobase-600 focus:ring-eurobase-500"
										/>
										<span>
											I accept the
											<a href="/legal/dpa" target="_blank" rel="noopener noreferrer" class="text-eurobase-600 hover:text-eurobase-700 underline">Data Processing Agreement</a>
											(v{DPA_VERSION}) and have read the
											<a href="/legal/privacy" target="_blank" rel="noopener noreferrer" class="text-eurobase-600 hover:text-eurobase-700 underline">Privacy Policy</a>.
										</span>
									</label>
								</div>
								{#if challengeRequired}
									<SignupChallenge bind:this={challengeWidget} bind:payload={challengePayload} />
								{/if}
							{/if}
						{/if}

						{#if !isSignUp && !isForgotPassword}
							<div class="text-right">
								<button type="button" onclick={() => { isForgotPassword = true; error = ''; }} class="text-xs text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Forgot password?</button>
							</div>
						{/if}

						<button
							type="submit"
							disabled={submitting}
							class="w-full rounded-lg bg-eurobase-600 px-4 py-2.5 text-sm font-semibold text-white shadow-sm hover:bg-eurobase-700 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
						>
							{#if submitting}
								{isForgotPassword ? 'Sending...' : isSignUp ? 'Creating account...' : 'Signing in...'}
							{:else}
								{isForgotPassword ? 'Send Reset Link' : isSignUp ? 'Create Account' : 'Sign In'}
							{/if}
						</button>
					</form>

					{#if !isForgotPassword && oauthProviders.length > 0}
						<!-- Developer-account OAuth (GitHub #1135 / Google #1136).
						     Plain links — the gateway runs the redirect round-trip
						     and lands back on /login with the session in the URL
						     fragment. Shown on both sign-in and sign-up. -->
						<div class="mt-4 flex items-center gap-3">
							<div class="h-px flex-1 bg-gray-200"></div>
							<span class="text-xs text-gray-400 uppercase tracking-wide">or</span>
							<div class="h-px flex-1 bg-gray-200"></div>
						</div>
						{#if oauthProviders.includes('github')}
							<a
								href={api.oauthStartURL('github')}
								class="mt-4 w-full inline-flex items-center justify-center gap-2 rounded-lg border border-gray-300 bg-white px-4 py-2.5 text-sm font-semibold text-gray-700 shadow-sm hover:bg-gray-50 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors"
							>
								<svg class="h-4 w-4" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M12 .5C5.73.5.75 5.48.75 11.75c0 4.96 3.22 9.17 7.69 10.65.56.1.77-.24.77-.54 0-.27-.01-1-.02-1.95-3.13.68-3.79-1.51-3.79-1.51-.51-1.3-1.25-1.65-1.25-1.65-1.02-.7.08-.68.08-.68 1.13.08 1.72 1.16 1.72 1.16 1 .17 2.62 1.22 3.26.93.1-.72.39-1.22.71-1.5-2.5-.28-5.13-1.25-5.13-5.56 0-1.23.44-2.23 1.16-3.02-.12-.28-.5-1.42.11-2.96 0 0 .95-.3 3.1 1.15a10.8 10.8 0 0 1 5.65 0c2.15-1.45 3.1-1.15 3.1-1.15.61 1.54.23 2.68.11 2.96.72.79 1.16 1.79 1.16 3.02 0 4.32-2.63 5.27-5.14 5.55.4.35.76 1.03.76 2.08 0 1.5-.01 2.71-.01 3.08 0 .3.2.65.78.54a10.7 10.7 0 0 0 7.68-10.65C23.25 5.48 18.27.5 12 .5Z"/></svg>
								Continue with GitHub
							</a>
						{/if}
						{#if oauthProviders.includes('google')}
							<a
								href={api.oauthStartURL('google')}
								class="mt-3 w-full inline-flex items-center justify-center gap-2 rounded-lg border border-gray-300 bg-white px-4 py-2.5 text-sm font-semibold text-gray-700 shadow-sm hover:bg-gray-50 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors"
							>
								<svg class="h-4 w-4" viewBox="0 0 24 24" aria-hidden="true"><path fill="#4285F4" d="M23.52 12.27c0-.79-.07-1.54-.2-2.27H12v4.51h6.47a5.53 5.53 0 0 1-2.4 3.63v3h3.88c2.27-2.09 3.57-5.17 3.57-8.87Z"/><path fill="#34A853" d="M12 24c3.24 0 5.96-1.08 7.95-2.91l-3.88-3c-1.08.72-2.45 1.16-4.07 1.16-3.13 0-5.78-2.11-6.73-4.96H1.28v3.09A12 12 0 0 0 12 24Z"/><path fill="#FBBC05" d="M5.27 14.29A7.2 7.2 0 0 1 4.89 12c0-.8.14-1.57.38-2.29V6.62H1.28A12 12 0 0 0 0 12c0 1.94.46 3.77 1.28 5.38l3.99-3.09Z"/><path fill="#EA4335" d="M12 4.75c1.77 0 3.35.61 4.6 1.8l3.44-3.44C17.95 1.19 15.24 0 12 0A12 12 0 0 0 1.28 6.62l3.99 3.09C6.22 6.86 8.87 4.75 12 4.75Z"/></svg>
								Continue with Google
							</a>
						{/if}
					{/if}

					{#if !isSignUp && !isForgotPassword}
						<!-- Team-tier SSO entry-point. Renders under the
						     password form so password sign-in stays the
						     primary path; the "with SSO" button expands
						     the two-step email→IdP flow above. -->
						{#if oauthProviders.length === 0}
							<div class="mt-4 flex items-center gap-3">
								<div class="h-px flex-1 bg-gray-200"></div>
								<span class="text-xs text-gray-400 uppercase tracking-wide">or</span>
								<div class="h-px flex-1 bg-gray-200"></div>
							</div>
						{/if}
						{#if passkeyAvailable}
							<!-- Passkey sign-in (#621) — no email needed; the
							     browser lists the passkeys it holds. -->
							<button
								type="button"
								onclick={handlePasskeySignIn}
								disabled={passkeyBusy}
								class="mt-4 w-full inline-flex items-center justify-center gap-2 rounded-lg border border-gray-300 bg-white px-4 py-2.5 text-sm font-semibold text-gray-700 shadow-sm hover:bg-gray-50 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
							>
								<svg class="h-4 w-4 text-gray-500" fill="none" viewBox="0 0 24 24" stroke-width="1.75" stroke="currentColor">
									<path stroke-linecap="round" stroke-linejoin="round" d="M15.75 5.25a3 3 0 0 1 3 3m3 0a6 6 0 0 1-7.029 5.912c-.563-.097-1.159.026-1.563.43L10.5 17.25H8.25v2.25H6v2.25H2.25v-2.818c0-.597.237-1.17.659-1.591l6.499-6.499c.404-.404.527-1 .43-1.563A6 6 0 1 1 21.75 8.25Z" />
								</svg>
								{passkeyBusy ? 'Waiting for your passkey…' : 'Sign in with a passkey'}
							</button>
						{/if}
						<button
							type="button"
							onclick={() => { ssoMode = true; error = ''; }}
							class="mt-4 w-full inline-flex items-center justify-center gap-2 rounded-lg border border-gray-300 bg-white px-4 py-2.5 text-sm font-semibold text-gray-700 shadow-sm hover:bg-gray-50 focus:outline-none focus:ring-2 focus:ring-eurobase-600 focus:ring-offset-2 transition-colors cursor-pointer"
						>
							<svg class="h-4 w-4 text-gray-500" fill="none" viewBox="0 0 24 24" stroke-width="1.75" stroke="currentColor">
								<path stroke-linecap="round" stroke-linejoin="round" d="M16.5 10.5V6.75a4.5 4.5 0 1 0-9 0v3.75m-.75 11.25h10.5a2.25 2.25 0 0 0 2.25-2.25v-6.75a2.25 2.25 0 0 0-2.25-2.25H6.75a2.25 2.25 0 0 0-2.25 2.25v6.75a2.25 2.25 0 0 0 2.25 2.25Z" />
							</svg>
							Sign in with SSO
						</button>
						<p class="mt-2 text-center text-[11px] text-gray-400">
							SSO is available on <a href="/pricing" class="text-eurobase-600 hover:text-eurobase-700 underline">Team-tier plans</a>. Ask your admin to invite you.
						</p>
					{/if}

					<div class="mt-4 text-center text-sm text-gray-500">
						{#if isForgotPassword}
							<button onclick={() => { isForgotPassword = false; error = ''; }} class="text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Back to sign in</button>
						{:else if isSignUp}
							Already have an account?
							<button onclick={() => { isSignUp = false; error = ''; confirmPassword = ''; }} class="text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Sign in</button>
						{:else}
							Don't have an account?
							<button onclick={() => { isSignUp = true; error = ''; }} class="text-eurobase-600 hover:text-eurobase-700 font-medium cursor-pointer">Sign up</button>
						{/if}
					</div>
				{/if}
			</div>

			<div class="mt-6 flex justify-center flex-wrap gap-x-3 gap-y-1 text-xs">
				<a href="/docs" class="text-gray-500 hover:text-gray-900">Docs</a>
				<span class="text-gray-300">·</span>
				<a href="/pricing" class="text-gray-500 hover:text-gray-900">Pricing</a>
				<span class="text-gray-300">·</span>
				<a href="https://eurobase.app/sovereignty-check" class="text-gray-500 hover:text-gray-900">Check your stack for CLOUD Act exposure</a>
			</div>

			<p class="mt-4 text-center text-xs text-gray-400">
				All data stored exclusively in EU datacenters under EU law.
				<br />
				No US CLOUD Act exposure. GDPR compliant by design.
			</p>

			{#if env.PUBLIC_DISCORD_URL}
				<div class="mt-6 border-t border-gray-200 pt-6 text-center">
					<a
						href={env.PUBLIC_DISCORD_URL}
						target="_blank"
						rel="noopener noreferrer"
						aria-describedby="discord-disclosure"
						class="inline-flex items-center gap-2 text-sm font-medium text-eurobase-600 hover:text-eurobase-700"
					>
						<DiscordIcon />
						Join our Discord community
					</a>
					<p id="discord-disclosure" class="mt-2 text-xs text-gray-400">
						{DISCORD_DISCLOSURE}
					</p>
				</div>
			{/if}
		</div>
	</div>
</div>

<ContactWidget />
