<script lang="ts">
	import type { Snippet } from 'svelte';
	// Test stub for the real Alert: renders the message, the actions slot,
	// and the retry button (the page's banner actions and the row-action
	// Retry are asserted in tests). Everything else is inert.
	let {
		children,
		actions,
		onretry,
		retryDisabled = false
	}: {
		children: Snippet;
		actions?: Snippet;
		onretry?: () => void;
		retryDisabled?: boolean;
	} = $props();
</script>

<div class="alert">
	{@render children()}
	{#if actions}
		{@render actions()}
	{/if}
	{#if onretry}
		<button class="alert-retry" disabled={retryDisabled} onclick={onretry}>Retry</button>
	{/if}
</div>
