<script lang="ts">
	// Org-wide billing overview. Lists every invoice for every
	// project the caller owns. Per-project actions (upgrade,
	// cancel) live on /p/[id]/billing — this page is the
	// accountant's view.
	import { api, type Invoice, type Project } from '$lib/api.js';
	import { onMount } from 'svelte';
	import BillingTestModeBanner from '$lib/BillingTestModeBanner.svelte';

	let invoices: Invoice[] = $state([]);
	let projects: Project[] = $state([]);
	let loading = $state(true);
	let error: string | null = $state(null);

	onMount(async () => {
		loading = true;
		try {
			const [i, p] = await Promise.all([api.listInvoices(), api.listProjects()]);
			invoices = i.invoices;
			projects = p;
		} catch (err) {
			// A 503 billing_disabled is expected in non-billing
			// environments and shouldn't spook the user — render
			// the empty state with an explanation instead.
			error = err instanceof Error ? err.message : String(err);
		} finally {
			loading = false;
		}
	});

	// Aggregate "at a glance" numbers — cheap to compute
	// client-side against the invoices list, and the accountant
	// audience expects to see totals prominently.
	let paidThisYear = $derived(
		invoices
			.filter(
				(i) =>
					i.status === 'paid' &&
					i.paid_at &&
					new Date(i.paid_at).getFullYear() === new Date().getFullYear()
			)
			.reduce((sum, i) => sum + i.amount_cents, 0)
	);
	// The list holds settled invoices only (paid, refunded, charged back):
	// payment attempts that never went through aren't listed.
	let invoicesThisYear = $derived(
		invoices.filter((i) => i.paid_at && new Date(i.paid_at).getFullYear() === new Date().getFullYear()).length
	);
	// Any project on a non-Free plan: Pro (Mollie-billed), Team +
	// Legal Team (closed-beta grants). The "Paid projects" wording
	// covers the fact that both bill (Pro monthly, Team eventually
	// once it exits beta) — see #411 follow-up. Was
	// `p.plan === 'pro'` which silently excluded Team projects
	// from this tile.
	let paidProjects = $derived(
		projects.filter((p) => p.plan !== 'free').length
	);

	function formatEUR(cents: number, currency: string): string {
		const prefix = currency === 'EUR' ? '€' : `${currency} `;
		const abs = Math.abs(cents);
		const whole = Math.floor(abs / 100);
		const frac = abs % 100;
		const sign = cents < 0 ? '-' : '';
		return `${sign}${prefix}${whole}.${String(frac).padStart(2, '0')}`;
	}

	function statusBadgeClass(status: string): string {
		switch (status) {
			case 'paid':
				return 'bg-green-100 text-green-800';
			case 'failed':
				return 'bg-red-100 text-red-800';
			case 'refunded':
				return 'bg-gray-100 text-gray-800';
			case 'charged_back':
				return 'bg-red-100 text-red-800';
			default:
				return 'bg-yellow-100 text-yellow-800';
		}
	}

	// Two-hop invoice download. See api.getInvoicePDFURL comment
	// for the auth-header design rationale.
	//
	// Popup-blocker note (#411 review 🟡): `window.open(url,
	// '_blank')` runs *after* an await, which Safari always and
	// Firefox often block because it's no longer in the
	// user-gesture stack. The fix is to grab the tab handle
	// synchronously on click, then point it at the URL once the
	// fetch resolves. Can't use `noopener` in the flag string
	// (that returns null and prevents `.location =` on the
	// handle), so opener nulling happens post-hoc.
	async function openInvoicePDF(invoiceId: string): Promise<void> {
		const w = window.open('', '_blank');
		try {
			const url = await api.getInvoicePDFURL(invoiceId);
			if (w) {
				w.opener = null;
				w.location.assign(url);
			} else {
				// Popup blocker still nixed it — fall back to
				// same-tab navigation. Not ideal (loses the
				// user's console context) but better than
				// silently doing nothing.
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
	<title>Billing — Eurobase</title>
</svelte:head>

<div class="mx-auto max-w-5xl px-4 py-8 sm:px-6 lg:px-8">
	<div class="mb-8 flex items-start justify-between gap-4">
		<div>
			<h1 class="text-2xl font-bold text-gray-900">Billing</h1>
			<p class="mt-2 text-sm text-gray-600">
				Every invoice across every project you own. Per-project
				billing actions (upgrade, cancel) live on the project's
				billing tab.
			</p>
		</div>
		<a
			href="/billing/profile"
			class="inline-flex items-center whitespace-nowrap rounded-md border border-gray-300 bg-white px-3 py-2 text-sm font-medium text-gray-700 shadow-sm hover:bg-gray-50"
		>
			Billing details
		</a>
	</div>

	<BillingTestModeBanner />

	<!-- At-a-glance stats -->
	<div class="mb-8 grid grid-cols-1 gap-4 sm:grid-cols-3">
		<div class="rounded-lg border border-gray-200 bg-white p-4">
			<p class="text-sm text-gray-500">Paid this year</p>
			<p class="mt-1 text-2xl font-semibold text-gray-900">
				{formatEUR(paidThisYear, 'EUR')}
			</p>
		</div>
		<div class="rounded-lg border border-gray-200 bg-white p-4">
			<p class="text-sm text-gray-500">Invoices this year</p>
			<p class="mt-1 text-2xl font-semibold text-gray-900">{invoicesThisYear}</p>
		</div>
		<div class="rounded-lg border border-gray-200 bg-white p-4">
			<p class="text-sm text-gray-500">Paid projects</p>
			<p class="mt-1 text-2xl font-semibold text-gray-900">{paidProjects}</p>
		</div>
	</div>

	{#if loading}
		<p class="text-sm text-gray-500">Loading invoices…</p>
	{:else if error}
		<div class="rounded-md border border-yellow-200 bg-yellow-50 p-4">
			<p class="text-sm text-yellow-800">
				Billing is not enabled yet in this environment. Your Free
				projects continue to work; paid Pro is coming soon.
			</p>
			<p class="mt-2 text-xs text-yellow-700">Reason: {error}</p>
		</div>
	{:else if invoices.length === 0}
		<div class="rounded-md border border-gray-200 bg-white p-8 text-center">
			<p class="text-sm text-gray-600">
				No invoices yet. When you upgrade a project to Pro, invoices
				will land here.
			</p>
		</div>
	{:else}
		<div class="overflow-x-auto rounded-lg border border-gray-200 bg-white">
			<table class="min-w-full divide-y divide-gray-200">
				<thead class="bg-gray-50">
					<tr>
						<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500"
							>Invoice</th
						>
						<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500"
							>Project</th
						>
						<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500"
							>Date</th
						>
						<th class="px-4 py-3 text-right text-xs font-medium uppercase tracking-wider text-gray-500"
							>Amount</th
						>
						<th class="px-4 py-3 text-left text-xs font-medium uppercase tracking-wider text-gray-500"
							>Status</th
						>
						<th class="px-4 py-3 text-right text-xs font-medium uppercase tracking-wider text-gray-500"
							>PDF</th
						>
					</tr>
				</thead>
				<tbody class="divide-y divide-gray-200 bg-white">
					{#each invoices as inv (inv.id)}
						<tr>
							<td class="whitespace-nowrap px-4 py-3 font-mono text-sm text-gray-900">
								{inv.number}
							</td>
							<td class="whitespace-nowrap px-4 py-3 text-sm text-gray-900">
								<a href="/p/{inv.project_id}/billing" class="hover:underline">
									{inv.project_name}
								</a>
							</td>
							<td class="whitespace-nowrap px-4 py-3 text-sm text-gray-500">
								{new Date(inv.created_at).toLocaleDateString('en-GB', {
									year: 'numeric',
									month: 'short',
									day: 'numeric'
								})}
							</td>
							<td class="whitespace-nowrap px-4 py-3 text-right text-sm text-gray-900">
								{formatEUR(inv.amount_cents, inv.currency)}
							</td>
							<td class="whitespace-nowrap px-4 py-3 text-sm">
								<span class="rounded-full px-2 py-0.5 text-xs font-medium {statusBadgeClass(inv.status)}">
									{inv.status === 'charged_back' ? 'charged back' : inv.status}
								</span>
							</td>
							<td class="whitespace-nowrap px-4 py-3 text-right text-sm">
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
