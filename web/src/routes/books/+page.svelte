<script lang="ts">
	import { ApiError, get, post, put, del } from '#lib/api.js';
	import { goto } from '$app/navigation';
	import { page as pageStore } from '$app/state';
	import type { BooksListResponse, BookWithPeople, JobsListResponse, OutputProfile, OutputProfilesResponse, ProcessingResponse } from '#lib/types.js';
	import { PageHeader, StatusBadge, Skeleton, EmptyState, Alert, ErrorDetail, Button, CoverArt, OutputProfileSelector, RemoveBooksDialog, Modal } from '#lib/components/index.js';
	import UpgradeReviewModal from '../process/UpgradeReviewModal.svelte';
	import type { ComponentProps } from 'svelte';
	import { formatRuntime } from '#lib/types.js';
	import { delayedLoad, type DelayedLoadState } from '#lib/delayedLoad.svelte.js';
	import { toCleanedError, type CleanedAdbError } from '#lib/adbError.js';
	import { createBookSelection } from '#lib/bookSelection.svelte.js';
	import { partitionForRemoval, activeJobBookIds } from '#lib/removeGuard.js';
	import { fetchInChunks } from '#lib/fetchInChunks.js';
	import { criteriaChanged } from '#lib/bulkCriteria.js';
	import { bulkErrorRetryDispatch, staleBulkErrorRematchIds, type BulkErrorAction } from '#lib/staleBulkError.js';
	import { recordQueuedJobs } from '#lib/queueSession.js';

	const limit = 20;
	const filters: { value: string; label: string }[] = [
		{ value: 'all', label: 'All' },
		{ value: 'pending', label: 'Pending' },
		{ value: 'matched', label: 'Matched' },
		{ value: 'processing', label: 'Processing' },
		{ value: 'done', label: 'Done' },
		{ value: 'error', label: 'Error' },
	];

	let filter = $state('all');
	let currentPage = $state(0);
	let q = $state('');
	// Monotonic criteria generation: bumped on EVERY selection-invalidating
	// filter/search change, even one that later returns to the original
	// value. A value comparison (criteriaChanged) cannot see the round trip
	// — the selection was already cleared mid-flight — so an in-flight bulk
	// write must be invalidated by generation, not by the criteria values.
	let criteriaGen = $state(0);
	let response = $state<BooksListResponse | null>(null);
	const dl: DelayedLoadState = delayedLoad({ delay: 200 });

	const validFilters = new Set(filters.map((item) => item.value));

	let searchInput = $state<HTMLInputElement | null>(null);
	// Uncontrolled-style input value; the debounce below commits it to `q`.
	let inputValue = $state('');

	// Selection model: a "select all matching" baseline (the server-capped
	// ID list) plus row-level edits layered on top of it.
	//   effective selection = (baseline − excluded) ∪ added
	const selection = createBookSelection();
	let selectingAll = $state(false);
	let selectAllControl = $state<HTMLInputElement | null>(null);
	// Which bulk operation is running (its button shows progress); null = idle.
	let bulkActing = $state<null | 'requeue' | 'done' | 'remove' | 'rematch'>(null);
	// Books finished by the running sequential loop — shown as "n of m".
	let bulkProgress = $state(0);
	// Total books in the running loop, captured when it starts: the live
	// selection shrinks as rows land, so the denominator must not track it.
	let bulkTotal = $state(0);
	// Short-lived success line after a completed bulk operation.
	let bulkSuccess = $state<string | null>(null);
	let successTimer: ReturnType<typeof setTimeout> | null = null;
	let bulkError = $state<CleanedAdbError | null>(null);
	// Which operation produced bulkError, so Retry re-runs the right one.
	// 'confirm' = the pre-confirmation title fetch failed; the deletion
	// itself never ran, so Retry rebuilds the confirmation list.
	let bulkErrorAction = $state<BulkErrorAction>('select');
	// Removal confirmation dialog.
	let confirmRemoveOpen = $state(false);
	let removeList = $state<BookWithPeople[]>([]);
	let removeListLoading = $state(false);
	// Selected books the dialog will NOT delete because a processing job owns
	// them. The server refuses such a delete anyway (409); excluding them here
	// keeps the confirmation list honest instead of failing mid-loop.
	let removeSkipped = $state<BookWithPeople[]>([]);
	// Monotonic identity of the CURRENT openRemoveConfirm() invocation: every
	// async continuation checks it before touching the dialog, its list, or
	// the loading flag, so a superseded request is a no-op instead of closing
	// or clearing the dialog a newer invocation just opened.
	let removeRequestSeq = 0;
	// Re-match confirmation dialog.
	let confirmRematchOpen = $state(false);
	let rematchList = $state<BookWithPeople[]>([]);
	let rematchListLoading = $state(false);
	let rematchSkipped = $state<BookWithPeople[]>([]);
	// The books the CURRENT confirmation settled on. Retry (bulkRematch) may
	// only re-run these: books the user unchecked since the confirmation
	// were never confirmed, so the intersection with the live selection
	// decides the retry set — never a newly selected book.
	let rematchConfirmedIds = $state<number[]>([]);
	// Confirmation version: bumped on every open and every Cancel. openRematchConfirm's
	// async responses are tagged with the version at dispatch and applied only
	// while it is still current — a slower earlier request cannot overwrite a newer
	// dialog's list, and a Cancelled dialog's request cannot repopulate it.
	let rematchConfirmVersion = 0;
	let profiles = $state<OutputProfile[]>([]);
	let profilesError = $state<string | null>(null);
	// null = "Global settings"; set only when the user picks a saved profile.
	let selectedProfileId = $state<number | null>(null);

	// Existing-media review for a bulk requeue: a collision response carries
	// the review instead of jobs, so the batch must open the same Replace /
	// Keep both / Skip dialog the queue page uses (C09).
	type UpgradeReviewModel = NonNullable<ComponentProps<typeof UpgradeReviewModal>['review']>;
	type UpgradeReviewDecision = NonNullable<ComponentProps<typeof UpgradeReviewModal>['decisions']>[number];
	let upgradeReviewOpen = $state(false);
	let upgradeReview = $state<UpgradeReviewModel | null>(null);
	let upgradeReviewDecisions = $state<UpgradeReviewDecision[]>([]);
	// The criteria generation the review was opened under: a filter/search
	// change bumps criteriaGen and clears the selection, so a review whose
	// captured payload belongs to the OLD criteria must not be confirmable
	// against the NEW one (its confirmation would submit the old selection
	// and profile). null = no criteria binding (a re-review of a response
	// that already queued jobs keeps the current generation).
	let upgradeReviewRequest = $state<{ payload: Record<string, unknown>; criteriaGen: number } | null>(null);
	let upgradeReviewError = $state<string | null>(null);
	const upgradeReviewUnreviewedCount = $derived.by(() => {
		if (!upgradeReview) return 0;
		const reviewed = new Set(upgradeReview.books.map((entry) => entry.book_id));
		return upgradeReview.queueable_book_ids.filter((id) => !reviewed.has(id)).length;
	});

	function openUpgradeReview(
		review: UpgradeReviewModel,
		payload: Record<string, unknown>,
		error: string | null = null,
		criteriaGenAtOpen: number | null = null
	) {
		upgradeReview = review;
		upgradeReviewRequest = { payload, criteriaGen: criteriaGenAtOpen ?? criteriaGen };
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

	// The modal's Cancel: closing without queuing discards the review token,
	// so the batch is simply not queued (bulkRequeue can re-run it).
	function cancelUpgradeReview() {
		clearUpgradeReview();
	}

	async function confirmUpgradeReview(decisions: UpgradeReviewDecision[]) {
		const request = upgradeReviewRequest;
		const review = upgradeReview;
		if (!request || !review) return;
		// A criteria change (filter/search) between opening the review and
		// confirming it invalidated the captured selection: the confirmation
		// would submit the OLD payload against the NEW criteria. Discard the
		// stale review instead of confirming it.
		if (criteriaGen !== request.criteriaGen) {
			clearUpgradeReview();
			return;
		}
		// Keep the modal busy for the whole confirmation POST so Cancel stays
		// disabled while the server commits the batch, matching the record
		// page's pattern (N04). bulkRequeue's finally clears bulkActing before
		// this runs, so the busy state must be set here for the POST duration.
		bulkActing = 'requeue';
		upgradeReviewError = null;
		try {
			const response = await post<ProcessingResponse & { upgrade_review?: UpgradeReviewModel }>('/process', {
				...request.payload,
				upgrade_review_token: review.token,
				upgrade_decisions: decisions
			});
			if (response.upgrade_review) {
				openUpgradeReview(
					response.upgrade_review,
					request.payload,
					'Existing media changed during review. Check the updated details before continuing.',
					request.criteriaGen
				);
				return;
			}
			// A confirmation that skipped EVERY book returns successfully
			// with zero jobs: there is nothing queued to follow, so the
			// handler must not navigate to /process (the queue page would
			// show an empty run the operator never started). Clear the
			// review and stay on the list.
			if (response.jobs.length === 0) {
				clearUpgradeReview();
				return;
			}
			recordQueuedJobs(response.jobs.map((job) => job.id));
			clearUpgradeReview();
			selectedProfileId = null;
			await goto('/process');
		} catch (e) {
			upgradeReviewError = toCleanedError(e).message;
		} finally {
			bulkActing = null;
		}
	}

	async function loadProfiles() {
		// Independent of the catalog load: a profile-list failure must not
		// fail the page; the selector simply offers Global settings only.
		try {
			const res = await get<OutputProfilesResponse>('/output-profiles');
			profiles = res.profiles || [];
			profilesError = null;
		} catch {
			profilesError = 'Saved profiles unavailable — queuing uses global settings.';
		}
	}
	function normalizedFilter(value: string | null): string {
		return value && validFilters.has(value) ? value : 'all';
	}

	function normalizedPage(value: string | null): number {
		const parsed = Number(value);
		return Number.isInteger(parsed) && parsed >= 0 ? parsed : 0;
	}

	function updateUrl(nextFilter: string, nextPage: number, nextQ?: string) {
		const params = new URLSearchParams(pageStore.url.search);
		if (nextFilter === 'all') params.delete('status');
		else params.set('status', nextFilter);
		if (nextPage > 0) params.set('page', String(nextPage));
		else params.delete('page');
		if (nextQ !== undefined) {
			if (nextQ) params.set('q', nextQ);
			else params.delete('q');
		}
		const query = params.toString();
		void goto(`/books${query ? `?${query}` : ''}`, {
			replace: true,
			reset: false
		});
	}

	function buildBooksQuery(extra = '') {
		const params = new URLSearchParams();
		if (filter !== 'all') params.set('status', filter);
		if (q) params.set('q', q);
		params.set('page', String(currentPage));
		params.set('limit', String(limit));
		return `/books?${params.toString()}${extra}`;
	}

	async function loadBooks() {
		void loadProfiles();
		await dl.run(async () => {
			const nextResponse = await get<BooksListResponse>(buildBooksQuery());
			const lastPage = Math.max(0, Math.ceil(nextResponse.total / limit) - 1);
			if (currentPage > lastPage) {
				currentPage = lastPage;
				updateUrl(filter, lastPage);
				return;
			}
			response = nextResponse;
		});
	}

	function setFilter(value: string) {
		filter = normalizedFilter(value);
		currentPage = 0;
		criteriaGen++; // A new filter redefines "all matching" — the old selection is stale.
		clearSelection();
		updateUrl(filter, 0);
	}

	function setPage(nextPage: number) {
		currentPage = Math.max(0, Math.min(nextPage, totalPages - 1));
		updateUrl(filter, currentPage);
	}

	// Debounced search — plain timer in the input handler (not a reactive
	// effect, so it can't be re-armed by state churn). Fires 300ms after the
	// user stops typing: commit q, reset the page, and drive the ?q= nav.
	let searchTimer: ReturnType<typeof setTimeout> | null = null;
	function onSearchInput() {
		if (searchTimer) clearTimeout(searchTimer);
		searchTimer = setTimeout(() => {
			const next = inputValue.trim();
			if (next === q) return;
			q = next;
			currentPage = 0;
			criteriaGen++; // A new query redefines "all matching" — the old selection is stale.
			clearSelection();
			updateUrl(filter, 0, next);
		}, 300);
	}
	$effect(() => () => {
		if (searchTimer) clearTimeout(searchTimer);
	});

	// Select all matching books for the current filter + search
	async function selectAllMatching() {
		selectingAll = true;
		bulkError = null;
		// Snapshot the request criteria: a filter/search change while the
		// request is in flight clears the selection, and restoring this
		// response afterwards would resurrect IDs that no longer match.
		const requestedFilter = filter;
		const requestedQ = q;
		// The generation, not the values: a round trip (change then restore
		// to the original) clears the selection mid-flight but reads as
		// "unchanged" to a value comparison, so the generation is the only
		// signal that the baseline is stale.
		const requestedGen = criteriaGen;
		try {
			const params = new URLSearchParams();
			if (requestedFilter !== 'all') params.set('status', requestedFilter);
			if (requestedQ) params.set('q', requestedQ);
			params.set('all_ids', '1');
			const res = await get<{ ids: number[]; total: number; truncated: boolean }>(`/books?${params.toString()}`);
			if (criteriaGen !== requestedGen) return;
			if (!res || !Array.isArray(res.ids)) throw new Error('Could not load matching book IDs.');
			// The server caps the all_ids payload: total/truncated make the
			// cut explicit so the UI never treats a capped list as the whole
			// matching set (finding: F21).
			selection.applyBaseline(new Set(res.ids), res.total ?? res.ids.length, Boolean(res.truncated));
		} catch (e) {
			if (criteriaGen !== requestedGen) return;
			bulkError = toCleanedError(e);
			// Retry re-runs the select-all that just failed, not the previous
			// bulk operation (e.g. a failed requeue) whose action it would
			// otherwise inherit.
			bulkErrorAction = 'select';
			selection.dropBaseline();
		} finally {
			selectingAll = false;
			selectAllOptimistic = null;
		}
	}

	function deselectAllMatching() {
		if (!selection.ids) return;
		bulkError = null;
		selection.deselectAll();
	}

	function clearSelection() {
		selection.clear();
		bulkError = null;
		selectedProfileId = null; // The batch it applied to no longer exists.
		// The criteria changed: close any removal confirmation and discard
		// its list, even one that is still resolving (removeListLoading) or
		// one that survived a partial failure while loadBooks() was pending.
		// A list whose criteria no longer holds must never be confirmable.
		if (confirmRemoveOpen || removeListLoading) {
			confirmRemoveOpen = false;
			removeList = [];
			removeSkipped = [];
		}
		// Same rule for the upgrade review: a review whose captured payload
		// belongs to the old criteria must not stay confirmable against the
		// new one (its confirmation would submit the old selection and
		// profile). Close it; the operator re-runs the batch under the new
		// criteria.
		if (upgradeReviewOpen) clearUpgradeReview();
	}

	// Count of selected books across the WHOLE matching set (not just the
	// visible page) — the size the bulk requeue, mark-done, and remove
	// operations will each actually send.
	const selectedCount = $derived.by(() => selection.countSelected());

	// The select-all checkbox's visible state: checked when every matching
	// book is selected (including off-page books), indeterminate otherwise.
	const selectAllChecked = $derived(
		response !== null && response.total > 0 && selectedCount === response.total
	);
	const selectAllIndeterminate = $derived(selectedCount > 0 && !selectAllChecked);
	// While a select-all request is in flight, the derived state above has
	// not moved yet; keep the tick on the side the operator clicked so a
	// slow response does not visibly revert the checkbox.
	let selectAllOptimistic = $state<boolean | null>(null);
	const selectAllBoxChecked = $derived(
		selectingAll && selectAllOptimistic !== null ? selectAllOptimistic : selectAllChecked
	);
	// The selector's summary row (profile picked, or the list unavailable)
	// is what breaks the control row onto two lines; the bar's alignment
	// switches on the same condition.
	const profileSummaryVisible = $derived(selectedProfileId !== null || profilesError !== null);

	$effect(() => {
		if (selectAllControl) {
			// While a select-all request is in flight the tick shows the
			// optimistic state; a stale partial selection must not dash it.
			selectAllControl.indeterminate = !selectingAll && selectAllIndeterminate;
		}
	});

	// Toolbar select-all control: checked → the whole matching set;
	// unchecked with a partial selection → deselect everything; unchecked
	// with none selected → select all again (tri-state).
	function onselectAllChange(event: Event) {
		const checked = (event.currentTarget as HTMLInputElement).checked;
		bulkError = null;
		if (checked) {
			if (!selection.ids) {
				// Fresh select-all: the tick stays optimistically on until
				// the response lands (or the optimistic null resets it).
				selectAllOptimistic = true;
				void selectAllMatching();
			} else {
				selection.clearRowEdits();
				selectAllOptimistic = null;
			}
		} else {
			// Unchecked: the box only renders checked/indeterminate when
			// selectedCount > 0, so an uncheck always deselects a non-empty
			// selection. (A "nothing selected" uncheck is unreachable.)
			deselectAllMatching();
			selection.clearRowEdits();
			selectAllOptimistic = null;
		}
	}

	// The book IDs a bulk operation will send — the effective selection.
	function effectiveSelectedIds(): number[] {
		return selection.effectiveSelectedIds();
	}

	function showBulkSuccess(message: string) {
		bulkSuccess = message;
		if (successTimer) clearTimeout(successTimer);
		successTimer = setTimeout(() => (bulkSuccess = null), 4000);
	}
	$effect(() => () => {
		if (successTimer) clearTimeout(successTimer);
	});

	// A filter/search change is a stale-selection signal for EVERY bulk
	// operation, so all of them share this early-exit pattern: a request that
	// outlives the criteria that created it is discarded, never applied.

	async function bulkRequeue() {
		if (selectedCount === 0) return;
		bulkActing = 'requeue';
		bulkError = null;
		bulkSuccess = null;
		// Criteria generation: the captured ids belong to the filter/search
		// state at dispatch time. If a request outlives that state (a
		// filter/search change cleared the selection mid-flight), the
		// dispatch must be discarded, not applied to stale ids. The
		// generation (not the values) is the signal: a round trip that
		// restores the original criteria still bumped it.
		const requestedGen = criteriaGen;
		try {
			const ids = effectiveSelectedIds();
			// Snapshot with the ids: clearSelection() (filter/search change)
			// nulls selectedProfileId mid-await, which would drop the pick.
			const profileId = selectedProfileId;
			// One POST whose src_dirs are parallel to book_ids: each book
			// requeues from its own recorded source path, fetched per book.
			// Capped at 16 in flight (fetchInChunks preserves input order,
			// which the parallel src_dirs require).
			const books = await fetchInChunks(ids.map((id) => () => get<BookWithPeople>(`/books/${id}`)), 16);
			// A criteria change mid-fetch cleared the visible selection: the
			// captured ids no longer represent what the user sees, so the
			// batch must not be dispatched.
			if (criteriaGen !== requestedGen) return;
			const payload: { book_ids: number[]; src_dirs: string[]; output_profile_id?: number } = {
				book_ids: ids,
				src_dirs: books.map((b) => b.src_path),
			};
			if (profileId !== null) payload.output_profile_id = profileId;
			const response = await post<ProcessingResponse & { upgrade_review?: UpgradeReviewModel }>('/process', payload);
			// With indexing enabled a collision returns the review instead
			// of jobs: open it instead of dropping the token and navigating
			// away (C09). The review carries the criteria generation it was
			// opened under: a filter/search change while the POST was
			// pending bumped criteriaGen, and the old review must not be
			// confirmable against the new selection (its confirmation would
			// submit the old payload). A response that already queued jobs
			// (no review) keeps the normal handling.
			if (response.upgrade_review) {
				if (criteriaGen !== requestedGen) return;
				openUpgradeReview(response.upgrade_review, payload, null, requestedGen);
				return;
			}
			// This tab session queued the batch: the queue page's banner
			// may announce its result once the run finishes.
			recordQueuedJobs(response.jobs.map((job) => job.id));
			selectedProfileId = null; // Batch queued with this choice; back to Global settings.
			await goto('/process');
		} catch (e) {
			bulkError = toCleanedError(e);
			bulkErrorAction = 'requeue'; // Retry re-runs the requeue, not a select-all.
		} finally {
			bulkActing = null;
		}
	}

	// Mark the selection done: one PUT per book, sequential so a mid-way
	// failure leaves a coherent "n of m" and the survivors selected.
	async function bulkMarkDone() {
		const ids = effectiveSelectedIds();
		if (ids.length === 0) return;
		bulkActing = 'done';
		bulkError = null;
		bulkSuccess = null;
		bulkProgress = 0;
		bulkTotal = ids.length;
		// The generation, not the values: a round trip that restores the
		// original criteria still bumped it and cleared the selection.
		const requestedGen = criteriaGen;
		let failed: CleanedAdbError | null = null;
		let done = 0;
		// True once a filter/search change lands between PUTs: the captured
		// ids belong to the previous criteria, so no further book may be
		// marked done.
		let stale = false;
		try {
			for (const id of ids) {
				if (criteriaGen !== requestedGen) {
					stale = true;
					break;
				}
				try {
					await put(`/books/${id}`, { status: 'done' });
					done++;
				} catch (e) {
					failed = toCleanedError(e);
					break;
				}
				bulkProgress = done;
				// Drop the finished books from the live view as they land so the
				// counts and washes move one row at a time.
				selection.pruneSelectionId(id);
			}
			if (!stale && criteriaGen === requestedGen) {
				// Per-book PUTs do not refresh the list response: pull the
				// catalog again so status badges, totals, and pagination match
				// (partial success included — the re-fetch sees what landed).
				await loadBooks();
				if (failed) {
					bulkError = failed;
					bulkErrorAction = 'done';
				} else {
					showBulkSuccess(`${done} book${done === 1 ? '' : 's'} marked as done.`);
					// Nothing matching is left in the selection — collapse the bar.
					if (selectedCount === 0) clearSelection();
				}
			}
			// A criteria change already reloaded the catalog via the URL $effect;
			// its stale-results guard suppresses only the messaging above.
		} finally {
			bulkActing = null;
		}
	}

	// Removal is confirm-gated: open the dialog, then run it on confirm.
	async function openRemoveConfirm() {
		const ids = effectiveSelectedIds();
		if (ids.length === 0) return;
		// The criteria generation the confirmation list is captured under:
		// a criteria change mid-fetch bumps criteriaGen and clears the
		// selection, so the resolved list belongs to the old criteria and
		// must be discarded instead of being confirmable against the NEW
		// generation.
		const requestedGen = criteriaGen;
		// This invocation's identity: a second Remove click (or an alert
		// Retry while a confirmation list is still resolving) supersedes it —
		// every continuation below checks removeRequestSeq before mutating
		// the dialog, the list, the error, or the loading flag, so only the
		// LATEST invocation may write them and an older request is a no-op.
		const requestSeq = ++removeRequestSeq;
		confirmRemoveOpen = true;
		removeListLoading = true;
		removeList = [];
		removeSkipped = [];
		try {
			// Titles for the confirmation list; the delete below uses the ids.
			// Rows already on the current page come from the list response —
			// only off-page ids need a fetch, and a select-all can leave
			// ~1,000 of them, so the fan-out is capped at 16 in flight.
			const known = new Map(
				(response?.books ?? []).map((b) => [b.id, b] as [number, BookWithPeople]),
			);
			const missingIds = ids.filter((id) => !known.has(id));
			const missing = await fetchInChunks(missingIds.map((id) => () => get<BookWithPeople>(`/books/${id}`)), 16);
			for (const b of missing) known.set(b.id, b);
			// A book with a queued or running job is owned by the queue until
			// that job finishes, so deleting it would orphan the worker. The
			// server refuses it too (409). Derive the set from the ACTIVE JOB
			// list, not from books.status: the status only becomes 'processing'
			// when a worker claims the job, so a book whose job is still queued
			// keeps its pre-queue status and would slip through a status test.
			// limit bounds the recent-history query; the active (queued/
			// running) set is appended in full regardless, and the
			// latest-batch aggregate is small and bounded, so limit=1 keeps
			// the payload small while still returning every in-flight job.
			// Full batch rows are fetched on demand, not here.
			const activeJobs = await get<JobsListResponse>('/jobs?limit=1');
			const { resolved, skipped } = partitionForRemoval(ids.map((id) => known.get(id)!), activeJobs.jobs);
			// A stale request (a newer confirmation superseded this one) must
			// not touch the dialog, its list, or the loading state a newer
			// invocation owns.
			if (requestSeq !== removeRequestSeq) return;
			// A criteria change landed while the list was resolving (the
			// fetches above awaited): the list belongs to the old criteria,
			// so discard it — clearSelection() already closed the dialog and
			// dropped the selection. Never confirm a list whose criteria no
			// longer holds.
			if (criteriaGen !== requestedGen) {
				confirmRemoveOpen = false;
				removeList = [];
				removeSkipped = [];
				return;
			}
			removeSkipped = skipped;
			removeList = resolved;
			if (removeList.length === 0 && skipped.length > 0) {
				// Nothing is deletable: keep the dialog closed and say why
				// rather than offering a disabled Remove button.
				confirmRemoveOpen = false;
				bulkError = {
					message: `Nothing to remove — ${skipped.length} book${skipped.length === 1 ? '' : 's'} still ${skipped.length === 1 ? 'has a' : 'have'} queued or running processing ${skipped.length === 1 ? 'job' : 'jobs'}. Cancel ${skipped.length === 1 ? 'it' : 'them'} first.`,
					raw: '',
					rateLimited: false,
					needsSettings: false
				};
				bulkErrorAction = 'confirm';
			}
		} catch (e) {
			// A superseded request must not close the dialog or set the error
			// a newer invocation owns.
			if (requestSeq !== removeRequestSeq) return;
			// Same criteria-mismatch guard as the success path: a stale
			// rejection (the dialog was already cancelled/dismissed and the
			// criteria changed) must not close anything or overwrite the
			// current error/action — the user's in-flight operation on the
			// new selection owns the surface.
			if (criteriaGen !== requestedGen) return;
			confirmRemoveOpen = false;
			bulkError = toCleanedError(e);
			// Nothing was deleted — Retry rebuilds the confirmation list
			// (openRemoveConfirm), not the deletion loop.
			bulkErrorAction = 'confirm';
		} finally {
			// Only the CURRENT invocation may clear the loading flag: an
			// older request's finally must not drop the newer one's spinner.
			if (requestSeq === removeRequestSeq) removeListLoading = false;
		}
	}

	async function bulkRemove() {
		const ids = removeList.map((b) => b.id);
		if (ids.length === 0) return;
		bulkActing = 'remove';
		bulkError = null;
		bulkSuccess = null;
		bulkProgress = 0;
		bulkTotal = removeList.length;
		// The generation, not the values: a round trip that restores the
		// original criteria still bumped it and cleared the selection.
		const requestedGen = criteriaGen;
		let failed: CleanedAdbError | null = null;
		let done = 0;
		let survivors: BookWithPeople[] = [];
		// True once a filter/search change lands between deletes: the
		// captured list belongs to the previous criteria, so no further
		// book may be removed.
		let stale = false;
		try {
			for (const book of removeList) {
				if (criteriaGen !== requestedGen) {
					stale = true;
					break;
				}
				try {
					await del(`/books/${book.id}`);
					done++;
				} catch (e) {
					failed = toCleanedError(e);
					// This book and every one after it stay selected and in
					// the list, so Retry re-runs exactly the survivors.
					survivors = removeList.slice(removeList.indexOf(book));
					break;
				}
				bulkProgress = done;
				selection.pruneSelectionId(book.id);
			}
			// A partial failure keeps the dialog open with the survivors
			// listed and the failure shown inside it (the shared-dialog
			// contract both callers use); a full success closes it. A stale
			// criteria generation closes it and discards the stale survivor
			// list — the criteria change already reloaded the catalog, so the
			// dialog must not offer the previous list for confirmation.
			if (stale || criteriaGen !== requestedGen) {
				confirmRemoveOpen = false;
				removeList = [];
			} else {
				confirmRemoveOpen = failed !== null;
				removeList = failed ? survivors : [];
			}
			removeSkipped = [];
			if (!stale && criteriaGen === requestedGen) {
				// The list response still shows the deleted rows: pull the
				// catalog again so rows, totals, and pagination match
				// (partial success included — the re-fetch sees what landed).
				await loadBooks();
				if (failed) {
					bulkError = failed;
					bulkErrorAction = 'remove';
				} else {
					showBulkSuccess(`${done} book${done === 1 ? '' : 's'} removed.`);
					if (selectedCount === 0) clearSelection();
				}
			}
			// A criteria change already reloaded the catalog via the URL $effect;
			// its stale-results guard suppresses only the messaging above.
		} finally {
			bulkActing = null;
		}
	}

	// Re-match is confirm-gated: open the dialog, then run it on confirm.
	// Same shape as removal, plus a confirmation version: the fetches below
	// are awaited twice over, so a slow earlier response must not overwrite a
	// newer dialog's list, and a Cancelled dialog's request must not
	// repopulate it. Each dispatch tags its version and applies its response
	// only while that version is still current.
	async function openRematchConfirm() {
		const ids = effectiveSelectedIds();
		if (ids.length === 0) return;
		const version = ++rematchConfirmVersion;
		// A retry re-runs this preparation, so the previous confirmation's
		// error (e.g. a failed fetch) must not linger over the new dialog —
		// bulkRematch already clears it when the run starts.
		bulkError = null;
		confirmRematchOpen = true;
		rematchListLoading = true;
		rematchList = [];
		rematchSkipped = [];
		rematchConfirmedIds = [];
		try {
			// Titles for the confirmation list; the PUT loop below uses the ids.
			// Rows already on the current page come from the list response —
			// only off-page ids need a fetch, capped at 16 in flight.
			const known = new Map(
				(response?.books ?? []).map((b) => [b.id, b] as [number, BookWithPeople]),
			);
			const missingIds = ids.filter((id) => !known.has(id));
			const missing = await fetchInChunks(missingIds.map((id) => () => get<BookWithPeople>(`/books/${id}`)), 16);
			for (const b of missing) known.set(b.id, b);
			// Books with a queued or running job are owned by the queue until
			// that job finishes. Derive the set from the ACTIVE JOB list, not
			// from books.status (same rule as removal).
			const activeJobs = await get<JobsListResponse>('/jobs?limit=1');
			// A newer open or a Cancel replaced this request: apply nothing.
			if (version !== rematchConfirmVersion) return;
			const { resolved, skipped } = partitionForRemoval(ids.map((id) => known.get(id)!), activeJobs.jobs);
			rematchSkipped = skipped;
			rematchList = resolved;
			rematchConfirmedIds = resolved.map((b) => b.id);
			if (rematchList.length === 0 && skipped.length > 0) {
				confirmRematchOpen = false;
				bulkError = {
					message: `Nothing to re-match — ${skipped.length} book${skipped.length === 1 ? '' : 's'} still ${skipped.length === 1 ? 'has a' : 'have'} queued or running processing ${skipped.length === 1 ? 'job' : 'jobs'}. Cancel ${skipped.length === 1 ? 'it' : 'them'} first.`,
					raw: '',
					rateLimited: false,
					needsSettings: false
				};
				bulkErrorAction = 'confirm-rematch';
			}
		} catch (e) {
			if (version !== rematchConfirmVersion) return;
			confirmRematchOpen = false;
			bulkError = toCleanedError(e);
			bulkErrorAction = 'confirm-rematch';
		} finally {
			if (version === rematchConfirmVersion) rematchListLoading = false;
		}
	}

	// Dialog Cancel: close and invalidate the current confirmation. The
	// version bump makes an in-flight preparation's response a no-op — a
	// Cancelled dialog must not come back populated by its late list.
	function cancelRematchConfirm() {
		confirmRematchOpen = false;
		rematchConfirmVersion++;
	}

	// Close the confirmation dialog when criteria change (filter/search).
	// A criteria change clears the selection and invalidates the confirmation's
	// list; the dialog must not stay open with a stale list that Confirm would
	// still send to the loop.
	let lastCriteriaGenForConfirm = $state(0);
	$effect(() => {
		if (confirmRematchOpen && criteriaGen !== lastCriteriaGenForConfirm) {
			confirmRematchOpen = false;
			rematchConfirmVersion++;
		}
		lastCriteriaGenForConfirm = criteriaGen;
	});

	// Send the selection back to Match: one PUT per book, sequential so a
	// mid-way failure leaves a coherent "n of m" and the survivors selected.
	// The confirmed list is snapshotted before the first await, so a slow
	// re-confirmation that replaced rematchList afterwards cannot swap the
	// books the loop PUTs.
	//
	// confirmedIds defaults to the confirmation's own list; the Alert Retry
	// passes the intersection with the live selection instead, so an uncheck
	// since the confirmation drops its book and a new check adds nothing.
	async function bulkRematch(confirmedIds?: number[]) {
		const confirmed = confirmedIds
			? confirmedIds.map((id) => rematchList.find((b) => b.id === id)).filter((b): b is BookWithPeople => Boolean(b))
			: rematchList;
		if (confirmed.length === 0) {
			// An empty intersection means the whole confirmation was unchecked:
			// the dialog has nothing to send, so close it and clear the error
			// bar rather than park a Retry that re-runs nothing.
			confirmRematchOpen = false;
			bulkError = null;
			bulkErrorAction = 'select';
			return;
		}
		bulkActing = 'rematch';
		bulkError = null;
		bulkSuccess = null;
		bulkProgress = 0;
		bulkTotal = confirmed.length;
		const requestedGen = criteriaGen;
		let failed: CleanedAdbError | null = null;
		let done = 0;
		let skippedBooks: BookWithPeople[] = [];
		let survivors: BookWithPeople[] = [];
		let stale = false;
		try {
			// TOCTOU guard: the dialog's skip set was computed at open time, but
			// a job can be enqueued between the open and the loop (another tab).
			// The status PUT refuses a book whose job is queued or running
			// (409), so re-check the active set first and skip those books
			// rather than failing mid-loop. Skipped books stay selected (no
			// pruneSelectionId), so they remain in the selection and the bar
			// for a later retry.
			let inFlight: Set<number>;
			try {
				const activeJobs = await get<JobsListResponse>('/jobs?limit=1');
				inFlight = activeJobBookIds(activeJobs.jobs);
			} catch (e) {
				// The criteria may have changed during the fetch: its URL
				// effect already reloaded the catalog, so the stale error
				// below would be published over a view that no longer exists.
				if (criteriaGen !== requestedGen) {
					stale = true;
				} else {
					bulkError = toCleanedError(e);
					bulkErrorAction = 'rematch';
					confirmRematchOpen = false;
				}
				return;
			}
			for (const book of confirmed) {
				if (criteriaGen !== requestedGen) {
					stale = true;
					break;
				}
				if (inFlight.has(book.id)) {
					skippedBooks.push(book);
					continue;
				}
				try {
					await put(`/books/${book.id}`, { status: 'pending' });
					done++;
					bulkProgress = done;
					// Only prune when the criteria still match: a criteria
					// change during the PUT may have cleared the old selection
					// and the user may have re-selected the same book in the
					// new view. Pruning without the check would remove that
					// newer selection.
					if (criteriaGen === requestedGen) selection.pruneSelectionId(book.id);
				} catch (e) {
					// A book that gained a job between the recheck above and
					// this PUT is refused by the server's 409 guard (like the
					// delete's). It counts as a skip and stays selected (no
					// prune) — a hard error keeps the survivors (this book
					// onward) in rematchList for the Retry.
					if (e instanceof ApiError && e.status === 409) {
						skippedBooks.push(book);
					} else {
						failed = toCleanedError(e);
						// This book and every one after it stay in the list,
						// so Retry re-runs exactly the survivors.
						survivors = confirmed.slice(confirmed.indexOf(book));
						break;
					}
				}
			}
			confirmRematchOpen = false;
			rematchList = failed ? survivors : [];
			// A hard failure merges this run's in-loop skips into the saved
			// set: the survivors start at the failed book, so Retry never
			// re-runs the earlier-skipped books, and dropping them would lose
			// their selection when the retry succeeds with no new skips. Only
			// a success clears the set (the confirmation is finished).
			if (failed) {
				const savedIds = new Set(rematchSkipped.map((b) => b.id));
				rematchSkipped = [...rematchSkipped, ...skippedBooks.filter((b) => !savedIds.has(b.id))];
			}
			// A hard failure keeps the confirmed ids for the Alert Retry (the
			// retry re-runs confirmed∩selected); a successful run's
			// confirmation is finished, so its ids are dropped.
			if (!failed) rematchConfirmedIds = [];
			if (!stale && criteriaGen === requestedGen) {
				await loadBooks();
				// The criteria may have changed during the refresh: the
				// URL effect already reloaded the catalog, so the messages
				// and navigation below belong to the previous view.
				if (criteriaGen !== requestedGen) {
					stale = true;
					return;
				}
				// Count the skips AFTER the refresh: a skip the user
				// unchecked and re-checked while the refresh was pending must
				// still suppress the navigation. Intersect BOTH skip sources —
				// the saved set and this run's skips — with the live
				// selection, so a book deselected during the refresh is not
				// reported as still selected. Only a success clears the saved
				// set, so the saved ids are still the books to intersect here.
				const selectedIds = new Set(effectiveSelectedIds());
				const dialogSkipped = rematchSkipped.filter((b) => selectedIds.has(b.id)).length;
				const runSkipped = skippedBooks.filter((b) => selectedIds.has(b.id)).length;
				if (!failed) rematchSkipped = [];
				if (failed) {
					bulkError = failed;
					bulkErrorAction = 'rematch';
				} else {
					const skippedTotal = runSkipped + dialogSkipped;
					showBulkSuccess(
						`${done} book${done === 1 ? '' : 's'} sent back to Match.` +
							(skippedTotal > 0
								? ` ${skippedTotal} skipped — a processing job became active for ${skippedTotal === 1 ? 'it' : 'them'}; ${skippedTotal === 1 ? 'it' : 'they'} stay${skippedTotal === 1 ? 's' : ''} selected.`
								: '')
					);
					if (selectedCount === 0) clearSelection();
					// Stay on the catalog when either check skipped a book
					// (dialog-time or mid-loop): it remains selected for a
					// later retry, and navigating would lose the selection.
					if (skippedTotal === 0) await goto('/match');
				}
			}
		} finally {
			bulkActing = null;
		}
	}

	// Alert Retry dispatch: re-run the operation that produced the error. The
	// routing decision (clear vs. which handler) is pure — see
	// bulkErrorRetryDispatch — so the regression (a failed select-all must take
	// over a prior requeue's error) is testable without the page. Removal is
	// confirm-gated: a failed remove leaves the survivors listed for a Retry,
	// so its Retry reopens the confirmation dialog instead of deleting
	// without confirming again.
	function onBulkErrorRetry() {
		const dispatch = bulkErrorRetryDispatch(bulkErrorAction, effectiveSelectedIds().length);
		if (dispatch === 'clear') {
			bulkError = null;
			return;
		}
		if (dispatch === 'remove') {
			if (removeList.length === 0) {
				bulkError = null;
				return;
			}
			confirmRemoveOpen = true;
			return;
		}
		const handlers: Record<BulkErrorAction, () => void> = {
			select: () => void selectAllMatching(),
			requeue: () => void bulkRequeue(),
			confirm: () => void openRemoveConfirm(),
			done: () => void bulkMarkDone(),
			remove: () => void bulkRemove(),
			'confirm-rematch': () => void openRematchConfirm(),
			// Re-match re-runs the CONFIRMED books that are still selected:
			// an uncheck since the confirmation drops its book, and a new
			// check adds nothing (it was never confirmed). The wrapper keeps
			// the event argument out of bulkRematch (onclick passes it).
			rematch: () => void bulkRematch(staleBulkErrorRematchIds(rematchConfirmedIds, effectiveSelectedIds()))
		};
		handlers[dispatch]();
	}

	// Pagination jump
	let jumpValue = $state('');
	function jumpToPage() {
		const n = Number(jumpValue);
		if (!Number.isInteger(n) || n < 1) return;
		setPage(n - 1);
		jumpValue = '';
	}

	// Keyboard: j/k page, '/' focus search. Ignore inputs and open modals.
	function onKeydown(e: KeyboardEvent) {
		const target = e.target as HTMLElement | null;
		if (target) {
			const tag = target.tagName;
			if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || tag === 'DIALOG') return;
			if (target.isContentEditable) return;
		}
		if (document.querySelector('dialog[open]')) return;
		if (e.metaKey || e.ctrlKey || e.altKey) return;
		if (e.key === 'j') {
			setPage(currentPage + 1);
		} else if (e.key === 'k') {
			setPage(currentPage - 1);
		} else if (e.key === '/') {
			e.preventDefault();
			searchInput?.focus();
		}
	}

	$effect(() => {
		const nextFilter = normalizedFilter(pageStore.url.searchParams.get('status'));
		const nextPage = normalizedPage(pageStore.url.searchParams.get('page'));
		const nextQ = pageStore.url.searchParams.get('q') ?? '';
		if (criteriaChanged({ filter, q }, { filter: nextFilter, q: nextQ })) {
			// A criteria change from the URL (back/forward, deep link)
			// redefines "all matching" — drop the selection so the bar
			// cannot offer done/remove against the stale baseline.
			criteriaGen++;
			clearSelection();
		}
		if (filter !== nextFilter) filter = nextFilter;
		if (currentPage !== nextPage) currentPage = nextPage;
		if (q !== nextQ) q = nextQ;
		// Mirror the search term into the input field when the URL changes from
		// outside (back/forward, deep link). Gate on focus: while the user is
		// typing (input focused) we never touch the field, which keeps the
		// in-progress value authoritative and avoids racing the debounce nav.
		if (searchInput && document.activeElement !== searchInput && inputValue !== nextQ) {
			inputValue = nextQ;
		}
	});

	$effect(() => {
		filter;
		currentPage;
		q;
		loadBooks();
	});

	const activeFilterLabel = $derived(filters.find((item) => item.value === filter)?.label ?? 'All');
	const totalPages = $derived(response ? Math.max(1, Math.ceil(response.total / limit)) : 1);
	const startIndex = $derived(response && response.total > 0 ? currentPage * limit + 1 : 0);
	const endIndex = $derived(response ? Math.min((currentPage + 1) * limit, response.total) : 0);
</script>

<svelte:head>
	<title>Books — Bragi Books</title>
</svelte:head>

<svelte:window onkeydown={onKeydown} />

<PageHeader
	title="Books"
	description="Every book in your library, with status filters and bulk requeue, re-match, mark-as-done, and remove."
/>

{#if dl.error}
	<div class="mb-6">
		<Alert variant="error" onretry={loadBooks}>
			{dl.error.message}
			<ErrorDetail raw={dl.error.raw} needsSettings={dl.error.needsSettings} />
		</Alert>
	</div>
{/if}

<!-- ── Status filters ────────────────────────────────────────── -->
<div class="mb-6" role="group" aria-labelledby="catalog-filter-heading">
	<div class="mb-3 flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
		<h2 id="catalog-filter-heading" class="text-sm font-semibold text-[var(--text)]">Filter</h2>
		<div class="flex flex-wrap items-center gap-2">
			<input
				bind:this={searchInput}
				bind:value={inputValue}
				type="search"
				placeholder="Title or series…"
				class="min-h-11 w-full sm:w-64"
				aria-label="Search catalog"
				oninput={onSearchInput}
			/>
			{#if response && response.total > 0}
				<label
					class="flex min-h-11 cursor-pointer items-center gap-2 rounded-sm border border-[var(--border)] bg-[var(--surface)] px-3 text-sm font-medium text-[var(--text)] transition-colors hover:bg-[var(--surface-hover)]"
					class:opacity-60={selectingAll}
				>
					<input
						bind:this={selectAllControl}
						type="checkbox"
						disabled={selectingAll}
						checked={selectAllBoxChecked}
						onchange={onselectAllChange}
						aria-label={selectingAll ? 'Selecting all matching books…' : `Select all ${response.total} matching books`}
					/>
					{selectingAll ? 'Selecting…' : `Select all ${response.total}`}
				</label>
			{/if}
		</div>
	</div>
	<div class="flex flex-wrap items-center gap-2">
		{#each filters as f}
			<button
				type="button"
				class="min-h-11 rounded-sm border border-[var(--border)] bg-[var(--bg-panel)] px-3 py-2 text-sm font-medium transition-colors hover:bg-[var(--surface-hover)] hover:text-[var(--text)]"
				class:border-[var(--border-strong)]={filter === f.value}
				class:bg-[var(--surface)]={filter === f.value}
				class:text-[var(--text)]={filter === f.value}
				class:text-[var(--text-muted)]={filter !== f.value}
				onclick={() => setFilter(f.value)}
				aria-pressed={filter === f.value ? 'true' : 'false'}
			>
				{f.label}
			</button>
		{/each}
		<p class="ml-auto hidden items-center gap-1.5 text-xs text-[var(--text-muted)] sm:flex">
			Shortcuts:
			<kbd class="rounded-sm border border-[var(--border)] bg-[var(--bg-panel)] px-1.5 py-0.5 font-mono text-[11px]">/</kbd>
			search
			<kbd class="rounded-sm border border-[var(--border)] bg-[var(--bg-panel)] px-1.5 py-0.5 font-mono text-[11px]">j</kbd>
			<kbd class="rounded-sm border border-[var(--border)] bg-[var(--bg-panel)] px-1.5 py-0.5 font-mono text-[11px]">k</kbd>
			pages
		</p>
	</div>

	<!-- ── Bulk action bar ───────────────────────────────────── -->
	{#if selectedCount > 0}
		<div class="panel mt-3 p-3" role="region" aria-label="Bulk actions" aria-live="polite">
			<div class="flex flex-wrap items-start gap-3">
				<!-- Shares the controls' top edge while the profile caption
				     renders (a centered count floats in a tall block); on the
				     single-line Global-settings state it centers on the row. -->
				<p class="w-full text-sm text-[var(--text)] sm:w-auto sm:mr-auto {profileSummaryVisible ? '' : 'sm:self-center'}">
					<span class="font-mono font-semibold">{selectedCount}</span>
					{selectedCount === 1 ? 'book' : 'books'} selected
					{#if selection.truncated}
						<span class="text-xs text-[var(--state-amber)]"
							>({selectedCount} of {selection.total} matching — server cap 1,000)</span
						>
					{/if}
				</p>
				<!-- One control row: the profile pick and the actions share a
				     common top edge, so the select and buttons stay on the same
				     line whether or not a profile summary renders below. -->
				<div class="w-full min-w-0 sm:ml-auto sm:w-auto sm:flex sm:gap-x-3 {profileSummaryVisible ? 'sm:items-start' : 'sm:items-center'}">
					<div class="w-full min-w-0 sm:w-72">
						<OutputProfileSelector
							{profiles}
							bind:selectedProfileId
							{profilesError}
							batchCount={selectedCount}
							batchScope="queue"
							selectId="bulk-output-profile-select"
							summaryId="bulk-profile-summary"
							labelClass="text-sm"
							selectClass="flex-1 min-h-11 border border-[var(--border)] bg-[var(--bg-panel)] px-2 text-sm text-[var(--text)]"
							summaryClass="w-full text-xs"
						/>
					</div>
					<div class="mt-2 grid w-full grid-cols-1 gap-2 sm:mt-0 sm:flex sm:w-auto sm:items-center">
						<Button loading={bulkActing === 'requeue'} disabled={bulkActing !== null} onclick={bulkRequeue}>
							Requeue &amp; view progress
						</Button>
						<Button variant="secondary" loading={bulkActing === 'rematch'} disabled={bulkActing !== null} onclick={openRematchConfirm}>
							{bulkActing === 'rematch' ? `Re-matching ${bulkProgress} of ${bulkTotal}…` : 'Re-match'}
						</Button>
						<Button variant="secondary" loading={bulkActing === 'done'} disabled={bulkActing !== null} onclick={bulkMarkDone}>
							{bulkActing === 'done' ? `Marking ${bulkProgress} of ${bulkTotal}…` : 'Mark as done'}
						</Button>
						<Button variant="danger" loading={bulkActing === 'remove'} disabled={bulkActing !== null} onclick={openRemoveConfirm}>
							{bulkActing === 'remove' ? `Removing ${bulkProgress} of ${bulkTotal}…` : 'Remove'}
						</Button>
						<Button variant="ghost" disabled={bulkActing !== null} onclick={clearSelection}>Clear</Button>
					</div>
					<!-- Screen readers: the per-item counter on the buttons is
					     not in its own live region, so mirror it here. -->
					{#if bulkActing === 'done' || bulkActing === 'remove' || bulkActing === 'rematch'}
						<p
							class="sr-only"
							role="status"
							>{bulkActing === 'done'
								? `Marking ${bulkProgress} of ${bulkTotal}…`
								: bulkActing === 'remove'
									? `Removing ${bulkProgress} of ${bulkTotal}…`
									: `Re-matching ${bulkProgress} of ${bulkTotal}…`}</p
						>
					{/if}
				</div>
			</div>
		</div>
	{/if}
	{#if bulkSuccess}
		<p class="mt-2 text-sm text-[var(--state-green)]" role="status">{bulkSuccess}</p>
	{/if}
	{#if bulkError}
		<div class="mt-3">
			<Alert variant="error" onretry={onBulkErrorRetry}>
				{bulkError.message}
				<ErrorDetail raw={bulkError.raw} needsSettings={bulkError.needsSettings} />
			</Alert>
		</div>
	{/if}
</div>

<!-- ── Removal confirmation ──────────────────────────────────── -->
<RemoveBooksDialog
	bind:open={confirmRemoveOpen}
	books={removeList}
	skipped={removeSkipped}
	loading={removeListLoading}
	busy={bulkActing === 'remove'}
	error={confirmRemoveOpen && bulkErrorAction === 'remove' ? bulkError?.message : null}
	onconfirm={bulkRemove}
/>

<!-- ── Re-match confirmation ─────────────────────────────────── -->
<Modal
	bind:open={confirmRematchOpen}
	title="Re-match books"
	closeDisabled={bulkActing === 'rematch'}
	beforeClose={() => {
			if (bulkActing !== 'rematch') {
				rematchConfirmVersion++;
			}
			return bulkActing !== 'rematch';
		}}
>
	<p class="text-sm text-[var(--text-secondary)]">
		{rematchList.length} book{rematchList.length === 1 ? '' : 's'} will be sent back to Match for metadata review.
	</p>
	{#if rematchSkipped.length > 0}
		<p class="mt-2 text-sm text-[var(--text-muted)]">
			{rematchSkipped.length} selected book{rematchSkipped.length === 1 ? ' is' : 's are'} skipped — a queued or running
			processing job owns {rematchSkipped.length === 1 ? 'it' : 'them'}. Cancel the job first to re-match the book.
		</p>
	{/if}
	{#if rematchListLoading}
		<p class="mt-3 text-sm text-[var(--text-muted)]">Loading the list…</p>
	{:else if rematchList.length > 0}
		<ul class="mt-3 max-h-72 overflow-y-auto rounded-sm border border-[var(--border-subtle)]" aria-label="Books to re-match">
			{#each rematchList as book (book.id)}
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
			<Button variant="ghost" disabled={bulkActing === 'rematch'} onclick={cancelRematchConfirm}>Cancel</Button>
			<Button variant="secondary" loading={bulkActing === 'rematch'} disabled={rematchListLoading || rematchList.length === 0} onclick={() => bulkRematch()}>
				Re-match {rematchList.length || selectedCount} {rematchList.length === 1 ? 'book' : 'books'}
			</Button>
		</div>
	{/snippet}
</Modal>

<!-- ── Existing-media review (bulk requeue collision) ───────── -->
<UpgradeReviewModal
	bind:open={upgradeReviewOpen}
	review={upgradeReview}
	bind:decisions={upgradeReviewDecisions}
	busy={bulkActing === 'requeue'}
	error={upgradeReviewError}
	unreviewedCount={upgradeReviewUnreviewedCount}
	onConfirm={confirmUpgradeReview}
	onCancel={cancelUpgradeReview}
/>

<!-- ── Catalog list ──────────────────────────────────────────── -->
{#if response && !dl.showSkeleton}
	<p class="sr-only" role="status" aria-live="polite">
		{response.total === 0
			? `No ${activeFilterLabel.toLowerCase()} books found.`
			: `Showing ${startIndex} to ${endIndex} of ${response.total} ${activeFilterLabel.toLowerCase()} books.`}
	</p>
{/if}
{#if !dl.hasLoaded && !dl.showSkeleton}
	<!-- 200 ms delay window: announce pending, sized like the settled rows. -->
	<div
		class="flex h-[23.5rem] items-center justify-center overflow-hidden rounded-md border border-[var(--border)] bg-[var(--bg-panel)]"
		role="status"
		aria-live="polite"
		aria-label="Catalog loading"
	>
		<span class="sr-only">Loading the book catalog…</span>
	</div>
{:else if dl.showSkeleton}
	<div class="overflow-hidden rounded-md border border-[var(--border)] bg-[var(--bg-panel)]" aria-label="Catalog loading">
		{#each Array(5) as _}
			<div class="flex items-center gap-4 border-b border-[var(--border-subtle)] px-4 py-3 last:border-b-0">
				<Skeleton variant="rect" width="48px" height="48px" />
				<div class="flex-1">
					<Skeleton height="1rem" width="35%" />
					<Skeleton class="mt-2" height="0.875rem" width="20%" />
				</div>
			</div>
		{/each}
	</div>
{:else if dl.error && (!response || response.books.length === 0)}
	<!-- The failure alert above owns this space; do not also claim "empty". -->
{:else if !response || response.books.length === 0}
	<EmptyState
		title="No books found"
		description={filter === 'all' ? 'Import some source directories to build your library.' : `No ${filter} books right now.`}
		actionLabel="Import books"
		actionHref="/import"
	/>
{:else}
	<!-- Catalog list — whole row links to the book record -->
	<ul class="catalog-list overflow-hidden rounded-md border border-[var(--border)] bg-[var(--bg-panel)]" aria-label="Book catalog">
		{#each response.books as book (book.id)}
			<li>
				<div class="book-row" class:book-row--selected={selection.isBookSelected(book)}>
					<label class="book-check">
						<input
							type="checkbox"
							checked={selection.isBookSelected(book)}
							onchange={() => selection.toggleBook(book)}
							aria-label="Select {book.title}"
						/>
					</label>
					<a href="/books/{book.id}" class="book-row__link" aria-label="{book.title} — open record">
						<CoverArt url={book.cover_image_url} title={book.title} size="sm" />
						<div class="min-w-0 flex-1">
							<h3 class="line-clamp-2 sm:truncate font-medium" title={book.title}>{book.title}</h3>
							<p
								class="truncate text-sm text-[var(--text-muted)]"
								title={book.authors.map((a) => a.name).join(', ') || 'Unknown author'}
							>
								{book.authors.map((a) => a.name).join(', ') || 'Unknown author'}
								{#if book.series}
									<span class="text-[var(--text-muted)]"> · {book.series}</span>
								{/if}
								{#if book.runtime_length_minutes}
									<span class="text-[var(--text-secondary)]"> · {formatRuntime(book.runtime_length_minutes)}</span>
								{/if}
							</p>
							{#if book.status_message}
								<p class="mt-0.5 truncate text-xs text-[var(--text-muted)]">{book.status_message}</p>
							{/if}
						</div>
					</a>
					<StatusBadge status={book.status} />
				</div>
			</li>
		{/each}
	</ul>

	<!-- ── Pagination ────────────────────────────────────────── -->
	{#if totalPages > 1}
		<div class="mt-6 flex flex-wrap flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
			<p class="text-sm text-[var(--text-muted)]">
				Showing <span class="font-mono">{startIndex}–{endIndex}</span> of
				<span class="font-mono">{response.total}</span>
			</p>
			<div class="flex flex-wrap items-center gap-2">
				<Button variant="secondary" disabled={currentPage === 0} onclick={() => setPage(currentPage - 1)}>
					← Previous
				</Button>
				<span class="font-mono text-xs text-[var(--text-muted)]">
					Page {currentPage + 1} of {totalPages}
				</span>
				<Button variant="secondary" disabled={currentPage >= totalPages - 1} onclick={() => setPage(currentPage + 1)}>
					Next →
				</Button>
				<div class="ml-2 flex items-center gap-1">
					<input
						bind:value={jumpValue}
						type="number"
						min={1}
						max={totalPages}
						aria-label="Jump to page"
						class="w-16 font-mono text-sm"
						onkeydown={(e) => {
							if (e.key === 'Enter') jumpToPage();
						}}
					/>
					<Button variant="secondary" onclick={jumpToPage}>Go</Button>
				</div>
			</div>
		</div>
	{/if}
{/if}

<style>
	.catalog-list {
		display: flex;
		flex-direction: column;
	}
	.catalog-list li + li .book-row {
		border-top: 1px solid var(--border-subtle);
	}
	.book-row {
		display: grid;
		grid-template-columns: 2.75rem minmax(0, 1fr) auto;
		align-items: center;
		gap: 0.5rem 1rem;
		padding: 0.75rem 1rem 0.75rem 0.5rem;
	}
	.book-row:hover,
	.book-row:hover .book-row__link {
		background: var(--surface-hover);
	}
	.book-row--selected {
		--text-muted: var(--text-secondary);
	}
	.book-row--selected,
	.book-row--selected:hover,
	.book-row--selected:hover .book-row__link {
		background: var(--workspace-selected);
	}
	.book-check {
		display: flex;
		align-items: center;
		justify-content: center;
		min-height: 2.75rem;
		min-width: 2.75rem;
		cursor: pointer;
	}
	.book-row__link {
		display: flex;
		align-items: center;
		gap: 1rem;
		min-width: 0;
		text-decoration: none;
		color: inherit;
	}
</style>
