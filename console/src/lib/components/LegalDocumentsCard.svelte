<script lang="ts">
	// Legal documents for a project: links to the published texts for
	// every tier, and on Team projects a request for signed copies. The
	// request is a Team support ticket (Admin → Inbox); Eurobase signs
	// and sends the PDFs by email.
	import { api, APIError } from '$lib/api.js';

	let { projectId, projectName, isTeam }: { projectId: string; projectName: string; isTeam: boolean } = $props();

	const docs = [
		{ href: '/legal/dpa', title: 'Data Processing Agreement (DPA / AVV)', note: 'Art. 28 GDPR — includes the technical and organisational measures (Annex 2) and the sub-processor annex (Annex 3)' },
		{ href: '/legal/sub-processors', title: 'Sub-processors', note: 'The current list, with location and purpose' },
		{ href: '/legal/terms', title: 'Terms of Service', note: '' },
		{ href: '/legal/sla', title: 'Service Level Agreement', note: '' },
		{ href: '/legal/aup', title: 'Acceptable Use Policy', note: '' },
		{ href: '/legal/privacy', title: 'Privacy Policy', note: '' },
	];

	const documentOptions = [
		'Signed DPA / AVV (Art. 28 GDPR) with the technical and organisational measures',
		'Signed confirmation of the sub-processor list',
		'Other (describe below)',
	];

	let open = $state(false);
	let selected = $state<string[]>([documentOptions[0]]);
	let language = $state<'English' | 'German'>('English');
	let company = $state('');
	let address = $state('');
	let signatory = $state('');
	let notes = $state('');
	let sending = $state(false);
	let sent = $state(false);
	let errorMsg = $state<string | null>(null);

	let canSend = $derived(selected.length > 0 && company.trim() !== '' && address.trim() !== '' && signatory.trim() !== '' && !sending);

	function toggle(opt: string) {
		selected = selected.includes(opt) ? selected.filter((s) => s !== opt) : [...selected, opt];
	}

	async function submit() {
		if (!canSend) return;
		sending = true;
		errorMsg = null;
		const message = [
			`Signed documents requested for project "${projectName}" (${projectId}).`,
			'',
			'Documents:',
			...selected.map((s) => `- ${s}`),
			`Language: ${language}`,
			'',
			`Company (legal name): ${company.trim()}`,
			`Address: ${address.trim()}`,
			`Signatory (name, role): ${signatory.trim()}`,
			notes.trim() ? `\nNotes:\n${notes.trim()}` : '',
		].join('\n');
		try {
			await api.submitSupportRequest({
				subject: `Signed documents request: ${projectName}`.slice(0, 200),
				message: message.slice(0, 10000),
				category: 'other',
				priority: 'normal',
				project_id: projectId,
			});
			sent = true;
		} catch (err) {
			if (err instanceof APIError && err.status === 403) {
				errorMsg = "Only the project's owner and its project members can request signed documents. Please ask the project owner.";
			} else {
				errorMsg = err instanceof APIError ? err.message : 'The request could not be sent. Please try again, or write to dpo@eurobase.app.';
			}
		} finally {
			sending = false;
		}
	}

	function close() {
		if (sending) return;
		open = false;
		if (sent) {
			sent = false;
			notes = '';
		}
	}
</script>

<div class="rounded-lg border border-gray-200 bg-white p-5">
	<div class="flex flex-wrap items-start justify-between gap-4">
		<div>
			<h2 class="text-lg font-semibold text-gray-900">Legal documents</h2>
			<p class="mt-1 text-sm text-gray-500">
				The Terms and the Data Processing Agreement you accepted at signup, and the policies that go with them.
			</p>
		</div>
		{#if isTeam}
			<button
				onclick={() => (open = true)}
				class="cursor-pointer inline-flex items-center gap-2 rounded-md bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 transition-colors"
			>
				<svg class="h-4 w-4" fill="none" viewBox="0 0 24 24" stroke-width="1.5" stroke="currentColor">
					<path stroke-linecap="round" stroke-linejoin="round" d="m16.862 4.487 1.687-1.688a1.875 1.875 0 1 1 2.652 2.652L10.582 16.07a4.5 4.5 0 0 1-1.897 1.13L6 18l.8-2.685a4.5 4.5 0 0 1 1.13-1.897l8.932-8.931Zm0 0L19.5 7.125M18 14v4.75A2.25 2.25 0 0 1 15.75 21H5.25A2.25 2.25 0 0 1 3 18.75V8.25A2.25 2.25 0 0 1 5.25 6H10" />
				</svg>
				Request signed documents
			</button>
		{/if}
	</div>

	<ul class="mt-4 divide-y divide-gray-100">
		{#each docs as d}
			<li class="py-2.5">
				<a href={d.href} target="_blank" rel="noopener" class="text-sm font-medium text-eurobase-700 hover:underline">{d.title} ↗</a>
				{#if d.note}<p class="text-xs text-gray-500">{d.note}</p>{/if}
			</li>
		{/each}
	</ul>
	{#if isTeam}
		<p class="mt-3 text-xs text-gray-500">
			Need copies signed by Eurobase OÜ, for example for your lawyer or auditor? Request them here; we sign and send them to your account's email address as PDF.
		</p>
	{/if}
</div>

{#if open}
	<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
	<div
		class="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4"
		role="dialog"
		aria-modal="true"
		aria-labelledby="signed-docs-title"
		tabindex="-1"
		onkeydown={(e) => { if (e.key === 'Escape') close(); }}
	>
		<div class="max-h-[90vh] w-full max-w-lg overflow-y-auto rounded-lg bg-white p-6 shadow-xl">
			{#if sent}
				<h3 id="signed-docs-title" class="text-lg font-semibold text-gray-900">Request sent</h3>
				<p class="mt-2 text-sm text-gray-600">
					We'll sign the documents and send them to your account's email address as PDF.
				</p>
				<div class="mt-6 flex justify-end">
					<button onclick={close} class="cursor-pointer rounded-md bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700">Close</button>
				</div>
			{:else}
				<h3 id="signed-docs-title" class="text-lg font-semibold text-gray-900">Request signed documents</h3>
				<p class="mt-1 text-sm text-gray-500">For project <span class="font-medium text-gray-700">{projectName}</span>. The documents name your company as the controller.</p>

				<fieldset class="mt-4">
					<legend class="text-sm font-medium text-gray-700">Documents</legend>
					{#each documentOptions as opt}
						<label class="mt-2 flex items-start gap-2 text-sm text-gray-700">
							<input type="checkbox" class="mt-0.5" checked={selected.includes(opt)} onchange={() => toggle(opt)} />
							<span>{opt}</span>
						</label>
					{/each}
				</fieldset>

				<fieldset class="mt-4">
					<legend class="text-sm font-medium text-gray-700">Language</legend>
					<div class="mt-2 flex gap-4 text-sm text-gray-700">
						<label class="flex items-center gap-2"><input type="radio" name="sd-lang" value="English" bind:group={language} /> English</label>
						<label class="flex items-center gap-2"><input type="radio" name="sd-lang" value="German" bind:group={language} /> German</label>
					</div>
				</fieldset>

				<label class="mt-4 block text-sm font-medium text-gray-700">
					Company (legal name)
					<!-- svelte-ignore a11y_autofocus -->
					<input bind:value={company} maxlength="200" autofocus class="mt-1 block w-full rounded-md border border-gray-300 px-3 py-2 text-sm" />
				</label>
				<label class="mt-3 block text-sm font-medium text-gray-700">
					Registered address
					<textarea bind:value={address} rows="2" maxlength="500" class="mt-1 block w-full rounded-md border border-gray-300 px-3 py-2 text-sm"></textarea>
				</label>
				<label class="mt-3 block text-sm font-medium text-gray-700">
					Signatory on your side (name, role)
					<input bind:value={signatory} maxlength="200" class="mt-1 block w-full rounded-md border border-gray-300 px-3 py-2 text-sm" />
				</label>
				<label class="mt-3 block text-sm font-medium text-gray-700">
					Notes <span class="font-normal text-gray-400">(optional)</span>
					<textarea bind:value={notes} rows="3" maxlength="5000" class="mt-1 block w-full rounded-md border border-gray-300 px-3 py-2 text-sm" placeholder="Anything your lawyer asked for"></textarea>
				</label>

				{#if errorMsg}<p class="mt-3 text-sm text-red-600">{errorMsg}</p>{/if}

				<div class="mt-6 flex justify-end gap-2">
					<button onclick={close} disabled={sending} class="cursor-pointer rounded-md border border-gray-300 px-4 py-2 text-sm font-medium text-gray-700 hover:bg-gray-50 disabled:cursor-not-allowed disabled:opacity-50">Cancel</button>
					<button onclick={submit} disabled={!canSend} class="cursor-pointer rounded-md bg-eurobase-600 px-4 py-2 text-sm font-medium text-white hover:bg-eurobase-700 disabled:cursor-not-allowed disabled:opacity-50">
						{sending ? 'Sending…' : 'Send request'}
					</button>
				</div>
			{/if}
		</div>
	</div>
{/if}
