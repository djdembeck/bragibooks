<script lang="ts">
	import type { ComponentProps } from 'svelte';
	import { goto, refreshAll } from '$app/navigation';
	import { get, put, post } from '#lib/api.js';
	import type { PageData } from './$types';
	import type {
		BookWithPeople,
		ProcessingJob,
		JobsListResponse,
		AudiobookDBBook,
		AudiobookDBRelease,
		OutputProfile,
		OutputProfilesResponse,
		ReprocessPreview,
		ReprocessRequest,
		Settings,
		BookMetadataResponse,
		BookMetadataDraft,
		EnginePreviewResponse,
		CoverUploadResponse,
		SnapshotChapter,
	} from '#lib/types.js';
	import { formatRuntime, peopleByRole, normStr, decodeHtmlEntities, AUDIO_FILE_EXTS } from '#lib/types.js';
	import { cleanAdbError, toCleanedError, type CleanedAdbError } from '#lib/adbError.js';
	import { publisherName } from '#lib/publisher.js';
	import { languageLabel } from '#lib/language.js';
	import { catalogReleaseId, isCatalogId } from '#lib/catalogRelease.js';
	import { formatJobTime, formatElapsed, elapsedLabel } from '#lib/datetime.js';
	import { liveNow } from '#lib/liveNow.svelte.js';
	import { recordQueuedJobs } from '#lib/queueSession.js';
	import {
		StatusBadge,
		AbdTag,
		EmptyState,
		Button,
		Alert,
		ErrorDetail,
		Skeleton,
		CoverArt,
		JobActionLabel,
		Modal,
		DirPicker,
		OutputProfileSelector,
		PathFormatBuilder,
	} from '#lib/components/index.js';
	import { parseParts, trimSegment, validateScheme } from '#lib/scheme.js';
	import { ExternalLink, ArrowLeft, CheckCircle, ChevronDown, FolderOpen } from '@lucide/svelte';

	import MetadataEditor from './MetadataEditor.svelte';
	import UpgradeReviewModal from '../../process/UpgradeReviewModal.svelte';

	type UpgradeReviewModel = NonNullable<ComponentProps<typeof UpgradeReviewModal>['review']>;
	type UpgradeReviewDecision = NonNullable<ComponentProps<typeof UpgradeReviewModal>['decisions']>[number];
	/** A queue or reprocess call that finds existing media returns a review instead of jobs. */
	type QueueReviewResponse = {
		jobs: Array<{ id: string; book_id: number }>;
		upgrade_review?: UpgradeReviewModel;
	};

	let { data }: { data: PageData } = $props();

	let book: BookWithPeople | null = $derived(data.book);

	/* The editor's naming preview needs the GLOBAL path format (the queue
	 * destination a bare book inherits), loaded once — a missing value just
	 * states the hint, it never blocks editing. */
	let globalPathFormat = $state<string | null>(null);
	let manualMetadataOpen = $state(false);
	let manualMetadataShell = $state<HTMLDetailsElement>();
	$effect(() => {
		if (window.location.hash !== '#manual-metadata') return;
		manualMetadataOpen = true;
		const shell = manualMetadataShell;
		if (!shell) return;
		// The browser's hash scroll lands on the collapsed panel first. Wait
		// for that pass, then align the opened disclosure under the nav.
		const timer = window.setTimeout(() => shell.scrollIntoView({ block: 'start' }), 120);
		return () => window.clearTimeout(timer);
	});
	$effect(() => {
		if (!book) return;
		get<Settings>('/settings')
			.then((s) => (globalPathFormat = s.output_scheme || null))
			.catch(() => (globalPathFormat = null));
	});

	const authorNames = $derived(book ? book.authors.map((a) => a.name).join(', ') : '');
	const narratorNames = $derived(book ? book.narrators.map((n) => n.name).join(', ') : '');

	const abdBookId = $derived(normStr(book?.audiobookdb_book_id));
	const abdHref = $derived(abdBookId ? `https://audiobookdb.org/books/${abdBookId}` : null);
	const asinStr = $derived(normStr(book?.asin));
	const metadataIncomplete = $derived(
		!!book && book.status === 'done' && (!authorNames || !narratorNames)
	);

	/* ── Recorded activity ───────────────────────────────────────
	 * Newest-first from the queue API, filtered server-side by book_id.
	 * While any job is queued/running the list re-fetches every 8s so
	 * the lock note and history stay live without a manual reload.  */
	let jobs = $state<ProcessingJob[]>([]);
	let jobsError = $state<CleanedAdbError | null>(null);
	// Bumped by the retry button to force the effect below to re-run.
	let jobsReload = $state(0);

	// The preview endpoint is the source of truth for "this book has recorded
	// merge inputs" — a REMATCHED, ERRORED, OR DONE book whose merge already
	// consumed its inputs still reprocesses through the dialog.
	let reprocessLoadToken = 0;
	$effect(() => {
		const id = book?.id;
		if (!id) return;
		reprocessLoadToken++;
		const token = reprocessLoadToken;
		previewSettled = false;
		get<ReprocessPreview>(`/books/${id}/reprocess`)
			.then((prev) => {
				if (reprocessLoadToken === token && book?.id === id) preview = prev;
			})
			.catch((e) => {
				if (reprocessLoadToken === token && book?.id === id) previewError = toCleanedError(e);
			})
			.finally(() => {
				if (reprocessLoadToken === token && book?.id === id) previewSettled = true;
			});
	});

	$effect(() => {
		jobsReload; // dependency — retry re-runs this effect
		const id = book?.id;
		if (!id) return;
		let cancelled = false;
		let t: number | null = null;
		const stop = () => {
			if (t) clearInterval(t);
			t = null;
		};
		const load = async () => {
			try {
				const resp = await get<JobsListResponse>(`/jobs?book_id=${id}&limit=20`);
				if (!cancelled && book?.id === id) {
					jobs = resp.jobs || [];
					jobsError = null;
				}
			} catch (e) {
				// Don't blank the history into a misleading "no jobs yet" —
				// surface the failure instead (polling retries it).
				if (!cancelled && book?.id === id) jobsError = toCleanedError(e);
			}
			// Poll only while this book has an in-flight job; otherwise stop.
			if (!cancelled && book?.id === id) {
				if (inFlightJob && !t) t = window.setInterval(load, 8000);
				else if (!inFlightJob) stop();
			}
		};
		load();
		return stop;
	});

	/* ── Actions ───────────────────────────────────────────────── */
	let actionError = $state<CleanedAdbError | null>(null);
	let confirming: 'reprocess' | 'rematch' | null = $state(null);
	let acting = $state<'reprocess' | 'rematch' | null>(null);
	let cancellingJob = $state(false);

	// File-backed heuristic: a single audio file (by extension) is not a
	// mergeable source directory — re-process it from the Queue instead.
	// Anything else (including an empty path) is treated as a directory;
	// the processor surfaces the real error if that turns out to be wrong.
	const isFileBacked = $derived(Boolean(book) && AUDIO_FILE_EXTS.test(book?.src_path ?? ''));

	// While any job for this book is queued or running, both actions
	// are locked out — the queue owns the book until the job finishes.
	const inFlightJob = $derived(
		book ? jobs.some((j) => j.status === 'queued' || j.status === 'running') : false
	);
	const clock = liveNow(() => inFlightJob);

	function beginAction(action: 'reprocess' | 'rematch') {
		if (acting || inFlightJob || (action === 'reprocess' && isFileBacked)) return;
		actionError = null;
		confirming = action;
	}

	function cancelAction() {
		confirming = null;
	}

	async function doReprocess() {
		if (!book) return;
		acting = 'reprocess';
		actionError = null;
		const bookId = book.id;
		const payload = { book_ids: [bookId], src_dirs: [book.src_path] };
		try {
			const response = await post<QueueReviewResponse>('/process', payload);
			if (response.upgrade_review) {
				confirming = null;
				// The review is bound to the book that initiated it: if
				// navigation moved to another record while the POST was
				// pending, the stale review must not open (its confirmation
				// would submit this book's decisions from another page).
				if (book?.id !== bookId) return;
				openUpgradeReview(response.upgrade_review, {
					path: '/process',
					payload,
					returnToReprocessDialog: false,
					bookId
				});
				return;
			}
			await finishQueue(response);
		} catch (e) {
			actionError = toCleanedError(e);
			confirming = null;
		} finally {
			acting = null;
		}
	}

	async function doRematch() {
		if (!book) return;
		acting = 'rematch';
		try {
			await put(`/books/${book.id}`, { status: 'pending' });
			confirming = null;
			await refreshAll();
			await goto('/match');
		} catch (e) {
			actionError = toCleanedError(e);
			confirming = null;
		} finally {
			acting = null;
		}
	}

	async function cancelInFlight() {
		if (!book || cancellingJob) return;
		const job = jobs.find((j) => j.status === 'queued' || j.status === 'running');
		if (!job) return;
		cancellingJob = true;
		actionError = null;
		try {
			await post(`/jobs/${job.id}/cancel`, {});
			await refreshAll(); // book reverts to matched + job list shows cancelled
		} catch (e) {
			actionError = toCleanedError(e);
		} finally {
			cancellingJob = false;
		}
	}

	/* ── Reprocess dialog (books with recorded merge inputs) ──────
	 * Reruns the M4B merge from the located original input files: each
	 * recorded path is looked up in the completed directory first, then at
	 * its recorded original path. Settings default to BLANK = current
	 * global settings (the same blank-inherit rule as the queue page). */
	let reprocessOpen = $state(false);
	let reprocessSubmitting = $state(false);
	let reprocessError = $state<CleanedAdbError | null>(null);
	let preview = $state<ReprocessPreview | null>(null);
	let previewError = $state<CleanedAdbError | null>(null);
	let previewLoading = $state(false);
	// The page-level $effect's preview request has settled for the current
	// book. While it is in flight, eligibility cannot be known from the
	// preview, so the action section must not fall through to the legacy
	// /process route (a book with recorded merge inputs would re-run from
	// src_path instead of the dialog).
	let previewSettled = $state(false);
	let profiles = $state<OutputProfile[]>([]);
	let profilesError = $state<string | null>(null);
	let profilesLoading = $state(false);
	/** Live global output settings, shown as the inherited placeholder/help
	 *  so a blank field states what it will use instead of hiding it. */
	let globals = $state<Settings | null>(null);
	let selectedProfileId = $state<number | null>(null);
	let overrideDir = $state('');
	let overrideFormat = $state('');
	let dirPickerOpen = $state(false);

	// Existing-media review for a reprocess: the dialog confirms the same
	// Replace / Keep both / Skip choice the queue page uses.
	let upgradeReviewOpen = $state(false);
	let upgradeReview = $state<UpgradeReviewModel | null>(null);
	let upgradeReviewDecisions = $state<UpgradeReviewDecision[]>([]);
	// The book id the review was initiated for: SvelteKit reuses the detail
	// component when navigating between /books/[id] records, so a review
	// from book A must not stay confirmable (or be reopened by a stale
	// response) after navigation to book B — its confirmation would submit
	// A's replacement or retirement decisions from B's page.
	let upgradeReviewRequest = $state<{
		path: '/process' | '/process/reprocess';
		payload: Record<string, unknown>;
		returnToReprocessDialog: boolean;
		bookId: number;
	} | null>(null);
	let upgradeReviewError = $state<string | null>(null);
	const upgradeReviewUnreviewedCount = $derived.by(() => {
		if (!upgradeReview) return 0;
		const reviewed = new Set(upgradeReview.books.map((entry) => entry.book_id));
		return upgradeReview.queueable_book_ids.filter((id) => !reviewed.has(id)).length;
	});

	// The page-level preview load (above) is the source of truth for
	// "this book's merge recorded input files": a book that failed, was
	// cancelled (matched), or finished still reprocesses through the dialog
	// once the last run consumed its inputs. The preview is deliberately NOT
	// consulted here while the button is disabled, so it stays the preview;
	// eligibility comes from `available + inputs`, never from guessing which
	// status qualifies. A preview fetch that failed (previewError) is not
	// "no inputs" — the old status-based button is the safe fallback.
	const canReprocessDialog = $derived(
		preview !== null &&
			preview.available === true &&
			preview.inputs !== undefined &&
			preview.inputs.total > 0
	);

	function openReprocess() {
		reprocessError = null;
		selectedProfileId = null;
		overrideDir = '';
		overrideFormat = '';
		dirPickerOpen = false;
		reprocessOpen = true;
		void loadReprocessData();
	}

	/** The dialog must not be dismissible while the POST is in flight: closing
	 *  would hide a failure the request still needs to report. */
	function mayCloseReprocess(): boolean {
		return !reprocessSubmitting;
	}

	function closeReprocess() {
		if (!mayCloseReprocess()) return;
		reprocessOpen = false;
	}

	// All three reads are independent: run them together so the dialog reaches
	// its settled state once, and a failure in one never blanks the others.
	async function loadReprocessData() {
		const id = book?.id;
		if (!id) return;
		// Per-call token: a newer load (page effect re-run for a fresh book,
		// or a retry) makes this settle stale, and a stale settle must not
		// clobber the newer state — silent success would hide the newer
		// load's pending skeleton.
		const token = ++reprocessLoadToken;
		previewLoading = true;
		profilesLoading = true;
		const [previewResult, profilesResult, settingsResult] = await Promise.allSettled([
			get<ReprocessPreview>(`/books/${id}/reprocess`),
			get<OutputProfilesResponse>('/output-profiles'),
			get<Settings>('/settings')
		]);
		if (book?.id !== id || reprocessLoadToken !== token) return;

		if (previewResult.status === 'fulfilled') {
			preview = previewResult.value;
			previewError = null;
		} else {
			preview = null;
			previewError = toCleanedError(previewResult.reason);
		}
		if (profilesResult.status === 'fulfilled') {
			profiles = profilesResult.value.profiles || [];
			profilesError = null;
		} else {
			profiles = [];
			profilesError = 'Saved profiles unavailable — set the destination with the fields below.';
		}
		globals = settingsResult.status === 'fulfilled' ? settingsResult.value : null;
		previewLoading = false;
		profilesLoading = false;
	}

	// A selected profile supplies BOTH destination values (the backend
	// ignores manual overrides then); hide them so the form cannot present
	// two competing answers.
	const profileActive = $derived(selectedProfileId !== null);

	// The builder mirrors ValidatePathFormat, but the reprocess endpoint also
	// requires a RELATIVE format (no leading "/", no ".." segment) — the same
	// extra pair the Settings profile form checks. Surface those here instead
	// of letting the API answer with a 400 after submit.
	const formatExtraError = $derived.by(() => {
		if (profileActive || overrideFormat === '') return null;
		const scheme = overrideFormat.trim();
		if (scheme.startsWith('/')) {
			return 'Must be relative to the output directory (no leading /).';
		}
		if (scheme.split('/').some((segment) => trimSegment(segment) === '..')) {
			return 'Must not contain a “..” path segment.';
		}
		return null;
	});

	// The shared builder reports its own errors; mirror its validity into
	// Start so an invalid custom format cannot reach the API. With a profile
	// selected the override is not sent, so it cannot block the run.
	// A whitespace-only value is not "blank" to the builder (it surfaces
	// "Add at least one path element"), so it blocks too rather than sitting
	// in a state where the builder errors but Start stays enabled.
	const formatInvalid = $derived(
		!profileActive &&
			overrideFormat !== '' &&
			(formatExtraError !== null ||
				validateScheme(parseParts(overrideFormat)).errors.length > 0)
	);

	/** Base the builder's example on the directory this run would use. */
	const effectiveBaseDir = $derived(overrideDir.trim() || globals?.output_dir || '');

	function pickOutputDir(path: string) {
		overrideDir = path;
		dirPickerOpen = false;
	}

	/** Expanding the builder can open below the dialog's scroll fold. */
	function onFormatToggle(event: Event) {
		const el = event.currentTarget as HTMLDetailsElement;
		if (el.open) el.scrollIntoView({ block: 'nearest' });
	}

	// Availability AND every recorded input file found: the backend refuses
	// 400 on any missing file, so the button mirrors that rule. Non-blank
	// overrides are validated server-side on submit (dialog stays open).
	// Start also waits for the profile list, so "Global settings" is never
	// the only visible option while saved profiles are still loading.
	const canStart = $derived(
		preview?.available === true &&
			preview.inputs !== undefined &&
			preview.inputs.found === preview.inputs.total &&
			!previewLoading &&
			!profilesLoading &&
			!formatInvalid
	);

	function fileNoun(count: number): string {
		return count === 1 ? 'file' : 'files';
	}

	function foundBreakdown(inputs: NonNullable<ReprocessPreview['inputs']>): string {
		const parts: string[] = [];
		if (inputs.found_in_moved_output > 0) {
			parts.push(`${inputs.found_in_moved_output} at the moved output`);
		}
		if (inputs.found_in_completed > 0) {
			parts.push(`${inputs.found_in_completed} in the completed directory`);
		}
		if (inputs.found_in_original > 0) {
			parts.push(`${inputs.found_in_original} in the recorded source path`);
		}
		return parts.join(', ');
	}

	function destinationLabel(dir?: string, scheme?: string): string {
		return [dir, scheme].filter(Boolean).join(' · ') || 'Global settings';
	}

	const searchPaths = $derived(
		Array.from(
			new Set(
				[preview?.completed_dir, book?.src_path].filter((path): path is string => Boolean(path?.trim()))
			)
		)
	);

	function reprocessPayload(): ReprocessRequest | null {
		if (!book) return null;
		const payload: ReprocessRequest = { book_id: book.id };
		if (selectedProfileId !== null) {
			// A profile and the manual fields are alternatives, never a pair:
			// the backend ignores overrides when a profile is set.
			payload.output_profile_id = selectedProfileId;
		} else {
			if (overrideDir.trim()) payload.output_dir = overrideDir.trim();
			if (overrideFormat.trim()) payload.path_format = overrideFormat.trim();
		}
		return payload;
	}

	function openUpgradeReview(
		review: UpgradeReviewModel,
		request: NonNullable<typeof upgradeReviewRequest>,
		error: string | null = null
	) {
		upgradeReview = review;
		upgradeReviewRequest = request;
		upgradeReviewDecisions = review.books.map((entry) => ({
			book_id: entry.book_id,
			queue: !entry.candidates.some((candidate) => candidate.exact_destination),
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

	// A review belongs to the book that initiated it. SvelteKit reuses the
	// detail component when navigating between /books/[id] records, so a
	// review left open across the navigation would confirm (or reopen)
	// against the NEW book's page. Drop it when the book id moves.
	$effect(() => {
		const id = book?.id;
		if (upgradeReviewRequest && id !== undefined && id !== upgradeReviewRequest.bookId) {
			clearUpgradeReview();
		}
	});

	function cancelUpgradeReview() {
		const returnToDialog = upgradeReviewRequest?.returnToReprocessDialog === true;
		clearUpgradeReview();
		// Back to the reprocess dialog with its output choices intact.
		if (returnToDialog) reprocessOpen = true;
	}

	async function finishQueue(response: QueueReviewResponse) {
		// This tab session queued the run: the queue page's banner may
		// announce its result.
		recordQueuedJobs(response.jobs.map((job) => job.id));
		clearUpgradeReview();
		confirming = null;
		reprocessOpen = false;
		await refreshAll();
		await goto('/process');
	}

	async function doReprocessFromDialog() {
		const payload = reprocessPayload();
		if (!payload) return;
		const bookId = book?.id;
		reprocessSubmitting = true;
		reprocessError = null;
		try {
			const response = await post<QueueReviewResponse>('/process/reprocess', payload);
			if (response.upgrade_review) {
				reprocessOpen = false;
				// The review is bound to the book that initiated it: if
				// navigation moved to another record while the POST was
				// pending, the stale review must not open.
				if (bookId == null || book?.id !== bookId) return;
				openUpgradeReview(response.upgrade_review, {
					path: '/process/reprocess',
					payload: { ...payload },
					returnToReprocessDialog: true,
					bookId
				});
				return;
			}
			await finishQueue(response);
		} catch (e) {
			reprocessError = toCleanedError(e);
		} finally {
			reprocessSubmitting = false;
		}
	}

	async function confirmUpgradeReview(decisions: UpgradeReviewDecision[]) {
		const request = upgradeReviewRequest;
		const review = upgradeReview;
		if (!request || !review || reprocessSubmitting || acting === 'reprocess') return;
		// The review belongs to the book that initiated it: navigation to
		// another /books/[id] record reuses this component, and confirming
		// a stale review would submit the OTHER book's replacement or
		// retirement decisions from this page. Discard it instead.
		if (book?.id !== request.bookId) {
			clearUpgradeReview();
			return;
		}
		reprocessSubmitting = true;
		upgradeReviewError = null;
		try {
			const response = await post<QueueReviewResponse>(request.path, {
				...request.payload,
				upgrade_review_token: review.token,
				upgrade_decisions: decisions
			});
			if (response.upgrade_review) {
				openUpgradeReview(
					response.upgrade_review,
					request,
					'Existing media changed during review. Check the updated details before continuing.'
				);
				return;
			}
			await finishQueue(response);
		} catch (e) {
			upgradeReviewError = toCleanedError(e).message;
		} finally {
			reprocessSubmitting = false;
		}
	}

	/* ── ADB diff ──────────────────────────────────────────────── */
	let abdExpanded = $state(false);
	let abdBook = $state<AudiobookDBBook | null>(null);
	let abdRelease = $state<AudiobookDBRelease | null>(null);
	let abdLoading = $state(false);
	let abdError = $state<CleanedAdbError | null>(null);
	// Bumped by every selection change and every load, so a superseded
	// request cannot publish results, an error, or a loading reset.
	let abdRequestSeq = 0;

	async function loadAbd() {
		const id = normStr(book?.audiobookdb_book_id);
		if (!id) return;
		if (!isCatalogId(id)) {
			// The stored book ID is interpolated into the request path, so a
			// malformed value is refused instead of sent to the catalog.
			abdRequestSeq += 1;
			abdLoading = false;
			abdBook = null;
			abdRelease = null;
			abdError = {
				message: 'The stored AudiobookDB book ID is not a valid catalog identifier.',
				rateLimited: false,
				raw: `audiobookdb_book_id: ${JSON.stringify(id)}`
			};
			return;
		}
		const savedReleaseId = normStr(book?.audiobookdb_release_id);
		const requestId = ++abdRequestSeq;
		const currentRequest = () =>
			requestId === abdRequestSeq &&
			normStr(book?.audiobookdb_book_id) === id &&
			normStr(book?.audiobookdb_release_id) === savedReleaseId;
		abdLoading = true;
		abdError = null;
		abdBook = null;
		abdRelease = null;
		try {
			const b = await get<AudiobookDBBook>(`/search/books/${id}`);
			if (!currentRequest()) return;
			// Runtime, release date and publisher live on the release. Compare
			// against the saved edition; the first catalog release is only a
			// fallback for records matched before an edition was stored.
			const rid = catalogReleaseId(savedReleaseId, b.releases);
			const r = rid
				? await get<AudiobookDBRelease>(`/search/releases/${encodeURIComponent(rid)}`)
				: null;
			if (!currentRequest()) return;
			abdBook = b;
			abdRelease = r;
		} catch (e) {
			if (currentRequest()) abdError = toCleanedError(e);
		} finally {
			if (currentRequest()) abdLoading = false;
		}
	}

	/** Seed data stores the literal word 'Unknown'; present it as the
	 *  honest muted label it is, not as if it were a real publisher. */
	function isUnknownLiteral(v: string): boolean {
		return v.trim().toLowerCase() === 'unknown';
	}

	$effect(() => {
		// Fetch once per expansion; retry re-invokes the same loader. Reading
		// both catalog IDs also ties the comparison to the selection: a change
		// starts a new request and supersedes any in-flight one.
		if (abdExpanded && normStr(book?.audiobookdb_book_id)) {
			loadAbd();
			return;
		}
		if (abdExpanded) {
			// The book lost its catalog ID: there is no comparison to load.
			abdRequestSeq += 1;
			abdLoading = false;
			abdBook = null;
			abdRelease = null;
			abdError = null;
		}
	});

	interface DiffRow {
		label: string;
		local: string;
		adb: string;
		differs: boolean;
	}

	const adbRows = $derived.by<DiffRow[]>(() => {
		if (!book || !abdBook) return [];
		const localAuthors = authorNames;
		const adbAuthors = peopleByRole(abdBook.people, 'author').map((p) => p.name).join(', ');
		const localNarrators = narratorNames;
		const adbNarrators = peopleByRole(abdBook.people, 'narrator').map((p) => p.name).join(', ');
		// ADB's series relation is id/position only — compare presence, not names.
		const localSeries = book.series || '';
		const adbSeries = (abdBook.series?.length || 0) > 0 ? 'Yes' : '';
		const localRuntime = book.runtime_length_minutes ? formatRuntime(book.runtime_length_minutes) : '';
		const adbRuntime = abdRelease?.runtimeLengthSec
			? formatRuntime(Math.round(abdRelease.runtimeLengthSec / 60))
			: '';
		const localDate = book.release_date || '';
		const adbDate = (abdRelease?.releaseDate || '').slice(0, 10);
		const same = (a: string, b: string) => a.trim().toLowerCase() === b.trim().toLowerCase();
		const row = (label: string, l: string, a: string): DiffRow => ({
			label,
			local: l,
			adb: a,
			differs: l !== '' || a !== '' ? !same(l, a) : false
		});
		const rows = [
			row('Title', book.title, abdBook.title),
			row('Authors', localAuthors || 'Unknown', adbAuthors),
			row('Narrators', localNarrators || 'Unknown', adbNarrators),
			row('Series', localSeries, adbSeries)
		];
		// Edition fields have no catalog side without a loaded release; an
		// empty comparison would flag every populated local value as differing.
		if (abdRelease) {
			rows.push(
				row('Publisher', book.publisher, publisherName(abdRelease) || ''),
				row('Runtime', localRuntime, adbRuntime),
				row('Release date', localDate, adbDate)
			);
		}
		return rows;
	});

	/* ── Display hygiene ───────────────────────────────────────
	 * Stored descriptions may carry HTML source (<p>/<b>/<br />);
	 * the record view shows clean plain text only, with the
	 * raw payload available in a Technical detail expander.       */
	const descriptionHasMarkup = $derived(Boolean(book?.description?.match(/<[a-zA-Z/][^>]*>/)));
	const cleanDescription = $derived(
		book?.description
			? decodeHtmlEntities(
					book.description
						.replace(/<br\s*\/?>/gi, '\n')
						.replace(/<\/p>/gi, '\n\n')
						.replace(/<[^>]+>/g, '')
						.replace(/\n{3,}/g, '\n\n')
						.trim()
				)
			: ''
	);

	/* Human release date (e.g. "Dec 12, 2025"); raw ISO kept in
	 * the Technical detail expander below the metadata grid. */
	const releaseDateHuman = $derived.by(() => {
		const raw = book?.release_date || '';
		if (!raw) return '';
		const m = raw.match(/^(\d{4})-(\d{2})-(\d{2})/);
		if (m) {
			const d = new Date(Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3])));
			return Number.isNaN(d.getTime()) ? raw : d.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric', timeZone: 'UTC' });
		}
		return raw;
	});
</script>

<svelte:head>
	<title>{book ? `${book.title} — Bragi Books` : 'Book — Bragi Books'}</title>
</svelte:head>

{#if !book}
	{#if data.loadError}
		<Alert variant="error" onretry={() => refreshAll()}>
			Could not load this book: {data.loadError.message}
			<ErrorDetail raw={data.loadError.raw} needsSettings={data.loadError.needsSettings} />
		</Alert>
	{:else}
		<EmptyState
			title="Book not found"
			description="This book isn't in your library — it may have been removed, or the id is wrong."
			actionLabel="Back to catalog"
			actionHref="/books"
		/>
	{/if}
{:else}
	<div class="mb-5">
		<Button variant="ghost" href="/books">
			<ArrowLeft class="h-4 w-4" aria-hidden="true" />
			Back to catalog
		</Button>
	</div>

	<article class="detail">
		<!-- Left — record identity: cover, status, provenance -->
		<div class="detail__identity">
			{#if book.cover_image_url}
				<CoverArt url={book.cover_image_url} title={book.title} size="xl" />
			{:else}
				<div class="detail__cover--placeholder" aria-label="No cover" role="img">
					<CoverArt size="xl" />
				</div>
			{/if}

			<div class="detail__status">
				<div class="detail__badges">
					<StatusBadge status={book.status} />
					{#if abdBookId}
						<!-- Single provenance mark — clickable, links to the record -->
						<AbdTag withLabel href={abdHref ?? undefined} />
					{/if}
				</div>
				{#if book.status_message}
					<p class="detail__status-message" class:detail__status-message--error={book.status === 'error'}>
						{book.status_message}
					</p>
				{/if}
				{#if metadataIncomplete}
					<p class="detail__status-note">Processing is complete. Metadata is still incomplete.</p>
				{/if}
			</div>
		</div>

		<!-- Right — the record -->
		<div class="detail__record">
			<h1 class="detail__title">{book.title}</h1>
			<p class="detail__byline" class:detail__byline--unknown={!authorNames}>
				{authorNames || 'Unknown author'}{#if narratorNames} · narrated by {narratorNames}{/if}
			</p>

			<dl class="detail__meta">
				<!-- 'Unknown' is shown ONLY for authors/narrators; every other field is omitted when empty -->
				<div class="detail__meta-row">
					<dt class="detail__meta-label">Authors</dt>
					<dd class="detail__meta-value" class:detail__meta-value--unknown={isUnknownLiteral(authorNames || 'Unknown')}>{authorNames || 'Unknown'}</dd>
				</div>
				<div class="detail__meta-row">
					<dt class="detail__meta-label">Narrators</dt>
					<dd class="detail__meta-value" class:detail__meta-value--unknown={isUnknownLiteral(narratorNames || 'Unknown')}>{narratorNames || 'Unknown'}</dd>
				</div>
				{#if book.publisher}
					<div class="detail__meta-row">
						<dt class="detail__meta-label">Publisher</dt>
						<dd class="detail__meta-value" class:detail__meta-value--unknown={isUnknownLiteral(book.publisher)}>{book.publisher}</dd>
					</div>
				{/if}
				{#if book.release_date}
					<div class="detail__meta-row">
						<dt class="detail__meta-label">Release date</dt>
						<dd class="detail__meta-value">{releaseDateHuman}</dd>
					</div>
				{/if}
				{#if book.series}
					<div class="detail__meta-row">
						<dt class="detail__meta-label">Series</dt>
						<dd class="detail__meta-value">{book.series}</dd>
					</div>
				{/if}
				{#if book.language}
					<div class="detail__meta-row">
						<dt class="detail__meta-label">Language</dt>
						<dd class="detail__meta-value">{languageLabel(book.language)}</dd>
					</div>
				{/if}
				{#if book.runtime_length_minutes}
					<div class="detail__meta-row">
						<dt class="detail__meta-label">Runtime</dt>
						<dd class="detail__meta-value font-mono tabular-nums">{formatRuntime(book.runtime_length_minutes)}</dd>
					</div>
				{/if}
				{#if book.format_type}
					<div class="detail__meta-row">
						<dt class="detail__meta-label">Format</dt>
						<dd class="detail__meta-value font-mono">{book.format_type}</dd>
					</div>
				{/if}
				{#if asinStr}
					<div class="detail__meta-row">
						<dt class="detail__meta-label">ASIN</dt>
						<dd class="detail__meta-value font-mono">{asinStr}</dd>
					</div>
				{/if}
			</dl>

			{#if book.description}
				<section class="detail__desc">
					<h2 class="detail__section-title">Description</h2>
					<p class="detail__desc-body">{cleanDescription}</p>
					{#if descriptionHasMarkup}
						<details class="detail__raw">
							<summary>Technical detail</summary>
							<pre class="detail__raw-pre">{book.description}</pre>
						</details>
					{/if}
				</section>
			{/if}
			{#if book.release_date}
				<details class="detail__raw detail__raw--release">
					<summary>Raw release date</summary>
					<pre class="detail__raw-pre">{book.release_date}</pre>
				</details>
			{/if}
		</div>
	</article>

	<!-- Below the record — grouped sections -->

	<!-- ── Actions — both confirm-gated ─────────────────────────── -->
	<section class="card record-section" aria-label="Actions">
		<h2 class="detail__section-title">Actions</h2>
		<div class="record-section__actions">
			{#if confirming === 'reprocess'}
				<div class="record-section__confirm">
					<span class="record-section__confirm-text">Confirm re-process?</span>
					<Button variant="primary" loading={acting === 'reprocess'} onclick={doReprocess}>
						Yes, re-process
					</Button>
					<Button variant="ghost" onclick={cancelAction}>Cancel</Button>
				</div>
			{:else if confirming === 'rematch'}
				<div class="record-section__confirm">
					<span class="record-section__confirm-text">Send back to Match for metadata review?</span>
					<Button variant="secondary" loading={acting === 'rematch'} onclick={doRematch}>
						Yes, re-match
					</Button>
					<Button variant="ghost" onclick={cancelAction}>Cancel</Button>
				</div>
			{:else}
				<div class="record-section__btns">
					{#if inFlightJob}
						<Button variant="primary" disabled>Re-process</Button>
						<p class="record-section__note">
							{jobs.find((j) => j.status === 'queued' || j.status === 'running')?.status === 'queued'
								? 'Queued — wait or cancel below.'
								: 'Running — wait or cancel below.'}
						</p>
						<Button
							variant="ghost"
							class="text-[var(--state-red)] hover:bg-[var(--state-red-bg)]"
							disabled={cancellingJob}
							aria-label="Cancel job {jobs.find((j) => j.status === 'queued' || j.status === 'running')?.id}"
							onclick={cancelInFlight}
						>
							{cancellingJob ? 'Cancelling…' : 'Cancel job'}
						</Button>
					{:else if canReprocessDialog}
						<!-- Books whose last merge run recorded input files reprocess from the
							located originals (completed directory first), not from src_path —
							the dialog previews what it will find before the run. Eligibility
							comes from the preview endpoint, not book status: a reprocess that
							failed (error) or was cancelled (matched) still owns its consumed
							inputs and stays eligible. -->
						<Button variant="primary" onclick={openReprocess}>Re-process</Button>
					{:else if isFileBacked}
						<Button variant="primary" disabled>Re-process</Button>
						<p class="record-section__note">Source is a single file — re-process from the Queue.</p>
					{:else}
						{#if previewSettled}
							<Button variant="primary" onclick={() => beginAction('reprocess')}>Re-process</Button>
						{:else}
							<!-- The preview request for the current book is still in flight: a book
								with recorded merge inputs must go through the dialog, so the legacy
								/process route is unsafe until eligibility is known (not guessed
								from status). A settled failure (previewError) re-enables this
								button — the preview unavailable is not "no inputs". -->
							<Button variant="primary" disabled>Re-process</Button>
							<p class="record-section__note">Checking…</p>
						{/if}
					{/if}
					{#if inFlightJob}
						<Button variant="secondary" disabled>Re-match</Button>
					{:else}
						<Button variant="secondary" onclick={() => beginAction('rematch')}>Re-match</Button>
					{/if}
				</div>
			{/if}
		</div>
		{#if actionError}
			<div class="record-section__error">
				<Alert variant="error">
					{actionError.message}
					{#if actionError.rateLimited}
						<span class="block mt-1">
							<a class="record-section__inline-link" href="/settings">Add an API key in Settings</a>
							for higher limits.
						</span>
					{/if}
					<ErrorDetail raw={actionError.raw} needsSettings={actionError.needsSettings} />
				</Alert>
			</div>
		{/if}
	</section>

	<!-- ── Manual metadata: the per-book override layer ──────────
	 * Every supported engine value is editable here; the draft,
	 * effective state and audit all live on the server, and a save
	 * records a database row only — a processing job writes the tags. -->
	<details
		class="card record-section meditor-shell"
		id="manual-metadata"
		bind:this={manualMetadataShell}
		bind:open={manualMetadataOpen}
	>
		<summary class="meditor-shell__summary">
			<h2 class="detail__section-title">Manual metadata</h2>
			<span class="meditor-shell__hint">Open to edit this book's catalog values.</span>
		</summary>
		<MetadataEditor
			bookId={book.id}
			linkedAudiobookDBBookID={abdBookId}
			pathFormat={globalPathFormat}
			open={manualMetadataOpen}
			onSaved={() => void refreshAll()}
		/>
	</details>

	<!-- ── Re-process dialog — done books, destination settings ── -->
	<Modal bind:open={reprocessOpen} title="Re-process" beforeClose={mayCloseReprocess}>
		<div class="reprocess">
			<p class="reprocess__book">{book.title}</p>
			{#if preview?.available !== false}
				<p class="reprocess__intro">
					Re-runs the M4B merge from the original input files recorded by this book's last
					processing run.
				</p>
			{/if}

			{#if previewLoading}
				<div class="reprocess__checking" role="status" aria-label="Checking the original input files">
					<Skeleton variant="line" height="1rem" width="64%" />
					<Skeleton variant="line" height="1rem" width="42%" />
				</div>
			{:else if preview?.available === false}
				<!-- No-history / no-inputs: a book fact, not transient — no retry. -->
				<Alert variant="warning">{preview.reason}</Alert>
			{:else if preview?.available && preview.inputs}
				{#if preview.inputs.missing.length === 0}
					<div class="reprocess__ready" role="status">
						<p class="reprocess__ready-line">
							<CheckCircle class="h-3.5 w-3.5" aria-hidden="true" />
							All {preview.inputs.total} original input {fileNoun(preview.inputs.total)} found
						</p>
						<p class="reprocess__ready-detail">{foundBreakdown(preview.inputs)}</p>
					</div>
				{:else}
					<Alert variant="error" onretry={loadReprocessData} retryDisabled={previewLoading || profilesLoading}>
						<p class="reprocess__alert-lead">
							{preview.inputs.missing.length} original input
							{fileNoun(preview.inputs.missing.length)} not found
							{#if preview.inputs.found > 0}
								— {preview.inputs.found} of {preview.inputs.total} located
							{/if}
						</p>
						<ul class="reprocess__missing">
							{#each preview.inputs.missing as name (name)}
								<li><code>{name}</code></li>
							{/each}
						</ul>
						<p class="reprocess__alert-help">
							{#if searchPaths.length > 0}
								Restore {preview.inputs.missing.length === 1 ? 'it' : 'them'} in
								{#each searchPaths as path, index (path)}{#if index > 0}{' or '}{/if}<code>{path}</code>{/each}, then retry.
							{:else}
								Restore {preview.inputs.missing.length === 1 ? 'it' : 'them'} to the recorded
								source path, then retry.
							{/if}
						</p>
					</Alert>
				{/if}
			{/if}

			{#if preview?.available && preview.last_run}
				<dl class="reprocess__facts">
					<div class="reprocess__fact">
						<dt>Last run</dt>
						<dd>{formatJobTime(preview.last_run.created_at)}</dd>
					</div>
					<div class="reprocess__fact">
						<dt>Wrote to</dt>
						<dd class="reprocess__dest">
							{destinationLabel(preview.last_run.output_dir, preview.last_run.output_scheme)}
						</dd>
					</div>
				</dl>
			{/if}

			{#if previewError}
				<Alert variant="warning" onretry={loadReprocessData} retryDisabled={previewLoading || !previewSettled}>
					Could not check the original input files — {previewError.message}
				</Alert>
			{/if}

			{#if preview?.available}
				<div class="reprocess__destination" role="group" aria-labelledby="reprocess-destination-title">
					<h3 id="reprocess-destination-title" class="reprocess__section-title">Destination</h3>
					<div class="reprocess__field">
						<OutputProfileSelector
							selectId="reprocess-output-profile-select"
							summaryId="reprocess-profile-summary"
							{profiles}
							bind:selectedProfileId
							{profilesError}
							batchCount={1}
							batchNoun="book"
							batchScope="run"
							summaryClass="w-full text-xs"
						/>
					</div>
					{#if profileActive}
						<p class="reprocess__help" role="status">
							Choose Global settings to edit the output directory and path format.
						</p>
					{:else}
						<div class="reprocess__field">
							<label class="reprocess__label" for="reprocess-override-dir">Output directory</label>
							<div class="reprocess__input-row">
								<input
									id="reprocess-override-dir"
									class="font-mono"
									placeholder={globals?.output_dir || 'Absolute path'}
									bind:value={overrideDir}
									aria-describedby="reprocess-override-dir-help"
								/>
								<Button
									variant="secondary"
									class="shrink-0"
									onclick={() => (dirPickerOpen = true)}
								>
									<FolderOpen class="h-4 w-4" aria-hidden="true" />
									Browse
								</Button>
							</div>
							<p id="reprocess-override-dir-help" class="reprocess__help">
								Absolute path. Leave blank to use the global output directory.
							</p>
						</div>
						<details
							class="reprocess__disclosure"
							class:reprocess__disclosure--invalid={formatInvalid}
							ontoggle={onFormatToggle}
						>
							<summary class="reprocess__disclosure-summary">
								<span class="reprocess__label">Output path format</span>
								<span
									class="reprocess__disclosure-state"
									class:reprocess__disclosure-state--error={formatInvalid}
								>
									{formatInvalid ? 'Invalid' : overrideFormat ? 'Custom' : 'Inherited'}
								</span>
								<code class="reprocess__disclosure-value">
									{overrideFormat || globals?.output_scheme || 'Global path format'}
								</code>
								<span class="reprocess__disclosure-icon">
									<ChevronDown class="h-4 w-4" aria-hidden="true" />
								</span>
							</summary>
							<div class="reprocess__disclosure-body">
								<PathFormatBuilder
									bind:value={overrideFormat}
									outputDir={effectiveBaseDir}
									allowEmpty
								/>
								{#if formatExtraError}
									<p class="reprocess__field-error" role="alert">{formatExtraError}</p>
								{/if}
								<p class="reprocess__help">
									Tap a part to add it. Within a part, Arrows move, Delete removes,
									Alt+Arrows reorders.
								</p>
							</div>
						</details>
					{/if}
				</div>
			{/if}

			{#if reprocessError}
				<Alert variant="error">
					{reprocessError.message}
					<ErrorDetail raw={reprocessError.raw} needsSettings={reprocessError.needsSettings} />
				</Alert>
			{/if}
		</div>
		{#snippet footer()}
			<div class="record-section__confirm">
				{#if preview?.available === false}
					<Button variant="secondary" onclick={closeReprocess}>Close</Button>
				{:else}
					<Button
						variant="primary"
						loading={reprocessSubmitting}
						disabled={!canStart}
						onclick={doReprocessFromDialog}
					>
						Re-process
					</Button>
					<Button variant="ghost" disabled={reprocessSubmitting} onclick={closeReprocess}>
						Cancel
					</Button>
				{/if}
			</div>
		{/snippet}
	</Modal>

	<UpgradeReviewModal
		bind:open={upgradeReviewOpen}
		review={upgradeReview}
		bind:decisions={upgradeReviewDecisions}
		busy={reprocessSubmitting || acting === 'reprocess'}
		error={upgradeReviewError}
		unreviewedCount={upgradeReviewUnreviewedCount}
		onConfirm={confirmUpgradeReview}
		onCancel={cancelUpgradeReview}
	/>

	<DirPicker
		bind:open={dirPickerOpen}
		startPath={effectiveBaseDir || '/'}
		title="Choose reprocess output directory"
		onselect={pickOutputDir}
	/>

	<!-- ── Compare with AudiobookDB ────────────────────────────── -->
	<section class="card record-section" aria-label="Compare with AudiobookDB">
		<div class="record-section__head">
			<h2 class="detail__section-title">Compare with AudiobookDB</h2>
			{#if abdHref}
				<a href={abdHref} target="_blank" rel="noopener noreferrer" class="record-section__link">
					Open on AudiobookDB
					<ExternalLink class="h-3.5 w-3.5" aria-hidden="true" />
				</a>
			{/if}
		</div>

		{#if !abdBookId}
			<p class="record-section__note">Not matched to AudiobookDB. {#if inFlightJob}<span class="whitespace-nowrap">Re-match</span> is unavailable while a job is queued or running.{:else}Choose <span class="whitespace-nowrap">Re-match</span> in Actions to send this book for metadata review.{/if}</p>
		{:else}
			{#if !abdExpanded}
				<Button variant="secondary" onclick={() => (abdExpanded = true)}>Show comparison</Button>
			{:else}
				{#if abdLoading}
					<div class="record-section__skeleton" aria-label="Loading AudiobookDB record">
						<Skeleton variant="line" height="1.25rem" />
						<Skeleton variant="line" height="1.25rem" width="80%" />
						<Skeleton variant="line" height="1.25rem" width="60%" />
					</div>
				{:else if abdError}
					<Alert variant="error" onretry={loadAbd}>
						<span class="block">
							Could not load the AudiobookDB record: {abdError.message}
							{#if abdError.rateLimited}
								<span class="block mt-1">
									<a class="record-section__inline-link" href="/settings">Add an API key in Settings</a>
									for higher limits.
								</span>
							{/if}
							<ErrorDetail raw={abdError.raw} needsSettings={abdError.needsSettings} />
						</span>
					</Alert>
				{:else if abdBook}
					<table class="diff">
						<thead>
							<tr>
								<th scope="col" class="diff__label">Field</th>
								<th scope="col" class="diff__col">This record</th>
								<th scope="col" class="diff__col">
									<AbdTag withLabel />
								</th>
							</tr>
						</thead>
						<tbody>
							{#each adbRows as row}
								<tr class:diff__row--differs={row.differs}>
									<th scope="row" class="diff__label">{row.label}</th>
									<td class="diff__col">{row.local || '—'}</td>
									<td class="diff__col">
										{row.adb || '—'}
										{#if row.differs}
											<span class="diff__tag">differs</span>
										{/if}
									</td>
								</tr>
							{/each}
						</tbody>
					</table>
				{/if}
			{/if}
		{/if}
	</section>

	<!-- ── Recorded activity, newest first ─────────────────────── -->
	<section class="card record-section" aria-label="Recorded activity">
		<h2 class="detail__section-title">Recorded activity</h2>
		{#if jobsError}
			<div class="mb-3">
				<Alert variant="error" onretry={() => (jobsReload += 1)}>
					Could not load recorded activity: {jobsError.message}
					<ErrorDetail raw={jobsError.raw} needsSettings={jobsError.needsSettings} />
				</Alert>
			</div>
		{/if}
		{#if jobs.length === 0 && !jobsError}
			<p class="record-section__note">No recorded activity yet.</p>
		{/if}
		{#if jobs.length > 0}
			<ol class="joblist">
				{#each jobs as job}
					<li class="joblist__item">
						<div class="joblist__head">
							<div class="joblist__state"><StatusBadge status={job.status} /><JobActionLabel action={job.action} /></div>
							<code class="joblist__id">{job.id}</code>
						</div>
						<dl class="joblist__times">
							{#if job.started_at}
								<div class="joblist__time">
									<dt>Started</dt>
									<dd>{formatJobTime(job.started_at)}</dd>
								</div>
							{/if}
							{#if job.completed_at}
								<div class="joblist__time">
									<dt>Done</dt>
									<dd>{formatJobTime(job.completed_at)}</dd>
								</div>
							{/if}
							{#if job.started_at || job.created_at}
								<div class="joblist__time">
									<dt>{elapsedLabel(job.started_at)}</dt>
									<dd>{formatElapsed(job.started_at ?? job.created_at, job.completed_at, clock.now)}</dd>
								</div>
							{/if}
							{#if !job.started_at && !job.completed_at && job.created_at}
								<div class="joblist__time">
									<dt>Created</dt>
									<dd>{formatJobTime(job.created_at)}</dd>
								</div>
							{/if}
						</dl>
						{#if job.detail}
							<p class="joblist__detail">{job.detail}</p>
						{/if}
						{#if job.error}
							{@const jerr = cleanAdbError(job.error)}
							<p class="joblist__error">{jerr.message}</p>
							<ErrorDetail raw={job.error} needsSettings={jerr.needsSettings} />
						{/if}
						{#if job.output_file}
							<p class="joblist__file">
								<span class="record-section__label">Output</span>
								<code class="joblist__path">{job.output_file}</code>
							</p>
						{/if}
						{#if job.output}
							<details class="joblist__log">
								<summary>Show log</summary>
								<pre class="joblist__log-pre">{job.output}</pre>
							</details>
						{/if}
					</li>
				{/each}
			</ol>
		{/if}
	</section>

	<!-- ── File paths: source and output ───────────────────────── -->
	<section class="card record-section" aria-label="File paths">
		<h2 class="detail__section-title">File paths</h2>
		<dl class="record-section__facts">
			<div class="record-section__fact">
				<dt class="record-section__label">Source</dt>
				<dd class="record-section__fact-value">
					<code class="detail__path">{book.src_path || '—'}</code>
				</dd>
			</div>
			<div class="record-section__fact">
				<dt class="record-section__label">Dest</dt>
				<dd class="record-section__fact-value">
					{#if book.dest_path}
						<code class="detail__path">{book.dest_path}</code>
					{:else}
						<code class="detail__path detail__path--empty">Not generated</code>
					{/if}
				</dd>
			</div>
			<div class="record-section__fact">
				<dt class="record-section__label">Format</dt>
				<dd class="record-section__fact-value">
					{#if book.format_type}
						<code class="detail__path">{book.format_type}</code>
					{:else}
						<code class="detail__path detail__path--empty">Unknown</code>
					{/if}
				</dd>
			</div>
		</dl>
	</section>
{/if}

<style>
	/* Two columns — identity left, record right; stack on mobile */
	.detail {
		display: grid;
		grid-template-columns: minmax(0, 20rem) minmax(0, 1fr);
		gap: 1.5rem;
		align-items: start;
	}

	@media (max-width: 800px) {
		.detail {
			grid-template-columns: 1fr;
		}
	}

	/* Record identity — cover, status, provenance */
	.detail__identity {
		display: flex;
	flex-direction: column;
	align-items: flex-start;
	gap: 1rem;
	padding: 1rem;
	background: var(--bg-panel);
	border: 1.5px solid var(--border-subtle);
	border-radius: var(--radius-md);
	position: sticky;
	top: calc(var(--nav-height) + 12px);
	}

	@media (max-width: 800px) {
		.detail__identity {
			position: static;
		}
	}

	.detail__cover--placeholder {
		width: 100%;
	}

	.detail__status {
		width: 100%;
		display: flex;
		flex-direction: column;
		align-items: flex-start;
		gap: 0.75rem;
	}

	.detail__badges {
		display: flex;
		align-items: center;
		gap: 0.5rem;
		flex-wrap: wrap;
	}

	.detail__status-message {
		margin: 0;
		font-size: 0.85rem;
		color: var(--text-secondary);
	}

	.detail__status-message--error {
		color: var(--state-red);
	}

	.detail__status-note {
		margin: 0.35rem 0 0;
		font-size: 0.8rem;
		line-height: 1.45;
		color: var(--text-secondary);
	}

	/* The record side */
	.detail__record {
		min-width: 0;
		padding: 1.5rem;
		background: var(--bg-panel);
		border: 1.5px solid var(--border-subtle);
		border-radius: var(--radius-md);
	}

	.detail__title {
		margin: 0;
		font-size: clamp(1.5rem, 1.35rem + 0.6vw, 2rem);
		font-weight: 700;
		letter-spacing: -0.02em;
		color: var(--enamel);
		text-wrap: balance;
	}

	.detail__byline {
		margin: 0.375rem 0 0;
		font-size: 0.9375rem;
		color: var(--text-secondary);
	}

	.detail__byline--unknown {
		color: var(--text-muted);
		font-style: italic;
	}

	/* Metadata grid — silkscreen labels, values are the data */
	.detail__meta {
		margin: 1.25rem 0 0;
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(14rem, 1fr));
		gap: 0.625rem 1.25rem;
	}

	.detail__meta-label {
		font-size: 0.7rem;
		font-weight: 600;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-muted);
	}

	.detail__meta-value {
		margin: 0.125rem 0 0;
		font-size: 0.9rem;
		color: var(--text);
		overflow-wrap: anywhere;
	}

	.detail__meta-value--unknown {
		color: var(--text-muted);
		font-style: italic;
	}

	/* Paths — mono readouts, long paths wrap */
	.detail__path {
		display: block;
		padding: 0.5rem 0.75rem;
		background: var(--bg);
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
		font-size: 0.75rem;
		line-height: 1.5;
		color: var(--text-secondary);
		white-space: pre-wrap;
		word-break: break-all;
	}

	.detail__path--empty {
		color: var(--text-muted);
		font-style: italic;
	}

	/* Description — prose, kept to a readable measure */
	.detail__desc {
		margin-top: 1.5rem;
	}

	.detail__desc-body {
		margin: 0.5rem 0 0;
		max-width: 65ch;
		font-size: 0.9375rem;
		line-height: 1.65;
		color: var(--text-secondary);
		white-space: pre-line;
	}

	/* Raw payload expanders — Technical detail stays available, hidden by default */
	.detail__raw {
		margin-top: 0.75rem;
	}

	.detail__raw--release {
		margin-top: 1.25rem;
	}

	.detail__raw summary {
		cursor: pointer;
		font-size: 0.75rem;
		font-weight: 600;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-muted);
		user-select: none;
	}

	.detail__raw-pre {
		margin: 0.5rem 0 0;
		max-height: 14rem;
		overflow: auto;
		padding: 0.625rem 0.75rem;
		background: var(--surface);
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
		font-size: 0.75rem;
		line-height: 1.5;
		color: var(--text-secondary);
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}

	/* ── Record sections stacked below the identity/record grid ─── */
	.meditor-shell {
		scroll-margin-top: calc(var(--nav-height) + 1rem);
	}

	.meditor-shell > summary {
		cursor: pointer;
	}

	.meditor-shell > summary .detail__section-title {
		display: inline;
		margin: 0;
	}

	.meditor-shell__hint {
		margin-left: 0.75rem;
		color: var(--text-muted);
		font-size: 0.875rem;
	}

	.meditor-shell[open] > summary {
		margin-bottom: 1rem;
	}

	.record-section {
		margin-top: 1rem;
	}

	.record-section__head {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 0.75rem;
		flex-wrap: wrap;
	}

	/* One header class for every record section title
	 * (Actions / Manual metadata / Compare / Recorded activity / File paths /
	 * Description). The section tier is 17px/700 per DESIGN.md, above the
	 * editor's 15.5px group headings and 14px field legends. */
	.detail__section-title {
		margin: 0;
		font-size: 1.0625rem;
		font-weight: 700;
		line-height: 1.3;
		letter-spacing: -0.01em;
		color: var(--text);
	}

	.record-section__link {
		display: inline-flex;
		align-items: center;
		gap: 0.3rem;
		font-size: 0.85rem;
		font-weight: 600;
		color: var(--workspace-action);
		text-decoration: underline;
		text-underline-offset: 2px;
	}

	.record-section__link:hover {
		color: var(--text);
	}

	.record-section__label {
		font-size: 0.7rem;
		font-weight: 600;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-muted);
	}

	.record-section__note {
		margin: 0.5rem 0 0;
		font-size: 0.85rem;
		color: var(--text-muted);
	}

	.record-section__inline-link {
		color: var(--workspace-action);
		text-decoration: underline;
		text-underline-offset: 2px;
	}

	.record-section__actions {
		margin-top: 0.75rem;
		display: flex;
		flex-direction: column;
		gap: 0.25rem;
	}

	.record-section__btns {
		display: flex;
		align-items: center;
		gap: 0.75rem;
		flex-wrap: wrap;
	}

	.record-section__confirm {
		display: flex;
		align-items: center;
		gap: 0.5rem;
		flex-wrap: wrap;
	}

	.record-section__confirm-text {
		font-size: 0.9rem;
		font-weight: 600;
		color: var(--text);
		margin-right: 0.5rem;
	}

	.record-section__error {
		margin-top: 0.75rem;
	}

	.record-section__skeleton {
		margin-top: 0.75rem;
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
	}

	.record-section__facts {
		margin-top: 0.75rem;
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(16rem, 1fr));
		gap: 0.625rem 1.25rem;
	}

	.record-section__fact-value {
		margin: 0.25rem 0 0;
	}

	/* ADB diff table — quiet rows, washed rows are the findings */
	.diff {
		margin-top: 0.75rem;
		width: 100%;
		border-collapse: collapse;
		font-size: 0.875rem;
	}

	.diff th,
	.diff td {
		padding: 0.5rem 0.75rem;
		text-align: left;
		vertical-align: top;
		border-bottom: 1px solid var(--border-subtle);
	}

	.diff thead th {
		font-size: 0.7rem;
		font-weight: 600;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-muted);
	}

	.diff__label {
		width: 9rem;
		font-size: 0.7rem;
		font-weight: 600;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-muted);
	}

	.diff__col {
		min-width: 10rem;
		color: var(--text);
		overflow-wrap: anywhere;
	}

	.diff__row--differs .diff__col,
	.diff__row--differs .diff__label {
		background: var(--provenance-bg);
	}

	.diff__row--differs .diff__label {
		color: var(--text-secondary);
	}

	.diff__tag {
		display: inline-block;
		margin-left: 0.5rem;
		padding: 0.0625rem 0.375rem;
		font-size: 0.6875rem;
		font-weight: 600;
		letter-spacing: 0.04em;
		text-transform: uppercase;
		color: var(--provenance);
		background: var(--provenance-bg);
		border: 1px solid var(--provenance-border);
		border-radius: var(--radius-sm);
		white-space: nowrap;
	}

	/* Recorded activity — one entry per run or record change */
	.joblist {
		margin: 0.75rem 0 0;
		padding: 0;
		list-style: none;
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
	}

	.joblist__item {
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		padding: 0.625rem 0.75rem;
		background: var(--bg);
	}

	.joblist__head {
		display: flex;
		align-items: center;
		gap: 0.75rem;
		flex-wrap: wrap;
	}

	.joblist__state {
		display: flex;
		align-items: center;
		flex-wrap: wrap;
		gap: 0.5rem;
	}

	.joblist__id {
		font-size: 0.75rem;
		color: var(--text-muted);
	}

	.joblist__times {
		display: flex;
		flex-wrap: wrap;
		gap: 0.375rem 1.25rem;
		margin: 0.5rem 0 0;
		font-size: 0.8rem;
		color: var(--text-secondary);
	}

	.joblist__time {
		display: flex;
		align-items: baseline;
		gap: 0.4rem;
	}

	.joblist__time dt {
		font-size: 0.7rem;
		font-weight: 600;
		letter-spacing: 0.04em;
		text-transform: uppercase;
		color: var(--text-muted);
	}

	.joblist__time dd {
		margin: 0;
		font-variant-numeric: tabular-nums;
	}

	.joblist__error {
		margin: 0.375rem 0 0;
		font-size: 0.85rem;
		color: var(--state-red);
	}

	.joblist__detail {
		margin: 0.375rem 0 0;
		font-size: 0.85rem;
		color: var(--text-secondary);
		overflow-wrap: anywhere;
	}

	.joblist__file {
		margin: 0.375rem 0 0;
		display: flex;
		align-items: baseline;
		gap: 0.75rem;
		flex-wrap: wrap;
	}

	.joblist__path {
		font-size: 0.75rem;
		color: var(--text-secondary);
		overflow-wrap: anywhere;
	}

	.joblist__log {
		margin-top: 0.5rem;
	}

	.joblist__log summary {
		cursor: pointer;
		font-size: 0.8rem;
		font-weight: 600;
		color: var(--text-secondary);
		padding: 0.375rem 0;
		user-select: none;
	}

	.joblist__log summary:hover {
		color: var(--text);
	}

	.joblist__log-pre {
		margin: 0;
		padding: 0.625rem 0.75rem;
		background: var(--surface);
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		font-size: 0.75rem;
		line-height: 1.5;
		color: var(--text-secondary);
		white-space: pre-wrap;
		word-break: break-word;
		max-height: 18rem;
		overflow-y: auto;
	}

	/* ── Re-process dialog content ──────────────────────────────── */
	.reprocess {
		display: flex;
		flex-direction: column;
		gap: 0.875rem;
	}

	.reprocess__book {
		margin: 0;
		font-size: 0.9375rem;
		font-weight: 600;
		line-height: 1.35;
		letter-spacing: -0.01em;
		color: var(--text);
		text-wrap: balance;
	}

	.reprocess__intro {
		margin: 0;
		max-width: 60ch;
		font-size: 0.875rem;
		line-height: 1.55;
		color: var(--text-secondary);
		text-wrap: pretty;
	}

	/* File check — the first answer the operator needs */
	.reprocess__checking {
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
		padding: 0.5rem 0;
	}

	.reprocess__ready {
		display: flex;
		flex-direction: column;
		gap: 0.125rem;
	}

	.reprocess__ready-line {
		margin: 0;
		display: flex;
		align-items: center;
		gap: 0.375rem;
		font-size: 0.8125rem;
		font-weight: 600;
		color: var(--state-green);
	}

	.reprocess__ready-detail {
		margin: 0;
		padding-left: 1.25rem;
		font-size: 0.75rem;
		line-height: 1.45;
		color: var(--text-muted);
	}

	.reprocess__alert-lead {
		margin: 0;
		font-weight: 600;
	}

	.reprocess__missing {
		margin: 0.375rem 0 0;
		padding-left: 1.1rem;
		font-size: 0.75rem;
		line-height: 1.5;
	}

	.reprocess__missing code,
	.reprocess__alert-help code {
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		overflow-wrap: anywhere;
	}

	.reprocess__alert-help {
		margin: 0.5rem 0 0;
		font-size: 0.75rem;
		line-height: 1.5;
		color: var(--text-secondary);
	}

	/* Last-run facts — the record meta's label-over-value grammar, stacked
	 * so a long date or path never breaks into three columns of fragments. */
	.reprocess__facts {
		margin: 0;
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
	}

	.reprocess__fact dt {
		font-size: 0.7rem;
		font-weight: 600;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-muted);
	}

	.reprocess__fact dd {
		margin: 0.125rem 0 0;
		font-size: 0.8125rem;
		color: var(--text-secondary);
	}

	.reprocess__dest {
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		font-size: 0.75rem;
		line-height: 1.5;
		overflow-wrap: anywhere;
	}

	.reprocess__destination {
		display: flex;
		flex-direction: column;
		gap: 0.75rem;
		margin-top: 0.25rem;
		padding-top: 0.875rem;
		border-top: 1px solid var(--border-subtle);
	}

	.reprocess__section-title {
		margin: 0;
		font-size: 0.8rem;
		font-weight: 700;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-secondary);
	}

	.reprocess__field {
		display: flex;
		flex-direction: column;
		gap: 0.25rem;
	}

	.reprocess__label {
		font-size: 0.8rem;
		font-weight: 600;
		color: var(--text-secondary);
	}

	.reprocess__input-row {
		display: flex;
		flex-wrap: wrap;
		align-items: flex-start;
		gap: 0.5rem;
	}

	.reprocess__input-row input {
		flex: 1 1 12rem;
		width: auto;
		min-width: 0;
	}

	/* Optional format override — a disclosure, closed until the operator
	 * wants the builder. The summary still names the effective format. */
	.reprocess__disclosure {
		border: 1px solid var(--border-subtle);
		border-radius: var(--radius-sm);
		background: var(--bg-panel);
	}

	.reprocess__disclosure--invalid {
		border-color: var(--state-red-border);
	}

	.reprocess__disclosure-summary {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 0.375rem 0.5rem;
		min-height: 2.75rem;
		padding: 0.5rem 0.75rem;
		border-radius: var(--radius-sm);
		cursor: pointer;
		list-style: none;
	}

	.reprocess__disclosure-summary::-webkit-details-marker {
		display: none;
	}

	.reprocess__disclosure-summary:hover {
		background: var(--surface-hover);
	}

	.reprocess__disclosure-state {
		font-size: 0.6875rem;
		font-weight: 600;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--text-muted);
		white-space: nowrap;
	}

	.reprocess__disclosure-state--error {
		color: var(--state-red);
	}

	.reprocess__disclosure-value {
		flex: 1 1 8rem;
		min-width: 0;
		margin-left: auto;
		font-family: ui-monospace, 'Cascadia Code', 'JetBrains Mono', 'Fira Code', 'SF Mono', 'Consolas', monospace;
		font-size: 0.75rem;
		color: var(--text-secondary);
		text-align: right;
		overflow-wrap: anywhere;
	}

	.reprocess__disclosure-icon {
		display: inline-flex;
		align-items: center;
		flex-shrink: 0;
		color: var(--text-muted);
		transition: transform var(--duration-fast) var(--ease-out);
	}

	.reprocess__disclosure[open] .reprocess__disclosure-icon {
		transform: rotate(180deg);
	}

	.reprocess__disclosure-body {
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
		padding: 0.75rem;
		border-top: 1px solid var(--border-subtle);
	}

	@media (prefers-reduced-motion: reduce) {
		.reprocess__disclosure-icon {
			transition: none;
		}
	}

	.reprocess__help {
		margin: 0;
		font-size: 0.75rem;
		line-height: 1.45;
		color: var(--text-muted);
		text-wrap: pretty;
	}

	.reprocess__field-error {
		margin: 0;
		font-size: 0.75rem;
		font-weight: 500;
		line-height: 1.45;
		color: var(--state-red);
	}
</style>
