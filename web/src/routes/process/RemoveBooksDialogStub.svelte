<script lang="ts">
	import type { BookWithPeople } from '#lib/types.js';
	import ButtonStub from './ButtonStub.svelte';

	// Test stub for the shared RemoveBooksDialog: renders the same
	// contract the real component exposes (books list, Cancel, and the
	// counted danger action wired to onconfirm) so the page's removal
	// flow is assertable without the native dialog.
	let {
		open = $bindable(false),
		books,
		busy = false,
		error,
		onconfirm,
		oncancel
	}: {
		open?: boolean;
		books: BookWithPeople[];
		busy?: boolean;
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

{#if open}
	<div class="modal-stub" role="dialog" aria-label="Remove books">
		<ul aria-label="Books to remove">
			{#each books as book (book.id)}
				<li>{book.title}</li>
			{/each}
		</ul>
		{#if error}
			<p role="alert">{error}</p>
		{/if}
		<ButtonStub disabled={busy} onclick={cancel}>Cancel</ButtonStub>
		<ButtonStub loading={busy} disabled={books.length === 0} onclick={onconfirm}>
			Remove {books.length} {books.length === 1 ? 'book' : 'books'}
		</ButtonStub>
	</div>
{/if}