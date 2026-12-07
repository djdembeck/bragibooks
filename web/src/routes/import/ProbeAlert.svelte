<script lang="ts">
	import type { Snippet } from 'svelte';

	let {
		children,
		actions,
		onretry
	}: {
		children?: Snippet;
		actions?: Snippet;
		onretry?: () => void;
	} = $props();
</script>

<div role="status">
	{#if children}
		{@render children()}
	{/if}
	{#if actions}
		{@render actions()}
	{/if}
	{#if onretry}
		<button type="button" onclick={onretry}>Retry</button>
	{/if}
</div>
