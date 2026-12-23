<script lang="ts">
	import type { SourceFormat } from '#lib/types.js';

	let { format, class: className = '' }: { format?: SourceFormat | null; class?: string } = $props();

	const codec = $derived(format?.codec?.trim() || '');
	const container = $derived(format?.container?.trim() || '');
</script>

{#if codec || container}
	<span class="source-format {className}" data-source-format>
		{#if codec}<span class="source-format__codec">{codec}</span>{/if}
		{#if container}<span class="source-format__container">{container}</span>{/if}
	</span>
{/if}

<style>
	.source-format { display: inline-flex; flex-wrap: wrap; align-items: baseline; gap: 0.25rem 0.5rem; font-family: var(--font-mono, ui-monospace, monospace); font-size: 0.75rem; line-height: 1.4; }
	.source-format__codec { font-weight: 600; }
	.source-format__container { color: var(--text-muted); text-transform: uppercase; }
	.source-format__container::before { content: '·'; margin-right: 0.5rem; }
</style>
