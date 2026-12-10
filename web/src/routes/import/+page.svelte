<script lang="ts">
	import { onDestroy } from 'svelte';
	import { get, post, put } from '#lib/api.js';
	import { goto } from '$app/navigation';
	import { AUDIO_FILE_EXTS } from '#lib/types.js';
	import type { AudiobookDBBook } from '#lib/types.js';
	import { createAsinCheck, defaultBackoffMs, type AsinCheck, type AsinCheckResult, type AsinCheckRow } from '#lib/asinCheck.js';
	import AsinCheckDialog from './AsinCheckDialog.svelte';
	import type {
		DirectoryEntry, DirectoriesResponse, Settings, CreateBooksResponse,
		IndexedDirectoryEntry, IndexedDirectoriesResponse, IndexEvidence,
		IndexState
	} from '#lib/types.js';
	import { SvelteSet } from 'svelte/reactivity';
	import { liveNow } from '#lib/liveNow.svelte.js';
	import { PageHeader, Alert, ErrorDetail, Button, Skeleton, EmptyState, Spinner } from '#lib/components/index.js';
	import { delayedLoad, type DelayedLoadState } from '#lib/delayedLoad.svelte.js';
	import { toCleanedError, type CleanedAdbError } from '#lib/adbError.js';
	import { isInQueue, IN_QUEUE_LABEL } from '#lib/importQueue.js';
	import { ChevronUp, ChevronDown, Folder, FileAudio, File, CheckCircle } from '@lucide/svelte';

	let currentPath = $state('');
	// Monotonic identity for in-flight directory listings: a response
	// commits only if it is still the newest request (see fetchListing).
	let listingSeq = 0;
	// SEPARATE, lower-priority identity for the background refresh's
	// re-list: it must not bump listingSeq, or a background re-list that
	// lands after the user navigated would discard the user's pending
	// response. A background response commits only if it is still the
	// newest background request AND no user navigation has since bumped
	// listingSeq (fetchListing, background = true).
	let bgListingSeq = 0;
	let entries: IndexedDirectoryEntry[] = $state([]);
	let filtered: IndexedDirectoryEntry[] = $state([]);
	let settings: Settings | null = $state(null);
	// First-run index prompt. localStorage is the DISMISSAL marker only
	// (mirrors the overview api_notice), so a dismissed prompt stays gone.
	const INDEX_PROMPT_KEY = 'bragibooks_index_prompt_dismissed';
	let indexPromptDismissed = $state(false);
	// "checking" until the settings fetch settles: a failed fetch is not
	// evidence that the index is off, so the banner hides on "unknown".
	let indexState = $state<IndexState | null>(null);
	let indexBusy = $state(false);
	// Cancels an in-flight background refresh poll when the page unmounts
	// (or re-inits); the loop checks it between polls and stops.
	let refreshCancelled = false;
	let selectedPaths = $state<Set<string>>(new Set());
	const dl: DelayedLoadState = delayedLoad({ delay: 200 });
	let creating = $state(false);
	let search = $state('');
	let showCompleted = $state(false);
	// Paths observed completed across listings, retained across directory
	// navigation so a selection made in one directory stays excluded from
	// the import payload after the user browses elsewhere. SvelteSet (not
	// $state around a native Set, whose .add/.delete/.has are NOT
	// reactive) so a re-list's .add/.delete (a selected source marked
	// completed, or a stale completed cleared) re-runs the derived
	// selection count and the dispatch button state.
	let completedPaths = new SvelteSet<string>();
	// Paths observed in the pipeline (a book already pending, matched, or
	// processing) across listings, retained across directory navigation
	// for the same reason as completedPaths: a selection made in one
	// directory stays excluded from the import payload after the user
	// browses elsewhere, and a stale flag clears on a re-list that no
	// longer reports it. Same SvelteSet reactivity contract.
	let inQueuePaths = new SvelteSet<string>();
	// Filter to entries the index proved an ASIN for: present (one valid
	// ASIN) or ambiguous (multiple detected). missing/unknown/absent are
	// "without an ASIN detected" and drop out when this is on.
	let asinOnly = $state(false);

	// ASIN pre-import catalog check state. The dialog is owned by the page;
	// the runner is created on open and reset on close. `checkAbortController`
	// aborts in-flight fetches on cancel/close/unmount.
	let asinCheckOpen = $state(false);
	let checkRunner: AsinCheck | null = null;
	let checkResult = $state<AsinCheckResult | null>(null);
	let checkPhase = $state<'confirm' | 'running' | 'done'>('confirm');
	let checkError = $state<string | null>(null);
	let checkAbortController: AbortController | null = null;
	// The rows captured at confirm time: the check keeps them even if the
	// filtered listing changes while the dialog is open.
	let checkRows = $state<AsinCheckRow[]>([]);
	// Double-click guard: prevents re-entering importExistingAsins while
	// the POST is in flight.
	let checkImporting = $state(false);
	// Elapsed-time anchors while an import POST is in flight, from either
	// entry point: the intake probe pass (cover + ffprobe metadata, up to
	// 60s per book) can run for minutes before the response, so the wait gets
	// an honest visible status instead of a silent button. `importStartedAt`
	// feeds the footer button; `checkImportStartedAt` feeds the dialog's
	// status line. The dialog refuses dismissal while its import runs.
	let importStartedAt = $state<number | null>(null);
	let checkImportStartedAt = $state<number | null>(null);
	// The count frozen at the moment the ASIN import was submitted. The
	// dialog's "Importing N confirmed sources…" must keep naming the batch
	// the POST is actually importing: a background re-list can mark the
	// submitted sources in-queue mid-import and drain the live
	// importableCount to 0, which would otherwise announce "Importing 0".
	let checkImportSubmittedCount = $state(0);
	const importClock = liveNow(() => importStartedAt !== null || checkImportStartedAt !== null);

	// The elapsed-time suffix for a running import label: nothing while the
	// wait is under a second, then "Ns", then "Nm Ss" once a minute is up.
	function elapsedLabel(ms: number): string {
		const totalSeconds = Math.floor(ms / 1000);
		if (totalSeconds < 1) return '';
		if (totalSeconds < 60) return `${totalSeconds}s`;
		const minutes = Math.floor(totalSeconds / 60);
		const seconds = totalSeconds % 60;
		return `${minutes}m ${seconds}s`;
	}
	// The last delay the runner produced (for the cooldown message in the dialog).
	let checkLastDelay = $state<number | null>(null);

	const asinCheckSleep = (ms: number) => {
		const { promise, resolve } = Promise.withResolvers<void>();
		setTimeout(resolve, ms);
		return promise;
	};

	let sortBy = $state<'name' | 'date' | 'size'>('name');
	let sortDir = $state<'asc' | 'desc'>('asc');
	onDestroy(() => {
		refreshCancelled = true;
		// Cancel any in-flight ASIN check run on unmount.
		checkRunner?.cancel();
		checkAbortController?.abort();
	});

	// Start in the loading state: initPath() awaits /settings before any
	// directory request starts, so a false initial value renders the empty state.
	let loading = $state(true);
	let settingsError = $state<CleanedAdbError | null>(null);

	// Shared AUDIO_FILE_EXTS is the single source of truth for supported
	// audio containers (covers the same set as the backend audioExtensions,
	// including .wav/.opus/.oga/.mka).
	function isSupportedType(entry: DirectoryEntry): boolean {
		if (entry.type === 'dir') return true;
		return AUDIO_FILE_EXTS.test(entry.name);
	}

	function formatSize(bytes: number): string {
		if (bytes === 0) return '0 B';
		const units = ['B', 'KB', 'MB', 'GB'];
		const i = Math.floor(Math.log(bytes) / Math.log(1024));
		const value = bytes / Math.pow(1024, i);
		return `${value.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
	}

	function formatDate(iso: string): string {
		if (!iso) return '—';
		try {
			const d = new Date(iso);
			if (isNaN(d.getTime())) return '—';
			const now = new Date();
			const diff = now.getTime() - d.getTime();
			const days = Math.floor(diff / 86400000);
			if (days === 0) return 'today';
			if (days === 1) return 'yesterday';
			if (days < 7) return `${days}d ago`;
			if (days < 30) return `${Math.floor(days / 7)}w ago`;
			return d.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });
		} catch {
			return '—';
		}
	}

	// One fetch for the listing, used by initPath() and loadDirectory().
	// With indexing on, the server answers from the index (fast, with
	// evidence); the plain filesystem shape is the fallback. Both normalize
	// into the same entry state, so selection/sort/columns work unchanged.
	//
	// Navigation ownership: the live path at FETCH START is the token. A
	// late response must not commit entries/currentPath when a newer
	// navigation has since moved the live path (a background re-list of
	// /in landing after the user opened /in/book would send them back to
	// the root), so the commit is refused when the token no longer
	// matches. The INDEX state is a server-global, not a per-navigation
	// value: it is committed even when the navigation is refused, so a
	// superseded re-list still refreshes the freshness the banner reads.
	async function fetchListing(path: string, background = false): Promise<void> {
		// Monotonic request identity: a commit is valid only for the LATEST
		// request, not merely one whose captured path still matches. Two
		// navigations started before currentPath changes capture the same
		// path; if the earlier response lands first it moves currentPath,
		// and a path-token check would then refuse the LATER (newer)
		// response too, leaving the user at the older destination.
		//
		// A BACKGROUND re-list (the refresh poll) takes a separate,
		// lower-priority identity: it captures the CURRENT listingSeq
		// without bumping it, so it cannot discard an in-flight user
		// navigation. It commits only if no user navigation has since
		// bumped listingSeq (seq === listingSeq) AND it is still the
		// newest background request (bg === bgListingSeq) AND the
		// DISPLAYED path is still the one captured at refresh start
		// (reListPath === currentPath): a user navigation to B that
		// commits in flight changes currentPath WITHOUT bumping
		// listingSeq, so the sequence checks alone would let a late
		// background re-list of A send the user back to A.
		let bg = 0;
		let seq: number;
		const reListPath = background ? currentPath : '';
		if (background) {
			bg = ++bgListingSeq;
			seq = listingSeq; // read, do NOT bump: user navigation owns it
		} else {
			seq = ++listingSeq;
		}
		const useIndex = settings?.indexing_enabled === true;
		if (useIndex) {
			const response = await get<IndexedDirectoriesResponse>(
				`/directories?path=${encodeURIComponent(path)}&index=1`
			);
			if (response.index !== undefined) indexState = response.index ?? null;
			if (seq !== listingSeq || (background && (bg !== bgListingSeq || reListPath !== currentPath))) return;
			entries = validEntries(response.entries || []);
			syncCompletedPaths(entries);
			syncInQueuePaths(entries);
			currentPath = response.path || path;
			return;
		}
		// The filesystem shape has no index state: clear it so a stale
		// indexed freshness cannot survive a turn of the indexing toggle.
		const response = await get<DirectoriesResponse>(`/directories?path=${encodeURIComponent(path)}`);
		indexState = null;
		if (seq !== listingSeq || (background && (bg !== bgListingSeq || reListPath !== currentPath))) return;
		entries = validEntries(response.entries || []);
		syncCompletedPaths(entries);
		syncInQueuePaths(entries);
		currentPath = response.path || path;
	}

	async function initPath() {
		loading = true;
		// One delayed-load window spans the settings fetch and the first
		// directory fetch, so the 200 ms skeleton delay covers both requests.
		await dl.run(async () => {
			let cfg: Settings;
			try {
				cfg = await get<Settings>('/settings', {});
			} catch (e) {
				// Settings failures keep their own alert (with the Settings
				// link); directory failures surface through dl.error.
				settingsError = toCleanedError(e);
				return;
			}
			if (!cfg?.input_dir) {
				settingsError = toCleanedError('Source directory is not configured.');
				return;
			}
			settings = cfg;
			// A retry/reload with indexing off must not keep a stale ASIN
			// filter: the checkbox hides (it is gated on the setting), but
			// a carried asinOnly would still drop every evidence-less row.
			if (cfg?.indexing_enabled !== true) asinOnly = false;
			await fetchListing(cfg.input_dir);
			// Append-while-you-browse: if the index is on but stale for this
			// visit (never run, old, or pointing at a different root), kick a
			// non-blocking refresh and re-list when it lands.
			void maybeBackgroundRefresh();
		});
		loading = false;
	}

	// After the first listing paints, refresh the index when it is on and
	// any of: no index state (the server fell back to the filesystem for a
	// path outside the indexed root — e.g. the input root changed and the
	// rescan has not landed yet), the last run is missing or > 60 s old,
	// OR the state is non-terminal (queued/running) — an in-flight scan
	// must be polled to its terminal regardless of last_run_at age.
	// The root itself is not compared client-side: the server stores the
	// canonical (absolute, tilde-expanded) root while settings holds the
	// raw value, so a client comparison would spuriously fire for tilde
	// configurations; a stale root already produces no index state for
	// the listing. The refresh is fire-and-forget; the UI re-lists when
	// its captured generation lands. A refresh request coalesces with a
	// running scan on the same root, so re-requesting is safe.
	async function maybeBackgroundRefresh() {
		if (settings?.indexing_enabled !== true) return;
		const st = indexState;
		const nonTerminal = !!st && (st.status === 'queued' || st.status === 'running');
		const stale =
			!st ||
			!st.last_run_at ||
			(Date.now() - Date.parse(st.last_run_at)) / 1000 > 60;
		if (!nonTerminal && !stale) return;
		indexBusy = true;
		try {
			refreshCancelled = false;
			const res = await post<{ state: IndexState }>('/index/refresh', {});
			const gen = res?.state?.generation ?? -1;
			// The server allows a 30-minute extraction budget per scan, so
			// monitoring must outlive any single scan: 900 polls x 2 s.
			for (let i = 0; i < 900; i++) {
				await new Promise((r) => setTimeout(r, 2000));
				if (refreshCancelled) return; // page unmounted
				const cur = await get<{ state: IndexState }>('/index');
				const s = cur?.state;
				// ANY terminal generation >= the one we asked for ends the
				// wait. The server exposes only the CURRENT status mirror:
				// a superseding scan replaces generation N's terminal with
				// N+1's, so requiring strict equality (the prior === gen)
				// meant a root change that queued N+1 while N ran left us
				// polling for a terminal the mirror no longer reports — N
				// finished, but the page never learned it. A NEWER terminal
				// proves the older scan is no longer running (its evidence
				// is at least as fresh), so >= is the correct bound.
				if (s && s.generation >= gen &&
					['done', 'truncated', 'interrupted', 'error'].includes(s.status)) {
					indexState = s;
					// Re-list the directory the user is on NOW: the path
					// is captured immediately before the fetch (navigation
					// ownership), and fetchListing re-verifies the
					// background token before committing — a user
					// navigation that lands in the meantime owns the
					// current listing, so the late background response is
					// refused (and it does not bump listingSeq, so the
					// user's pending response is not discarded either).
					const reListPath = currentPath;
					await fetchListing(reListPath, true);
					return;
				}
			}
		} catch {
			// Decorative: a failed background refresh just leaves the stale
			// listing in place; the manual path is the Refresh control.
		} finally {
			indexBusy = false;
		}
	}

	function validEntries(list: IndexedDirectoryEntry[]): IndexedDirectoryEntry[] {
		return list.filter((e) => e.name && e.path && e.name !== '.' && e.name !== '..');
	}

	// Replace the completion status ONLY for the paths this response
	// covers (add if completed, remove if not) — a newer listing that
	// reports completed:false must clear a stale cached status — while
	// retaining the status of paths in OTHER directories (the
	// cross-navigation retention above).
	function syncCompletedPaths(list: IndexedDirectoryEntry[]) {
		for (const e of list) {
			if (e.completed === true) completedPaths.add(e.path);
			else completedPaths.delete(e.path);
		}
	}

	// Same contract as syncCompletedPaths for the in-queue signal: the
	// paths this response covers are added/removed, and paths in OTHER
	// directories keep their status across navigation. A path that turns
	// in queue is also dropped from the live selection: the row checkbox
	// is disabled once in queue, so a checked-while-disabled row would
	// read as selected while the footer and the payload both skip it.
	// (A selection made in another directory stays selected and stays
	// excluded from the payload by the cross-directory filter below.)
	function syncInQueuePaths(list: IndexedDirectoryEntry[]) {
		let droppedSelection = false;
		for (const e of list) {
			if (e.in_queue === true) {
				inQueuePaths.add(e.path);
				if (selectedPaths.has(e.path)) {
					droppedSelection = true;
				}
			} else {
				inQueuePaths.delete(e.path);
			}
		}
		if (droppedSelection) {
			selectedPaths = new Set(Array.from(selectedPaths).filter((p) => !inQueuePaths.has(p)));
		}
	}

	async function loadDirectory(path: string) {
		loading = true;
		await dl.run(async () => {
			await fetchListing(path);
			// Keep selectedPaths alive across directory navigation so user selections are not lost
			filterAndSort();
		});
		loading = false;
	}

	// Live scan progress (the "X of N" count) is owned by the app-wide
	// IndexStatusBanner under the nav; this line only reports the page's
	// own listing freshness.
	function showIndexPrompt(): boolean {
		return settings?.indexing_enabled === false && !indexPromptDismissed;
	}

	function dismissIndexPrompt() {
		try {
			localStorage.setItem(INDEX_PROMPT_KEY, '1');
		} catch {
			// storage unavailable — the banner stays for this page only
		}
		indexPromptDismissed = true;
	}

	let indexEnableBusy = $state(false);
	let indexEnableError = $state<string | null>(null);

	async function enableIndex() {
		if (indexEnableBusy) return;
		indexEnableBusy = true;
		indexEnableError = null;
		try {
			await put<Settings>('/settings', { indexing_enabled: true });
		} catch {
			// The busy flag clears in `finally`: a failed PUT must leave
			// the button clickable so the retry path works.
			indexEnableError =
				"Couldn't enable source indexing. Check your connection and try again.";
			return;
		} finally {
			indexEnableBusy = false;
		}
		settings = { ...(settings as Settings), indexing_enabled: true };
		await initPath();
	}

	// ASIN evidence uses the books-list badge grammar: one valid unambiguous
	// ASIN gets the monospace badge; everything else is an honest "—".
	// ASIN is source evidence, not AudiobookDB provenance, so it is a neutral
	// chip, not the magenta AbDB mark.
	function asinCell(evidence: IndexEvidence | undefined): { kind: 'value' | 'many' | 'dash'; text: string } {
		const a = evidence?.asin;
		if (!a) return { kind: 'dash', text: '—' };
		if (a.status === 'present' && a.value) return { kind: 'value', text: a.value };
		if (a.status === 'ambiguous') return { kind: 'many', text: `${a.count ?? 2} ASINs` };
		return { kind: 'dash', text: '—' };
	}

	function titleCell(evidence: IndexEvidence | undefined): string {
		return evidence?.title || '—';
	}

	// An entry counts as "ASIN detected" when the index evidence holds
	// either an ASIN or multiple ASINs; missing/unknown/absent evidence
	// does not.
	function hasAsin(evidence: IndexEvidence | undefined): boolean {
		const a = evidence?.asin;
		if (!a) return false;
		return a.status === 'present' || a.status === 'ambiguous';
	}

	// The current listing carries index evidence when at least one row has
	// an `evidence` projection. Index-mode rows always carry one (even a
	// `missing`/absent ASIN), so a projection's presence proves the listing
	// was served from the index; a filesystem-fallback listing (a parent
	// navigation outside the indexed root, a guarded/truncated table, an
	// index read error) serves plain rows with no projection. The server's
	// same-root fallback ALSO carries the index state (status without rows),
	// so indexState presence alone does not prove the rows are evidence-
	// backed — the projection does.
	function hasEvidenceProjection(): boolean {
		return entries.some((e) => e.evidence !== undefined);
	}

	// A directory-wide "no ASINs" claim needs every row to hold a definite
	// ASIN answer ('missing' proves a complete extraction pass found none;
	// 'present'/'ambiguous' are definite too, they just match the filter).
	// A row without an evidence projection, an asin projection, or with an
	// 'unknown' status was never checked, so a listing that contains one
	// cannot support a definitive absence claim.
	function fullyProbed(): boolean {
		return entries.every((e) => {
			const s = e.evidence?.asin?.status;
			return s === 'present' || s === 'ambiguous' || s === 'missing';
		});
	}

	function filterAndSort() {
		const q = search.trim().toLowerCase();
		let result: DirectoryEntry[];

		// A listing without an index evidence projection cannot answer the
		// ASIN filter, so a stale asinOnly must not drop its rows. The
		// checkbox and the empty-state claim are gated on the same signal
		// (canFilterByAsin), so the filter only runs when it is meaningful.
		const applyAsinOnly = asinOnly && hasEvidenceProjection();

		if (applyAsinOnly) {
			result = entries.filter((e) => hasAsin(e.evidence));
		} else if (!q) {
			result = entries;
		} else {
			result = entries.filter((e) => e.name.toLowerCase().includes(q));
		}

		// The ASIN filter and the name search combine: both must match.
		if (applyAsinOnly && q) {
			result = result.filter((e) => e.name.toLowerCase().includes(q));
		}

		if (!showCompleted) {
			result = result.filter((e) => e.completed !== true);
		}

		result = [...result].sort((a, b) => {
			// Directories always first
			if (a.type === 'dir' && b.type !== 'dir') return -1;
			if (a.type !== 'dir' && b.type === 'dir') return 1;

			let cmp = 0;
			if (sortBy === 'name') {
				cmp = a.name.localeCompare(b.name);
			} else if (sortBy === 'date') {
				cmp = (a.mod_time || '').localeCompare(b.mod_time || '');
			} else {
				cmp = (a.size || 0) - (b.size || 0);
			}
			return sortDir === 'desc' ? -cmp : cmp;
		});

		filtered = result;
	}

	// A selectable entry is a supported-type entry that is NOT already in
	// the pipeline: an in-queue source has a book pending/matched/processing
	// at its path, so re-importing it would duplicate the queue item (the
	// server reuses the existing book row). The predicate is the single
	// source of truth for the row checkbox, the select-all checkbox, the
	// allSelected state, and the payload filter.
	function isSelectable(e: DirectoryEntry): boolean {
		return isSupportedType(e) && !isInQueue(e);
	}

	function togglePath(path: string) {
		const entry = filtered.find((e) => e.path === path);
		if (entry && !isSelectable(entry)) return;
		const next = new Set(selectedPaths);
		if (next.has(path)) next.delete(path);
		else next.add(path);
		selectedPaths = next;
	}

	function toggleSelectAll() {
		// Unsupported and in-queue entries have disabled checkboxes, so
		// bulk selection only applies to entries the selectable predicate
		// accepts; with none selectable the click is a no-op, matching the
		// derived allSelected.
		const selectable = filtered.filter((e) => isSelectable(e));
		if (selectable.length === 0) return;
		const allSelected = selectable.every((e) => selectedPaths.has(e.path));
		const next = new Set(selectedPaths);
		selectable.forEach((e) => {
			if (allSelected) next.delete(e.path);
			else next.add(e.path);
		});
		selectedPaths = next;
	}

	function toggleSort(field: 'name' | 'date' | 'size') {
		if (sortBy === field) {
			sortDir = sortDir === 'asc' ? 'desc' : 'asc';
		} else {
			sortBy = field;
			sortDir = 'asc';
		}
	}

	function parentPath(path: string) {
		if (!path) return '/';
		const idx = path.lastIndexOf('/');
		if (idx <= 0) return '/';
		return path.slice(0, idx);
	}

	function selectedSourcePaths(): string[] {
		// A selected path is excluded from the payload when it is hidden
		// (completed and the filter is off) or in the pipeline (a book
		// already at the path): the retention sets are cross-directory, so
		// a selection made before the user browses elsewhere (or before a
		// re-list marked the source in queue) must never ride into the
		// import payload.
		const paths = Array.from(selectedPaths)
			.filter((p) => (showCompleted || !completedPaths.has(p)) && !inQueuePaths.has(p))
			.sort((a, b) => a.length - b.length || a.localeCompare(b));
		const kept: string[] = [];
		for (const path of paths) {
			const covered = kept.some((parent) => path === parent || path.startsWith(`${parent.replace(/\/$/, '')}/`));
			if (!covered) kept.push(path);
		}
		return kept;
	}

	async function start() {
		const sourcePaths = selectedSourcePaths();
		if (sourcePaths.length === 0) return;
		creating = true;
		importStartedAt = Date.now();
		dl.setError(null);
		try {
			const payload = { books: sourcePaths.map((src_path) => ({ src_path })) };
			await post<CreateBooksResponse>('/books', payload);
			await goto('/match');
		} catch (e) {
			dl.setError(toCleanedError(e));
			creating = false;
		} finally {
			importStartedAt = null;
		}
	}

	// --- ASIN pre-import catalog check ---

	/**
	 * Build the check rows from the CURRENT filtered listing. One row per
	 * importable entry whose ASIN evidence is 'present' (single value);
	 * ambiguous rows become skipped rows. Entries Import cannot accept
	 * (unsupported files, sources already in the pipeline) are left out, so
	 * the count the dialog reports is the count its import action can send.
	 * Dedupe by ASIN, keeping every source path: the FIRST entry in listing
	 * order is the row, but other entries sharing that ASIN are appended to
	 * the row's srcPaths list.
	 */
	function openAsinCheck() {
		const rows: AsinCheckRow[] = [];
		const asinToRows = new Map<string, AsinCheckRow>();

		for (const entry of filtered) {
			if (!isSelectable(entry)) continue;
			const evidence = entry.evidence;
			if (!evidence?.asin) continue;
			const asinInfo = evidence.asin;
			if (asinInfo.status === 'ambiguous') {
				// Ambiguous rows are skipped and counted, never guessed.
				rows.push({
					id: entry.path,
					asin: null,
					name: entry.name,
					srcPath: entry.path,
					srcPaths: [],
					state: 'skipped'
				});
				continue;
			}
			if (asinInfo.status !== 'present' || !asinInfo.value) continue;
			const asin = asinInfo.value;
			const existing = asinToRows.get(asin);
			if (existing) {
				// Duplicate ASIN: append this path to the existing row.
				existing.srcPaths.push(entry.path);
				continue;
			}
			const row: AsinCheckRow = {
				id: entry.path,
				asin,
				name: entry.name,
				srcPath: entry.path,
				srcPaths: [entry.path],
				state: 'pending'
			};
			asinToRows.set(asin, row);
			rows.push(row);
		}

		checkRows = rows;
		checkResult = null;
		checkPhase = 'confirm';
		checkError = null;
		asinCheckOpen = true;
	}

	/**
	 * The catalog lookup for one ASIN. A 404 rejects as "not in the
	 * catalog" (the runner maps it to `missing`); any other ApiError
	 * rejects with the cleaned message; a 429 rejects with retryAfterMs
	 * preserved so the runner's cooldown honors it.
	 */
	async function asinLookup(asin: string): Promise<{ exists: boolean; title?: string }> {
		try {
			const book = await get<AudiobookDBBook>(
				`/search/by-asin/${encodeURIComponent(asin)}`,
				{ signal: checkAbortController?.signal }
			);
			return { exists: true, title: book.title };
		} catch (e) {
			// Classify the error for the runner. ApiError carries status and
			// retryAfterMs; narrow without inline-casting a fabricated shape.
			const status = e && typeof e === 'object' && 'status' in e ? (e as { status: unknown }).status : undefined;
			const message = e instanceof Error ? e.message : 'Lookup failed.';
			const retryAfterMs = e && typeof e === 'object' && 'retryAfterMs' in e
				? (e as { retryAfterMs: unknown }).retryAfterMs
				: null;
			if (status === 404) {
				// 404 → not in catalog: resolve as missing (the runner maps
				// {exists: false} to 'missing').
				return { exists: false };
			}
			// Re-throw with the shape the runner expects (status + retryAfterMs).
			const enriched = new Error(message);
			(enriched as any).status = status;
			(enriched as any).retryAfterMs = retryAfterMs;
			throw enriched;
		}
	}

	/** Start the check run. */
	function runAsinCheck() {
		// A run with nothing to check (no present ASINs) would never settle:
		// isDone() stays false with zero rows. Guard against it.
		if (checkRows.length === 0) return;
		checkPhase = 'running';
		checkError = null;
		checkAbortController = new AbortController();

		const runner = createAsinCheck({
			concurrency: 3,
			lookup: asinLookup,
			backoffMs: defaultBackoffMs,
			sleep: asinCheckSleep
		});
		checkRunner = runner;

		// Subscribe FIRST, then start: the notification handler re-reads
		// the result and flips to done when every row settles.
		runner.subscribe(() => {
			checkResult = runner.result();
			checkLastDelay = runner.lastDelayMs();
			if (runner.isDone()) {
				checkPhase = 'done';
			}
		});

		runner.start(checkRows);
	}

	/** Cancel the check run and close the dialog. */
	function cancelAsinCheck() {
		checkRunner?.cancel();
		checkAbortController?.abort();
		asinCheckOpen = false;
	}

	/**
	 * The source paths the dialog's "Import {n} existing" action POSTs:
	 * every path on a row the catalog confirmed. The check covers the whole
	 * filtered listing, so its confirmed set — not the page selection — is
	 * the import scope; the dialog counts the same set it imports.
	 */
	const importablePaths = $derived(
		checkResult
			? checkResult.rows
					.filter((r) => r.state === 'exists')
					.flatMap((r) => r.srcPaths)
					// A background re-list can make a source ineligible AFTER
					// the check confirmed it: in queue (a book reached
					// pending/matched) or completed (the filter is off). The
					// fresher listing evidence wins, mirroring
					// selectedSourcePaths(), so a stale or duplicate queue
					// item is never filed.
					.filter((p) => (showCompleted || !completedPaths.has(p)) && !inQueuePaths.has(p))
			: []
	);
	const importableCount = $derived(importablePaths.length);

	/** Import the confirmed rows and navigate to Match.
	 *  TODO: The precheck result could be reused by Match to avoid re-lookup
	 *  of the books it just confirmed. This would require cross-page state
	 *  sharing (sessionStorage, query param, or a shared store).
	 */
	async function importExistingAsins() {
		if (checkImporting) return;
		const sourcePaths = importablePaths;
		if (sourcePaths.length === 0) return;
		checkImporting = true;
		checkImportStartedAt = Date.now();
		checkImportSubmittedCount = sourcePaths.length;
		try {
			await post<CreateBooksResponse>('/books', {
				books: sourcePaths.map((src_path) => ({ src_path }))
			});
			await goto('/match');
		} catch (e) {
			// Keep the dialog open; show the error so the user can retry.
			checkError = toCleanedError(e).message;
		} finally {
			checkImportStartedAt = null;
			checkImporting = false;
		}
	}

	/** Close the dialog and reset the runner. */
	function closeAsinCheck() {
		checkRunner?.reset();
		checkRunner = null;
		checkAbortController?.abort();
		asinCheckOpen = false;
	}

	// Cleanup when the dialog flag flips to false: covers every dismissal
	// path (footer buttons, Escape, backdrop, X) with one code path.
	$effect(() => {
		if (!asinCheckOpen) {
			checkRunner?.reset();
			checkRunner = null;
			checkAbortController?.abort();
			checkResult = null;
			checkPhase = 'confirm';
			checkError = null;
			checkRows = [];
		}
	});

	// Read the dismissal once on load so a dismissed prompt stays gone across
	// visits; a failed read just leaves the prompt for this page.
	$effect(() => {
		try {
			indexPromptDismissed = localStorage.getItem(INDEX_PROMPT_KEY) === '1';
		} catch {
			indexPromptDismissed = false;
		}
	});

	$effect(() => {
		initPath();
	});

	$effect(() => {
		filterAndSort();
	});

	// Checkbox state tracks the same selectable set toggleSelectAll uses.
	// An empty selectable set (a filter that matches only unsupported or
	// in-queue entries) must not read as "everything is selected":
	// Array.prototype.every on an empty list is true, which would render
	// the checkbox checked and make clicking it a no-op.
	const selectableCount = $derived(filtered.filter((e) => isSelectable(e)).length);
	const allSelected = $derived(
		selectableCount > 0 &&
			filtered.filter((e) => isSelectable(e)).every((e) => selectedPaths.has(e.path))
	);
	const selectedCount = $derived(selectedSourcePaths().length);
	const canSelect = $derived(selectableCount > 0);
	// The ASIN filter is offered only when indexing is on AND the current
	// listing actually carries an index evidence projection. A filesystem-
	// fallback listing serves plain rows whose evidence cannot be known, so
	// offering the filter there would silently drop every row.
	// The settings read is wrapped in a function: a bare `$derived` reading
	// `settings?.indexing_enabled` narrows `settings` to `never` in the
	// Svelte 5 compiler, so the derived must go through a closure.
	function canFilter(): boolean {
		return settings?.indexing_enabled === true && hasEvidenceProjection();
	}
	const canFilterByAsin = $derived(canFilter());

	// Elapsed-time labels for the two import surfaces while their POST runs.
	// A short wait reads "Importing…"; a long one appends the honest elapsed
	// time ("Importing… 1m 24s"), because the intake probe pass can run for
	// minutes and a frozen label would look like a dead click again. Empty
	// while no import is in flight.
	const importElapsedLabel = $derived(
		importStartedAt !== null ? elapsedLabel(importClock.now - importStartedAt) : ''
	);
	const checkImportElapsedLabel = $derived(
		checkImportStartedAt !== null ? elapsedLabel(importClock.now - checkImportStartedAt) : ''
	);
</script>

<svelte:head>
	<title>Import — Bragi Books</title>
</svelte:head>

<PageHeader
	title="Import"
	description="Select the source directories or files to add to your library. They move to Match next."
/>

{#if showIndexPrompt()}
	<div class="mb-6">
		<Alert role="status">
			{#snippet actions()}
				<Button variant="primary" loading={indexEnableBusy} onclick={enableIndex}>Enable index</Button>
				<Button variant="ghost" onclick={dismissIndexPrompt}>Dismiss</Button>
			{/snippet}
			<span>
				Builds a source index of your input folder so Import loads faster and
				matching starts sooner. You can turn it off in Settings.
			</span>
			{#if indexEnableError}
				<span class="block text-xs font-medium text-[var(--state-red)]" role="alert">{indexEnableError}</span>
			{/if}
		</Alert>
	</div>
{/if}

{#if settingsError}
	<div class="mb-6">
		<Alert variant="error" onretry={() => (settingsError = null, initPath())}>
			<div class="flex flex-col gap-1">
				<span>{settingsError.message}</span>
				<ErrorDetail raw={settingsError.raw} />
				<span class="text-xs opacity-80">Open <a href="/settings" class="inline-flex min-h-11 items-center underline font-medium">Settings</a> to configure the source directory.</span>
			</div>
		</Alert>
	</div>
{:else if dl.error}
	<div class="mb-6">
		<Alert variant="error" onretry={initPath}>
			{dl.error.message}
			<ErrorDetail raw={dl.error.raw} needsSettings={dl.error.needsSettings} />
		</Alert>
	</div>
{/if}

<!-- Source browser -->
{#if !settingsError}
<div class="relative overflow-hidden rounded-md border border-[var(--border)] bg-[var(--bg-panel)]">
	<!-- Toolbar: path navigation + controls -->
	<div class="border-b border-[var(--border-subtle)] p-3 sm:p-4">
		<!-- Path bar -->
		<div class="mb-3 flex items-center gap-2 text-sm">
			{#if currentPath !== '/'}
				<button
					type="button"
					class="inline-flex min-h-[44px] items-center gap-1 rounded-sm border border-[var(--border)] bg-[var(--surface)] px-3 py-2 text-sm font-medium text-[var(--text-secondary)] transition-colors hover:bg-[var(--surface-hover)] hover:text-[var(--text)]"
					onclick={() => loadDirectory(parentPath(currentPath))}
					aria-label="Go to parent directory"
				>
					<ChevronUp class="h-4 w-4" aria-hidden="true" />
					Parent
				</button>
			{/if}
			<span class="truncate font-mono text-xs text-[var(--text-secondary)]" title={currentPath || '/'}>{currentPath || '/'}</span>
		</div>

		{#if settings?.indexing_enabled === true && indexState}
			<div class="mb-2 flex items-center gap-2 text-xs text-[var(--text-muted)]" role="status" aria-live="polite">
				{#if indexBusy || ['queued', 'running'].includes(indexState.status)}
					<span>Checking for new sources…</span>
				{:else if indexState.status === 'truncated'}
					<span class="text-[var(--state-amber)]"><span class="font-mono text-[var(--text-secondary)]">{indexState.entries}</span> sources indexed · index incomplete{indexState.detail ? ` (${indexState.detail})` : ''}</span>
				{:else if indexState.status === 'interrupted'}
					<span class="text-[var(--state-amber)]"><span class="font-mono text-[var(--text-secondary)]">{indexState.entries}</span> sources indexed · index interrupted</span>
				{:else if indexState.status === 'error'}
					<span class="text-[var(--state-red)]">Index failed{indexState.detail ? ` (${indexState.detail})` : ''}</span>
				{:else if indexState.last_run_at}
					<span><span class="font-mono text-[var(--text-secondary)]">{indexState.entries}</span> indexed · {formatDate(indexState.last_run_at)}</span>
				{:else}
					<span>Not indexed yet</span>
				{/if}
			</div>
		{/if}

		<!-- Controls row -->
		<div class="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
			<div class="flex items-center gap-0.5 self-start rounded-sm border border-[var(--border)] bg-[var(--surface)] p-0.5">
				{#each ['name', 'date', 'size'] as field}
					<button
						type="button"
						class={["inline-flex min-h-[44px] items-center gap-1 rounded-sm px-3 py-2 text-xs font-medium capitalize transition-colors", sortBy === field ? 'bg-[var(--bg-panel)] text-[var(--text)] shadow-sm' : 'text-[var(--text-muted)] hover:text-[var(--text)]'].join(' ')}
						onclick={() => toggleSort(field as 'name' | 'date' | 'size')}
						aria-label="Sort by {field}{sortBy === field ? (sortDir === 'asc' ? ', ascending' : ', descending') : ''}"
					>
						{field}
						{#if sortBy === field}
							{#if sortDir === 'asc'}
								<ChevronUp class="h-3.5 w-3.5" aria-hidden="true" />
							{:else}
								<ChevronDown class="h-3.5 w-3.5" aria-hidden="true" />
							{/if}
						{/if}
					</button>
				{/each}
			</div>
			<div class="flex w-full flex-col gap-2 md:flex-row md:items-center md:w-auto">
				{#if canFilterByAsin}
					<label class="inline-flex min-h-[44px] cursor-pointer items-center gap-2 whitespace-nowrap text-sm text-[var(--text)]">
						<input
							type="checkbox"
							class="h-4 w-4 flex-shrink-0"
							bind:checked={asinOnly}
							aria-label={asinOnly ? 'Show all entries' : 'ASIN only: filter to entries with a detected ASIN'}
						/>
						{asinOnly ? 'Show all' : 'ASIN only'}
					</label>
					{#if asinOnly}
						<Button variant="secondary" onclick={openAsinCheck}>Check ASINs</Button>
					{/if}
				{/if}
				<label class="inline-flex min-h-[44px] cursor-pointer select-none items-center gap-2 text-sm text-[var(--text-secondary)]">
					<input type="checkbox" class="h-4 w-4" bind:checked={showCompleted} aria-label="Show completed" />
					Show completed
				</label>
				<input
					bind:value={search}
					type="search"
					placeholder="Filter entries…"
					class="w-full min-h-[44px]"
					aria-label="Filter entries"
				/>
			</div>
		</div>
	</div>

	<!-- Content area -->
	{#if entries.length === 0}
		{#if !dl.hasLoaded && !dl.showSkeleton}
			<!-- 200 ms delay window spanning the settings + first directory
			     fetch: announce pending; no skeleton, no empty state. -->
			<div class="flex h-[25rem] items-center justify-center" role="status" aria-live="polite">
				<span class="sr-only">Loading source directory…</span>
			</div>
		{:else if loading || dl.showSkeleton}
			<div class="p-3 space-y-2" aria-label="Directory loading">
				{#each Array(8) as _}
					<Skeleton height="2.5rem" />
				{/each}
			</div>
		{:else if dl.error}
			<!-- The failure alert above owns this space; do not also claim "empty". -->
		{:else}
			<EmptyState
				title="No source directories found"
				description="The configured input directory is empty. Bragi Books imports whole audiobook folders, so place your source directories there first."
				actionLabel="Check input settings"
				actionHref="/settings"
			/>
		{/if}
	{:else}
		<!-- Loading overlay -->
		{#if loading}
			<div class="absolute inset-0 z-10 flex items-center justify-center rounded-sm bg-[var(--surface)]/60 backdrop-blur-[1px]">
				<div class="text-sm text-[var(--text-muted)]">Loading…</div>
			</div>
		{/if}

		<!-- Selection header -->
		<div class="flex items-center gap-3 border-b border-[var(--border-subtle)] px-4 py-2 text-sm">
			<input
				type="checkbox"
				class="h-4 w-4 flex-shrink-0"
				checked={allSelected}
				disabled={!canSelect}
				onchange={toggleSelectAll}
				aria-label="Select all visible"
			/>
			<span class="text-[var(--text-muted)]">Select all visible</span>
			{#if selectedCount > 0}
				<span class="ml-auto font-mono text-xs tabular-nums text-[var(--text-secondary)]">{selectedCount} selected</span>
			{/if}
		</div>

		<!-- Entry table -->
		<div class="max-h-[55vh] overflow-auto">
			<!-- Column headers -->
			<div class="import-column-header flex items-center gap-3 border-b border-[var(--border-subtle)] px-4 py-1.5 text-xs font-medium text-[var(--text-muted)] bg-[var(--surface)]">
				<div class="w-4" aria-hidden="true"></div>
				<div class="flex-1">Source</div>
				<div class="import-evidence-cell w-28">ASIN</div>
				<div class="import-evidence-cell w-40">Title</div>
				<div class="w-24 text-right">Date</div>
				<div class="w-20 text-right">Size</div>
			</div>

			{#each filtered as entry (entry.path)}
				{@const inQueue = isInQueue(entry)}
				{#if entry.type === 'dir'}
					{@const asin = asinCell(entry.evidence)}
					<!-- Directory row — navigable; in-queue entries are grayed out and not selectable -->
					<div class={["import-entry group flex items-center gap-3 border-b border-[var(--border-subtle)] px-4 py-2 last:border-b-0 transition-colors", inQueue ? 'opacity-60' : 'hover:bg-[var(--surface-hover)]'].join(' ')}>
						<input
							type="checkbox"
							class="h-4 w-4 flex-shrink-0"
							checked={selectedPaths.has(entry.path)}
							disabled={inQueue}
							onchange={() => !inQueue && togglePath(entry.path)}
							aria-label={inQueue ? `${IN_QUEUE_LABEL}: directory ${entry.name}` : `Select directory ${entry.name}`}
						/>
						<button
							type="button"
							class={["import-entry__name flex min-w-0 flex-1 items-center gap-1.5 text-left text-sm font-medium", inQueue ? 'text-[var(--text-muted)]' : 'truncate text-[var(--text)] hover:text-[var(--workspace-action)]'].join(' ')}
							title={entry.name}
							onclick={() => loadDirectory(entry.path)}
						>
							<Folder class="h-4 w-4 flex-shrink-0 text-[var(--workspace-action)]" aria-hidden="true" />
							<span class="truncate">{entry.name}</span>
							{#if inQueue}
								<span class="import-queue-state inline-flex items-center gap-1 whitespace-nowrap">
									<CheckCircle class="h-3.5 w-3.5 flex-shrink-0" aria-hidden="true" />
									{IN_QUEUE_LABEL}
								</span>
							{/if}
						</button>
						<div class="import-evidence-cell w-28 text-xs">
							{#if asin.kind === 'value'}
								<span class="import-asin-badge">{asin.text}</span>
							{:else if asin.kind === 'many'}
								<span class="text-[var(--text-muted)]">{asin.text}</span>
							{:else}
								<span class="text-[var(--text-muted)]">—</span>
							{/if}
						</div>
						<div class="import-evidence-cell w-40 truncate text-xs text-[var(--text-muted)]" title={titleCell(entry.evidence) !== '—' ? titleCell(entry.evidence) : undefined}>{titleCell(entry.evidence)}</div>
						<div class="import-entry__date w-24 text-right text-xs text-[var(--text-muted)]" aria-hidden="true">{formatDate(entry.mod_time)}</div>
						<div class="import-entry__size w-20 text-right text-xs text-[var(--text-muted)]">—</div>
					</div>
				{:else}
					{@const supported = isSupportedType(entry)}
					{@const asin = asinCell(entry.evidence)}
					<!-- File row — selectable; unsupported files and in-queue entries are muted -->
					<div class={["import-entry flex items-center gap-3 border-b border-[var(--border-subtle)] px-4 py-2 last:border-b-0 transition-colors", supported && !inQueue ? 'hover:bg-[var(--surface-hover)]' : 'opacity-60'].join(' ')}>
						<input
							type="checkbox"
							class="h-4 w-4 flex-shrink-0"
							checked={selectedPaths.has(entry.path)}
							disabled={!supported || inQueue}
							onchange={() => supported && !inQueue && togglePath(entry.path)}
							aria-label={inQueue ? `${IN_QUEUE_LABEL}: file ${entry.name}` : `Select file ${entry.name}`}
						/>
						<div class="import-entry__name flex min-w-0 flex-1 items-center gap-1.5">
							{#if supported && !inQueue}
								<FileAudio class="h-4 w-4 flex-shrink-0 text-[var(--text-muted)]" aria-hidden="true" />
							{:else if inQueue}
								<CheckCircle class="h-4 w-4 flex-shrink-0 text-[var(--text-muted)]" aria-hidden="true" />
							{:else}
								<File class="h-4 w-4 flex-shrink-0 text-[var(--border-strong)]" aria-hidden="true" />
							{/if}
							<span class={["truncate text-sm", inQueue ? 'text-[var(--text-muted)]' : supported ? 'text-[var(--text)]' : 'text-[var(--text-muted)] line-through'].join(' ')} title={entry.name}>
								{entry.name}
							</span>
							{#if inQueue}
								<span class="import-queue-state inline-flex items-center gap-1 whitespace-nowrap text-xs">
									{IN_QUEUE_LABEL}
								</span>
							{/if}
						</div>
						<div class="import-evidence-cell w-28 text-xs">
							{#if asin.kind === 'value'}
								<span class="import-asin-badge">{asin.text}</span>
							{:else if asin.kind === 'many'}
								<span class="text-[var(--text-muted)]">{asin.text}</span>
							{:else}
								<span class="text-[var(--text-muted)]">—</span>
							{/if}
						</div>
						<div class="import-evidence-cell w-40 truncate text-xs text-[var(--text-muted)]" title={titleCell(entry.evidence) !== '—' ? titleCell(entry.evidence) : undefined}>{titleCell(entry.evidence)}</div>
						<div class="import-entry__date w-24 text-right text-xs text-[var(--text-muted)]" aria-hidden="true">{formatDate(entry.mod_time)}</div>
						<div class="import-entry__size w-20 text-right text-xs text-[var(--text-muted)]" aria-hidden="true">{formatSize(entry.size)}</div>
					</div>
				{/if}
			{:else}
				{@const anyFilterActive = search.trim() !== '' || asinOnly}
				{#if anyFilterActive}
					<!-- No entries match filter -->
					<div class="px-4 py-6 text-center text-sm text-[var(--text-muted)]">
						{#if asinOnly && canFilterByAsin && fullyProbed()}
							No entries with an ASIN{search.trim() ? ' match your filter' : ' in this directory'}.
						{:else}
							No entries match your filter.
						{/if}
						<button
							type="button"
							class="ml-1 text-[var(--text-secondary)] hover:text-[var(--text)] hover:underline"
							onclick={() => {
								search = '';
								asinOnly = false;
							}}
						>
							Clear filter
						</button>
						{#if !showCompleted && entries.some((e) => e.completed === true)}
							<button
								type="button"
								class="ml-1 text-[var(--text-secondary)] hover:text-[var(--text)] hover:underline"
								onclick={() => (showCompleted = true)}
							>
								Show completed
							</button>
						{/if}
					</div>
				{:else if !showCompleted && entries.some((e) => e.completed === true)}
					<!-- All entries hidden by the completed filter -->
					<div class="px-4 py-6 text-center text-sm text-[var(--text-muted)]">
						All entries here are completed.
						<button
							type="button"
							class="ml-1 text-[var(--text-secondary)] hover:text-[var(--text)] hover:underline"
							onclick={() => (showCompleted = true)}
						>
							Show completed
						</button>
					</div>
				{:else}
					<div class="px-4 py-6 text-center text-sm text-[var(--text-muted)]">No entries.</div>
				{/if}
			{/each}
		</div>
	{/if}

	<!-- Footer: selection count + dispatch action -->
	{#if entries.length > 0}
		<div class="border-t border-[var(--border)] bg-[var(--surface)] px-4 py-3">
			<div class="flex flex-col-reverse items-center justify-end gap-3 sm:flex-row">
				<p class="text-sm text-[var(--text-muted)]">
					<span class="font-mono text-[var(--text-secondary)]">{selectedCount}</span>
					<span class="ml-1">{selectedCount === 1 ? 'item selected' : 'items selected'} for match</span>
				</p>
				<Button
					variant="primary"
					disabled={selectedCount === 0 || creating}
					loading={creating}
					onclick={start}
				>
					{creating
						? importElapsedLabel !== ''
							? `Importing… ${importElapsedLabel}`
							: 'Importing…'
						: 'Import and match'}
				</Button>
			</div>
		</div>
	{/if}
</div>
{/if}

{#if asinCheckOpen}
	<AsinCheckDialog
		bind:open={asinCheckOpen}
		phase={checkPhase}
		rows={checkResult?.rows ?? checkRows}
		summary={checkResult?.summary ?? { total: checkRows.length, checked: 0, pending: checkRows.length, exists: 0, missing: 0, failed: 0, skipped: checkRows.filter(r => r.state === 'skipped').length }}
		importableCount={importableCount}
		importing={checkImporting}
		importingCount={checkImportSubmittedCount}
		importElapsedLabel={checkImportElapsedLabel}
		error={checkError}
		lastDelayMs={checkLastDelay}
		onconfirm={runAsinCheck}
		oncancel={cancelAsinCheck}
		onimport={importExistingAsins}
		onclose={closeAsinCheck}
	/>
{/if}

<style>
	/* Neutral monospace chip: ASIN is source evidence, not AudiobookDB
	   provenance, so it never takes the magenta AbDB mark. */
	.import-asin-badge {
		display: inline-block;
		max-width: 100%;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		font-family: var(--font-mono, ui-monospace, monospace);
		font-size: 0.72rem;
		padding: 0.125rem 0.375rem;
		border: 1px solid var(--border);
		border-radius: 0.125rem;
		background: var(--surface);
		color: var(--text-secondary);
	}

	/* The in-queue state: a quiet sentence-case word beside the name,
	   never a chip or a second column. The check glyph and the word carry
	   the state together; the muted ink keeps it below the row's own
	   primary text. */
	.import-queue-state {
		color: var(--text-muted);
		font-size: 12px;
		font-weight: 500;
	}

	@media (max-width: 639px) {
		.import-column-header {
			display: none;
		}

		.import-evidence-cell {
			display: none;
		}

		.import-entry {
			display: grid;
			grid-template-columns: 1.5rem minmax(0, 1fr) auto;
			column-gap: 0.75rem;
			row-gap: 0.125rem;
			padding-block: 0.375rem;
		}

		.import-entry > input {
			grid-column: 1;
			grid-row: 1 / 3;
		}

		.import-entry__name {
			grid-column: 2 / -1;
			grid-row: 1;
			min-height: 2.75rem;
		}

		.import-entry__date {
			grid-column: 2;
			grid-row: 2;
			width: auto;
			text-align: left;
		}

		.import-entry__size {
			grid-column: 3;
			grid-row: 2;
			width: auto;
		}
	}
</style>
