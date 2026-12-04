<script lang="ts">
	// Cancel-subscription confirmation modal. Single mode:
	// end_of_period — keep Pro until next_charge_at, no refund.
	//
	// Policy update 2026-08-16: prorated-refund cancellation was
	// dropped from the product. Users always keep Pro until the
	// end of the current billing period. The backend service
	// still has the immediate-cancel-with-refund code path but
	// the handler rejects it with 400, so this modal only ever
	// requests end_of_period.
	import { api, type ProjectSubscription } from '$lib/api.js';

	// planName: 'Pro', or 'Team' / 'Legal Team' for a dedicated-database
	// project, which doesn't drop to Free when its subscription ends: it is
	// suspended and deleted 30 days later (billing/dedicated_end.go). The
	// dialog says so and asks for an explicit acknowledgement.
	let {
		subscription,
		planName = 'Pro',
		dedicated = false,
		onclose,
		oncomplete
	}: {
		subscription: ProjectSubscription;
		planName?: string;
		dedicated?: boolean;
		onclose: () => void;
		oncomplete: (result: { mode: string; refundedCents: number }) => void;
	} = $props();

	// Retention after the end of a dedicated plan (DedicatedRetention).
	const RETENTION_DAYS = 30;
	let acknowledged = $state(false);
	let deleteOn = $derived.by(() => {
		if (!subscription.next_charge_at) return null;
		const d = new Date(subscription.next_charge_at);
		d.setUTCDate(d.getUTCDate() + RETENTION_DAYS);
		return d.toISOString();
	});

	// Free projects: 10 next to a paid project, 2 otherwise
	// (plans.CheckProjectLimit). Existing ones are never removed for it.
	const freeProjectsNote =
		'Your Free projects stay as they are. If this is your last paid project, you can create new Free projects again once you have fewer than 2.';

	let submitting = $state(false);
	let error: string | null = $state(null);

	function formatDate(iso?: string | null): string {
		if (!iso) return '—';
		return new Date(iso).toLocaleDateString('en-GB', {
			year: 'numeric',
			month: 'short',
			day: 'numeric'
		});
	}

	async function confirm(): Promise<void> {
		if (submitting) return;
		submitting = true;
		error = null;
		try {
			const res = await api.cancelSubscription(subscription.id, 'end_of_period');
			oncomplete({ mode: res.mode, refundedCents: 0 });
		} catch (err) {
			error = err instanceof Error ? err.message : String(err);
			submitting = false;
		}
	}
</script>

<div
	class="fixed inset-0 z-40 bg-black/40"
	role="presentation"
	onclick={onclose}
></div>

<div
	class="fixed inset-0 z-50 flex items-center justify-center px-4"
	role="dialog"
	aria-modal="true"
	aria-labelledby="cancel-modal-title"
>
	<div class="max-w-md rounded-lg bg-white shadow-2xl">
		<div class="border-b border-gray-200 px-6 py-4">
			<h2 id="cancel-modal-title" class="text-lg font-semibold text-gray-900">
				Cancel {planName} subscription
			</h2>
		</div>
		<div class="px-6 py-5">
			{#if dedicated}
				<p class="text-sm text-gray-700">
					The project keeps running until
					<strong>{formatDate(subscription.next_charge_at)}</strong>, with no
					further charges. A {planName} project can't move to Free, so on that date:
				</p>
				<ul class="mt-3 list-disc space-y-1 pl-5 text-sm text-gray-700">
					<li>The project is <strong>suspended</strong>: its API, console and functions stop.</li>
					<li>Its database stays reachable on its connection URL for {RETENTION_DAYS} days, so you can copy your data (for example with <code class="rounded bg-gray-100 px-1 text-xs">pg_dump</code>).</li>
					<li>On <strong>{formatDate(deleteOn)}</strong> the project is <strong>deleted</strong> with its database, storage, functions and users. We email you a week before.</li>
				</ul>
				<p class="mt-3 text-sm text-gray-700">Until the deletion you can subscribe again on this page to keep the project.</p>
				<p class="mt-2 text-xs text-gray-500">{freeProjectsNote}</p>
				<label class="mt-4 flex items-start gap-2 text-sm text-gray-800">
					<input type="checkbox" class="mt-0.5" bind:checked={acknowledged} />
					<span>I understand that the project and its data are deleted {RETENTION_DAYS} days after the subscription ends.</span>
				</label>
			{:else}
				<p class="text-sm text-gray-700">
					You'll keep Pro features until
					<strong>{formatDate(subscription.next_charge_at)}</strong> — no
					further charges after this billing cycle. On that date the
					project drops back to Free (5,000 MAU · 512 MB storage · 2 GB
					bandwidth · auto-pauses after 30 days idle). Nothing is
					deleted.
				</p>
				<p class="mt-2 text-xs text-gray-500">{freeProjectsNote}</p>
			{/if}

			{#if error}
				<p class="mt-4 text-sm text-red-700">Cancel failed: {error}</p>
			{/if}
		</div>
		<div class="flex flex-col-reverse gap-2 border-t border-gray-200 px-6 py-4 sm:flex-row sm:justify-end">
			<button
				type="button"
				onclick={onclose}
				disabled={submitting}
				class="rounded-md border border-gray-300 bg-white px-4 py-2 text-sm font-medium text-gray-700 hover:bg-gray-50 disabled:cursor-not-allowed disabled:opacity-50"
			>
				Keep {planName}
			</button>
			<button
				type="button"
				onclick={confirm}
				disabled={submitting || (dedicated && !acknowledged)}
				class="rounded-md bg-red-600 px-4 py-2 text-sm font-medium text-white shadow-sm hover:bg-red-700 disabled:cursor-not-allowed disabled:opacity-50"
			>
				{submitting ? 'Canceling…' : 'Cancel at period end'}
			</button>
		</div>
	</div>
</div>
