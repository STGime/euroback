<script lang="ts">
	// Paid upgrade of a Free or Pro project to Pro+ (a database of its
	// own, #685): the offer with price, credit and the upgrade's checks,
	// the payment, then the move's progress. The owner only: the API
	// answers 404 for anyone else, and this card then stays hidden.
	import { goto } from '$app/navigation';
	import { onDestroy, onMount } from 'svelte';
	import { api, APIError, type UpgradeFinding, type UpgradeQuote, type UpgradeStatus } from '$lib/api.js';
	import { dedicatedPlanSummary, PRO_PLUS_PRICE_LABEL } from '$lib/plans';

	let {
		projectId,
		plan,
		offer,
		autoQuote = false,
		onMoved
	}: {
		projectId: string;
		plan: string;
		/** The billing config says this account may start an upgrade. */
		offer: boolean;
		/** Back from the billing-profile form: show the price right away. */
		autoQuote?: boolean;
		/** The move finished: the page reloads the project and plan. */
		onMoved?: () => void;
	} = $props();

	let status = $state<UpgradeStatus | null>(null);
	let quote = $state<UpgradeQuote | null>(null);
	let quoteLoading = $state(false);
	let paying = $state(false);
	let error: string | null = $state(null);
	let timer: ReturnType<typeof setTimeout> | null = null;
	let destroyed = false;
	let resuming = $state(false);

	// 'moved_back' and 'refunded' end the run (see the status endpoint).
	const RUNNING = ['awaiting_payment', 'starting', 'moving', 'finishing', 'refunding', 'moving_back'];

	let running = $derived(status !== null && RUNNING.includes(status.phase));
	// status null: not loaded yet, or not the owner (the API answers 404).
	let canOffer = $derived(status !== null && offer && (plan === 'free' || plan === 'pro') && !running);

	function eur(cents: number): string {
		const whole = cents % 100 === 0;
		return '€' + (cents / 100).toLocaleString('en-GB', { minimumFractionDigits: whole ? 0 : 2, maximumFractionDigits: 2 });
	}

	async function loadStatus(): Promise<void> {
		const prev = status?.phase;
		try {
			status = await api.getUpgradeStatus(projectId);
			// The plan changed: the page reloads the project.
			if (prev && prev !== status.phase && (status.phase === 'done' || status.phase === 'moved_back')) onMoved?.();
			if (prev !== status.phase && RUNNING.includes(status.phase)) error = null;
		} catch (err) {
			// Not the owner (404), billing off (503), no access (403): no
			// card. Anything else (a blip, the gateway restarting): keep the
			// last status and try again.
			const gone = err instanceof APIError && [403, 404, 503].includes(err.status);
			if (gone || status === null) status = null;
		}
		if (timer) clearTimeout(timer);
		timer = null;
		if (!destroyed && status && RUNNING.includes(status.phase)) {
			timer = setTimeout(loadStatus, 10_000);
		}
	}

	async function loadQuote(): Promise<void> {
		quoteLoading = true;
		error = null;
		try {
			quote = await api.getUpgradeQuote(projectId);
		} catch (err) {
			error = err instanceof Error ? err.message : String(err);
		} finally {
			quoteLoading = false;
		}
	}

	async function pay(): Promise<void> {
		if (paying || !quote) return;
		paying = true;
		error = null;
		const back = `/p/${projectId}/billing?upgrade=pro_plus`;
		try {
			const profile = await api.getBillingProfile();
			if (!profile) {
				await goto('/billing/profile?next=' + encodeURIComponent(back));
				return;
			}
			const res = await api.startUpgradeCheckout(projectId);
			// Same window: Mollie returns to …/billing?status=upgrade.
			window.location.href = res.checkout_url;
		} catch (err) {
			if (err instanceof APIError && err.code === 'billing_profile_required') {
				await goto('/billing/profile?next=' + encodeURIComponent(back));
				return;
			}
			if (err instanceof APIError && err.code === 'upgrade_checkout_in_flight') {
				error = 'A payment for this upgrade is already open. Finish it in the other tab, or wait a minute and reload this page.';
				void loadStatus();
			} else {
				error = err instanceof Error ? err.message : String(err);
			}
			paying = false;
		}
	}

	// Checks whose text is about our side rather than the project's
	// content: said in plain words, or "contact us".
	function findingText(f: UpgradeFinding): string {
		switch (f.code) {
			case 'past_due':
				return 'A payment for this project is overdue. Settle it first (Pay now, above).';
			case 'cancel_pending':
				return 'Your Pro subscription is set to end. Upgrading needs a running Pro subscription.';
			case 'export_running':
				return 'A data export of this project is running. Try again once it has finished.';
			case 'upgrade_running':
				return 'The project is already being upgraded.';
			case 'maintenance':
				return 'The project is in maintenance right now. Try again in a few minutes.';
			case 'status':
			case 'billing_suspended':
				return 'The project is suspended, so it can’t be moved.';
			case 'size':
			case 'foreign_table':
			case 'dependency':
			case 'policy_role':
			case 'function_role':
			case 'system_column':
			case 'system_trigger':
			case 'system_policy':
			case 'extension':
			case 'large_object':
			case 'body_reference':
			case 'owner_rights':
				return f.detail;
			default:
				return `This project needs a look from us before it can move. Please write to contact@eurobase.app (reference: ${f.code}).`;
		}
	}

	let blocking = $derived((quote?.findings ?? []).filter((f) => f.blocking));
	let notes = $derived((quote?.findings ?? []).filter((f) => !f.blocking));

	onMount(async () => {
		await loadStatus();
		if (autoQuote && canOffer) await loadQuote();
	});
	onDestroy(() => {
		destroyed = true;
		if (timer) clearTimeout(timer);
	});

	// Back to an open payment page (e.g. after closing Mollie's tab): the
	// backend hands the same checkout back.
	async function resumePayment(): Promise<void> {
		if (resuming) return;
		resuming = true;
		error = null;
		try {
			const res = await api.startUpgradeCheckout(projectId);
			window.location.href = res.checkout_url;
		} catch (err) {
			if (err instanceof APIError && err.code === 'upgrade_checkout_in_flight') {
				error = 'The payment page can’t be opened again: the payment is being processed or was cancelled. This card updates in a moment.';
				void loadStatus();
			} else {
				error = err instanceof Error ? err.message : String(err);
			}
			resuming = false;
		}
	}
</script>

{#if status && status.phase !== 'none'}
	{@const phase = status.phase}
	<div
		class="mb-6 rounded-lg border p-6 {phase === 'done'
			? 'border-green-200 bg-green-50'
			: phase === 'refunded' || phase === 'refunding' || phase === 'payment_failed'
				? 'border-amber-200 bg-amber-50'
				: 'border-blue-200 bg-blue-50'}"
	>
		<p class="text-xs uppercase tracking-wider text-gray-500">Move to Pro+</p>
		<div role="status" aria-live="polite">
		{#if phase === 'awaiting_payment'}
			<p class="mt-1 font-medium text-gray-900">Waiting for the payment to be confirmed…</p>
			<p class="mt-1 text-sm text-gray-700">
				This usually takes under a minute after you pay. If you closed the payment page, you can go back to it; otherwise it expires after a while and nothing is charged.
			</p>
			<button
				type="button"
				onclick={resumePayment}
				disabled={resuming}
				class="mt-2 rounded-md border border-blue-300 bg-white px-3 py-1.5 text-sm font-medium text-blue-700 hover:bg-blue-50 disabled:opacity-50"
			>
				{resuming ? 'Redirecting…' : 'Continue to the payment page'}
			</button>
		{:else if phase === 'starting' || phase === 'moving'}
			<p class="mt-1 font-medium text-gray-900">
				{#if status.step === 'copying'}
					Copying your data to its new database…
				{:else if status.step === 'switching'}
					Switching the project over…
				{:else if status.step === 'preparing' || phase === 'starting'}
					Payment received. Preparing the new database…
				{:else}
					Moving your project…
				{/if}
			</p>
			<p class="mt-1 text-sm text-gray-700">
				Setting up the database takes about 10 minutes. While the data is copied, usually a few minutes, the project pauses: its API answers 503
				(“maintenance”), the console can read but not change it, function calls fail with an error worth retrying, and cron runs in that window are skipped.
				We email you when it’s done.
			</p>
		{:else if phase === 'finishing'}
			<p class="mt-1 font-medium text-gray-900">Moved. Switching your subscription to Pro+…</p>
			<p class="mt-1 text-sm text-gray-700">The project already runs on its own database.</p>
		{:else if phase === 'done'}
			<p class="mt-1 font-medium text-green-900">The project runs on its own database with Pro+.</p>
		{:else if phase === 'refunding' || phase === 'refunded'}
			<p class="mt-1 font-medium text-gray-900">
				The project couldn’t be moved this time{status.amount_cents ? `; your payment of ${eur(status.amount_cents)} ${phase === 'refunded' ? 'has been' : 'is being'} refunded` : ''}.
			</p>
			<p class="mt-1 text-sm text-gray-700">Nothing about your project has changed. We’ve emailed you the details.</p>
		{:else if phase === 'moving_back'}
			<p class="mt-1 font-medium text-gray-900">Moving the project back to its previous plan, as agreed…</p>
			<p class="mt-1 text-sm text-gray-700">The project pauses for a few minutes while it switches back.</p>
		{:else if phase === 'moved_back'}
			<p class="mt-1 font-medium text-gray-900">
				The project is back on its previous plan{status.amount_cents ? `, and your payment of ${eur(status.amount_cents)} has been refunded` : ''}.
			</p>
		{:else if phase === 'payment_failed'}
			<p class="mt-1 font-medium text-gray-900">The payment didn’t go through, so nothing was charged and nothing changed.</p>
		{/if}
		</div>
		{#if error && !canOffer}
			<p class="mt-2 text-sm text-red-700">{error}</p>
		{/if}
	</div>
{/if}

{#if canOffer}
	<div class="mb-6 rounded-lg border border-gray-200 bg-white p-6">
		<p class="text-xs uppercase tracking-wider text-gray-500">Upgrade</p>
		<p class="mt-1 text-lg font-semibold text-gray-900">Pro+ — a database of its own ({PRO_PLUS_PRICE_LABEL})</p>
		<p class="mt-2 text-sm text-gray-600">{dedicatedPlanSummary('pro_plus')}</p>
		<p class="mt-1 text-sm text-gray-600">
			Your project moves as it is: same URL, keys, users, files and functions. Nothing changes in your code.
		</p>

		{#if !quote}
			<button
				type="button"
				onclick={loadQuote}
				disabled={quoteLoading}
				class="mt-4 rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white hover:bg-blue-700 disabled:opacity-50"
			>
				{quoteLoading ? 'Checking the project…' : 'See the price for this project'}
			</button>
		{:else}
			<dl class="mt-4 max-w-md space-y-1 text-sm">
				<div class="flex justify-between"><dt class="text-gray-600">Pro+, first month</dt><dd class="text-gray-900">{eur(quote.price_cents)}</dd></div>
				{#if quote.credit_cents > 0}
					<div class="flex justify-between">
						<dt class="text-gray-600">Credit for {quote.credit_days} unused {quote.credit_days === 1 ? 'day' : 'days'} of Pro</dt>
						<dd class="text-gray-900">−{eur(quote.credit_cents)}</dd>
					</div>
				{/if}
				<div class="flex justify-between border-t border-gray-200 pt-1 font-medium">
					<dt class="text-gray-900">You pay today</dt><dd class="text-gray-900">{eur(quote.amount_cents)}</dd>
				</div>
			</dl>
			<p class="mt-2 text-sm text-gray-600">
				Then {eur(quote.price_cents)} a month, starting a month after this payment.
				{#if plan === 'pro'}Your Pro subscription ends with the move; you’re not charged for Pro again.{/if}
			</p>

			{#if quote.reason}
				<p class="mt-3 text-sm font-medium text-amber-800">{quote.reason.charAt(0).toUpperCase() + quote.reason.slice(1)}.</p>
			{/if}
			{#if blocking.length > 0}
				<div class="mt-3 rounded-md border border-amber-200 bg-amber-50 p-3 text-sm text-amber-900">
					<p class="font-medium">The project can’t move yet:</p>
					<ul class="mt-1 list-disc pl-5">
						{#each blocking as f (f.code + f.detail)}<li>{findingText(f)}</li>{/each}
					</ul>
				</div>
			{/if}
			{#if notes.length > 0}
				<details class="mt-3 text-sm text-gray-700">
					<summary class="cursor-pointer">Notes about this move ({notes.length})</summary>
					<ul class="mt-1 list-disc pl-5">
						{#each notes as f (f.code + f.detail)}<li>{findingText(f)}</li>{/each}
					</ul>
				</details>
			{/if}

			{#if quote.can_upgrade}
				<p class="mt-3 text-sm text-gray-600">
					The move starts right after the payment. While the data is copied, usually a few minutes, the project pauses (its API answers 503 “maintenance”).
					If the move can’t be completed, nothing changes and the payment is refunded in full.
				</p>
				<button
					type="button"
					onclick={pay}
					disabled={paying}
					class="mt-3 rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white hover:bg-blue-700 disabled:opacity-50"
				>
					{paying ? 'Redirecting…' : `Pay ${eur(quote.amount_cents)} and move to Pro+`}
				</button>
			{/if}
		{/if}
		{#if error}
			<p class="mt-2 text-sm text-red-700">{error}</p>
		{/if}
	</div>
{/if}
