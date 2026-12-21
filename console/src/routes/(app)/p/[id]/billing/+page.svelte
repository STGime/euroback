<script lang="ts">
	// Per-project billing: current plan, upgrade CTA, cancel
	// button, invoices scoped to this project. Deep-linked from
	// LegacyProModal.svelte via `?plan=pro` (grepped — no other
	// producer today).
	import { goto } from '$app/navigation';
	import { isDedicatedPlan, isTeamTier, isCheckoutPlan, dedicatedCheckoutOpen, dedicatedPlanSummary, planLabel, PRO_PLUS_PRICE_LABEL } from '$lib/plans';
	import { TEAM_PRICE_LABEL } from '$lib/teamOffer.js';
	import { page } from '$app/stores';
	import { api, APIError, type BillingConfig, type Invoice, type PaymentMethod, type Project, type ProjectSubscription } from '$lib/api.js';
	import { onMount } from 'svelte';
	import CancelSubscriptionModal from '$lib/CancelSubscriptionModal.svelte';
	import BillingTestModeBanner from '$lib/BillingTestModeBanner.svelte';
	import ProPlusUpgradeCard from '$lib/ProPlusUpgradeCard.svelte';

	let projectId = $derived($page.params.id as string);

	let project = $state<Project | null>(null);
	let subscription = $state<ProjectSubscription | null>(null);
	let paymentMethod = $state<PaymentMethod | null>(null);
	let pmInFlight = $state(false);
	let pmError: string | null = $state(null);
	let payNowInFlight = $state(false);
	let payNowError: string | null = $state(null);
	let invoices: Invoice[] = $state([]);
	let loading = $state(true);
	let error: string | null = $state(null);

	// Cancel modal state
	let cancelModalOpen = $state(false);
	let cancelSuccess: string | null = $state(null);

	// Checkout state — while a redirect is in flight the button
	// should be disabled so a double-click doesn't hit the API
	// twice (idempotency in the service catches this, but a
	// disabled button is a cleaner UX signal).
	let checkoutInFlight = $state(false);
	let checkoutError: string | null = $state(null);

	// Billing config probe. Two roles:
	//   1. `mode === 'test'` skips auto-start on ?plan=pro so the
	//      user has to click Upgrade *after* seeing the yellow
	//      BillingTestModeBanner. Without this, the LegacyProModal
	//      goto to `?plan=pro` would redirect to Mollie before the
	//      banner's own fetch completes (PR #398 review).
	//   2. `billingConfig === null` (probe unresolved OR failed)
	//      disables the Upgrade CTA — an unknown mode is exactly
	//      when we least want a one-click path to a payment page.
	// $state<T | null>(null) form, not `: T | null = $state(null)`:
	// the annotation-on-variable form makes Svelte's language
	// service infer `never` after `!== null` narrowing, silently
	// disabling type-check on the property access below.
	let billingConfig = $state<BillingConfig | null>(null);

	// Auto-open Pro checkout if arrived via ?plan=pro (deep
	// link from the legacy-Pro modal).
	let autoStart = $derived($page.url.searchParams.get('plan') === 'pro');
	// Back from the billing-profile form on a Team / Pro+ checkout.
	let resumePlan = $derived.by((): 'team' | 'pro_plus' | null => {
		const p = $page.url.searchParams.get('plan');
		return p === 'team' || p === 'pro_plus' ? p : null;
	});
	let successBanner = $derived($page.url.searchParams.get('status') === 'success');
	let paymentMethodBanner = $derived($page.url.searchParams.get('status') === 'payment_method');
	let payNowBanner = $derived($page.url.searchParams.get('status') === 'pay_now');
	// Back from the billing-profile form on the way to the Pro+ upgrade.
	let upgradeResume = $derived($page.url.searchParams.get('upgrade') === 'pro_plus');

	// Gate the Upgrade CTA on a resolved probe. Failed probe →
	// button disabled; the user can retry by refreshing.
	let checkoutReady = $derived(billingConfig !== null && billingConfig.enabled);

	onMount(async () => {
		loading = true;
		try {
			// Fetch config in parallel with the rest — its result
			// gates auto-start below, so we must await it before
			// deciding whether to redirect.
			const [proj, list, sub, cfg] = await Promise.all([
				api.getProject(projectId),
				api.listInvoices(),
				api.getProjectSubscription(projectId),
				api.getBillingConfig().catch(() => null)
			]);
			project = proj;
			invoices = list.invoices.filter((i) => i.project_id === projectId);
			subscription = sub;
			billingConfig = cfg;
			// Separate request: it calls Mollie, so it can be slow, and
			// the page shouldn't wait for it.
			if (sub && sub.status !== 'scheduled' && sub.paid_by_you) void loadPaymentMethod();
			// Auto-start only in live mode. In test mode (or when
			// the probe failed) the user must click through the
			// banner deliberately.
			if (
				autoStart &&
				project &&
				needsPayment(project) &&
				cfg?.enabled &&
				cfg?.mode === 'live'
			) {
				await startCheckout();
			} else if (
				// Back from the billing-profile form on a Team / Pro+
				// checkout (switch, subscribe again, set up).
				resumePlan !== null &&
				project &&
				project.plan === resumePlan &&
				// no live subscription, or one that ends (resubscribe / set up)
				(!sub || (sub.status === 'active' && (!sub.paid_by_you || !!sub.canceled_at) && !sub.scheduled)) &&
				cfg?.enabled &&
				// subscribing again after the end doesn't need the switch
				(dedicatedCheckoutOpen(resumePlan, cfg) || (project.status === 'suspended' && !!project.data_delete_after)) &&
				cfg?.mode === 'live'
			) {
				await startCheckout(resumePlan);
			}
		} catch (err) {
			error = err instanceof Error ? err.message : String(err);
		} finally {
			loading = false;
		}
	});

	function onCancelComplete(_: { mode: string; refundedCents: number }): void {
		// Single-mode cancel post-2026-08-16 policy change (see
		// CancelSubscriptionModal): always end-of-period, no
		// refund. The `mode`/`refundedCents` args are kept on the
		// callback shape for a possible future re-enable of the
		// immediate-cancel branch.
		cancelModalOpen = false;
		cancelSuccess = isDedicated
			? `Your subscription ends at the end of the current period. After that the project is suspended and deleted 30 days later, unless you subscribe again.`
			: 'Your subscription will end at the end of the current period. You keep Pro features until then.';
		// Reload state so the subscription's canceled_at + status
		// flip are visible immediately.
		void refresh();
	}

	async function refresh(): Promise<void> {
		try {
			project = await api.getProject(projectId);
			const [list, sub] = await Promise.all([
				api.listInvoices(),
				api.getProjectSubscription(projectId)
			]);
			invoices = list.invoices.filter((i) => i.project_id === projectId);
			subscription = sub;
		} catch {
			// Non-fatal; the cancelSuccess banner is the primary
			// user signal.
		}
	}

	async function loadPaymentMethod(): Promise<void> {
		try {
			paymentMethod = await api.getPaymentMethod(projectId);
		} catch {
			paymentMethod = null; // the rest of the page works without it
		}
	}

	async function changePaymentMethod(): Promise<void> {
		if (pmInFlight) return;
		pmInFlight = true;
		pmError = null;
		try {
			const { checkout_url } = await api.startPaymentMethodUpdate(projectId);
			window.location.href = checkout_url;
		} catch (err) {
			pmError = err instanceof Error ? err.message : String(err);
			pmInFlight = false;
		}
	}

	async function payNow(): Promise<void> {
		if (payNowInFlight) return;
		payNowInFlight = true;
		payNowError = null;
		try {
			const { checkout_url } = await api.startPayNow(projectId);
			window.location.href = checkout_url;
		} catch (err) {
			payNowError = err instanceof Error ? err.message : String(err);
			payNowInFlight = false;
		}
	}

	function describeMethod(pm: PaymentMethod): string {
		if (pm.method === 'creditcard') {
			const label = pm.card_label || 'Card';
			const exp = pm.card_expiry ? `, expires ${pm.card_expiry.slice(5)}/${pm.card_expiry.slice(0, 4)}` : '';
			return `${label} •••• ${pm.card_last4 ?? ''}${exp}`;
		}
		if (pm.method === 'paypal') return `PayPal${pm.account ? ` (${pm.account})` : ''}`;
		if (pm.method === 'directdebit') return `SEPA Direct Debit${pm.account ? ` ${pm.account}` : ''}`;
		return pm.method;
	}

	function needsPayment(p: Project): boolean {
		// "Legacy-Pro pending payment" OR "still on Free wanting Pro"
		if (p.plan === 'pro' && p.legacy_pro_grace_until) return true;
		if (p.plan === 'free') return true;
		return false;
	}

	async function startCheckout(plan: 'pro' | 'pro_plus' | 'team' = 'pro'): Promise<void> {
		if (checkoutInFlight) return;
		checkoutInFlight = true;
		checkoutError = null;
		try {
			// Client-side gate: if no billing profile, bounce to the
			// form BEFORE hitting Mollie. Backend enforces the same
			// with a 409 billing_profile_required (caught below) so a
			// stale tab can't skip the form.
			const profile = await api.getBillingProfile();
			if (!profile) {
				await goto('/billing/profile?next=' + encodeURIComponent(`/p/${projectId}/billing?plan=${plan}`));
				return;
			}
			const res = await api.startBillingCheckout(projectId, plan);
			// Full-page redirect to Mollie — DO NOT open in a new
			// tab. Mollie's success/cancel handling relies on us
			// controlling the parent window's location.
			window.location.href = res.checkout_url;
		} catch (err) {
			// Belt-and-braces: backend 409 lands here if the client
			// gate above raced with a profile deletion. Route to the
			// form the same way.
			if (err instanceof APIError && err.code === 'billing_profile_required') {
				await goto('/billing/profile?next=' + encodeURIComponent(`/p/${projectId}/billing?plan=${plan}`));
				return;
			}
			checkoutError = err instanceof Error ? err.message : String(err);
			checkoutInFlight = false;
		}
	}

	function formatDay(iso?: string | null): string {
		if (!iso) return '';
		return new Date(iso).toLocaleDateString('en-GB', { day: 'numeric', month: 'long', year: 'numeric' });
	}

	// The current subscription is ending (paid by a previous owner after an
	// ownership transfer, or cancelled at period end): a new one can be set
	// up now and is first charged when the current period ends.
	let endingSub = $derived.by((): ProjectSubscription | null => {
		const sub = subscription;
		if (!sub || sub.status !== 'active') return null;
		return !sub.paid_by_you || sub.canceled_at ? sub : null;
	});

	// Team / Legal Team: a dedicated database, so the end of the
	// subscription suspends the project and deletes it 30 days later
	// instead of dropping it to Free.
	let isDedicated = $derived(isDedicatedPlan(project?.plan));
	let planName = $derived(planLabel(project?.plan === 'free' ? 'pro' : project?.plan));
	// Monthly price of a dedicated plan sold through checkout.
	let dedicatedPrice = $derived(project?.plan === 'pro_plus' ? PRO_PLUS_PRICE_LABEL : TEAM_PRICE_LABEL);
	// The paid subscription ended: suspended until data_delete_after.
	let subscriptionEnded = $derived(
		!!project && isDedicated && project.status === 'suspended' && !!project.data_delete_after
	);
	// A checkout started here and not confirmed yet (Mollie closes it
	// when the payment fails or expires). A beta or ended project stays
	// in that state meanwhile; a new checkout would be refused.
	let paymentPending = $derived(subscription?.status === 'incomplete');
	// The subscription the Team states key off: an unconfirmed one
	// doesn't turn a beta project into a paid one.
	let teamSub = $derived(isDedicated && paymentPending ? null : subscription);
	// Only a successor waiting for its start (the previous one ended).
	let scheduledOnly = $derived(subscription?.status === 'scheduled' && !!subscription.scheduled);
	// Team / Pro+ can be paid for here: new subscriptions need that plan's
	// checkout switch, subscribing again after the end doesn't (the server
	// exempts it).
	let teamCheckout = $derived(dedicatedCheckoutOpen(project?.plan, billingConfig));

	let cancelingScheduled = $state(false);
	async function cancelScheduled(): Promise<void> {
		if (!subscription?.scheduled) return;
		if (!confirm(`Cancel the subscription that would start on ${formatDay(subscription.scheduled.starts_at)}? Nothing has been charged.`)) return;
		cancelingScheduled = true;
		try {
			await api.cancelSubscription(subscription.scheduled.id, 'end_of_period');
			await refresh();
		} catch (err) {
			checkoutError = err instanceof Error ? err.message : String(err);
		} finally {
			cancelingScheduled = false;
		}
	}

	function formatEUR(cents: number, currency: string): string {
		const prefix = currency === 'EUR' ? '€' : `${currency} `;
		const abs = Math.abs(cents);
		const whole = Math.floor(abs / 100);
		const frac = abs % 100;
		const sign = cents < 0 ? '-' : '';
		return `${sign}${prefix}${whole}.${String(frac).padStart(2, '0')}`;
	}

	function daysUntil(iso: string): number {
		const then = new Date(iso).getTime();
		const now = Date.now();
		return Math.max(0, Math.ceil((then - now) / (24 * 60 * 60 * 1000)));
	}

	let graceDaysLeft = $derived.by(() => {
		const grace = project?.legacy_pro_grace_until;
		return grace ? daysUntil(grace) : null;
	});

	// Two-hop invoice download — see api.getInvoicePDFURL comment
	// for why we can't just link directly, and the /billing
	// page's openInvoicePDF comment for the popup-blocker
	// rationale on grabbing the tab handle before the await.
	async function openInvoicePDF(invoiceId: string): Promise<void> {
		const w = window.open('', '_blank');
		try {
			const url = await api.getInvoicePDFURL(invoiceId);
			if (w) {
				w.opener = null;
				w.location.assign(url);
			} else {
				window.location.assign(url);
			}
		} catch (err) {
			if (w) w.close();
			const msg = err instanceof Error ? err.message : String(err);
			alert(`Couldn't open invoice: ${msg}`);
		}
	}
</script>

<svelte:head>
	<title>Billing — {project?.name ?? 'Project'} — Eurobase</title>
</svelte:head>

<div class="mx-auto max-w-4xl px-4 py-8 sm:px-6 lg:px-8">
	<div class="mb-6">
		<h1 class="text-2xl font-bold text-gray-900">Billing</h1>
		<p class="mt-2 text-sm text-gray-600">
			{project?.name ?? 'Loading…'}
		</p>
	</div>

	<BillingTestModeBanner />

	{#if successBanner}
		<div class="mb-6 rounded-md border border-green-200 bg-green-50 p-4">
			<p class="text-sm font-medium text-green-800">
				Thanks — if you completed the payment, it may take a minute
				before the plan is active. Refresh this page if you don't
				see it yet.
			</p>
		</div>
	{/if}

	{#if paymentMethodBanner}
		<div class="mb-6 rounded-md border border-green-200 bg-green-50 p-4">
			<p class="text-sm font-medium text-green-800">
				Nothing was charged. If you completed the checkout, your next payments go to the new payment method once Mollie has confirmed it, usually within a minute; refresh this page if it still shows the old one. If you cancelled, the current payment method stays.
			</p>
		</div>
	{/if}

	{#if payNowBanner}
		<div class="mb-6 rounded-md border border-green-200 bg-green-50 p-4">
			<p class="text-sm font-medium text-green-800">
				If you completed the payment, the project is back in good standing once Mollie has confirmed it, usually within a minute; refresh this page if it still shows the failed payment. If you cancelled, nothing was charged.
			</p>
		</div>
	{/if}

	{#if cancelSuccess}
		<div class="mb-6 rounded-md border border-blue-200 bg-blue-50 p-4">
			<p class="text-sm font-medium text-blue-800">{cancelSuccess}</p>
		</div>
	{/if}

	{#if loading}
		<p class="text-sm text-gray-500">Loading billing status…</p>
	{:else if error}
		<div class="rounded-md border border-red-200 bg-red-50 p-4">
			<p class="text-sm text-red-800">{error}</p>
		</div>
	{:else if project}
		<!-- ── Current plan card ─────────────────────────────── -->
		<div class="mb-6 rounded-lg border border-gray-200 bg-white p-6">
			<div class="flex items-start justify-between">
				<div>
					<p class="text-xs uppercase tracking-wider text-gray-500">Current plan</p>
					<p class="mt-1 text-xl font-semibold text-gray-900">
						{#if project.plan === 'pro'}
							Pro (€25/mo)
						{:else if project.plan === 'pro_plus'}
							{!teamSub && (project.beta_ends_at || project.beta_expired_at) ? 'Pro+ (beta)' : `Pro+ (${PRO_PLUS_PRICE_LABEL})`}
						{:else if project.plan === 'team'}
							{teamSub || subscriptionEnded ? 'Team (€149/mo)' : 'Team (beta)'}
						{:else if project.plan === 'legal_team'}
							Legal Team (closed beta)
						{:else}
							Free
						{/if}
					</p>
					{#if project.plan === 'pro' && project.legacy_pro_grace_until}
						{@const days = graceDaysLeft ?? 0}
						<p
							class="mt-2 text-sm {days <= 3 ? 'font-medium text-red-700' : 'text-yellow-800'}"
						>
							{#if days === 0}
								Grace period expired — your project will be downgraded to Free on the next sweep.
							{:else if days === 1}
								1 day left to add a payment method before this project drops to Free.
							{:else}
								{days} days left to add a payment method before this project drops to Free.
							{/if}
						</p>
					{:else if project.plan === 'free'}
						{#if subscription?.status === 'scheduled' && subscription.scheduled}
							<p class="mt-2 text-sm text-green-800">
								Your Pro subscription starts on {formatDay(subscription.scheduled.starts_at)} — {formatEUR(subscription.scheduled.price_cents, subscription.scheduled.currency)}/month, first charged that day.
							</p>
						{/if}
						<p class="mt-2 text-sm text-gray-600">
							5,000 MAU · 512 MB storage · 2 GB bandwidth · auto-pauses after 30 days idle.
						</p>
						<p class="mt-1 text-sm font-medium text-amber-700">
							Non-commercial use only — production apps, agency work, and any revenue-generating project need Pro (€25/mo) or higher.
						</p>
					{:else if project.plan === 'pro'}
						<p class="mt-2 text-sm text-gray-600">
							100k MAU · 50 GB storage · 100 GB bandwidth · never pauses.
						</p>
						{#if paymentMethod}
							<div class="mt-3 flex flex-wrap items-center gap-x-3 gap-y-1 text-sm">
								<span class="text-gray-500">Payment method:</span>
								<span class="text-gray-900">{describeMethod(paymentMethod)}</span>
								{#if paymentMethod.can_change}
									<button
										type="button"
										onclick={changePaymentMethod}
										disabled={pmInFlight}
										class="text-sm font-medium text-blue-700 hover:text-blue-800 disabled:opacity-50"
									>
										{pmInFlight ? 'Redirecting…' : 'Change'}
									</button>
								{/if}
							</div>
							{#if paymentMethod.status === 'invalid'}
								<p class="mt-1 text-sm font-medium text-red-700">This payment method is no longer valid. Change it to keep Pro.</p>
							{:else if paymentMethod.expires_before_next_charge && subscription?.next_charge_at}
								<p class="mt-1 text-sm font-medium text-amber-800">
									This card expires before the next charge on {formatDay(subscription.next_charge_at)}. Change it to avoid a failed payment.
								</p>
							{/if}
							{#if pmError}
								<p class="mt-1 text-sm text-red-700">Couldn't start the change: {pmError}</p>
							{/if}
						{/if}
						{#if subscription?.status === 'past_due'}
							<div class="mt-3 max-w-xl rounded-md border border-red-200 bg-red-50 p-3 text-sm text-red-800">
								<p class="font-medium">The last payment for this project failed or was reversed by the bank.</p>
								<p class="mt-1">
									After a failed charge, Mollie may retry it automatically for a few days.
									{#if subscription.downgrade_at}
										If it still hasn't come through by {formatDay(subscription.downgrade_at)}, the project moves to the Free plan.
									{:else}
										If it still doesn't come through, the project moves to the Free plan.
									{/if}
									Nothing is deleted.
								</p>
								{#if subscription.paid_by_you && !subscription.canceled_at}
								<p class="mt-1">
									To settle it now, pay one month with a card or payment method of your choice. Future charges use it too, and the new month starts today.
								</p>
								<button
									type="button"
									onclick={payNow}
									disabled={payNowInFlight}
									class="mt-2 rounded-md bg-red-700 px-3 py-1.5 text-sm font-medium text-white hover:bg-red-800 disabled:opacity-50"
								>
									{payNowInFlight ? 'Redirecting…' : `Pay now${subscription.price_cents ? ` — ${formatEUR(subscription.price_cents, subscription.currency)}` : ''}`}
								</button>
								{#if payNowError}
									<p class="mt-1 text-red-700">Couldn't start the payment: {payNowError}</p>
								{/if}
								{/if}
							</div>
						{/if}
						{#if endingSub}
							{@const until = formatDay(endingSub.next_charge_at)}
							{#if endingSub.scheduled}
								<p class="mt-2 text-sm text-green-800">
									{endingSub.paid_by_you ? 'Paid' : 'Paid by the previous owner'} until {until}. Your subscription takes over on {formatDay(endingSub.scheduled.starts_at)} — {formatEUR(endingSub.scheduled.price_cents, endingSub.scheduled.currency)}/month, first charged that day.
								</p>
							{:else if !endingSub.paid_by_you}
								<p class="mt-2 text-sm font-medium text-amber-800">
									Paid by the previous owner until {until}. Set up your subscription before then to stay on Pro — you won't be charged until {until}.
								</p>
							{:else}
								<p class="mt-2 text-sm text-amber-800">
									Cancelled — Pro until {until}. Subscribe again before then to keep Pro without a gap; you won't be charged until {until}.
								</p>
							{/if}
						{/if}
					{:else if isDedicatedPlan(project.plan)}
						<p class="mt-2 text-sm text-gray-600">
							{dedicatedPlanSummary(project.plan)}
						</p>
						{#if subscriptionEnded}
							<div class="mt-3 max-w-xl rounded-md border border-red-200 bg-red-50 p-3 text-sm text-red-800">
								<p class="font-medium">
									The subscription ended{project.subscription_ended_at ? ` on ${formatDay(project.subscription_ended_at)}` : ''}. The project is suspended.
								</p>
								<p class="mt-1">
									It will be deleted on <strong>{formatDay(project.data_delete_after)}</strong>, with its database, storage, functions and users.
									Until then its database stays reachable on its connection URL
									(<a href="/p/{projectId}/database/connection" class="underline">Database → Connection</a>), so you can copy your data.
								</p>
								{#if isCheckoutPlan(project.plan)}
									<p class="mt-1">Subscribe again to keep the project: it is reactivated as soon as the payment is confirmed.</p>
								{:else}
									<p class="mt-1">To keep the project, write to <a href="mailto:contact@eurobase.app" class="underline">contact@eurobase.app</a>.</p>
								{/if}
							</div>
						{:else if !teamSub && project.beta_expired_at}
							<div class="mt-3 max-w-xl rounded-md border border-amber-200 bg-amber-50 p-3 text-sm text-amber-900">
								<p class="font-medium">The free beta of this project ended on {formatDay(project.beta_expired_at)}. The project is suspended.</p>
								<p class="mt-1">
									{#if teamCheckout}
										Switch to paid {planName} to reactivate it; your data and database are kept.
									{:else}
										Your data and database are kept. To continue, write to <a href="mailto:contact@eurobase.app" class="underline">contact@eurobase.app</a>.
									{/if}
								</p>
							</div>
						{:else if !teamSub && project.beta_ends_at}
							<p class="mt-2 text-sm text-gray-600">Free beta until {formatDay(project.beta_ends_at)}.</p>
						{/if}
						{#if endingSub}
							{@const until = formatDay(endingSub.next_charge_at)}
							{#if endingSub.scheduled}
								<p class="mt-2 text-sm text-green-800">
									{endingSub.paid_by_you ? 'Paid' : 'Paid by the previous owner'} until {until}. Your subscription takes over on {formatDay(endingSub.scheduled.starts_at)} — {formatEUR(endingSub.scheduled.price_cents, endingSub.scheduled.currency)}/month, first charged that day.
								</p>
							{:else if !endingSub.paid_by_you}
								<p class="mt-2 max-w-xl text-sm font-medium text-amber-800">
									Paid by the previous owner until {until}.
									{#if teamCheckout}
										Set up your subscription before then — you won't be charged until {until}.
									{:else}
										To keep the project after that, write to <a href="mailto:contact@eurobase.app" class="underline">contact@eurobase.app</a>.
									{/if}
									Without one, the project is suspended on {until} and deleted 30 days later.
								</p>
							{:else}
								<p class="mt-2 max-w-xl text-sm text-amber-800">
									Cancelled — {planName} until {until}. After that the project is suspended and deleted 30 days later.
									{#if teamCheckout}
										Subscribe again before {until} to keep it without a gap; you won't be charged until then.
									{:else}
										To keep it, write to <a href="mailto:contact@eurobase.app" class="underline">contact@eurobase.app</a>.
									{/if}
								</p>
							{/if}
						{/if}
						{#if subscription?.status === 'past_due'}
							<div class="mt-3 rounded-md border border-red-200 bg-red-50 p-3">
								<p class="text-sm font-medium text-red-800">The last payment failed.</p>
								<p class="mt-1 text-sm text-red-700">
									If it stays unpaid, the project is suspended at the end of the grace period and deleted 30 days later.
									{subscription.paid_by_you && !subscription.canceled_at ? 'Pay now to keep it.' : ''}
								</p>
								{#if subscription.paid_by_you && !subscription.canceled_at}
								<button
									type="button"
									onclick={payNow}
									disabled={payNowInFlight}
									class="mt-2 rounded-md bg-red-700 px-3 py-1.5 text-sm font-medium text-white hover:bg-red-800 disabled:opacity-50"
								>
									{payNowInFlight ? 'Redirecting…' : 'Pay now'}
								</button>
								{/if}
								{#if payNowError}<p class="mt-1 text-sm text-red-700">{payNowError}</p>{/if}
							</div>
						{/if}
					{/if}
				</div>
				<div>
					{#if project.plan === 'pro' && project.legacy_pro_grace_until}
						<!-- Legacy-Pro pending payment: primary CTA is add-a-card. -->
						<button
							type="button"
							onclick={() => startCheckout()}
							disabled={checkoutInFlight || !checkoutReady}
							title={!checkoutReady ? 'Payments unavailable — please refresh' : undefined}
							class="inline-flex items-center rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
						>
							{checkoutInFlight ? 'Redirecting…' : 'Add payment (€25/mo)'}
						</button>
					{:else if project.plan === 'free' && subscription?.status === 'scheduled'}
						<button
							type="button"
							onclick={cancelScheduled}
							disabled={cancelingScheduled}
							class="text-sm text-gray-600 hover:text-red-700 disabled:opacity-50"
						>
							{cancelingScheduled ? 'Cancelling…' : 'Cancel subscription'}
						</button>
					{:else if project.plan === 'free'}
						<button
							type="button"
							onclick={() => startCheckout()}
							disabled={checkoutInFlight || !checkoutReady}
							title={!checkoutReady ? 'Payments unavailable — please refresh' : undefined}
							class="inline-flex items-center rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
						>
							{checkoutInFlight ? 'Redirecting…' : 'Upgrade to Pro'}
						</button>
					{:else if isDedicated && scheduledOnly && subscription?.scheduled}
						<!-- A successor subscription waits for its start. -->
						<div class="flex flex-col items-end gap-1">
							<span class="inline-flex rounded-full bg-green-100 px-3 py-1 text-xs font-medium text-green-800">Starts {formatDay(subscription.scheduled.starts_at)}</span>
							<button
								type="button"
								onclick={cancelScheduled}
								disabled={cancelingScheduled}
								class="text-sm text-gray-600 hover:text-red-700 disabled:opacity-50"
							>
								{cancelingScheduled ? 'Cancelling…' : 'Cancel new subscription'}
							</button>
						</div>
					{:else if isDedicated && paymentPending && (subscriptionEnded || project.beta_ends_at || project.beta_expired_at)}
						<!-- Checkout started, not confirmed yet. -->
						<div class="flex flex-col items-end gap-1">
							<span class="inline-flex rounded-full bg-amber-100 px-3 py-1 text-xs font-medium text-amber-800">Payment pending</span>
							<p class="max-w-[16rem] text-right text-xs text-gray-500">If you completed the payment, refresh in a minute. If not, you can start it again once Mollie has closed the open one (usually within the hour).</p>
						</div>
					{:else if subscriptionEnded}
						<!-- Subscription ended: suspended, deleted after
						     data_delete_after. Subscribing again doesn't need
						     the Team checkout switch (the server exempts it). -->
						<div class="flex flex-col items-end gap-2">
							<span class="inline-flex rounded-full bg-red-100 px-3 py-1 text-xs font-medium text-red-800">Suspended</span>
							{#if isCheckoutPlan(project.plan)}
								{@const resubPlan = project.plan}
								<button
									type="button"
									onclick={() => startCheckout(resubPlan)}
									disabled={checkoutInFlight || !checkoutReady}
									class="inline-flex items-center rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
								>
									{checkoutInFlight ? 'Redirecting…' : `Subscribe again (${dedicatedPrice})`}
								</button>
								<p class="max-w-[16rem] text-right text-xs text-gray-500">Card or PayPal, monthly. Your data and database are kept.</p>
							{/if}
						</div>
					{:else if (isTeamTier(project.plan) || (project.plan === 'pro_plus' && (project.beta_ends_at || project.beta_expired_at))) && !teamSub}
						<!-- Beta: badge, and a switch to the paid plan once it
						     can be paid for. Pro+ has no beta of its own; a
						     Team beta project moved to Pro+ keeps its window
						     until it pays. -->
						<div class="flex flex-col items-end gap-2">
							<span class="inline-flex rounded-full bg-eurobase-100 px-3 py-1 text-xs font-medium text-eurobase-800">
								{project.beta_expired_at ? 'Beta ended' : `${planName} beta`}
							</span>
							{#if isCheckoutPlan(project.plan) && teamCheckout}
								{@const paidPlan = project.plan}
								<button
									type="button"
									onclick={() => startCheckout(paidPlan)}
									disabled={checkoutInFlight || !checkoutReady}
									class="inline-flex items-center rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
								>
									{checkoutInFlight ? 'Redirecting…' : `Switch to paid ${planName} (${dedicatedPrice})`}
								</button>
								<p class="max-w-[16rem] text-right text-xs text-gray-500">Card or PayPal, monthly. Your project, data and database stay as they are; the beta end date no longer applies.</p>
							{/if}
						</div>
					{:else if isDedicated && endingSub}
						<!-- Paid Team that ends at the period end (cancelled,
						     or paid by the previous owner after a transfer). -->
						<div class="flex flex-col items-end gap-1">
							<span class="inline-flex rounded-full bg-amber-100 px-3 py-1 text-xs font-medium text-amber-800">Ends {formatDay(endingSub.next_charge_at)}</span>
							{#if endingSub.scheduled}
								<button
									type="button"
									onclick={cancelScheduled}
									disabled={cancelingScheduled}
									class="text-sm text-gray-600 hover:text-red-700 disabled:opacity-50"
								>
									{cancelingScheduled ? 'Cancelling…' : 'Cancel new subscription'}
								</button>
							{:else if teamCheckout}
								<button
									type="button"
									onclick={() => startCheckout(project?.plan === 'pro_plus' ? 'pro_plus' : 'team')}
									disabled={checkoutInFlight || !checkoutReady}
									class="inline-flex items-center rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
								>
									{checkoutInFlight ? 'Redirecting…' : endingSub.paid_by_you ? 'Subscribe again' : 'Set up subscription'}
								</button>
								<p class="mt-1 max-w-[16rem] text-right text-xs text-gray-500">Card or PayPal. €0 today; first charge {formatDay(endingSub.next_charge_at)}.</p>
							{/if}
						</div>
					{:else if isDedicated}
						<!-- Paid Team. Cancelling ends with suspension and
						     deletion after 30 days, not a drop to Free: the
						     dialog says so and asks for confirmation. -->
						<div class="flex flex-col items-end gap-1">
							{#if subscription?.status === 'past_due'}
								<span class="inline-flex rounded-full bg-red-100 px-3 py-1 text-xs font-medium text-red-800">Payment failed</span>
							{:else if subscription?.status === 'incomplete'}
								<span class="inline-flex rounded-full bg-amber-100 px-3 py-1 text-xs font-medium text-amber-800">Payment pending</span>
							{:else}
								<span class="inline-flex rounded-full bg-green-100 px-3 py-1 text-xs font-medium text-green-800">Active</span>
							{/if}
							{#if subscription && subscription.status === 'active' && subscription.paid_by_you}
								<button
									type="button"
									onclick={() => (cancelModalOpen = true)}
									class="text-sm text-gray-600 hover:text-red-700"
								>
									Cancel {planName}
								</button>
							{/if}
						</div>
					{:else if endingSub}
						{#if endingSub.scheduled}
							<button
								type="button"
								onclick={cancelScheduled}
								disabled={cancelingScheduled}
								class="text-sm text-gray-600 hover:text-red-700 disabled:opacity-50"
							>
								{cancelingScheduled ? 'Cancelling…' : 'Cancel new subscription'}
							</button>
						{:else}
							<button
								type="button"
								onclick={() => startCheckout()}
								disabled={checkoutInFlight || !checkoutReady}
								title={!checkoutReady ? 'Payments unavailable — please refresh' : undefined}
								class="inline-flex items-center rounded-md bg-blue-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
							>
								{checkoutInFlight ? 'Redirecting…' : 'Set up subscription'}
							</button>
							<p class="mt-1 max-w-[16rem] text-xs text-gray-500">Card or PayPal. €0 today; first charge {formatDay(endingSub.next_charge_at)}.</p>
							<p class="mt-1 max-w-[16rem] text-xs text-gray-500">Want to pay by bank account? Subscribe on or after {formatDay(endingSub.next_charge_at)} instead — the project is on the Free plan until you do.</p>
						{/if}
					{:else}
						<div class="flex items-center gap-3">
							{#if subscription?.status === 'past_due'}
								<span class="inline-flex rounded-full bg-red-100 px-3 py-1 text-xs font-medium text-red-800"
									>Payment overdue</span
								>
							{:else}
								<span class="inline-flex rounded-full bg-green-100 px-3 py-1 text-xs font-medium text-green-800"
									>Active</span
								>
							{/if}
							{#if subscription && subscription.status !== 'past_due'}
								<button
									type="button"
									onclick={() => (cancelModalOpen = true)}
									class="text-sm text-gray-600 hover:text-red-700"
								>
									Cancel Pro
								</button>
							{/if}
						</div>
					{/if}
				</div>
			</div>
			{#if checkoutError}
				<p class="mt-4 text-sm text-red-700">Couldn't start checkout: {checkoutError}</p>
			{/if}
		</div>

		<!-- ── Move to Pro+ (paid upgrade) ────────────────────── -->
		{#if project.plan === 'free' || project.plan === 'pro' || project.plan === 'pro_plus'}
			{#key projectId}
				<ProPlusUpgradeCard
					{projectId}
					plan={project.plan}
					offer={!!billingConfig?.pro_plus_upgrade && project.status === 'active' && subscription?.status !== 'past_due'}
					autoQuote={upgradeResume}
					onMoved={refresh}
				/>
			{/key}
		{/if}

		<!-- ── Invoices scoped to this project ────────────────── -->
		<div class="rounded-lg border border-gray-200 bg-white">
			<div class="border-b border-gray-200 px-6 py-4">
				<h2 class="text-lg font-medium text-gray-900">Invoices</h2>
				<p class="mt-1 text-sm text-gray-500">
					PDFs are stored in EU-region Object Storage (Scaleway) and retained
					for 7 years per Estonian Accounting Act.
				</p>
			</div>
			{#if invoices.length === 0}
				<div class="px-6 py-8 text-center">
					<p class="text-sm text-gray-500">
						No invoices for this project yet. They'll appear here after
						your first paid billing cycle.
					</p>
				</div>
			{:else}
				<div class="overflow-x-auto">
				<table class="min-w-full divide-y divide-gray-200">
					<thead class="bg-gray-50">
						<tr>
							<th class="px-6 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500"
								>Invoice</th
							>
							<th class="px-6 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500"
								>Date</th
							>
							<th class="px-6 py-3 text-right text-xs font-medium uppercase tracking-wider text-gray-500"
								>Amount</th
							>
							<th class="px-6 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500"
								>Status</th
							>
							<th class="px-6 py-3 text-right text-xs font-medium uppercase tracking-wider text-gray-500"
								>PDF</th
							>
						</tr>
					</thead>
					<tbody class="divide-y divide-gray-200 bg-white">
						{#each invoices as inv (inv.id)}
							<tr>
								<td class="whitespace-nowrap px-6 py-3 font-mono text-sm text-gray-900"
									>{inv.number}</td
								>
								<td class="whitespace-nowrap px-6 py-3 text-sm text-gray-500">
									{new Date(inv.created_at).toLocaleDateString('en-GB', {
										year: 'numeric',
										month: 'short',
										day: 'numeric'
									})}
								</td>
								<td class="whitespace-nowrap px-6 py-3 text-right text-sm text-gray-900">
									{formatEUR(inv.amount_cents, inv.currency)}
								</td>
								<td class="whitespace-nowrap px-6 py-3 text-sm">
									{inv.status === 'charged_back' ? 'charged back' : inv.status}
								</td>
								<td class="whitespace-nowrap px-6 py-3 text-right text-sm">
									{#if inv.status === 'paid' || inv.status === 'charged_back'}
										<button
											type="button"
											onclick={() => openInvoicePDF(inv.id)}
											class="text-blue-600 hover:underline"
										>
											Download
										</button>
									{:else}
										<span class="text-gray-400">—</span>
									{/if}
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
				</div>
			{/if}
		</div>
	{/if}
</div>

{#if cancelModalOpen && subscription}
	<CancelSubscriptionModal
		{subscription}
		{planName}
		dedicated={isDedicated}
		onclose={() => (cancelModalOpen = false)}
		oncomplete={onCancelComplete}
	/>
{/if}
