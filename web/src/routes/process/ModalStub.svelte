<script lang="ts">
	import type { Snippet } from 'svelte';
	// Test stub for the real Modal: renders the children and footer
	// snippets so the page's dialog controls (Remove/Cancel) are
	// clickable in tests. The native <dialog> is replaced by a plain
	// container; the open/close binding is honored so the page's
	// bind:open works.
	let {
		open = $bindable(false),
		children,
		footer,
		title
	}: {
		open?: boolean;
		children: Snippet;
		footer?: Snippet;
		title?: string;
	} = $props();
</script>

{#if open}
	<div class="modal-stub" role="dialog" aria-label={title}>
		<div class="modal-stub__body">
			{@render children()}
		</div>
		{#if footer}
			<div class="modal-stub__footer">
				{@render footer()}
			</div>
		{/if}
	</div>
{/if}