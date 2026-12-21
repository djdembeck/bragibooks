<script lang="ts">
	import { tick, untrack, onDestroy } from 'svelte';
	import { get, post, put, del, ApiError } from '#lib/api.js';
	import { goto } from '$app/navigation';
	import type {
		BookWithPeople,
		BooksListResponse,
		SearchHit,
		SearchResponse,
		AudiobookDBBook,
		AudiobookDBRelease,
		Settings,
		SourceASINEvidence,
		SourceReleaseHints,
		UpdateBookRequest,
		BookMetadataOverrides,
		BookMetadataResponse
	} from '#lib/types.js';
	import {
		extractAsin,
		pickCover,
		hitCoverUrl,
		bookCoverUrl,
		decodeHtmlEntities,
		AUDIO_FILE_EXTS
	} from '#lib/types.js';
	import { Button, Alert, ErrorDetail, Skeleton, EmptyState, Modal, Spinner } from '#lib/components/index.js';
	import { toCleanedError, type CleanedAdbError } from '#lib/adbError.js';
	import { showBlockNudge, showEditorNudge, showPanelNudge } from '#lib/missingRelease.js';
	import SourceEvidence from './SourceEvidence.svelte';
	import RuntimeComparison from './RuntimeComparison.svelte';
	import MissingReleaseNudge from './MissingReleaseNudge.svelte';
	import { compareRuntimeDurations } from '#lib/runtimeComparison.js';
	import { publisherName } from '#lib/publisher.js';
	import {
		pickClosestRelease,
		positionFromText,
		splitCreditNames,
		releaseRuntimeMs as releaseRuntimeMsOf,
		yearOf,
		type ReleaseScoreInput
	} from '#lib/releaseScoring.js';
	import {
		currentEvidence, evidenceBadge, evidenceComparison, comparisonMark, conflictingEvidenceFields, comparisonLabels, evidenceFieldLabels,
		type EvidenceField, type MatchEvidenceReport
	} from '#lib/matchEvidence.js';
	import { delayedLoad, type DelayedLoadState } from '#lib/delayedLoad.svelte.js';
	import { trimSegment } from '#lib/scheme.js';
	import { newPreviewBatchState, plan, settle, cancelDispatch } from '#lib/previewBatch.js';
	import { createLookupQueue, defaultBackoffMs, type LookupAdmission, type LookupQueue } from '#lib/lookupQueue.js';
	import {
		beginMount,
		endMount,
		isMounted,
		getSettledRow,
		listCachedRowIds,
		setSettledRow,
		nextSeq,
		getChoices,
		setChoices,
		invalidateLookup,
		forgetRow,
		syncCatalogSource,
		getSourceGeneration,
		captureGeneration
	} from '#lib/matchSessionCache.js';

	type ReviewMode = 'batch' | 'focused';

	interface CandidateDetails {
		book: AudiobookDBBook | null;
		release: AudiobookDBRelease | null;
		/** True only when the canonical book detail (the `external` include)
		 *  loaded successfully for the selected book. The by-ASIN hit lacks
		 *  `external`, so a save that clears an ASIN from it must first be
		 *  verified against the canonical detail (saveMatches preflight). */
		detailLoaded: boolean;
	}

	/** One stage of the automatic match, recorded as it runs. The trail is
	 *  the row's answer to "what was tried": a present ASIN lookup, a title
	 *  search (with its result count), the containment-gate outcome, and the
	 *  record/edition fetch. Rendered as one outcome line per row. */
	interface MatchAttempt {
		/** The stage that ran. */
		kind: 'asin' | 'title-search' | 'gate' | 'fetch';
		/** The query or identifier the stage used (ASIN value, search term). */
		query?: string;
		/** How many records the stage produced (title searches only). */
		results?: number;
		/** What the stage concluded. */
		outcome: 'matched' | 'none' | 'rejected' | 'failed' | 'queued';
	}

	interface MatchCandidate {
		upstreamOverride: boolean | null;
		/** True once focused review edited or reset the override. The PUT
		 *  sends upstream_override only when this is set, so a batch save
		 *  (no override control) never restores a stale loaded value. */
		overrideDirty: boolean;
		bookId: number;
		srcPath: string;
		title: string;
		/** Local cover assigned at intake — never confused with catalog art. */
		coverUrl: string;
		evidence: MatchEvidenceReport | undefined;
		/** Read-only ASIN detection from the source, not the matched catalog ASIN. */
		sourceAsin: SourceASINEvidence | null;
		/** The source's own author credits (split), read-only: lets the
		 *  title-selection prefer a record whose authors the source agrees
		 *  with and keep author names out of the containment score. */
		sourceAuthors: string[];
		sourceReleaseHints?: SourceReleaseHints;
		/** The composed catalog-search string from the source's embedded
		 *  title, author, and narrator (title first). Empty when the source
		 *  carries no title, so callers fall back to the filename-derived
		 *  title. Drives the auto-match title fallback and the manual
		 *  "Search catalog" seed. */
		catalogSearchQuery: string;
		searchResults: AudiobookDBBook[];
		selectedBookId: string | null;
		selectedReleaseId: string | null;
		details: CandidateDetails;
		loading: boolean;
		error: CleanedAdbError | null;
		/** The lookup generation (candidate.seq) that recorded the current
		 *  error. A settle only clears the error its own run recorded: a
		 *  superseded run returning {rateLimited: false} must not erase an
		 *  error a newer generation recorded (or one the queue decided to
		 *  keep). */
		errorSeq: number;
		/** Edition detail request in flight / failed. */
		releaseLoading: boolean;
		releaseError: CleanedAdbError | null;
		/** Explicit batch inclusion. Persists across modes and sources. */
		included: boolean;
		/** Bumped by every explicit inclusion write (row box, batch bar). A
		 *  pick still loading when the operator edits inclusion must not
		 *  override that edit when its response lands. */
		inclusionRev: number;
		/** Every book/release request increments this; only the newest may apply. */
		seq: number;
		manualPick: boolean;
		/** Auto-selection via the source ASIN fast path (not title search). */
		asinPick: boolean;
		/** The automatic match's attempt trail: which stages ran and what
		 *  each produced. Rendered as one outcome line per row so the
		 *  operator can see WHAT WAS TRIED (ASIN vs title search vs a
		 *  failed lookup) without opening Review. Rebuilt on every
		 *  autoMatch run; null until the first run starts. */
		attempts: MatchAttempt[] | null;
		/** True while a manual retry waits for a queue slot: the row is
		 *  neither loading nor failed yet, and must not be mistaken for a
		 *  settled no-match. Cleared when the queue admits the lookup. */
		retryPending: boolean;
		/** Set while a 429 cooldown has an automatic retry armed: the row is
		 *  not terminally failed, the queue will re-run it. Null when no
		 *  cooldown is running. */
		cooldown: { deadline: number; attempt: number } | null;
		removing: boolean;
		removingConfirming: boolean;
		descriptionOpen: boolean;
		descriptionOverflow: boolean;
		/** A failed re-selection (Verify / alternate pick) that restored the
		 *  PREVIOUS selection: a row message so the rollback is not silent. */
		pickNotice: string | null;
		_removeSnapshot?: { bookId: number; srcPath: string; title: string };
	}

	interface HydratedEntry {
		book: AudiobookDBBook | null;
		release: AudiobookDBRelease | null;
		loading: boolean;
		error: CleanedAdbError | null;
		/** True only when the cached book came from a canonical detail fetch
		 *  (the `external` include). The by-ASIN fallback hit is cached here
		 *  too (chooseRelease / sameLoaded), and it lacks `external` — so a
		 *  pick served from this cache must not assume the book is verified. */
		detailLoaded: boolean;
	}

	/** Release metadata shared by automatic matching and the focused pickers. */
	interface EditionEntry {
		release: AudiobookDBRelease | null;
		loading: boolean;
		error: CleanedAdbError | null;
	}

	let candidates = $state<MatchCandidate[]>([]);
	// Exported (on the Svelte 5 mount() proxy) so tests can reach the live
	// candidate rows (the picker UI is focused-mode-only). A getter keeps it
	// internal state (not a prop, which a SvelteKit page does not receive).
	export function getCandidates(): MatchCandidate[] {
		return candidates;
	}
	// The queue's bookkeeping, exposed so a test can assert no slot is stuck
	// after a retry pass (the stuck-slot bug left a row in flight with no
	// lookup running, starving the remaining rows).
	export function getLookupQueue(): LookupQueue {
		return lookupQueue;
	}


	// ── Lookup queue (issue #597) ─────────────────────────────
	// Page-local queue for the AudiobookDB lookups: a 76-book import used
	// to fire every autoMatch at once and burst the upstream free tier
	// into 429s. The queue admits a fixed number of lookups, pauses
	// admission on a 429 (one shared cooldown), and retries the affected
	// row after the delay. The queue resets on reload; a server-side
	// queue is out of scope for this change.
	const LOOKUP_CONCURRENCY = 3;
	const RELEASE_REQUEST_CONCURRENCY = 3;
	const AUTO_RELEASE_REQUEST_BUDGET = 4;
	const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));
	const lookupQueue: LookupQueue = createLookupQueue(LOOKUP_CONCURRENCY, {
		backoffMs: defaultBackoffMs,
		sleep
	});
	// The component's lease in the match-session cache: every cache commit
	// checks it, so a destroyed instance's late settle cannot write the
	// cache (onDestroy ends the lease; the catalog abort then rejects the
	// in-flight requests anyway, but the lease also covers the plain GETs
	// loadPending issues without a signal).
	const mountLease = beginMount();
	let catalogCooldownUntil = 0;
	let catalogCooldown: Promise<void> | undefined;
	const catalogController = new AbortController();
	const releaseWaiters: (() => void)[] = [];
	let activeReleaseRequests = 0;
	const evidenceWaiters: (() => void)[] = [];
	let activeEvidenceRequests = 0;
	// Rows the operator has reviewed or acted on (a manual pick, an
	// inclusion edit, or a removal). A reviewed row keeps its original
	// place in the render order; the other rows reorder around it so
	// ready rows stay visible. The version counter wakes the orderedRows
	// derivation on a pin: a plain Set is not a reactive store (the same
	// rule the preview batch's version counter follows).
	const reviewedRows = new Set<number>();
	let reviewedVersion = $state(0);
	function pinRow(bookId: number) {
		if (reviewedRows.has(bookId)) return;
		reviewedRows.add(bookId);
		reviewedVersion++;
	}

	/** True while a 429 cooldown has an automatic retry armed for the row:
	 *  the queue will re-run it, so the row is a wait, not a terminal
	 *  failure. The attempt limit clears the cooldown (the error stays), so
	 *  a terminal row never reads as armed here. */
	function cooldownArmed(c: MatchCandidate): boolean {
		return c.cooldown !== null;
	}

	/** The row state the progress counts derive from. A row with an armed
	 *  automatic retry is a wait (`loading`), not a terminal failure: the
	 *  error it carries is the 429 the queue is retrying, and the batch bar
	 *  must not count it as failed while the row's own chip says "retrying
	 *  automatically". */
	function rowState(c: MatchCandidate): 'ready' | 'loading' | 'pending' | 'failed' {
		if (isReady(c)) return 'ready';
		if (c.loading) return 'loading';
		if (cooldownArmed(c) && c.error) return 'loading';
		// A queued retry is a wait, not a terminal failure: the row carries
		// its old error while its retry waits for a queue slot, and the
		// chip says "retrying automatically" / "waiting". Counting it failed
		// would make the toolbar report a failure the row itself denies.
		// Once the retry settles (retryPending false) the error counts again.
		if (c.retryPending) return 'pending';
		if (c.error || c.releaseError) return 'failed';
		return 'pending';
	}

	/** The progress counts derived from the row states (no endpoint). */
	const progressCounts = $derived.by(() => {
		let ready = 0;
		let loading = 0;
		let pending = 0;
		let failed = 0;
		// inProgress counts ACTUAL queued or in-flight lookup work, not
		// settled rows that merely await operator action. A settled no-match
		// row (no selection, not loading, no error) is `pending` in rowState
		// but is NOT work in progress — counting it would spin the status
		// line forever after the queue goes idle. A row with an armed
		// automatic retry IS work in progress: the queue re-runs it when the
		// shared cooldown expires. Only a row that is loading, genuinely
		// waiting for a queue slot (retryPending, or a first run with no
		// attempts yet), or armed for its retry counts as in progress. A row
		// carrying an error is a settled failure, not a wait: a failed manual
		// pick has no attempt trail, and the empty trail must not read as a
		// first-run wait (the error branch owns the row).
		let inProgress = 0;
		for (const c of candidates) {
			const state = rowState(c);
			if (state === 'ready') ready++;
			else if (state === 'loading') loading++;
			else if (state === 'failed') failed++;
			else pending++;
			if (c.loading || c.retryPending || cooldownArmed(c) || (!c.error && !c.details.book && !c.attempts?.length)) inProgress++;
		}
		return { ready, loading, pending, failed, inProgress };
	});

	/** A row that needs the operator's attention: a failed lookup, an
	 *  edition that failed to load, a row settled without a close title
	 *  match, or a book loaded but with no edition chosen ("Choose edition"
	 *  is an operator action, not a failed lookup). The no-match row is a
	 *  real state, not a failed lookup, so it is excluded from the failed
	 *  count and from "Select all ready"; the attention filter includes it
	 *  so one click after adding the missing record re-runs every row that
	 *  needs a retry (the operator's single action). A row already loading
	 *  is not an exception. A row with its inline removal confirmation open
	 *  stays visible so the operator can confirm or cancel it: the filter
	 *  must not strand the confirmation off-screen. */
	function isAttentionRow(c: MatchCandidate): boolean {
		if (c.removing) return true;
		if (c.loading) return false;
		if (c.error || c.releaseError) return true;
		if (c.cooldown !== null) return true;
		if (!c.details.book) return true;
		// A loaded book with no edition chosen is an operator action.
		return !c.selectedReleaseId && (c.details.book.releases?.length ?? 0) > 1;
	}

	/** A row the bulk retry can re-run: the attention rows that a lookup
	 *  re-run can actually resolve — a failed lookup or a no-match row.
	 *  Rows already queued or in a 429 cooldown are excluded: their
	 *  admission callback and armed retry already own the row, and a bulk
	 *  re-run must not overwrite them. A "Choose edition" row is NOT
	 *  bulk-retryable (the operator chooses the edition; a lookup re-run
	 *  cannot resolve it). */
	function isRetryEligibleRow(c: MatchCandidate): boolean {
		if (c.loading || c.retryPending || c.cooldown !== null) return false;
		if (c.error || c.releaseError) return true;
		return !c.details.book && !c.removing;
	}

	const retryableRows = $derived(candidates.filter(isRetryEligibleRow));

	/** The rows the "Exceptions only" filter shows (isAttentionRow) — a
	 *  superset of the retryable rows: queued/cooldown rows and "Choose
	 *  edition" rows need attention too, but a lookup re-run cannot resolve
	 *  them. The filter's AVAILABILITY reads this count, not the retryable
	 *  one: when only those rows need attention, retryableRows is empty and
	 *  the operator must still be able to filter them down. The checkbox
	 *  stays enabled while checked (see the markup), so the filter can
	 *  never strand the operator with no way to turn it back off. */
	const attentionRows = $derived(candidates.filter(isAttentionRow));

	/** Exception-only filter (F11): a large batch is mostly ready rows; the
	 *  operator's real question is "which rows need me?". Toggled on, the
	 *  list shows only rows that failed, are waiting, settled without a
	 *  close match, or need the operator to choose an edition. */
	let exceptionsOnly = $state(false);
	const visibleCandidates = $derived(
		exceptionsOnly ? candidates.filter(isAttentionRow) : candidates
	);

	/** Records one settled row's state in the session cache, so a
	 *  navigation back hydrates it instantly. The guard: the instance must
	 *  still be mounted (a destroyed instance's late settle never writes),
	 *  the run's catalog-source generation must still be current (a
	 *  Settings source change invalidates every entry and refuses late
	 *  commits), the candidate must still be the row in `candidates`
	 *  (a re-entry replaced the rows), and the row must not be loading
	 *  (every commit runs AFTER the try/catch/finally clears the loading
	 *  flags). `$state.snapshot` stores PLAIN data, so a mutation of a
	 *  hydrated candidate cannot mutate the cache. */
	function commitSettled(candidate: MatchCandidate, lease: symbol, gen: number) {
		if (!isMounted(lease)) return;
		if (gen !== getSourceGeneration()) return;
		if (candidates.find((c) => c.bookId === candidate.bookId) !== candidate) return;
		if (candidate.loading || candidate.releaseLoading) return;
		setSettledRow(candidate.bookId, {
			fingerprint: fingerprintOfCandidate(candidate),
			seq: candidate.seq,
			selectedBookId: candidate.selectedBookId,
			selectedReleaseId: candidate.selectedReleaseId,
			details: $state.snapshot(candidate.details),
			manualPick: candidate.manualPick,
			asinPick: candidate.asinPick,
			attempts: $state.snapshot(candidate.attempts),
			searchResults: $state.snapshot(candidate.searchResults),
			error: candidate.error,
			releaseError: candidate.releaseError
		});
	}

	/** Admit one row's lookup through the queue. A row already in flight
	 *  is never enqueued twice (the queue's track() rejects the second).
	 *  A 429 outcome pauses admission and re-runs the row after the
	 *  shared cooldown; past the attempt limit the row stays failed. */
	function enqueueLookup(candidate: MatchCandidate, force = false): boolean {
		const id = candidate.bookId;
		const admission = lookupQueue.track(id);
		if (admission !== null) {
			// Admitted now: the lookup is actually running, so the row is
			// loading (not merely queued). The run releases the admission
			// it holds (startLookup carries the token), never a newer
			// admission's slot.
			candidate.loading = true;
			candidate.retryPending = false;
			void startLookup(candidate, admission, force);
			return true;
		}
		// Queued: the row waits for a slot. It is NOT loading yet — the
		// honest state is "waiting for automatic match", not a fetch that
		// has not started. Mark it retryPending: the row is waiting for a
		// queue slot, so the retry-eligibility predicate excludes it (a bulk
		// retry must not overwrite this queued row's admission callback) and
		// the focused view names the wait instead of a settled no-match.
		candidate.loading = false;
		candidate.retryPending = true;
		// Queued (the cap is full) or already counted: the queue runs the
		// lookup when a slot frees (onAdmit) or the row is already
		// running, so no second fetch starts. The callback is bound to
		// this row and selection generation: a pick supersedes it and a
		// removal or reload can replace the row. The callback releases ONLY
		// the admission it was handed, so a stale callback can never touch
		// a newer admission's slot.
		const seq = candidate.seq;
		lookupQueue.onAdmit(id, (admission) => {
			if (candidate.seq !== seq || candidates.find((c) => c.bookId === id) !== candidate) {
				lookupQueue.settle(admission);
				return;
			}
			// The slot freed: the lookup starts now, so the row is loading.
			candidate.retryPending = false;
			candidate.loading = true;
			// The row's force flag rides with it: a forced row that waited
			// for a slot keeps the flag, or the admitted lookup would be
			// answered from the stale server cache.
			void startLookup(candidate, admission, force);
		});
		return false;
	}

	/** Starts one admitted lookup: fetch, then the 429 retry path. The
	 *  admission token is the run's queue identity: every release this run
	 *  makes (its settle, its superseded settle, its 429 pause) releases
	 *  ONLY the admission the token holds, so a superseded run can never
	 *  release the newer admission a retry admitted under. */
	async function startLookup(candidate: MatchCandidate, admission: LookupAdmission, force = false) {
		const run = autoMatch(candidate, admission, force);
		const outcome = await run;
		// The run's OWN generation, which autoMatch returns: the seq the run
		// recorded any error under. A superseded run returns {rateLimited:
		// false} with its own (stale) seq, so its settle never touches an
		// error a newer generation recorded.
		const seq = outcome.runSeq;
		// A SUPERSEDED run (a newer pick or retry owns the row) must not
		// touch the row's state or the live region: its settle releases
		// ONLY the admission it was admitted under (supersededRun), so the
		// newer admission's slot survives. Without the token, the stale run
		// would release the retry's admission while the retry is still
		// running — more lookups than the concurrency cap can run. Without
		// this guard at all, a stale run's non-429 outcome would clear the
		// cooldown a newer generation armed and announce its own outcome
		// ("has no close match") while the newer pick is still loading.
		if (candidate.seq !== seq) {
			lookupQueue.settle(admission);
			return;
		}
		if (!outcome.rateLimited) {
			// The lookup settled (a record, a no-match, or a non-429
			// failure): the cooldown cycle is over. Clear the armed-retry
			// state. The error is cleared ONLY when the queue had armed an
			// automatic retry for this row (cooldown !== null) AND the error
			// belongs to a generation STRICTLY EARLIER than the settling
			// run's (candidate.errorSeq < the settling run's runSeq): the
			// cooldown proves the error is stale, and the strict compare
			// keeps a retry run's OWN failure (recorded under its own
			// runSeq, e.g. a 502 whose body says "rate limit") from being
			// cleared the moment it lands. The ordinary retry cycle still
			// clears: the retry run's runSeq is strictly newer than the
			// error's generation, so errorSeq < runSeq holds. A newer
			// generation's error (a 429 recorded under a later generation)
			// is NOT cleared — it owns the row.
			// A terminal failure the queue decided to keep (attempt limit:
			// cooldown null, error kept) must stay visible even when its body
			// says "rate limit" — a 502 whose body trips the rate-limit
			// classifier is still a terminal failure the operator must see and
			// retry by hand.
			// The cooldown marker alone identifies staleness: it is armed
			// only by the run that recorded the error, so a cleaned error
			// that does NOT match the rate-limited classifier (a 429 whose
			// detail trips an earlier branch, e.g. "permission denied") is
			// still stale once the retry settles — the rateLimited condition
			// would leave that old failure on the row forever.
			const staleKeptError = candidate.cooldown !== null && candidate.errorSeq < seq;
			candidate.cooldown = null;
			if (staleKeptError) {
				candidate.error = null;
				candidate.errorSeq = 0;
			}
			// Announce the outcome so the live region does not stay stuck on
			// "Retrying…" after the row settled: a screen-reader user learns
			// whether the retry recovered the row. The notice is NOT retired
			// here: the outcome must reach the live region first (a notice
			// starves the batch count and source announcements while it is
			// up), and a later user action retires it.
			clearRetryNoticeIf(candidate.bookId);
			announceRetry(retryOutcomeText(candidate), candidate.bookId);
			// The run settled (a record, a no-match, or a non-429 failure):
			// the row's state is settled and cacheable. autoMatch's finally
			// already cleared candidate.loading, so the guard passes. The
			// run's generation fences the write: a Settings source change
			// that landed mid-run refuses it.
			commitSettled(candidate, mountLease, outcome.gen);
			return;
		}
		const paused = lookupQueue.pauseFor(candidate.bookId, admission, outcome.retryAfterMs);
		extendCatalogCooldown(lookupQueue.lastDelayMs() ?? 0);
		if (!paused) {
			// The attempt limit is reached: the row stays failed with the
			// rate-limit message and remains retryable by hand. Clear the
			// armed-retry state so the error block (with its Retry button)
			// renders — a cooldown would hide it and read as "retrying
			// automatically" when the queue will no longer retry. Publish the
			// terminal outcome like the non-429 settlement path, so the live
			// region does not stay stuck on "Retrying…" while the row reads
			// terminal: assistive tech learns the retry cycle ended.
			candidate.cooldown = null;
			clearRetryNoticeIf(candidate.bookId);
			announceRetry(retryOutcomeText(candidate), candidate.bookId);
			// Terminal (rate-limited error, no cooldown): the row's state is
			// settled and cacheable. Caching it stops a revisit from
			// re-running up to five upstream attempts; the operator forces
			// a re-lookup via Retry. The paused branch above never commits.
			commitSettled(candidate, mountLease, outcome.gen);
			return;
		}
		// An automatic retry is armed: record the cooldown so the row reads
		// as "retrying automatically", not as a terminal failure the operator
		// must fix by hand. The cooldown state PERSISTS through the retry
		// fetch: clearing it (and the error) when the queue admits the row
		// would flip the status to "Loading record…" for the fetch, then
		// back to the rate-limit sentence when the next 429 lands — one
		// flash per attempt. Keeping it makes the whole cycle read as one
		// sentence.
		// The countdown uses the queue's SHARED cooldown deadline, not this
		// row's own response delay: a later 429 can extend the shared window
		// past the deadline this row's own delay computed, and the row must
		// not promise an imminent retry the queue cannot yet admit. The
		// queue's clock is performance.now()-based; convert to Date.now()
		// for the render's countdown.
		const sharedDeadline = lookupQueue.cooldownDeadlineMs();
		candidate.cooldown = {
			deadline:
				sharedDeadline !== null
					? Date.now() + Math.max(0, sharedDeadline - performance.now())
					: Date.now() + (outcome.retryAfterMs ?? defaultBackoffMs(lookupQueue.attemptsOf(candidate.bookId))),
			attempt: lookupQueue.attemptsOf(candidate.bookId) + 1
		};
		// The queue owns the shared cooldown timer. Register the retry
		// callback NOW, before that timer fires: the queue admits the
		// paused row when the cooldown expires, and an unregistered
		// callback would leave the row in flight with no lookup running.
		lookupQueue.onAdmit(candidate.bookId, (admission) => {
			// The row may have been removed (or its callback superseded by
			// a fresh pick) while the cooldown ran: release the admitted
			// slot and run nothing instead of stranding it. The release is
			// token-scoped, so a removal that already called forget leaves
			// the queue clean.
			if (candidate.seq !== seq || candidates.find((c) => c.bookId === candidate.bookId) !== candidate) {
				lookupQueue.settle(admission);
				return;
			}
			// Keep the cooldown state and the error through the retry fetch
			// (see above); the fetch's own outcome clears or re-arms them.
			candidate.loading = true;
			// The run's force flag rides with the retry: a forced row that
			// 429s must keep force on its retry, or the retry is answered
			// from the stale server entry.
			void startLookup(candidate, admission, force);
		});
	}
	// The cooldown sentence ("Rate limited — retrying automatically in Ns")
	// derives its countdown from Date.now() at render time, but nothing
	// re-renders a paused row while the queue's cooldown timer runs. Tick a
	// counter once a second while any row is in cooldown so the number
	// counts down honestly instead of freezing.
	let cooldownTick = $state(0);
	$effect(() => {
		// Track which rows are in cooldown so the effect re-runs when one is
		// armed or cleared, then run a 1s timer only while at least one is.
		const timer = window.setInterval(() => {
			// Refresh every armed row's deadline from the queue's CURRENT
			// shared deadline: a later 429 can extend the shared window past
			// the deadline an earlier-armed row copied, and the row must not
			// promise an imminent retry the queue cannot yet admit. The timer
			// body mutates cooldownTick and the deadline only — never a
			// candidate's state — so it cannot retrigger the effect itself.
			const deadline = lookupQueue.cooldownDeadlineMs();
			if (deadline !== null) {
				const next = Date.now() + Math.max(0, deadline - performance.now());
				for (const c of candidates) {
					if (c.cooldown !== null && c.cooldown.deadline !== next) {
						c.cooldown = { ...c.cooldown, deadline: next };
					}
				}
			} else {
				// The queue reports no shared deadline (admission open): the
				// shared cooldown is over. Clear the page-side cooldown marker
				// on rows that still carry one and are NOT actively loading —
				// a stale deadline would promise a retry the queue will not
				// run. A row the queue is admitting right now is loading (its
				// admission callback set it), so it keeps its marker until its
				// own outcome settles; only the abandoned wait is cleared.
				for (const c of candidates) {
					if (c.cooldown !== null && !c.loading) c.cooldown = null;
				}
			}
			cooldownTick++;
		}, 1000);
		return () => window.clearInterval(timer);
	});

	const dl: DelayedLoadState = delayedLoad({ delay: 200 });
	let saving = $state(false);
	let pageError = $state<CleanedAdbError | null>(null);
	// The page-error alert's retry target. The ASIN-verification failure
	// re-runs the save (keeping the operator's manual selections/exclusions);
	// every other page error falls back to loadPending (a full reload).
	let pageRetry = $state<(() => void) | null>(null);
	// When the batch changed since a failed save (the scoped retry rejected
	// it), a reload would discard the operator's unsaved selections and a
	// re-save is meaningless until they re-review: hide the Retry button.
	let pageRetryHidden = $state(false);
	// Prevents the empty state from flashing before the first request starts.
	let initialLoadComplete = $state(false);

	// Batch is the default review surface; focused review is the exception path.
	let mode = $state<ReviewMode>('batch');

	// Focused review — one source is active at a time; its inspector is shown
	// right. Switching sources never discards any candidate's state.
	let activeId = $state<number | null>(null);

	// Bulk removal — the dialog carries its own checked set. The page's
	// include boxes choose the save set and never authorize a delete.
	let removeDialogOpen = $state(false);
	let removePick = $state<Set<number>>(new Set());
	let removingMany = $state(false);
	let removingNow = $state<number | null>(null);
	let removeFailure = $state<{
		failed: number;
		attempted: number;
		error: CleanedAdbError;
		ids: number[];
	} | null>(null);
	/** Transient completion sentence for the polite live region. */
	let removalNotice = $state('');

	// The removal toolbar docks directly under the sticky page head, whose
	// height changes with wrapping and breakpoints.
	let headEl = $state<HTMLElement>();
	let inspectorEl = $state<HTMLElement>();
	let headHeight = $state(0);

	$effect(() => {
		const node = headEl;
		if (!node) return;
		const measure = () => (headHeight = node.getBoundingClientRect().height);
		measure();
		const observer = new ResizeObserver(measure);
		observer.observe(node);
		return () => observer.disconnect();
	});

	// Candidate picker — which source's listbox is open + keyboard cursor
	let pickerCandidateId = $state<number | null>(null);
	let pickerIndex = $state(-1);

	// Inline catalog search for the active source
	let searchQuery = $state('');
	let searchFormQuery = $state('');
	let searchedQuery = $state('');
	let searching = $state(false);
	let searchResults = $state<AudiobookDBBook[]>([]);
	let searchError = $state<CleanedAdbError | null>(null);
	let searched = $state(false);
	let changePanelBookId = $state<number | null>(null);
	let expandedSearchBookId = $state<string | null>(null);
	// Bumped whenever the search context resets (source switch) and for every
	// new search: a request may only publish its outcome while still current.
	let searchGeneration = 0;

	// Settings for the output naming preview (output dir + scheme)
	let outputDir = $state('');
	let outputScheme = $state('');
	let settingsLoaded = $state(false);
	// A transient /settings failure leaves outputScheme empty (every
	// preview is skipped) — the operator must be able to retry WITHOUT
	// reloading the batch. Set on failure, cleared on a successful load.
	let settingsError = $state<CleanedAdbError | null>(null);

	// Hydrated catalog options — only populated for choices the operator can
	// actually see (open picker / rendered search results). Cached per page.
	let hydration = $state<Record<string, HydratedEntry>>({});

	// Edition-picker metadata for the one focused multi-release book.
	let editionDetails = $state<Record<string, EditionEntry>>({});

	// Shared request caches; reactive UI state lives in `hydration`.
	const bookRequests = new Map<string, Promise<AudiobookDBBook>>();
	const releaseRequests = new Map<string, Promise<AudiobookDBRelease>>();

	const active = $derived(candidates.find((c) => c.bookId === activeId) ?? null);
	const activeIndex = $derived(active ? candidates.findIndex((c) => c.bookId === active.bookId) : -1);
	const pickerCandidate = $derived(candidates.find((c) => c.bookId === pickerCandidateId) ?? null);
	const readyCandidates = $derived(candidates.filter(isReady));
	const includedReadyCount = $derived(candidates.filter(isSavable).length);
	// The save invariant: every INCLUDED, non-removing row must be VERIFIED
	// (a selected book whose canonical detail is loaded, not a by-ASIN
	// fallback hit) AND its preview path SETTLED, AND NOT mid-fetch or in an
	// error state. Gating on `isSavable` alone would drop a row whose
	// `loading` is true (a Verify / pick clears its details while the
	// re-fetch runs), silently omitting it from the save set. Considering
	// every included row keeps the Save button disabled while ANY included
	// row is verifying (or errored), and lets the operator unblock the
	// batch by removing/excluding the row.
	const saveReady = $derived(
		candidates
			.filter((c) => c.included && !c.removing)
			.every(
				(c) =>
					!c.loading &&
					!c.releaseLoading &&
					!c.error &&
					!c.releaseError &&
					c.details.book != null &&
					c.selectedBookId != null &&
					c.details.detailLoaded &&
					// A multi-release book is not savable until an edition
					// is selected and loaded (isReady's rule); the preview
					// settles on the book alone, so this keeps the Save
					// button disabled on the same condition.
					isReady(c) &&
					(outputPreviews[c.bookId] ?? '') !== ''
			)
	);
	// The Save control's disabled state is one aggregate boolean, so the
	// control must name the rows that hold it. Derive the same blockers
	// from the same fields `saveReady` reads, scoped to the save set, in the
	// order the per-row notes present them. A generic "not ready" sentence
	// would not tell the operator which source to repair.
	const saveBlockers = $derived.by(() => {
		const reasons: string[] = [];
		if (removingMany) reasons.push('A source removal is in progress.');
		const included = candidates.filter((c) => c.included && !c.removing);
		if (included.length === 0) {
			// Inclusion is opt-in, so an empty save set is the normal
			// resting state, not an error: name the action, not a fault.
			reasons.push('No sources are included in the save; check a row to include it.');
			return reasons;
		}
		// The preview effect dispatches nothing without output settings, so
		// an empty preview path there is not transient: waiting never clears
		// it. Name the settings recovery once for the whole save set.
		const previewsBlocked = settingsError != null || outputScheme === '';
		if (settingsError) {
			reasons.push('Output settings unavailable; retry settings.');
		} else if (!outputScheme) {
			reasons.push(
				settingsLoaded
					? 'Output scheme is not set; configure it in Settings.'
					: 'Output settings are still loading.'
			);
		}
		for (const c of included) {
			const name = sourceBase(c);
			if (c.loading || c.releaseLoading) {
				reasons.push(`Still loading catalog details for ${name}.`);
			} else if (c.error || c.releaseError) {
				reasons.push(`Catalog lookup failed for ${name}; retry it.`);
			} else if (
				!c.details.book ||
				c.selectedBookId == null ||
				c.details.book.id !== c.selectedBookId ||
				(c.selectedReleaseId != null && c.details.release?.id !== c.selectedReleaseId)
			) {
				reasons.push(`No verified catalog record is selected for ${name}.`);
			} else if ((c.details.book.releases?.length ?? 0) > 1 && c.selectedReleaseId == null) {
				// The ASIN path leaves the edition unselected on purpose:
				// name the choice the operator must make, not a generic
				// "no record selected".
				reasons.push(`Choose an edition for ${name}.`);
			} else if (c.bookId in effectiveMetaErrors) {
				reasons.push(`Could not load saved overrides for ${name}; retry.`);
			} else if (!c.details.detailLoaded) {
				reasons.push(`Catalog details unverified for ${name}; verify before saving.`);
			} else if (c.bookId in previewErrors) {
				reasons.push(`Output name preview failed for ${name}; retry.`);
			} else if (!previewsBlocked && (outputPreviews[c.bookId] ?? '') === '') {
				reasons.push(`Output name preview is not ready for ${name}.`);
			}
		}
		return reasons;
	});
	const saveBlocked = $derived(includedReadyCount === 0 || removingMany || !saveReady);
	// Rows with a removal pending are already outside the save set (saveReady
	// skips them): they must not flip the bar or be rewritten by the bulk
	// toggle, or canceling the removal would silently exclude a row that was
	// included before the confirmation opened.
	const saveSetRows = $derived(candidates.filter((c) => !c.removing));
	// "Select all ready" is applied only when the save set IS the ready set:
	// every ready row included AND every not-ready/failed row excluded. Rows
	// start included, so a failed lookup leaves the bar indeterminate until
	// the operator applies the selection rather than claiming it is already on.
	const allReadyIncluded = $derived(
		readyCandidates.length > 0 && saveSetRows.every((c) => c.included === isReady(c))
	);
	// Mixed state: any row in the save set is included while the selection is
	// not exactly the ready set (including failed rows included on their own).
	const someIncluded = $derived(saveSetRows.some((c) => c.included));

	const removeCount = $derived(candidates.filter((c) => removePick.has(c.bookId)).length);
	const allRemovePicked = $derived(
		candidates.length > 0 && candidates.every((c) => removePick.has(c.bookId))
	);
	const someRemovePicked = $derived(removeCount > 0);
	/** A per-row delete is already committing; a bulk removal waits for it. */
	const removalInFlight = $derived(candidates.some((c) => c.removingConfirming));

	// Retry outcomes are announced to assistive tech: the row's visual state
	// (chip, nudge, error) changes without a live-region message otherwise.
	// The notice is tied to the row it announced (retryNoticeBookId) so it
	// can be cleared and replaced with the row's actual outcome when the
	// lookup settles — a screen-reader user must learn whether the retry
	// recovered the row, not just that one was queued.
	// The notice retires on a LATER user action (an inclusion edit, a mode
	// change): a later announcement (the batch count, the active record)
	// must not be permanently starved by a notice that never retires. It
	// does NOT retire at the moment the settle announces its outcome — that
	// announcement must REACH the live region first (the batch count and
	// source announcements never reach it while a notice is up).
	let retryNotice = $state('');
	let retryNoticeBookId = $state<number | null>(null);

	const announcements = $derived.by(() => {
		// A notice holds the live region until a later user action retires
		// it: the settle's outcome announcement must be spoken first, and a
		// later announcement (the batch count, the active record) is never
		// starved by a notice that never retires.
		if (retryNotice) return retryNotice;
		if (mode === 'batch') {
			return `${includedReadyCount} of ${candidates.length} included in this save.`;
		}
		if (!active) return '';
		return active.details.book
			? `Record for ${active.title} selected.`
			: `${active.title} has no selected record.`;
	});

	/** Retire the current notice so the batch count / source announcement
	 *  takes the live region back. Called by later USER ACTIONS (an
	 *  inclusion edit, a mode change), never by the settle that announces
	 *  the row's outcome — that announcement must reach the region first. */
	function retireRetryNotice() {
		retryNotice = '';
		retryNoticeBookId = null;
	}

	function announceRetry(text: string, bookId: number | null = null) {
		retryNotice = text;
		retryNoticeBookId = bookId;
	}

	/** Clear a retry notice once the row it announced has settled, so the
	 *  live region does not stay stuck on "Retrying…" after the outcome is
	 *  known. Called from the row's settlement paths, immediately before the
	 *  settled outcome is announced. */
	function clearRetryNoticeIf(bookId: number) {
		if (retryNoticeBookId === bookId) {
			retryNotice = '';
			retryNoticeBookId = null;
		}
	}

	/** The row's settled outcome, as one sentence for the live region: did
	 *  the retry recover the row, or did it settle with no match / fail? A
	 *  loaded record with several releases and no edition chosen is NOT a
	 *  no-match: the operator must choose an edition, so the announcement
	 *  says that instead of "has no close match". */
	function retryOutcomeText(candidate: MatchCandidate): string {
		if (candidate.details.book && isReady(candidate)) return `${candidate.title} matched.`;
		if (candidate.error || candidate.releaseError) return `${candidate.title} could not be matched.`;
		if (
			candidate.details.book &&
			!candidate.selectedBookId &&
			(candidate.details.book.releases?.length ?? 0) > 1
		) {
			return `${candidate.title} loaded ${candidate.details.book.releases!.length} editions. Choose an edition.`;
		}
		return `${candidate.title} has no close match.`;
	}

	function setMode(next: ReviewMode) {
		if (mode === next || removingMany) return;
		mode = next;
		closePicker();
		removalNotice = '';
		// A mode change supersedes a pending retry notice: the region falls
		// back to the active source's announcement.
		retireRetryNotice();
		if (next === 'focused' && activeId == null && candidates.length > 0) {
			activeId = candidates[0].bookId;
		}
	}

	function openFocused(id: number) {
		setActive(id);
		setMode('focused');
		void revealInspector();
	}

	function setActive(id: number, reveal = false) {
		if (activeId !== id) {
			activeId = id;
			closePicker();
		}
		if (reveal) void revealInspector();
	}

	function isPhoneLayout(): boolean {
		return typeof window !== 'undefined' && window.matchMedia('(max-width: 900px)').matches;
	}

	async function revealInspector() {
		if (!isPhoneLayout()) return;
		await tick();
		if (!inspectorEl) return;
		inspectorEl.scrollIntoView({ block: 'start' });
		inspectorEl.focus({ preventScroll: true });
	}

	/** Clamp the active source to a real candidate — after the initial load
	 *  and after a confirmed removal — so the inspector can never target
	 *  stale data. */
	$effect(() => {
		if (!active && candidates.length > 0) {
			activeId = candidates[0].bookId;
		}
	});

	// The naming preview needs the output root + scheme. A failure must NOT
	// reload the batch: this is callable on its own (the "Retry settings"
	// action) and leaves the loaded candidates untouched — only the preview
	// inputs change, so the preview effect re-runs from them.
	// A request SEQUENCE guards against overlapping retries: a stale
	// response (an older failure that settles AFTER a newer success) must
	// not overwrite the fresh values. Only the latest request applies.
	let settingsSeq = 0;
	let settingsLoading = $state(false);
	let upstreamDefault = $state(true);
	function invalidateLiveCatalogProposals() {
		bookRequests.clear();
		releaseRequests.clear();
		hydration = {};
		editionDetails = {};
		searchGeneration++;
		searchResults = [];
		searchError = null;
		searched = false;
		searching = false;
		expandedSearchBookId = null;
		for (const candidate of candidates) {
			setChoices(candidate.bookId, {
				included: candidate.included,
				...(candidate.overrideDirty
					? { upstreamOverride: candidate.upstreamOverride, overrideDirty: true }
					: {})
			});
			candidate.seq = nextSeq();
			candidate.selectedBookId = null;
			candidate.selectedReleaseId = null;
			candidate.details = { book: null, release: null, detailLoaded: false };
			candidate.evidence = undefined;
			candidate.searchResults = [];
			candidate.attempts = null;
			candidate.error = null;
			candidate.errorSeq = 0;
			candidate.releaseError = null;
			candidate.releaseLoading = false;
			candidate.loading = false;
			candidate.retryPending = false;
			candidate.cooldown = null;
			candidate.manualPick = false;
			candidate.asinPick = false;
			candidate.pickNotice = null;
		}
	}
	// Exported (part of the component's public API, exposed on the Svelte 5
	// mount() proxy) so the "Retry settings" action and a concurrent reload
	// share one sequenced path.
	export async function loadSettings() {
		const seq = ++settingsSeq;
		// The mount lease this request belongs to: the module-scoped
		// catalog-source state may only be mutated by a LIVE mount. A
		// destroyed instance's delayed /settings response must not roll the
		// fingerprint back or clear a newer mount's valid cache entries.
		const lease = mountLease;
		settingsLoading = true;
		try {
			const settings = await get<Settings>('/settings');
			if (seq !== settingsSeq) return; // a newer request superseded it
			upstreamDefault = settings.metadata_upstream_only !== false;
			outputDir = settings.output_dir || '';
			outputScheme = settings.output_scheme || '';
			settingsLoaded = true;
			settingsError = null;
			// A Settings save can swap the catalog source (the endpoint or
			// the key). Cached rows fetched from the PREVIOUS source would
			// show stale data after a return: sync the fingerprint, which
			// clears every cached lookup (keeping the operator's choices)
			// when it CHANGED. The first call just stores. A destroyed
			// instance's late response must NOT touch the module-scoped
			// source state: a newer mount may already hold the current
			// fingerprint and valid entries.
			if (isMounted(lease)) {
				const sourceChanged = syncCatalogSource(
					(settings.audiobookdb_base_url ?? '') + '|' + (settings.audiobookdb_api_key_id ?? '')
				);
				if (sourceChanged && candidates.length > 0) {
					// Existing details and reports belong to the previous source.
					// Clear them synchronously so Save is blocked before the new
					// pending snapshot and catalog proposals are rebuilt.
					invalidateLiveCatalogProposals();
					if (initialLoadComplete) await loadPending();
				}
			}
		} catch (e) {
			// A refresh failure must INVALIDATE the active settings: leaving
			// a previous outputScheme/outputDir in place would keep previews
			// (and Save) naming from STALE settings the operator no longer
			// trusts. Clear them so the preview effect stops and saveReady
			// is false; the Retry settings action restores them. A stale
			// failure (superseded by a newer request) must not clear a
			// success.
			if (seq !== settingsSeq) return;
			settingsLoaded = false;
			outputScheme = '';
			outputDir = '';
			settingsError = toCleanedError(e);
		} finally {
			if (seq === settingsSeq) settingsLoading = false;
		}
	}

	async function loadPending() {
		initialLoadComplete = false;
		resetRemovalState();
		const lease = mountLease;
		await dl.run(async () => {
			// A reload rebuilds the candidates from scratch: a leftover
			// save-retry closure would re-run a save against a fresh batch,
			// so clear it (and the hidden flag) alongside the error. A stale
			// per-book preview failure from a previous batch must not survive
			// the reload (the ids are new).
			pageError = null;
			pageRetry = null;
			pageRetryHidden = false;
			previewErrors = {};
			// A reload rebuilds the queue: the old rows' slots, cooldowns,
			// and retry counts are dead state (the ids are new). The queue's
			// reset does NOT touch the module's cross-navigation cooldown
			// deadline: that survives the navigation (Step 4).
			lookupQueue.reset();
			try {
				// Naming preview needs the root + scheme (a failure leaves
				// the previews unresolved with a retry, not a reload).
				await loadSettings();
				if (!isMounted(lease)) return;
				// Load every pending book: a single first-100 request left
				// the rest of the queue unmatchable (early books block the
				// rest), so page through the API until the total is reached.
				const pageLimit = 100;
				const books: BookWithPeople[] = [];
				let listingUsedMultiplePages = false;
				for (let page = 0; ; page++) {
					if (page > 0) listingUsedMultiplePages = true;
					const response = await get<BooksListResponse>(
						`/books?status=pending&page=${page}&limit=${pageLimit}`
					);
					if (!isMounted(lease)) return;
					books.push(...(response.books || []));
					const total = Number.isFinite(response.total) ? response.total : books.length;
					if (books.length >= total || (response.books || []).length === 0) break;
				}
				// Offset pagination can shift while rows are added or removed:
				// an absent id in a multi-page snapshot is not proof that the
				// row left pending. Only a single-page listing provides a
				// complete enough identity set to prune cached rows safely.
				if (!listingUsedMultiplePages) {
					const pendingIds = new Set(books.map((b) => b.id));
					for (const id of listCachedRowIds()) {
						if (!pendingIds.has(id)) forgetRow(id);
					}
				}
				candidates = books.map((book) => {
					const fp = fingerprintOf(book);
					const entry = getSettledRow(book.id);
					// A lookup whose INPUTS changed (source ASIN, query,
					// authors, hints, or path) while the book id stayed the
					// same is stale: drop it (keep the row's choices) and
					// run the normal lookup.
					const valid = entry && entry.fingerprint === fp ? entry : undefined;
					if (entry && !valid) invalidateLookup(book.id);
					const base = {
						upstreamOverride: book.upstream_override ?? null,
						overrideDirty: false,
						bookId: book.id,
						srcPath: book.src_path,
						title: book.title,
						coverUrl: book.cover_image_url || '',
						evidence: book.match_evidence,
						sourceAsin: book.source_asin ?? null,
						sourceAuthors: book.source_authors ?? [],
						sourceReleaseHints: book.source_release_hints,
						catalogSearchQuery: book.catalog_search_query ?? '',
						searchResults: [] as AudiobookDBBook[],
						selectedBookId: null as string | null,
						selectedReleaseId: null as string | null,
						details: { book: null, release: null, detailLoaded: false },
						// Rows start QUEUED, not loading: the lookup has not been
						// admitted yet. enqueueLookup sets loading when the queue
						// admits the row.
						loading: false,
						error: null as CleanedAdbError | null,
						errorSeq: 0,
						releaseLoading: false,
						releaseError: null as CleanedAdbError | null,
						// Rows start OUT of the save: inclusion is a deliberate
						// act (checking the row, or picking a record manually),
						// never an implicit default.
						included: false,
						inclusionRev: 0,
						seq: 0,
						manualPick: false,
						asinPick: false,
						attempts: null as MatchAttempt[] | null,
						retryPending: false,
						cooldown: null,
						removing: false,
						removingConfirming: false,
						descriptionOpen: false,
						descriptionOverflow: false,
						pickNotice: null as string | null
					};
					// The operator's choices apply to the base row WHETHER OR
					// NOT the lookup entry is valid: an unsettled row (a forced
					// lookup navigated away mid-flight, or an input/catalog-source
					// invalidation) must keep the inclusion and override the
					// operator already made, or a later save would omit them.
					const choices = getChoices(book.id);
					const withChoices = {
						...base,
						included: choices?.included ?? base.included,
						upstreamOverride: choices?.overrideDirty
							? (choices.upstreamOverride ?? null)
							: (book.upstream_override ?? null),
						overrideDirty: choices?.overrideDirty ?? false
					};
					if (!valid) return withChoices;
					return {
						...withChoices,
						// The cached run generation carries over: a hydrated
						// row's seq is the generation that committed it, so a
						// later run on this row allocates a NEW generation
						// (nextSeq) strictly above it and never repeats the
						// seq a dead instance's in-flight response carries.
						seq: valid.seq,
						selectedBookId: valid.selectedBookId,
						selectedReleaseId: valid.selectedReleaseId,
						// detailLoaded carried EXACTLY (may be false).
						details: valid.details,
						manualPick: valid.manualPick,
						asinPick: valid.asinPick,
						attempts: valid.attempts,
						searchResults: valid.searchResults,
						error: valid.error,
						releaseError: valid.releaseError
					};
				});
				if (!isMounted(lease)) return;
				if (activeId == null || !candidates.some((c) => c.bookId === activeId)) {
					activeId = candidates[0]?.bookId ?? null;
				}
				// Every pending lookup goes through the queue: three run at
				// once, the rest wait for a slot (an unbounded fan-out
				// burst the upstream free tier into 429s on a 76-book
				// import). Hydrated rows are skipped: the cache already holds
				// their settled state. A row that hydrated with a terminal
				// error is skipped too — it is a cached failure the operator
				// must Retry, not re-look-up. A row with no selection and no
				// error is a genuine fresh row and goes through the queue.
				for (const candidate of candidates) {
					if (
						!candidate.details.book &&
						candidate.selectedBookId == null &&
						!candidate.error &&
						!candidate.releaseError &&
						// A settled no-match row (a cached entry with its
						// attempt trail) is not a genuine fresh row: the
						// lookup already ran and concluded, so a revisit
						// must not re-spend catalog quota on it. The
						// operator forces a re-run via Retry.
						candidate.attempts == null
					) {
						enqueueLookup(candidate);
					} else if (candidate.selectedBookId) {
						// A hydrated row keeps its selection but the session
						// cache never stores the evidence report (the report
						// carries no snapshot version, so a cached report
						// could never be checked against the book's CURRENT
						// snapshot). Re-fetch the selection-scoped report so
						// a remount shows the evidence built against the
						// current snapshot instead of a possibly-stale one.
						void loadEvidence(candidate, false);
					}
				}
			} catch (e) {
				pageError = toCleanedError(e);
				pageRetry = null;
				pageRetryHidden = false;
			}
		});
		initialLoadComplete = true;
	}

	/** The lookup-input fingerprint of a pending book: the fields a lookup
	 *  reads (source ASIN, composed query, authors, hints) plus the source
	 *  path. A cached entry is stale when it differs, so the row re-looks-up
	 *  instead of hydrating a result the inputs no longer support. */
	function fingerprintOf(book: BookWithPeople): string {
		return JSON.stringify({
			asin: book.source_asin?.value ?? '',
			query: book.catalog_search_query?.trim() || stripExtension(book.title),
			ordinal: sourcePositionFromText(book.title),
			authors: book.source_authors ?? [],
			hints: book.source_release_hints ?? null,
			path: book.src_path
		});
	}

	/** The same fingerprint, rebuilt from a CANDIDATE's source fields (the
	 *  commit path reads the candidate, the hydrate path the fresh book). */
	function fingerprintOfCandidate(candidate: MatchCandidate): string {
		return JSON.stringify({
			asin: candidate.sourceAsin?.value ?? '',
			query: candidate.catalogSearchQuery.trim() || stripExtension(candidate.title),
			ordinal: sourcePositionFromText(candidate.title),
			authors: candidate.sourceAuthors,
			hints: candidate.sourceReleaseHints ?? null,
			path: candidate.srcPath
		});
	}

	/** The outcome of one autoMatch run. A 429 (rate limit) is reported so
	 *  the queue can pause admission and retry the row after the delay;
	 *  every other error is permanent for this attempt and the row stays
	 *  failed with the row's message. */
	interface AutoMatchOutcome {
		rateLimited: boolean;
		retryAfterMs?: number;
		/** The run's OWN generation (candidate.seq after the bump): the seq
		 *  the run recorded any error under. startLookup compares it with
		 *  candidate.errorSeq so a superseded run's settle never clears an
		 *  error a newer generation recorded. */
		runSeq: number;
		/** The catalog-source generation the run captured at its start.
		 *  commitSettled refuses to write when the current generation has
		 *  moved past it (a Settings source change landed mid-run). */
		gen: number;
	}

	/** True when a newer generation (a manual pick or a retry) superseded
	 *  this run. The superseded run still owns the queue slot it was
	 *  admitted under, so release it — the admission's OWN token, so a
	 *  retry that re-admitted the row keeps its new slot; otherwise the
	 *  slot leaks and the remaining rows wait forever. */
	function supersededRun(candidate: MatchCandidate, seq: number, admission: LookupAdmission): boolean {
		if (seq === candidate.seq) return false;
		lookupQueue.settle(admission);
		return true;
	}

	/** Records one stage of the attempt trail on the candidate. The trail is
	 *  rebuilt from scratch on every autoMatch run (a retry re-runs the whole
	 *  sequence), so a stale stage never survives into a new run. */
	function recordAttempt(candidate: MatchCandidate, attempt: MatchAttempt) {
		(candidate.attempts ??= []).push(attempt);
	}

	async function autoMatch(candidate: MatchCandidate, admission: LookupAdmission, force = false): Promise<AutoMatchOutcome> {
		const seq = (candidate.seq = nextSeq());
		// The run's catalog-source generation, captured ONCE at its start:
		// every return carries it, and commitSettled refuses to write when
		// the current generation has moved past it. A Settings source change
		// that lands while this run is in flight invalidates every cached
		// lookup and refuses this run's late commit.
		const gen = captureGeneration();
		// A new run rebuilds the trail: the previous run's stages are dead
		// state once the operator retries or re-picks.
		candidate.attempts = [];
		// The stage currently running: when the run throws, the catch names
		// THIS stage as the one that failed, so the error line distinguishes
		// a search that could not reach the catalog from a record fetch that
		// could not load.
		let stage: MatchAttempt['kind'] = 'asin';
		let stageQuery: string | undefined;
		try {
			// ASIN fast path: resolve directly when the source carries a
			// present, unambiguous ASIN. An empty/missing value (status
			// 'present' is never paired with one, but 'ambiguous'/'missing'/
			// 'unknown' carry no value) falls through to title search.
			const asin = candidate.sourceAsin?.status === 'present'
				? candidate.sourceAsin.value
				: undefined;
			if (asin) {
				stageQuery = asin;
				const hit = await searchByASIN(asin, force);
				if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
				recordAttempt(candidate, {
					kind: 'asin',
					query: asin,
					outcome: hit ? 'matched' : 'none'
				});
				if (hit) {
					// The ASIN lookup SUCCEEDED: from here the run is loading
					// the record and its edition, so a later failure names the
					// fetch, not the ASIN that already resolved.
					stage = 'fetch';
					stageQuery = undefined;
					candidate.selectedBookId = hit.id;
					candidate.details = { book: null, release: null, detailLoaded: false };
					// The by-asin payload lacks `external` and `series`, which
					// the save derives the asin and series from. Fetch the
					// canonical detail (the title path's include set) so the
					// save carries both; a detail-fetch failure keeps the
					// already-resolved by-asin book. detailLoaded marks
					// whether the canonical detail (not the by-asin hit) is
					// what the save will read: an unverified hit must not
					// clear a previously captured ASIN (saveMatches retries
					// the detail before saving).
					let book = hit;
					let detailLoaded = false;
					try {
						book = await getBookDetail(hit.id, force);
						detailLoaded = true;
					} catch {
						book = hit;
					}
					if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
					candidate.searchResults = [book];
					// Read the edition the CATALOG resolved for this ASIN
					// (matchedReleaseId), captured BEFORE the detail swap: the
					// canonical detail decoder does not carry the field, so a
					// later read would always miss it. The selection rule:
					// the matched release when the book's release list holds
					// it, the only release when there is exactly one, and NO
					// edition otherwise (the operator chooses) — never the
					// first release by default, which is how a two-release book
					// saved the wrong edition's title and runtime.
					const releaseId = selectReleaseId(book, hit.matchedReleaseId);
					const release = releaseId ? await getReleaseDetail(releaseId, force) : null;
					if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
					candidate.details = { book, release, detailLoaded };
					candidate.selectedReleaseId = release?.id ?? null;
					candidate.manualPick = false;
					candidate.asinPick = true;
					recordAttempt(candidate, { kind: 'fetch', outcome: 'matched' });
					void loadEvidence(candidate, force);
					lookupQueue.settle(admission);
					return { rateLimited: false, runSeq: seq, gen };
				}
			}
			// Title search fallback. A leading volume ordinal ("01 Apex …")
			// drowns the term in upstream's many "01"-titled books, so when
			// the full query yields no confident hit, retry with the ordinal
			// stripped: the term alone searches properly. The retry scores
			// against the CORE query, not the decorated title: the ordinal
			// is search noise, not title content, so a longer correct hit
			// ("Apex Shifter Omnibus: A Shifter Romance") must not lose the
			// containment gate on the ordinal token. The stripped ordinal is
			// carried into the retry's gate so the retry never auto-selects a
			// different-numbered record: "03 Starship Tigress" keeps its
			// position gate, and a leading number that is title content
			// ("12 Rules for Life") also stays gated ("21 Rules for Life"
			// must not win).
			const fullQuery = catalogSeedQuery(candidate);
			stage = 'title-search';
			stageQuery = fullQuery;
			let hits = await searchBooks(fullQuery, force);
			if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
			recordAttempt(candidate, {
				kind: 'title-search',
				query: fullQuery,
				results: hits.length,
				outcome: hits.length > 0 ? 'matched' : 'none'
			});
			// Only auto-select a result that clearly IS the source: the
			// shorter title's tokens must be fully contained in the other
			// (containment >= 0.9). Blindly taking hits[0] attaches unrelated
			// books (e.g. a "Ghost Stories" hit on a "Forbidden Grove" folder).
			// The gate scores THE QUERY'S OWN string, not the filename title:
			// the composed query embeds the source's title (author/narrator
			// stripped below), so scoring the filename diverges in exactly the
			// motivating case — filename "Book 7" with embedded title
			// "Winter's Lament" — and leaves the row listed but unselected.
			// authorPrefix strips the query's author credit from the scored
			// string, and the position gate still reads the FULL title, so a
			// different-numbered record never wins on the embedded title.
			let best = bestContainedHit(fullQuery, hits, candidate.sourceAuthors);
			if (!best) {
				const coreQuery = coreSearchQuery(fullQuery);
				if (coreQuery && coreQuery !== fullQuery) {
					// The retry's discovery query is broader than the source's
					// title, so its own ordinal read is meaningless: keep the
					// FULL title's asserted position for the gate.
					let retryHits: AudiobookDBBook[];
					// The fallback search itself failed: record it as a failed
					// attempt, not a zero-result search. A failure must not
					// discard the first-pass hits: they stay as the picker's
					// manual options. An HTTP 429 is NOT a failed search: it
					// rethrows to the run's catch so the queue's bounded
					// automatic retry (startLookup → pauseFor) owns the row —
					// settling here as a no-match would swallow the rate limit
					// and never arm the retry.
					let fallbackFailed = false;
					try {
						retryHits = await searchBooks(coreQuery, force);
					} catch (e) {
						if (e instanceof ApiError && e.status === 429) throw e;
						fallbackFailed = true;
						retryHits = [];
					}
					if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
					recordAttempt(candidate, {
						kind: 'title-search',
						query: coreQuery,
						results: retryHits.length,
						outcome: retryHits.length > 0 ? 'matched' : fallbackFailed ? 'failed' : 'none'
					});
					best = bestContainedHit(coreQuery, retryHits, candidate.sourceAuthors, coreQuery, sourcePositionFromText(candidate.title));
					if (retryHits.length > 0) {
						// Merge the retry results into the picker list (by ID,
						// first pass first) instead of overwriting: the first
						// pass's options stay available for manual selection
						// even when no retry hit wins the gate.
						const seenIds = new Set(hits.map((hit) => hit.id));
						hits = hits.concat(retryHits.filter((hit) => !seenIds.has(hit.id)));
					}
				}
			}
			candidate.searchResults = hits;
			// The containment gate's outcome: a hit was accepted, or the
			// searched records were all rejected as not close enough.
			if (hits.length > 0) {
				recordAttempt(candidate, {
					kind: 'gate',
					outcome: best ? 'matched' : 'rejected'
				});
			}
			if (best) {
				candidate.selectedBookId = best.id;
				candidate.details = { book: null, release: null, detailLoaded: false };
				stage = 'fetch';
				stageQuery = undefined;
				const book = await getBookDetail(best.id, force);
				if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
				const release = await autoMatchRelease(candidate, book, seq, force);
				if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
				// The title path's book is ALWAYS the canonical detail (a
				// fetch failure throws out of autoMatch, so it is not
				// savable): detailLoaded is true.
				candidate.details = { book, release, detailLoaded: true };
				candidate.selectedReleaseId = release?.id ?? null;
				candidate.manualPick = false;
				recordAttempt(candidate, { kind: 'fetch', outcome: 'matched' });
				void loadEvidence(candidate, force);
			}
			// A terminal result (matched, or no confident match): the slot
			// is free and the next queued lookup may run.
			lookupQueue.settle(admission);
			return { rateLimited: false, runSeq: seq, gen };
		} catch (e) {
			// A superseded run must not pause the queue for a 429 that
			// belongs to an older generation. Release its own slot and let
			// the current run own the row.
			if (supersededRun(candidate, seq, admission)) return { rateLimited: false, runSeq: seq, gen };
			const rateLimited = e instanceof ApiError && e.status === 429;
			candidate.error = toCleanedError(e);
			candidate.errorSeq = seq;
			// The run stopped at the stage that was running: record it so the
			// error line names WHERE the sequence broke (the search that
			// could not reach the catalog, or the record fetch that could
			// not load), not just that something failed.
			recordAttempt(candidate, { kind: stage, query: stageQuery, outcome: 'failed' });
			// A terminal failure releases the slot. A 429 is not terminal:
			// startLookup's pauseFor releases it and owns the attempt count.
			// Settling here would reset the count to zero before pauseFor
			// increments it, so the row would retry forever instead of
			// stopping at the attempt limit.
			if (!rateLimited) lookupQueue.settle(admission);
			return { rateLimited, retryAfterMs: rateLimited ? e.retryAfterMs ?? undefined : undefined, runSeq: seq, gen };
		} finally {
			if (seq === candidate.seq) candidate.loading = false;
		}
	}

	function releaseScoreSource(
		candidate: MatchCandidate,
		book: AudiobookDBBook
	): Omit<ReleaseScoreInput, 'release'> | null {
		const hints = candidate.sourceReleaseHints;
		if (
			!hints ||
			!(hints.narrators?.length || hints.runtime_ms || hints.date || hints.publisher || hints.language || hints.volume)
		) return null;
		if (
			candidate.sourceAuthors.length > 0 &&
			hitHasKnownAuthors(book) &&
			authorOverlap(candidate.sourceAuthors, book) === 0
		) return null;
		return {
			sourceNarrators: hints.narrators ?? [],
			sourceRuntimeMs: hints.runtime_ms ?? 0,
			sourceDate: hints.date ?? '',
			sourcePublisher: hints.publisher ?? '',
			sourceLanguage: hints.language,
			sourceVolume: hints.volume ?? 0
		};
	}

	/** The scorer's answer for a multi-release book: the uniquely supported
	 *  release (`best`, the automatic selection) and every release ranked
	 *  closest-first (`rankedIds`, input order on ties) — the ranking drives
	 *  the VISIBLE edition choices; the automatic selection stays on `best`.
	 *  Null when a partial list cannot establish the ranking. */
	function closestRelease(book: AudiobookDBBook, source: Omit<ReleaseScoreInput, 'release'>) {
		const inputs: ReleaseScoreInput[] = [];
		for (const option of book.releases) {
			const release = editionDetails[option.id]?.release;
			// A partial list cannot establish that a release is unique.
			if (release?.id !== option.id) return null;
			inputs.push({ ...source, release });
		}
		const { best, ranked } = pickClosestRelease(inputs);
		return {
			best: best ? editionDetails[best.id].release : null,
			rankedIds: ranked.map((score) => score.id)
		};
	}

	async function autoMatchRelease(candidate: MatchCandidate, book: AudiobookDBBook, seq: number, force = false) {
		const single = selectReleaseId(book, null);
		if (single) return getReleaseDetail(single, force);
		if ((book.releases?.length ?? 0) < 2) return null;
		const source = releaseScoreSource(candidate, book);
		if (!source) return null;
		let remaining = AUTO_RELEASE_REQUEST_BUDGET;
		for (const option of book.releases) {
			// A forced run deleted its release memos above, so every forced
			// release counts as uncached: the budget must still bound forced
			// fetches. The decrement runs for EVERY option (a forced run
			// counts each sibling it would fetch), so a forced run over a
			// book with more releases than the budget stops like a normal
			// run instead of spending one request per sibling.
			if ((!force || !releaseRequests.has(option.id)) && --remaining < 0) return null;
		}
		// Only the title-gated book gets this budget. Stop on the first missing
		// detail rather than guessing from the siblings that did load.
		for (const option of book.releases) {
			if (seq !== candidate.seq) return null;
			try {
				await getReleaseDetail(option.id, force);
			} catch (e) {
				// A 429 is not an optional-detail failure: rethrow it so the
				// queue's bounded retry path (startLookup → pauseFor) owns the
				// row instead of the row settling as a book-only match. Every
				// other failure keeps the "Choose edition" fallback.
				if (e instanceof ApiError && e.status === 429) throw e;
				return null;
			}
		}
		return closestRelease(book, source)?.best ?? null;
	}

	// Returns the best hit whose title is near-fully token-contained by (or
	// contains) the source title, or null when no hit is a confident match.
	// sourceAuthors (the source's own credits) are sliced off the source
	// string first: a catalog title never contains them, so "Micky Carre -
	// Love the Bombshells 2" would otherwise cap at 4/6 containment and the
	// exact record would never auto-select. Slicing the prefix off the STRING
	// (not deleting its tokens from a set) keeps a repeated title word ("John
	// Love - Love the Bombshells 2") in the score.
	// searchQuery, when supplied, is the query the hits were searched with
	// (the retry's stripped core query): a hit's position is read against the
	// query's vocabulary, not the decorated title. sourcePosition is the FULL
	// title's asserted position ("01 Apex …" → 1) when it differs from what
	// the search query itself yields.
	function bestContainedHit(
		sourceTitle: string,
		hits: AudiobookDBBook[],
		sourceAuthors: string[] = [],
		searchQuery?: string,
		sourcePosition: number | null = null
	): AudiobookDBBook | null {
		const ordinalSource = searchQuery ?? sourceTitle;
		let srcTokens = titleTokens(ordinalSource);
		// Strip an author credit only when it is PREFIXED to the title
		// ("Micky Carre - Love the Bombshells 2"): the credit must appear at
		// the start of the source title, so a title word that merely happens
		// to match an author name ("Love the Bombshells 2" with author
		// "Love") is not silently dropped from the containment score. The
		// credit is stripped BEFORE the ordinal read below: a decorated
		// title ("Micky Carre : Starship Tigress 3") must not mask the
		// trailing position number from the gate.
		let strippedSource = ordinalSource;
		if (sourceAuthors.length > 0) {
			const prefix = authorPrefix(ordinalSource, sourceAuthors);
			if (prefix) {
				strippedSource = ordinalSource.slice(prefix.length);
				srcTokens = titleTokens(strippedSource);
			}
		}
		if (srcTokens.size === 0) return null;
		// The gate's position: the full title's asserted position when
		// supplied, otherwise the STRIPPED title's own read (the author
		// credit is not the position). A 4-digit leading number is a year
		// (title content), not a position, so the retry's core query never
		// carries one.
		const effectivePosition =
			sourcePosition ?? sourcePositionFromText(strippedSource) ?? null;
		let best: AudiobookDBBook | null = null;
		let bestScore = 0;
		let bestAuthorOverlap = 0;
		for (const hit of hits) {
			const hitTokens = titleTokens(hit.title);
			if (hitTokens.size === 0) continue;
			// The position gate comes FIRST: it compares the source's asserted
			// position against the hit's, and an earlier hit that fails the
			// gate must not let a later hit replace it (the replacement below
			// only compares scores and author ties). A source asserting a
			// position and a hit asserting a DIFFERENT one are not the same
			// book ("Warlock: Book Three" against "Warlock, Book 1"). A hit
			// that asserts no position is not rejected for that alone.
			if (effectivePosition !== null) {
				const hitPositionRead = hitPosition(hit) ?? catalogSeriesPosition(hit);
				if (hitPositionRead !== null && hitPositionRead !== effectivePosition) continue;
			}
			const inter = setIntersection(srcTokens, hitTokens);
			const smaller = Math.min(srcTokens.size, hitTokens.size);
			const score = inter / smaller;
			if (score < 0.9) continue;
			// A hit whose KNOWN authors disagree with the source's is not
			// eligible at all ("Escaping Gravity" by Lori Garver vs a source
			// crediting Bruce Sentar): zero overlap means the source names
			// none of the hit's authors, so the record is a manual option,
			// never an auto-select. A hit carrying NO author data stays
			// eligible (the source cannot be checked against it), and among
			// eligible hits more overlap still wins the tie.
			const overlap = authorOverlap(sourceAuthors, hit);
			if (sourceAuthors.length > 0 && overlap === 0 && hitHasKnownAuthors(hit)) continue;
			if (best !== null && score < bestScore) continue;
			if (best === null || score > bestScore) {
				best = hit;
				bestScore = score;
				bestAuthorOverlap = overlap;
				continue;
			}
			// score === bestScore: the author tie-break. A hit with no
			// overlap never beats one that overlaps.
			if (overlap <= bestAuthorOverlap) continue;
			best = hit;
			bestAuthorOverlap = overlap;
		}
		return best;
	}

	/** The position a catalog record asserts for itself: its title first,
	 *  then its subtitle, then the catalog's own series position. Null when
	 *  the record asserts no single position, which is not a rejection: the
	 *  gate only compares two asserted positions. */
	function hitPosition(hit: AudiobookDBBook): number | null {
		return (
			positionFromText(hit.title) ??
			positionFromText(hit.subtitle) ??
			catalogSeriesPosition(hit)
		);
	}

	/** The position a SOURCE title asserts, read across the whole string:
	 *  the main segment first, then the subtitle segment. The subtitle is
	 *  part of the source's own title ("Warlock: Book Three"), so a word
	 *  form there still asserts a position. A hit's subtitle is a different
	 *  matter: its own segment, not the source's. */
	function sourcePositionFromText(text: string | null | undefined): number | null {
		if (!text) return null;
		const trimmed = text.replace(/^\s*[-–—:]+/, '');
		for (const segment of trimmed.split(/:\s/)) {
			const position = positionFromText(segment);
			if (position !== null) return position;
		}
		return null;
	}

	/** The source title's leading author-credit prefix when one of the
	 *  source's author names opens the title ("Micky Carre - …"), else null.
	 *  A credit that only appears mid-title is part of the title and is not
	 *  stripped. The credit ends at a separator (" - ", ": ", " — ") or at a
	 *  whitespace boundary: an intake-derived title loses the separator
	 *  ("Micky Carre Love The Bombshells 2" — deriveTitle replaces '-' with
	 *  a space), so the credit is recognized by the boundary instead of the
	 *  separator alone. */
	function authorPrefix(sourceTitle: string, sourceAuthors: string[]): string | null {
		const trimmed = sourceTitle.trim();
		for (const author of sourceAuthors) {
			const name = author.trim().toLowerCase();
			if (!name) continue;
			// A SINGLE-token credit is stripped only at an explicit
			// separator ("Love - The Bombshells 2"): at a bare whitespace
			// boundary it could be the title's own first word ("Love the
			// Bombshells 2" with author "Love"), which the containment
			// score must keep. A multi-word name is an unambiguous credit.
			const singleToken = !name.includes(' ');
			if (!trimmed.toLowerCase().startsWith(name)) continue;
			const rest = trimmed.slice(name.length);
			// A title that EQUALS the author name has no title content once
			// the name is stripped: returning the whole string would give
			// the containment gate zero tokens and reject the exact
			// catalog hit (finding R6). The name stays part of the title.
			if (rest === '') return null;
			if (singleToken) {
				if (/^\s[-–—:]/.test(rest)) return trimmed.slice(0, name.length);
				continue;
			}
			// A multi-word name is an unambiguous credit, so it is stripped
			// at a whitespace OR separator boundary ("Micky Carre: Love the
			// Bombshells 2", "Micky Carre - …"). BOTH alternatives are
			// anchored: an unanchored separator could match later in the
			// rest ("John Smith" against "John Smithson: The Lost World 3"
			// would strip the credit out of the middle of "Smithson" at the
			// colon). The single-token rule above stays unchanged.
			if (/^(?:\s|[-–—:])/.test(rest)) return trimmed.slice(0, name.length);
		}
		return null;
	}

	/** The catalog's series position for a hit when its relation carries
	 *  one; null when the hit has no series relation or no usable position.
	 *  Upstream sends the relation in two shapes: detail payloads carry
	 *  `series` as objects ({seriesId, position}), while search hits re-marshal
	 *  it as the bare NAMES with the objects in `seriesWithId`. A position is
	 *  a number, a numeric string ("3"), or an object whose value/label is
	 *  numeric, so all three shapes are normalized here. A range ("1-4") has
	 *  no single position and stays unusable. */
	function catalogSeriesPosition(hit: AudiobookDBBook): number | null {
		for (const entry of seriesEntries(hit)) {
			const position = normalizeSeriesPosition(
				typeof entry === 'object' && entry !== null ? (entry as { position?: unknown }).position : null
			);
			if (position !== null) return position;
		}
		return null;
	}

	/** Every series relation a record carries, from whichever shape the
	 *  payload used. Bare-name strings carry no position and are skipped by
	 *  the caller's normalizer. */
	function seriesEntries(hit: AudiobookDBBook): unknown[] {
		return [...(hit.series ?? []), ...(hit.seriesWithId ?? [])];
	}

	/** Normalizes one raw series position value (number, numeric string, or
	 *  {value,label} object) to a positive 1-3-digit integer, or null when
	 *  it is not one (a range like "1-4", a 4-digit year, a blank, or an
	 *  unexpected shape). The 1-3-digit width matches coreSearchQuery: a
	 *  4-digit number is a year, not a position. */
	function normalizeSeriesPosition(value: unknown): number | null {
		let text: string;
		if (typeof value === 'number') {
			text = String(value);
		} else if (typeof value === 'string') {
			text = value.trim();
		} else if (value !== null && typeof value === 'object') {
			const record = value as Record<string, unknown>;
			// value wins over label; an unusable value falls through to the
			// label ({"value": 1.0, "label": "1"}). Mirror the Go flexText
			// decoder: only a string or number is a usable candidate, so an
			// object-shaped value (or a bool/array) is skipped and the label
			// is tried instead — the same rule flexInt applies.
			const candidates = [record.value, record.label];
			text = '';
			for (const cand of candidates) {
				if (typeof cand === 'number' || typeof cand === 'string') {
					text = String(cand).trim();
					if (text !== '') break;
				}
			}
		} else {
			return null;
		}
		if (!/^\d{1,3}$/.test(text)) return null;
		const n = parseInt(text, 10);
		return n > 0 ? n : null;
	}

	/** How many of the source's author credits the hit's author credits
	 *  name (0 when either side has none). A catalog author name may carry
	 *  a MULTI-CREDIT tag ("Alice Smith, Bob Jones", "Alice & Bob") — the
	 *  Go side splits credits on `,`/`;`/`&`/`and` (creditSeparator) — so
	 *  each hit name is split the same way and its parts normalized before
	 *  comparing (finding R7): a source credit "Alice Smith" then overlaps
	 *  the combined hit name, while a hit with no overlapping part stays
	 *  at zero overlap. */
	function authorOverlap(sourceAuthors: string[], hit: AudiobookDBBook): number {
		if (sourceAuthors.length === 0) return 0;
		const hitAuthors = new Set<string>();
		for (const person of rolePeople(hit, null, 'author')) {
			for (const part of splitCreditNames(person.name)) {
				hitAuthors.add(part);
			}
		}
		let n = 0;
		for (const author of sourceAuthors) {
			if (hitAuthors.has(author.toLowerCase())) n++;
		}
		return n;
	}

	/** True when the hit carries at least one author credit: the hit HAS
	 *  author data that can disagree with the source's, as opposed to no
	 *  author data at all (which neither agrees nor conflicts). */
	function hitHasKnownAuthors(hit: AudiobookDBBook): boolean {
		return rolePeople(hit, null, 'author').length > 0;
	}

	/** Drops a leading volume ordinal ("01 ", "1 ") from a search query:
	 *  upstream ranks its many "01"-titled books above the real title, and
	 *  the term alone searches properly. A four-digit leading number
	 *  ("1984") is part of the title, not an ordinal, so it stays. */
	function coreSearchQuery(query: string): string {
		const stripped = query.replace(/^\s*\d{1,3}(?=\s)/, '').trim();
		return stripped || query;
	}

	function titleTokens(s: string): Set<string> {
		return new Set(
			s
				.toLowerCase()
				.replace(/[^a-z0-9]+/g, ' ')
				.split(' ')
				.filter(Boolean)
		);
	}

	function setIntersection(a: Set<string>, b: Set<string>): number {
		let n = 0;
		for (const t of a) if (b.has(t)) n++;
		return n;
	}

	/** The edition a book selection resolves to: the release the catalog
	 *  matched (matchedReleaseId) when the book's own release list holds
	 *  it, the book's only release when there is exactly one, and no
	 *  edition otherwise — the operator picks one. A matched release the
	 *  list does not carry is not selected (a stale id points nowhere).
	 *  `matched` is the by-ASIN payload's answer, which the canonical
	 *  detail payload does not repeat, so the caller captures it first. */
	function selectReleaseId(
		book: AudiobookDBBook,
		matched: string | null | undefined
	): string | null {
		const releases = book.releases ?? [];
		const matchedId = matched?.trim();
		if (matchedId && releases.some((option) => option.id === matchedId)) return matchedId;
		return releases.length === 1 ? releases[0].id : null;
	}

	/** Appends refresh=1 to a built catalog path (the server cache's
	 *  refresh bypass: it skips the cache lookup, re-fetches upstream, and
	 *  upserts the fresh body under the canonical key). `?` when the path
	 *  carries no query string, `&` when it does. */
	function withRefresh(path: string): string {
		return path + (path.includes('?') ? '&' : '?') + 'refresh=1';
	}

	// The 429 cooldown deadline is PAGE-LOCAL: the queue's clock is
	// performance.now()-based (its fake-timer tests drive it), and the
	// deadline must die with the component so a remount starts a fresh
	// cycle. A wall-clock deadline in the session cache would mix clock
	// domains: getCatalog would sleep for the whole wall-clock window
	// after any 429, stranding every later lookup.
	function extendCatalogCooldown(ms: number) {
		catalogCooldownUntil = Math.max(catalogCooldownUntil, performance.now() + ms);
	}

	async function waitForCatalogCooldown() {
		while (catalogCooldownUntil > performance.now()) {
			await sleep(Math.ceil(catalogCooldownUntil - performance.now()));
		}
	}

	async function getCatalog<T>(path: string): Promise<T> {
		const { signal } = catalogController;
		while (!signal.aborted && catalogCooldownUntil > performance.now()) {
			catalogCooldown ??= waitForCatalogCooldown().finally(() => { catalogCooldown = undefined; });
			await catalogCooldown;
		}
		signal.throwIfAborted();
		try {
			return await get<T>(path, { signal });
		} catch (e) {
			if (e instanceof ApiError && e.status === 429) {
				// Pause immediately, before a freed request slot can start more
				// work. The row retry queue can extend this for later attempts.
				extendCatalogCooldown(e.retryAfterMs ? Math.min(e.retryAfterMs, 60_000) : defaultBackoffMs(0));
			}
			throw e;
		}
	}

	/** Resolves an ASIN to its catalog book. Returns null ONLY for a 404
	 *  (the ASIN is not in the catalog, so the title search is the next
	 *  honest attempt); every other failure is re-thrown, because a 429,
	 *  a 500, or a timeout says nothing about the title and must not turn
	 *  into a title guess. */
	async function searchByASIN(asin: string, force = false): Promise<AudiobookDBBook | null> {
		try {
			const path = `/search/by-asin/${encodeURIComponent(asin)}`;
			return await getCatalog<AudiobookDBBook>(force ? withRefresh(path) : path);
		} catch (e) {
			// The status decides the fallback: 404 means "not in the
			// catalog", so the title search is the next honest attempt.
			// Any other failure says nothing about the title and is
			// re-thrown as the row's error.
			if (e instanceof ApiError && e.status === 404) return null;
			throw e;
		}
	}

	async function searchBooks(query: string, force = false): Promise<AudiobookDBBook[]> {
		if (!query.trim()) return [];
		const path = `/search?query=${encodeURIComponent(query.trim())}&types=books&take=10`;
		const response = await getCatalog<SearchResponse>(force ? withRefresh(path) : path);
		return (response.results || [])
			.filter((hit: SearchHit) => hit.type === 'books' || hit.type === 'book')
			.map((hit: SearchHit) => hit.data as AudiobookDBBook);
	}

	// ── Detail loading + per-page caches ───────────────────────

	function getBookDetail(bookId: string, force = false): Promise<AudiobookDBBook> {
		// A forced re-fetch must not be answered from the memo: delete the
		// entry so a fresh request with refresh=1 is issued. The error
		// cleanup below is guarded by an identity compare, so an older
		// in-flight failure cannot delete the newer forced request.
		if (force) bookRequests.delete(bookId);
		const cached = bookRequests.get(bookId);
		if (cached) return cached;
		let path = `/search/books/${bookId}?include=releases,people,series,images,external,genres`;
		if (force) path = withRefresh(path);
		const request = getCatalog<AudiobookDBBook>(path);
		bookRequests.set(bookId, request);
		void request.catch(() => {
			if (bookRequests.get(bookId) === request) bookRequests.delete(bookId);
		});
		return request;
	}

	async function fetchRelease(releaseId: string, force = false): Promise<AudiobookDBRelease> {
		if (activeReleaseRequests < RELEASE_REQUEST_CONCURRENCY) {
			activeReleaseRequests++;
		} else {
			await new Promise<void>((resume) => releaseWaiters.push(resume));
		}
		try {
			let path = `/search/releases/${releaseId}?include=book,chapterDetail,external,images,language,people,publishers`;
			if (force) path = withRefresh(path);
			return await getCatalog<AudiobookDBRelease>(path);
		} finally {
			// Hand the slot directly to the next request so it stays reserved
			// while that request rechecks the shared cooldown.
			const next = releaseWaiters.shift();
			if (next) next();
			else activeReleaseRequests--;
		}
	}

	function getReleaseDetail(releaseId: string, force = false): Promise<AudiobookDBRelease> {
		// A forced re-fetch must not be answered from the memo: delete the
		// entry (the error cleanup below is guarded by an identity compare,
		// so an older in-flight failure cannot delete the newer forced
		// request) and keep the editionDetails loading state, then re-fetch.
		if (force) releaseRequests.delete(releaseId);
		const cached = releaseRequests.get(releaseId);
		if (cached) return cached;
		editionDetails[releaseId] = { release: null, loading: true, error: null };
		const request = fetchRelease(releaseId, force).then(
			(release) => {
				// Only the CURRENT request for this id may write the memo
				// and edition state: a forced re-fetch deletes the old
				// entry, so a late success from the older request must not
				// overwrite the newer one's state.
				if (releaseRequests.get(releaseId) === request) {
					editionDetails[releaseId] = { release, loading: false, error: null };
				}
				return release;
			},
			(e) => {
				// Mirror getBookDetail's identity guard: an older in-flight
				// failure must not delete the newer forced request or
				// overwrite its edition state.
				if (releaseRequests.get(releaseId) === request) {
					releaseRequests.delete(releaseId);
					editionDetails[releaseId] = { release: null, loading: false, error: toCleanedError(e) };
				}
				throw e;
			}
		);
		releaseRequests.set(releaseId, request);
		return request;
	}

	/** Load an option's canonical book and its sole release, if any.
	 *  Multi-release options use the shared details only when available.
	 *  A failed entry stays cached until the option is explicitly retried
	 *  (reopening the picker or its retry control). */
	function hydrateBook(bookId: string, allowRetry = false) {
		const existing = hydration[bookId];
		if (existing?.loading) return;
		if (existing && !(allowRetry && existing.error)) return;
		hydration[bookId] = { book: null, release: null, loading: true, error: null, detailLoaded: false };
		void (async () => {
			try {
				// The book comes from getBookDetail (the `external` include),
				// so a successful hydration is canonical: detailLoaded true.
				const book = await getBookDetail(bookId);
				const releaseId = selectReleaseId(book, null);
				const release = releaseId ? await getReleaseDetail(releaseId) : null;
				// A selection or edition change may have published newer,
				// authoritative metadata while this request was in flight.
				if (!hydration[bookId]?.loading) return;
				hydration[bookId] = { book, release, loading: false, error: null, detailLoaded: true };
			} catch (e) {
				if (!hydration[bookId]?.loading) return;
				hydration[bookId] = {
					book: null,
					release: null,
					loading: false,
					error: toCleanedError(e),
					detailLoaded: false
				};
			}
		})();
	}

	function hydrateOptions(books: AudiobookDBBook[], allowRetry = false) {
		for (const book of books) hydrateBook(book.id, allowRetry);
	}

	function retryHydration(bookId: string) {
		hydrateBook(bookId, true);
	}

	function hydrateEditions(releases: { id: string }[]) {
		for (const option of releases) {
			if (releaseRequests.has(option.id)) continue;
			// The shared detail entry exposes failures and allows the picker
			// to retry on reopen or on an explicit edition selection.
			void getReleaseDetail(option.id).catch(() => {});
		}
	}

	$effect(() => {
		if (mode !== 'focused' || active?.bookId !== changePanelBookId) return;
		const releases = active?.details.book?.releases;
		if (releases && releases.length > 1) untrack(() => hydrateEditions(releases));
	});

	$effect(() => {
		if (mode !== 'focused' || !active || !expandedSearchBookId) return;
		const hit = searchResults.find((result) => result.id === expandedSearchBookId);
		if (!hit) return;
		const releases = optionBook(active, hit).releases;
		if (releases && releases.length > 1) untrack(() => hydrateEditions(releases));
	});

	// ── Selection + edition changes (race-guarded) ─────────────

	// Exported (on the Svelte 5 mount() proxy) so tests can drive a pick
	// directly (the picker UI is focused-mode-only).
	// `manual` is selection PROVENANCE (the "Selected manually" badge, kept by
	// a later Retry); `include` is the separate CONFIRMATION intent that may
	// add the row to the save set. They default together — a picker/search
	// pick is both — but a Retry/Verify re-fetch is neither a new pick nor a
	// new confirmation, so it passes `include: false`.
	export async function selectResult(
		candidate: MatchCandidate,
		bookId: string,
		manual: boolean,
		include = manual,
		releaseId?: string | null,
		force = false
	) {
		// A save in flight preflights and builds payloads from the current
		// selection; swapping the selection mid-save would let the preflight
		// restore a stale book onto the new release. Block re-selection.
		if (saving || removingMany || !candidates.includes(candidate)) return;
		// Inclusion edits made while this pick's fetches are pending win: the
		// row's box and the batch bar stay live during loading, and this pick
		// must not silently undo the operator's latest choice.
		const inclusionRev = candidate.inclusionRev;
		// Re-picking the already-loaded record keeps its edition: resetting to
		// the default release would silently discard a deliberate choice.
		// Errors still fall through to a real retry below. detailLoaded is
		// REQUIRED: a by-ASIN fallback hit is loaded but UNVERIFIED (lacking
		// `external`), so re-picking it must not take this fast path — that
		// would keep the hit canonical-true and Verify could never repair it.
		// A FORCED re-pick must NEVER take this fast path: the forced flag
		// exists so the pick issues a real request with refresh=1 (the
		// server cache re-fetches). Returning the already-loaded record
		// would silently ignore force and keep a stale canonical detail
		// (and its evidence) alive. The fast path stays for the UNFORCED
		// re-selection of the loaded record.
		const sameLoaded =
			!force &&
			candidate.details.book?.id === bookId &&
			candidate.selectedBookId === bookId &&
			candidate.details.detailLoaded &&
			!candidate.error &&
			!candidate.releaseError &&
			!candidate.releaseLoading &&
			(releaseId == null || releaseId === candidate.selectedReleaseId);
		if (sameLoaded) {
			const book = candidate.details.book;
			if (book) {
				const release = candidate.details.release;
				candidate.manualPick = manual || candidate.manualPick;
				// Re-picking the loaded record is still a manual confirmation:
				// put it back in the save set. Automatic re-selections never
				// rewrite inclusion (an explicit exclusion stands). Nothing
				// awaits here, so no inclusion edit can interleave.
				if (include) {
					candidate.included = true;
					// A pick-driven inclusion is an operator choice: record it
					// so it survives navigation (merge keeps the override fields).
					setChoices(candidate.bookId, { included: true });
				}
				// The cached book may be the by-ASIN fallback hit (lacking
				// `external`), not a canonical detail: carry the candidate's
				// own detailLoaded, never assume true.
				hydration[bookId] = {
					book,
					release,
					loading: false,
					error: null,
					detailLoaded: candidate.details.detailLoaded
				};
			}
			// This path updates manualPick/inclusion and returns BEFORE the
			// try/finally, so a commit placed only in the finally misses it.
			// No loading flag is set on this path, so the guard passes.
			commitSettled(candidate, mountLease, captureGeneration());
			closePicker();
			return;
		}

		const seq = (candidate.seq = nextSeq());
		// The fetch's catalog-source generation, captured ONCE at fetch
		// start (like autoMatch's outcome.gen): the commit fences on the
		// generation the fetch was BUILT under. A Settings source change
		// landing mid-fetch must refuse this commit, not be read as the
		// current generation at settlement time.
		const gen = captureGeneration();
		// The manual pick supersedes the queued/cooldown run: clear the
		// queue-owned state the row carried while it waited. retryPending
		// would leave the progress count stuck ("1 lookup in progress" with
		// nothing queued) after a successful pick, and a cooldown marker
		// would hide the row's error block while its stale admit callback's
		// settle becomes a no-op (the seq guard above discards it). The
		// pick owns the row now; the wait is over.
		candidate.retryPending = false;
		candidate.cooldown = null;
		// A fresh pick takes the row over, so drop the row's queue
		// bookkeeping: a paused 429 entry must not stay in the queue until
		// the cooldown expires, and its admission callback must not fire a
		// stale lookup later. A Retry/Verify re-fetch (selectResult called
		// from retryCandidate's admit callback) must NOT cancel the slot IT
		// is admitting, so only a fresh confirmation (`include`) does this;
		// the re-fetch always passes `include: false`. `manual` is provenance
		// and cannot discriminate: a Verify of a manually-picked row carries
		// manualPick true. cancel() also releases any slot the row holds and
		// admits the next queued row, so nothing is stranded.
		if (include) lookupQueue.cancel(candidate.bookId);
		// A focused pick is a forced re-lookup: drop the row's cached entry
		// NOW, synchronously, so an in-flight or later settle cannot
		// re-insert the pre-pick entry. The operator's inclusion/override
		// choices survive (invalidateLookup keeps them).
		if (include) invalidateLookup(candidate.bookId);
		// A retry of the same book keeps the chosen edition if the book's
		// releases list still contains it. An ASIN-matched row whose detail
		// fetch failed keeps its catalog-resolved edition: retry re-fetches
		// the canonical detail, so the edition the CATALOG resolved (not the
		// first release) must survive the re-fetch, or a two-release book
		// silently saves the wrong edition after a Retry click.
		const keepReleaseId =
			candidate.details.book?.id === bookId || candidate.asinPick
				? candidate.selectedReleaseId
				: null;
		// The row's FULL previous selection state, kept so a failed re-fetch
		// (a Verify / alternate pick) restores EVERYTHING — not just
		// details. Restoring details alone would leave selectedBookId
		// pointing at the attempted pick (and selectedReleaseId cleared),
		// so isSavable could silently drop a verified, preview-settled row
		// from the save set.
		const priorSelection = {
			selectedBookId: candidate.selectedBookId,
			selectedReleaseId: candidate.selectedReleaseId,
			details: candidate.details,
			manualPick: candidate.manualPick,
			asinPick: candidate.asinPick,
			evidence: candidate.evidence,
			// The edition error is rolled back with the selection: a failed
			// pick must not leave the row in a half-errored state.
			releaseError: candidate.releaseError
		};
		candidate.loading = true;
		candidate.error = null;
		candidate.errorSeq = 0;
		candidate.releaseError = null;
		candidate.pickNotice = null;
		candidate.releaseLoading = false;
		candidate.selectedBookId = bookId;
		candidate.selectedReleaseId = null;
		// A new selection is a new preview payload: drop the previous
		// edition's failure streak (backoff) and "preview failed" notice so
		// they do not carry over to the new payload.
		batch.failCount.delete(candidate.bookId);
		delete previewErrors[candidate.bookId];
		candidate.details = { book: null, release: null, detailLoaded: false };
		candidate.evidence = undefined;
		candidate.manualPick = manual;
		closePicker();
		try {
			// A freshly fetched book is always the canonical detail (the
			// `external` include). A book served from the `hydration` cache
			// is NOT necessarily canonical: the by-ASIN fallback hit (and
			// chooseRelease's release swap) cache the non-`external` book
			// there, so its detailLoaded must be carried, not assumed. An
			// UNVERIFIED book (a by-ASIN hit the operator is re-selecting to
			// repair) must force a fresh fetch: the cache holds the stale
			// hit, and Verify is only meaningful if it re-fetches the
			// canonical detail.
			const hydrated = hydration[bookId];
			// A forced re-fetch (a pick, a Verify) skips the hydration fast
			// path: the pick must issue a real request with refresh=1, or a
			// cached hit would answer it and the server would never re-fetch.
			const fromCache = !force && hydrated?.book != null && hydrated.detailLoaded !== false;
			let book: AudiobookDBBook;
			let detailLoaded: boolean;
			if (fromCache) {
				book = hydrated!.book as AudiobookDBBook;
				detailLoaded = hydrated!.detailLoaded;
			} else {
				book = await getBookDetail(bookId, force);
				detailLoaded = true;
			}
			if (seq !== candidate.seq || !candidates.includes(candidate)) return;
			const nextReleaseId = releaseId && book.releases?.some((option) => option.id === releaseId)
				? releaseId
				: selectReleaseId(book, keepReleaseId);
			const release = nextReleaseId ? await getReleaseDetail(nextReleaseId, force) : null;
			if (seq !== candidate.seq || !candidates.includes(candidate)) return;
			candidate.details = { book, release, detailLoaded };
			candidate.selectedReleaseId = release?.id ?? null;
			// A manual pick is the operator's confirmation of this record, so
			// it joins the save set: repairing an excluded row (for example
			// one the batch bar dropped after a failed lookup) must not also
			// require a separate include toggle. Retry/Verify re-fetches pass
			// `include: false`, and an inclusion edit made while these
			// fetches were pending (a bumped revision) wins over the pick.
			if (include && candidate.inclusionRev === inclusionRev) {
				candidate.included = true;
				// A pick-driven inclusion is an operator choice: record it so
				// it survives navigation (merge keeps the override fields).
				setChoices(candidate.bookId, { included: true });
			}
			// Publish the record actually selected so picker metadata and the
			// inspector cannot disagree after a recovered or alternate choice.
			// Carry the SAME detailLoaded the candidate keeps (a cached
			// by-ASIN hit stays unverified here).
			hydration[bookId] = { book, release, loading: false, error: null, detailLoaded };
			void loadEvidence(candidate, force);
		} catch {
			// A re-selection (including a Verify) that cannot fetch the
			// record keeps the row in its PREVIOUS state: an unverified
			// by-ASIN hit stays selected and unverified (the operator can
			// Verify again) rather than becoming an errored, unsavable row
			// with no record. A genuinely failed FIRST match still errors
			// (it had no previous record to keep). The FULL selection is
			// restored — selectedBookId/selectedReleaseId as well as
			// details — so a verified row is not dropped from the save set.
			if (seq === candidate.seq && candidates.includes(candidate)) {
				candidate.evidence = priorSelection.evidence;
				if (priorSelection.details.book != null) {
					candidate.selectedBookId = priorSelection.selectedBookId;
					candidate.selectedReleaseId = priorSelection.selectedReleaseId;
					candidate.details = priorSelection.details;
					candidate.manualPick = priorSelection.manualPick;
					candidate.asinPick = priorSelection.asinPick;
					candidate.releaseError = priorSelection.releaseError;
					// A failed ALTERNATE pick (a different book than the
					// previous selection) restores the prior selection: show
					// a row message so the rollback is not silent. A Verify
					// of the SAME book re-fetches and quietly restores.
					if (
						bookId !== priorSelection.selectedBookId ||
						(releaseId != null && releaseId !== priorSelection.selectedReleaseId)
					) {
						candidate.pickNotice =
							'Could not load the selected edition; the previous selection was kept.';
					}
				} else {
					candidate.error = toCleanedError(new Error('catalog record unavailable'));
					candidate.errorSeq = seq;
					candidate.details = { book: null, release: null, detailLoaded: false };
				}
			}
		} finally {
			if (seq === candidate.seq && candidates.includes(candidate)) candidate.loading = false;
			// Announce the settled outcome so the live region does not stay
			// stuck on "Retrying…" after the re-fetch finished: a
			// screen-reader user learns whether the retry recovered the row.
			// The notice is NOT retired here: the outcome must reach the live
			// region first, and a later user action retires it.
			if (seq === candidate.seq && candidates.includes(candidate)) {
				clearRetryNoticeIf(candidate.bookId);
				announceRetry(retryOutcomeText(candidate), candidate.bookId);
				// One commit covers BOTH the success path (details swapped)
				// and the catch's rollback path: the finally runs for both,
				// and the guard bails while loading is still set. Never place
				// a commit in the try or catch (the guard would bail on
				// loading). The gen is the one captured at fetch START: a
				// source change that landed mid-fetch refuses the commit.
				commitSettled(candidate, mountLease, gen);
			}
		}
	}

	async function chooseRelease(candidate: MatchCandidate, releaseId: string | null) {
		// A save in flight preflights and builds payloads from the current
		// selection; swapping the edition mid-save would desync the release.
		if (saving || removingMany) return;
		if (!releaseId) return;
		if (
			candidate.selectedReleaseId === releaseId &&
			candidate.details.release?.id === releaseId &&
			!candidate.releaseError
		) {
			return;
		}
		// An edition change is a forced re-fetch: drop the row's cached
		// entry NOW (the operator's choices survive). Placed AFTER both
		// early returns: invalidating before them would drop a valid entry
		// with no commit to restore it.
		invalidateLookup(candidate.bookId);
		const seq = (candidate.seq = nextSeq());
		// The fetch's catalog-source generation, captured ONCE at fetch
		// start: the commit fences on the generation the fetch was BUILT
		// under, so a Settings source change mid-fetch refuses the commit.
		const gen = captureGeneration();
		candidate.selectedReleaseId = releaseId;
		candidate.releaseError = null;
		candidate.releaseLoading = true;
		// A new edition is a new preview payload: drop the previous edition's
		// failure streak (backoff) and "preview failed" notice so they do not
		// carry over to the new payload.
		batch.failCount.delete(candidate.bookId);
		delete previewErrors[candidate.bookId];
		try {
			const release = await getReleaseDetail(releaseId, true);
			if (seq !== candidate.seq) return;
			// Re-picking an edition only swaps the release; the book (and
			// its detailLoaded state) is unchanged.
			const book = candidate.details.book;
			const detailLoaded = candidate.details.detailLoaded;
			candidate.details = { book, release, detailLoaded };
			// The selected book's option metadata follows the chosen edition.
			// Carry the book's OWN detailLoaded: the book may be the by-ASIN
			// fallback hit (unverified), which this write would otherwise
			// mark canonical.
			if (book) {
				hydration[book.id] = { book, release, loading: false, error: null, detailLoaded };
			}
			void loadEvidence(candidate, true);
		} catch (e) {
			if (seq === candidate.seq) candidate.releaseError = toCleanedError(e);
		} finally {
			if (seq === candidate.seq) candidate.releaseLoading = false;
			// One commit covers the success path (details swapped) and the
			// failure path (releaseError set). The gen is the one captured
			// at fetch START: a source change that landed mid-fetch refuses
			// the commit.
			if (seq === candidate.seq) commitSettled(candidate, mountLease, gen);
		}
	}

	function retryCandidate(candidate: MatchCandidate) {
		// A forced re-lookup: drop the row's cached entry NOW, synchronously,
		// so an in-flight or later settle cannot re-insert a stale entry.
		// The operator's inclusion/override choices survive. The selected-
		// record branch's lookupQueue.cancel already clears the row's
		// attempt count; the no-selection branch's requeue resets it too.
		invalidateLookup(candidate.bookId);
		if (candidate.selectedBookId) {
			// A Retry/Verify re-fetches the attempted selection; it is not
			// a new pick, so it must not re-include a row the operator unchecked
			// (manualPick is provenance, not a fresh confirmation).
			// The re-fetch runs under the queue's admission path so a burst of
			// selected-row retries cannot bypass the three-wide cap: cancel
			// drops the row's old bookkeeping (slot, paused wait, start
			// callback), then requeue re-admits it through the queue. The
			// selectResult re-fetch runs in the admit callback and settles the
			// slot when it completes, so no slot leaks. settle() alone is not
			// enough: a row can hold a selection AND be paused by a 429
			// (autoMatch selects before the detail or release fetch throws),
			// and settle keeps a paused row's wait, so the armed auto-retry
			// would fire when the cooldown expires and overwrite the selection.
			const bookId = candidate.bookId;
			const selectedBookId = candidate.selectedBookId;
			const manualPick = candidate.manualPick;
			lookupQueue.cancel(bookId);
			// cancel() drops the queue's paused wait, but the row's own armed
			// retry state is the page's: clear it here. A cooldown left armed
			// would keep the "Rate limited — retrying automatically" sentence
			// with nothing armed to fire, and its gate would hide the error
			// block (and the Retry button) for the whole re-fetch.
			candidate.cooldown = null;
			// The row waits for a slot: mark it pending so a full queue or a
			// shared cooldown cannot turn the cleared error into a false
			// settled no-match.
			candidate.retryPending = true;
			// The re-fetch settles the admission's OWN token, so a superseded
			// run (an older pick or the cancelled auto-retry) can never
			// release the retry's slot while the re-fetch runs. The callback
			// is the SINGLE entry point for the admitted run: requeue's
			// drain runs it when it admits, so retryCandidate must not also
			// run the work itself (a duplicate re-fetch would fire twice).
			lookupQueue.onAdmit(bookId, (admission) => {
				candidate.retryPending = false;
				// The re-fetch is forced: it passes force so the row's
				// getBookDetail/getReleaseDetail bypass the page memos and
				// send refresh=1, and the settle commits the refreshed state.
				void selectResult(candidate, selectedBookId, manualPick, false, null, true).finally(() =>
					lookupQueue.settle(admission)
				);
			});
			lookupQueue.requeue(bookId);
			announceRetry(`Retrying ${candidate.title}.`, candidate.bookId);
			return;
		}
		// A manual retry clears the row's 429 attempt count: the operator
		// asked for another try, so the attempt limit must not strand the
		// row after one click. loading is set when the queue admits the row
		// (startLookup's callback path), not before.
		candidate.error = null;
		candidate.errorSeq = 0;
		// The row waits for a slot: mark it pending so a full queue or a
		// shared cooldown cannot turn the cleared error into a false settled
		// no-match.
		candidate.retryPending = true;
		// Register the callback BEFORE requeue: requeue may admit the row
		// immediately under spare capacity, and the queue only runs a
		// registered callback at admission. The callback is the SINGLE
		// entry point for the admitted run: requeue's drain runs it when
		// it admits, so retryCandidate must not also run the work itself
		// (a second startLookup would fire a duplicate search).
		lookupQueue.onAdmit(candidate.bookId, (admission) => {
			candidate.retryPending = false;
			candidate.loading = true;
			// The retry is forced: the lookup carries force so every fetch
			// sends refresh=1 and the server cache re-fetches upstream.
			void startLookup(candidate, admission, true);
		});
		lookupQueue.requeue(candidate.bookId);
		announceRetry(`Retrying ${candidate.title}.`, candidate.bookId);
	}

	/** Retries every failed and no-match row through the queue (issue #599).
	 *  One click re-runs the rows that need a retry without firing all
	 *  lookups at once: every row enters through the queue's admission path
	 *  (enqueueLookup), so the three-wide cap holds even when spare capacity
	 *  admits rows immediately. A row already in flight keeps its slot
	 *  (the queue never enqueues it twice); a row that settled with no close
	 *  title match re-runs its lookup so the row can become ready once the
	 *  operator adds the missing record. Rows already queued or in a 429
	 *  cooldown are not retryable rows (isRetryEligibleRow excludes them), so
	 *  the bulk action never overwrites their admission callbacks or armed
	 *  retries; a "Choose edition" row is operator work, not a lookup retry. */
	function retryAllLookups() {
		let queued = 0;
		for (const candidate of retryableRows) {
			// A bulk retry is forced on EVERY row: drop the row's cached
			// entry synchronously (choices survive) so no settle can
			// re-insert a stale entry mid-batch.
			invalidateLookup(candidate.bookId);
			if (candidate.selectedBookId) {
				// A failed row that still holds a selection re-fetches it
				// through the queue's admission path (the same path the
				// per-row Retry button takes), so a burst of such rows
				// cannot bypass the queue's three-wide cap. retryCandidate
				// announces its own row.
				retryCandidate(candidate);
				queued++;
				continue;
			}
			// A failed lookup or a no-match row: clear the error and route
			// the lookup through the admission path. enqueueLookup sets
			// loading when the queue actually admits the row, so a queued
			// row is not marked loading before its lookup starts.
			candidate.error = null;
			candidate.errorSeq = 0;
			candidate.releaseError = null;
			candidate.retryPending = true;
			// enqueueLookup admits the row now (loading) or queues it for a
			// free slot. EITHER way the row is queued work: keep it pending
			// (the admission callback clears retryPending when a slot frees)
			// and count it, so a settled no-match row does not keep reading
			// "No catalog match" while its retry waits, and the announcement
			// does not claim nothing was queued when every row was deferred
			// behind a full queue. force rides with the row through every
			// re-entry (the queued-admission callback passes it to
			// startLookup).
			enqueueLookup(candidate, true);
			queued++;
		}
		announceRetry(
			queued === 0
				? 'No rows were queued; lookups are still running.'
				: `${queued} ${queued === 1 ? 'lookup' : 'lookups'} queued.`
		);
	}

	// ── Inline catalog search (active source) ──────────────────

	// Re-seed the query when the operator switches sources. Reads the
	// candidate list untracked so background metadata updates never wipe a
	// search the operator is running.
	$effect(() => {
		const id = activeId;
		untrack(() => {
			searchGeneration += 1;
			changePanelBookId = null;
			expandedSearchBookId = null;
			searching = false;
			searched = false;
			searchedQuery = '';
			searchResults = [];
			searchError = null;
			const current = candidates.find((c) => c.bookId === id) ?? null;
			searchQuery = current ? catalogSeedQuery(current) : '';
			searchFormQuery = searchQuery;
		});
	});

	async function runSearch() {
		const query = searchFormQuery.trim();
		if (!active || !query || searching) return;
		const generation = ++searchGeneration;
		expandedSearchBookId = null;
		searchedQuery = query;
		searching = true;
		searchError = null;
		searchResults = [];
		searched = false;
		try {
			const hits = await searchBooks(query);
			if (generation !== searchGeneration) return;
			searchResults = hits;
			searched = true;
			hydrateOptions(hits);
		} catch (e) {
			if (generation !== searchGeneration) return;
			searchError = toCleanedError(e);
			searched = true;
		} finally {
			if (generation === searchGeneration) searching = false;
		}
	}

	function toggleSearchEditions(bookId: string) {
		expandedSearchBookId = expandedSearchBookId === bookId ? null : bookId;
	}

	function pickSearchResult(book: AudiobookDBBook, releaseId: string | null) {
		const candidate = active;
		if (!candidate || saving || removingMany) return;
		// A focused pick is a forced re-lookup: force so the fetches bypass
		// the page memos and send refresh=1 (the server cache re-fetches).
		void selectResult(candidate, book.id, true, true, releaseId, true).then(async () => {
			await tick();
			focusEditionPicker(candidate, book.id);
		});
	}

	// ── Remove flow (two-step confirm/cancel) ──────────────────

	async function startFocusedRemoval(candidate: MatchCandidate) {
		if (removingMany || saving) return;
		removeCandidate(candidate);
		await tick();
		document.getElementById(`focused-removal-${candidate.bookId}`)?.focus();
	}

	function removeCandidate(candidate: MatchCandidate) {
		// Keep the candidate in place until the operator explicitly confirms.
		candidate.removing = true;
		candidate._removeSnapshot = {
			bookId: candidate.bookId,
			srcPath: candidate.srcPath,
			title: candidate.title
		};
	}

	async function confirmRemoveCandidate(candidate: MatchCandidate) {
		if (!candidate._removeSnapshot) return;
		const id = candidate._removeSnapshot.bookId;
		candidate.removingConfirming = true;
		if (mode === 'batch') {
			// Keep focus on the confirmation during the request, in case the
			// disabled state drop it.
			await tick();
			document
				.querySelector<HTMLButtonElement>(
					`.batch__removal[data-book-id='${id}'] [data-yes]`
				)
				?.focus();
		}
		try {
			await del(`/books/${id}`);
			const wasActive = activeId === id;
			const removedIndex = candidates.findIndex((c) => c.bookId === id);
			candidate.removing = false;
			candidate.removingConfirming = false;
			candidates = candidates.filter((c) => c.bookId !== id);
			// A removed row holds no slot: forget it (in flight, waiting,
			// or paused out its 429 cooldown) so its slot frees and a
			// waiting row can be admitted. The session cache's entry for
			// the row goes too: the row is gone (both maps).
			lookupQueue.forget(id);
			forgetRow(id);
			// The row is gone from every set — a failure report about it is
			// stale, and per-row deletes never run while a bulk delete is
			// in flight, so clearing cannot lose a fresh report.
			removeFailure = null;
			if (wasActive) {
				activeId =
					candidates[Math.min(Math.max(removedIndex, 0), candidates.length - 1)]?.bookId ??
					null;
			}
			// The confirmation button is gone with the row; hand focus to a
			// surviving control so the operator stays in the flow.
			await tick();
			if (mode === 'batch') {
				const next = candidates[removedIndex] ?? candidates[candidates.length - 1];
				if (next) document.getElementById(`batch-remove-${next.bookId}`)?.focus();
			} else {
				document.getElementById('focused-remove')?.focus();
			}
		} catch (e) {
			pageError = toCleanedError(e);
			pageRetry = null;
			pageRetryHidden = false;
			candidate.removing = false;
			candidate.removingConfirming = false;
			candidate._removeSnapshot = undefined;
			if (mode === 'batch') void returnFocusToBatchRemove(id);
			else {
				await tick();
				document.getElementById('focused-remove')?.focus();
			}
		}
	}

	async function cancelRemoveCandidate(candidate: MatchCandidate) {
		candidate.removing = false;
		candidate._removeSnapshot = undefined;
		await tick();
		document.getElementById('focused-remove')?.focus();
	}

	/** Shared confirmation copy: the record goes, the files stay. */
	function removeConfirmCopy(candidate: MatchCandidate): string {
		return `Remove “${stripExtension(candidate.title)}” from the batch? This removes the book’s record from Bragi Books; files on disk are not touched.`;
	}

	/** Batch rows: same two-step flow, with explicit focus handling. */
	async function removeCandidateBatch(candidate: MatchCandidate) {
		if (removingMany || saving) return;
		removeCandidate(candidate);
		await tick();
		// focus="visible" targets only the danger button if it is visible,
		// which is not the case on narrow viewports where the band wraps —
		// so query the band itself.
		const band = document.querySelector(
			`.batch__removal[data-book-id='${candidate.bookId}']`
		);
		(
			band?.querySelector<HTMLButtonElement>('[data-yes]') ??
			band?.querySelector<HTMLButtonElement>('button')
		)
			?.focus();
	}

	function cancelBatchRemove(candidate: MatchCandidate) {
		cancelRemoveCandidate(candidate);
		void returnFocusToBatchRemove(candidate.bookId);
	}

	async function returnFocusToBatchRemove(id: number) {
		await tick();
		document.getElementById(`batch-remove-${id}`)?.focus();
	}

	// ── Batch removal — the dialog's checked set ───────────────
	// The removal dialog owns the destructive selection. The page's include
	// boxes only choose the save set. The dialog opens empty (or with failed
	// survivors after a retry) and cannot run while a save, a bulk delete, or
	// a per-row delete is in flight.

	function resetRemovalState() {
		removeDialogOpen = false;
		removePick = new Set();
		removeFailure = null;
		removalNotice = '';
	}

	async function openRemoveDialog(preselect: number[] = []) {
		if (removingMany || saving || removalInFlight || candidates.length === 0) return;
		// Retire any inline per-row confirmation so two removal flows never
		// share a row.
		for (const candidate of candidates) {
			if (candidate.removing) cancelRemoveCandidate(candidate);
		}
		removeFailure = null;
		removePick = new Set(preselect.filter((id) => candidates.some((c) => c.bookId === id)));
		removeDialogOpen = true;
		await tick();
		const first = candidates.find((c) => removePick.has(c.bookId)) ?? candidates[0];
		if (first) document.getElementById(`remove-pick-${first.bookId}`)?.focus();
	}

	async function cancelRemoveDialog() {
		removeDialogOpen = false;
		removePick = new Set();
		await focusBatchActions();
	}

	/** Return focus to the head's removal action (present in both review modes),
	 *  or the gold Save when it is not live. Never focus a disabled button. */
	async function focusBatchActions() {
		await tick();
		const remove = document.getElementById('batch-remove-open') as HTMLButtonElement | null;
		if (remove && !remove.disabled) {
			remove.focus();
			return;
		}
		const save = document.querySelector<HTMLButtonElement>('.match__save');
		if (save && !save.disabled) {
			save.focus();
			return;
		}
		document.getElementById('match-title')?.focus();
	}

	function toggleRemovePick(candidate: MatchCandidate) {
		if (removingMany) return;
		const next = new Set(removePick);
		if (next.has(candidate.bookId)) next.delete(candidate.bookId);
		else next.add(candidate.bookId);
		removePick = next;
	}

	function toggleAllRemovePicks(event: Event) {
		if (removingMany) return;
		const input = event.currentTarget as HTMLInputElement;
		removePick = input.checked ? new Set(candidates.map((c) => c.bookId)) : new Set();
	}

	/** Delete the checked set one record at a time. A failure never hides the
	 *  records that did not go: their ids stay checked for the retry. */
	async function confirmRemoveMany() {
		if (removingMany) return;
		const targets = candidates.filter((c) => removePick.has(c.bookId));
		if (targets.length === 0) return;
		removingMany = true;
		removeFailure = null;
		removalNotice = '';
		let removed = 0;
		let failed = 0;
		let failure: CleanedAdbError | null = null;
		const failedIds: number[] = [];
		for (const target of targets) {
			removingNow = target.bookId;
			try {
				await del(`/books/${target.bookId}`);
				removed += 1;
				const removedIndex = candidates.findIndex((c) => c.bookId === target.bookId);
				candidates = candidates.filter((c) => c.bookId !== target.bookId);
				// A removed row holds no slot and no cache entry: forget the
				// queue slot (in flight, waiting, or paused out its 429
				// cooldown) AND the session-cache entry (both maps), matching
				// the per-row path. This also fixes the pre-existing queue-
				// slot leak: the bulk loop filtered candidates but never
				// called lookupQueue.forget.
				lookupQueue.forget(target.bookId);
				forgetRow(target.bookId);
				if (activeId === target.bookId) {
					activeId = candidates[Math.min(removedIndex, candidates.length - 1)]?.bookId ?? null;
					closePicker();
				}
			} catch (e) {
				failed += 1;
				failedIds.push(target.bookId);
				failure ??= toCleanedError(e);
			}
		}
		removingNow = null;
		removingMany = false;
		removeDialogOpen = false;
		if (removed > 0) {
			removalNotice = `Removed ${removed} ${removed === 1 ? 'record' : 'records'}.`;
		}
		if (failed > 0 && failure) {
			removePick = new Set(failedIds);
			removeFailure = {
				failed,
				attempted: targets.length,
				error: failure,
				ids: failedIds
			};
			await tick();
			// The alert carries the retry action; bring the cause and the recovery
			// below the docked toolbar before focusing it.
			document.querySelector<HTMLElement>('.batch__alert')?.scrollIntoView({ block: 'start' });
			document
				.querySelector<HTMLButtonElement>('.batch__alert button')
				?.focus({ preventScroll: true });
			return;
		}
		removePick = new Set();
		await focusBatchActions();
	}

	// ── People / metadata helpers ──────────────────────────────

	/** Merge book- and release-level people; one person per role. */
	function rolePeople(
		book: AudiobookDBBook | null,
		release: AudiobookDBRelease | null,
		role: string
	): { name: string; audiobookdb_person_id: string | null }[] {
		const wanted = role.toLowerCase();
		const seenIds = new Set<string>();
		const seenNames = new Set<string>();
		const out: { name: string; audiobookdb_person_id: string | null }[] = [];
		for (const entry of [...(book?.people ?? []), ...(release?.people ?? [])]) {
			const entryRole = entry?.role?.name?.toLowerCase();
			const name = entry?.person?.name ?? '';
			if (entryRole !== wanted || !name) continue;
			const id = entry.person?.id || '';
			const nameKey = name.toLowerCase();
			// IDs are authoritative; only credits without an ID fall back to
			// name deduplication so distinct people sharing a name survive.
			if (id) {
				if (seenIds.has(id)) continue;
				seenIds.add(id);
			} else if (seenNames.has(nameKey)) {
				continue;
			}
			seenNames.add(nameKey);
			out.push({ name, audiobookdb_person_id: id || null });
		}
		return out;
	}

	function roleNames(book: AudiobookDBBook | null, release: AudiobookDBRelease | null, role: string) {
		return rolePeople(book, release, role)
			.map((p) => p.name)
			.join(', ');
	}

	// The shared scorer's runtime read, wrapped for the page's nullable
	// release values (the rule lives in releaseScoring.ts).
	function releaseRuntimeMs(release: AudiobookDBRelease | null): number {
		if (!release) return 0;
		return releaseRuntimeMsOf(release);
	}

	function runtimeLabel(ms: number): string {
		if (!ms || ms <= 0) return '';
		const minutes = Math.round(ms / 60000);
		const h = Math.floor(minutes / 60);
		const m = minutes % 60;
		if (h <= 0) return `${m}m`;
		return m ? `${h}h ${m}m` : `${h}h`;
	}

	function dateLabel(value: string | null | undefined): string {
		if (!value) return '';
		const date = new Date(value);
		if (Number.isNaN(date.getTime())) return value;
		return date.toLocaleDateString(undefined, {
			year: 'numeric',
			month: 'short',
			day: 'numeric',
			timeZone: 'UTC'
		});
	}

	function plainText(value: string | null | undefined): string {
		if (!value) return '';
		return decodeHtmlEntities(value.replace(/<[^>]*>/g, ' ')).replace(/\s+/g, ' ').trim();
	}

	/** Series records carry IDs and positions only. A display name is used
	 *  solely when upstream actually provides one — never the ID. Search-hit
	 *  payloads re-marshal the relation as a bare NAME string, which is the
	 *  name itself. */
	function seriesRecordName(series: unknown): string {
		if (typeof series === 'string') return series.trim();
		if (!series || typeof series !== 'object') return '';
		const record = series as Record<string, unknown>;
		for (const key of ['name', 'title', 'label']) {
			const value = record[key];
			if (typeof value === 'string' && value.trim()) return value.trim();
		}
		const nested = record.series;
		if (nested && typeof nested === 'object') {
			const inner = nested as Record<string, unknown>;
			for (const key of ['name', 'title', 'label']) {
				const value = inner[key];
				if (typeof value === 'string' && value.trim()) return value.trim();
			}
		}
		return '';
	}

	function valueFor(record: unknown, key: string): string {
		if (!record || typeof record !== 'object') return '';
		const value = (record as Record<string, unknown>)[key];
		return typeof value === 'string' ? value.trim() : '';
	}

	/** Upstream sends series positions as a number, a string, or an object
	 *  carrying `value`/`label`. Accept those forms, but emit a position ONLY
	 *  when it is a single integer — the SAME rule the queued snapshot uses
	 *  (Go's BookInSeries.PositionString in internal/audiobookdb/types.go,
	 *  which renders a parsed integer as a decimal string or "" for anything
	 *  that is not one). A range like "1-4", a fractional value, or an
	 *  unparseable shape produces NO position, so the preview payload matches
	 *  the snapshot the engine receives (finding F6): a "1-4" preview must not
	 *  render a position the queued job omits. */
	function seriesPositionValue(series: unknown): string {
		if (!series || typeof series !== 'object') return '';
		const position = (series as Record<string, unknown>).position;
		let text = '';
		if (typeof position === 'number' && Number.isFinite(position)) {
			text = String(position);
		} else if (typeof position === 'string' && position.trim()) {
			text = position.trim();
		} else if (position && typeof position === 'object') {
			const inner = position as Record<string, unknown>;
			const value = inner.value ?? inner.label;
			if (typeof value === 'number' || (typeof value === 'string' && value.trim())) {
				text = String(value).trim();
			}
		}
		// Emit only a single integer. Go's strconv.Atoi (what PositionString
		// uses) rejects a range ("1-4"), a fractional value ("1.0"), and any
		// other non-integer text; mirror that exactly so the preview never
		// carries a position the queued snapshot drops.
		if (!/^-?\d+$/.test(text)) return '';
		return text;
	}

	function selectedTitle(candidate: MatchCandidate): string {
		return (
			candidate.details.release?.title ||
			candidate.details.book?.title ||
			candidate.title
		);
	}

	/** The subtitle the selected record carries, with the SAME precedence
	 *  the server capture uses (subtitleFromCatalog): the selected release's
	 *  own subtitle when present, then the book's, then the book's
	 *  disambiguation. '' when the record carries none. The Match page shows
	 *  it as a visible field next to the title; the engine-preview payload
	 *  (captureMetadata) resolves the same value for a {subtitle} scheme. */
	function selectedSubtitle(candidate: MatchCandidate): string {
		const book = candidate.details.book;
		const release = candidate.details.release;
		return (
			[release?.subtitle, book?.subtitle, book?.disambiguation]
				.map((v) => trimSegment(v ?? ''))
				.find((v) => v !== '') ?? ''
		);
	}

	/** The compact identifier group the Match page shows: ASIN, ISBN,
	 *  AudiobookDB book id, and AudiobookDB release id. Each is the value
	 *  the selected record carries; '' when the record has none (the group
	 *  renders a quiet empty state). No internal IDs or keys beyond these. */
	function selectedIdentifiers(candidate: MatchCandidate): { asin: string; isbn: string; bookId: string; releaseId: string } {
		const book = candidate.details.book;
		const release = candidate.details.release;
		return {
			asin: extractAsin(book?.external) ?? extractAsin(release?.external) ?? '',
			isbn: release?.isbn?.trim() ?? '',
			bookId: book?.id?.trim() ?? '',
			releaseId: release?.id?.trim() ?? ''
		};
	}

	function selectedAuthors(candidate: MatchCandidate): string {
		return (
			roleNames(candidate.details.book, candidate.details.release, 'author') ||
			'Unknown author'
		);
	}

	function selectedNarrators(candidate: MatchCandidate): string {
		return roleNames(candidate.details.book, candidate.details.release, 'narrator');
	}


	function selectedCover(candidate: MatchCandidate): string {
		return (
			pickCover(candidate.details.release?.images) ||
			pickCover(candidate.details.book?.images) ||
			''
		);
	}

	function editionLine(candidate: MatchCandidate): string {
		return candidate.details.book?.disambiguation || '';
	}

	// Only a real audio extension is an extension: a period that is part of the
	// name (author initials, "Dr.", "Vol. 2") must survive, or auto-match
	// searches the catalog for a truncated title.
	function stripExtension(name: string): string {
		return name.replace(AUDIO_FILE_EXTS, '');
	}

	/** The catalog-search string a candidate seeds its searches with: the
	 *  server-composed embedded-title/author/narrator query when the source
	 *  carries one, else the filename-derived title with its audio
	 *  extension stripped. The auto-match GATE scores this same string (see
	 *  autoMatch), so the gate and the query never use different titles. */
	function catalogSeedQuery(candidate: MatchCandidate): string {
		return candidate.catalogSearchQuery.trim() || stripExtension(candidate.title);
	}

	function pathLast(name: string): string {
		const trimmed = name.replace(/\/+$/, '');
		const i = trimmed.lastIndexOf('/');
		return i >= 0 ? trimmed.slice(i + 1) : trimmed;
	}

	function sourceBase(candidate: MatchCandidate): string {
		return pathLast(candidate.srcPath) || candidate.title;
	}

	function sourceParent(candidate: MatchCandidate): string {
		const trimmed = candidate.srcPath.replace(/\/+$/, '');
		const i = trimmed.lastIndexOf('/');
		return i > 0 ? trimmed.slice(0, i) : '';
	}

	function sourceParentLabel(candidate: MatchCandidate): string {
		const parent = sourceParent(candidate);
		const segments = parent.split('/').filter(Boolean);
		if (segments.length === 0) return '';
		const peers = candidates
			.filter(
				(other) =>
					other.bookId !== candidate.bookId &&
					sourceBase(other).toLocaleLowerCase() === sourceBase(candidate).toLocaleLowerCase()
			)
			.map((other) => sourceParent(other).split('/').filter(Boolean));
		for (let depth = 1; depth <= segments.length; depth += 1) {
			const suffix = segments.slice(-depth).join('/');
			if (!peers.some((peer) => peer.slice(-depth).join('/') === suffix)) return suffix;
		}
		return segments.join('/');
	}

	const duplicateSourceBases = $derived.by(() => {
		const counts = new Map<string, number>();
		for (const candidate of candidates) {
			const key = sourceBase(candidate).toLocaleLowerCase();
			counts.set(key, (counts.get(key) ?? 0) + 1);
		}
		return counts;
	});

	function sourceNameIsAmbiguous(candidate: MatchCandidate): boolean {
		return (duplicateSourceBases.get(sourceBase(candidate).toLocaleLowerCase()) ?? 0) > 1;
	}

	function sourceIdentity(candidate: MatchCandidate): string {
		if (!sourceNameIsAmbiguous(candidate)) return sourceBase(candidate);
		const parent = sourceParentLabel(candidate);
		return parent ? `${sourceBase(candidate)} in ${parent}` : sourceBase(candidate);
	}

	// ── Output naming preview (engine-backed) ──────────────────
	// The engine's non-mutating job preview over the EXACT capture payload a
	// save records (ordered people, canonical ADB book id, release year,
	// series, genres) — so the name shown here is the name the job will
	// publish. No local token substitution: the engine owns the resolver.
	let outputPreviews = $state<Record<number, string>>({});
	// A PER-BOOK preview-failure flag. A persistently failing preview
	// (engine down, invalid format for this engine) would otherwise look
	// exactly like a PENDING preview ("Resolving…" forever, outputPreviews
	// empty). Recording the failure lets the row show a distinct
	// "preview failed" status with a Retry, and keeps Save disabled while
	// it stands. Cleared on a successful settle or an explicit retry.
	let previewErrors = $state<Record<number, boolean>>({});
	// Bounded concurrency for batch mode: every row previews its own capture
	// payload (batch mode shows one row per source, so a focused-only
	// request left every other row without a name). The bookkeeping (what
	// stands, what is requeued, what a response may change) lives in the
	// pure #lib/previewBatch module.
	const PREVIEW_CONCURRENCY = 3;
	// The server bounds one engine preview at 30 s; the client deadline is
	// deliberately longer so a normal response is never aborted, while a
	// stalled response still releases its fetch-budget reservation.
	const PREVIEW_REQUEST_DEADLINE_MS = 45_000;
	const batch = newPreviewBatchState();
	// Version counter that wakes the effect below. A $state Set is NOT a
	// working wake: Svelte 5 proxies plain objects and arrays, not native
	// Sets, so an in-place clear()/add() creates no dependency and a
	// settling request would never re-run the effect (batches past the
	// cap stalled at "Resolving…"). Reassigning this counter on every
	// settle is an explicit reactive write: the effect re-runs, plan()
	// skips the slots that still stand (unchanged payload), and dispatches
	// the next queued rows.
	let previewBatchVersion = $state(0);
	// Scheduled but NOT YET STARTED preview fetches, keyed by book id with
	// the dispatch generation they belong to. The preview cap counts every
	// outstanding request (previewBatch's budget), so a retry timer waiting
	// out its backoff holds a reservation. When plan supersedes the dispatch
	// or prunes the row, cancel the timer and release the reservation; a
	// started fetch has no entry here and stays counted until it settles.
	const previewTimers = new Map<
		number,
		{ gen: number; payload: string; timer: ReturnType<typeof setTimeout> }
	>();
	// Started preview POSTs, so leaving the page aborts them instead of
	// leaving them to consume the server's shared preview slots.
	const activePreviewControllers = new Set<AbortController>();
	onDestroy(() => {
		lookupQueue.reset();
		// End the component's session-cache lease: a late settle from this
		// instance may no longer commit. The catalog abort rejects every
		// in-flight getCatalog request with an AbortError, which the run's
		// catch would otherwise classify as a terminal row failure — the
		// lease check at every commit point refuses that write, so the
		// cache never stores a bogus terminal failure.
		endMount(mountLease);
		catalogController.abort();
		for (const entry of previewTimers.values()) clearTimeout(entry.timer);
		previewTimers.clear();
		for (const controller of activePreviewControllers) controller.abort();
		activePreviewControllers.clear();
	});
	// The server-computed effective metadata (snapshot + overrides) per
	// local book id, fetched once per book. The preview payload must use
	// the SAME effective metadata the queue path uses (processing.go
	// overlays the saved manual overrides before freezing the job); a
	// catalog-only preview would show the catalog title even though the
	// job names the file from the override.
	// The saved OVERRIDE LAYER (pure manual overrides, not the server's
	// effective snapshot) per local book id, fetched once per book. The
	// preview applies this layer to the PENDING candidate's base capture
	// (the currently selected book+release), so a release change re-bases
	// the preview on the new release's metadata with the same overrides
	// on top — the old effective snapshot carried the OLD release's base
	// values, which leaked into a re-matched candidate.
	const effectiveMetaCache = $state<Record<number, BookMetadataOverrides | null>>({});
	// A FAILED saved-overrides GET per local book id. A failure must NOT
	// cache `null` (that is the valid "no overrides" state a SUCCESSFUL
	// empty fetch produces): caching null on failure would let the preview
	// proceed catalog-only, and Save would approve a name the queued job
	// (which applies the overrides) does not use. The row stays out of the
	// cache until a retry succeeds, so its preview path never settles and
	// Save stays disabled.
	const effectiveMetaErrors = $state<Record<number, CleanedAdbError>>({});
	// In-flight metadata fetches, recorded SYNCHRONOUSLY: the cache only
	// fills after the GET settles, so every $effect re-run in that window
	// would otherwise start a second GET for the same book. Reuse the
	// pending promise until it settles (dedup).
	const pendingEffectiveMeta = new Map<number, Promise<void>>();
	let effectiveMetaVersion = $state(0);
	async function ensureEffectiveMeta(bookId: number) {
		if (bookId in effectiveMetaCache) return;
		const inFlight = pendingEffectiveMeta.get(bookId);
		if (inFlight) {
			// A caller awaiting this function must wait for the override
			// fetch: the cache only fills after the GET settles, and a
			// preview dispatched before the overrides load would resolve
			// from the bare base capture (catalog-only, no manual
			// overrides).
			await inFlight;
			return;
		}
		const p = (async () => {
			try {
				const resp = await get<BookMetadataResponse>(`/books/${bookId}/metadata`);
				// A successful fetch (even one with no overrides) settles
				// the cache: clear any stale failure for a retry.
				delete effectiveMetaErrors[bookId];
				effectiveMetaCache[bookId] = resp.overrides;
			} catch (e) {
				// Do NOT cache null on failure: drop any stale entry and
				// record the error so the preview skips the row (Save stays
				// disabled) and the operator can retry.
				delete effectiveMetaCache[bookId];
				effectiveMetaErrors[bookId] = toCleanedError(e);
			} finally {
				pendingEffectiveMeta.delete(bookId);
			}
		})();
		pendingEffectiveMeta.set(bookId, p);
		await p;
		effectiveMetaVersion++;
	}

	// The "retry" action for a failed saved-overrides GET: clear the error
	// (and any stale cache entry) and refetch. ensureEffectiveMeta bumps
	// effectiveMetaVersion on settle, so the preview effect re-runs with the
	// layer in hand and the path settles — enabling Save.
	function retryEffectiveMeta(bookId: number) {
		delete effectiveMetaErrors[bookId];
		delete effectiveMetaCache[bookId];
		void ensureEffectiveMeta(bookId);
	}

	// The "retry" action for a FAILED preview: clear the per-book failure and
	// reset its backoff (failCount) so the next plan dispatches IMMEDIATELY
	// (not after the persistent-failure backoff delay). The effect re-wants
	// the row, plan() requeues it (the failed settle dropped its
	// payload/preview), and it re-dispatches. On success the preview settles
	// and the failure clears.
	function retryPreview(bookId: number) {
		delete previewErrors[bookId];
		batch.failCount.delete(bookId);
		previewBatchVersion++;
	}

	$effect(() => {
		void previewBatchVersion;
		void effectiveMetaVersion;
		const wanted = new Map<number, string>();
		for (const c of candidates) {
			if (!c.details.book || !outputScheme) continue;
			// A catalog-only preview (no saved override layer) settles
			// BEFORE the operator's manual overrides load, and that stale
			// path would then stand as the "verified" name. A row whose
			// overrides are not in the cache is skipped for this run:
			// ensureEffectiveMeta (which bumps effectiveMetaVersion on
			// settle) re-runs the effect with the layer in hand.
			if (c.bookId in effectiveMetaErrors) {
				// A FAILED overrides GET: the row is out of the cache on
				// purpose (not catalog-only null), so its preview path
				// never settles and Save stays disabled. Do NOT refetch
				// here — only the explicit Retry re-requests it.
				continue;
			}
			if (!(c.bookId in effectiveMetaCache)) {
				void ensureEffectiveMeta(c.bookId);
				continue;
			}
			const eff = effectiveMetaCache[c.bookId] ?? null;
			const meta = eff
				? effectivePreviewMeta(eff, c.details.book, c.details.release)
				: captureMetadata(c.details.book, c.details.release);
			const payload = JSON.stringify({ metadata: meta, path_format: outputScheme });
			wanted.set(c.bookId, payload);
			// The preview failure is scoped to the PAYLOAD (the exact
			// edition + scheme this preview resolves): a row whose wanted
			// payload differs from the one its recorded failure belongs to
			// has moved to a new edition and must not inherit the old
			// edition's "preview failed" notice. plan() clears the matching
			// failCount backoff the same way.
			if (c.bookId in previewErrors && batch.payloadFor.get(c.bookId) !== payload) {
				delete previewErrors[c.bookId];
			}
		}
		// Cancel timers for dispatches that are no longer wanted or whose
		// payload plan is about to supersede. This MUST run before plan so
		// the freed budget is available to the same pass's dispatch loop;
		// the timer removed the request before it ever started a fetch, so
		// release its reservation without recording a failure. Started
		// fetches have no timer and stay counted until they settle.
		for (const [id, entry] of [...previewTimers]) {
			if (
				!wanted.has(id) ||
				wanted.get(id) !== entry.payload ||
				(batch.genFor.get(id) ?? 0) !== entry.gen
			) {
				clearTimeout(entry.timer);
				cancelDispatch(batch, id, entry.payload, entry.gen);
				previewTimers.delete(id);
			}
		}
		const dispatched = plan(batch, wanted, PREVIEW_CONCURRENCY);
		// Pick up the stale-value clears plan made for queued (undispatched)
		// rows: a settled path for a PREVIOUS edition must not render while
		// its replacement waits for a free slot (the render cache is cleared
		// only for dispatched rows, so a payload change under a saturated cap
		// would leave the old path visible until a slot frees).
		outputPreviews = { ...batch.previews };
		for (const d of dispatched) {
			// Back off repeated failures: a persistently failing preview
			// (the engine is down, the format is invalid for this engine)
			// must not re-dispatch every 250 ms forever. The delay doubles
			// with each consecutive failure, capped at 5 s, and resets on a
			// success (settle clears the failCount).
			const fails = batch.failCount.get(d.id) ?? 0;
			const delay = Math.min(250 * 2 ** fails, 5000);
			const timer = setTimeout(async () => {
				// The fetch starts NOW: drop the not-started marker so a later
				// re-plan cannot cancel/release a request that is already out.
				if (previewTimers.get(d.id)?.gen === d.gen) {
					previewTimers.delete(d.id);
				}
				let ok = false;
				let value = '';
				const controller = new AbortController();
				activePreviewControllers.add(controller);
				const deadline = setTimeout(
					() => controller.abort(),
					PREVIEW_REQUEST_DEADLINE_MS
				);
				try {
					const body = JSON.parse(d.payload);
					const resp = await post<{ relative_path: string }>('/engine/preview', body, {
						signal: controller.signal
					});
					ok = true;
					value = resp.relative_path;
				} catch {
					// ok stays false: the slot is dropped and the id
					// requeues (a failed or aborted fetch retries, never
					// pins a permanent pending row).
				} finally {
					clearTimeout(deadline);
					activePreviewControllers.delete(controller);
					// OWNERSHIP, captured BEFORE settle (which mutates
					// payloadFor/genFor): only the dispatch that still owns
					// the id's slot may write previewErrors. A superseded
					// (stale) response must not record a failure for a newer
					// payload's slot, nor clear one.
					const owned =
						batch.payloadFor.get(d.id) === d.payload &&
						(batch.genFor.get(d.id) ?? 0) === d.gen;
					settle(batch, d.id, d.payload, d.gen, { ok, value });
					if (owned) {
						if (ok) {
							// An owning success clears any prior failure.
							delete previewErrors[d.id];
						} else if ((batch.failCount.get(d.id) ?? 0) >= 2) {
							// A PERSISTENT failure (2+ consecutive): show the
							// "preview failed" note (with a Retry) instead of a
							// "Resolving…" that never settles. A single
							// transient failure stays pending (the backoff keeps
							// retrying) and does not surface a note.
							previewErrors[d.id] = true;
						}
					}
					// Sync the render state: settled values and pending
					// slots both live in the module's bookkeeping now.
					outputPreviews = { ...batch.previews };
				// Wake the effect so the freed slot advances the
				// queue (plan() skips the slots that stand).
					previewBatchVersion++;
				}
			}, delay);
			previewTimers.set(d.id, { gen: d.gen, payload: d.payload, timer });
		}
	});

	/** The preview payload's metadata: the PENDING candidate's base capture
	 *  (the currently selected book+release) with the saved OVERRIDE LAYER
	 *  applied on top — the same view the queue path freezes (Go's
	 *  applyMetadataOverride overlays the manual overrides on the capture
	 *  before the job is built). Overlaying the layer on the base (not
	 *  serving the server's effective snapshot verbatim) is what lets a
	 *  release change re-base the preview: the base is the NEW release's
	 *  metadata, and only the user's manual overrides ride on top. A null
	 *  layer (no overrides, or the fetch not yet settled) returns the bare
	 *  base capture.
	 *
	 * Conventions mirror applyMetadataOverride: a non-empty scalar /
	 * non-null array overrides, and series_name / series_position apply
	 * INDEPENDENTLY (a position-only override is not gated on the name,
	 * and a name-only override does not drag the catalog position along).
	 * A cleared field is NOT removed from the preview: the server keeps
	 * the captured value in the effective metadata (the output is named
	 * from it) and pins only the write policy to clear the tag from the
	 * file, so the preview's path must resolve from the same value.
	 * Cover and chapters are not preview inputs (the engine resolves name
	 * tokens only) and are left as the base capture has them. */
	function effectivePreviewMeta(
		ov: BookMetadataOverrides | null,
		book: AudiobookDBBook,
		release: AudiobookDBRelease | null
	): Record<string, unknown> {
		const base = captureMetadata(book, release);
		if (!ov) return base;
		// The override values win for the name-bearing fields the engine
		// resolves: title, subtitle, people, series, year, genres.
		if (ov.title) base.title = ov.title;
		if (ov.subtitle) base.subtitle = ov.subtitle;
		if (ov.authors !== null) base.authors = ov.authors;
		if (ov.narrators !== null) base.narrators = ov.narrators;
		// Compose the series override PER HALF, exactly as the server's
		// applyMetadataOverride does (internal/api/overrides.go): a partial
		// edit (only one scalar filled) must not clear the other half — each
		// empty half takes the current effective first entry's value. The
		// entry is emitted only when the RESOLVED NAME is non-blank, exactly
		// as Go's BookSnapshot.SetSeries does (internal/api/snapshot.go):
		// an empty name clears the list even when a position is set. So a
		// position-only override on a selection with no catalog series
		// clears (no nameless entry), while a position-only override on a
		// named series keeps the name and applies the position.
		if (ov.series_name || ov.series_position) {
			const baseSeries = Array.isArray(base.series) ? base.series : [];
			const baseEntry =
				baseSeries.length > 0
					? (baseSeries[0] as { name?: string; position?: string })
					: { name: '', position: undefined };
			const name = ov.series_name || (baseEntry.name ?? '');
			const position = ov.series_position || (baseEntry.position ?? '');
			if (goTrim(name) !== '') {
				const entry: { name: string; position?: string } = { name };
				if (position) entry.position = position;
				base.series = [entry];
			} else {
				base.series = [];
			}
		}
		if (ov.year !== null) base.year = ov.year;
		if (ov.genres !== null) base.genres = ov.genres;
		// Cleared fields keep their captured values: the server's
		// effective metadata does too (the naming source), and only the
		// write policy pins the tag's removal. Deleting them here would
		// make the preview resolve a path the queued output does not.
		return base;
	}

	// Trims the rune set Go's unicode.IsSpace covers (what
	// strings.TrimSpace in genreTitles, internal/api/snapshot.go,
	// trims); the class mirrors IsSpace, which excludes U+FEFF.
	// JS String.prototype.trim's whitespace set differs — e.g. U+0085 —
	// and a title JS would leave would diverge the preview from the
	// saved snapshot.
	function goTrim(s: string): string {
		const ws = '[\t\n\u000B\f\r \u0085\u00A0\u1680\u2000-\u200A\u2028\u2029\u202F\u205F\u3000]';
		return s.replace(new RegExp('^' + ws + '+'), '').replace(new RegExp(ws + '+$'), '');
	}

	/** The snapshot shape a save captures for this selection — ordered
	 *  people arrays, canonical ADB book id (#480), release year. */
	function captureMetadata(book: AudiobookDBBook, release: AudiobookDBRelease | null): Record<string, unknown> {
		const releaseDate = release?.releaseDate || book.originallyPublishedAt || '';
		const meta: Record<string, unknown> = {
			title: release?.title || book.title || '',
			authors: rolePeople(book, release, 'author').map((p) => p.name),
			narrators: rolePeople(book, release, 'narrator').map((p) => p.name)
		};
		// Subtitle with the SAME precedence the server capture uses
		// (subtitleFromCatalog): the selected release's own subtitle when
		// present, then the book's, then the book's disambiguation. Without
		// it, a {subtitle} scheme resolves a different path in the preview
		// than in the queued job (the snapshot carries the value, the
		// preview payload did not).
		// trimSegment (not .trim): the server's TrimSpace capture strips
		// the Go unicode.IsSpace set (U+0085, U+00A0, ...), which JS
		// .trim leaves in — the preview payload must match the snapshot.
		const subtitle = [release?.subtitle, book.subtitle, book.disambiguation]
			.map((v) => trimSegment(v ?? ''))
			.find((v) => v !== '');
		if (subtitle) meta.subtitle = subtitle;
		if (book.id) {
			meta.book_id = book.id;
			// The queued job forwards the same canonical id as the engine's
			// supplied metadata_id; the preview payload must match, or a
			// {metadata_id} format drops the segment here while the run writes it.
			meta.metadata_id = book.id;
		}
		// The identifiers the save captures: the selection's external ASIN
		// (the same extractAsin buildUpdate sends, book first then the
		// release's own external relations) and the selected release id.
		// Included only when non-empty so the preview payload matches the
		// snapshot (absent = no segment), and a {asin}/{release_id} scheme
		// renders the same path here as the queued job will.
		const asin = extractAsin(book.external) ?? extractAsin(release?.external) ?? '';
		if (asin) meta.asin = asin;
		if (release?.id) meta.release_id = release.id;
		const year = Number(yearOf(releaseDate));
		if (Number.isFinite(year) && year > 0) meta.year = year;
		// The same series list the server capture builds (seriesFromBook in
		// internal/api/snapshot.go): EVERY named entry, in catalog order,
		// each {name, position?}. The engine's wire schema 2 carries the
		// list, not the retired scalar series_name/series_position, and the
		// {series_name}/{series_position} path tokens read the first entry —
		// so the preview must send the list the queued job will send.
		const series = (book.series ?? [])
			.map((entry) => {
				const name = seriesRecordName(entry);
				if (!name) return null;
				const position = seriesPositionValue(entry);
				return position ? { name, position } : { name };
			})
			.filter((entry): entry is { name: string; position?: string } => entry !== null);
		if (series.length) meta.series = series;
		// Same genre normalization the saved snapshot uses (genreTitles in
		// internal/api/snapshot.go): the FULL ordered list, each title
		// trimmed by goTrim (Go's unicode.IsSpace set), blanks dropped.
		// A first-genre-only preview diverged from the queued job whenever
		// the first title was blank.
		const genres = (book.genres ?? [])
			.map((g) => goTrim(g.title))
			.filter((t) => t !== '');
		if (genres.length) meta.genres = genres;
		return meta;
	}

	function proposedRelativeName(candidate: MatchCandidate): string {
		return outputPreviews[candidate.bookId] ?? '';
	}

	function fullOutputPath(candidate: MatchCandidate): string {
		if (!outputScheme) return 'Output scheme is not set — configure it in Settings.';
		if (!candidate.details.book) return 'Select a record to preview the output name.';
		if (!outputDir) return 'Output folder is not set — configure it in Settings.';
		const relative = proposedRelativeName(candidate);
		const trimmed = outputDir.replace(/\/+$/, '');
		return relative ? `${trimmed}/${relative}` : trimmed;
	}

	// ── Eligibility — one predicate for counting and saving ────

	/** Loaded and internally consistent for saving. A source pending removal
	 *  is never ready; inclusion itself is applied by isSavable. A book with
	 *  SEVERAL releases is not ready until one is selected and loaded: the
	 *  ASIN path deliberately leaves the edition unselected for the operator
	 *  to choose, and such a row must not count toward the save set. A book
	 *  with zero or one release keeps the previous behavior (no edition
	 *  selected, or exactly the selected one loaded). */
	function isReady(candidate: MatchCandidate): boolean {
		if (candidate.removing || candidate.loading || candidate.releaseLoading) return false;
		if (candidate.error || candidate.releaseError) return false;
		const book = candidate.details.book;
		if (!book || !candidate.selectedBookId || book.id !== candidate.selectedBookId) return false;
		if (candidate.selectedReleaseId) {
			return candidate.details.release?.id === candidate.selectedReleaseId;
		}
		if ((book.releases?.length ?? 0) > 1) return false;
		return candidate.details.release == null;
	}

	/** The exact set counted in the approval action and written on save. */
	function isSavable(candidate: MatchCandidate): boolean {
		return candidate.included && isReady(candidate);
	}

	/** Apply the ready/not-ready split to every row: checking the bar selects
	 *  exactly the ready rows and drops not-ready/failed lookups from the save
	 *  set, so they can never block the counted save. */
	function toggleAllReady(event: Event) {
		if (removingMany || saving) return;
		const input = event.currentTarget as HTMLInputElement;
		const include = input.checked;
		for (const candidate of candidates) {
			// A pending removal keeps its inclusion for a cancel; the write
			// applies only to rows that are actually in the save set.
			if (candidate.removing) continue;
			candidate.included = include && isReady(candidate);
			// An explicit bar action supersedes a pick still in flight.
			candidate.inclusionRev += 1;
			// The inclusion edit is an operator choice: record it per row so
			// it survives navigation (merge keeps the override fields).
			setChoices(candidate.bookId, { included: candidate.included });
		}
		removalNotice = '';
		// An inclusion edit supersedes a pending retry notice: the region
		// falls back to the batch count, which now reflects the edit.
		retireRetryNotice();
	}

	/** Inclusion is the save set; changing it re-arms the live region so a
	 *  stale removal sentence never narrates the new count. */
	function setIncluded(candidate: MatchCandidate, included: boolean) {
		if (removingMany || saving) return;
		candidate.included = included;
		candidate.inclusionRev += 1;
		// The inclusion edit is an operator choice: record it so it survives
		// navigation (merge keeps the override fields).
		setChoices(candidate.bookId, { included: candidate.included });
		removalNotice = '';
		// An inclusion edit supersedes a pending retry notice: the region
		// falls back to the batch count, which now reflects the edit.
		retireRetryNotice();
	}

	function measureDescriptionOverflow(
		node: HTMLElement,
		value: { candidate: MatchCandidate; description: string; open: boolean }
	) {
		let current = value;
		let frame = 0;
		const measure = () => {
			cancelAnimationFrame(frame);
			frame = requestAnimationFrame(() => {
				const wasOpen = node.classList.contains('match__desc-text--open');
				if (wasOpen) node.classList.remove('match__desc-text--open');
				current.candidate.descriptionOverflow = node.scrollHeight > node.clientHeight + 1;
				if (wasOpen) node.classList.add('match__desc-text--open');
			});
		};
		const observer = new ResizeObserver(measure);
		observer.observe(node);
		measure();
		return {
			update(next: typeof current) {
				current = next;
				measure();
			},
			destroy() {
				observer.disconnect();
				cancelAnimationFrame(frame);
			}
		};
	}

	function setIndeterminate(node: HTMLInputElement, value: boolean) {
		node.indeterminate = value;
		return {
			update(next: boolean) {
				node.indeterminate = next;
			}
		};
	}

	function showEvidenceExplanation(event: MouseEvent | FocusEvent) {
		const trigger = event.currentTarget as HTMLElement;
		const wrapper = trigger.parentElement as HTMLElement;
		const popover = wrapper.querySelector<HTMLElement>('.match__explanation-popover');
		if (!popover) return;
		if (!popover.matches(':popover-open')) popover.showPopover();
		const anchor = trigger.getBoundingClientRect();
		const bounds = popover.getBoundingClientRect();
		popover.style.left = `${Math.max(8, Math.min(anchor.left, window.innerWidth - bounds.width - 8))}px`;
		popover.style.top = `${Math.max(8, Math.min(anchor.bottom + 7, window.innerHeight - bounds.height - 8))}px`;
	}

	function scheduleEvidenceExplanationClose(wrapper: HTMLElement, popover: HTMLElement) {
		window.setTimeout(() => {
			if (wrapper.matches(':hover') || popover.matches(':hover')) {
				scheduleEvidenceExplanationClose(wrapper, popover);
				return;
			}
			if (wrapper.contains(document.activeElement)) return;
			popover.hidePopover();
		}, 120);
	}

	function hideEvidenceExplanation(event: MouseEvent | FocusEvent) {
		const trigger = event.currentTarget as HTMLElement;
		const wrapper = trigger.parentElement as HTMLElement;
		const popover = wrapper.querySelector<HTMLElement>('.match__explanation-popover');
		if (!popover) return;
		if (event.type === 'mouseleave') {
			scheduleEvidenceExplanationClose(wrapper, popover);
			return;
		}
		const nextFocus = (event as FocusEvent).relatedTarget;
		if (event.type === 'focusout' && nextFocus instanceof Node && wrapper.contains(nextFocus)) return;
		popover.hidePopover();
	}

	function dismissEvidenceExplanation(event: KeyboardEvent) {
		if (event.key !== 'Escape') return;
		const trigger = event.currentTarget as HTMLElement;
		trigger.parentElement?.querySelector<HTMLElement>('.match__explanation-popover')?.hidePopover();
	}

	function selectedEvidence(candidate: MatchCandidate) {
		return currentEvidence(candidate.evidence, {
			bookId: candidate.selectedBookId,
			releaseId: candidate.selectedReleaseId,
			loadedBookId: candidate.details.book?.id ?? null,
			loadedReleaseId: candidate.details.release?.id ?? null,
			ready: isReady(candidate) && !candidate.loading && !candidate.releaseLoading && !candidate.error && !candidate.releaseError
		});
	}

	async function getEvidence<T>(
		candidate: MatchCandidate,
		seq: number,
		bookId: string,
		releaseId: string | null,
		path: string
	): Promise<T | null> {
		if (activeEvidenceRequests >= RELEASE_REQUEST_CONCURRENCY) {
			await new Promise<void>((resume) => evidenceWaiters.push(resume));
		} else {
			activeEvidenceRequests++;
		}
		try {
			if (
				catalogController.signal.aborted ||
				!candidates.includes(candidate) ||
				seq !== candidate.seq ||
				candidate.selectedBookId !== bookId ||
				candidate.selectedReleaseId !== releaseId
			) return null;
			return await getCatalog<T>(path);
		} finally {
			const next = evidenceWaiters.shift();
			if (next) next();
			else activeEvidenceRequests--;
		}
	}

	/** Load the selection-scoped evidence report after the catalog record
	 *  settles. Reports have no source-snapshot version, so an existing
	 *  selection report cannot be trusted across a refreshed detail load or
	 *  remount. Requests share the catalog cooldown and a bounded queue. */
	async function loadEvidence(candidate: MatchCandidate, force = false) {
		const bookId = candidate.selectedBookId;
		if (!bookId || candidate.details.book?.id !== bookId) return;
		const releaseId = candidate.selectedReleaseId;
		const seq = candidate.seq;
		const params = new URLSearchParams({ book_id: bookId });
		if (releaseId) params.set('release_id', releaseId);
		// A forced re-fetch (a pick, an edition change) re-fetches the
		// evidence against the catalog too: refresh=1 bypasses the server
		// cache's lookup and upserts the fresh report under the canonical
		// key.
		let path = `/books/${candidate.bookId}/match-evidence?${params.toString()}`;
		if (force) path = withRefresh(path);
		candidate.evidence = undefined;
		try {
			const report = await getEvidence<MatchEvidenceReport>(candidate, seq, bookId, releaseId, path);
			if (
				report === null ||
				!candidates.includes(candidate) ||
				seq !== candidate.seq ||
				candidate.selectedBookId !== bookId ||
				candidate.selectedReleaseId !== releaseId
			) {
				return;
			}
			candidate.evidence = report;
			// The session cache deliberately does NOT store the evidence
			// report: the server versions its cache by the book's
			// source-snapshot hash, but the report itself carries no
			// snapshot version and the pending list exposes none, so a
			// cached report could never be checked against the book's
			// CURRENT snapshot. A reprobe that changed an embedded release
			// id or title would keep the lookup fingerprint and hydrate a
			// stale report (e.g. a stale exact-edition badge). The row's
			// own evidence is the live report; on remount the row re-runs
			// its lookup and re-fetches evidence against the current
			// snapshot instead of serving a possibly-stale one.
		} catch {
			// Do not retain an older selection report after its details changed.
		}
	}

	type MatchStateKind = 'auto' | 'manual' | 'none' | 'low' | 'loading' | 'choose' | 'error';

	/** The catalog match state — the existing manualPick, details.book,
	 *  searchResults, error, releaseError, and readiness flags only. No
	 *  invented confidence scores. */
	function matchState(candidate: MatchCandidate): { kind: MatchStateKind; text: string } {
		if (candidate.removing || removingNow === candidate.bookId) {
			return {
				kind: 'loading',
				text:
					candidate.removingConfirming || removingNow === candidate.bookId
						? 'Removing…'
						: 'Removal pending'
			};
		}
		// A 429 cooldown with an armed automatic retry: the row is not
		// terminally failed. This check leads — BEFORE the loading and
		// waiting branches — so the retry fetch (which runs with the cooldown
		// state kept) reads as one stable sentence for the whole cycle
		// instead of flipping to "Loading record…" between attempts. The
		// countdown is derived from the deadline on every render, so it
		// keeps ticking down while the fetch runs. It requires the error:
		// the error is cleared the moment the retry fetch settles (or the
		// attempt limit is reached), and a cooldown without an error is a
		// row that has moved on — the loading/waiting branches own it.
		if (candidate.cooldown && candidate.error) {
			// cooldownTick (a 1s interval while any row is in cooldown) is
			// read so the countdown re-renders; the deadline is the source
			// of truth, the tick only forces the read.
			void cooldownTick;
			const seconds = Math.max(1, Math.ceil((candidate.cooldown.deadline - Date.now()) / 1000));
			// kind 'loading', not 'error': the queue is actively re-running
			// the row, so this is a wait, not a failure. 'loading' makes
			// matchStatus expose the sentence as a live status
			// (role="status"), so assistive tech is told the automatic retry
			// is armed. The error block stays hidden via the c.cooldown gate
			// in the markup, independent of this kind.
			return {
				kind: 'loading',
				text: `Rate limited — retrying automatically in ${seconds}s`
			};
		}
		if (candidate.loading && !candidate.details.book && !candidate.error)
			return { kind: 'loading', text: 'Loading record…' };
		// A row waiting for its queue slot — a first lookup that has not been
		// admitted, or a manual retry awaiting admission — is not fetching and
		// not failed: name the wait honestly. Derived from retryPending (and
		// the absence of a trail for a first run), never from the error being
		// cleared, so a queued retry can never read as a settled no-match.
		// A QUEUED retry (retryPending) still reads as a wait even while it
		// carries its old error: retryCandidate's selected-row path leaves the
		// error set and marks the row retryPending while the re-fetch waits for
		// a queue slot, so the wait must not be gated on the error being
		// cleared. The empty-trail arm (a first run with no attempts) is the
		// one the error gates: a failed manual pick has no attempt trail and
		// retryPending is false, so its empty trail must not read as a
		// first-run wait (the error branch below owns the row).
		if (
			!candidate.details.book &&
			!candidate.loading &&
			!candidate.releaseError &&
			(candidate.retryPending || (!candidate.error && !candidate.attempts?.length))
		)
			return { kind: 'loading', text: 'Waiting for automatic match' };
		if (candidate.error) return { kind: 'error', text: 'Catalog lookup failed' };
		if (candidate.releaseError) return { kind: 'error', text: 'Edition failed to load' };
		if (!candidate.details.book) {
			return candidate.searchResults.length === 0
				? { kind: 'none', text: 'No catalog match' }
				: { kind: 'low', text: 'No close title match' };
		}
		if (!isReady(candidate)) {
			// A multi-release book with no edition chosen is a real state,
			// not a pending fetch: the row is not "loading" anything, it
			// waits for the operator. Name it.
			if ((candidate.details.book.releases?.length ?? 0) > 1) {
				return { kind: 'choose', text: 'Choose edition' };
			}
			return { kind: 'loading', text: 'Loading edition…' };
		}
		if (candidate.manualPick) return { kind: 'manual', text: 'Chosen manually' };
		return candidate.asinPick
			? { kind: 'auto', text: 'Selected by source ASIN' }
			: { kind: 'auto', text: 'Selected by title search' };
	}

	/** Renders the attempt trail as one scannable sentence: the stages that
	 *  ran, in order, with what each produced. The row's answer to "what was
	 *  tried" — ASIN vs title search vs a failed lookup — without opening
	 *  Review. A matched row collapses to its origin; an exception names the
	 *  stage that stopped the sequence. */
	function attemptTrailText(candidate: MatchCandidate, trail: MatchAttempt[]): string {
		const parts: string[] = [];
		for (const attempt of trail) {
			if (attempt.kind === 'asin') {
				parts.push(
					attempt.outcome === 'matched'
						? `source ASIN ${attempt.query} found a record`
						: `source ASIN ${attempt.query}: no record`
				);
			} else if (attempt.kind === 'title-search') {
				if (attempt.outcome === 'failed') {
					// The search itself failed, not a search that ran and
					// found nothing: name the failure so the trail does not
					// read as a zero-result search.
					parts.push(`title search “${attempt.query}” failed`);
				} else {
					// The count lives in the primary sentence ("Title search
					// returned N records"); the trail only says a search ran, so
					// the same number is not stated twice.
					parts.push(`title search “${attempt.query}”`);
				}
			} else if (attempt.kind === 'gate') {
				parts.push(
					attempt.outcome === 'matched'
						? 'a record passed automatic title matching'
						: 'none passed automatic title matching'
				);
			} else if (attempt.kind === 'fetch') {
				parts.push(attempt.outcome === 'failed' ? 'the record could not be loaded' : 'record loaded');
			}
		}
		return parts.join(' · ');
	}

	/** The error line, made distinguishable: the cleaned sentence leads, and
	 *  the stage that broke (from the attempt trail) names WHAT was tried when
	 *  the sentence alone would read the same for every failure. A rate limit
	 *  already names its cause, so it stands alone. */
	function errorLine(candidate: MatchCandidate): string {
		return candidate.error?.message ?? '';
	}

	/** The stage that broke, rendered as a quiet secondary line under the
	 *  cause: what was tried when the failure hit. Empty when no stage ran
	 *  (the failure happened before any lookup). */
	function errorStage(candidate: MatchCandidate): string {
		const trail = candidate.attempts ?? [];
		const last = trail[trail.length - 1];
		if (last?.kind === 'title-search' && last.outcome === 'failed') {
			// A title search that FAILED (not one that ran and found
			// nothing): the stage names the failure, not a search that ran.
			return `Title search “${last.query}” failed`;
		}
		if (last?.kind === 'title-search' && last.outcome !== 'matched') {
			return `Tried: title search “${last.query}”`;
		}
		if (last?.kind === 'asin' && last.outcome !== 'matched') {
			return `Tried: source ASIN ${last.query}`;
		}
		if (last?.kind === 'fetch' && last.outcome === 'failed') {
			return 'Tried: loading the record';
		}
		return '';
	}

	/** Shared match state for batch, focused comparison and source index. */
	function statusText(candidate: MatchCandidate): string {
		if (candidate.details.book && isReady(candidate) && !candidate.included)
			return 'Excluded from save';
		return matchState(candidate).text;
	}

	function statusKind(
		candidate: MatchCandidate
	): MatchStateKind | 'excluded' {
		if (candidate.details.book && isReady(candidate) && !candidate.included) return 'excluded';
		return matchState(candidate).kind;
	}

	// ── Rich option metadata (hydrated, cached) ────────────────

	function optionBook(candidate: MatchCandidate, hit: AudiobookDBBook): AudiobookDBBook {
		const selected = candidate.details.book;
		return hydration[hit.id]?.book ?? (selected?.id === hit.id ? selected : hit);
	}

	function optionMeta(candidate: MatchCandidate, hit: AudiobookDBBook) {
		const entry = hydration[hit.id];
		const book = optionBook(candidate, hit);
		const editionCount = book.releases?.length ?? 0;
		const source = editionCount > 1 ? releaseScoreSource(candidate, book) : null;
		const scored = editionCount > 1 ? (source ? closestRelease(book, source) : null) : null;
		// The scorer's `best` is the only edition suggestion a multi-release
		// book may carry: the hydration cache is shared across sources, so an
		// unscored multi-release book must not suggest a release another
		// source selected (it would ride along on a book-level pick without
		// edition evidence). A single-release book keeps the entry's release.
		const release = scored ? scored.best : editionCount > 1 ? null : entry?.release ?? null;
		const authors = roleNames(book, release, 'author');
		const narrators = editionCount > 1 ? '' : roleNames(book, release, 'narrator');
		const runtime = editionCount > 1 ? '' : runtimeLabel(releaseRuntimeMs(release));
		const disambiguation = book.disambiguation || hit.disambiguation || '';
		const editionTitle = release && editionCount > 1
			? `Closest edition: ${editionOptionLabel(release, book.title)}`
			: release?.title && release.title !== book.title ? release.title : '';
		const edition = [editionTitle, disambiguation].filter(Boolean).join(' · ');
		const state: 'loading' | 'error' | 'ready' = entry
			? entry.loading
				? 'loading'
				: entry.error
					? 'error'
					: 'ready'
			: 'loading';
		// The book-level "selected" flag reflects the active selection, not the
		// scorer's closest edition: a multi-release book selected with an edition
		// the scorer does not rank first (including an ASIN-resolved edition) is
		// still the active, savable selection. The edition comparison belongs to
		// the edition drill-down list, which marks the exact chosen release.
		const selected = candidate.selectedBookId === hit.id;
		// The VISIBLE edition choices order closest-first: the ranking from the
		// scorer when it could run, the book's own order when it could not
		// (no source hints, a partial detail list). The ranking is read from
		// the scorer's ranked ids — every input release was scored, so the
		// ranked set IS the release set — not from the hydrated book object,
		// which may hold a stale release order. Automatic selection stays on
		// `best` (releaseId), which the ranking never rewrites.
		const rankedIds = scored?.rankedIds;
		const editions = rankedIds
			? rankedIds
					.map((id) => book.releases.find((option) => option.id === id))
					.filter((option): option is AudiobookDBBook['releases'][number] => option != null)
			: book.releases;
		return { book, releaseId: release?.id ?? null, editionCount, selected, authors, narrators, runtime, edition, state, editions };
	}

	/** The VISIBLE edition choices of a book: the scorer's ranking
	 *  (closest-first, via optionMeta's `editions`) when it ran, otherwise the
	 *  book's own release order. The automatic selection stays on the scorer's
	 *  `best`; this order only changes what the operator SEES first. */
	function rankedEditions(candidate: MatchCandidate, book: AudiobookDBBook): AudiobookDBBook['releases'] {
		return optionMeta(candidate, book).editions;
	}

	/** Edition labels lead with what actually distinguishes releases: narrator,
	 *  runtime and release date. A title shared with the book is noise; a
	 *  missing title falls back to the real release ID. */
	function editionOptionLabel(option: { id: string; title: string }, bookTitle: string): string {
		const entry = editionDetails[option.id];
		const release = entry?.release ?? null;
		const title = release?.title || option.title || '';
		const parts: string[] = [];
		if (title && title !== bookTitle) parts.push(title);
		if (release) {
			if (release.subtitle && release.subtitle !== title) parts.push(release.subtitle);
			const narrators = roleNames(null, release, 'narrator');
			const runtime = runtimeLabel(releaseRuntimeMs(release));
			const released = dateLabel(release.releaseDate);
			if (narrators) parts.push(narrators);
			if (runtime) parts.push(runtime);
			if (released) parts.push(released);
			const publisher = publisherName(release);
			if (publisher) parts.push(publisher);
		}
		const state: 'loading' | 'error' | 'ready' = !entry
			? 'loading'
			: entry.loading
				? 'loading'
				: entry.error
					? 'error'
					: 'ready';
		if (state === 'loading') {
			return parts.length > 0
				? `${parts.join(' · ')} · loading details…`
				: `${title || `Release ${option.id}`} · loading details…`;
		}
		if (state === 'error') {
			return parts.length > 0
				? `${parts.join(' · ')} · details unavailable`
				: `${title || `Release ${option.id}`} · details unavailable · #${option.id}`;
		}
		if (parts.length === 0) {
			return title ? `${title} · #${option.id}` : `Release ${option.id}`;
		}
		return parts.join(' · ');
	}

	// ── Candidate picker — in-flow rich listbox ────────────────

	function togglePicker(candidate: MatchCandidate) {
		if (pickerCandidateId === candidate.bookId) {
			closePicker();
		} else {
			openPicker(candidate);
		}
	}

	function openPicker(candidate: MatchCandidate) {
		pickerCandidateId = candidate.bookId;
		// Reopening is an explicit request: recover options whose detail
		// request previously failed, while successful entries stay cached.
		hydrateOptions(candidate.searchResults, true);
		// Cursor starts on the current selection, else the first hit
		const idx = candidate.searchResults.findIndex((b) => b.id === candidate.selectedBookId);
		pickerIndex = idx >= 0 ? idx : candidate.searchResults.length > 0 ? 0 : -1;
	}

	function closePicker() {
		pickerCandidateId = null;
		pickerIndex = -1;
	}

	function focusEditionPicker(candidate: MatchCandidate, bookId: string): boolean {
		if (mode !== 'focused' || active !== candidate || candidate.selectedBookId !== bookId || candidate.selectedReleaseId) return false;
		const picker = document.getElementById(`match-edition-${candidate.bookId}`);
		if (!picker) return false;
		const panel = picker.closest('details');
		if (panel) panel.open = true;
		picker.focus();
		return true;
	}

	/** The edition a BOOK-level pick passes: the operator's current edition
	 *  when this book is already selected AND holds one (a re-pick of the
	 *  loaded record keeps their chosen edition — the scorer's closest
	 *  suggestion is not an edition choice the operator made, and passing it
	 *  would silently reset their selection). A selected book with NO edition
	 *  applies the suggestion instead: keeping none (passing null) would take
	 *  the sameLoaded fast path and leave Save blocked on a book the operator
	 *  picked without an edition. Otherwise the scorer's closest edition.
	 *  Explicit edition actions pass their own release and never go through
	 *  this. */
	function bookPickReleaseId(candidate: MatchCandidate, bookId: string, suggestedReleaseId: string | null): string | null {
		// A book is "already selected" when it holds the row's selection. The
		// details.book check is NOT part of it: a by-ASIN pick caches the hit
		// with details.book null, and the row still holds its edition.
		if (candidate.selectedBookId === bookId && candidate.selectedReleaseId) {
			return candidate.selectedReleaseId;
		}
		return suggestedReleaseId;
	}

	function pickResult(candidate: MatchCandidate, book: AudiobookDBBook, releaseId: string | null) {
		const triggerId = `match-picker-trigger-${candidate.bookId}`;
		// A focused pick is a forced re-lookup: force so the fetches bypass
		// the page memos and send refresh=1 (the server cache re-fetches).
		void selectResult(candidate, book.id, true, true, releaseId, true).then(async () => {
			await tick();
			if (focusEditionPicker(candidate, book.id)) return;
			const trigger = document.getElementById(triggerId);
			if (trigger instanceof HTMLButtonElement) trigger.focus();
		});
	}

	function movePickerCursor(delta: number) {
		const candidate = pickerCandidate;
		if (!candidate) return;
		const n = candidate.searchResults.length;
		if (n === 0) return;
		pickerIndex = (pickerIndex + delta + n) % n;
	}

	function movePickerIndex(i: number) {
		const candidate = pickerCandidate;
		if (candidate && i >= 0 && i < candidate.searchResults.length) pickerIndex = i;
	}

	function pickerKeydown(event: KeyboardEvent, candidate: MatchCandidate) {
		switch (event.key) {
			case 'ArrowDown':
				event.preventDefault();
				if (pickerCandidateId === candidate.bookId) {
					movePickerCursor(1);
				} else {
					openPicker(candidate);
				}
				break;
			case 'ArrowUp':
				event.preventDefault();
				if (pickerCandidateId === candidate.bookId) {
					movePickerCursor(-1);
				}
				break;
			case 'Enter':
			case ' ':
				event.preventDefault();
				if (pickerCandidateId === candidate.bookId) {
					if (pickerIndex >= 0 && pickerIndex < candidate.searchResults.length) {
						const book = candidate.searchResults[pickerIndex];
						pickResult(candidate, book, bookPickReleaseId(candidate, book.id, optionMeta(candidate, book).releaseId));
					}
				} else {
					openPicker(candidate);
				}
				break;
			case 'Escape':
				event.preventDefault();
				closePicker();
				break;
		}
	}

	function pickedTitle(candidate: MatchCandidate): string {
		return (
			candidate.searchResults.find((b) => b.id === candidate.selectedBookId)?.title ??
			candidate.details.book?.title ??
			''
		);
	}

	// ── Batch save ─────────────────────────────────────────────

	async function saveMatches(scope?: MatchCandidate[]) {
		if (removingMany || saving) return;
		// The save invariant (the Save button is disabled on the same
		// check): every included row is verified and its preview has
		// settled. A scoped retry re-checks its own set below.
		if (!saveReady) return;
		// Unscoped (the Save button) saves every currently savable source.
		// Scoped (a save-failure Retry) saves ONLY the sources approved for
		// that attempt: recomputing isSavable would queue a source that
		// became savable AFTER the failed save, silently changing the batch.
		const ready = scope ?? candidates.filter(isSavable);
		if (scope) {
			for (const c of scope) {
				if (!candidates.includes(c) || !isSavable(c)) {
					// The batch changed since the failed save (a source was
					// removed or is no longer savable): do not silently save
					// a different set.
					pageError = {
						message: 'The batch changed since the failed save; review and save again.',
						rateLimited: false,
						raw: 'batch changed since failed save'
					};
					// A reload would discard the operator's unsaved selections
					// and a re-save is meaningless until they re-review: hide
					// the Retry button for this error.
					pageRetry = null;
					pageRetryHidden = true;
					return;
				}
				// The invariant must hold for the SCOPED set too: a scoped
				// retry re-saves only the sources approved for that attempt.
				// A row mid-fetch (Verify / pick) is not savable: abort
				// rather than save a subset that omits it.
				if (
					c.loading ||
					!c.details.detailLoaded ||
					(outputPreviews[c.bookId] ?? '') === ''
				) {
					pageError = {
						message: 'Verify the catalog details before saving.',
						rateLimited: false,
						raw: 'unverified or preview-less row in save set'
					};
					pageRetry = null;
					pageRetryHidden = true;
					return;
				}
			}
		}
		if (ready.length === 0) return;
		saving = true;
		pageError = null;
		pageRetry = null;
		pageRetryHidden = false;
		// Capture each candidate's identity at the moment the save starts.
		// A selection change (selectResult / chooseRelease) bumps seq and
		// swaps the book/release; if one lands mid-preflight, the preflight
		// would restore a stale book onto the new release. The guards on the
		// selection entry points block most of these, but a pick issued
		// before the save started can still resolve during the await — so
		// re-verify after every await and abort if the selection moved.
		const captured = new Map(
			ready.map((c) => [c, { seq: c.seq, bookId: c.selectedBookId }])
		);
		const selectionStale = (c: MatchCandidate) => {
			const cap = captured.get(c);
			return !cap || cap.seq !== c.seq || cap.bookId !== c.selectedBookId;
		};
		try {
			// Synchronous guard BEFORE any PUT: a by-ASIN pick whose
			// canonical detail fetch failed keeps the by-asin hit, which
			// lacks `external`. buildUpdate would then send asin: '',
			// silently clearing a previously captured ASIN from an
			// unverified book. A row mid-fetch (Verify / pick) is likewise
			// not savable. The Save button is disabled on exactly this
			// check, so this only fires for a race (the row became
			// unverified, preview-less, or loading between the click and
			// now): abort the whole batch (save nothing) rather than clear
			// some ASINs or omit a verifying row while saving the rest.
			if (
				ready.some(
					(c) =>
						c.loading ||
						!c.details.detailLoaded ||
						(outputPreviews[c.bookId] ?? '') === ''
				)
			) {
				throw new Error('verify the catalog details before saving');
			}
			if (ready.some(selectionStale)) throw selectionChangedDuringSave();
			// Build every payload SYNCHRONOUSLY (no await between the
			// build and the PUT): a payload is a snapshot of the selection
			// at save time, so it must not be recomputed after an await
			// where the selection could have moved.
			const payloads = ready.map((candidate) => ({
				bookId: candidate.bookId,
				body: buildUpdate(candidate)
			}));
			await Promise.all(
				payloads.map(async (p) => {
					await put<BookWithPeople>(`/books/${p.bookId}`, p.body);
					// A partial batch may contain both successful and failed PUTs.
					// Retire only the rows the server actually accepted; failed
					// rows keep their operator choices for the next attempt.
					forgetRow(p.bookId);
				})
			);
			await goto('/process');
		} catch (e) {
			const cleaned = toCleanedError(e);
			if (e instanceof SelectionChangedDuringSave) {
				pageError = {
					...cleaned,
					message: 'The selection changed while preparing the save; review and save again.'
				};
				// Re-saving is safe (the selection is now settled); a full
				// reload would discard the operator's manual choices. Scope
				// to THIS attempt's set so a retry cannot queue a source
				// that became savable after the failure.
				pageRetry = () => void saveMatches(ready);
				pageRetryHidden = false;
			} else {
				pageError = cleaned;
				// A genuine failure (PUT rejected, etc.): the alert's
				// default reload is the right recovery.
				pageRetry = null;
				pageRetryHidden = false;
			}
			// pageError owns the user-visible failure and recovery action; the
			// fire-and-forget Save handler has no caller that can consume a rejection.
		} finally {
			saving = false;
		}
	}

	// Thrown (and caught) by saveMatches when a candidate's selection moved
	// during the preflight awaits. It is a control-flow marker, not a real
	// API error: toCleanedError renders a neutral message for it.
	class SelectionChangedDuringSave extends Error {}
	function selectionChangedDuringSave(): SelectionChangedDuringSave {
		return new SelectionChangedDuringSave('selection changed during save');
	}

	function buildUpdate(candidate: MatchCandidate): UpdateBookRequest {
		const book = candidate.details.book;
		const release = candidate.details.release;
		const releaseDate = release?.releaseDate || book?.originallyPublishedAt || '';
		const runtimeMs = releaseRuntimeMs(release);
		// The book's series field renders directly in the book list/detail,
		// so store the upstream series NAME, never the opaque seriesId —
		// and skip entries that carry no name rather than falling back to
		// the ID.
		const series = (book?.series ?? [])
			.map((entry) => {
				const name = seriesRecordName(entry);
				if (!name) return '';
				const position = seriesPositionValue(entry);
				return [name, position ? `#${position}` : ''].filter(Boolean).join(' ');
			})
			.filter(Boolean)
			.join(', ');
		return {
			// Send upstream_override only when focused review edited or
			// reset it this session. An absent field is UNCHANGED by the Go
			// patch handler, so a batch save (no override control) never
			// restores a stale loaded value over a newer one.
			...(candidate.overrideDirty ? { upstream_override: candidate.upstreamOverride } : {}),
			title: release?.title || book?.title || candidate.title,
			// ALWAYS send both identifiers (never undefined): omission/null
			// is treated as UNCHANGED by the Go patch handler, so the empty
			// string is what clears a stale value when this selection has
			// no ASIN (or no release) — the snapshot's ASIN follows the
			// selection, and the release id must match the book saved.
			// Every production AudiobookDB Audible link is release-scoped, so
			// a book whose `external` array is empty falls back to the
			// selected release's own external relations.
			asin: extractAsin(book?.external) ?? extractAsin(release?.external) ?? '',
			audiobookdb_book_id: book?.id,
			audiobookdb_release_id: release?.id ?? '',
			description: book?.description || undefined,
			release_date: releaseDate,
			series: series || undefined,
			// ALWAYS send both identifiers (never undefined) — same rule as
			// asin above: omission is UNCHANGED, so a selection whose
			// release is gone must CLEAR the stale publisher with the empty
			// string, never leave the previous edition's publisher on the row.
			publisher: release ? (publisherName(release) ?? '') : '',
			// ALWAYS send the language (never undefined) — same rule as
			// asin/publisher above: omission is UNCHANGED, so a selection
			// whose release carries no language must CLEAR the stale book-row
			// language with the empty string, never leave the previous
			// edition's language standing (finding F4). The Go patch handler
			// sets the column when the pointer is non-nil, and "" is
			// non-nil, so it clears.
			language: release?.language?.name ?? '',
			runtime_length_minutes: runtimeMs ? Math.round(runtimeMs / 60000) : undefined,
			cover_image_url: selectedCover(candidate),
			status: 'matched',
			authors: rolePeople(book, release, 'author'),
			narrators: rolePeople(book, release, 'narrator')
		};
	}

	$effect(() => {
		loadPending();
	});
</script>

<svelte:head>
	<title>Match — Bragi Books</title>
</svelte:head>

<svelte:window
	onclick={(e) => {
		if (
			pickerCandidateId !== null &&
			!(e.target instanceof Element && e.target.closest('.match-picker, .match-picker__trigger'))
		) {
			closePicker();
		}
	}}
/>

{#snippet matchStatus(kind: MatchStateKind | 'excluded', text: string)}
	<span class="match__status" data-kind={kind} role={kind === 'loading' ? 'status' : undefined}>{text}</span>
{/snippet}

{#snippet proposalStatus(c: MatchCandidate)}
	{@const kind = matchState(c).kind}
	{#if kind === 'auto' || kind === 'manual'}
		{@const report = selectedEvidence(c)}
		{@const badge = evidenceBadge(report, c.manualPick, c.asinPick)}
		{@const fields = badge.kind === 'conflict' ? conflictingEvidenceFields(report) : []}
		{@const identifiers = report && (report.sourceRead.status === 'read' || report.sourceRead.status === 'partial') ? report.identifiers : []}
		<span class="match__explanation" data-evidence-origin={badge.kind}>
			{#if badge.origin !== badge.label}<span class="match__origin-axis">{badge.origin}</span>{/if}
			<button type="button" class="match__origin" data-evidence-origin={badge.kind} aria-describedby="match-evidence-origin-{c.bookId}" aria-label="{badge.label} details"
				onmouseenter={showEvidenceExplanation} onmouseleave={hideEvidenceExplanation}
				onfocus={showEvidenceExplanation} onblur={hideEvidenceExplanation} onkeydown={dismissEvidenceExplanation} onclick={showEvidenceExplanation}>
				{#if badge.kind === 'verified'}<svg viewBox="0 0 24 24" aria-hidden="true"><path d="m5 12 4 4L19 6" /></svg>{:else if badge.kind === 'conflict'}<svg viewBox="0 0 24 24" aria-hidden="true"><path d="m12 3 10 18H2L12 3Zm0 6v5m0 3v1" /></svg>{/if}
				<span>{badge.label}</span>
			</button>
			<span id="match-evidence-origin-{c.bookId}" class="match__explanation-popover" popover="auto" role="tooltip">
				<strong>{badge.identityScope === 'book' ? 'Exact book ID' : badge.label}</strong>
				{#if badge.kind === 'conflict'}
					{#if fields.length}<span class="match__explanation-line">Fields differ: {fields.map((field) => evidenceFieldLabels[field]).join(', ')}.</span>{/if}
					{#if identifiers.some((identifier) => identifier.state === 'conflict')}<span class="match__explanation-line">The source identifier points to a different record.</span>{/if}
				{:else}
					<span class="match__explanation-line">{#if badge.identityScope === 'edition'}Source identifier matches this edition.{:else if badge.identityScope === 'book'}{#if c.asinPick && !c.manualPick}Matched by the source file's ASIN. Identifies the book, not the edition.{:else}Identifies the book, not the edition.{/if}{:else if c.manualPick}You chose this record; check its narrator and edition.{:else if c.asinPick}Matched by the source file's ASIN; check narrator and edition.{:else}Title-based suggestion; check narrator and edition.{/if}</span>
				{/if}
			</span>
		</span>
		{#if c.details.book && isReady(c) && !c.included}
			<span class="match__excluded-axis">Excluded from save</span>
		{/if}
	{:else}
		{@render matchStatus(kind, statusText(c))}
	{/if}
{/snippet}

{#snippet comparisonValues(source: string | undefined, catalog: string | undefined)}
	<span class="match__comparison-values">
		<span class="match__comparison-label">Source</span>
		<span class="match__comparison-value">{source}</span>
		<span class="match__comparison-label">Catalog</span>
		<span class="match__comparison-value">{catalog}</span>
	</span>
{/snippet}

{#snippet fieldEvidence(c: MatchCandidate, field: EvidenceField, value: string)}
	{@const comparison = evidenceComparison(selectedEvidence(c), field)}
	{@const mark = comparisonMark(comparison, field)}
	{@const runtimeDiff = field === 'runtime' && mark && comparison?.durations ? compareRuntimeDurations(comparison.durations) : null}
	{@const explain = mark === 'different' || mark === 'close' || (field === 'runtime' && mark === 'match' && !!comparison?.durations) || (field === 'runtime' && comparison?.state === 'not_comparable' && !!comparison.selected?.trim() && !!comparison.provenance?.trim())}
	{#if explain}
		{@const tooltipId = `match-evidence-${c.bookId}-${field}`}
		<span class="match__explanation match__field-explanation" data-evidence-field={field} data-evidence-state={mark ?? 'not_comparable'}>
			<button type="button" class="match__field-mark match__field-trigger" data-evidence-state={mark ?? 'not_comparable'} aria-describedby={tooltipId} aria-label="{evidenceFieldLabels[field]}: {comparisonLabels[comparison!.state]}"
				onmouseenter={showEvidenceExplanation} onmouseleave={hideEvidenceExplanation}
				onfocus={showEvidenceExplanation} onblur={hideEvidenceExplanation} onkeydown={dismissEvidenceExplanation} onclick={showEvidenceExplanation}>
				<span class="match__field-value">{value}</span>
				<svg viewBox="0 0 24 24" aria-hidden="true">{#if mark === 'different'}<path d="m12 3 10 18H2L12 3Zm0 6v5m0 3v1" />{:else if mark === 'close'}<path d="M4 9c5-6 11 6 16 0M4 15c5-6 11 6 16 0" />{:else if mark === 'match'}<path d="m5 12 4 4L19 6" />{:else}<circle cx="12" cy="12" r="9" /><path d="M12 11v5m0-9h.01" />{/if}</svg>
				<span class="sr-only">{evidenceFieldLabels[field]}: {comparisonLabels[comparison!.state]}. See Source details.</span>
			</button>
			<span id={tooltipId} class="match__explanation-popover" popover="auto" role="tooltip">
				{#if field === 'runtime' && runtimeDiff}
					<strong>Runtime comparison</strong>
					<RuntimeComparison result={runtimeDiff} />
				{:else if field === 'runtime' && mark && comparison!.durations}
					<strong>Runtime comparison</strong>
					{@render comparisonValues(comparison!.source?.trim(), comparison!.selected?.trim())}
					<span class="match__explanation-line">Difference unavailable.</span>
				{:else if field === 'runtime' && comparison!.state === 'not_comparable'}
					<strong>Runtime not comparable</strong>
					<span class="match__explanation-line">{comparison!.source?.trim() ? 'Source duration cannot be compared with this release.' : 'Source duration is unavailable.'}</span>
				{:else}
					<strong>{#if field === 'runtime' && mark === 'close'}Runtime close{:else}{evidenceFieldLabels[field]} differs{/if}</strong>
					{@render comparisonValues(comparison!.source?.trim(), comparison!.selected?.trim())}
				{/if}
			</span>
		</span>
	{:else}
		<span class="match__field-pair">
			<span class="match__field-value">{value}</span>
			{#if mark}
				<span class="match__field-mark" data-evidence-field={field} data-evidence-state={mark}>
					<svg viewBox="0 0 24 24" aria-hidden="true"><path d="m5 12 4 4L19 6" /></svg>
					<span class="sr-only">{evidenceFieldLabels[field]}: {comparisonLabels[mark]}. See Source details.</span>
				</span>
			{/if}
		</span>
	{/if}
{/snippet}

{#snippet sourceDetails(c: MatchCandidate)}
	<details class="match__fullpath" data-source-details>
		<summary>Source details</summary><p>{sourceBase(c)}</p><code>{c.srcPath}</code>
		<SourceEvidence report={c.evidence} current={selectedEvidence(c)} />
	</details>
{/snippet}

{#snippet provenance(id: string)}
	<a class="match__provenance" href={`https://audiobookdb.org/books/${id}`} target="_blank" rel="noopener noreferrer" aria-label="AudiobookDB catalog record (opens in a new tab)">AbDB<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M14 4h6v6m0-6L10 14M10 4H4v16h16v-6" /></svg></a>
{/snippet}

{#snippet identifierGroup(c: MatchCandidate)}
	{@const ids = selectedIdentifiers(c)}
	<dl class="match__identifiers" aria-label="Identifiers">
		<div><dt>ASIN</dt><dd>{#if ids.asin}<code>{ids.asin}</code>{:else}<span class="match__identifier-empty">None</span>{/if}</dd></div>
		<div><dt>ISBN</dt><dd>{#if ids.isbn}<code>{ids.isbn}</code>{:else}<span class="match__identifier-empty">None</span>{/if}</dd></div>
		<div><dt>AbDB book</dt><dd>{#if ids.bookId}<code>{ids.bookId}</code>{:else}<span class="match__identifier-empty">None</span>{/if}</dd></div>
		<div><dt>AbDB release</dt><dd>{#if ids.releaseId}<code>{ids.releaseId}</code>{:else}<span class="match__identifier-empty">None</span>{/if}</dd></div>
	</dl>
{/snippet}

{#snippet outputPreview(c: MatchCandidate)}
	<div class="match__output">
		<span class="match__output-label">Output preview</span>
		<div class="match__output-value">
		{#if !outputScheme && !settingsError}
			<a href="/settings">{settingsLoaded ? 'Set an output scheme' : 'Check output settings'}</a>
		{:else if !c.details.book}
			<span>Select a record</span>
		{:else if proposedRelativeName(c)}
			<code>{proposedRelativeName(c)}</code>
		{:else if !outputScheme}
			<!-- A settings failure stands in for the missing scheme: say
			     so truthfully (not "Resolving…", which implies a
			     pending name) — the Retry settings note below is
			     the recovery. -->
			<span>Output settings unavailable</span>
		{:else if c.bookId in previewErrors}
			<!-- A persistently FAILED preview: not "Resolving…"
			     (that implies a pending name) — say it failed. The
			     Retry note below re-dispatches. -->
			<span>Output name preview failed</span>
		{:else}
			<!-- Scheme set, record selected, name not settled: the
			     preview is queued, in flight, or retrying — all
			     pending, never an empty scheme. -->
			<span>Resolving…</span>
		{/if}
		</div>
		{#if settingsError}
			<!-- A /settings failure, shown WHATEVER the scheme value: a
			     stale failure can stand even after a newer success set
			     a nonempty scheme, and that must be visible (and
			     retryable) rather than hidden behind the scheme.
			     Retry re-fetches the settings WITHOUT reloading the
			     batch (the candidates are untouched). -->
			<span class="match__output-settings-error" role="note">
				Output settings unavailable; previews are paused.
				<button
					type="button"
					class="match__output-verify"
					disabled={saving || removingMany || settingsLoading}
					onclick={() => void loadSettings()}
				>
					Retry settings
				</button>
			</span>
		{/if}
		{#if c.details.book && c.bookId in previewErrors}
			<!-- A persistently FAILED preview: distinct from a pending
			     "Resolving…". Save stays disabled while it stands; Retry
			     clears the failure and re-dispatches the preview. -->
			<span class="match__output-unverified" role="note">
				Output name preview failed; retry.
				<button
					type="button"
					class="match__output-verify match__output-preview-retry"
					disabled={saving || removingMany}
					onclick={() => retryPreview(c.bookId)}
				>
					Retry
				</button>
			</span>
		{/if}
		{#if c.details.book && effectiveMetaErrors[c.bookId]}
			<!-- A failed saved-overrides GET: the row is out of the
			     cache (not catalog-only null), so its preview path
			     never settles and Save stays disabled. Retry
			     re-fetches the overrides; on success the preview
			     settles with the operator's manual overrides. -->
			<span class="match__output-unverified" role="note">
				Could not load saved overrides; retry.
				<button
					type="button"
					class="match__output-verify match__output-overrides-retry"
					disabled={saving || removingMany}
					onclick={() => retryEffectiveMeta(c.bookId)}
				>
					Retry
				</button>
			</span>
		{:else if c.details.book && !c.details.detailLoaded}
			<!-- A by-ASIN fallback hit (or a failed detail fetch) carries
			     no verified catalog metadata: the save is blocked until
			     the canonical detail is loaded, so the preview shows
			     the name that will actually be saved. Verify
			     re-fetches the canonical detail (and release). -->
			<span class="match__output-unverified" role="note">
				Catalog details unverified; verify before saving.
				<button
					type="button"
					class="match__output-verify"
					disabled={saving || removingMany}
					onclick={() => retryCandidate(c)}
				>
					Verify
				</button>
			</span>
		{/if}
		<details class="match__fullpath"><summary>Output path and naming details</summary><p>Preview only; the processor reports the final output path.</p><code>{fullOutputPath(c)}</code></details>
	</div>
{/snippet}

{#snippet sourceMore(c: MatchCandidate, batch: boolean)}
	<button type="button" class="match__more" id={batch ? `batch-remove-${c.bookId}` : 'focused-remove'} popovertarget={`source-more-${c.bookId}`} disabled={saving || removingMany || c.removing} aria-label={`More actions for ${sourceBase(c)}`}>More <svg viewBox="0 0 24 24" aria-hidden="true"><path d="m7 10 5 5 5-5" /></svg></button>
	<div class="match__more-popover" id={`source-more-${c.bookId}`} popover="auto" aria-label={`Actions for ${sourceBase(c)}`}>
		<button type="button" disabled={saving || removingMany} onclick={(e) => { e.currentTarget.closest<HTMLElement>('[popover]')?.hidePopover(); if (batch) void removeCandidateBatch(c); else void startFocusedRemoval(c); }}>Remove source…</button>
	</div>
{/snippet}

<div class="match" style="--head-h: {headHeight}px">
	<p class="sr-only" aria-live="polite">{removalNotice || announcements}</p>
	<div class="match__head" bind:this={headEl}>
		<div class="match__head-in">
			<div class="match__intro">
				<h1 class="match__title" id="match-title" tabindex="-1">Match metadata</h1>
				<p class="match__intro-note">Compare each source with its proposed record; check narrator and edition.</p>
			</div>
			{#if candidates.length > 0}
				<div class="match__head-actions">
					<div class="match__modes" role="group" aria-label="Review mode">
						<button
							type="button"
							class="match__mode"
							aria-pressed={mode === 'batch'}
							disabled={removingMany}
							onclick={() => setMode('batch')}
						>
							Batch review
						</button>
						<button
							type="button"
							class="match__mode"
							aria-pressed={mode === 'focused'}
							disabled={removingMany}
							onclick={() => setMode('focused')}
						>
							Focused review
						</button>
					</div>
					<div class="match__commit-row">
							<Button
								variant="secondary"
								class="match__remove"
								id="batch-remove-open"
								aria-haspopup="dialog"
								aria-label="Remove sources"
								disabled={saving || removingMany || removalInFlight}
								onclick={() => openRemoveDialog()}
							>
								Remove…
							</Button>
						<!-- svelte-ignore a11y_no_noninteractive_element_interactions, a11y_no_noninteractive_tabindex: a disabled control emits no pointer or focus events, so the tooltip hangs off its wrapper; while Save is blocked the wrapper is the keyboard stop that names the blocker, and it leaves the tab order once the control is usable -->
						<span
							class="match__explanation match__save-explanation"
							role={saveBlocked ? 'group' : undefined}
							aria-label={saveBlocked ? 'Save blocked' : undefined}
							aria-describedby={saveBlocked ? 'match-save-blocked' : undefined}
							tabindex={saveBlocked ? 0 : undefined}
							onmouseenter={showEvidenceExplanation}
							onmouseleave={hideEvidenceExplanation}
							onfocus={showEvidenceExplanation}
							onblur={hideEvidenceExplanation}
							onkeydown={dismissEvidenceExplanation}
						>
							<Button
								class="match__save"
								loading={saving}
								disabled={saveBlocked}
								onclick={() => void saveMatches()}
							>
								{#if saving}
									Saving…
								{:else}
									Save {includedReadyCount}<span class="sr-only">
										matches to the queue</span
									><span aria-hidden="true"> → Queue</span>
								{/if}
							</Button>
							{#if saveBlocked}
								<span id="match-save-blocked" class="match__explanation-popover" popover="auto" role="tooltip">
									<strong>Save blocked</strong>
									{#each saveBlockers as blocker}
										<span class="match__explanation-line">{blocker}</span>
									{/each}
								</span>
							{/if}
						</span>
					</div>
					<p class="match__commit-note">Save includes every checked match and opens the Queue.</p>
				</div>
			{:else if !initialLoadComplete}
				<div class="match__head-actions" aria-hidden="true">
					<Skeleton height="40px" width="13rem" />
					<Skeleton height="44px" width="11rem" />
				</div>
			{/if}
		</div>
	</div>

			{#if removeFailure}
				<div class="batch__alert">
					<Alert
						variant="error"
						onretry={() => openRemoveDialog(removeFailure?.ids ?? [])}
					>
						<p class="batch__alert-lead">
							{#if removeFailure.failed === removeFailure.attempted}
								No records were removed.
							{:else}
								{removeFailure.failed} of {removeFailure.attempted} records were not
								removed.
							{/if}
							They stay in the batch; remove them again to retry.
						</p>
						<p>{removeFailure.error.message}</p>
						<ErrorDetail
							raw={removeFailure.error.raw}
							needsSettings={removeFailure.error.needsSettings}
						/>
					</Alert>
				</div>
			{/if}

	{#if pageError}
		<div class="match__alert">
			<!-- The ASIN-verification and selection-changed failures set
				pageRetry (re-run the save, keeping manual selections); every
				other page error falls back to a full reload (loadPending).
				The stale-scope rejection hides Retry (a reload would discard
				unsaved selections and a re-save needs a re-review). -->
			<Alert variant="error" onretry={pageRetryHidden ? undefined : (pageRetry ?? loadPending)}>
				{pageError.message}
				<ErrorDetail raw={pageError.raw} needsSettings={pageError.needsSettings} />
			</Alert>
		</div>
	{/if}

	{#if !initialLoadComplete || dl.showSkeleton}
		{#if mode === 'batch'}
			<div class="batch" aria-busy="true" aria-label="Loading sources">
				<div class="batch__bar">
					<Skeleton height="1rem" width="9rem" />
				</div>
				{#each Array(6) as _}
					<div class="batch__row batch__row--skeleton">
						<div class="batch__skel-check">
							<Skeleton variant="rect" width="18px" height="18px" />
						</div>
						<div class="batch__skel-thumb">
							<Skeleton variant="rect" width="40px" height="40px" />
						</div>
						<div class="batch__skel-block batch__skel-names">
							<Skeleton height="0.8rem" width="10rem" />
							<Skeleton height="0.7rem" width="7rem" />
						</div>
						<div class="batch__skel-record">
							<Skeleton variant="rect" width="40px" height="40px" />
							<div class="batch__skel-block">
								<Skeleton height="0.8rem" width="9rem" />
								<Skeleton height="0.7rem" width="12rem" />
							</div>
						</div>
						<div class="batch__skel-action">
							<Skeleton height="2rem" width="5rem" />
						</div>
					</div>
				{/each}
			</div>
		{:else}
			<div class="match__grid" aria-busy="true" aria-label="Loading sources">
				<div class="match__index">
					<div class="match__index-head">
						<Skeleton height="1rem" width="6rem" />
						<Skeleton height="0.8rem" width="4rem" />
					</div>
					{#each Array(5) as _}
						<div class="match__src match__src--skeleton">
							<div class="match__skel-thumb">
								<Skeleton variant="rect" width="40px" height="40px" />
							</div>
							<div class="batch__skel-block">
								<Skeleton height="0.8rem" width="8rem" />
								<Skeleton height="0.7rem" width="5.5rem" />
							</div>
						</div>
					{/each}
				</div>
				<div class="match__inspector">
					<div class="match__source">
						<div class="batch__skel-block">
							<Skeleton height="1.25rem" width="12rem" />
							<Skeleton height="0.8rem" width="9rem" />
							<Skeleton height="0.8rem" width="7rem" />
						</div>
						<Skeleton height="2rem" width="8rem" />
					</div>
					<div class="match__record">
						<Skeleton variant="rect" width="128px" height="128px" />
						<div class="batch__skel-block">
							<Skeleton height="1.5rem" width="16rem" />
							<Skeleton height="0.9rem" width="11rem" />
							<Skeleton height="0.9rem" width="14rem" />
							<Skeleton height="0.8rem" width="18rem" />
						</div>
					</div>
				</div>
			</div>
		{/if}
	{:else if candidates.length === 0}
		<EmptyState
			title="Nothing to match"
			description="Import source directories first, then come back here to choose metadata."
			actionLabel="Import books"
			actionHref="/import"
		/>
	{:else if mode === 'batch'}
		<!-- ── Batch review — every source, one approval ──────── -->
		<section class="batch" aria-label="Batch review" aria-busy={removingMany}>
			<div class="batch__bar">
				<div class="batch__bar-left">
					<label class="batch__all">
						<input
							type="checkbox"
							checked={allReadyIncluded}
							use:setIndeterminate={someIncluded && !allReadyIncluded}
							disabled={readyCandidates.length === 0 || removingMany || saving}
							onchange={toggleAllReady}
						/>
						<span>Select all ready</span>
					</label>
					<span class="batch__count">
						{readyCandidates.length} ready · {includedReadyCount} of {candidates.length}
						{candidates.length === 1 ? 'book' : 'books'} included
					</span>
					<div class="batch__bar-actions">
						<!-- These controls render UNCONDITIONALLY (disabled when
						     there is nothing to act on) so the bar's width and
						     height never change as lookups settle — the
						     conditional mount/unmount was the flashing. -->
						<label class="batch__exceptions">
							<input type="checkbox" bind:checked={exceptionsOnly} disabled={attentionRows.length === 0 && !exceptionsOnly} />
							<span>Exceptions only</span>
						</label>
						<!-- Bulk retry (issue #599): one click re-runs every failed
						     and no-match row through the queue, without firing all
						     lookups at once. -->
						<button
							type="button"
							class="batch__retry-all"
							disabled={retryableRows.length === 0 || removingMany || saving}
							onclick={retryAllLookups}
						>
							Re-run lookups{retryableRows.length > 0 ? ` for ${retryableRows.length === 1 ? '1 row' : `${retryableRows.length} rows`}` : ''}
						</button>
					</div>
				</div>
				{#if progressCounts.inProgress > 0 || progressCounts.failed > 0}
					<!-- One stable status line, never a pile of segments: a
					     spinner while lookups are actually in flight (loading
					     or waiting for a queue slot) plus ONE total count,
					     and the failure count only as a quiet tail. The old
					     "N loading · M pending · K failed" line re-composed
					     on every count change — that was the flashing text.
					     inProgress counts real queued work, not settled rows
					     awaiting operator action, so the line never spins
					     forever after the queue goes idle. -->
					<p class="batch__progress" role="status">
						{#if progressCounts.inProgress > 0}
							<Spinner size="0.85rem" />
						{/if}
						{progressCounts.inProgress}
						{progressCounts.inProgress === 1 ? 'lookup' : 'lookups'} in progress
						{#if progressCounts.failed > 0}
							<span class="batch__progress-failed">· {progressCounts.failed} failed</span>
						{/if}
					</p>
				{/if}
			</div>


			<ul class="batch__list">
				{#each visibleCandidates as c (c.bookId)}
					{@const ready = isReady(c)}
					{@const selected = c.details.book}
					{@const rowKind = statusKind(c)}
					{@const edition = editionLine(c)}
					<li
						class="batch__row"
						class:batch__row--excluded={ready && !c.included}
						class:batch__row--pending={rowKind === 'loading'}
						aria-busy={removingNow === c.bookId}
					>
						<div class="batch__source">
							{#if c.coverUrl}<img class="batch__thumb" src={bookCoverUrl(c.coverUrl, 'small')} alt="" loading="lazy" decoding="async" />{/if}
							<div class="batch__source-copy">
								<h2 class="batch__section-title">Source</h2>
								<span class="batch__source-name">{sourceBase(c)}</span>
								{@render sourceDetails(c)}
							</div>
						</div>
						<div class="batch__proposed">
							<div class="match__proposal-head"><h2 class="batch__section-title"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M5 12h14m-5-5 5 5-5 5" /></svg> Proposed match</h2>{#if selected}{@render proposalStatus(c)}{/if}</div>
							{#if selected}
								{@const catalogCover = selectedCover(c)}
								<div class="batch__record">
									<span class="batch__record-art" aria-hidden="true">{#if catalogCover}<img src={catalogCover} alt="" loading="lazy" decoding="async" />{/if}</span>
									<div class="batch__record-body">
										<h3 class="batch__record-title">{@render fieldEvidence(c, 'title', selectedTitle(c))}</h3>
										{#if selected.title && selected.title !== selectedTitle(c)}<p class="batch__book-title">{selected.title}</p>{/if}
										<p class="batch__author">{@render fieldEvidence(c, 'author', selectedAuthors(c))}</p>
										<p class="batch__evidence batch__evidence--primary"><span class="batch__evidence-label">Narrator</span> <strong>{@render fieldEvidence(c, 'narrator', selectedNarrators(c) || 'Unavailable')}</strong> · <span class="batch__evidence-label">Runtime</span> <strong class="batch__runtime-value">{@render fieldEvidence(c, 'runtime', runtimeLabel(releaseRuntimeMs(c.details.release)) || 'Unavailable')}</strong></p>
										<p class="batch__evidence batch__evidence--release"><span class="batch__evidence-label">Released</span> {@render fieldEvidence(c, 'date', dateLabel(c.details.release?.releaseDate) || 'Unavailable')}</p>
										<p class="batch__evidence"><span class="batch__evidence-label">Publisher</span> {@render fieldEvidence(c, 'publisher', publisherName(c.details.release) || 'Unavailable')} · <span class="batch__evidence-label">Language</span> {@render fieldEvidence(c, 'language', c.details.release?.language?.name || 'Unavailable')}</p>
										{#if edition}<p class="batch__edition">{edition}</p>{/if}
										<div class="batch__state">{@render provenance(selected.id)}</div>
									</div>
								</div>
							{:else}
								{#if rowKind !== 'error' || c.cooldown}{@render matchStatus(rowKind, statusText(c))}{/if}
								{#if rowKind === 'none' || rowKind === 'low'}<MissingReleaseNudge variant="inline" context="batch" evidence={c.sourceAsin} />{/if}
							{/if}
							{#if c.error && !c.cooldown && !c.retryPending}<div class="batch__error" role="alert"><div class="batch__error-stack"><Button variant="secondary" class="batch__retry" disabled={saving || removingMany} onclick={() => retryCandidate(c)} aria-label="Retry {sourceBase(c)}"><svg class="batch__retry-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M21 12a9 9 0 1 1-2.64-6.36M21 3v6h-6" /></svg>Retry</Button><p>{errorLine(c)}{#if c.error.settingsUrl}<a class="batch__error-settings" href={c.error.settingsUrl}>Settings</a>{/if}</p>{#if errorStage(c)}<p class="batch__error-stage">{errorStage(c)}</p>{/if}</div><ErrorDetail raw={c.error.raw} needsSettings={c.error.needsSettings} /></div>{/if}
							{#if rowKind === 'none' || rowKind === 'low'}<div class="batch__nomatch"><span class="batch__nomatch-note">{#if rowKind === 'none'}No records found by auto match. Tried {attemptTrailText(c, c.attempts ?? [])}. Open Review to search the catalog, or add the record to AudiobookDB.{:else}Title search returned {c.searchResults.length} record{c.searchResults.length === 1 ? '' : 's'} ({attemptTrailText(c, c.attempts ?? [])}), but none was close enough to select automatically. Open Review to choose one.{/if}</span></div>{/if}
							{#if c.releaseError}<div class="batch__error" role="alert"><p>{c.releaseError.message}</p><button type="button" class="match__text-action" disabled={saving || removingMany || c.releaseLoading} onclick={() => chooseRelease(c, c.selectedReleaseId)}>Retry edition</button><ErrorDetail raw={c.releaseError.raw} needsSettings={c.releaseError.needsSettings} /></div>{/if}
							{#if c.pickNotice}<p class="batch__note" role="status">{c.pickNotice}</p>{/if}
							{@render outputPreview(c)}
						</div>
						<div class="batch__footer">
							<label class="batch__check"><input type="checkbox" checked={c.included} disabled={c.removing || removingMany || saving} onchange={(e) => setIncluded(c, e.currentTarget.checked)} aria-label="Include {sourceBase(c)} in this save" /><span>Include in save</span></label>
							<div class="batch__actions"><button type="button" class="match__text-action" aria-label="Review {sourceBase(c)}" disabled={saving || removingMany} onclick={() => openFocused(c.bookId)}>Review</button>{@render sourceMore(c, true)}</div>
						</div>

						{#if c.removing}
							<div
								class="batch__removal"
								data-book-id={c.bookId}
								role="alert"
								aria-busy={c.removingConfirming}
							>
								<span id={`batch-removal-${c.bookId}`} tabindex="-1">
									{removeConfirmCopy(c)}
								</span>
								<span class="batch__removal-actions">
									<Button
										variant="danger"
										data-yes
										aria-describedby={`batch-removal-${c.bookId}`}
										loading={c.removingConfirming}
										onclick={() => confirmRemoveCandidate(c)}
									>
										{c.removingConfirming ? 'Removing…' : 'Yes, remove'}
									</Button>
									<Button
										variant="ghost"
										aria-describedby={`batch-removal-${c.bookId}`}
										disabled={c.removingConfirming}
										onclick={() => cancelBatchRemove(c)}
									>
										Cancel
									</Button>
								</span>
							</div>
						{/if}
					</li>
				{/each}
			</ul>

			</section>
	{:else}
		<!-- ── Focused review — index + inspector ─────────────── -->
		<div class="match__grid">
			<aside class="match__index" aria-label="Sources in this batch">
				<div class="match__index-head">
					<h2>Sources</h2>
					<span>
						{candidates.length}
						{candidates.length === 1 ? 'book' : 'books'}
					</span>
				</div>
				<div class="match__index-list">
					{#each candidates as candidate (candidate.bookId)}
						{@const kind = statusKind(candidate)}
						<button
							type="button"
							class="match__src"
							class:match__src--active={candidate.bookId === activeId}
							aria-current={candidate.bookId === activeId ? 'true' : undefined}
							onclick={() => setActive(candidate.bookId, true)}
						>
							{#if candidate.coverUrl}
								<img
									class="match__thumb"
									src={bookCoverUrl(candidate.coverUrl, 'small')}
									alt=""
									loading="lazy"
									decoding="async"
								/>
							{:else}
								<span class="match__thumb match__thumb--empty" aria-hidden="true"></span>
							{/if}
							<span class="match__src-body min-w-0">
								<strong>{stripExtension(candidate.title)}</strong>
								<span class="match__src-status" data-kind={kind}>
									{#if kind === 'loading'}
										<span class="match__dot match__dot--pulse" aria-hidden="true"></span>
									{:else}
										<span
											class="match__dot"
											class:match__dot--amber={kind === 'low' || kind === 'choose'}
											class:match__dot--red={kind === 'error'}
											class:match__dot--bare={kind === 'none' || kind === 'excluded'}
											aria-hidden="true"
										></span>
									{/if}
									{statusText(candidate)}
								</span>
							</span>
						</button>
					{/each}
				</div>
			</aside>

			{#if active}
				{@const c = active}
				<section
					class="match__inspector"
					aria-label="Selected source and catalog record"
					tabindex="-1"
					bind:this={inspectorEl}
				>
					<nav class="match__position match__source-nav" aria-label="Source navigation">
							<button
								type="button"
								class="match__nav"
								disabled={activeIndex <= 0}
								aria-label="Previous source"
								onclick={() => setActive(candidates[activeIndex - 1].bookId)}
							>
								<span class="sr-only">Previous</span><svg class="match__icon" viewBox="0 0 24 24" aria-hidden="true"><path d="m14 6-6 6 6 6" /></svg>
							</button>							<span class="match__count">{activeIndex + 1} of {candidates.length}</span>
							<button
								type="button"
								class="match__nav"
								disabled={activeIndex >= candidates.length - 1}
								aria-label="Next source"
								onclick={() => setActive(candidates[activeIndex + 1].bookId)}
							>
								<svg class="match__icon" viewBox="0 0 24 24" aria-hidden="true">
									<path d="m10 6 6 6-6 6" />
								</svg>
							</button>
					</nav>
					<!-- Source identity — local cover, deliberately distinct from catalog art -->
					<div class="match__source">
						<div class="match__source-id">
							<figure class="match__source-art">
								{#if c.coverUrl}
									<img
										class="match__source-cover"
										src={bookCoverUrl(c.coverUrl, 'small')}
										alt=""
										decoding="async"
									/>
								{:else}
									<span
										class="match__source-cover match__source-cover--empty"
										aria-hidden="true"
									></span>
								{/if}
								<figcaption>Source cover</figcaption>
							</figure>
							<div class="match__source-copy">
								<h2 class="match__comparison-label">Source</h2>
								<p class="match__source-name">{sourceBase(c)}</p>
								<a
									class="match__source-edit"
									href={`/books/${c.bookId}#manual-metadata`}
									target="_blank"
									rel="noopener"
								>
									Edit metadata<span class="sr-only"> (opens in a new tab)</span>
								</a>
								{@render sourceDetails(c)}
							</div>
						</div>

					</div>



					<div class="match__chosen">
						<div class="match__sechead"><h2><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M5 12h14m-5-5 5 5-5 5" /></svg> Proposed match</h2>{@render proposalStatus(c)}</div>
						{#if c.loading && !c.details.book && !c.error && !c.cooldown}
							<div class="match__record match__record--loading">
								<Skeleton variant="rect" width="110px" height="110px" />
								<div class="batch__skel-block">
									<Skeleton height="1.6rem" width="13rem" />
									<Skeleton height="0.9rem" width="9rem" />
									<Skeleton height="0.9rem" width="11rem" />
								</div>
							</div>
						{:else if !c.details.book && !c.loading && (c.retryPending || (!c.error && !c.attempts?.length))}
							<!-- A queued first-run row or a manual retry awaiting
							     a queue slot: the lookup has not settled, so the
							     settled no-match copy and its add-record offer
							     must not render. Name the wait; the heading's
							     "Waiting for automatic match" is the honest
							     state. -->
							<div class="match__nomatch">
								<p class="match__nomatch-msg">Waiting for automatic match.</p>
							</div>
						{:else if c.error && !c.cooldown && !c.retryPending}
							<!-- Per-source failure — the same hierarchy as the
							     batch view: Retry leads, one cleaned cause, the
							     stage that broke stays quiet, raw detail stays
							     disclosed. One failure reads the same way in
							     both modes. While a 429 cooldown has an armed
							     automatic retry, or a manual retry waits for a
							     queue slot, proposalStatus names the wait and
							     this block stays hidden (no flash, no stale
							     Retry control next to the wait). -->
							{@const cleaned = c.error}
							<div class="match__failed" role="alert">
								<div class="batch__error-stack">
									<Button variant="secondary" class="batch__retry" disabled={saving || removingMany} onclick={() => retryCandidate(c)} aria-label="Retry {sourceBase(c)}">
										<svg class="batch__retry-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M21 12a9 9 0 1 1-2.64-6.36M21 3v6h-6" /></svg>Retry
									</Button>
									<p class="match__failed-msg">{errorLine(c)}{#if cleaned.settingsUrl}<a class="batch__error-settings" href={cleaned.settingsUrl}>Settings</a>{/if}</p>
									{#if errorStage(c)}<p class="batch__error-stage">{errorStage(c)}</p>{/if}
								</div>
								<ErrorDetail raw={cleaned.raw} needsSettings={cleaned.needsSettings} class="mt-3" />
							</div>
						{:else if c.cooldown}
							<!-- A 429 cooldown with an armed automatic retry:
							     the row is NOT terminally failed and has not
							     settled, so the settled no-match copy and its
							     add-record offer must not render. The header
							     (proposalStatus) already names the wait; the
							     body stays quiet. -->
							<div class="match__nomatch">
								<p class="match__nomatch-msg">Waiting for the automatic retry.</p>
							</div>
						{:else if c.details.book}
							<!-- Selected record, in full -->
							{@const book = c.details.book}
							{@const release = c.details.release}
							{@const description = plainText(book.description)}
							{@const catalogCover = selectedCover(c)}

							<div class="match__record">
								<figure class="match__art">
									{#if catalogCover}
										<img
											class="match__cover"
											src={catalogCover}
											alt="Catalog cover for {selectedTitle(c)}"
											loading="lazy"
											decoding="async"
										/>
									{:else}
										<div class="match__cover match__cover--empty" aria-hidden="true">
											No catalog cover
										</div>
									{/if}
									<figcaption>Catalog cover</figcaption>
								</figure>
								<div class="match__record-copy min-w-0">
									<h3>
										{@render fieldEvidence(c, 'title', selectedTitle(c))}
										{@render provenance(book.id)}
									</h3>
									{#if book.title && book.title !== selectedTitle(c)}
										<p class="match__book-title">{book.title}</p>
									{/if}
									{#if selectedSubtitle(c)}
										<p class="match__subtitle">{selectedSubtitle(c)}</p>
									{/if}
									{#if book.disambiguation && book.disambiguation !== selectedSubtitle(c)}
										<p class="match__disambig">{book.disambiguation}</p>
									{/if}
									<p class="match__author">{@render fieldEvidence(c, 'author', selectedAuthors(c))}</p>
									{@render identifierGroup(c)}
									<dl class="match__meta">
										<div class="match__meta-primary"><dt>Narrator</dt><dd>{@render fieldEvidence(c, 'narrator', selectedNarrators(c) || 'Unavailable')}</dd></div>
										<div class="match__meta-primary"><dt>Runtime</dt><dd>{@render fieldEvidence(c, 'runtime', runtimeLabel(releaseRuntimeMs(release)) || 'Unavailable')}</dd></div>
										<div class="match__meta-release"><dt>Released</dt><dd>{@render fieldEvidence(c, 'date', dateLabel(release?.releaseDate) || 'Unavailable')}</dd></div>
										<div><dt>Publisher</dt><dd>{@render fieldEvidence(c, 'publisher', publisherName(release) || 'Unavailable')}</dd></div>
										<div><dt>Language</dt><dd>{@render fieldEvidence(c, 'language', release?.language?.name || 'Unavailable')}</dd></div>
									</dl>
									{#if description}
										<div class="match__description">
											<p
												use:measureDescriptionOverflow={{
													candidate: c,
													description,
													open: c.descriptionOpen
												}}
												class="match__desc-text"
												class:match__desc-text--open={c.descriptionOpen}
											>
												{description}
											</p>
											{#if c.descriptionOverflow || c.descriptionOpen}
												<button
													type="button"
													class="match__desc-toggle"
													onclick={() => (c.descriptionOpen = !c.descriptionOpen)}
												>
													{c.descriptionOpen ? 'Show less' : 'Show full description'}
												</button>
											{/if}
										</div>
									{/if}
								</div>
							</div>


						{:else}
							<!-- No confident match -->
							<div class="match__nomatch">
								<p class="match__nomatch-msg">
									{#if c.searchResults.length === 0}
										No records found by auto match. Tried {attemptTrailText(c, c.attempts ?? [])}. Search the catalog below, or add it to AudiobookDB.
									{:else}
										Title search returned {c.searchResults.length} record{c.searchResults.length === 1 ? '' : 's'} ({attemptTrailText(c, c.attempts ?? [])}), but none was close enough to select automatically. Choose one below.
									{/if}
								</p>
								<!-- The zero-result search repeat below is the closer
								     affordance to the search box; the gate drops the
								     block while that repeat is on screen. -->
								{#if showBlockNudge({ loading: c.loading, error: !!c.error, searching, searchError: !!searchError, searched, resultCount: searchResults.length })}
									<MissingReleaseNudge variant="block" evidence={c.sourceAsin} />
								{/if}
							</div>
						{/if}

						{#if c.pickNotice}<p class="match__edition-note" role="status">{c.pickNotice}</p>{/if}
						{@render outputPreview(c)}
						<div class="match__editor-head"><div class="match__editor-actions">							<label
								class="match__include"
								class:match__include--disabled={c.removing}
							>
								<input
									type="checkbox"
									checked={c.included}
									disabled={c.removing || saving || removingMany}
									onchange={(e) => setIncluded(c, e.currentTarget.checked)}
									aria-label="Include {sourceBase(c)} in this save"
								/>
								<span>Include in save</span>
							</label>
							<label class="match__include">
								<input
									type="checkbox"
									checked={c.upstreamOverride ?? upstreamDefault}
									disabled={c.removing || saving || removingMany}
									onchange={(e) => {
										const checked = e.currentTarget.checked;
										// A direct choice stores an explicit
										// boolean even when it matches the
										// current global default, so the book
										// keeps its preference through a later
										// global change. null is reserved for
										// the reset below.
										c.upstreamOverride = checked;
										c.overrideDirty = true;
										// The override is an operator choice:
										// record it (merge keeps inclusion) so it
										// survives navigation.
										setChoices(c.bookId, { included: c.included, upstreamOverride: c.upstreamOverride, overrideDirty: true });
									}}
								/>
								<span>Match upstream metadata for this book</span>
							</label>
							{#if c.upstreamOverride !== null}
								<button
									type="button"
									class="match__text-action"
									onclick={() => {
										c.upstreamOverride = null;
										c.overrideDirty = true;
										// The reset is an operator choice:
										// record it (merge keeps inclusion) so
										// it survives navigation.
										setChoices(c.bookId, { included: c.included, upstreamOverride: c.upstreamOverride, overrideDirty: true });
									}}
								>
									Use the global setting
								</button>
							{/if}
							{@render sourceMore(c, false)}</div></div>
					{#if c.removing}
						<!-- Explicit removal confirmation -->
						<div class="match__removal" role="alert" aria-busy={c.removingConfirming} id={`focused-removal-${c.bookId}`} tabindex="-1">
							{removeConfirmCopy(c)}
							<span class="match__removal-actions">
								<Button
									variant="danger"
									loading={c.removingConfirming}
									onclick={() => confirmRemoveCandidate(c)}
								>
									{c.removingConfirming ? 'Removing…' : 'Yes, remove'}
								</Button>
								<Button
									variant="ghost"
									disabled={c.removingConfirming}
									onclick={() => cancelRemoveCandidate(c)}
								>
									Cancel
								</Button>
							</span>
						</div>
					{/if}
						{#key c.bookId}
						<details
							class="match__change"
							open={!c.details.book || !!c.error || !!c.releaseError || changePanelBookId === c.bookId}
							ontoggle={(e) => {
								if (active?.bookId !== c.bookId) return;
								changePanelBookId = e.currentTarget.open ? c.bookId : null;
								if (!e.currentTarget.open) closePicker();
							}}
						>
							<summary>Change catalog match or edition</summary>
							{#if c.releaseError}
								<div class="match__edition-error" role="alert">
									<span>Edition failed to load: {c.releaseError.message}</span>
									<button type="button" class="match__search-retry" disabled={c.releaseLoading || saving || removingMany} onclick={() => chooseRelease(c, c.selectedReleaseId)}>Retry edition</button>
									<ErrorDetail raw={c.releaseError.raw} needsSettings={c.releaseError.needsSettings} />
								</div>
							{/if}
						{#if c.details.book}
							{@const book = c.details.book}
							{#if (book.releases?.length ?? 0) > 1}
								<div class="match__edition">
									<label for={`match-edition-${c.bookId}`}>Edition / release</label>
									<select
										id={`match-edition-${c.bookId}`}
										value={c.selectedReleaseId ?? ''}
										disabled={c.releaseLoading || saving || removingMany}
										onchange={(e) => chooseRelease(c, e.currentTarget.value || null)}
									>
										{#if !c.selectedReleaseId}
											<option value="">Choose an edition</option>
										{/if}
										{#each rankedEditions(c, book) as option (option.id)}
											<option value={option.id}>{editionOptionLabel(option, book.title)}</option>
										{/each}
									</select>
									<p class="match__edition-note">
										{book.releases.length} releases · edition details load for this
										book only
									</p>
									{#if c.releaseLoading}
										<span class="match__edition-state" role="status">
											Loading edition details…
										</span>
									{/if}

								</div>
							{/if}
						{/if}
							{#if c.searchResults.length > 0}
								<div class="match-picker__field">
									<label for={`match-picker-trigger-${c.bookId}`}>Catalog book</label>
									<button
										type="button"
										role="combobox"
										id={`match-picker-trigger-${c.bookId}`}
										class="match-picker__trigger"
										class:match-picker__trigger--placeholder={!c.selectedBookId}
										disabled={c.loading}
										aria-expanded={pickerCandidateId === c.bookId}
										aria-haspopup="listbox"
										aria-controls={pickerCandidateId === c.bookId
											? `match-list-${c.bookId}`
											: undefined}
										aria-activedescendant={pickerCandidateId === c.bookId && pickerIndex >= 0
											? `match-opt-${c.bookId}-${pickerIndex}`
											: undefined}
										aria-label="Select catalog record for {stripExtension(c.title)}"
										onclick={() => togglePicker(c)}
										onkeydown={(e) => pickerKeydown(e, c)}
									>
										<span class="truncate" title={pickedTitle(c)}>
											{c.selectedBookId ? pickedTitle(c) || '—' : 'No match selected'}
										</span>
										<svg class="match__icon" viewBox="0 0 24 24" aria-hidden="true">
											<path d="m6 9 6 6 6-6" />
										</svg>
									</button>

									{#if pickerCandidateId === c.bookId}
										<!-- In-flow listbox: no absolute positioning, no clipping -->
										<ul
											class="match-picker"
											id="match-list-{c.bookId}"
											role="listbox"
											aria-label="Catalog records for {stripExtension(c.title)}"
										>
											{#each c.searchResults as result, i (result.id)}
												{@const meta = optionMeta(c, result)}
												{@const rCover = pickCover(result.images) || hitCoverUrl(result.image, 'small')}
												{@const rYear = yearOf(result.originallyPublishedAt)}
												<li role="presentation">
													<button
														type="button"
														role="option"
														tabindex="-1"
														aria-selected={meta.selected}
														id="match-opt-{c.bookId}-{i}"
														class="match-picker__row"
														class:match-picker__row--active={i === pickerIndex}
														class:match-picker__row--selected={meta.selected}
														onclick={() => pickResult(c, result, bookPickReleaseId(c, result.id, meta.releaseId))}
														onmousemove={() => movePickerIndex(i)}
													>
														{#if rCover}
															<img
																src={rCover}
																alt=""
																loading="lazy"
																class="match-picker__cover"
															/>
														{:else}
															<div
																class="match-picker__cover match-picker__cover--empty"
																aria-hidden="true"
															>
																—
															</div>
														{/if}
														<span class="match-picker__body">
															<span class="match-picker__row-title">
																{result.title}
																{#if meta.selected}
																	<span class="match-picker__mark">selected</span>
																{/if}
															</span>
															<span class="match-picker__row-sub" class:match-picker__row-edition--wrap={meta.editionCount > 1}>
																{meta.authors || 'Unknown author'}
																{#if meta.editionCount > 1}
																	· {meta.editionCount} editions{#if !meta.releaseId} · Choose edition{/if}
																{:else if meta.state === 'loading'}
																	· loading details…
																{:else if meta.state === 'error'}
																	· details unavailable
																{:else if meta.narrators}
																	· {meta.narrators}
																{:else}
																	· no narrator listed
																{/if}
																{#if meta.editionCount < 2 && meta.state === 'ready'}
																	{#if meta.runtime}
																		· {meta.runtime}
																	{:else}
																		· runtime unknown
																	{/if}
																{/if}
															</span>
															{#if meta.edition}
																<span class="match-picker__row-edition" class:match-picker__row-edition--wrap={meta.editionCount > 1}>
																	{meta.edition}
																</span>
															{/if}
														</span>
														{#if rYear}
															<span class="match-picker__year">{rYear}</span>
														{/if}
													</button>
												</li>
											{/each}
										</ul>
									{/if}
								</div>
							{/if}

							<!-- Inline catalog search -->
							<div class="match__search">
								<label for="catalog-search">Search catalog</label>
								<div class="match__search-wrap">
									<svg class="match__search-icon" viewBox="0 0 24 24" aria-hidden="true">
										<circle cx="10.5" cy="10.5" r="6.5" />
										<path d="m16 16 4 4" />
									</svg>
									<!-- bind:value, not value + oninput: the details' reactive
									     open assignment is compiled into the same template
									     effect as this input, so a value prop would re-assert
									     open on every keystroke and collapse the panel. -->
									<input
										id="catalog-search"
										type="text"
										bind:value={searchQuery}
										onblur={(e) => (searchFormQuery = e.currentTarget.value)}
										onkeydown={(e) => {
											if (e.key === 'Enter') {
												searchFormQuery = e.currentTarget.value;
												runSearch();
											}
										}}
										aria-label="Search catalog"
									/>
								</div>
								<Button variant="secondary" loading={searching} onclick={runSearch}>
									Search
								</Button>
							</div>
							{#if searching}
								<span class="sr-only" aria-live="polite">Searching catalog…</span>
							{/if}

							{#if searching}
								<div class="match__search-skeleton">
									{#each Array(3) as _}
										<Skeleton height="2.75rem" />
									{/each}
								</div>
							{:else if searched && !searchError && searchResults.length > 0}
								<p class="match__search-state">
									{searchResults.length}
									{searchResults.length === 1 ? 'result' : 'results'} for “{searchedQuery}”
								</p>
								<ul class="match__hits">
									{#each searchResults as result (result.id)}
										{@const meta = optionMeta(c, result)}
										{@const hasSiblings = meta.editionCount > 1}
										{@const chooseEdition = hasSiblings && !meta.releaseId && !(meta.selected && c.selectedReleaseId)}
										{@const expanded = expandedSearchBookId === result.id}
										{@const rCover = pickCover(result.images) || hitCoverUrl(result.image, 'small')}
										{@const rYear = hasSiblings ? '' : yearOf(result.originallyPublishedAt)}
										<li>
											<button
												type="button"
												class="match__hit"
												class:match__hit--selected={meta.selected && !chooseEdition}
												aria-expanded={chooseEdition ? expanded : undefined}
												aria-controls={chooseEdition && expanded ? `search-editions-${result.id}` : undefined}
												disabled={saving || removingMany}
												onclick={() => chooseEdition ? toggleSearchEditions(result.id) : pickSearchResult(result, bookPickReleaseId(c, result.id, meta.releaseId))}
											>
												{#if rCover}
													<img
														src={rCover}
														alt=""
														loading="lazy"
														class="match-picker__cover"
													/>
												{:else}
													<div
														class="match-picker__cover match-picker__cover--empty"
														aria-hidden="true"
													>
														—
													</div>
												{/if}
												<span class="match-picker__body">
													<span class="match-picker__row-title">
														{result.title}
														{#if meta.selected}
															<span class="match-picker__mark">selected</span>
														{/if}
													</span>
													<span class="match-picker__row-sub">
														{meta.authors || 'Unknown author'}
														{#if meta.state === 'loading'}
															· loading details…
														{:else if meta.state === 'error'}
															· details unavailable
														{:else if meta.narrators}
															· {meta.narrators}
														{:else}
															· no narrator listed
														{/if}
														{#if meta.editionCount < 2 && meta.state === 'ready'}
															{#if meta.runtime}
																· {meta.runtime}
															{:else}
																· runtime unknown
															{/if}
														{/if}
													</span>
													{#if meta.edition}
														<span class="match-picker__row-edition" class:match-picker__row-edition--wrap={meta.editionCount > 1}>{meta.edition}</span>
													{/if}
												</span>
												{#if rYear}
													<span class="match-picker__year">{rYear}</span>
												{/if}
												<span class="match__hit-btn">{chooseEdition ? 'Choose edition' : 'Select'}</span>
											</button>
											{#if hasSiblings && !chooseEdition}
												<button
													type="button"
													class="match__text-action match__hit-edition-toggle"
aria-expanded={expanded}
														aria-controls={expanded ? `search-editions-${result.id}` : undefined}
														aria-label="{expanded ? 'Hide' : 'Show'} {meta.editionCount} editions of {result.title}"
														onclick={() => toggleSearchEditions(result.id)}
												>
													{expanded ? 'Hide' : 'Show'} {meta.editionCount} editions
												</button>
											{/if}
											{#if hasSiblings && expanded}
												<ul id="search-editions-{result.id}" class="match__hit-editions" aria-label="Editions of {result.title}">
													{#each meta.editions as option (option.id)}
														{@const editionSelected = c.selectedBookId === result.id && c.selectedReleaseId === option.id}
														<li>
															<button
																type="button"
																class="match__hit match__hit-edition"
																class:match__hit--selected={editionSelected}
																disabled={saving || removingMany}
																onclick={() => pickSearchResult(result, option.id)}
															>
																{editionOptionLabel(option, meta.book.title)}
																{#if editionSelected}<span class="match-picker__mark">selected</span>{/if}
															</button>
														</li>
													{/each}
												</ul>
											{/if}
										</li>
									{/each}
								</ul>
								{#if searchResults.some((result) => hydration[result.id]?.error)}
									<div class="match__hydration">
										Some option details could not be loaded. Selecting a record still
										fetches it directly.
										{#each searchResults as result (result.id)}
											{#if hydration[result.id]?.error}
												<button
													type="button"
													class="match__search-retry"
													onclick={() => retryHydration(result.id)}
												>
													Retry {result.title}
												</button>
											{/if}
										{/each}
									</div>
								{/if}
							{:else if searched && searchError}
								<!-- Search failed — distinguish from zero results -->
								{@const cleaned = searchError}
								<div class="match__search-error" role="alert">
									<p class="match__failed-title">Search failed</p>
									<p class="match__failed-msg">{cleaned.message}</p>
									<ErrorDetail raw={cleaned.raw} needsSettings={cleaned.needsSettings} />
									<button type="button" class="match__search-retry" onclick={runSearch}>
										Retry
									</button>
								</div>
							{:else if searched && searchResults.length === 0}
								<p class="match__search-state">
									No matches found for “{searchedQuery}”. Try different keywords.
								</p>
								<!-- Same settled-lookup gate as the block; the selected-record footer is separate. -->
								{#if !c.details.book && showPanelNudge({ loading: c.loading, error: !!c.error, searching, searchError: !!searchError })}
									<MissingReleaseNudge variant="inline" context="search" evidence={c.sourceAsin} />
								{/if}
							{/if}
							{#if showEditorNudge({ selected: !!c.details.book, loading: c.loading, error: !!c.error, releaseLoading: c.releaseLoading, releaseError: !!c.releaseError })}
								<MissingReleaseNudge variant="inline" context="editor" evidence={c.sourceAsin} />
							{/if}
						</details>
						{/key}
					</div>
				</section>
			{:else}
				<div class="match__inspector">
					<p class="match__inspector-empty">
						Select a source to inspect its catalog record.
					</p>
				</div>
			{/if}
		</div>
	{/if}

	<Modal
		bind:open={removeDialogOpen}
		title="Remove sources"
		closeDisabled={removingMany}
		beforeClose={() => {
			if (removingMany) return false;
			cancelRemoveDialog();
			return true;
		}}
	>
		<p class="batch-dialog__lead">
			Check the sources to remove. Their book records are deleted from Bragi Books; files on
			disk are not touched.
		</p>
		<div class="batch-dialog__pick-head">
			<label class="batch__all">
				<input
					type="checkbox"
					checked={allRemovePicked}
					use:setIndeterminate={someRemovePicked && !allRemovePicked}
					disabled={removingMany || candidates.length === 0}
					onchange={toggleAllRemovePicks}
				/>
				<span>Select all sources</span>
			</label>
			<span class="batch-dialog__pick-count" aria-live="polite">
				{removeCount} of {candidates.length} selected
			</span>
		</div>
		<ul class="batch-dialog__list">
			{#each candidates as target (target.bookId)}
				{@const ambiguousSource = sourceNameIsAmbiguous(target)}
				<li
					class="batch-dialog__item"
					class:batch-dialog__item--picked={removePick.has(target.bookId)}
				>
					<label class="batch-dialog__pick">
						<input
							id={`remove-pick-${target.bookId}`}
							type="checkbox"
							checked={removePick.has(target.bookId)}
							disabled={removingMany}
							onchange={() => toggleRemovePick(target)}
							aria-label={`Remove ${sourceIdentity(target)}`}
						/>
						{#if target.coverUrl}
							<img
								class="batch-dialog__thumb"
								src={bookCoverUrl(target.coverUrl, 'small')}
								alt=""
								loading="lazy"
								decoding="async"
							/>
						{:else}
							<span
								class="batch-dialog__thumb batch-dialog__thumb--empty"
								aria-hidden="true"
							></span>
						{/if}
						<span class="batch-dialog__pick-body">
							{#if ambiguousSource && sourceParentLabel(target)}
								<span class="batch-dialog__parent" title={sourceParent(target)}
									>… / {sourceParentLabel(target)}</span
								>
							{/if}
							<span class="batch-dialog__name" title={target.srcPath}
								>{sourceBase(target)}</span
							>
							<span class="batch-dialog__record">
								{#if target.details.book}
									<span class="batch-dialog__record-label">Matched as:</span>
									{selectedTitle(target)}
								{:else}
									{matchState(target).text}
								{/if}
							</span>
						</span>
					</label>
				</li>
			{/each}
		</ul>
		{#snippet footer()}
			<div class="batch-dialog__foot">
				<div class="batch-dialog__actions">
					<Button
						variant="ghost"
						id="batch-remove-cancel"
						disabled={removingMany}
						onclick={cancelRemoveDialog}
					>
						Cancel
					</Button>
					<Button
						variant="danger"
						loading={removingMany}
						disabled={removeCount === 0}
						onclick={confirmRemoveMany}
					>
						{removingMany
							? 'Removing…'
							: `Remove ${removeCount} ${
									removeCount === 1 ? 'record' : 'records'
								}`}
					</Button>
				</div>
			</div>
		{/snippet}
	</Modal>
</div>

<style>
	/* ── Semantic aliases for this surface ───────────────────── */
	.match {
		--m-panel: var(--bg-panel);
		--m-surface: var(--surface);
		--m-surface-hover: var(--surface-hover);
		--m-border: var(--border);
		--m-border-soft: var(--border-subtle);
		--m-border-strong: var(--border-strong);
		--m-ink: var(--text);
		--m-ink-2: var(--text-secondary);
		--m-muted: var(--text-muted);
		--m-amber: var(--state-amber);
		--m-accent: var(--accent);
		--m-selected: var(--workspace-selected);
		--m-r-sm: var(--radius-sm);
		--m-r-md: var(--radius-md);
	}

	.match ::selection {
		background: var(--workspace-selected);
		color: var(--workspace-ink);
	}

	.match button:focus-visible,
	.match input:focus-visible,
	.match select:focus-visible,
	.match summary:focus-visible,
	.match a:focus-visible {
		outline: 2px solid var(--focus-ring);
		outline-offset: 2px;
	}

	/* ── Sticky head: title, mode, counted approval ──────────── */
	.match__head {
		position: sticky;
		top: var(--nav-height);
		z-index: 30;
		margin: 0 0 20px;
		padding: 12px 0 14px;
		background: var(--bg);
		border-bottom: 1px solid var(--m-border);
	}

	.match__head-in {
		display: flex;
		align-items: flex-start;
		justify-content: space-between;
		gap: 20px;
	}

	.match__intro {
		min-width: 0;
	}

	.match__title {
		font-size: 28px;
		line-height: 1.2;
		letter-spacing: -0.025em;
		font-weight: 700;
		color: var(--m-ink);
		margin: 0;
	}

	.match__head-actions {
		display: flex;
		flex-direction: column;
		align-items: flex-end;
		gap: 8px;
		flex-shrink: 0;
	}

	.match__modes {
		display: inline-flex;
		padding: 2px;
		gap: 2px;
		background: var(--m-surface);
		border: 1px solid var(--m-border);
		border-radius: var(--m-r-sm);
	}

	.match__mode {
		min-height: 36px;
		padding: 6px 12px;
		border: 0;
		border-radius: 4px;
		background: transparent;
		color: var(--m-ink-2);
		font-size: 13px;
		font-weight: 600;
		cursor: pointer;
		white-space: nowrap;
	}

	.match__mode:hover {
		background: var(--m-surface-hover);
		color: var(--m-ink);
	}

	.match__mode:disabled {
		opacity: 0.45;
		cursor: not-allowed;
	}

	.match__mode:disabled:hover {
		background: transparent;
		color: var(--m-ink-2);
	}

	.match__mode[aria-pressed='true'] {
		background: var(--m-selected);
		color: var(--m-ink);
		box-shadow: inset 0 0 0 1px var(--m-border);
	}

	.match__head :global(.match__save) {
		flex-shrink: 0;
		min-height: 44px;
	}

	.match__commit-row {
		display: flex;
		align-items: center;
		gap: 12px;
		flex-shrink: 0;
		flex-wrap: wrap;
	}

	/* The save-set footnote sits directly under the Save control (batch
	   review only): it explains what the counted button does. */
	.match__commit-note {
		margin: 0;
		font-size: 12.5px;
		line-height: 1.45;
		color: var(--m-muted);
		text-align: right;
	}

	/* The Save control's tooltip wrapper must not change how the button
	   sizes inside the commit row (the button keeps its own flex rules). */
	.match__save-explanation {
		display: flex;
		flex: 0 0 auto;
		min-width: 0;
	}

	.match__head :global(.match__remove) {
		min-height: 44px;
		flex-shrink: 0;
	}

	.match__alert {
		margin-bottom: 16px;
	}

	/* ── Batch review ────────────────────────────────────────── */
	.batch {
		background: var(--m-panel);
		border: 1px solid var(--m-border);
		border-radius: var(--m-r-md);
	}

	.batch__bar {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 8px 20px;
		flex-wrap: wrap;
		padding: 14px 18px;
		background: var(--m-surface);
		border-bottom: 1px solid var(--m-border);
		border-radius: var(--m-r-md) var(--m-r-md) 0 0;
	}

	/* The batch's controls sit together on the left; the lookup-progress
	   footnote reads right. The whole group wraps as a unit. */
	.batch__bar-left {
		display: flex;
		align-items: center;
		flex-wrap: wrap;
		gap: 4px 16px;
		min-width: 0;
	}



	.batch__alert {
		margin-bottom: 16px;
		scroll-margin-top: calc(var(--nav-height) + var(--head-h, 7rem) + 5.5rem);
	}

	.batch__alert-lead {
		margin: 0 0 4px;
		font-weight: 600;
	}

	.batch__all {
		display: inline-flex;
		align-items: center;
		gap: 9px;
		min-height: 44px;
		padding: 0 4px;
		font-size: 14px;
		font-weight: 600;
		color: var(--m-ink);
		cursor: pointer;
	}

	.batch__all input {
		width: 18px;
		height: 18px;
		accent-color: var(--focus-ring);
		cursor: pointer;
	}

	.batch__all input:disabled {
		cursor: not-allowed;
	}

	.batch__count {
		font-size: 13px;
		color: var(--m-muted);
		font-variant-numeric: tabular-nums;
	}

	/* The lookup-progress footnote (issue: unstyled orphan between the bar
	   and the list): a right-aligned status inside the bar, not a floating
	   paragraph. The bar grows one row to seat it. */
	.batch__progress {
		margin: 0 0 0 auto;
		padding: 0;
		display: inline-flex;
		align-items: center;
		gap: 6px;
		font-size: 12.5px;
		color: var(--m-muted);
		font-variant-numeric: tabular-nums;
	}

	/* The failure count is a quiet tail, not a headline: muted, smaller,
	   separated from the in-progress count. */
	.batch__progress-failed { color: var(--m-muted); }

	/* Bulk retry (issue #599): re-runs every failed and no-match row
	 * through the queue. Renders only while at least one row needs a retry. */
	.batch__retry-all {
		display: inline-flex;
		align-items: center;
		gap: 6px;
		min-height: 44px;
		padding: 6px 14px;
		border: 1px solid var(--m-border);
		border-radius: var(--m-r-sm);
		background: transparent;
		color: var(--m-ink-2);
		font-size: 13px;
		font-weight: 600;
		cursor: pointer;
	}
	.batch__retry-all:hover { background: var(--m-surface-hover); color: var(--m-ink); }
	.batch__retry-all:disabled { opacity: .5; cursor: not-allowed; }

	/* The bar's action controls (Exceptions only, Re-run lookups, Cancel
	   waiting lookups) render as ONE stable group. The group is always
	   present (its controls are disabled, not hidden, when there is nothing
	   to act on) so the bar's width and height never change as lookups
	   settle — the conditional mount/unmount was the flashing. */
	.batch__bar-actions {
		display: inline-flex;
		align-items: center;
		flex-wrap: wrap;
		gap: 4px 14px;
		min-width: 0;
	}

	/* The exception-only filter: the operator's real question on a large
	 *  batch is "which rows need me?". */
	.batch__exceptions {
		display: inline-flex;
		align-items: center;
		gap: 6px;
		font-size: 13px;
		color: var(--m-ink-2);
		cursor: pointer;
	}
	.batch__exceptions input { accent-color: var(--m-accent); }
	.batch__exceptions:has(input:disabled) { cursor: not-allowed; color: var(--m-muted); }

	/* The no-match row's recovery sentence (issue #599): names the state
	   and the recovery in one quiet block, without a boxed retry control. */
	.batch__nomatch {
		margin-top: 10px;
		padding: 9px 12px;
		border-radius: var(--m-r-sm);
		background: var(--m-surface);
	}
	.batch__nomatch-note { display: block; font-size: 12.5px; line-height: 1.45; color: var(--m-muted); }

	.batch__list {
		list-style: none;
		margin: 0;
		padding: 0;
	}

	/* Programmatic focus (removal confirm/cancel) must not land underneath
	 * the sticky page head. */
	.batch__row { display: grid; grid-template-columns: minmax(0, .9fr) minmax(0, 1.7fr); column-gap: 24px; padding: 20px 22px 0; border-bottom: 1px solid var(--m-border); }
	.batch__row:last-child { border-bottom: 0; }
	.batch__row--excluded { background: var(--m-surface); }

	/* While a row's lookup is in flight (loading or queued), its proposed
	   column is short (just the status line) and the row would grow as the
	   lookup settles, pushing every row below it down. Reserve the settled
	   proposed-column footprint for the duration so the row height is stable
	   from first paint; once settled the class drops and the column takes its
	   natural height with no visible shift. 298px is the settled no-match
	   footprint; a row that settles shorter (an error row) keeps its natural
	   height because the reservation is lifted the moment it settles. */
	.batch__row--pending .batch__proposed { min-height: 298px; }


	.batch__source { display: flex; align-items: flex-start; gap: 12px; min-width: 0; padding: 0 0 20px; }
	.batch__source-copy { min-width: 0; }
	.batch__thumb { width: 44px; height: 44px; flex-shrink: 0; object-fit: cover; border: 1px solid var(--m-border); border-radius: 4px; }
	.batch__section-title { display: flex; align-items: center; gap: 7px; margin: 0 0 9px; font-family: inherit; font-size: 13px; font-weight: 600; color: var(--m-muted); }
	.batch__section-title svg { width: 16px; height: 16px; fill: none; stroke: currentColor; stroke-width: 1.6; stroke-linecap: round; stroke-linejoin: round; }
	.batch__source-name { display: -webkit-box; -webkit-line-clamp: 2; line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; overflow-wrap: anywhere; font-size: 16px; font-weight: 500; line-height: 1.5; color: var(--m-ink-2); }
	.batch__proposed { min-width: 0; border-left: 1px solid var(--m-border); padding: 0 0 18px 24px; }

	/* The row's state line (status, error) is a block so a settling lookup
	   does not reflow it inline. */
	.batch__proposed > .match__status,
	.batch__proposed > .batch__error,
	.batch__proposed > .batch__nomatch {
		display: block;
	}
	.batch__record { display: flex; align-items: flex-start; gap: 14px; min-width: 0; }
	.batch__record-body { min-width: 0; flex: 1; }
	.batch__record-art { display: block; width: 72px; height: 72px; flex-shrink: 0; overflow: hidden; background: var(--elevated); border: 1px solid var(--m-border); border-radius: 4px; }
	.batch__record-art img { display: block; width: 100%; height: 100%; object-fit: cover; }
	.batch__record-title { margin: 0 0 4px; font-size: 19px; font-weight: 700; line-height: 1.3; color: var(--m-ink); overflow-wrap: anywhere; }
	.batch__book-title, .batch__author, .batch__evidence, .batch__edition { margin: 4px 0 0; line-height: 1.5; overflow-wrap: anywhere; }
	.batch__author { font-size: 14px; color: var(--m-ink-2); }
	.batch__book-title, .batch__evidence, .batch__edition { font-size: 13px; color: var(--m-ink-2); }
	.batch__evidence .batch__evidence-label { color: var(--m-muted); font-size: 12px; font-weight: 400; }
	.batch__evidence--primary { font-size: 15px; color: var(--m-ink); }
	.batch__evidence--primary strong { font-weight: 600; }
	.batch__runtime-value { white-space: nowrap; }
	.batch__evidence--release { font-size: 14px; color: var(--m-ink-2); }
	.batch__edition { font-style: italic; }
	.batch__state { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 14px; margin-top: 9px; }
	.batch__error { margin-top: 8px; font-size: 13px; color: var(--state-red); }
	/* The retry sits ABOVE the error sentence: the action leads, the message
	   follows under it. Stacked, not inline, so the message keeps its full
	   measure on one column. */
	.batch__error-stack { display: flex; flex-direction: column; align-items: flex-start; gap: 6px; }
	.batch__error-stack p { margin: 0; }
	/* The stage that broke reads as quiet supporting detail under the cause,
	   not as tacked-on text at the message's weight. */
	.batch__error-stage { font-size: 12px; color: var(--m-muted); }

	/* The Settings link a recovery sentence names (5xx, rate limit). */
	.batch__error-settings {
		margin-left: 6px;
		color: var(--m-ink-2);
		text-decoration: underline;
		text-underline-offset: 2px;
	}
	.batch__error-settings:hover { color: var(--m-ink); }
	/* The retry is a compact control above the message, not a full-height
	   button: it matches the 13px message line. The class lands on the
	   Button component's inner element, so it is global. */
	:global(.batch__retry) {
		min-height: 0;
		padding: 2px 10px;
		font-size: 13px;
	}
	:global(.batch__retry-icon) { width: 13px; height: 13px; fill: none; stroke: currentColor; stroke-width: 1.8; stroke-linecap: round; stroke-linejoin: round; }
	.batch__note { margin: 8px 0 0; font-size: 13px; color: var(--m-ink-2); }
	.batch__footer { grid-column: 1 / -1; display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 4px 14px; padding: 5px 0; border-top: 1px solid var(--m-border-soft); }
	.batch__check { display: inline-flex; align-items: center; gap: 9px; min-height: 44px; font-size: 13px; color: var(--m-ink-2); cursor: pointer; }
	.batch__check input { width: 18px; height: 18px; flex-shrink: 0; accent-color: var(--focus-ring); }
	.batch__check:has(input:disabled) { cursor: not-allowed; color: var(--m-muted); }
	.batch__actions { display: flex; align-items: center; gap: 12px; }

	.batch__removal {
		grid-column: 1 / -1;
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
		flex-wrap: wrap;
		padding: 10px 18px;
		background: var(--state-red-bg);
		font-size: 13.5px;
		font-weight: 600;
		color: var(--m-ink);
	}

	.batch__removal span[tabindex='-1']:focus {
		outline: 0;
	}

	.batch__removal-actions {
		display: flex;
		gap: 8px;
	}

	.batch__removal :global(.btn) {
		padding: 0 10px;
		font-size: 13px;
	}

	.batch__row--skeleton {
		pointer-events: none;
		grid-template-columns: 20px 44px minmax(0, 1fr) minmax(0, 1.7fr) auto;
		grid-template-areas: "check thumb names record actions";
		gap: 14px;
		padding-bottom: 20px;
	}

	.batch__skel-check {
		grid-area: check;
		display: flex;
		justify-content: center;
	}

	.batch__skel-thumb {
		grid-area: thumb;
	}

	.batch__skel-names {
		grid-area: names;
	}

	.batch__skel-record {
		grid-area: record;
		display: flex;
		align-items: center;
		gap: 10px;
	}

	.batch__skel-action {
		grid-area: actions;
	}

	.match__skel-thumb {
		display: flex;
		flex-shrink: 0;
	}

	.batch__skel-block {
		display: flex;
		flex-direction: column;
		gap: 6px;
		min-width: 0;
	}

	/* ── Focused review grid ─────────────────────────────────── */
	.match__grid {
		display: grid;
		grid-template-columns: 290px minmax(0, 1fr);
		gap: 20px;
		align-items: start;
	}

	.match__index {
		background: var(--m-panel);
		border: 1px solid var(--m-border);
		border-radius: var(--m-r-md);
		display: flex;
		flex-direction: column;
		max-height: calc(100vh - var(--nav-height, 4.25rem) - 8rem);
		min-height: 320px;
		overflow: hidden;
	}

	.match__index-head {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 8px;
		padding: 14px 16px 12px;
		border-bottom: 1px solid var(--m-border-soft);
	}

	.match__index-head h2 {
		font-size: 15px;
		font-weight: 700;
		color: var(--m-ink);
		margin: 0;
	}

	.match__index-head span {
		font-size: 12.5px;
		color: var(--m-muted);
		font-variant-numeric: tabular-nums;
	}

	.match__index-list {
		flex: 1;
		overflow-y: auto;
		overscroll-behavior: contain;
		scrollbar-color: var(--m-border) transparent;
		scrollbar-width: thin;
	}

	.match__index-list::-webkit-scrollbar {
		width: 10px;
	}

	.match__index-list::-webkit-scrollbar-track {
		background: transparent;
	}

	.match__index-list::-webkit-scrollbar-thumb {
		background: var(--m-border);
		border-radius: 5px;
		border: 2px solid var(--m-panel);
	}

	.match__index-list::-webkit-scrollbar-thumb:hover {
		background: var(--m-border-strong);
	}

	.match__src {
		display: flex;
		width: 100%;
		align-items: flex-start;
		gap: 11px;
		text-align: left;
		padding: 12px 14px;
		background: transparent;
		border: 0;
		border-bottom: 1px solid var(--m-border-soft);
		border-radius: 0;
		cursor: pointer;
		min-height: 64px;
	}

	.match__src:hover {
		background: var(--m-surface-hover);
	}

	.match__src:active {
		background: var(--surface-pressed);
	}

	.match__src--active,
	.match__src--active:hover {
		background: var(--m-selected);
	}

	.match__thumb {
		display: block;
		width: 40px;
		height: 40px;
		object-fit: cover;
		border-radius: 4px;
		border: 1px solid var(--m-border);
		flex-shrink: 0;
		background: var(--elevated);
	}

	.match__thumb--empty {
		background: linear-gradient(135deg, var(--elevated) 50%, var(--m-border) 50%);
	}

	.match__src-body {
		display: flex;
		flex-direction: column;
		gap: 3px;
		padding-top: 1px;
	}

	.match__src-body strong {
		font-size: 13.5px;
		line-height: 1.3;
		color: var(--m-ink);
		overflow: hidden;
		overflow-wrap: anywhere;
		white-space: normal;
		display: -webkit-box;
		-webkit-line-clamp: 2;
		line-clamp: 2;
		-webkit-box-orient: vertical;
	}

	.match__src-status {
		display: flex;
		align-items: center;
		gap: 6px;
		font-size: 11.5px;
		line-height: 1.35;
		color: var(--m-muted);
	}

	.match__src-status[data-kind='auto'],
	.match__src-status[data-kind='manual'] {
		color: var(--m-ink-2);
	}

	.match__src-status[data-kind='error'] {
		color: var(--state-red);
	}

	.match__src-status[data-kind='low'] {
		color: var(--state-amber);
	}

	.match__src-status[data-kind='choose'] {
		color: var(--state-amber);
	}

	.match__dot {
		width: 7px;
		height: 7px;
		border-radius: 50%;
		flex-shrink: 0;
	}



	.match__dot--amber {
		background: var(--state-amber);
	}

	.match__dot--red {
		background: var(--state-red);
	}

	.match__dot--bare {
		background: var(--m-border-strong);
	}

	.match__dot--pulse {
		background: var(--m-border-strong);
		animation: match-pulse 1.1s ease-in-out infinite;
	}

	@keyframes match-pulse {
		0%,
		100% {
			opacity: 1;
		}
		50% {
			opacity: 0.35;
		}
	}

	@media (prefers-reduced-motion: reduce) {
		.match__dot--pulse {
			animation: none;
		}
	}

	.match__src--skeleton {
		border-bottom: 1px solid var(--m-border-soft);
		cursor: default;
	}

	/* ── Inspector ───────────────────────────────────────────── */
	.match__inspector {
		background: var(--m-panel);
		border: 1px solid var(--m-border);
		border-radius: var(--m-r-md);
		/* No overflow clipping: the picker is in flow, so nothing is cut off. */
	}

	.match__inspector-empty {
		padding: 32px 24px;
		font-size: 14px;
		color: var(--m-muted);
	}

	.match__source {
		display: flex;
		flex-wrap: wrap;
		justify-content: space-between;
		align-items: flex-start;
		gap: 12px;
		padding: 12px 22px;
		background: var(--m-surface);
		border-bottom: 1px solid var(--m-border);
		border-radius: var(--m-r-md) var(--m-r-md) 0 0;
	}

	.match__source-id {
		display: flex;
		gap: 14px;
		min-width: 0;
	}

	.match__source-art {
		display: flex;
		flex-direction: column;
		align-items: center;
		gap: 4px;
		margin: 0;
		flex-shrink: 0;
	}

	.match__source-art figcaption {
		font-size: 10.5px;
		line-height: 1.2;
		color: var(--m-muted);
	}

	.match__source-cover {
		display: block;
		width: 56px;
		height: 56px;
		object-fit: cover;
		border: 1px solid var(--m-border);
		border-radius: 4px;
		background: var(--elevated);
	}

	.match__source-cover--empty {
		background: linear-gradient(135deg, var(--elevated) 50%, var(--m-border) 50%);
	}

	.match__source-copy {
		min-width: 0;
	}

	.match__source-copy h2 {
		font-size: 18px;
		line-height: 1.3;
		letter-spacing: -0.01em;
		font-weight: 700;
		color: var(--m-ink);
		margin: 0 0 4px;
		overflow-wrap: anywhere;
	}

	.match__fullpath {
		margin-top: 5px;
		font-size: 12px;
		color: var(--m-muted);
	}

	.match__fullpath summary {
		cursor: pointer;
		width: max-content;
		max-width: 100%;
		font-weight: 500;
	}

	.match__fullpath summary:hover {
		color: var(--m-ink-2);
	}

	.match__fullpath code {
		display: block;
		margin-top: 5px;
		max-width: min(64ch, 100%);
		overflow-wrap: anywhere;
		font-size: 11.5px;
		color: var(--m-ink-2);
		background: var(--m-panel);
		border: 1px solid var(--m-border-soft);
		border-radius: var(--m-r-sm);
		padding: 7px 9px;
	}

	.match__position {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 8px;
		color: var(--m-muted);
		font-size: 12.5px;
		flex-shrink: 0;
		margin-top: 2px;
	}

	.match__position span {
		font-variant-numeric: tabular-nums;
	}

	.match__include {
		min-height: 44px;
		display: inline-flex;
		align-items: center;
		gap: 6px;
		font-size: 12.5px;
		font-weight: 500;
		color: var(--m-ink-2);
		cursor: pointer;
		user-select: none;
	}

	.match__include--disabled {
		color: var(--m-muted);
		cursor: default;
	}

	.match__nav {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 44px;
		height: 44px;
		padding: 0;
		border: 1px solid var(--m-border-strong);
		border-radius: var(--m-r-sm);
		background: var(--m-panel);
		color: var(--m-ink-2);
		cursor: pointer;
	}

	.match__nav:hover:not(:disabled) {
		background: var(--m-surface-hover);
	}

	.match__nav:disabled {
		opacity: 0.45;
		cursor: default;
	}

	.match__position :global(.btn) {
		min-height: 44px;
		padding: 0 10px;
		font-size: 13px;
	}

	.match__icon {
		width: 17px;
		height: 17px;
		fill: none;
		stroke: currentColor;
		stroke-width: 2;
		stroke-linecap: round;
		stroke-linejoin: round;
	}

	.match__removal {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
		flex-wrap: wrap;
		padding: 12px 22px;
		background: var(--state-red-bg);
		border-bottom: 1px solid var(--m-border);
		font-size: 13.5px;
		font-weight: 600;
		color: var(--m-ink);
	}

	.match__removal-actions {
		display: flex;
		gap: 8px;
	}

	.match__chosen {
		display: flex;
		flex-direction: column;
	}

	.match__sechead {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
		flex-wrap: wrap;
		padding: 20px 22px 0;
	}

	.match__sechead h2 {
		display: flex;
		align-items: center;
		gap: 7px;
		font-size: 15px;
		font-weight: 700;
		color: var(--m-ink);
		margin: 0;
	}

	.match__sechead h2 svg {
		width: 16px;
		height: 16px;
		fill: none;
		stroke: currentColor;
		stroke-width: 1.6;
		stroke-linecap: round;
		stroke-linejoin: round;
	}

	.match__proposal-head { display: flex; align-items: center; flex-wrap: wrap; gap: 0.35rem 0.75rem; margin-bottom: 0.65rem; }
	.match__proposal-head .batch__section-title { margin-bottom: 0; }
	.match__origin { display: inline-flex; align-items: center; gap: 0.3rem; color: var(--m-muted); font-size: 12px; font-weight: 500; line-height: 1.5; }
	/* The selection's origin is its own axis: it stays visible beside the
	   evidence-quality badge instead of being replaced by it. */
	.match__origin-axis { color: var(--m-ink-2); font-size: 12px; font-weight: 500; line-height: 1.5; }
	/* The exclusion state stays visible beside the proposal badge: the same
	   fact the source index reports, without replacing the match origin. */
	.match__excluded-axis { color: var(--m-muted); font-size: 12px; font-weight: 500; line-height: 1.5; }
	.match__origin, .match__field-trigger { position: relative; border: 0; padding: 0; background: transparent; font-family: inherit; cursor: help; text-align: inherit; }
	.match__origin > span { text-decoration: underline dotted var(--m-border-strong); text-underline-offset: 3px; text-decoration-thickness: 1px; }
	.match__origin:hover > span { text-decoration-color: var(--m-ink-2); }
	.match__origin::after, .match__field-trigger::after { content: ''; position: absolute; inset: -5px -4px; }
	.match__field-trigger .match__field-value { text-decoration: underline dotted var(--m-border-strong); text-underline-offset: 3px; text-decoration-thickness: 1px; }
	.match__field-trigger:hover .match__field-value { text-decoration-color: var(--m-ink-2); }
	.match__origin[data-evidence-origin='verified'], .match__field-mark[data-evidence-state='match'] { color: var(--state-green); }
	.match__origin[data-evidence-origin='conflict'], .match__field-mark[data-evidence-state='different'] { color: var(--state-amber); }
	.match__origin svg, .match__field-mark svg { display: block; width: 14px; height: 14px; fill: none; stroke: currentColor; stroke-width: 1.8; stroke-linecap: round; stroke-linejoin: round; flex-shrink: 0; }
	.match__explanation { position: relative; display: inline-flex; vertical-align: middle; }
	.match__origin:focus-visible, .match__field-trigger:focus-visible { outline: 2px solid var(--focus-ring); outline-offset: 3px; border-radius: 3px; }
	.match__explanation-popover { position: fixed; inset: auto; z-index: 1000; width: min(22rem, calc(100vw - 2rem)); max-height: min(18rem, calc(100vh - 1rem)); overflow-y: auto; margin: 0; padding: 11px 13px; border: 1px solid var(--m-border); border-radius: 7px; background: var(--m-panel); box-shadow: var(--shadow-menu); color: var(--m-ink-2); font-size: 12px; font-weight: 400; line-height: 1.5; white-space: normal; overflow-wrap: anywhere; }
	.match__explanation-popover > strong { display: block; }
	.match__explanation-line { display: block; margin-top: 5px; }
	.match__comparison-values { display: grid; grid-template-columns: 4.5em minmax(0, 1fr); align-items: baseline; gap: 3px 8px; margin-top: 7px; }
	.match__comparison-label { color: var(--m-muted); }
	.match__comparison-value { min-width: 0; color: var(--m-ink); }
	.match__field-explanation { max-width: 100%; vertical-align: baseline; }
	.match__field-pair, .match__field-trigger { display: inline-flex; align-items: center; gap: 0.3rem; max-width: 100%; vertical-align: baseline; }
	.match__field-value { min-width: 0; }
	.match__field-trigger { font-size: inherit; font-weight: inherit; line-height: inherit; white-space: normal; overflow-wrap: anywhere; }
	.match__field-trigger .match__field-value { color: inherit; }
	.match__field-trigger[data-evidence-state='different'] .match__field-value, .match__field-trigger[data-evidence-state='not_comparable'] .match__field-value, .match__field-trigger[data-evidence-state='close'] .match__field-value, .match__field-trigger[data-evidence-state='match'] .match__field-value { color: var(--m-ink); }
	.match__field-mark { display: inline-flex; color: var(--m-muted); }
	.match__field-mark[data-evidence-state='not_comparable'] { color: var(--m-muted); }

	.match__status { font-size: 12.5px; line-height: 1.5; color: var(--m-muted); }
	.match__status[data-kind='low'] { color: var(--state-amber); }
	.match__status[data-kind='choose'] { color: var(--state-amber); }
	.match__status[data-kind='error'] { color: var(--state-red); }

	.match__record {
		display: flex;
		gap: 22px;
		padding: 16px 22px 22px;
	}

	.match__record--loading {
		padding-top: 22px;
	}

	.match__art {
		display: flex;
		flex-direction: column;
		align-items: center;
		gap: 5px;
		margin: 0;
		flex-shrink: 0;
	}

	.match__art figcaption {
		font-size: 10.5px;
		line-height: 1.2;
		color: var(--m-muted);
	}

	.match__cover {
		display: block;
		width: 132px;
		height: 132px;
		object-fit: cover;
		border-radius: 4px;
		border: 1px solid var(--m-border);
		flex-shrink: 0;
	}

	.match__cover--empty {
		display: flex;
		align-items: center;
		justify-content: center;
		background: var(--elevated);
		color: var(--m-muted);
		font-size: 12px;
		text-align: center;
		padding: 8px;
	}

	.match__record-copy {
		flex: 1;
		min-width: 0;
	}

	.match__record-copy h3 {
		display: flex;
		align-items: baseline;
		gap: 8px;
		flex-wrap: wrap;
		font-size: 22px;
		line-height: 1.22;
		letter-spacing: -0.02em;
		font-weight: 700;
		color: var(--m-ink);
		margin: 0 0 5px;
		overflow-wrap: anywhere;
	}

	.match__book-title {
		margin: 0 0 4px;
		font-size: 13.5px;
		color: var(--m-muted);
	}

	.match__subtitle {
		margin: 0 0 4px;
		font-size: 14px;
		font-weight: 500;
		color: var(--m-ink-2);
		overflow-wrap: anywhere;
	}

	.match__disambig {
		margin: 0 0 6px;
		font-size: 13.5px;
		font-weight: 600;
		color: var(--m-ink-2);
	}

	.match__author {
		font-size: 15px;
		color: var(--m-ink-2);
		margin: 0 0 14px;
		overflow-wrap: anywhere;
	}

	.match__identifiers {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(120px, 1fr));
		gap: 8px 18px;
		margin: 0 0 14px;
	}

	.match__identifiers div {
		min-width: 0;
	}

	.match__identifiers dt {
		font-size: 11px;
		color: var(--m-muted);
		margin-bottom: 2px;
	}

	.match__identifiers dd {
		margin: 0;
		font-size: 12.5px;
		overflow-wrap: anywhere;
	}

	.match__identifiers code {
		font-family: var(--m-mono, ui-monospace, monospace);
		font-size: 12px;
		color: var(--m-ink-2);
	}

	.match__identifier-empty {
		color: var(--m-muted);
		font-style: italic;
	}

	.match__meta {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(135px, 1fr));
		gap: 10px 22px;
		margin: 0;
	}

	.match__meta div {
		min-width: 0;
	}

	.match__meta dt {
		font-size: 11.5px;
		color: var(--m-muted);
		margin-bottom: 2px;
	}

	.match__meta dd {
		margin: 0;
		font-size: 13px;
		font-weight: 400;
		color: var(--m-ink-2);
		overflow-wrap: anywhere;
	}

	.match__meta .match__meta-primary dd { font-size: 17px; font-weight: 600; color: var(--m-ink); }
	.match__meta .match__meta-release dd { font-size: 14px; font-weight: 500; }

	.match__description {
		margin-top: 16px;
		max-width: 68ch;
	}

	.match__desc-text {
		display: -webkit-box;
		-webkit-line-clamp: 4;
		line-clamp: 4;
		-webkit-box-orient: vertical;
		overflow: hidden;
		margin: 0;
		font-size: 13.5px;
		line-height: 1.55;
		color: var(--m-ink-2);
	}

	.match__desc-text--open {
		display: block;
		-webkit-line-clamp: unset;
		line-clamp: unset;
		overflow: visible;
	}

	.match__desc-toggle {
		margin-top: 6px;
		padding: 0;
		border: 0;
		background: none;
		color: var(--m-ink-2);
		font-size: 12.5px;
		font-weight: 600;
		text-decoration: underline;
		text-underline-offset: 2px;
		cursor: pointer;
	}

	.match__edition {
		display: grid;
		grid-template-columns: minmax(0, 1fr);
		align-items: center;
		gap: 4px 14px;
		margin: 0 0 18px;
		padding: 0;
	}

	.match__edition label {
		font-size: 13px;
		font-weight: 600;
		color: var(--m-ink-2);
	}

	.match__edition select {
		min-height: 44px;
		width: 100%;
		padding: 6px 10px;
		background: var(--m-panel);
		border: 1px solid var(--m-border-strong);
		border-radius: var(--m-r-sm);
		color: var(--m-ink);
		font-size: 13.5px;
	}

	.match__edition select:disabled {
		opacity: 0.6;
		cursor: wait;
	}

	.match__edition-note {
		grid-column: 1 / -1;
		margin: 0;
		font-size: 12px;
		color: var(--m-muted);
	}

	.match__edition-state {
		grid-column: 1 / -1;
		font-size: 12px;
		color: var(--m-ink-2);
	}

	.match__edition-error {
		grid-column: 1 / -1;
		display: flex;
		align-items: baseline;
		gap: 10px;
		flex-wrap: wrap;
		font-size: 12.5px;
		color: var(--state-red);
	}

	/* ── Change selection: picker + inline search ────────────── */
	.match__change {
		margin: 0 22px 22px;
		padding: 0;
		border-top: 1px solid var(--m-border);
	}

	.match__change > summary { min-height: 48px; align-content: center; font-size: 14px; font-weight: 600; color: var(--m-ink-2); cursor: pointer; }
	.match__change[open] > summary { margin-bottom: 12px; }
	.match__change > .match__edition-error { margin-bottom: 16px; }
	.match-picker__field > label { margin-bottom: 6px; font-size: 13px; font-weight: 600; color: var(--m-ink-2); }

	.match-picker__field {
		display: flex;
		flex-direction: column;
	}

	.match__source-edit {
		display: inline-block;
		margin-top: 0.25rem;
		color: var(--text-muted);
		font-size: 0.8125rem;
		text-decoration: underline;
		text-underline-offset: 2px;
	}

	.match__source-edit:hover {
		color: var(--text);
	}

	.match-picker__trigger {
		display: flex;
		width: 100%;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
		min-height: 42px;
		padding: 8px 12px;
		background: var(--m-panel);
		color: var(--m-ink);
		border: 1px solid var(--m-border-strong);
		border-radius: var(--m-r-sm);
		font-size: 14px;
		font-weight: 500;
		text-align: left;
		cursor: pointer;
	}

	.match-picker__trigger:hover:not(:disabled) {
		background: var(--m-surface-hover);
	}

	.match-picker__trigger--placeholder {
		color: var(--text-placeholder);
	}

	.match-picker__trigger:disabled {
		opacity: 0.5;
		cursor: not-allowed;
	}

	/* In-flow, bounded listbox. No absolute positioning and no clipping. */
	.match-picker {
		max-height: 320px;
		overflow-y: auto;
		overscroll-behavior: contain;
		scrollbar-color: var(--m-border) transparent;
		scrollbar-width: thin;
		margin: 6px 0 0;
		padding: 4px;
		list-style: none;
		background: var(--m-panel);
		border: 1px solid var(--m-border-strong);
		border-radius: var(--m-r-sm);
		box-shadow: var(--shadow-picker);
	}

	.match-picker::-webkit-scrollbar {
		width: 10px;
	}

	.match-picker::-webkit-scrollbar-thumb {
		background: var(--m-border);
		border-radius: 5px;
		border: 2px solid var(--m-panel);
	}

	.match-picker__row {
		display: flex;
		width: 100%;
		align-items: flex-start;
		gap: 10px;
		min-height: 54px;
		padding: 8px;
		border-radius: var(--m-r-sm);
		cursor: pointer;
		background: transparent;
		border: 0;
		color: inherit;
		text-align: left;
	}

	.match-picker__row--active {
		background: var(--m-surface-hover);
	}

	.match-picker__row--selected {
		background: var(--m-selected);
	}

	.match-picker__cover {
		width: 38px;
		height: 38px;
		flex-shrink: 0;
		border-radius: 4px;
		object-fit: cover;
		border: 1px solid var(--m-border);
		background: var(--elevated);
	}

	.match-picker__cover--empty {
		display: flex;
		align-items: center;
		justify-content: center;
		color: var(--m-muted);
		font-size: 0.75rem;
	}

	.match-picker__body {
		display: flex;
		flex-direction: column;
		gap: 1px;
		min-width: 0;
		flex: 1;
	}

	.match-picker__row-title {
		font-size: 13.5px;
		font-weight: 650;
		line-height: 1.3;
		color: var(--m-ink);
	}

	.match-picker__mark {
		display: inline-block;
		margin-left: 7px;
		font-size: 10px;
		font-weight: 700;
		letter-spacing: 0.03em;
		text-transform: uppercase;
		color: var(--m-ink-2);
		vertical-align: 1px;
	}

	.match-picker__row-sub {
		font-size: 12px;
		line-height: 1.4;
		color: var(--m-muted);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.match-picker__row-edition {
		font-size: 11.5px;
		line-height: 1.4;
		color: var(--m-ink-2);
		font-style: italic;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.match-picker__row-edition--wrap {
		white-space: normal;
		overflow-wrap: anywhere;
	}

	.match-picker__year {
		font-size: 11.5px;
		color: var(--m-muted);
		flex-shrink: 0;
		font-variant-numeric: tabular-nums;
		padding-top: 1px;
	}

	.match__search {
		display: flex;
		align-items: center;
		gap: 8px;
		margin-top: 16px;
	}

	.match__search label {
		font-size: 14px;
		font-weight: 600;
		color: var(--m-ink-2);
		white-space: nowrap;
		margin-right: 4px;
	}

	.match__search-wrap {
		position: relative;
		flex: 1;
		min-width: 0;
	}

	.match__search-icon {
		position: absolute;
		top: 50%;
		left: 12px;
		transform: translateY(-50%);
		width: 16px;
		height: 16px;
		fill: none;
		stroke: var(--m-muted);
		stroke-width: 2;
		stroke-linecap: round;
		stroke-linejoin: round;
		pointer-events: none;
	}

	.match__search-wrap input {
		width: 100%;
		height: 42px;
		padding: 0 12px 0 38px;
		background: var(--m-panel);
		border: 1px solid var(--m-border-strong);
		border-radius: var(--m-r-sm);
		color: var(--m-ink);
		font-size: 14px;
		outline: none;
	}

	.match__search-wrap input::placeholder {
		color: var(--text-placeholder);
	}

	.match__search-wrap input:focus-visible {
		border-color: var(--focus-ring);
		box-shadow: 0 0 0 2px color-mix(in srgb, var(--focus-ring) 24%, transparent);
	}

	.match__search-state {
		margin: 14px 0 0;
		font-size: 13px;
		color: var(--m-muted);
	}

	.match__search-skeleton {
		display: flex;
		flex-direction: column;
		gap: 8px;
		margin-top: 12px;
	}

	.match__hits {
		list-style: none;
		margin: 10px 0 0;
		padding: 0;
		display: flex;
		flex-direction: column;
		gap: 2px;
	}

	.match__hit {
		display: flex;
		width: 100%;
		align-items: flex-start;
		gap: 10px;
		min-height: 54px;
		padding: 8px;
		border-radius: var(--m-r-sm);
		cursor: pointer;
		background: transparent;
		border: 1px solid transparent;
		color: inherit;
		text-align: left;
	}

	.match__hit:hover {
		background: var(--m-surface-hover);
	}

	.match__hit--selected {
		border-color: var(--m-border-strong);
		background: var(--m-selected);
	}

	.match__hit-btn {
		font-size: 12px;
		font-weight: 700;
		color: var(--m-ink-2);
		flex-shrink: 0;
		padding-top: 2px;
	}

	.match__hit:hover .match__hit-btn {
		text-decoration: underline;
	}

	.match__hit-edition-toggle {
		margin-left: 8px;
		min-height: 32px;
	}

	.match__hit-editions {
		list-style: none;
		margin: 0 0 4px 18px;
		padding: 0;
	}

	.match__hit-edition {
		min-height: 44px;
		align-items: center;
		justify-content: space-between;
		font-size: 13px;
		overflow-wrap: anywhere;
	}

	.match__hydration {
		display: flex;
		flex-wrap: wrap;
		align-items: baseline;
		gap: 6px 12px;
		margin-top: 10px;
		font-size: 12px;
		color: var(--m-muted);
	}

	.match__search-error {
		margin-top: 14px;
		border: 1px solid var(--state-red-border);
		background: var(--state-red-bg);
		border-radius: var(--m-r-sm);
		padding: 12px 14px;
	}

	.match__search-retry {
		margin-top: 8px;
		font-size: 12.5px;
		font-weight: 600;
		color: var(--m-ink-2);
		background: none;
		border: 0;
		padding: 0;
		cursor: pointer;
		text-decoration: underline;
		text-underline-offset: 2px;
	}

	/* ── Failed / no-match states ────────────────────────────── */
	.match__failed {
		padding: 24px 22px;
	}

	.match__failed-title {
		font-size: 16px;
		font-weight: 700;
		color: var(--state-red);
		margin: 0;
	}

	.match__failed-msg {
		margin: 6px 0 0;
		font-size: 13.5px;
		color: var(--m-ink-2);
	}


	.match__nomatch {
		padding: 26px 22px;
	}

	.match__nomatch-msg {
		margin: 6px 0 0;
		font-size: 13.5px;
		color: var(--m-muted);
		max-width: 52ch;
	}

	/* ── Batch removal selection ─────────────────────────────── */
	.batch-dialog__lead {
		margin: 0 0 12px;
		font-size: 13.5px;
		line-height: 1.5;
		color: var(--m-ink-2);
		max-width: 58ch;
	}

	.batch-dialog__pick-head {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 8px 12px;
		flex-wrap: wrap;
		margin: 0 0 8px;
	}

	.batch-dialog__pick-count {
		font-size: 12.5px;
		color: var(--m-muted);
		font-variant-numeric: tabular-nums;
	}

	.batch-dialog__list {
		list-style: none;
		margin: 0;
		padding: 0;
		border: 1px solid var(--m-border);
		border-radius: var(--m-r-sm);
		max-height: 20rem;
		overflow-y: auto;
		overscroll-behavior: contain;
		scrollbar-color: var(--m-border) transparent;
		scrollbar-width: thin;
	}

	.batch-dialog__list::-webkit-scrollbar {
		width: 10px;
	}

	.batch-dialog__list::-webkit-scrollbar-track {
		background: transparent;
	}

	.batch-dialog__list::-webkit-scrollbar-thumb {
		background: var(--m-border);
		border-radius: 5px;
		border: 2px solid var(--m-panel);
	}

	.batch-dialog__list::-webkit-scrollbar-thumb:hover {
		background: var(--m-border-strong);
	}

	.batch-dialog__item {
		border-bottom: 1px solid var(--m-border-soft);
		background: var(--m-panel);
	}

	.batch-dialog__item--picked {
		background: var(--m-selected);
	}

	.batch-dialog__item--picked .batch-dialog__pick:hover {
		background: transparent;
	}

	.batch-dialog__item:last-child {
		border-bottom: 0;
	}

	.batch-dialog__pick {
		display: flex;
		align-items: center;
		gap: 10px;
		min-height: 48px;
		padding: 8px 12px;
		cursor: pointer;
	}

	.batch-dialog__pick:hover {
		background: var(--m-surface);
	}

	.batch-dialog__pick input {
		width: 18px;
		height: 18px;
		flex-shrink: 0;
		accent-color: var(--focus-ring);
		cursor: pointer;
	}

	.batch-dialog__thumb {
		display: block;
		width: 32px;
		height: 32px;
		flex-shrink: 0;
		object-fit: cover;
		background: var(--elevated);
		border: 1px solid var(--m-border);
		border-radius: 4px;
	}

	.batch-dialog__thumb--empty {
		background: linear-gradient(135deg, var(--elevated) 50%, var(--m-border) 50%);
	}

	.batch-dialog__pick-body {
		display: flex;
		flex-direction: column;
		gap: 1px;
		min-width: 0;
	}

	.batch-dialog__parent {
		display: block;
		font-size: 11px;
		line-height: 1.4;
		color: var(--m-muted);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.batch-dialog__name {
		font-size: 14px;
		font-weight: 600;
		line-height: 1.4;
		color: var(--m-ink);
		overflow-wrap: anywhere;
	}

	.batch-dialog__record {
		font-size: 12.5px;
		line-height: 1.4;
		color: var(--m-muted);
		overflow-wrap: anywhere;
	}

	.batch-dialog__record-label {
		font-size: 11px;
		font-weight: 600;
		color: var(--m-ink-2);
	}

	.batch-dialog__foot {
		display: flex;
		align-items: center;
		justify-content: flex-end;
		gap: 12px;
		flex-wrap: wrap;
	}

	.batch-dialog__actions {
		display: flex;
		gap: 8px;
	}

	/* ── Screen-reader live region ───────────────────────────── */
	.sr-only {
		position: absolute;
		width: 1px;
		height: 1px;
		padding: 0;
		margin: -1px;
		overflow: hidden;
		clip: rect(0, 0, 0, 0);
		white-space: nowrap;
		border: 0;
	}

	.match__intro-note { max-width: 54ch; margin: 7px 0 0; font-size: 13px; line-height: 1.5; color: var(--m-muted); text-wrap: balance; }
	.match__provenance { display: inline-flex; align-items: center; gap: 3px; color: var(--provenance); font-family: inherit; font-size: 12px; font-weight: 700; line-height: 1.5; text-decoration: none; white-space: nowrap; }
	.match__provenance:hover { text-decoration: underline; text-underline-offset: 3px; }
	.match__provenance svg, .match__more svg { width: 13px; height: 13px; fill: none; stroke: currentColor; stroke-width: 1.7; stroke-linecap: round; stroke-linejoin: round; }
	.match__output { display: grid; grid-template-columns: auto minmax(0, 1fr); align-items: baseline; gap: 4px 14px; margin-top: 16px; padding: 12px 14px; border-top: 1px solid var(--m-border-soft); background: var(--m-surface); font-size: 14px; line-height: 1.5; color: var(--m-ink-2); overflow-wrap: anywhere; }
	.match__output-label { font-size: 12px; font-weight: 500; color: var(--m-muted); }
	.match__output-value { min-width: 0; }
	.match__output-unverified { grid-column: 2; font-size: 12px; color: var(--m-amber, #b45309); }
	/* A standalone note, not tied to a row: span BOTH columns (full width)
	   so it does not auto-place in the label column and widen it. */
	.match__output-settings-error { grid-column: 1 / -1; font-size: 12px; color: var(--m-amber, #b45309); }
	.match__output-verify { padding: 1px 8px; border: 0; border-radius: 4px; background: transparent; color: var(--m-amber, #b45309); font: inherit; font-weight: 600; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
	.match__output-verify:hover { background: var(--m-surface-hover); }
	.match__output-verify:disabled { opacity: .5; cursor: not-allowed; }
	.match__output > .match__fullpath { grid-column: 2; margin-top: 0; }
	.match__output code { font-size: 13px; color: var(--m-ink-2); }
	.match__output a { color: var(--m-ink-2); text-decoration: underline; text-underline-offset: 3px; }
	.match__fullpath p { margin: 6px 0; overflow-wrap: anywhere; }
	.match__fullpath summary { min-height: 32px; display: list-item; align-content: center; }
	.match__text-action, .match__more { display: inline-flex; align-items: center; justify-content: center; gap: 5px; min-height: 44px; padding: 6px 9px; border: 0; border-radius: var(--m-r-sm); background: transparent; color: var(--m-ink-2); font-size: 13px; font-weight: 600; cursor: pointer; }
	.match__text-action { text-decoration: underline; text-underline-offset: 3px; }
	.match__text-action:hover, .match__more:hover { background: var(--m-surface-hover); color: var(--m-ink); }
	.match__text-action:disabled, .match__more:disabled { opacity: .5; cursor: not-allowed; }

	.match__more-popover { min-width: 180px; max-width: calc(100vw - 32px); padding: 4px; background: var(--bg-panel); border: 1px solid var(--border); border-radius: var(--radius-sm); box-shadow: var(--shadow-popover); color: var(--text); }
	.match__more-popover button { display: block; width: 100%; min-height: 44px; padding: 8px 12px; text-align: left; background: transparent; border: 0; border-radius: 4px; color: var(--text-secondary); font-size: 14px; cursor: pointer; }
	.match__more-popover button:hover { background: var(--surface-hover); }
	@supports (position-area: bottom) {
		.match__more-popover { inset: auto; position-area: bottom span-left; margin: 4px 0; position-try-fallbacks: flip-block, flip-inline; }
	}
	.match__source-nav { padding: 8px 22px; border-bottom: 1px solid var(--m-border-soft); margin: 0; }
	.match__source-copy .match__comparison-label { margin: 0 0 3px; font-family: inherit; font-size: 13px; font-weight: 600; color: var(--m-muted); }
	.match__source-name { margin: 0; font-size: 16px; line-height: 1.5; color: var(--m-ink-2); overflow-wrap: anywhere; }
	.match__chosen > .match__output { margin: 0; padding: 14px 22px; }
	.match__editor-head { padding: 6px 22px; border-top: 1px solid var(--m-border); }
	.match__editor-actions { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
	@media (max-width: 760px) {
		.match__fullpath summary { min-height: 44px; }
		.match__source-name { display: -webkit-box; -webkit-line-clamp: 2; line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
		.match__chosen > .match__output { padding: 12px 16px; }
		.match__output { grid-template-columns: minmax(0, 1fr); gap: 3px; }
		.match__output > .match__fullpath { grid-column: 1; }
		.match__output-unverified { grid-column: 1; }
		.match__output-value > a { display: inline-flex; align-items: center; min-height: 44px; }
		.match__editor-head, .match__source-nav { padding-left: 16px; padding-right: 16px; }
	}

	/* ── Responsive ──────────────────────────────────────────── */
	@media (max-width: 900px) {
		/* The page head scrolls with the list on phones. */
		.match__head {
			position: static;
			margin: 0 -1rem 16px;
			padding: 12px 1rem 12px;
		}



		.match__head-in {
			flex-wrap: wrap;
			gap: 12px;
		}

		.match__title {
			font-size: 24px;
		}

		.match__head-actions {
			width: 100%;
			flex-direction: column;
			align-items: stretch;
			gap: 10px;
		}

		.match__commit-row {
			width: 100%;
		}

		.match__save-explanation {
			flex: 1 1 9rem;
			width: 100%;
		}

		.match__commit-row :global(.btn) {
			min-width: 0;
		}

		.match__head :global(.match__save) {
			flex: 1 1 9rem;
			flex-wrap: wrap;
			white-space: normal;
		}

		.match__modes {
			display: flex;
			width: 100%;
		}

		.match__mode {
			flex: 1;
			min-height: 44px;
		}

		.match__head :global(.match__save) {
			width: 100%;
			min-height: 44px;
		}

		.match__grid {
			display: block;
		}

		.match__inspector {
			scroll-margin-top: 132px;
		}

		.match__index {
			max-height: none;
			min-height: 0;
			margin-bottom: 14px;
		}

		.match__index-list {
			max-height: 220px;
			overflow-y: auto;
		}

		.match__src {
			padding: 10px 12px;
			min-height: 64px;
		}

		.match__source {
			flex-wrap: wrap;
			padding: 10px 16px;
		}

		.match__position {
			margin-top: 0;
			width: 100%;
			justify-content: flex-start;
		}

		.match__sechead,
		.match__record,
		.match__removal,
		.match__failed,
		.match__nomatch {
			padding-left: 16px;
			padding-right: 16px;
		}

		.match__change {
			margin: 0 16px 18px;
		}

		.match__edition {
			grid-template-columns: 1fr;
		}

		.match__cover {
			width: 112px;
			height: 112px;
		}

		.match__record-copy h3 {
			font-size: 20px;
		}

		.match__search {
			flex-wrap: wrap;
		}

		.match__search label {
			width: 100%;
			margin-right: 0;
			margin-bottom: 0;
		}
	}

	@media (max-width: 760px) {
		.batch { background: transparent; border: 0; border-radius: 0; }
		.batch__list { display: grid; gap: 16px; }
		.batch__bar {
			flex-direction: column;
			align-items: stretch;
			justify-content: flex-start;
			gap: 0;
			margin-bottom: 16px;
			border: 1px solid var(--m-border);
			border-radius: var(--m-r-md);
			padding: 10px 14px;
		}

		.batch__bar-left {
			display: flex;
			flex-wrap: wrap;
			align-items: center;
			gap: 2px 12px;
		}

		.batch__count { padding-left: 4px; }
		.batch__all { white-space: nowrap; }
		.batch__progress { margin: 4px 0 0; }

		.batch-dialog__foot {
			flex-direction: column;
			align-items: stretch;
		}

		.batch-dialog__actions :global(.btn) {
			flex: 1;
		}

		.batch__row { grid-template-columns: minmax(0, 1fr); padding: 0; background: var(--m-panel); border: 1px solid var(--m-border); border-radius: var(--m-r-md); }
		.batch__row:last-child { border-bottom: 1px solid var(--m-border); }
		.batch__row--excluded { background: var(--m-surface); }

		.batch__row--skeleton { grid-template-columns: 20px minmax(0, 1fr); grid-template-areas: "check names" "record record" "actions actions"; padding: 16px; }
		.batch__source { padding: 12px 16px; background: var(--m-surface); border-radius: var(--m-r-md) var(--m-r-md) 0 0; }
		.batch__thumb, .batch__skel-thumb { display: none; }
		.batch__proposed { border-left: 0; border-top: 1px solid var(--m-border); padding: 15px 16px 18px; }
		.batch__section-title svg,
		.match__sechead h2 svg { transform: rotate(90deg); }
		.batch__record { gap: 12px; }
		.batch__record-art { width: 60px; height: 60px; }
		.batch__record-title { font-size: 18px; }
		.batch__footer { margin: 0 16px; }
		/* The checkbox label may wrap ("Include / in save") instead of
		   squeezing the action buttons beside it. */
		.batch__check { min-width: 0; }
		.batch__actions { gap: 8px; }
		.batch__removal { padding: 12px 16px; }

		.match__record {
			gap: 14px;
		}

		.match__source-art figcaption,
		.match__art figcaption {
			display: none;
		}

		.match__source-cover {
			width: 48px;
			height: 48px;
		}

		.match__cover {
			width: 96px;
			height: 96px;
		}
	}

	@media (max-width: 430px) {
		.match__record {
			flex-wrap: wrap;
		}

		.match__art {
			flex-direction: row;
		}

		.match__cover {
			width: 84px;
			height: 84px;
		}

		.match__record-copy {
			flex-basis: 100%;
		}
	}
</style>
