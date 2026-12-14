<script lang="ts">
	// Shows warnings the gateway returned next to a successful result
	// (X-Eurobase-Warnings), e.g. a row-level-security design that is
	// expensive to plan on a database of the project's own. Stays until
	// dismissed; a new warning for the same table replaces the old one.
	import { API_WARNINGS_EVENT, apiWarningText, type APIWarning } from '$lib/api';

	let warnings = $state<APIWarning[]>([]);

	$effect(() => {
		const onWarnings = (e: Event) => {
			const list = (e as CustomEvent<APIWarning[]>).detail ?? [];
			const key = (w: APIWarning) => `${w.code}:${w.table ?? ''}`;
			const incoming = new Set(list.map(key));
			// A "more" count only belongs to the response that sent it.
			warnings = [...warnings.filter((w) => w.code !== 'more' && !incoming.has(key(w))), ...list];
		};
		window.addEventListener(API_WARNINGS_EVENT, onWarnings);
		return () => window.removeEventListener(API_WARNINGS_EVENT, onWarnings);
	});
</script>

{#if warnings.length > 0}
	<div
		role="status"
		class="fixed bottom-4 right-4 left-4 sm:left-auto sm:max-w-md z-[100] rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-900 shadow-lg"
	>
		<div class="flex items-start gap-3">
			<div class="flex-1 min-w-0 space-y-2">
				{#each warnings as w (w.code + ':' + (w.table ?? ''))}
					<p>{apiWarningText(w)}</p>
				{/each}
				<a href="/docs/rls#rls-nested" class="font-medium underline">Nested policies</a>
			</div>
			<button
				type="button"
				class="cursor-pointer rounded-lg p-1 hover:bg-amber-100"
				aria-label="Dismiss"
				onclick={() => (warnings = [])}
			>
				&times;
			</button>
		</div>
	</div>
{/if}
