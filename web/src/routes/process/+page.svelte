<script lang="ts">
	import type { ComponentProps } from 'svelte';
	import { get, post, put, del, streamEvents } from '#lib/api.js';
	import UpgradeReviewModal from './UpgradeReviewModal.svelte';
	import type { BatchAggregate, BookWithPeople, BooksListResponse, ProcessingResponse, ProcessingJob, JobsListResponse, OutputProfile, OutputProfilesResponse } from '#lib/types.js';
	import { Button, Alert, ErrorDetail, Skeleton, EmptyState, StatusBadge, CoverArt, OutputProfileSelector, JobActionLabel, RemoveBooksDialog } from '#lib/components/index.js';
	import { delayedLoad, type DelayedLoadState } from '#lib/delayedLoad.svelte.js';
	import { cleanAdbError, toCleanedError, type CleanedAdbError } from '#lib/adbError.js';
	import { formatJobTime, formatElapsed, elapsedLabel } from '#lib/datetime.js';
	import { createJobLogTracker, type JobLogTracker } from '#lib/jobDestination.js';
	import { mergeOutputEvent } from '#lib/jobOutput.js';
	import { liveNow } from '#lib/liveNow.svelte.js';
	import { summarizeLegacyRun, summarizeRun, type BatchSummary, type LegacyJob } from '#lib/jobBatch.js';
	import { recordQueuedJobs, runQueuedThisSession } from '#lib/queueSession.js';
	import { CheckCircle, Clock, ArrowRight, FileText, X, Undo2, Trash } from '@lucide/svelte';

	type UpgradeReviewModel = NonNullable<ComponentProps<typeof UpgradeReviewModal>['review']>;
	type UpgradeReviewDecision = NonNullable<ComponentProps<typeof UpgradeReviewModal>['decisions']>[number];
	type QueuePayload = { book_ids: number[]; src_dirs: string[]; output_profile_id?: number };
	type QueueResponse = ProcessingResponse & { upgrade_review?: UpgradeReviewModel };

	interface JobItem {
		id: string;
		bookId: number | null;
		bookTitle?: string;
		status: string;
		action: string | null;
		/** Import audit detail, and reprocess provenance for merge jobs. */
		detail: string | null;
		output: string;
		error: string | null;
		startedAt: string | null;
		completedAt: string | null;
		createdAt: string | null;
		/** Explicit FIFO position; SQLite's second-precision timestamps can tie. */
		queueOrder: number;
		/** The queue request that created the job; the banner groups runs by it. */
		batchId: string | null;
		/** Local cancellation in flight: badge is optimistic until the backend terminal state lands. */
		cancelRequested: boolean;
		/** Final .m4b reported by the API once the job finishes. */
		outputFile: string | null;
		/** Buffer-end offset of the log this item holds; null until the first
		 *  offset-carrying SSE event. Suffix events APPEND; a full snapshot
		 *  (initial/reconnect/poll) replaces and resets it. */
		outputOffset: number | null;
		/** Book art and author line for the active card; hydrated from the book record. */
		coverUrl?: string;
		authorNames?: string;
		/** Queue-time output destination snapshot (profiled batches only). */
		outputDir?: string;
		outputScheme?: string;
	}

	/** How many history rows Recent activity renders and hydrates by
	 *  default: the banner's run's rows always render (the Review-failures
	 *  action scrolls to one of them), the rest stay hidden behind
	 *  "Show N older". The banner reads the server's bounded batch
	 *  aggregate (counts plus row ids, not rows), and the batch's full
	 *  rows arrive on demand in bounded pages, so the bound does not
	 *  change what the banner summarizes and a hidden history row costs
	 *  no book fetch. */
	const HISTORY_RENDER_LIMIT = 20;
	/** Page size for the on-demand batch-row fetch: 16 rows in flight,
	 *  the same bound the books page uses for its book fan-out. */
	const BATCH_PAGE_SIZE = 16;
	let books: BookWithPeople[] = $state([]);
	let selectedIds = $state<Set<number>>(new Set());
	let profiles = $state<OutputProfile[]>([]);
	let profilesError = $state<string | null>(null);
	// null = "Global settings"; set only when the user picks a saved profile.
	let selectedProfileId = $state<number | null>(null);
	let upgradeReviewOpen = $state(false);
	let upgradeReview = $state<UpgradeReviewModel | null>(null);
	let upgradeReviewDecisions = $state<UpgradeReviewDecision[]>([]);
	let upgradeReviewRequest = $state<{ payload: QueuePayload; selected: BookWithPeople[] } | null>(null);
	let upgradeReviewError = $state<string | null>(null);
	const upgradeReviewUnreviewedCount = $derived.by(() => {
		if (!upgradeReview) return 0;
		const reviewedBookIds = new Set(upgradeReview.books.map((book) => book.book_id));
		return upgradeReview.queueable_book_ids.filter((bookId) => !reviewedBookIds.has(bookId)).length;
	});
	let selectAllControl = $state<HTMLInputElement>();

	// Per-row actions on the ready list. "Unqueue" bounces a book back to
	// the previous stage (pending → it needs a metadata match again);
	// "Remove…" opens the confirmation dialog that deletes the record
	// (files on disk stay untouched; the book must be re-imported to
	// return). A ready book never has an active job — the active set is
	// derived out of matchedBooks — so the server's active-job guard
	// cannot refuse either action; a refusal would surface as the error
	// alert below.
	let unqueueingId = $state<number | null>(null);
	// Monotonic generation over the book list: every local `books` mutation
	// (delete/unqueue) and every loadBooks() call bumps it. A loadBooks()
	// response carries the generation it was dispatched with and is applied
	// only if it is still the latest — a background refresh whose GET was
	// captured BEFORE a local delete/unqueue mutation must not overwrite the
	// list with its pre-delete snapshot (the removed/unqueued book would
	// reappear).
	let booksGen = 0;
	let rowActionError = $state<CleanedAdbError | null>(null);
	// Which operation produced rowActionError, so the alert's Retry re-runs
	// the real handler instead of merely dismissing (as Books does).
	let rowErrorAction = $state<'unqueue' | 'bulk-unqueue' | 'remove'>('unqueue');
	// The books the failed operation still has to act on (the removal
	// survivors), captured when the error is set.
	let rowErrorTargets = $state<BookWithPeople[]>([]);
	let removeDialogOpen = $state(false);
	let removeList = $state<BookWithPeople[]>([]);
	let removing = $state(false);
	// Bulk actions over the selected ready books: the bar appears when at
	// least one book is checked. "Unqueue selected" sends every selected
	// book back a stage; "Remove selected…" opens the confirm dialog for
	// the selected set. Both reuse the per-row paths.
	let bulkUnqueueing = $state(false);
	let bulkProgress = $state(0);
	let bulkTotal = $state(0);
	const dl: DelayedLoadState = delayedLoad({ delay: 200 });
	let loading = $state(true);
	let starting = $state(false);
	let jobs = $state<JobItem[]>([]);
	// The /jobs response's bounded latest-batch aggregate (counts + row
	// ids): the banner's source of truth. Written by load() and by
	// refreshBatchAggregate (a batch's last row going terminal), cleared
	// when a new batch starts. The batch's full rows are NOT in the
	// response; loadBatchRows fetches them on demand, bounded.
	let batchAggregate = $state<BatchAggregate | null>(null);
	// Bumped on every load: an in-flight batch fetch outlived by a reload
	// drops its rows instead of appending them to the fresh list.
	let batchLoadToken = 0;
	// A paged batch fetch failed: the rows past the failed page are
	// missing from the list (the banner still counts them from the
	// aggregate), so the batch area offers a retry for them.
	let batchLoadError = $state(false);
	// A paged batch fetch is in flight: the batch area's Retry button is
	// disabled while one runs, so two clicks can never start two paged
	// loops that both append the same fetched rows.
	let batchLoading = $state(false);
	// Plain (not $state) reentrancy guard: loadBatchRows reads `jobs` (for
	// its known-ids set) before its first await, so the "Show all" effect
	// tracks `jobs` and would re-fire on every page append, spawning a
	// cascading fetch loop. The guard is plain so toggling it does not
	// re-run the effect; the in-flight loop runs to completion on its own.
	let batchLoadInFlight = false;
	// The token whose batch load last completed (plain: not a dependency,
	// so setting it does not re-fire the effect). The effect starts a load
	// only for a token not yet loaded, so a success that clears
	// batchLoadError does not re-fire the effect into a redundant loop.
	let batchLoadedToken = -1;
	let queueSequence = 0;
	let cancelling = $state<Set<string>>(new Set());
	const cleanupMap = $state(new Map<string, () => void>());
	const pollTimers = $state(new Map<string, number>());
	const retryTimers = $state(new Map<string, number>());
	// Per-job cache over the streaming log: stage/destination re-scan only the
	// lines a new suffix event added, so a long conversion doesn't re-split the
	// whole accumulated log on every line. Rebuilt on reload.
	const logTrackers = new Map<string, JobLogTracker>();

	/** The job's log tracker, seeded from the current item on first use. */
	function trackerFor(item: JobItem): JobLogTracker {
		let tracker = logTrackers.get(item.id);
		if (!tracker) {
			tracker = createJobLogTracker(item.id, item.output);
			logTrackers.set(item.id, tracker);
		}
		return tracker;
	}

	$effect(() => {
		load();
		return () => {
			cleanupMap.forEach((fn) => fn());
			pollTimers.forEach((timer) => clearInterval(timer));
			retryTimers.forEach((timer) => clearTimeout(timer));
		};
	});

	async function load() {
		loading = true;
		await dl.run(async () => {
			const [matched, pending, jobsResp] = await Promise.all([
				get<BooksListResponse>('/books?status=matched&limit=100'),
				get<BooksListResponse>('/books?status=pending&limit=100'),
				// The response carries recent history, the active set, and a
				// bounded aggregate of the latest batch (counts + row ids):
				// the banner stays whole for a batch of any size without the
				// batch's full rows (output logs) riding along on each call.
				// The batch rows themselves come from loadBatchRows, on demand.
				get<JobsListResponse>('/jobs?limit=100'),
			]);
			books = [...(matched.books || []), ...(pending.books || [])];
			batchLoadToken++;
			batchLoadError = false;
			batchLoading = false;
			showAllHistory = false;
			restoreJobs(jobsResp.jobs);
			batchAggregate = jobsResp.batch ?? null;
			// The batch's full rows (output logs) are paged in only when
			// "Show all" lifts the render bound (the effect below) — the
			// initial load keeps the aggregate for counts and defers the
			// per-row log fetches. The Review-failures action fetches its
			// single target row separately (fetchJobRow). Run the fetch
			// NOW only when there are no past jobs at all (the disclosure
			// and its "Show all" are absent, so nothing else can page the
			// tail in) AND the aggregate counts rows the recent window
			// does not carry (the API caps the row list, so a big batch's
			// tail rows are unreachable otherwise) — a failure still
			// surfaces its retry control. With past jobs, "Show all"
			// reaches the tail, so the fetch stays deferred (F-30).
			if (pastJobs.length === 0 && missingBatchRows > 0) {
				void loadBatchRows(batchAggregate, batchLoadToken);
			}
		});
		loading = false;
		// Independent of the queue load: a profile-list failure must not
		// fail the page; the selector simply offers Global settings only.
		void loadProfiles();
	}

	async function loadProfiles() {
		try {
			const res = await get<OutputProfilesResponse>('/output-profiles');
			profiles = res.profiles || [];
			profilesError = null;
		} catch {
			profilesError = 'Saved profiles unavailable — queuing uses global settings.';
		}
	}

	async function loadBooks() {
		// The generation this response was dispatched with: a local
		// mutation (delete/unqueue) or a newer refresh has since bumped it,
		// so this (older) snapshot must not overwrite the current list.
		const gen = ++booksGen;
		try {
			const [matched, pending] = await Promise.all([
				get<BooksListResponse>('/books?status=matched&limit=100'),
				get<BooksListResponse>('/books?status=pending&limit=100'),
			]);
			if (gen !== booksGen) return;
			books = [...(matched.books || []), ...(pending.books || [])];
		} catch {
			// Keep the current job view when the book-list refresh is unavailable.
		}
	}

	function authorLabel(book: BookWithPeople): string {
		return book.authors.map((author) => author.name).join(', ');
	}

	function applyJobBook(item: JobItem, book: BookWithPeople) {
		item.bookTitle = book.title;
		item.coverUrl = book.cover_image_url;
		item.authorNames = authorLabel(book);
	}

	// Per-load book fan-out: one in-flight request per book id, shared by
	// the job-list hydrator and the on-demand batch-row fetch. Cleared on
	// every load, so a re-load re-hydrates (a book may have changed since).
	const bookRequests = new Map<number, Promise<BookWithPeople>>();
	function hydrateBook(item: JobItem) {
		if (item.bookId === null) return;
		let request = bookRequests.get(item.bookId);
		if (!request) {
			request = get<BookWithPeople>(`/books/${item.bookId}`);
			bookRequests.set(item.bookId, request);
		}
		void request
			.then((book) => applyJobBook(item, book))
			.catch(() => {
				// Deleted or temporarily unavailable books retain the ID fallback.
			});
	}

	function restoreJobs(jobList: ProcessingJob[]) {
		cleanupMap.forEach((fn) => fn());
		pollTimers.forEach((timer) => clearInterval(timer));
		retryTimers.forEach((timer) => clearTimeout(timer));
		cleanupMap.clear();
		pollTimers.clear();
		retryTimers.clear();
		bookRequests.clear();
		// The REST log has no SSE offset; trackers are rebuilt lazily per job.
		logTrackers.clear();

		const items: JobItem[] = [];
		// Use the API's durable enqueue order; fall back to API position for
		// legacy rows so tied second-level timestamps cannot reverse a batch.
		queueSequence = Math.max(0, ...jobList.map((j) => j.queue_order ?? 0), jobList.length);
		for (const [index, j] of jobList.entries()) {
			const known = j.book_id !== null ? books.find((book) => book.id === j.book_id) : undefined;
			const item = $state<JobItem>({
				id: j.id,
				bookId: j.book_id,
				bookTitle: known?.title,
				coverUrl: known?.cover_image_url,
				authorNames: known ? authorLabel(known) : undefined,
				status: j.status,
				action: j.action ?? null,
				detail: j.detail ?? null,
				output: j.output || '',
				outputOffset: null,
				outputFile: j.output_file ?? null,
				error: j.error || null,
				startedAt: j.started_at,
				completedAt: j.completed_at,
				createdAt: j.created_at ?? null,
				queueOrder: j.queue_order ?? (jobList.length - index),
				batchId: j.batch_id ?? null,
				cancelRequested: false,
				outputDir: j.output_dir,
				outputScheme: j.output_scheme,
			});
			items.push(item);
			if (isActiveJob(item)) connectSSE(item);
		}
		// Active jobs need the book's cover and author even though the
		// book has already left the matched/pending lists. Past rows do
		// NOT hydrate here: the banner reads the batch aggregate (not
		// rows), and the rows the bounded view renders hydrate via
		// hydrateRenderedHistory (the render cap) and loadBatchRows (the
		// batch's own rows, paged in) — so a large batch never fans out a
		// book fetch per row at load.
		for (const item of items) {
			if (!isActiveJob(item)) continue;
			const known = item.bookId !== null ? books.find((book) => book.id === item.bookId) : undefined;
			if (!known) hydrateBook(item);
		}
		jobs = items;
	}

	/** Hydrate the rows the bounded view renders (the render cap plus the
	 *  banner's run), so "Show all" and Review-failures never land on a
	 *  Book #<id> fallback. Bounded: the view renders at most the render
	 *  cap plus the always-visible run, so a large batch's unrendered rows
	 *  never fan out a book fetch per row at load. The effect re-runs when
	 *  loadBatchRows appends a page (jobs changes) and when "Show all"
	 *  lifts the bound, so every row the view shows gets its book here. */
	function hydrateRenderedHistory() {
		for (const item of renderedHistory) {
			const known = item.bookId !== null ? books.find((book) => book.id === item.bookId) : undefined;
			if (!known) hydrateBook(item);
		}
	}

	/** Fetch the latest batch's full rows on demand, bounded: the /jobs
	 *  response carries the batch's aggregate (counts + row ids), not its
	 *  rows, so the page pages them in here — BATCH_PAGE_SIZE at a time,
	 *  Hydration is the render effect's job (it re-runs
	 *  when the append lands), so a large batch's unrendered rows never
	 *  fan out a book fetch per row at load. A fetch failure marks the
	 *  load as incomplete (the batch area offers a retry); the missing
	 *  rows stay out of the list until the retry or the next load. */
	async function loadBatchRows(agg: BatchAggregate | null, token: number) {
		if (!agg || agg.job_ids.length === 0) return;
		batchLoading = true;
		batchLoadInFlight = true;
		try {
			const knownIds = new Set(jobs.map((job) => job.id));
			for (let offset = 0; offset < agg.total; offset += BATCH_PAGE_SIZE) {
				const count = Math.min(BATCH_PAGE_SIZE, agg.total - offset);
				let resp: JobsListResponse;
				try {
					resp = await get<JobsListResponse>(
						`/jobs?batch_id=${encodeURIComponent(agg.batch_id)}&limit=${count}&offset=${offset}`
					);
				} catch {
					// A reload outlived this fetch: the fresh load owns the
					// batch rows, so no stale error flag.
					if (token !== batchLoadToken) return;
					batchLoadError = true;
					batchLoading = false;
					return;
				}
				if (token !== batchLoadToken) return; // A reload outlived this fetch.
				const fresh = resp.jobs.filter((job) => !knownIds.has(job.id));
				if (fresh.length === 0) continue;
				// Newest first: the appended rows are older than the recent
				// window, and "Show all" must reveal them in queue order.
				jobs = [...jobs, ...fresh.map(jobToItem)].sort((a, b) => b.queueOrder - a.queueOrder);
				for (const job of fresh) knownIds.add(job.id);
			}
			// A stale loop outlived by a reload must not clear the flags a
			// newer load already set. Marking the token loaded stops the
			// effect from re-firing into a redundant loop once the success
			// clears batchLoadError.
			if (token === batchLoadToken) {
				batchLoadError = false;
				batchLoading = false;
				batchLoadedToken = token;
			}
		} finally {
			batchLoadInFlight = false;
		}
	}

	/** Retry the paged batch fetch after a failure: the missing rows are
	 *  re-fetched from offset 0 (the known-ids filter drops what the
	 *  list already holds). Bumping the token invalidates any stale
	 *  in-flight attempt, so a second click can never run two paged
	 *  loops over the same token (the button's disabled state is the
	 *  first guard; this is the second). */
	function retryBatchLoad() {
		batchLoadToken++;
		void loadBatchRows(batchAggregate, batchLoadToken);
	}

	/** A fetched batch row to its card shape: a state proxy (like
	 *  restoreJobs' and start's items), so the async book hydration that
	 *  lands after the push still re-renders. The book's title/cover come
	 *  from the list when present; hydrateBook fills the rest. */
	function jobToItem(j: ProcessingJob): JobItem {
		const known = j.book_id !== null ? books.find((book) => book.id === j.book_id) : undefined;
		const item = $state<JobItem>({
			id: j.id,
			bookId: j.book_id,
			bookTitle: known?.title,
			coverUrl: known?.cover_image_url,
			authorNames: known ? authorLabel(known) : undefined,
			status: j.status,
			action: j.action ?? null,
			detail: j.detail ?? null,
			output: j.output || '',
			outputOffset: null,
			outputFile: j.output_file ?? null,
			error: j.error || null,
			startedAt: j.started_at,
			completedAt: j.completed_at,
			createdAt: j.created_at ?? null,
			queueOrder: j.queue_order ?? 0,
			batchId: j.batch_id ?? null,
			cancelRequested: false,
			outputDir: j.output_dir,
			outputScheme: j.output_scheme,
		});
		return item;
	}

	// Heartbeats ("alive") and unknown payloads must not clobber the job
	// status; only real lifecycle values are whitelisted.
	const JOB_STATUSES = new Set(['queued', 'running', 'done', 'error', 'cancelled']);
	const TERMINAL_STATUSES = new Set(['done', 'error', 'cancelled']);

	function clearRetry(id: string) {
		const timer = retryTimers.get(id);
		if (timer) clearTimeout(timer);
		retryTimers.delete(id);
	}

	/** Re-open the live stream after a transient failure. Polling keeps the
	 *  canonical job state current in the meantime, but only the SSE snapshot
	 *  restores the in-memory log; retrying is what keeps the log live. */
	function scheduleReconnect(item: JobItem, attempt: number) {
		clearRetry(item.id);
		const delay = Math.min(1000 * 2 ** Math.min(attempt, 3), 10000);
		retryTimers.set(
			item.id,
			window.setTimeout(() => {
				retryTimers.delete(item.id);
				if (!isActiveJob(item) || TERMINAL_STATUSES.has(item.status)) return;
				connectSSE(item, attempt + 1);
			}, delay)
		);
	}

	function connectSSE(item: JobItem, attempt = 0) {
		clearRetry(item.id);
		// Each connection's first offset event is the server's FULL log
		// snapshot: dropping the previous connection's cursor hands the
		// replace branch the re-sync, so a reconnect never appends the
		// snapshot onto the old log nor misses the suffixes after it.
		item.outputOffset = null;
		const stop = streamEvents(
			`/api/jobs/${item.id}/stream`,
			(raw) => {
				try {
					const parsed = JSON.parse(raw);
					if (parsed.status && JOB_STATUSES.has(String(parsed.status).toLowerCase())) {
						const next = String(parsed.status).toLowerCase();
						if (next !== item.status) {
							item.status = next;
							// SSE events carry no clock fields; pull the canonical timestamps.
							void pollJob(item);
						}
					}
					// Output events are offset-carried (snapshot vs. suffix
					// vs. replay); the tracker mirrors whichever merge won.
					const merged = mergeOutputEvent(
						{ output: item.output, offset: item.outputOffset },
						parsed
					);
					if (merged.action === 'replace') {
						item.output = merged.output;
						item.outputOffset = merged.offset;
						trackerFor(item).replace(item.output);
					} else if (merged.action === 'append') {
						item.output = merged.output;
						item.outputOffset = merged.offset;
						trackerFor(item).append(parsed.output);
					}
					if (parsed.message && !parsed.output && !item.output) {
						item.output += parsed.message + '\n';
						trackerFor(item).append(parsed.message + '\n');
					}
					if (parsed.error) item.error = parsed.error;
					if (TERMINAL_STATUSES.has(item.status)) {
						clearRetry(item.id);
						stop();
						cleanupMap.delete(item.id);
						// The SSE payload carries no clock fields and a running cancel
						// persists its terminal row from the worker; keep polling until
						// the canonical job row (with completed_at) arrives.
						startPolling(item);
						void pollJob(item);
					}
				} catch {
					item.output += raw + '\n';
					trackerFor(item).append(raw + '\n');
				}
			},
			() => {
				stop();
				cleanupMap.delete(item.id);
				void pollJob(item);
				if (TERMINAL_STATUSES.has(item.status) || !isActiveJob(item)) {
					clearRetry(item.id);
					startPolling(item);
					return;
				}
				startPolling(item);
				scheduleReconnect(item, attempt);
			}
		);
		cleanupMap.set(item.id, stop);
	}

	function startPolling(item: JobItem) {
		stopPolling(item.id);
		pollTimers.set(item.id, window.setInterval(() => pollJob(item), 3000));
	}

	async function pollJob(item: JobItem) {
		try {
			const job = await get<ProcessingJob>(`/jobs/${item.id}`);
			const backendTerminal = TERMINAL_STATUSES.has(job.status.toLowerCase());
			// A cancel request made here keeps the optimistic 'cancelled' badge
			// until the backend row itself is terminal; otherwise the badge would
			// flip back to 'running' while the worker reaps the killed process.
			if (!(item.cancelRequested && !backendTerminal)) {
				if (job.status !== item.status || job.error !== item.error || (job.output && job.output !== item.output)) {
					item.status = job.status;
					item.error = job.error;
					if (job.output) {
						// The REST log is a full snapshot: replace, and the
						// next offset event (initial SSE payload) re-syncs the
						// cursor against the server buffer.
						item.output = job.output;
						item.outputOffset = null;
						trackerFor(item).replace(item.output);
					}
				}
			}
			item.startedAt = job.started_at;
			item.completedAt = job.completed_at;
			item.createdAt = job.created_at ?? null;
			if (job.queue_order !== undefined) item.queueOrder = job.queue_order;
			item.outputFile = job.output_file ?? null;
			item.outputDir = job.output_dir ?? item.outputDir;
			item.outputScheme = job.output_scheme ?? item.outputScheme;
			if (!backendTerminal) {
				// Still running (e.g. a cancelled process the worker has not reaped
				// yet): keep the poll loop so the terminal row lands eventually.
				return;
			}
			item.cancelRequested = false;
			clearRetry(item.id);
			stopPolling(item.id);
			refreshAfterTerminal(item.id);
		} catch {
			/* The next scheduled poll can restore the live job state. */
		}
	}

	function stopPolling(id: string) {
		const timer = pollTimers.get(id);
		if (timer) clearInterval(timer);
		pollTimers.delete(id);
	}

	async function refreshAfterTerminal(jobId: string) {
		const item = jobs.find((j) => j.id === jobId);
		if (item) {
			clearRetry(jobId);
			const existing = cleanupMap.get(jobId);
			if (existing) {
				existing();
				cleanupMap.delete(jobId);
			}
		}
		// The aggregate is the banner's source of truth, and the last row
		// of the batch to go terminal is the moment its rollup becomes
		// final — that is when the completion banner appears. No
		// full-page load(): that would flash the queue into a loading
		// state on every job completion.
		refreshBatchAggregate();
		await loadBooks();
	}

	/** Re-pull the latest-batch aggregate without reloading the page:
	 *  limit=1 keeps the body a single row — the response's batch field
	 *  is what the banner reads. Called from refreshAfterTerminal once a
	 *  batch's last local row is terminal, so the completion banner
	 *  appears live when the newest run finishes — no full-page load(),
	 *  which would flash the queue into a loading state on every job
	 *  completion.
	 *
	 *  The subject is the NEWEST batch the page holds (highest durable
	 *  queue order; start() queues at the head, so this is the server's
	 *  latest). The rows always name it; the aggregate is only a shortcut
	 *  to skip the refetch when it already reports that batch fully
	 *  terminal. The aggregate being NULL is NOT a skip: a fresh page's
	 *  first batch, or the window right after start() cleared the previous
	 *  run's terminal rollup, both need this fetch to re-announce the
	 *  banner once the new batch's rows land. */
	async function refreshBatchAggregate() {
		let batchId: string | null = null;
		let newestSeq = -1;
		for (const job of jobs) {
			if (job.batchId && job.queueOrder > newestSeq) {
				batchId = job.batchId;
				newestSeq = job.queueOrder;
			}
		}
		if (!batchId) return;
		const batchJobs = jobs.filter((job) => job.batchId === batchId);
		if (batchJobs.length === 0 || batchJobs.some((job) => !TERMINAL_STATUSES.has(job.status.toLowerCase()))) {
			return;
		}
		if (batchAggregate?.batch_id === batchId && batchAggregate.all_terminal) return;
		try {
			const resp = await get<JobsListResponse>('/jobs?limit=1');
			// An older refresh can outlive a newer run: started when batch
			// A finished, it stays in flight while start() queues batch B
			// and clears batchAggregate. Applying A's aggregate then would
			// reinstate A's completion banner while B runs (and a second
			// stale response can overwrite B's terminal aggregate). Apply
			// the response only if the page's newest batch is still the
			// one this refresh was for.
			let currentBatchId: string | null = null;
			let newestSeq = -1;
			for (const job of jobs) {
				if (job.batchId && job.queueOrder > newestSeq) {
					currentBatchId = job.batchId;
					newestSeq = job.queueOrder;
				}
			}
			if (currentBatchId !== batchId) return;
			batchAggregate = resp.batch ?? null;
		} catch {
			// The next terminal event (or a manual reload) re-fetches.
		}
	}

	function toggleBook(id: number) {
		const next = new Set(selectedIds);
		if (next.has(id)) next.delete(id);
		else next.add(id);
		selectedIds = next;
	}

	/** Bounce a ready book back to the previous stage: pending, so it needs
	 *  a metadata match again. The same PUT the record page's Re-match
	 *  action uses; the book leaves the ready list and lands in "Needs a
	 *  metadata match". */
	function unqueueBook(book: BookWithPeople) {
		if (queueBusy) return;
		void runUnqueue([book], false);
	}

	/** Open the removal confirmation for ONE ready book. The dialog lists
	 *  just that book; nothing is deleted until the operator confirms. The
	 *  selected-set path lives in openBulkRemoveDialog(). */
	function openRemoveDialog(book: BookWithPeople) {
		if (queueBusy) return;
		removeList = [book];
		removeDialogOpen = true;
		rowActionError = null;
	}

	/** Delete the confirmed books one at a time. A failed delete keeps that
	 *  book and every book after it in the list, so Retry re-runs exactly
	 *  the survivors. Files on disk are never touched. */
	async function confirmRemove() {
		if (removing || removeList.length === 0 || queueBusy) return;
		removing = true;
		rowActionError = null;
		let failed: CleanedAdbError | null = null;
		let done = 0;
		const deletedIds = new Set<number>();
		try {
			for (const book of removeList) {
				try {
					await del(`/books/${book.id}`);
					done++;
					deletedIds.add(book.id);
				} catch (e) {
					failed = toCleanedError(e);
					// Surface the failure on the active surface: the dialog's
					// inline error and the page alert's Retry both read
					// rowActionError, so assign it here, not just locally.
					rowActionError = failed;
					rowErrorAction = 'remove';
					break;
				}
			}
			for (const id of deletedIds) selectedIds.delete(id);
			// Apply each successful delete to the local list before the
			// refresh: a failed loadBooks() must not leave a deleted book
			// showing as Ready. A successful GET still reconciles. The
			// generation bump invalidates any in-flight loadBooks() snapshot.
			books = books.filter((b) => !deletedIds.has(b.id));
			booksGen++;
			// A partial failure keeps the survivors (the failed book and
			// everything after it) selected and listed for a Retry; a full
			// success closes the dialog.
			if (failed) {
				const failedIndex = removeList.findIndex((b) => deletedIds.has(b.id) === false);
				const survivors = removeList.slice(Math.max(0, failedIndex));
				removeList = survivors;
				rowErrorTargets = survivors;
			} else {
				removeDialogOpen = false;
				removeList = [];
			}
			await loadBooks();
		} finally {
			removing = false;
		}
	}

	/** Send every selected ready book back a stage, one PUT at a time, with
	 *  a live "n of m" count. A failure stops the loop and surfaces the
	 *  error; the books already sent stay sent. */
	function bulkUnqueue() {
		const targets = selectedReadyBooks;
		if (targets.length === 0 || queueBusy) return;
		void runUnqueue(targets, true);
	}

	/** Open the removal confirmation for the selected ready books. */
	function openBulkRemoveDialog() {
		if (selectedReadyBooks.length === 0 || queueBusy) return;
		removeList = [...selectedReadyBooks];
		removeDialogOpen = true;
		rowActionError = null;
	}

	/** Clear the selection (the bar's Clear action). */
	function clearSelection() {
		selectedIds = new Set();
	}

	/** Re-run the operation that produced the current row-action error
	 *  against its captured targets, instead of merely dismissing it (as
	 *  Books' onBulkErrorRetry does). A stale error with no targets left is
	 *  cleared. */
	function retryRowAction() {
		// The retry re-runs a queue mutation, so it must respect the same
		// serialization the other entry points do: a retry must never fire a
		// PUT /books/{id} while a POST /process (or another mutation) is in
		// flight. Guard before clearing the targets so they survive a busy
		// click and the operator can retry once the queue settles.
		if (queueBusy) return;
		const action = rowErrorAction;
		const targets = rowErrorTargets;
		rowActionError = null;
		rowErrorTargets = [];
		if (targets.length === 0) return;
		if (action === 'remove') {
			// Re-open the dialog for the survivors so the operator confirms
			// the retry; the delete loop itself is confirm-gated.
			removeList = targets;
			removeDialogOpen = true;
			return;
		}
		void runUnqueue(targets, action === 'bulk-unqueue');
	}

	/** Send the given books back a stage, one PUT at a time. Shared by the
	 *  per-row and bulk Unqueue actions and the error Retry. A book a
	 *  queued/running job owns (activeBookIds) is skipped without a PUT —
	 *  the server's active-job guard refuses it (409), so it would surface
	 *  as a spurious error. */
	async function runUnqueue(targets: BookWithPeople[], bulk: boolean) {
		const pendingTargets = targets.filter((book) => !activeBookIds.has(book.id));
		if (pendingTargets.length === 0) return;
		if (bulk) {
			if (bulkUnqueueing) return;
			bulkUnqueueing = true;
			bulkProgress = 0;
			bulkTotal = pendingTargets.length;
		} else {
			if (unqueueingId !== null) return;
			unqueueingId = pendingTargets[0].id;
		}
		rowActionError = null;
		try {
			for (const book of pendingTargets) {
				try {
					await put(`/books/${book.id}`, { status: 'pending' });
					selectedIds.delete(book.id);
					// Apply the change to the local list before the refresh
					// (a failed loadBooks() must not leave the book showing
					// as Ready); a successful GET still reconciles. The
					// generation bump invalidates any in-flight loadBooks()
					// snapshot (a background refresh that captured the list
					// before this mutation must not overwrite it).
					books = books.map((b) => (b.id === book.id ? { ...b, status: 'pending' } : b));
					booksGen++;
				} catch (e) {
					rowActionError = toCleanedError(e);
					rowErrorAction = bulk ? 'bulk-unqueue' : 'unqueue';
					// The retry targets the books that still need the mutation
					// (the skipped active-job books are not retried).
					const remaining = pendingTargets.slice(pendingTargets.indexOf(book));
					rowErrorTargets = remaining;
					break;
				}
				if (bulk) bulkProgress++;
			}
			await loadBooks();
		} finally {
			if (bulk) {
				bulkUnqueueing = false;
				bulkProgress = 0;
				bulkTotal = 0;
			} else {
				unqueueingId = null;
			}
		}
	}

	/** One queue-mutation state covers Start, per-row Unqueue, bulk
	 *  Unqueue, and removal, so a second mutation can never race the first
	 *  (the same book must not be PUT to pending and POSTed to /process at
	 *  once). */
	const queueBusy = $derived(
		starting || unqueueingId !== null || bulkUnqueueing || removing
	);

	function openUpgradeReview(
		review: UpgradeReviewModel,
		payload: QueuePayload,
		selected: BookWithPeople[],
		error: string | null = null
	) {
		upgradeReview = review;
		upgradeReviewRequest = { payload, selected };
		upgradeReviewDecisions = review.books.map((book) => ({
			book_id: book.book_id,
			queue: !book.candidates.some((candidate) => candidate.exact_destination),
			retire_candidate_ids: []
		}));
		upgradeReviewError = error;
		upgradeReviewOpen = true;
	}

	function clearUpgradeReview() {
		upgradeReviewOpen = false;
		upgradeReview = null;
		upgradeReviewRequest = null;
		upgradeReviewDecisions = [];
		upgradeReviewError = null;
	}

	$effect(() => {
		if (!upgradeReviewOpen && upgradeReview) clearUpgradeReview();
	});

	async function acceptQueuedJobs(response: ProcessingResponse, selected: BookWithPeople[]) {
		// This session queued these jobs: the completion banner may
		// announce their run after a reload or a navigation away.
		recordQueuedJobs(response.jobs.map((job) => job.id));
		for (const job of response.jobs) {
			const selectedBook = selected.find((book) => book.id === job.book_id);
			const item = $state<JobItem>({
				id: job.id,
				bookId: job.book_id,
				bookTitle: selectedBook?.title,
				coverUrl: selectedBook?.cover_image_url,
				authorNames: selectedBook ? authorLabel(selectedBook) : undefined,
				status: 'queued',
				action: 'merge',
				detail: null,
				output: '',
				outputOffset: null,
				outputFile: null,
				error: null,
				startedAt: null,
				completedAt: null,
				createdAt: null,
				queueOrder: ++queueSequence,
				batchId: response.batch_id ?? null,
				cancelRequested: false,
				outputDir: job.output_dir ?? response.output_dir,
				outputScheme: job.output_scheme ?? response.output_scheme,
			});
			jobs = [item, ...jobs];
			connectSSE(item);
			void pollJob(item);
		}
		// The previous run's terminal aggregate must not keep its
		// "Batch complete" banner up for the new run: the new batch
		// owns the banner, and its own terminal rows will re-fetch
		// the aggregate via refreshAfterTerminal.
		batchAggregate = null;
		selectedIds = new Set();
		selectedProfileId = null; // Batch queued with this choice; back to Global settings.
		await loadBooks();
	}

	async function confirmUpgradeReview(decisions: UpgradeReviewDecision[]) {
		const request = upgradeReviewRequest;
		const review = upgradeReview;
		if (!request || !review || starting) return;
		starting = true;
		upgradeReviewError = null;
		try {
			const response = await post<QueueResponse>('/process', {
				...request.payload,
				upgrade_review_token: review.token,
				upgrade_decisions: decisions,
			});
			if (response.upgrade_review) {
				openUpgradeReview(
					response.upgrade_review,
					request.payload,
					request.selected,
					'Existing media changed during review. Check the updated details before continuing.'
				);
				return;
			}
			// Same cleanup as the immediate queue path: a queued batch
			// supersedes a failed row action (its targets may be inside the
			// batch, and a queued job rejects a re-PUT), so the stale Retry
			// must not point at them.
			rowActionError = null;
			rowErrorTargets = [];
			rowErrorAction = 'unqueue';
			await acceptQueuedJobs(response, request.selected);
			clearUpgradeReview();
		} catch (e) {
			upgradeReviewError = toCleanedError(e).message;
		} finally {
			starting = false;
		}
	}

	async function start() {
		if (selectedReadyCount === 0 || queueBusy) return;
		starting = true;
		dl.setError(null);
		try {
			const selected = matchedBooks.filter((b) => selectedIds.has(b.id));
			const payload: QueuePayload = {
				book_ids: selected.map((b) => b.id),
				src_dirs: selected.map((b) => b.src_path),
			};
			if (selectedProfileId !== null) payload.output_profile_id = selectedProfileId;
			const response = await post<QueueResponse>('/process', payload);
			if (response.upgrade_review) {
				openUpgradeReview(response.upgrade_review, payload, selected);
				return;
			}
			// A queued batch supersedes a failed row action: its targets may
			// be inside the batch (queued jobs reject a re-PUT), so a stale
			// error must not linger with its Retry pointing at them. Clear
			// the row-action state with the selection.
			rowActionError = null;
			rowErrorTargets = [];
			rowErrorAction = 'unqueue';
			await acceptQueuedJobs(response, selected);
		} catch (e) {
			dl.setError(toCleanedError(e));
		} finally {
			starting = false;
		}
	}

	function isActiveJob(job: JobItem): boolean {
		const status = job.status.toLowerCase();
		return status === 'running' || status === 'queued';
	}

	/** Running jobs lead the active section; queued jobs follow in queue order.
	 *  The live card is the reason to look here, so it must not sit below a
	 *  waiting card just because the waiting job was created later. */
	const activeJobs = $derived.by(() => {
		const active = jobs.filter(isActiveJob);
		return active.sort((a, b) => {
			const runningFirst = Number(isRunning(b)) - Number(isRunning(a));
			if (runningFirst !== 0) return runningFirst;
			return a.queueOrder - b.queueOrder;
		});
	});
	/** A queued book has not started yet, so its status is still "matched". It
	 *  already has a card in the active section; offering it for another batch
	 *  would only produce the backend's active-job 409. */
	const activeBookIds = $derived(
		new Set(activeJobs.map((job) => job.bookId).filter((id): id is number => id !== null))
	);
	const matchedBooks = $derived(
		books.filter((book) => book.status === 'matched' && !activeBookIds.has(book.id))
	);
	const selectedReadyCount = $derived(
		matchedBooks.reduce((count, book) => count + Number(selectedIds.has(book.id)), 0)
	);
	/** The selected ready books, in list order: the bulk bar's target set. */
	const selectedReadyBooks = $derived(
		matchedBooks.filter((book) => selectedIds.has(book.id))
	);
	$effect(() => {
		if (selectAllControl) {
			selectAllControl.indeterminate = selectedReadyCount > 0 && selectedReadyCount < matchedBooks.length;
		}
	});
	const pendingBooks = $derived(books.filter((b) => b.status === 'pending'));
	const pastJobs = $derived(jobs.filter((job) => !isActiveJob(job)));
	// The banner tracks the latest merge run so a finished queue has a
	// result to look at, not just Recent activity. It states a result only
	// — while a run is in flight, the live job cards own that state.
	// The subject is the newest run across two shapes: the server's
	// bounded batch aggregate (one queue request, counts + row ids computed
	// in SQL) and a newer UNBATCHED job — a reprocess is its own single-job
	// request, so an older aggregate must not stand in for it. A reprocess
	// row is summarized alone: queue-order adjacency can group another
	// request's row into the same span, and the banner must not announce
	// that row as this run's result. When a newer BATCH row is loaded but
	// its aggregate is not (start() just cleared it for the new run, or the
	// refresh has not landed), there is no settled result yet, so no older
	// reprocess stands in. With no aggregate (pre-batch history, probe
	// degradation) the adjacency walk still covers the rows the page
	// holds, but none of those ids belong to this session, so no stale
	// banner appears.
	const batchSummary = $derived.by(() => {
		const rows = jobs.map((job) => ({
			id: job.id,
			status: job.status,
			action: job.action,
			batchId: job.batchId,
			queueOrder: job.queueOrder,
			startedAt: job.startedAt,
			completedAt: job.completedAt,
			createdAt: job.createdAt,
			cancelRequested: job.cancelRequested,
		}));
		let newestUnbatched: LegacyJob | null = null;
		let newestBatchedOrder = -1;
		for (const job of rows) {
			if (job.action !== 'merge' && job.action != null) continue;
			if (job.batchId == null) {
				if (!newestUnbatched || job.queueOrder > newestUnbatched.queueOrder) newestUnbatched = job;
			} else if (job.queueOrder > newestBatchedOrder) {
				newestBatchedOrder = job.queueOrder;
			}
		}
		// The aggregate can describe a batch whose rows are not in `jobs`
		// (refreshBatchAggregate takes only `resp.batch`, and the API picks
		// the newest batch independently of the row window), so the
		// reprocess must beat BOTH the newest loaded batch row and the
		// server's batch marker.
		if (
			newestUnbatched &&
			newestUnbatched.queueOrder > Math.max(newestBatchedOrder, batchAggregate?.last_seq ?? -1)
		) {
			// A reprocess is one request: summarize its row alone, never the
			// queue-order adjacency group (which can hold another session's
			// run).
			return summarizeLegacyRun([newestUnbatched]);
		}
		if (newestBatchedOrder >= 0) {
			// The newest request batch owns the banner. Its aggregate is the
			// only valid subject: while that aggregate is absent (start()
			// cleared it for the new batch, or the fetch has not landed), no
			// result is settled yet, so an older reprocess must not stand in.
			if (!batchAggregate || batchAggregate.last_seq < newestBatchedOrder) return null;
			return summarizeRun(batchAggregate, rows);
		}
		return summarizeRun(batchAggregate, rows);
	});
	/** Rows of the server's latest BATCH that the list does not carry:
	 *  loadBatchRows pages exactly this aggregate, so the history disclosure
	 *  and the initial fallback fetch must keep counting it even when the
	 *  banner's subject is a newer reprocess. A count of the whole list
	 *  (renderedHistory.length) would include unrelated jobs, so it is not a
	 *  count of the batch's rows. */
	const missingBatchRows = $derived.by(() => {
		if (!batchAggregate) return 0;
		const owned = new Set(batchAggregate.job_ids);
		const loaded = jobs.filter((job) => owned.has(job.id)).length;
		return Math.max(0, batchAggregate.total - loaded);
	});
	/** The history rows Recent activity renders: the newest
	 *  HISTORY_RENDER_LIMIT, plus the banner's run's rows so the
	 *  Review-failures action always has a row to land on. "Show all"
	 *  lifts the bound: the batch's rows are paged in by loadBatchRows,
	 *  so every row the banner counts is reachable from the view. */
	const renderedHistory = $derived.by(() => {
		const past = pastJobs;
		if (showAllHistory || past.length <= HISTORY_RENDER_LIMIT) return past;
		const ids = new Set(past.slice(0, HISTORY_RENDER_LIMIT).map((job) => job.id));
		if (batchSummary) for (const id of batchSummary.jobIds) ids.add(id);
		return past.filter((job) => ids.has(job.id));
	});
	// The hidden count is the SUM of the unrendered history rows and the
	// BATCH's rows the page has not loaded: the two sets are DISJOINT
	// (older non-batch rows vs. the batch's unloaded tail — a batch's
	// loaded rows are always inside the render window, so they never count
	// in the history term), and Math.max undercounts when both are hidden.
	// The batch term comes from batchAggregate, not from the banner's
	// subject: loadBatchRows pages the aggregate, so an older batch's tail
	// must stay reachable even while a newer reprocess owns the banner.
	const hiddenHistoryCount = $derived.by(() => {
		const history = pastJobs.length - renderedHistory.length;
		return history + missingBatchRows;
	});
	// Hydrate the rows the bounded view renders: the render cap for
	// non-batch history, the batch's rows as they page in (loadBatchRows
	// re-runs this via the derived), and "Show all" lifting the bound.
	$effect(() => {
		hydrateRenderedHistory();
	});
	const clock = liveNow(() => activeJobs.length > 0);
	const failedJobs = $derived(pastJobs.filter((job) => job.status === 'error' || job.status === 'failed').length);
	const runningJobs = $derived(jobs.filter((j) => j.status.toLowerCase() === 'running').length);
	const queuedJobs = $derived(jobs.filter((j) => j.status.toLowerCase() === 'queued').length);

	// The banner announces the result of the user's OWN run: the jobs
	// queued from this tab session (queueSession), never a stale terminal
	// batch the server re-ships on every /jobs call. Dismissal is per run
	// and DURABLE: each run's marker lives under its own key, so dismissing
	// an older run in another tab cannot overwrite (and thereby undo) the
	// latest run's dismissal, while a newer batch (new identity) still
	// re-announces itself.
	const BATCH_DISMISSED_PREFIX = 'bragibooks_queue_batch_dismissed:';
	// In-memory dismissal for this view: it also carries a dismissal whose
	// storage write failed (private mode, blocked storage), so the X still
	// closes the banner the user just dismissed.
	let dismissedBatchId = $state<string | null>(null);
	function batchDismissed(id: string): boolean {
		if (dismissedBatchId === id) return true;
		try {
			return localStorage.getItem(BATCH_DISMISSED_PREFIX + id) === '1';
		} catch {
			// Storage unavailable — the view marker above is all we have.
			return false;
		}
	}
	const batchVisible = $derived(
		batchSummary !== null &&
			batchSummary.allTerminal &&
			runQueuedThisSession(batchSummary.jobIds) &&
			!batchDismissed(batchSummary.id)
	);

	function dismissBatch() {
		const id = batchSummary?.id;
		if (!id) return;
		dismissedBatchId = id;
		try {
			localStorage.setItem(BATCH_DISMISSED_PREFIX + id, '1');
		} catch {
			// Storage unavailable — the banner stays dismissed for this view.
		}
	}
	let historyDetails = $state<HTMLDetailsElement>();
	let showAllHistory = $state(false);
	// Defer the batch's full rows (output logs) until "Show all" lifts the
	// render bound: the initial load keeps the aggregate for counts and the
	// rows the recent window already returned; the per-row log fetches only
	// start when the user asks for the full history. The Review-failures
	// action fetches its single target row separately (fetchJobRow). With
	// no past jobs there is no "Show all" to defer for: load() runs the
	// fetch itself in that case (a failure still surfaces its retry).
	$effect(() => {
		if (showAllHistory && batchAggregate && !batchLoadError && !batchLoadInFlight && batchLoadedToken !== batchLoadToken) {
			void loadBatchRows(batchAggregate, batchLoadToken);
		}
	});
	// The first failed row of the latest run: the banner's "Review" action
	// expands Recent activity and lands there.
	const firstFailedJobId = $derived.by(() => {
		if (!batchSummary || batchSummary.failed === 0) return null;
		const ids = new Set(batchSummary.jobIds);
		const job = jobs.find((j) => ids.has(j.id) && (j.status === 'error' || j.status === 'failed'));
		return job?.id ?? null;
	});
	/** The banner's single next step, when the outcome has one: a single
	 *  book points at its record; multi-job failures point at their rows. */
	const batchAction = $derived.by(() => {
		if (!batchVisible || !batchSummary) return null;
		if (batchSummary.jobIds.length === 1) {
			const job = jobs.find((j) => j.id === batchSummary.jobIds[0]);
			if (job?.bookId) return { label: 'View book', href: `/books/${job.bookId}` };
			// The failed row must be in the list before the action can
			// land on it: outside the recent window it is still paged in.
			if (batchSummary.failed > 0 && firstFailedJobId) return { label: 'Review failure', review: true };
			return null;
		}
		if (batchSummary.failed === 0) return null;
		// Same gate: the action scrolls to the first failed row, so a
		// failed row the page has not loaded yet hides the action until
		// the paged batch fetch brings it in.
		if (!firstFailedJobId) return null;
		return {
			label: `Review ${batchSummary.failed} ${batchSummary.failed === 1 ? 'failure' : 'failures'}`,
			review: true,
		};
	});

	/** Fetch one job row by id (the Review-failures action's target), so
	 *  the row renders even while the batch's full rows are deferred. The
	 *  row is appended newest-first; the known-ids guard in loadBatchRows
	 *  drops it later when the full batch pages in. */
	async function fetchJobRow(id: string) {
		try {
			const job = await get<ProcessingJob>(`/jobs/${id}`);
			if (!jobs.some((j) => j.id === id)) {
				jobs = [jobToItem(job), ...jobs].sort((a, b) => b.queueOrder - a.queueOrder);
			}
		} catch {
			// The row stays out; the banner's count is still correct.
		}
	}

	function reviewFailures() {
		if (historyDetails) historyDetails.open = true;
		const id = firstFailedJobId;
		if (!id) return;
		// The row may not be in the deferred batch rows: fetch its single
		// row so the disclosure has a target to land on.
		void fetchJobRow(id);
		// The row renders once the disclosure opens; land on it a frame later.
		// 'smooth' is an animated page move — reduced-motion users get the
		// jump, not the glide.
		const behavior = window.matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth';
		requestAnimationFrame(() => {
			document.querySelector(`[data-job-id="${id}"]`)?.scrollIntoView({ block: 'center', behavior });
		});
	}

	/** Headline for the banner: states the batch and its outcome, in words. */
	function batchLabel(batch: BatchSummary): string {
		const kind = batch.isBatch ? 'Batch' : 'Book';
		if (batch.tone === 'success') {
			if (!batch.isBatch) return 'Book processed';
			const cancelledNote = batch.cancelled > 0 ? `, ${batch.cancelled} cancelled` : '';
			return `Batch complete — ${batch.done} of ${batch.total} processed${cancelledNote}`;
		}
		if (batch.tone === 'error') {
			if (!batch.isBatch) return 'Book failed — nothing processed';
			return `Batch failed — none of the ${batch.total} processed`;
		}
		if (batch.tone === 'warning') {
			return `${kind} ended with ${batch.failed} ${batch.failed === 1 ? 'failure' : 'failures'}`;
		}
		return `${kind} stopped — ${batch.cancelled} ${batch.cancelled === 1 ? 'job was' : 'jobs were'} cancelled`;
	}

	/** Quiet detail line: the parts the headline doesn't name, plus the
	 *  run's wall clock. "took" is a completion claim — interrupted runs
	 *  report how long they ran. */
	function batchDetail(batch: BatchSummary): string {
		const parts: string[] = [];
		if (!batch.isBatch && batch.done > 0) parts.push('M4B merge finished');
		const verb = batch.tone === 'success' ? 'took' : 'ran for';
		if (batch.startedAt && batch.finishedAt) {
			parts.push(`${verb} ${formatElapsed(batch.startedAt, batch.finishedAt, 0)}`);
		}
		return parts.join(' · ');
	}

	function jobStatusLabel(status: string): string {
		switch (status.toLowerCase()) {
			case 'queued': return 'Waiting for a processing slot';
			case 'running': return 'm4b-merge is processing this book';
			case 'done':
			case 'completed': return 'Completed';
			case 'cancelled': return 'Stopped by the operator';
			case 'error':
			case 'failed': return 'Processing failed';
			default: return status;
		}
	}

	function isRunning(job: JobItem): boolean {
		return job.status.toLowerCase() === 'running';
	}

	/** The final path once known: the API's completed output file, or the
	 *  destination m4b-merge itself reported while the run is in flight.
	 *  Empty otherwise, so a failed or finished job never borrows a working
	 *  path from its log. */
	function destinationFor(job: JobItem): string {
		if (job.outputFile) return job.outputFile;
		if (isRunning(job)) {
			// Read job.output so the {@const} derived depends on the log: the
			// tracker's cache makes the return value stale until this read
			// dirties the derivation on every appended suffix.
			void job.output;
			return trackerFor(job).destination();
		}
		return '';
	}

	/** Queue-time profile snapshot, shown as context until the engine reports
	 *  the real path. Never presented as the destination itself. */
	function outputProfileLabel(job: JobItem): string {
		const dir = job.outputDir?.trim() ?? '';
		const scheme = job.outputScheme?.trim() ?? '';
		if (dir && scheme) return `${dir} · ${scheme}`;
		return dir || scheme;
	}

	function activeStageLabel(job: JobItem): string {
		if (job.status.toLowerCase() === 'queued') return 'Waiting for a processing slot';
		// Read job.output so the {@const} derived depends on the log: the
		// tracker's cache makes the return value stale until this read
		// dirties the derivation on every appended suffix.
		void job.output;
		return trackerFor(job).stage() || 'Starting m4b-merge';
	}

	type AutoscrollParams = { text: string; active: boolean };

	/** Keep the live log pinned to its newest line while the job runs, but
	 *  never yank an operator who has scrolled up to read earlier output.
	 *  Pinned is re-armed when they return to the bottom. */
	function autoscroll(node: HTMLElement, params: AutoscrollParams) {
		let lastText = '';
		let pinned = true;
		const onScroll = () => {
			pinned = node.scrollHeight - node.scrollTop - node.clientHeight <= 4;
		};
		const update = (next: AutoscrollParams) => {
			if (!next.active || next.text === lastText) return;
			lastText = next.text;
			if (!pinned) return;
			queueMicrotask(() => {
				node.scrollTop = node.scrollHeight;
			});
		};
		node.addEventListener('scroll', onScroll, { passive: true });
		update(params);
		return {
			update,
			destroy() {
				node.removeEventListener('scroll', onScroll);
			}
		};
	}

	async function cancelJob(job: JobItem) {
		if (cancelling.has(job.id)) return;
		const next = new Set(cancelling);
		next.add(job.id);
		cancelling = next;
		try {
			await post(`/jobs/${job.id}/cancel`, {});
			// Optimistic badge only: the terminal row (and its completed_at) is
			// written by the API for queued jobs and by the worker for running
			// ones, so keep refreshing until that canonical row arrives.
			job.status = 'cancelled';
			job.error = null;
			job.cancelRequested = true;
			clearRetry(job.id);
			const existing = cleanupMap.get(job.id);
			if (existing) {
				existing();
				cleanupMap.delete(job.id);
			}
			jobs = [...jobs];
			await pollJob(job);
			// pollJob clears cancelRequested once the canonical row (with
			// completed_at) is in hand and refreshes the book list itself;
			// until then keep polling for the worker's terminal write.
			if (job.cancelRequested) {
				startPolling(job);
				await loadBooks();
			}
		} catch (e) {
			job.error = e instanceof Error ? e.message : 'Failed to cancel job';
		} finally {
			const done = new Set(cancelling);
			done.delete(job.id);
			cancelling = done;
		}
	}
</script>

<svelte:head><title>Queue — Bragi Books</title></svelte:head>

<div class="queue-page">
	<header class="queue-heading">
		<div><h1>Processing queue</h1><p>Select ready books to process. Review job output and outcomes here.</p></div>
		<p class="queue-live" role="status" aria-live="polite">
			<span><span class:live-dot--running={runningJobs > 0} class="live-dot" aria-hidden="true"></span>{runningJobs} running</span>
			<span>{queuedJobs} queued</span>
			{#if activeJobs.length > 0}<a href="#active-jobs">View jobs <ArrowRight size={14} aria-hidden="true" /></a>{/if}
		</p>
	</header>

	{#if rowActionError}
		<Alert variant="error" onretry={retryRowAction} retryDisabled={queueBusy}>{rowActionError.message}<ErrorDetail raw={rowActionError.raw} needsSettings={rowActionError.needsSettings} /></Alert>
	{/if}
	{#if dl.error}
		<Alert variant="error" onretry={load}>{dl.error.message}<ErrorDetail raw={dl.error.raw} needsSettings={dl.error.needsSettings} /></Alert>
	{/if}

	{#if dl.showSkeleton}
		<div class="queue-loading" aria-label="Loading queue">{#each Array(5) as _}<Skeleton height="4.5rem" />{/each}</div>
	{:else if !loading && (!dl.error || books.length > 0 || jobs.length > 0)}
		{#if batchVisible && batchSummary}
			<div class="queue-banner-wrap">
				<Alert
					variant={batchSummary.tone}
					role={batchSummary.tone === 'error' ? 'alert' : 'status'}
					actions={batchActions}
				>
					{batchLabel(batchSummary)}
					{#if batchDetail(batchSummary)}<p class="batch-detail">{batchDetail(batchSummary)}</p>{/if}
				</Alert>
			</div>
		{/if}
		<div class="queue-columns" class:queue-columns--single={matchedBooks.length === 0 && activeJobs.length > 0}>
			<div class="queue-work">
				{#if matchedBooks.length > 0}
					<section class="ready-list" aria-labelledby="ready-title">
						<div class="section-heading"><div><h2 id="ready-title">Ready to process <span>{matchedBooks.length}</span></h2><p>Metadata matched. Select the books to include in this batch.</p></div></div>
						<div class="selection-toolbar">
							<div class="toolbar-lead">
								<label class="select-all"><input bind:this={selectAllControl} type="checkbox" disabled={queueBusy} checked={matchedBooks.length > 0 && selectedReadyCount === matchedBooks.length} onchange={(event) => {
									const checked = event.currentTarget.checked;
									const next = new Set(selectedIds);
									matchedBooks.forEach((book) => { if (checked) next.add(book.id); else next.delete(book.id); });
									selectedIds = next;
								}} aria-label="Select all matched books" /><span>{selectedReadyCount} selected of {matchedBooks.length}</span></label>
								{#if selectedReadyCount > 0}
									<div class="profile-pick">
										<OutputProfileSelector
											{profiles}
											bind:selectedProfileId
											{profilesError}
											batchCount={selectedReadyCount}
										/>
									</div>
								{/if}
							</div>
							<Button loading={starting} disabled={selectedReadyCount === 0 || queueBusy} onclick={start}>Start processing <ArrowRight size={16} aria-hidden="true" /></Button>
						</div>
						{#if selectedReadyCount > 0}
							<div class="bulk-bar" role="region" aria-label="{selectedReadyCount} selected — bulk actions" aria-live="polite">
								<div class="bulk-bar__actions">
									<Button
										variant="secondary"
										loading={bulkUnqueueing}
										disabled={queueBusy}
										onclick={bulkUnqueue}
									>
										{bulkUnqueueing ? `Unqueuing ${bulkProgress} of ${bulkTotal}…` : 'Unqueue selected'}
									</Button>
									<Button
										variant="danger"
										disabled={queueBusy}
										onclick={openBulkRemoveDialog}
									>
										Remove selected…
									</Button>
									<Button variant="ghost" disabled={queueBusy} onclick={clearSelection}>Clear</Button>
								</div>
							</div>
						{/if}
						<div class="ready-rows">
							{#each matchedBooks as book (book.id)}
								<div class="queue-row" class:queue-row--selected={selectedIds.has(book.id)}>
									<label class="queue-check"><input type="checkbox" disabled={queueBusy} checked={selectedIds.has(book.id)} onchange={() => toggleBook(book.id)} aria-label="Select {book.title} for processing" /></label>
									<CoverArt url={book.cover_image_url} title={book.title} size="sm" />
									<div class="book-identity"><a href="/books/{book.id}">{book.title}</a><p>{book.authors.map((author) => author.name).join(', ') || 'Unknown author'}</p><a class="ready-edit" href="/books/{book.id}#manual-metadata">Edit metadata</a></div>
									<div class="queue-row__actions">
										<Button
											variant="ghost"
											class="row-action"
											loading={unqueueingId === book.id}
											disabled={queueBusy}
											aria-label={unqueueingId === book.id ? `Unqueuing ${book.title}` : `Unqueue ${book.title} — send it back for a metadata match`}
											onclick={() => unqueueBook(book)}
										>
											{#if unqueueingId !== book.id}
												<Undo2 size={14} aria-hidden="true" />
											{/if}
											{unqueueingId === book.id ? 'Unqueuing…' : 'Unqueue'}
										</Button>
										<Button
											variant="ghost"
											class="row-action row-action--danger"
											disabled={queueBusy}
											aria-label={`Remove ${book.title} from the library`}
											onclick={() => openRemoveDialog(book)}
										>
											<Trash size={14} aria-hidden="true" />
											Remove…
										</Button>
									</div>
									<span class="ready-state"><CheckCircle size={14} aria-hidden="true" />Ready</span>
								</div>
							{/each}
						</div>
					</section>
				{:else if activeJobs.length === 0 && !dl.error}
					<div class="queue-empty"><EmptyState title="No books ready to process" description={pendingBooks.length > 0 ? 'Match the remaining sources before processing them.' : 'Import sources and match their metadata to build your next batch.'} actionLabel={pendingBooks.length > 0 ? 'Match metadata' : 'Import sources'} actionHref={pendingBooks.length > 0 ? '/match' : '/import'} /></div>
				{/if}

				{#if pendingBooks.length > 0}
					<details class="pending-list">
						<summary><span>Needs a metadata match <span class="count">{pendingBooks.length}</span></span></summary>
						<div class="pending-intro">
							<p>These sources cannot be processed until their metadata is matched.</p>
							{#if matchedBooks.length > 0 || activeJobs.length > 0 || dl.error}
								<a href="/match">Match metadata <ArrowRight size={14} aria-hidden="true" /></a>
							{/if}
						</div>
						{#each pendingBooks as book (book.id)}
							<div class="pending-row"><CoverArt url={book.cover_image_url} title={book.title} size="sm" /><div class="book-identity"><a href="/books/{book.id}">{book.title}</a><p>{book.authors.map((author) => author.name).join(', ') || 'Unknown author'}</p></div><span class="pending-state">Needs match</span></div>
						{/each}
					</details>
				{/if}
			</div>

			<aside class="queue-activity" id="active-jobs" aria-labelledby="activity-title">
				{#if activeJobs.length > 0}
					<section class="active-jobs"><div class="section-heading"><h2 id="activity-title">Active jobs <span>{activeJobs.length}</span></h2><p>Running and waiting jobs. Live output streams as each starts.</p></div>{#each activeJobs as job (job.id)}{@render JobRecord(job, true)}{/each}</section>
				{:else}
					<section class="queue-idle"><Clock size={21} aria-hidden="true" /><h2 id="activity-title">Nothing processing</h2><p>Ready books stay in the list until you start a batch.</p></section>
				{/if}
				{#if pastJobs.length > 0}
					<details class="job-history" bind:this={historyDetails}><summary><span>Recent activity <span class="count">{pastJobs.length}</span></span>{#if failedJobs > 0}<span class="failure-count">{failedJobs} failed</span>{/if}</summary><p class="history-hint">Recent runs and record changes. Open one for details and any recorded output.</p>{#each renderedHistory as job (job.id)}{@render JobRecord(job, false)}{/each}{#if hiddenHistoryCount > 0}<button type="button" class="history-more" onclick={() => { showAllHistory = true; }}>Show {hiddenHistoryCount} older {hiddenHistoryCount === 1 ? 'run' : 'runs'}</button>{:else if showAllHistory && pastJobs.length > HISTORY_RENDER_LIMIT}<button type="button" class="history-more" onclick={() => { showAllHistory = false; }}>Show fewer</button>{/if}</details>
				{/if}
				{#if batchLoadError && batchAggregate}
					<div class="history-load-error" role="alert">Some batch rows failed to load.<button type="button" class="history-retry" disabled={batchLoading} onclick={retryBatchLoad}>Retry</button></div>
				{/if}
			</aside>
		</div>
	{/if}
</div>

<RemoveBooksDialog
	bind:open={removeDialogOpen}
	books={removeList}
	busy={removing}
	error={removeDialogOpen && rowErrorAction === 'remove' ? rowActionError?.message : null}
	note="To restore a removed book, re-import its source and match its metadata again."
	onconfirm={confirmRemove}
/>

<UpgradeReviewModal
	bind:open={upgradeReviewOpen}
	review={upgradeReview}
	bind:decisions={upgradeReviewDecisions}
	busy={starting}
	error={upgradeReviewError}
	unreviewedCount={upgradeReviewUnreviewedCount}
	onConfirm={confirmUpgradeReview}
	onCancel={clearUpgradeReview}
/>

{#snippet batchActions()}
	{#if batchAction?.review}
		<button type="button" class="batch-action" onclick={reviewFailures}>{batchAction.label} <ArrowRight size={14} aria-hidden="true" /></button>
	{:else if batchAction?.href}
		<a class="batch-action" href={batchAction.href}>View book <ArrowRight size={14} aria-hidden="true" /></a>
	{/if}
	<button type="button" class="batch-action batch-action--icon" aria-label="Dismiss batch result" onclick={dismissBatch}>
		<X size={16} aria-hidden="true" />
	</button>
{/snippet}

{#snippet JobRecord(job: JobItem, active: boolean)}
	{@const destination = destinationFor(job)}
	{@const profile = outputProfileLabel(job)}
	{@const running = isRunning(job)}
	{@const stage = activeStageLabel(job)}
	<article class="job-record" data-job-id={job.id} class:job-record--active={active} aria-busy={active && running}>
		{#if active && running}
			<div class="job-progress" role="progressbar" aria-label="Processing {job.bookTitle || 'book'}" aria-valuetext={stage}><span></span></div>
		{/if}
		<div class="job-record__heading">
			<div class="job-heading__lead">
				{#if active}<CoverArt url={job.coverUrl} title={job.bookTitle} size="sm" />{/if}
				<div class="job-identity">
					{#if job.bookId}<a href="/books/{job.bookId}">{job.bookTitle || `Book #${job.bookId}`}</a>{:else}<strong>Unlinked job</strong>{/if}
					{#if active && job.authorNames}<p class="job-author">{job.authorNames}</p>{/if}
					<code title={job.id}>{job.id.slice(0, 8)}</code>
				</div>
			</div>
			<div class="job-record__state"><StatusBadge status={job.status} /><JobActionLabel action={job.action} /></div>
		</div>
		<div class="job-record__body">
			<div class="job-facts">
				{#if destination}
					<p class="job-destination"><span class="job-label">Destination</span><code>{destination}</code></p>
				{:else if profile}
					<p class="job-destination job-destination--target"><span class="job-label">Output profile</span><code>{profile}</code></p>
				{/if}
				{#if active}
					<p class="job-stage" class:job-stage--queued={!running} role="status" aria-live="polite"><span class="job-stage__dot" aria-hidden="true"></span>{stage}</p>
				{:else}
					<p class="job-description">{jobStatusLabel(job.status)}</p>
				{/if}
				<dl class="job-timestamps">
					{#if job.startedAt}
						<div class="job-timestamp"><dt>Started</dt><dd>{formatJobTime(job.startedAt)}</dd></div>
					{/if}
					{#if job.completedAt}
						<div class="job-timestamp"><dt>Done</dt><dd>{formatJobTime(job.completedAt)}</dd></div>
					{/if}
					{#if job.startedAt || job.createdAt}
						<div class="job-timestamp"><dt>{elapsedLabel(job.startedAt)}</dt><dd>{formatElapsed(job.startedAt ?? job.createdAt, job.completedAt, clock.now)}</dd></div>
					{/if}
					{#if !job.startedAt && !job.completedAt && job.createdAt}
						<div class="job-timestamp"><dt>Created</dt><dd>{formatJobTime(job.createdAt)}</dd></div>
					{/if}
				</dl>
				{#if job.detail}
					<p class="job-detail">{job.detail}</p>
				{/if}
				{#if job.error}
					{@const error = cleanAdbError(job.error)}
					<div class="job-message" class:job-message--error={job.status !== 'cancelled'} role={job.status === 'cancelled' ? 'note' : 'alert'}>{error.message}</div>
					<ErrorDetail raw={job.error} needsSettings={error.needsSettings} />
				{/if}
			</div>
			{#if job.action === 'merge' || job.output}
				<details class="job-output" open={active && running}>
					<summary><FileText size={14} aria-hidden="true" />{active ? 'Live output' : 'Job output'}</summary>
					{#if job.output}
						<!-- The log is a scrollable reading surface; keyboard focus is required to scroll it. -->
						<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
						<pre use:autoscroll={{ text: job.output, active: active && running }} role="log" aria-label="Job {job.id.slice(0, 8)} output" aria-live="off" tabindex="0">{job.output}</pre>
					{:else}
						<p>{active ? 'Waiting for the first line…' : 'No output recorded yet.'}</p>
					{/if}
				</details>
			{/if}
		</div>
		{#if active}
			<div class="job-actions">
				<Button variant="ghost" class="cancel-job" loading={cancelling.has(job.id)} disabled={cancelling.has(job.id)} aria-label={job.bookTitle ? `Cancel job for ${job.bookTitle} (${job.id.slice(0, 8)})` : `Cancel job ${job.id.slice(0, 8)}`} onclick={() => cancelJob(job)}>{cancelling.has(job.id) ? 'Cancelling…' : 'Cancel job'}</Button>
			</div>
		{/if}
	</article>
{/snippet}

<style>
	.queue-page { padding-bottom: 2rem; }
	.queue-heading { display: flex; justify-content: space-between; align-items: center; gap: 1.5rem; margin-bottom: 1.75rem; }
	.queue-heading h1 { margin: 0 0 0.5rem; font-size: 1.75rem; letter-spacing: -0.025em; }
	.queue-heading p { font-size: 0.9375rem; color: var(--text-muted); }
	.queue-live { display: flex; align-items: center; flex-wrap: wrap; gap: 1rem; font-variant-numeric: tabular-nums; white-space: nowrap; }
	.queue-live > span, .queue-live a { display: inline-flex; align-items: center; gap: 0.5rem; }
	.queue-live a { color: var(--workspace-action); min-height: 2.75rem; }
	.live-dot { width: 0.45rem; height: 0.45rem; border-radius: 50%; background: var(--text-muted); }
	.live-dot--running { background: var(--state-amber); }
	.queue-loading { display: grid; gap: 0.75rem; }
	.queue-banner-wrap { margin-top: 0.5rem; }
	.batch-detail { margin: 0.25rem 0 0; font-size: 0.8125rem; color: var(--text-secondary); }
	.batch-action { display: inline-flex; align-items: center; gap: 0.35rem; min-height: 2.75rem; min-width: 2.75rem; padding: 0 0.5rem; border: 0; border-radius: var(--radius-sm); background: transparent; color: var(--workspace-action); font-size: 0.8125rem; font-weight: 600; cursor: pointer; }
	.batch-action:hover { background: var(--surface-hover); }
	.batch-action--icon { justify-content: center; color: var(--text-muted); padding: 0; }
	.batch-action--icon:hover { color: var(--text); }
	.batch-action:focus-visible { outline: 3px solid var(--focus-ring); outline-offset: 2px; }
	.queue-columns { display: grid; grid-template-columns: minmax(0, 1fr) 21rem; align-items: start; gap: 1.5rem; margin-top: 1.5rem; }
	.queue-columns--single { grid-template-columns: minmax(0, 1fr); }
	.queue-columns--single .queue-work:empty { display: none; }
	.queue-work, .queue-activity { min-width: 0; }
	.ready-list, .active-jobs { overflow: hidden; background: var(--bg-panel); border-radius: var(--radius-md); }
	.section-heading { padding: 1.25rem 1.5rem; }
	.section-heading h2 { display: flex; align-items: center; gap: 0.6rem; margin: 0; font-size: 1.0625rem; font-weight: 650; }
	.section-heading h2 span, .count { color: var(--text-muted); font-size: 0.8125rem; font-weight: 500; font-variant-numeric: tabular-nums; }
	.section-heading p { color: var(--text-muted); font-size: 0.8125rem; margin-top: 0.35rem; text-wrap: pretty; }
	.selection-toolbar { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 0.75rem 1rem; padding: 0.75rem 1.5rem; background: var(--surface); border-top: 1px solid var(--border-subtle); border-bottom: 1px solid var(--border-subtle); }
	.bulk-bar { display: flex; align-items: center; justify-content: flex-end; flex-wrap: wrap; gap: 0.75rem 1rem; padding: 0.75rem 1.5rem; background: var(--workspace-selected); border-bottom: 1px solid var(--border-subtle); }
	.bulk-bar__actions { display: flex; align-items: center; flex-wrap: wrap; gap: 0.5rem; }
	.toolbar-lead { display: flex; align-items: center; flex-wrap: nowrap; gap: 0.75rem 1rem; flex: 1 1 24rem; min-width: 0; }
	.select-all { display: flex; align-items: center; gap: 0.75rem; flex: 0 0 auto; min-height: 2.75rem; font-size: 0.8125rem; color: var(--text-secondary); font-variant-numeric: tabular-nums; white-space: nowrap; }
	.profile-pick { flex: 0 1 22rem; min-width: 0; max-width: 22rem; }
	.selection-toolbar :global(.btn) { margin-left: auto; }
	.queue-row { display: grid; grid-template-columns: 2.75rem 3rem minmax(0, 1fr) auto auto; align-items: center; gap: 0.75rem; padding: 0.875rem 1.5rem 0.875rem 0.75rem; border-bottom: 1px solid var(--border-subtle); }
	.queue-row:last-child { border-bottom: 0; }
	.queue-row:hover { background: var(--surface); }
	.queue-row--selected { --text-muted: var(--text-secondary); }
	.queue-row--selected, .queue-row--selected:hover { background: var(--workspace-selected); }
	.queue-row__actions { display: flex; align-items: center; gap: 0.25rem; }
	/* The row actions are shared Button components (ghost variant); only a
	 * compact size override is route-local, applied globally so the
	 * page-scoped class reaches them. */
	:global(.row-action) { min-height: 2.25rem; padding: 0.25rem 0.5rem; font-size: 0.8125rem; }
	:global(.row-action--danger) { color: var(--state-red); }
	:global(.row-action--danger:hover) { background: var(--state-red-bg); color: var(--state-red); }
	.queue-check { display: flex; align-items: center; justify-content: center; min-height: 2.75rem; min-width: 2.75rem; cursor: pointer; }
	.book-identity { min-width: 0; }
	.book-identity a { display: inline-block; color: var(--text); font-size: 0.9375rem; line-height: 1.4; font-weight: 600; overflow-wrap: anywhere; }
	.book-identity p { margin-top: 0.25rem; color: var(--text-muted); font-size: 0.8125rem; overflow-wrap: anywhere; }
	.book-identity .ready-edit { display: inline-block; margin-top: 0.25rem; color: var(--text-muted); font-size: 0.8125rem; font-weight: 400; text-decoration: underline; }
	.ready-state { display: inline-flex; align-items: center; gap: 0.35rem; color: var(--state-green); font-size: 0.75rem; white-space: nowrap; }
	.pending-list { margin-top: 1.25rem; border-top: 1px solid var(--border); }
	.pending-list > summary, .job-history > summary { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; cursor: pointer; padding: 1rem 0; font-size: 0.875rem; font-weight: 600; min-height: 2.75rem; list-style: none; }
	.pending-list > summary::after, .job-history > summary::after { content: ''; width: 0.45rem; height: 0.45rem; border-right: 1.5px solid currentColor; border-bottom: 1.5px solid currentColor; transform: rotate(45deg); margin-right: 0.25rem; flex-shrink: 0; }
	.pending-list[open] > summary::after, .job-history[open] > summary::after { transform: rotate(225deg); }
	.pending-list > summary > span { display: inline-flex; align-items: baseline; gap: 0.6rem; }
	.pending-intro { display: flex; align-items: center; justify-content: space-between; gap: 1rem; padding-bottom: 1rem; }
	.pending-intro p, .history-hint { color: var(--text-muted); font-size: 0.8125rem; line-height: 1.6; }
	.pending-intro a { display: inline-flex; align-items: center; gap: 0.35rem; color: var(--workspace-action); font-size: 0.8125rem; white-space: nowrap; min-height: 2.75rem; }
	.pending-row { display: flex; align-items: center; gap: 0.75rem; padding: 0.75rem 0; border-top: 1px solid var(--border-subtle); }
	.pending-row .book-identity { flex: 1; }
	.pending-state { color: var(--text-muted); font-size: 0.75rem; white-space: nowrap; }
	.queue-activity { scroll-margin-top: 7rem; }
	.queue-idle { padding: 1.5rem; background: var(--surface); border-radius: var(--radius-md); }
	.queue-idle > :global(svg) { color: var(--text-muted); margin-bottom: 0.75rem; }
	.queue-idle h2 { font-size: 1rem; margin-bottom: 0.5rem; }
	.queue-idle p { color: var(--text-muted); font-size: 0.875rem; line-height: 1.6; }
	.job-history { margin-top: 1.25rem; border-top: 1px solid var(--border); }
	.job-history > summary { flex-wrap: wrap; }
	.job-history > summary > span:first-child { display: inline-flex; align-items: baseline; gap: 0.5rem; }
	.failure-count { font-size: 0.75rem; color: var(--state-red); font-weight: 500; margin-left: auto; }
	.history-hint { margin: 0 0 1rem; }
	.history-more { display: block; width: 100%; margin: 0.25rem 0 1rem; padding: 0.5rem 0; border: 1px solid var(--border); border-radius: 0.5rem; background: none; color: var(--text-muted); font-size: 0.8125rem; cursor: pointer; }
	.history-more:hover { color: var(--text); border-color: var(--text-muted); }
	/* Sits below the Recent activity disclosure (or, when the batch is
	 * all active, directly below the active-jobs card): no top margin —
	 * the disclosure's own spacing owns the gap above. */
	.history-load-error { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; margin: 0 0 1rem; padding: 0.5rem 0.75rem; border: 1px solid var(--state-red-border); border-radius: 0.5rem; color: var(--state-red); font-size: 0.8125rem; }
	.history-retry { border: 0; border-radius: var(--radius-sm); background: none; color: var(--workspace-action); font-size: 0.8125rem; font-weight: 600; cursor: pointer; min-height: 2.75rem; }
	.history-retry:hover { text-decoration: underline; }
	.job-record { min-width: 0; padding: 1.25rem 1.5rem; border-top: 1px solid var(--border-subtle); }
	.job-record--active { container-type: inline-size; padding-top: 1rem; }
	.job-history .job-record { padding: 1rem 0; }
	.job-progress { height: 4px; margin: -0.15rem 0 1rem; overflow: hidden; border-radius: 9999px; background: var(--state-amber-border); }
	.job-progress > span { display: block; width: 35%; height: 100%; border-radius: inherit; background: var(--state-amber); animation: job-progress 1.5s linear infinite; }
	@keyframes job-progress { 0% { transform: translateX(-105%); } 100% { transform: translateX(300%); } }
	.job-record__heading { display: flex; justify-content: space-between; align-items: flex-start; flex-wrap: wrap; gap: 0.5rem; }
	.job-heading__lead { display: flex; align-items: center; gap: 0.75rem; min-width: 0; }
	.job-record__state { display: flex; align-items: center; flex-wrap: wrap; gap: 0.5rem; }
	.job-record__body { display: grid; gap: 0.75rem; min-width: 0; margin-top: 0.65rem; }
	.job-facts { display: grid; gap: 0.55rem; min-width: 0; }
	.job-identity { display: grid; gap: 0.35rem; min-width: 0; }
	.job-identity a, .job-identity strong { font-size: 0.875rem; font-weight: 600; overflow-wrap: anywhere; }
	.job-record--active .job-identity a, .job-record--active .job-identity strong { font-size: 0.9375rem; line-height: 1.35; }
	.job-identity code { font-size: 0.75rem; color: var(--text-muted); }
	.job-author { color: var(--text-muted); font-size: 0.8125rem; line-height: 1.4; overflow-wrap: anywhere; }
	.job-destination { display: grid; gap: 0.25rem; min-width: 0; margin: 0; }
	.job-label { color: var(--text-muted); font-size: 0.6875rem; font-weight: 600; letter-spacing: 0.04em; text-transform: uppercase; }
	.job-destination code { color: var(--text-secondary); font-size: 0.75rem; line-height: 1.5; overflow-wrap: anywhere; }
	.job-destination--target code { color: var(--text-muted); }
	.job-stage { display: flex; align-items: center; gap: 0.5rem; margin: 0; color: var(--state-amber); font-size: 0.75rem; font-weight: 600; }
	.job-stage--queued { color: var(--text-muted); }
	.job-stage__dot { width: 0.45rem; height: 0.45rem; flex-shrink: 0; border-radius: 50%; background: currentColor; }
	.job-description { color: var(--text-muted); font-size: 0.75rem; margin: 0; }
	.job-timestamps { display: flex; flex-wrap: wrap; gap: 0.25rem 1rem; margin: 0; font-size: 0.75rem; color: var(--text-secondary); }
	.job-timestamp { display: flex; align-items: baseline; gap: 0.35rem; }
	.job-timestamp dt { font-size: 0.6875rem; font-weight: 600; letter-spacing: 0.04em; text-transform: uppercase; color: var(--text-muted); }
	.job-timestamp dd { margin: 0; font-variant-numeric: tabular-nums; }
	.job-detail { font-size: 0.75rem; color: var(--text-muted); margin: 0; overflow-wrap: anywhere; }
	.job-message { overflow-wrap: anywhere; font-size: 0.8125rem; line-height: 1.55; margin: 0; color: var(--text-secondary); }
	.job-message--error { color: var(--state-red); }
	.job-output { margin-top: 0; }
	.job-output > summary { display: flex; align-items: center; gap: 0.4rem; cursor: pointer; min-height: 2.75rem; font-size: 0.75rem; color: var(--text-secondary); }
	.job-output pre { max-height: 16rem; overflow: auto; border-radius: var(--radius-sm); padding: 0.875rem; background: var(--surface); font-size: 0.75rem; line-height: 1.65; white-space: pre-wrap; overflow-wrap: anywhere; color: var(--text-secondary); }
	.job-output > p { font-size: 0.8125rem; color: var(--text-muted); padding: 0 0 0.75rem; }
	/* Svelte's snippet CSS pruning drops this plain selector; keep the
	 * page-scoped footer layout explicit. */
	:global(.job-actions) { display: flex; justify-content: flex-end; margin-top: 0.5rem; }
	@container (min-width: 44rem) {
		.job-record--active .job-record__body { grid-template-columns: minmax(15rem, 0.82fr) minmax(0, 1.18fr); gap: 1.5rem; align-items: start; margin-top: 0.9rem; }
	}
	@media (prefers-reduced-motion: reduce) {
		.job-progress { display: none; }
	}
	:global(.app-shell--workspace .cancel-job) { color: var(--state-red); margin-top: 0.25rem; }
	@media (max-width: 1050px) { .queue-columns { grid-template-columns: minmax(0, 1fr); } .queue-heading { align-items: flex-start; } .queue-live { justify-content: flex-end; } }
	@media (max-width: 640px) {
		.queue-heading { flex-direction: column; gap: 0.75rem; margin-bottom: 1.25rem; }
		.queue-heading h1 { font-size: 1.5rem; }
		.queue-heading p { font-size: 0.875rem; }
		.queue-live { justify-content: flex-start; font-size: 0.8125rem; }
		.queue-columns { gap: 1.25rem; margin-top: 1.25rem; }
		.section-heading { padding: 1.125rem; }
		.section-heading h2 { font-size: 1rem; }
		.selection-toolbar { padding: 0.75rem 1.125rem; gap: 0.5rem; flex-wrap: wrap; }
		.selection-toolbar :global(.btn) { flex: 1; min-width: 10rem; }
		.bulk-bar { padding: 0.75rem 1.125rem; gap: 0.5rem; }
		.bulk-bar__actions :global(.btn) { flex: 1; min-width: 8rem; }
		.toolbar-lead { flex: 1 1 100%; gap: 0.5rem; flex-wrap: wrap; }
		.select-all { flex: 1; white-space: nowrap; }
		.profile-pick { flex: 1 1 100%; max-width: none; }
		.queue-row { grid-template-columns: 2.75rem 3rem minmax(0, 1fr) auto; padding: 0.875rem 1.125rem 0.875rem 0.25rem; gap: 0.5rem; }
		.queue-row__actions { grid-column: 3 / -1; justify-content: flex-start; }
		.ready-state { grid-column: 3; margin-top: -0.25rem; }
		.pending-intro { align-items: flex-start; flex-direction: column; gap: 0; }
		.job-record--active { padding: 1.125rem; }
		.job-record--active .job-record__heading { align-items: flex-start; }
		.job-output pre { max-height: 12rem; }

		.queue-idle { padding: 1.125rem; }
	}
</style>
