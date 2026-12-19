<script lang="ts">
	import '../app.css';
	import { page } from '$app/state';

	let { children } = $props();

	// These routes set their own description; a second, generic one before
	// it is what crawlers read (every docs chapter looked the same).
	const OWN_DESCRIPTION = ['/docs', '/legal', '/pricing', '/signup'];
	let defaultDescription = $derived(
		!OWN_DESCRIPTION.some((p) => page.url.pathname === p || page.url.pathname.startsWith(p + '/'))
	);
</script>

<svelte:head>
	<title>Eurobase Console</title>
	{#if defaultDescription}
		<meta name="description" content="EU-Sovereign Backend-as-a-Service" />
	{/if}
	<link rel="preconnect" href="https://fonts.bunny.net" />
	<link href="https://fonts.bunny.net/css?family=inter:400,500,600,700" rel="stylesheet" />
</svelte:head>

{@render children()}
