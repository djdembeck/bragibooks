<script lang="ts">
	import { Modal, Button, Spinner } from '#lib/components/index.js';
	import { Copy, Check } from '@lucide/svelte';
	import type { AsinCheckRow, AsinCheckSummary } from '#lib/asinCheck.js';

	/**
	 * The ASIN pre-import catalog check dialog. Presentational: the page
	 * owns all state and callbacks. Three phases:
	 *
	 *  - `confirm`: name the count and the API-call warning; the footer
	 *    offers Cancel + "Check {n}".
	 *  - `running`: spinner + live progress ("Checking X of N…") and the
	 *    counts line; the footer Cancel stops the run. The dialog refuses
	 *    dismissal while running via `beforeClose` (Escape/backdrop/X are
	 *    gated; the honest stop is the footer Cancel).
	 *  - `done`: summary block; a "Show missing" toggle reveals the
	 *    not-found list (missing rows, plus every failed row with its
	 *    error) under the summary, and a "Copy all ASINs" action copies the
	 *    ASINs one-per-line to the clipboard. The footer offers Close +
	 *    "Import {n} existing" (disabled when nothing exists).
	 */
	let {
		open = $bindable(false),
		phase,
		rows,
		summary,
		importableCount = 0,
		importing = false,
		importingCount = 0,
		importElapsedLabel = '',
		error = null,
		lastDelayMs = null,
		onconfirm,
		oncancel,
		onimport,
		onclose
	}: {
		open?: boolean;
		phase: 'confirm' | 'running' | 'done';
		rows: AsinCheckRow[];
		summary: AsinCheckSummary;
		/** Count of confirmed source paths the import action would POST. */
		importableCount?: number;
		/** True while the import POST is in flight: the dialog refuses
		 *  dismissal and the footer shows the elapsed-time status. */
		importing?: boolean;
		/** The source count frozen at submit time, so the in-flight status
		 *  keeps naming the batch the POST is importing even if a background
		 *  re-list drains the live importable count mid-import. */
		importingCount?: number;
		/** Elapsed-time suffix ("12s", "1m 24s") while the import runs,
		 *  or '' before the first second has passed. */
		importElapsedLabel?: string;
		/** Fatal run error (transport/config) shown in the dialog. */
		error?: string | null;
		/** The last delay the runner produced (for the cooldown message). */
		lastDelayMs?: number | null;
		onconfirm: () => void;
		oncancel: () => void;
		onimport: () => void;
		onclose: () => void;
	} = $props();

	// The lookup count: every row the check covers, excluding skipped rows
	// (ambiguous rows are counted but never looked up).
	const checkedCount = $derived(rows.length - summary.skipped);
	// The import count: the number of confirmed srcPaths the import action
	// would POST. The page computes this from the check result and passes it
	// here, so the button label matches what importExistingAsins() imports.
	const existsCount = $derived(importableCount ?? 0);

	// Rows that could not be resolved or are not in the catalog: the done
	// phase lists them so the user sees what the check could not clear.
	const notFoundRows = $derived(
		rows.filter((r) => r.state === 'missing' || r.state === 'failed')
	);

	// The ASINs to copy: every not-found row's ASIN, one per line.
	const notFoundAsins = $derived(notFoundRows.map((r) => r.asin).filter((a): a is string => a !== null));

	// The not-found list is collapsed by default; the toggle reveals it.
	let listExpanded = $state(false);
	// The copy action's transient state, mirroring the Settings key copy.
	let copyState = $state<'idle' | 'copied' | 'failed'>('idle');
	let copyTimer: ReturnType<typeof setTimeout> | undefined;

	function toggleList() {
		listExpanded = !listExpanded;
	}

	async function copyAsins() {
		const text = notFoundAsins.join('\n');
		if (!text) return;
		clearTimeout(copyTimer);
		try {
			if (navigator.clipboard?.writeText) {
				await navigator.clipboard.writeText(text);
			} else {
				// Plain-HTTP LAN origins have no Clipboard API. Fall back to
				// a temporary textarea so the ASINs are still captured. The
				// textarea must live inside the open <dialog> (Modal renders
				// the dialog element) or it cannot be focused and the
				// execCommand selection silently fails.
				const host = (document.querySelector('dialog[open]') as HTMLElement | null) ?? document.body;
				const ta = document.createElement('textarea');
				ta.value = text;
				ta.setAttribute('readonly', '');
				ta.style.position = 'absolute';
				ta.style.opacity = '0';
				host.appendChild(ta);
				try {
					ta.select();
					ta.setSelectionRange(0, text.length);
					const ok = document.execCommand('copy');
					if (!ok) throw new Error('copy was rejected');
				} finally {
					ta.remove();
				}
			}
			copyState = 'copied';
		} catch {
			copyState = 'failed';
		}
		copyTimer = setTimeout(() => {
			copyState = 'idle';
		}, 4000);
	}
</script>

<Modal
	bind:open
	title={importing ? 'Importing confirmed sources' : 'Check ASINs against AudiobookDB'}
	closeDisabled={phase === 'running' || importing}
	closeHint={importing ? 'The dialog stays open until the import finishes.' : undefined}
	beforeClose={() => phase !== 'running' && !importing}
>
	{#if importing}
		<!-- The import POST is in flight: the server extracts cover art and
		     source metadata for every confirmed book (up to a minute each)
		     before it answers, so the wait is long. Show it honestly and
		     refuse dismissal — a closed dialog would strand the operator
		     with no way to know the import is still running. -->
		<div class="flex items-center gap-2" role="status" aria-live="polite">
			<Spinner size="1rem" />
			<span class="text-sm text-[var(--text-secondary)]">
				Importing {importingCount} confirmed source{importingCount === 1 ? '' : 's'}…
			</span>
		</div>
		<!-- The elapsed counter is visual only: it ticks every second, so
		     announcing it would spam a screen reader for the whole import.
		     The status region above announces the operation once. -->
		<p class="mt-2 text-sm text-[var(--text-muted)]">
			Reading source metadata for each book{importElapsedLabel ? ` — ${importElapsedLabel} elapsed` : ''}.
			This can take a few minutes for a large batch.
		</p>
		<p class="mt-1 text-xs text-[var(--text-muted)]">
			The dialog stays open until the import finishes.
		</p>
	{:else if phase === 'confirm'}
		<p class="text-sm text-[var(--text-secondary)]">
			Check {checkedCount} ASIN{checkedCount === 1 ? '' : 's'} against the AudiobookDB catalog. This
			makes {checkedCount} API call{checkedCount === 1 ? '' : 's'} to audiobookdb.org.
		</p>
		<p class="mt-2 text-xs text-[var(--text-muted)]">
			Each ASIN costs one catalog request; the daily quota is shown in Settings → AudiobookDB.
		</p>
		{#if summary.skipped > 0}
			<p class="mt-2 text-sm text-[var(--text-muted)]">
				{summary.skipped} row{summary.skipped === 1 ? ' is' : 's are'} skipped: multiple ASINs were
				detected in the source.
			</p>
		{/if}
	{:else if phase === 'running'}
		<div class="flex items-center gap-2" role="status" aria-live="polite">
			<Spinner size="1rem" />
			<span class="text-sm text-[var(--text-secondary)]">
				Checking {summary.checked} of {summary.pending + summary.checked}…
			</span>
		</div>
		{#if lastDelayMs != null}
			<p class="mt-1 text-sm text-[var(--state-amber)]" aria-live="polite">
				Rate limited — retrying in {Math.ceil(lastDelayMs / 1000)}s…
			</p>
		{/if}
		<p class="mt-2 text-sm text-[var(--text-muted)]" aria-live="polite">
			{summary.exists} found · {summary.missing} missing · {summary.failed} failed
		</p>
	{:else if phase === 'done'}
		<p class="text-sm text-[var(--text-secondary)]">
			{summary.exists} of {summary.total - summary.skipped} ASINs exist in the catalog.
		</p>
		{#if notFoundRows.length > 0}
			<div class="mt-2 flex flex-wrap items-center gap-2">
				<button
					type="button"
					class="inline-flex min-h-[44px] items-center text-sm text-[var(--text-secondary)] hover:text-[var(--text)] hover:underline"
					onclick={toggleList}
					aria-expanded={listExpanded}
				>
					{listExpanded ? 'Hide' : 'Show'} ASINs not confirmed in AudiobookDB
				</button>
				{#if listExpanded}
					<Button variant="secondary" onclick={copyAsins}>
						{#if copyState === 'copied'}
							<Check class="h-4 w-4" aria-hidden="true" />
							Copied
						{:else if copyState === 'failed'}
							<Copy class="h-4 w-4" aria-hidden="true" />
							Copy failed
						{:else}
							<Copy class="h-4 w-4" aria-hidden="true" />
							Copy all ASINs
						{/if}
					</Button>
				{/if}
			</div>
			{#if listExpanded && copyState === 'failed'}
				<p class="mt-1 text-xs text-[var(--state-red)]" role="alert">
					Copy failed — select the ASINs below and press Control+C or Command+C.
				</p>
			{/if}
			<ul
				class="mt-2 max-h-64 overflow-y-auto rounded-sm border border-[var(--border-subtle)]"
				class:asincheck-list-hidden={!listExpanded}
				aria-label="ASINs not confirmed in AudiobookDB"
			>
				{#each notFoundRows as row (row.id)}
					<li class="border-b border-[var(--border-subtle)] px-3 py-2 last:border-b-0">
						<div class="flex items-center gap-2">
							<span
								class={row.state === 'failed' ? 'asincheck-failed-mark' : 'asincheck-missing-mark'}
								aria-hidden="true"
							></span>
							<p class="min-w-0 flex-1 truncate text-sm" title={row.name}>{row.name} — {row.asin}</p>
							<span class={row.state === 'failed' ? 'asincheck-failed-label' : 'asincheck-missing-label'}>
								{row.state === 'failed' ? 'unresolved' : 'missing'}
							</span>
						</div>
						{#if row.state === 'failed' && row.error}
							<p class="mt-0.5 truncate text-xs text-[var(--state-red)]" title={row.error}>{row.error}</p>
						{/if}
					</li>
				{/each}
			</ul>
		{/if}
	{/if}
	{#if error}
		<p class="mt-2 text-sm text-[var(--state-red)]" role="alert">{error}</p>
	{/if}
	{#snippet footer()}
		{#if phase === 'confirm'}
			<div class="flex items-center gap-2">
				<Button variant="ghost" onclick={oncancel}>Cancel</Button>
				<Button variant="primary" disabled={checkedCount === 0} onclick={onconfirm}>
					{checkedCount === 0 ? 'Nothing to check' : `Check ${checkedCount}`}
				</Button>
			</div>
		{:else if phase === 'running'}
			<div class="flex items-center gap-2">
				<Button variant="ghost" onclick={oncancel}>Cancel</Button>
			</div>
		{:else if importing}
			<div class="flex items-center gap-2">
				<Button variant="primary" loading disabled={true}>
					{importElapsedLabel ? `Importing… ${importElapsedLabel}` : 'Importing…'}
				</Button>
			</div>
	{:else}
			<div class="flex items-center gap-2">
				<Button variant="ghost" onclick={onclose}>Close</Button>
				<Button variant="primary" disabled={existsCount === 0} onclick={onimport}>
					{existsCount === 0 ? 'Nothing to import' : `Import ${existsCount} existing`}
				</Button>
			</div>
		{/if}
	{/snippet}
</Modal>

<style>
	/* The not-found list is collapsed by default; the toggle reveals it
	   under the summary. On phone widths the list is hidden until the toggle
	   flips it; on desktop it is also hidden until toggled (the toggle is the
	   single reveal path at every width). */
	.asincheck-list-hidden {
		display: none;
	}

	/* The missing marker: a small amber dot plus a "missing" label, so a
	   not-found row never reads like the success state. Amber is the app's
	   attention vocabulary (the same hue the Match page uses for a low
	   match), not a new color. */
	.asincheck-missing-mark {
		display: inline-block;
		width: 0.5rem;
		height: 0.5rem;
		flex-shrink: 0;
		border-radius: 9999px;
		background: var(--state-amber);
	}

	.asincheck-missing-label {
		flex-shrink: 0;
		font-size: 0.72rem;
		font-weight: 600;
		color: var(--state-amber);
	}

	/* A failed row is unresolved, not a confirmed miss: it gets the red
	   error hue so the two states never read the same. */
	.asincheck-failed-mark {
		display: inline-block;
		width: 0.5rem;
		height: 0.5rem;
		flex-shrink: 0;
		border-radius: 9999px;
		background: var(--state-red);
	}

	.asincheck-failed-label {
		flex-shrink: 0;
		font-size: 0.72rem;
		font-weight: 600;
		color: var(--state-red);
	}
</style>