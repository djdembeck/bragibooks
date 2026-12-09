<script lang="ts">
	import { tick } from 'svelte';
	import { buildSuppliedMetadata, engineTokens, parseParts, serializeParts, validateScheme, type Part, type TokenKey } from '#lib/scheme.js';
	import { post } from '#lib/api.js';
	import { toCleanedError } from '#lib/adbError.js';

	let { value = $bindable(''), outputDir = '', allowEmpty = false }: {
		value?: string;
		outputDir?: string;
		allowEmpty?: boolean;
	} = $props();

	let parts = $state<Part[]>(parseParts(value));
	let sel = $state<number | null>(null);
	// With allowEmpty (an optional override field) an empty format is a
	// valid state that inherits the global at queue time; the builder's
	// "add at least one element" and the empty-state "not applied" verdict
	// would contradict the field's "leave empty" help. Real validation for
	// non-empty values is unchanged.
	const isEmpty = $derived(serializeParts(parts) === '');
	const { errors: allErrors } = $derived.by(() => {
		// validateScheme reads the engine token registry through the store's
		// get(), which is not a runes-reactive read. Touch the store so a
		// capability refresh (an engine swap while Settings keeps this
		// builder mounted) recomputes token-dependent errors without waiting
		// for a format edit.
		void $engineTokens;
		return validateScheme(parts);
	});
	const errors = $derived(allowEmpty && isEmpty ? [] : allErrors);

	// Live name example: the ENGINE's non-mutating job preview over the
	// sample metadata in previewMetadata (the engine's capability examples,
	// plus Bragi-shaped ids; Bragi does not resolve a sample book locally).
	// Debounced, and stale responses are discarded so a slow preview can
	// never paint over a newer edit.
	let exampleRel = $state('');
	let exampleLoading = $state(false);
	let exampleError = $state<string | null>(null);
	let previewSeq = 0;
	// The preview resolves the RELATIVE path; the root is derived from the
	// CURRENT outputDir so a directory change after the response lands
	// re-renders immediately (a callback-only read is not a tracked
	// dependency and would keep showing the stale root).
	const example = $derived(
		exampleRel ? (outputDir ? `${outputDir.replace(/\/+$/, '')}/${exampleRel}` : exampleRel) : ''
	);

	// A signature of the token examples the preview resolves with: an engine
	// swap refreshes the token registry, and an unchanged format must still
	// re-run this effect (the preview would otherwise show the old engine's
	// example until the format is edited). It is computed INSIDE the effect
	// body — reading $engineTokens there registers the store as a tracked
	// dependency (a plain const at component init would be read once and the
	// effect would never re-run on a registry refresh).
	$effect(() => {
		const format = serializeParts(parts);
		// Tracked dependency: re-run on capability change (F-41).
		void $engineTokens.map((t) => `${t.name}:${t.value}`).join('|');
		if (!format) {
			// Invalidate any in-flight preview: the cleanup only clears the
			// debounce timer, so a POST that already started would still pass
			// the sequence check and restore a path or error for the cleared
			// format. Advancing previewSeq here drops it.
			previewSeq++;
			exampleRel = '';
			exampleError = null;
			exampleLoading = false;
			return;
		}
		const seq = ++previewSeq;
		exampleLoading = true;
		exampleError = null;
		const timer = setTimeout(async () => {
			try {
				const metadata = previewMetadata();
				const resp = await post<{ relative_path: string }>('/engine/preview', {
					metadata,
					path_format: format
				});
				if (seq !== previewSeq) return; // a newer edit superseded this one
				exampleRel = resp.relative_path;
			} catch (e) {
				if (seq !== previewSeq) return;
				exampleRel = '';
				exampleError = toCleanedError(e).message;
			} finally {
				if (seq === previewSeq) exampleLoading = false;
			}
		}, 250);
		return () => clearTimeout(timer);
	});

	/** The engine's sample values for each token, in the effective
	 *  snapshot shape the preview endpoint decodes (SuppliedMetadata: arrays
	 *  for people/genres, and Bragi-shaped AudiobookDB ids for metadata_id and
	 *  book_id rather than the engine's catalog-id examples). People tokens
	 *  are selected from the capability vocabulary (plural preferred) so the
	 *  example matches what a real job sends. Shared with scheme.test.ts for
	 *  parity. */
	function previewMetadata(): Record<string, unknown> {
		return buildSuppliedMetadata($engineTokens);
	}

	// Single sync point: external writes to `value` (page load, other
	// programmatic updates) re-parse. Own mutations always write
	// value = serializeParts(parts) synchronously right after, so the
	// guard below makes the effect a no-op after own writes.
	$effect(() => {
		if (value !== serializeParts(parts)) {
			sel = null;
			parts = parseParts(value);
		}
	});

	function mutate(next: Part[], nextSel: number | null) {
		parts = next;
		sel = nextSel;
		value = serializeParts(parts);
	}

	function insertAfter(index: number, part: Part) {
		const next = [...parts.slice(0, index + 1), part, ...parts.slice(index + 1)];
		mutate(next, index + 1);
	}

	function insertToken(key: TokenKey) {
		insertPart({ kind: 'token', key });
	}

	function insertText() {
		insertPart({ kind: 'text', value: '' });
	}

	function insertSep() {
		insertPart({ kind: 'sep' });
	}

	/**
	 * Insert after the selected part (or append), select the new part, and
	 * move focus to it once the DOM has caught up.
	 */
	function insertPart(part: Part) {
		const insertedAt = (sel === null ? parts.length - 1 : sel) + 1;
		insertAfter(sel === null ? parts.length - 1 : sel, part);
		void tick().then(() => focusPart(insertedAt));
	}

	function removeAt(i: number): number | null {
		const nextSel = Math.min(i, parts.length - 2) >= 0 ? Math.min(i, parts.length - 2) : null;
		mutate([...parts.slice(0, i), ...parts.slice(i + 1)], nextSel);
		return nextSel;
	}

	function removePart(i: number) {
		const nextSel = removeAt(i);
		if (nextSel !== null) {
			// Defer: the keyed list re-renders before the node is
			// addressable — same post-render mechanism as reorder.
			void tick().then(() => focusPart(nextSel));
		}
	}

	function movePart(i: number, dir: -1 | 1) {
		const j = i + dir;
		if (j < 0 || j >= parts.length) return false;
		const next = [...parts];
		[next[i], next[j]] = [next[j], next[i]];
		mutate(next, j);
		return true;
	}

	// Pointer path for the same move the Alt/Meta+Arrow handler performs.
	// Focus stays on the tapped control: a touch user moves several
	// positions in a row, and yanking focus to the part would drop the
	// button out from under the next tap (and raise the on-screen keyboard
	// for a literal text part).
	function moveSelected(dir: -1 | 1) {
		if (sel === null) return;
		const keyboard = document.activeElement?.classList.contains('pbf-action') ?? false;
		if (!movePart(sel, dir)) return;
		// At a boundary the activated button disables itself, which would
		// drop keyboard focus to the document. Hand it to the move control
		// that stays live on the other side. Deferred: the enabled state
		// only reaches the DOM after the update, and a disabled button
		// cannot take focus.
		if (keyboard && (dir === 1 ? sel === parts.length - 1 : sel === 0)) {
			const next = dir === 1 ? moveLeftEl : moveRightEl;
			void tick().then(() => next?.focus());
		}
	}

	// Selected-part removal also covers literal text parts, which have no
	// inline × control (they are inputs, not chips).
	function removeSelected() {
		if (sel === null) return;
		const keyboard = document.activeElement?.classList.contains('pbf-action') ?? false;
		removeAt(sel);
		// Removing the final part unmounts the row, and with it the focused
		// Remove button. Park focus on the palette so the builder keeps a
		// reachable target instead of falling back to the document.
		if (keyboard && parts.length === 0) focusPalette();
	}

	function focusPalette() {
		paletteEl?.querySelector<HTMLButtonElement>('.pbf-chip')?.focus();
	}

	function textInput(i: number) {
		return (e: Event) => {
			const el = e.currentTarget as HTMLInputElement;
			const clean = el.value.replace(/\//g, '');
			if (clean !== el.value) el.value = clean;
			const next = parts.map((p, k) => (k === i ? ({ kind: 'text', value: clean } as Part) : p));
			parts = next;
			value = serializeParts(parts);
		};
	}

	function onStripKeydown(e: KeyboardEvent) {
		if (
			e.target instanceof HTMLInputElement &&
			!e.altKey &&
			(e.key === 'ArrowLeft' || e.key === 'ArrowRight')
		) {
			return; // native caret movement
		}
		const target = e.target as HTMLElement;
		// Every part control carries data-idx (button and input); the
		// focused one is the active part. `sel` (kept in sync via part
		// onfocus) covers only events with no part target.
		const idxAttr = target.dataset?.idx;
		const active = idxAttr !== undefined ? Number(idxAttr) : sel;
		if (active === null || active === undefined || Number.isNaN(active)) return;

		if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
			const dir = e.key === 'ArrowLeft' ? -1 : 1;
			if (e.altKey || e.metaKey) {
				if (movePart(active, dir as -1 | 1)) {
					e.preventDefault();
					// Defer: the keyed list swaps its nodes on re-render.
					void tick().then(() => focusPart(active + dir));
				}
			} else {
				e.preventDefault();
				const next = (active + dir + parts.length) % parts.length;
				sel = next;
				focusPart(next);
			}
		} else if (e.key === 'Delete' || e.key === 'Backspace') {
			const p = parts[active];
			if (p.kind === 'text' && p.value !== '') return; // native caret edit
			e.preventDefault();
			removePart(active);
		}
	}

	function focusPart(i: number) {
		if (i < 0 || i >= parts.length) return;
		const node = stripEl?.querySelector(`[data-idx="${i}"]`);
		if (node instanceof HTMLButtonElement || node instanceof HTMLInputElement) {
			node.focus();
		}
	}

	let stripEl: HTMLDivElement | undefined = $state();
	let paletteEl: HTMLDivElement | undefined = $state();
	let moveLeftEl: HTMLButtonElement | undefined = $state();
	let moveRightEl: HTMLButtonElement | undefined = $state();
</script>

<div class="pbf">
	<div class="pbf-palette" role="group" aria-label="Insert path parts" bind:this={paletteEl}>
		{#each $engineTokens as token (token.name)}
			<button type="button" class="pbf-chip pbf-chip--token" title={token.value} aria-label={`Insert ${token.name}`} onclick={() => insertToken(token.name)}>
				{token.name}
			</button>
		{/each}
		<button type="button" class="pbf-chip" title="Insert literal path text" aria-label="Insert path text" onclick={insertText}>Text</button>
		<button type="button" class="pbf-chip" title="Insert a subdirectory separator" aria-label="Insert separator" onclick={insertSep}>/</button>
	</div>

	<!-- svelte-ignore a11y_no_noninteractive_element_interactions: the strip is a keyboard-operable container; keydown dispatches to focused children -->
	<div class="pbf-strip" bind:this={stripEl} role="group" aria-label="Output path format" data-invalid={errors.length > 0 ? 'true' : 'false'} onkeydown={onStripKeydown}>
		{#each parts as p, i (i)}
			{#if p.kind === 'token'}
				<button type="button" class="pbf-part pbf-token" data-idx={i} aria-pressed={sel === i} aria-label="{p.key} — Delete to remove, Alt+Arrows to move" onfocus={() => (sel = i)} onclick={() => (sel = i)}>
					{p.key}
					<!-- Pointer-only remove: role="button" span (a nested
					     <button> is invalid inside a button), deliberately not a tab
					     stop — the chip itself carries keyboard removal (Delete). -->
					<!-- svelte-ignore a11y_interactive_supports_focus -->
					<!-- svelte-ignore a11y_click_events_have_key_events -->
					<span class="pbf-x" role="button" aria-label="Remove {p.key} part" onclick={(e) => { e.stopPropagation(); removePart(i); }}>×</span>
				</button>{:else if p.kind === 'sep'}
				<button type="button" class="pbf-part pbf-sep" data-idx={i} aria-pressed={sel === i} aria-label="Separator — Delete to remove, Alt+Arrows to move" onfocus={() => (sel = i)} onclick={() => (sel = i)}>
					/
					<!-- svelte-ignore a11y_interactive_supports_focus -->
					<!-- svelte-ignore a11y_click_events_have_key_events -->
					<span class="pbf-x" role="button" aria-label="Remove separator" onclick={(e) => { e.stopPropagation(); removePart(i); }}>×</span>
				</button>{:else}
				<input
					class="pbf-text"
					type="text"
					data-idx={i}
					data-selected={sel === i ? 'true' : 'false'}
					value={p.value}
					aria-label={`Path text ${i + 1} of ${parts.length}`}
					oninput={textInput(i)}
					onfocus={() => (sel = i)}
				/>
			{/if}
		{/each}
		{#if parts.length === 0}
			<span class="pbf-empty">{allowEmpty ? 'Leave empty to inherit the global path format, or click a part above to start.' : 'Click a part above to start.'}</span>
		{/if}
	</div>

	<!-- Reorder and removal without a keyboard: the strip's move gesture is
	     Alt+Arrows, which a touch-only device cannot send. Selecting a part
	     (tap/focus) exposes the same move plus removal for every part kind,
	     including literal text inputs that carry no inline ×. -->
	{#if sel !== null && parts.length > 0}
		<div class="pbf-actions" role="group" aria-label={`Selected part ${sel + 1} of ${parts.length}`}>
			<button type="button" class="pbf-action" bind:this={moveLeftEl} disabled={sel === 0} onclick={() => moveSelected(-1)}>Move left</button>
			<button type="button" class="pbf-action" bind:this={moveRightEl} disabled={sel === parts.length - 1} onclick={() => moveSelected(1)}>Move right</button>
			<button type="button" class="pbf-action" onclick={removeSelected}>Remove</button>
		</div>
	{/if}

	{#if errors.length > 0}
		<p class="pbf-errors" role="alert">{errors.join(' ')}</p>
	{/if}
	<p class="pbf-preview-label">
		Example: engine preview with sample values{allowEmpty && isEmpty ? ' — leaving this empty uses the global path format' : errors.length > 0 ? ' — format is invalid, not applied' : exampleError ? ' — preview unavailable' : exampleLoading ? ' — resolving…' : outputDir ? '' : ' — output folder not set'}:
	</p>
	<code class="pbf-preview">{example || (exampleError ? 'preview unavailable' : '—')}</code>
</div>

<style>
	.pbf {
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
	}

	.pbf-palette {
		display: flex;
		flex-wrap: wrap;
		gap: 0.375rem;
	}

	.pbf-chip {
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		font-size: 12px;
		font-weight: 600;
		height: 1.75rem;
		padding: 0 0.5rem;
		border: 1px solid var(--border);
		border-radius: 4px;
		background: var(--surface);
		color: var(--text-secondary);
		cursor: pointer;
		transition:
			background var(--duration-fast) var(--ease-out),
			border-color var(--duration-fast) var(--ease-out);
	}

	.pbf-chip:hover {
		background: var(--surface-hover);
		border-color: var(--border-strong);
	}

	.pbf-chip--token {
		background: var(--accent-wash);
		color: var(--accent-wash-ink);
	}

	.pbf-strip {
		display: flex;
		flex-wrap: wrap;
		gap: 0.375rem;
		align-items: center;
		background: var(--surface);
		border: 1px solid var(--border-strong);
		border-radius: var(--radius-sm);
		min-height: 2.75rem;
		padding: 0.375rem;
	}

	.pbf-strip[data-invalid='true'] {
		border-color: var(--state-red);
	}

	/* Selected-part actions. Pointer-visible only (the keyboard path is the
	   strip itself); real buttons so a touch tap lands on the control rather
	   than the chip underneath. */
	.pbf-actions {
		display: flex;
		flex-wrap: wrap;
		gap: 0.375rem;
		align-items: center;
	}

	.pbf-action {
		font-size: 12px;
		font-weight: 600;
		min-height: 2rem;
		padding: 0 0.625rem;
		border: 1px solid var(--border);
		border-radius: 4px;
		background: var(--surface);
		color: var(--text-secondary);
		cursor: pointer;
	}

	.pbf-action:hover:not(:disabled) {
		background: var(--surface-hover);
		border-color: var(--border-strong);
	}

	.pbf-action:disabled {
		opacity: 0.45;
		cursor: default;
	}

	.pbf-part {
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		font-size: 12.5px;
		font-weight: 600;
		display: inline-flex;
		align-items: center;
		gap: 0.25rem;
		min-height: 1.75rem;
		padding: 0.25rem 0.5rem;
		border-radius: 4px;
		cursor: pointer;
		transition:
			border-color var(--duration-fast) var(--ease-out),
			box-shadow var(--duration-fast) var(--ease-out);
	}

	.pbf-token {
		background: var(--accent-wash);
		border: 1px solid var(--border);
		color: var(--accent-wash-ink);
	}

	.pbf-sep {
		background: transparent;
		border: 1px solid transparent;
		color: var(--text-muted);
		min-width: 1.5rem;
		justify-content: center;
	}

	.pbf-part[aria-pressed='true'] {
		box-shadow: inset 0 0 0 1px var(--workspace-action);
	}

	.pbf-part:hover {
		border-color: var(--workspace-action);
	}

	@media (prefers-reduced-motion: reduce) {
		.pbf-chip,
		.pbf-part {
			transition: none;
		}
	}

	.pbf-x {
		/* Real hit box: a bare 12px glyph inside the chip means a near-miss
		   tap selects the part instead of removing it. */
		display: inline-flex;
		flex: none;
		align-items: center;
		justify-content: center;
		inline-size: 1.25rem;
		block-size: 1.25rem;
		margin-inline-end: -0.25rem;
		border-radius: 3px;
		font-size: 14px;
		color: var(--text-muted);
		opacity: 0;
		line-height: 1;
		cursor: pointer;
	}

	.pbf-x:hover {
		background: var(--surface-hover);
		color: var(--text);
	}

	.pbf-token:hover .pbf-x,
	.pbf-token:focus-within .pbf-x,
	.pbf-sep:hover .pbf-x,
	.pbf-sep:focus-within .pbf-x {
		opacity: 1;
	}

	@media (pointer: coarse) {
		/* No hover on touch: keep the removal affordance visible, and give
		   the inline remove a full chip-height box so a tap near the glyph
		   still removes instead of selecting the part. */
		.pbf-token .pbf-x,
		.pbf-sep .pbf-x {
			opacity: 1;
		}

		.pbf-x {
			inline-size: 2rem;
			block-size: 2rem;
			margin-inline-end: -0.5rem;
			font-size: 16px;
		}

		/* Larger touch geometry on phone-class screens (system 44px floor for
		   the primary input controls). */
		.pbf-chip,
		.pbf-part,
		.pbf-text,
		.pbf-action {
			min-height: 2.5rem;
		}

		.pbf-palette,
		.pbf-strip,
		.pbf-actions {
			gap: 0.5rem;
		}
	}

	.pbf-text {
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		font-size: 12.5px;
		background: transparent;
		border: 1px dashed var(--border-strong);
		border-radius: 4px;
		padding: 0.25rem 0.4rem;
		min-width: 3ch;
		min-height: 1.75rem;
		color: var(--text);
	}

	/* The action row targets `sel`, so a literal text part must keep a
	   visible mark after focus moves to the row (tokens and separators get
	   this from aria-pressed). */
	.pbf-text[data-selected='true'] {
		border-color: var(--workspace-action);
		box-shadow: inset 0 0 0 1px var(--workspace-action);
	}

	.pbf-text:focus {
		outline: none;
		border: 1px solid var(--text);
		box-shadow: 0 0 0 3px var(--focus-ring);
	}

	.pbf-empty {
		font-size: 0.75rem;
		color: var(--text-muted);
		padding: 0.25rem;
	}

	.pbf-errors {
		margin-top: 0;
		font-size: 0.75rem;
		font-weight: 500;
		color: var(--state-red);
	}

	.pbf-preview-label {
		font-size: 12px;
		color: var(--text-muted);
		text-wrap: pretty;
	}

	.pbf-preview {
		display: block;
		padding: 0.5rem 0.75rem;
		background: var(--bg);
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		font-size: 13px;
		color: var(--text);
		word-break: break-word;
	}
</style>
