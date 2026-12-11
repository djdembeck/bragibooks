<script lang="ts">
	import type { Snippet } from 'svelte';

	// Test stub for the shared Alert: renders the message and a Retry
	// button wired to onretry (the real Alert's contract) so the bulk
	// error Retry surface is assertable without the full alert chrome.
	let {
		onretry,
		children
	}: {
		onretry?: () => void;
		children?: Snippet;
	} = $props();
</script>

<div role="alert">
	{#if children}{@render children()}{/if}
	{#if onretry}
		<button type="button" aria-label="Retry" onclick={onretry}>Retry</button>
	{/if}
</div>