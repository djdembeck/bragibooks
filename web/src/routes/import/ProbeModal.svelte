<script lang="ts">
	import type { Snippet } from 'svelte';

	let {
		open = false,
		children,
		footer
	}: {
		open?: boolean;
		children?: Snippet;
		footer?: Snippet;
	} = $props();
</script>

{#if open}
	<div class="probe-modal">
		{#if children}
			{@render children()}
		{/if}
		{#if footer}
			<div class="probe-modal-footer">
				{@render footer()}
			</div>
		{/if}
	</div>
{/if}