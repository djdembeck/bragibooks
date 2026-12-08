<script lang="ts">
	import type { Snippet } from 'svelte';
	import Modal from './Modal.svelte';
	import Button from './Button.svelte';
	import type { BookWithPeople } from '#lib/types.js';

	/**
	 * The confirm-only "Remove books" dialog shared by the Books catalog and
	 * the Queue page. The row checkboxes already made the selection, so this
	 * dialog only confirms: it lists every book that will be deleted, states
	 * that files on disk are untouched, and offers Cancel or a counted
	 * danger action. It never owns its own checkboxes — that is Match's
	 * selection-owning dialog, which stays separate.
	 *
	 * `note` carries the route-specific consequence (e.g. the Queue page's
	 * re-import requirement) so both callers keep their honest copy.
	 */
	let {
		open = $bindable(false),
		books,
		// Books skipped because a processing job owns them (the caller's
		// active-job guard); rendered as an explanatory line, never deleted.
		skipped = [] as BookWithPeople[],
		loading = false,
		busy = false,
		note = '',
		error,
		onconfirm,
		oncancel
	}: {
		open?: boolean;
		books: BookWithPeople[];
		skipped?: BookWithPeople[];
		loading?: boolean;
		busy?: boolean;
		note?: string;
		/** The failure that stopped the last delete loop, shown inside the
		 *  dialog so the error is on the active surface, not behind it. */
		error?: string | null;
		onconfirm: () => void;
		oncancel?: () => void;
	} = $props();

	function cancel() {
		if (busy) return;
		open = false;
		oncancel?.();
	}
</script>

<Modal
	bind:open
	title="Remove books"
	closeDisabled={busy}
	beforeClose={() => !busy}
>
	<p class="text-sm text-[var(--text-secondary)]">
		{books.length} book{books.length === 1 ? '' : 's'} will be removed from the library.
		Files on disk are not touched.{#if note} {note}{/if}
	</p>
	{#if skipped.length > 0}
		<p class="mt-2 text-sm text-[var(--text-muted)]">
			{skipped.length} selected book{skipped.length === 1 ? ' is' : 's are'} skipped — a queued or running
			processing job owns {skipped.length === 1 ? 'it' : 'them'}. Cancel the job first to remove the book.
		</p>
	{/if}
	{#if error}
		<p class="mt-2 text-sm text-[var(--state-red)]" role="alert">{error}</p>
	{/if}
	{#if loading}
		<p class="mt-3 text-sm text-[var(--text-muted)]">Loading the list…</p>
	{:else if books.length > 0}
		<ul class="mt-3 max-h-72 overflow-y-auto rounded-sm border border-[var(--border-subtle)]" aria-label="Books to remove">
			{#each books as book (book.id)}
				<li class="border-b border-[var(--border-subtle)] px-3 py-2 last:border-b-0">
					<p class="truncate text-sm" title={book.title}>{book.title}</p>
					<p class="truncate text-xs text-[var(--text-muted)]">
						{book.authors.map((a) => a.name).join(', ') || 'Unknown author'}
						{#if book.series} · {book.series}{/if}
					</p>
				</li>
			{/each}
		</ul>
	{/if}
	{#snippet footer()}
		<div class="flex items-center gap-2">
			<Button variant="ghost" disabled={busy} onclick={cancel}>Cancel</Button>
			<Button variant="danger" loading={busy} disabled={loading || books.length === 0} onclick={onconfirm}>
				Remove {books.length} {books.length === 1 ? 'book' : 'books'}
			</Button>
		</div>
	{/snippet}
</Modal>