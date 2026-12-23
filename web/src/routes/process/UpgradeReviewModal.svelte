<script lang="ts">
	import { tick } from 'svelte';
	import Modal from '#lib/components/Modal.svelte';
	import Button from '#lib/components/Button.svelte';
	import DirPicker from '#lib/components/DirPicker.svelte';
	import SourceFormatLabel from '#lib/components/SourceFormatLabel.svelte';
	import type { SourceFormat } from '#lib/types.js';

	export interface UpgradeMediaDetails {
		title?: string;
		authors?: string[];
		narrators?: string[];
		codec?: string;
		audio_bitrate_bps?: number | null;
		duration_seconds?: number | null;
		size_bytes?: number | null;
		quality_partial?: boolean;
		format?: SourceFormat | null;
		processing_evidence?: { bragibooks?: boolean; audio_action?: 'stream_copy' | 'transcode' };
	}

	export interface UpgradeCandidate extends UpgradeMediaDetails {
		id: string;
		path: string;
		evidence: string[];
		exact_destination: boolean;
		// replaceable reports whether this exact-destination candidate may be
		// selected for replacement (D25/D34). A refused occupant (symlink,
		// non-regular file, or outside every root) is an exact collision the
		// review cannot replace; the modal hides Replace for it.
		replaceable?: boolean;
	}

	export interface UpgradeBookReview {
		book_id: number;
		title: string;
		source: UpgradeMediaDetails;
		destination_path: string;
		keep_both_destination_path?: string;
		candidates: UpgradeCandidate[];
	}

	export interface UpgradeReview {
		token: string;
		coverage: { complete: boolean; state: string; message?: string };
		queueable_book_ids: number[];
		books: UpgradeBookReview[];
	}

	export interface UpgradeReviewDecision {
		book_id: number;
		queue: boolean;
		replace_candidate_id?: string;
		keep_both?: boolean;
		keep_both_name?: string;
		keep_both_directory?: string;
		retire_candidate_ids: string[];
	}

	let {
		open = $bindable(false),
		review,
		decisions = $bindable<UpgradeReviewDecision[]>([]),
		busy = false,
		error = null,
		unreviewedCount = 0,
		onConfirm,
		onCancel
	}: {
		open?: boolean;
		review: UpgradeReview | null;
		decisions?: UpgradeReviewDecision[];
		busy?: boolean;
		error?: string | null;
		unreviewedCount?: number;
		onConfirm: (decisions: UpgradeReviewDecision[]) => void;
		onCancel: () => void;
	} = $props();

	const nameFormID = $props.id();
	let nameOpen = $state(false);
	let naming = $state<{ book: UpgradeBookReview; previous: UpgradeReviewDecision } | null>(null);
	let nameInput: HTMLInputElement | undefined = $state();
	let nameDraft = $state('');
	let folderOpen = $state(false);
	let folderDraft = $state('');
	const actionHelp = {
		replace: 'Write to the existing path. Replace the old file only after processing succeeds.',
		process: 'Process the new source at its planned path. Keep existing files unless you select them for removal.',
		keep: 'Choose where to save the new file without replacing or removing existing files.',
		skip: 'Leave this book out of the batch. Its files stay untouched.',
		browse: 'Browse folders on the server for the new file.',
		edit: 'Change the folder or filename for the new file.',
		cancel: 'Close this review without queuing any books.',
		cancelName: 'Close without applying this folder or filename.',
		save: 'Use this folder and filename when you queue the book.'
	};
	const nameStem = $derived(fileStem(nameDraft.trim()));
	const nameProblem = $derived(
		!nameStem || nameStem === '.' || nameStem === '..' || /[<>:"/\\|?*{}]/.test(nameStem)
			? 'Enter a filename without folders or special characters.'
			: naming && folderDraft === parentFolder(naming.book.destination_path) && nameStem === fileStem(fileName(naming.book.destination_path))
				? 'Choose a different name from the existing file.'
				: ''
	);

	const selectedBooks = $derived(decisions.filter((decision) => decision.queue).length);
	const queueCount = $derived(selectedBooks + unreviewedCount);
	const retirementCount = $derived(decisions.reduce((count, decision) => count + decision.retire_candidate_ids.length, 0));
	const replacementCount = $derived(decisions.filter((decision) => decision.replace_candidate_id).length);

	function decisionFor(bookId: number): UpgradeReviewDecision {
		return decisions.find((decision) => decision.book_id === bookId) ?? {
			book_id: bookId,
			queue: false,
			retire_candidate_ids: []
		};
	}

	function replaceBookDecision(next: UpgradeReviewDecision) {
		decisions = decisions.some((decision) => decision.book_id === next.book_id)
			? decisions.map((decision) => (decision.book_id === next.book_id ? next : decision))
			: [...decisions, next];
	}

	function setBookAction(bookId: number, queue: boolean, replaceCandidateId?: string) {
		const current = decisionFor(bookId);
		replaceBookDecision({
			book_id: bookId,
			queue,
			replace_candidate_id: replaceCandidateId,
			retire_candidate_ids: queue ? current.retire_candidate_ids : []
		});
	}

	async function openName(book: UpgradeBookReview) {
		if (nameOpen) return;
		const previous = decisionFor(book.book_id);
		const suggested = book.keep_both_destination_path;
		nameDraft = previous.keep_both_name ?? (suggested
			? fileName(suggested)
			: `${fileStem(fileName(book.destination_path))} (new).m4b`);
		folderDraft = previous.keep_both_directory ?? parentFolder(book.destination_path);
		naming = { book, previous };
		nameOpen = true;
		if (!previous.keep_both) {
			replaceBookDecision({ book_id: book.book_id, queue: true, keep_both: true, retire_candidate_ids: [] });
		}
		await tick();
		if (nameOpen) {
			nameInput?.focus({ preventScroll: true });
			nameInput?.select();
		}
	}

	function saveName(event: SubmitEvent) {
		event.preventDefault();
		if (!naming || nameProblem) return;
		replaceBookDecision({
			book_id: naming.book.book_id,
			queue: true,
			keep_both: true,
			keep_both_name: `${nameStem}.m4b`,
			keep_both_directory: folderDraft === parentFolder(naming.book.destination_path) ? undefined : folderDraft,
			retire_candidate_ids: []
		});
		naming = null;
		nameOpen = false;
	}

	$effect(() => {
		if (!nameOpen && naming) {
			replaceBookDecision(naming.previous);
			naming = null;
		}
	});

	function setRetireAction(bookId: number, candidateId: string, retire: boolean) {
		const current = decisionFor(bookId);
		const ids = new Set(current.retire_candidate_ids);
		if (retire) ids.add(candidateId);
		else ids.delete(candidateId);
		replaceBookDecision({ ...current, retire_candidate_ids: [...ids] });
	}

	function formatBytes(value?: number | null): string {
		if (value == null || !Number.isFinite(value) || value < 0) return 'Not recorded';
		const units = ['B', 'kB', 'MB', 'GB', 'TB'];
		let amount = value;
		let unit = 0;
		while (amount >= 1000 && unit < units.length - 1) {
			amount /= 1000;
			unit++;
		}
		return `${amount.toFixed(unit === 0 ? 0 : 1)} ${units[unit]}`;
	}

	function formatBitrate(value?: number | null): string {
		if (value == null || !Number.isFinite(value) || value <= 0) return 'Not recorded';
		return `${(value / 1000).toFixed(1)} kb/s`;
	}

	function formatDuration(value?: number | null): string {
		if (value == null || !Number.isFinite(value) || value <= 0) return 'Not recorded';
		const tenths = Math.round(value * 10);
		const hours = Math.floor(tenths / 36000);
		const minutes = Math.floor((tenths % 36000) / 600);
		const seconds = ((tenths % 600) / 10).toFixed(1).replace(/\.0$/, '');
		const secondsLabel = `${seconds}s`;
		return hours ? `${hours}h ${minutes}m ${secondsLabel}` : minutes ? `${minutes}m ${secondsLabel}` : secondsLabel;
	}

	function displayNames(values?: string[]): string {
		return values?.length ? values.join(', ') : 'Not recorded';
	}

	function fileName(path: string): string {
		return path.split(/[\\/]/).filter(Boolean).at(-1) || path;
	}

	function fileStem(name: string): string {
		return name.replace(/\.m4b$/i, '').trimEnd();
	}

	function parentFolder(path: string): string {
		const boundary = Math.max(path.lastIndexOf('/'), path.lastIndexOf('\\'));
		return boundary === 0 || /^[a-z]:[\\/]/i.test(path) && boundary === 2 ? path.slice(0, boundary + 1) : path.slice(0, boundary);
	}

	function plannedPath(book: UpgradeBookReview, decision: UpgradeReviewDecision): string {
		if (!decision.keep_both_name) return book.destination_path;
		const folder = decision.keep_both_directory ?? parentFolder(book.destination_path);
		const separator = folder.includes('\\') || /^[a-z]:$/i.test(folder) ? '\\' : '/';
		return folder.endsWith(separator) ? folder + decision.keep_both_name : folder + separator + decision.keep_both_name;
	}

	function showActionHelp(tip: HTMLElement) {
		const dialog = tip.closest('dialog');
		if (!dialog || typeof tip.showPopover !== 'function') return;
		let hovered: HTMLElement | null = null;
		let focused: HTMLElement | null = null;
		let timer: ReturnType<typeof setTimeout>;
		const control = (node: EventTarget | null) => node instanceof Element ? node.closest<HTMLElement>('[data-review-help]') : null;
		function hide() {
			clearTimeout(timer);
			tip.hidePopover();
		}
		function update() {
			const anchor = hovered ?? focused;
			const text = anchor?.dataset.reviewHelp;
			if (!anchor || !text || !dialog?.open) { hide(); return; }
			tip.textContent = text;
			tip.showPopover();
			const bounds = tip.getBoundingClientRect();
			const target = anchor.getBoundingClientRect();
			const left = Math.max(8, Math.min(target.left, window.innerWidth - bounds.width - 8));
			const top = target.bottom + bounds.height + 8 <= window.innerHeight ? target.bottom : target.top - bounds.height;
			tip.style.left = `${left}px`;
			tip.style.top = `${Math.max(8, top)}px`;
		}
		const listeners = new AbortController();
		const events = { signal: listeners.signal };
		dialog.addEventListener('pointerover', (event) => {
			if (event.pointerType === 'touch' || event.target === tip) { clearTimeout(timer); return; }
			const next = control(event.target);
			if (next === hovered) return;
			hovered = next;
			clearTimeout(timer);
			if (hovered) timer = setTimeout(update, 300);
		}, events);
		dialog.addEventListener('pointerout', (event) => {
			if (event.relatedTarget === tip || (event.target !== tip && control(event.target) === control(event.relatedTarget))) return;
			hovered = null;
			clearTimeout(timer);
			timer = setTimeout(update, 140);
		}, events);
		dialog.addEventListener('focusin', (event) => {
			focused = event.target instanceof HTMLElement && event.target.matches(':focus-visible') ? control(event.target) : null;
			if (focused) update();
		}, events);
		dialog.addEventListener('focusout', () => { focused = null; if (!hovered) hide(); }, events);
		dialog.addEventListener('scroll', hide, { ...events, capture: true });
		dialog.addEventListener('pointerdown', hide, events);
		dialog.addEventListener('close', hide, events);
		dialog.addEventListener('keydown', (event) => {
			if (event.key !== 'Escape' || !tip.matches(':popover-open')) return;
			event.preventDefault();
			event.stopImmediatePropagation();
			hide();
		}, { ...events, capture: true });
		return { destroy() { hide(); listeners.abort(); } };
	}

	function numericMetric(
		label: string,
		existingValue: number | null | undefined,
		incomingValue: number | null | undefined,
		format: (value?: number | null) => string,
		minimumDelta: number,
		allowZero = false
	) {
		const existing = format(existingValue);
		const incoming = format(incomingValue);
		if (
			existingValue == null || incomingValue == null ||
			!Number.isFinite(existingValue) || !Number.isFinite(incomingValue) ||
			existingValue < 0 || incomingValue < 0 ||
			(!allowZero && (existingValue === 0 || incomingValue === 0))
		) {
			return { label, existing, incoming, change: 'Not comparable', values: null };
		}

		const delta = incomingValue - existingValue;
		const magnitude = Math.abs(delta);
		const change = delta === 0 ? 'No change' :
			`${delta > 0 ? '+' : '−'}${magnitude < minimumDelta ? `<${format(minimumDelta)}` : format(magnitude)}`;
		return { label, existing, incoming, change, values: { existing: existingValue, incoming: incomingValue } };
	}

	function comparisonMetrics(source: UpgradeMediaDetails, candidate: UpgradeCandidate) {
		const existingCodec = candidate.format?.codec?.trim() || candidate.codec?.trim();
		const incomingCodec = source.format?.codec?.trim() || source.codec?.trim();
		return {
			codec: {
				label: 'Codec',
				existing: existingCodec || 'Not recorded',
				incoming: incomingCodec || 'Not recorded',
				change: !existingCodec || !incomingCodec ? 'Not comparable' :
					existingCodec.toLowerCase() === incomingCodec.toLowerCase() ? 'Same codec' : 'Different codec'
			},
			bitrate: numericMetric('Bitrate', candidate.audio_bitrate_bps, source.audio_bitrate_bps, formatBitrate, 100),
			runtime: numericMetric('Runtime', candidate.duration_seconds, source.duration_seconds, formatDuration, 0.1),
			size: numericMetric('File size', candidate.size_bytes, source.size_bytes, formatBytes, 1, true)
		};
	}

</script>

{#if review}
	<Modal bind:open title="Review possible audiobook upgrades" closeHint={actionHelp.cancel} closeDisabled={busy} beforeClose={() => !busy} onClose={onCancel} wide>
		<span class="review-tooltip" popover="manual" role="tooltip" use:showActionHelp></span>
		{#each Object.entries(actionHelp) as [action, hint] (action)}
			<span hidden id={`${nameFormID}-help-${action}`}>{hint}</span>
		{/each}
		<div class="space-y-4">
			{#if !review.coverage.complete}
				<div class="border border-[var(--state-amber-border)] bg-[var(--state-amber-bg)] px-3 py-2 text-sm leading-5 text-[var(--text)]" role="status">
					<p class="font-semibold text-[var(--state-amber)]">The output scan is incomplete.</p>
					<p>{review.coverage.message || 'Some output folders could not be checked. Missing matches may not appear here; separate copies cannot be retired from this review.'}</p>
				</div>
			{/if}

			<div class="divide-y divide-[var(--border-subtle)]">
				{#each review.books as book (book.book_id)}
					{@const decision = decisionFor(book.book_id)}
					{@const exact = book.candidates.find((candidate) => candidate.exact_destination)}
					{@const compared = exact ?? book.candidates[0]}
					{@const metrics = compared && comparisonMetrics(book.source, compared)}
					{@const separate = book.candidates.filter((candidate) => !candidate.exact_destination)}
					{@const replacing = Boolean(exact && decision.queue && decision.replace_candidate_id === exact.id)}
					{@const canReplace = Boolean(exact && exact.replaceable !== false)}
					<section class="space-y-3 py-4 first:pt-0 last:pb-0" aria-labelledby={`upgrade-book-${book.book_id}`}>
						<h3 id={`upgrade-book-${book.book_id}`} class="break-words text-base font-semibold leading-6 text-[var(--text)]">{book.title}</h3>

						{#if metrics}
							{@render audioChanges(metrics)}
						{/if}

						<fieldset class="file-decision" class:has-alternate={exact} aria-label={`Processing choice for ${book.title}`}>
							{#if !exact || canReplace}
								<label class:replace-option={canReplace} data-review-help={canReplace ? actionHelp.replace : actionHelp.process}>
									<input type="radio" class="sr-only" name={`action-${book.book_id}`} checked={canReplace ? replacing : decision.queue} aria-describedby={`${nameFormID}-help-${canReplace ? 'replace' : 'process'}`} disabled={busy} onchange={() => setBookAction(book.book_id, true, canReplace ? exact?.id : undefined)} />
									<span>{canReplace ? 'Replace file' : 'Process new file'}</span>
								</label>
							{/if}
							{#if exact}
								<label data-review-help={actionHelp.keep}>
									<input type="radio" class="sr-only" name={`action-${book.book_id}`} checked={decision.keep_both} aria-describedby={`${nameFormID}-help-keep`} disabled={busy} onclick={() => { if (decision.keep_both) void openName(book); }} onchange={() => void openName(book)} />
									<span>Keep both</span>
								</label>
							{/if}
							<label data-review-help={actionHelp.skip}>
								<input type="radio" class="sr-only" name={`action-${book.book_id}`} checked={!decision.queue} aria-describedby={`${nameFormID}-help-skip`} disabled={busy} onchange={() => setBookAction(book.book_id, false)} />
								<span>Skip processing</span>
							</label>
						</fieldset>

						{#if compared && metrics}
							<details>
								<summary class="review-disclosure" data-review-help="Compare the editions, audio measurements and file paths.">Full comparison</summary>
								{@render fullComparison(book, compared, metrics, plannedPath(book, decision))}
								{#if decision.keep_both_name}
									<Button variant="secondary" class="mt-3" disabled={busy} data-review-help={actionHelp.edit} aria-describedby={`${nameFormID}-help-edit`} onclick={() => void openName(book)}>Edit output</Button>
								{/if}
							</details>
						{:else}
							<details>
								<summary class="review-disclosure" data-review-help="Show the new source credits and planned output path.">New source details</summary>
								{#if book.source.title && book.source.title !== book.title}
									<p class="file-name text-sm font-semibold">{book.source.title}</p>
								{/if}
								{@render fileDetails(book.source, 'Planned output path', book.destination_path)}
							</details>
						{/if}

						{#if separate.length > 0}
							<details class="border-t border-[var(--border-subtle)]">
								<summary class="review-disclosure" data-review-help="Review other library copies and choose any to remove after processing.">Optional file removal ({separate.length})</summary>
								<ul class="divide-y divide-[var(--border-subtle)]">
									{#each separate as candidate (candidate.id)}
										{@const name = fileName(candidate.path)}
										{@const retired = decision.retire_candidate_ids.includes(candidate.id)}
										<li class="py-2">
											<label class="review-choice items-start" class:marked-for-removal={retired} data-review-help={decision.keep_both ? 'Keep both does not remove existing files.' : !decision.queue ? 'Queue this book to select files for removal.' : !review.coverage.complete ? 'A complete library scan is required before removing files.' : 'Remove this file only after the new file is ready.'}>
												<input type="checkbox" aria-label={`Remove ${name} after processing succeeds`} checked={retired} disabled={busy || !review.coverage.complete || !decision.queue || decision.keep_both} onchange={(event) => setRetireAction(book.book_id, candidate.id, event.currentTarget.checked)} />
												<span class="min-w-0">
													<code class="file-name block leading-6" class:line-through={retired}>{name}</code>
													<span class="block text-xs leading-5">{retired ? 'Will remove after processing' : 'Remove after processing succeeds'}</span>
												</span>
											</label>
											{#if candidate.id !== compared?.id}
												<details>
													<summary class="review-disclosure" data-review-help="Compare this library copy with the new source.">Compare audio and file details<span class="sr-only"> for {name}</span></summary>
													{@render fullComparison(book, candidate, comparisonMetrics(book.source, candidate), plannedPath(book, decision))}
												</details>
											{/if}
										</li>
									{/each}
								</ul>
							</details>
						{/if}
					</section>
				{/each}
			</div>

		</div>

		{#snippet footer()}
			{#if error}
				<p class="mb-3 border border-[var(--state-red-border)] bg-[var(--state-red-bg)] px-3 py-2 text-sm leading-5 text-[var(--state-red)]" role="alert">{error}</p>
			{/if}
			<span hidden id={`${nameFormID}-help-submit`}>{queueCount ? 'Queue the selected books and apply the confirmed file choices.' : 'Continue without queuing any books.'}</span>
			<div class="review-footer">
				<p aria-live="polite" class="review-effects text-xs text-[var(--state-red)]">
					{#if replacementCount > 0 || retirementCount > 0}
						After success: {replacementCount} replaced · {retirementCount} removed
					{/if}
				</p>
				<Button variant="ghost" disabled={busy} data-review-help={actionHelp.cancel} aria-describedby={`${nameFormID}-help-cancel`} onclick={onCancel}>Cancel</Button>
				<Button class="review-submit" data-review-help={queueCount ? 'Queue the selected books and apply the confirmed file choices.' : 'Continue without queuing any books.'} aria-describedby={`${nameFormID}-help-submit`} disabled={busy || nameOpen} onclick={() => onConfirm(decisions)}>
					{busy
						? queueCount === 0 ? 'Confirming…' : 'Queuing…'
						: queueCount === 0
							? 'Confirm skips'
							: `Queue ${queueCount} ${queueCount === 1 ? 'book' : 'books'}`}
				</Button>
			</div>
		{/snippet}
	</Modal>

	<Modal bind:open={nameOpen} title="Choose output for the new file" closeHint={actionHelp.cancelName}>
		<span class="review-tooltip" popover="manual" role="tooltip" use:showActionHelp></span>
		{#if naming}
			<form id={nameFormID} class="space-y-2" onsubmit={saveName}>
				<p class="break-words text-sm font-semibold">{naming.book.title}</p>
				<div class="pt-2">
					<p id={`${nameFormID}-folder`} class="mb-1 text-sm">Output folder</p>
					<div class="output-folder">
						<code class="file-name text-sm" aria-labelledby={`${nameFormID}-folder`}>{folderDraft}</code>
						<Button variant="secondary" data-review-help={actionHelp.browse} aria-describedby={`${nameFormID}-help-browse`} onclick={() => (folderOpen = true)}>Browse</Button>
					</div>
				</div>
				<label for={`${nameFormID}-name`} class="block text-sm">Output filename</label>
				<input id={`${nameFormID}-name`} bind:this={nameInput} bind:value={nameDraft} class="output-name" type="text" required spellcheck="false" aria-describedby={`${nameFormID}-help`} />
				<p id={`${nameFormID}-help`} class="text-sm text-[var(--text-secondary)]">{nameProblem || 'The new .m4b goes in the selected folder. Existing files stay unchanged.'}</p>
			</form>
		{/if}
		{#snippet footer()}
			<div class="flex items-center justify-between gap-2">
				<Button variant="ghost" data-review-help={actionHelp.cancelName} aria-describedby={`${nameFormID}-help-cancelName`} onclick={() => (nameOpen = false)}>Cancel</Button>
				<Button type="submit" form={nameFormID} data-review-help={actionHelp.save} aria-describedby={`${nameFormID}-help-save`} disabled={Boolean(nameProblem)}>Use this output</Button>
			</div>
		{/snippet}
	</Modal>
	<DirPicker bind:open={folderOpen} startPath={folderDraft} title="Choose output folder" onselect={(path) => (folderDraft = path)} />
{/if}

{#snippet audioChanges(metrics: ReturnType<typeof comparisonMetrics>)}
	<section aria-label="Audio changes" class="rounded-sm border border-[var(--border-subtle)] bg-[var(--surface)] px-3 py-3 sm:px-4">
		<div class="audio-charts">
			{@render metricChart(metrics.bitrate)}
			{@render metricChart(metrics.size, true)}
		</div>
		<dl class="mt-3 flex flex-wrap gap-x-2 border-t border-[var(--border-subtle)] pt-2 text-xs">
			<dt class="text-[var(--text-secondary)]">Runtime</dt>
			<dd class="font-medium tabular-nums">{metrics.runtime.change}</dd>
		</dl>
	</section>
{/snippet}

{#snippet metricChart(metric: ReturnType<typeof numericMetric>, showChange = false)}
	{@const values = metric.values}
	{@const scale = values ? Math.max(values.existing, values.incoming) : 0}
	<div class="metric-chart" aria-label={metric.label} role="group">
		<div class="flex flex-wrap items-baseline justify-between gap-x-2">
			<h4 class="text-sm font-semibold">{metric.label}</h4>
			{#if showChange && values}<span class="text-sm font-semibold tabular-nums">{metric.change}</span>{/if}
		</div>
		<dl class="metric-pair mt-2 text-xs">
			<dt>Existing</dt>
			<dd>{@render metricBar(metric.existing, values ? scale ? values.existing / scale * 100 : 0 : undefined)}</dd>
			<dt>New source</dt>
			<dd>{@render metricBar(metric.incoming, values ? scale ? values.incoming / scale * 100 : 0 : undefined, true)}</dd>
		</dl>
	</div>
{/snippet}

{#snippet metricBar(value: string, width?: number, incoming = false)}
	<span class="metric-value file-name text-right tabular-nums">{value}</span>
	{#if width !== undefined}
		<span class="metric-track" class:incoming aria-hidden="true">
			<span style:width={`${width}%`}></span>
		</span>
	{/if}
{/snippet}

{#snippet fullComparison(book: UpgradeBookReview, candidate: UpgradeCandidate, metrics: ReturnType<typeof comparisonMetrics>, output: string)}
	<div class="comparison-wrap">
		<table class="metric-table w-full table-fixed text-left text-sm">
			<caption class="sr-only">Compare {candidate.title || fileName(candidate.path)} with the new source</caption>
			<thead>
				<tr>
					<th scope="col">Compare</th>
					<th scope="col">{candidate.exact_destination ? 'Existing file' : 'Possible match'}</th>
					<th scope="col">New source</th>
				</tr>
			</thead>
			<tbody class="comparison-identity">
				<tr>
					<th scope="row">Title</th>
					<td>{candidate.title || 'Not recorded'}</td>
					<td>{book.source.title || 'Not recorded'}</td>
				</tr>
				<tr>
					<th scope="row">Author</th>
					<td>{displayNames(candidate.authors)}</td>
					<td>{displayNames(book.source.authors)}</td>
				</tr>
				<tr>
					<th scope="row">Narrator</th>
					<td>{displayNames(candidate.narrators)}</td>
					<td>{displayNames(book.source.narrators)}</td>
				</tr>
			</tbody>
			<tbody class="comparison-audio">
				{#if candidate.format || book.source.format}
					<tr>
						<th scope="row">Source format</th>
						<td><SourceFormatLabel format={candidate.format} /></td>
						<td><SourceFormatLabel format={book.source.format} /></td>
					</tr>
				{/if}
				{#if candidate.processing_evidence || book.source.processing_evidence}
					<tr>
						<th scope="row" aria-label="Processing history">History</th>
						<td>{@render processingEvidence(candidate.processing_evidence)}</td>
						<td>{@render processingEvidence(book.source.processing_evidence)}</td>
					</tr>
				{/if}
				{#each Object.values(metrics) as metric (metric.label)}
					<tr>
						<th scope="row">{metric.label}</th>
						<td class="tabular-nums">{metric.existing}</td>
						<td class="tabular-nums">
							<span class="font-medium">{metric.incoming}</span>
							<span class="metric-change"><span class="sr-only">Change: </span>{metric.change}</span>
						</td>
					</tr>
				{/each}
			</tbody>
			<tbody>
				<tr>
					<th scope="row">File path</th>
					<td><code class="file-name text-xs">{candidate.path}</code></td>
					<td><span class="block text-xs text-[var(--text-secondary)]">Planned output</span><code class="file-name text-xs">{output}</code></td>
				</tr>
			</tbody>
		</table>
		<div class="comparison-notes">
			{#if candidate.evidence.length > 0}
				<p><strong>Match evidence:</strong> {candidate.evidence.join(' · ')}</p>
			{/if}
			{#if book.source.quality_partial || candidate.quality_partial}
				<p>Some audio details are incomplete.</p>
			{/if}
			<p>Higher bitrate doesn’t guarantee better sound. Measurements alone don’t confirm an edition match.</p>
		</div>
	</div>
{/snippet}

{#snippet processingEvidence(evidence: UpgradeMediaDetails['processing_evidence'])}
	{#if evidence?.audio_action === 'stream_copy'}
		<span class="block font-medium">Audio copied</span>
	{:else if evidence?.audio_action === 'transcode'}
		<span class="block font-medium">Audio re-encoded</span>
	{/if}
	{#if evidence?.bragibooks}
		<span class="block text-xs text-[var(--text-secondary)]">Processed by BragiBooks</span>
	{:else if !evidence?.audio_action}
		Not recorded
	{/if}
{/snippet}

{#snippet fileDetails(media: UpgradeMediaDetails, pathLabel: string, path: string)}
	<dl class="mt-2 grid grid-cols-2 gap-2 pb-3 text-xs text-[var(--text-secondary)]">
		<div class="min-w-0">
			<dt class="text-[var(--text-muted)]">Author</dt>
			<dd class="break-words leading-5">{displayNames(media.authors)}</dd>
		</div>
		<div class="min-w-0">
			<dt class="text-[var(--text-muted)]">Narrator</dt>
			<dd class="break-words leading-5">{displayNames(media.narrators)}</dd>
		</div>
		{#if media.format}
			<div class="col-span-2 min-w-0">
				<dt class="text-[var(--text-muted)]">Source format</dt>
				<dd><SourceFormatLabel format={media.format} /></dd>
			</div>
		{/if}
		<div class="col-span-2 min-w-0">
			<dt class="text-[var(--text-muted)]">{pathLabel}</dt>
			<dd><code class="file-name leading-5">{path}</code></dd>
		</div>
	</dl>
{/snippet}

<style>
	.audio-charts {
		display: grid;
		gap: 0.75rem 1.5rem;
	}

	.metric-chart + .metric-chart {
		border-top: 1px solid var(--border-subtle);
		padding-top: 0.75rem;
	}

	@media (min-width: 48rem) {
		.audio-charts {
			grid-template-columns: repeat(2, minmax(0, 1fr));
		}

		.metric-chart + .metric-chart {
			border-top: 0;
			padding-top: 0;
		}
	}

	.metric-pair {
		display: grid;
		grid-template-columns: auto minmax(0, 1fr);
		align-items: center;
		gap: 0.5rem 0.75rem;
	}

	.metric-pair dd {
		display: grid;
		grid-template-columns: minmax(0, 1fr) 6.25rem;
		align-items: center;
		gap: 0.5rem;
	}

	.metric-value {
		grid-column: 2;
		grid-row: 1;
	}

	.file-name {
		overflow-wrap: anywhere;
	}

	.review-footer {
		display: grid;
		grid-template-columns: auto minmax(0, 9.5rem);
		justify-content: space-between;
		gap: 0.25rem 0.5rem;
	}

	.review-effects {
		grid-column: 1 / -1;
		min-block-size: 1rem;
		line-height: 1rem;
		text-align: right;
	}

	:global(.review-submit) {
		width: 100%;
	}

	.output-name {
		width: 100%;
		min-height: 2.75rem;
		padding: 0.5rem 0.75rem;
		border: 1px solid var(--border-strong);
		border-radius: var(--radius-sm);
		background: var(--surface);
	}

	.output-name:focus-visible {
		outline: 2px solid var(--focus-ring);
		outline-offset: 2px;
	}

	.file-decision {
		display: inline-grid;
		grid-template-columns: repeat(2, minmax(0, 1fr));
		gap: 0.125rem;
		inline-size: min(100%, 26rem);
		min-inline-size: 0;
		padding: 0.125rem;
		border: 1px solid var(--border);
		border-radius: var(--radius-md);
		background: var(--surface);
	}

	.file-decision.has-alternate {
		grid-template-columns: repeat(3, minmax(0, 1fr));
	}

	@media (max-width: 22.5rem) {
		.file-decision.has-alternate {
			grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) minmax(0, 1.25fr);
		}
	}

	.file-decision label {
		position: relative;
		display: flex;
		min-width: 0;
	}

	.file-decision label > span {
		display: grid;
		flex: 1;
		min-width: 0;
		min-height: 2.75rem;
		place-items: center;
		padding: 0.375rem clamp(0.1875rem, 1vw, 0.75rem);
		border: 1px solid transparent;
		border-radius: var(--radius-sm);
		font-size: 0.875rem;
		font-weight: 600;
		line-height: 1.25rem;
		text-align: center;
		cursor: pointer;
	}

	.file-decision input:not(:disabled):not(:checked) + span:hover {
		background: var(--surface-hover);
	}

	.file-decision input:checked + span {
		border-color: var(--workspace-action);
		background: var(--accent-wash);
	}

	.file-decision .replace-option input:checked + span {
		border-color: var(--state-red);
		background: var(--state-red-bg);
		color: var(--state-red);
	}

	.file-decision input:focus-visible + span {
		outline: 2px solid var(--focus-ring);
		outline-offset: 1px;
	}

	.file-decision input:disabled + span {
		opacity: 0.65;
		cursor: default;
	}

	.review-choice {
		display: flex;
		align-items: center;
		gap: 0.5rem;
		min-height: 2.75rem;
		font-size: 0.875rem;
		cursor: pointer;
	}

	.review-choice.items-start {
		align-items: start;
	}

	.review-choice:has(input:disabled) {
		cursor: default;
		color: var(--text-muted);
	}

	.marked-for-removal {
		color: var(--state-red);
	}

	.review-disclosure {
		min-height: 2.75rem;
		padding-block: 0.75rem;
		font-size: 0.8125rem;
		line-height: 1.25rem;
		color: var(--text-secondary);
		cursor: pointer;
	}

	.review-disclosure:hover {
		text-decoration: underline;
	}

	.review-disclosure:focus-visible,
	.review-choice input:focus-visible {
		outline: 2px solid var(--focus-ring);
		outline-offset: 2px;
	}

	.comparison-wrap {
		overflow: hidden;
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
	}

	.metric-table th,
	.metric-table td {
		padding: 0.375rem clamp(0.375rem, 1.1vw, 0.875rem);
		overflow-wrap: anywhere;
		vertical-align: top;
	}

	.metric-table thead {
		background: var(--surface-subtle);
	}

	.metric-table thead th:first-child {
		width: 17%;
	}

	@media (max-width: 40rem) {
		.metric-table thead th:first-child {
			width: 25%;
		}
	}

	.metric-table tbody th {
		color: var(--text-secondary);
		font-weight: 600;
	}

	.metric-table tbody:first-of-type tr:first-child td {
		font-weight: 600;
	}

	.metric-table tbody {
		border-top: 1px solid var(--border-subtle);
	}

	.metric-change {
		display: inline-block;
		margin-inline-start: 0.625rem;
		color: var(--text-secondary);
		font-size: 0.75rem;
	}

	.comparison-notes {
		display: grid;
		gap: 0.25rem;
		border-top: 1px solid var(--border-subtle);
		padding: 0.625rem clamp(0.375rem, 1.1vw, 0.875rem);
		color: var(--text-secondary);
		font-size: 0.75rem;
		overflow-wrap: anywhere;
	}

	@media (max-width: 40rem) {
		.metric-change {
			display: block;
			margin-inline-start: 0;
		}
	}

	.review-tooltip {
		position: fixed;
		inset: auto;
		margin: 0;
		max-inline-size: min(17rem, calc(100vw - 1rem));
		padding: 0.5rem 0.625rem;
		border: 1px solid var(--border-strong);
		border-radius: var(--radius-sm);
		background: var(--bg-panel);
		color: var(--text);
		box-shadow: var(--shadow-tooltip);
		font-size: 0.8125rem;
		line-height: 1.35;
	}

	.output-folder {
		display: grid;
		grid-template-columns: minmax(0, 1fr) auto;
		align-items: center;
		gap: 0.5rem;
		padding-inline-start: 0.75rem;
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		background: var(--surface);
	}

	.metric-track {
		grid-column: 1;
		grid-row: 1;
		display: block;
		height: 0.625rem;
		border-radius: 1rem;
		background: var(--border-subtle);
	}

	.metric-track > span {
		display: block;
		height: 100%;
		border-radius: inherit;
		background: color-mix(in srgb, var(--border-strong), var(--text-muted));
	}

	.metric-track.incoming > span {
		background: color-mix(in srgb, var(--workspace-action) 75%, var(--brand-gold));
	}
</style>
