<script lang="ts">
	import type { Snippet } from 'svelte';

	// Minimal stand-in for the real Alert used by the bulk bar: renders the
	// error message and a Retry button wired to onretry (the real Alert's
	// contract). The real Alert renders through a factory import and loses
	// its snippet context in this test environment; this stub keeps both.
	let {
		children,
		onretry,
		retryDisabled = false
	}: {
		children?: Snippet;
		onretry?: () => void;
		retryDisabled?: boolean;
	} = $props();
</script>

<div role="alert">
	{#if children}{@render children()}{/if}
	{#if onretry}
		<button type="button" aria-label="Retry" disabled={retryDisabled} onclick={onretry}>Retry</button>
	{/if}
</div>
