/**
 * Pure state machine for the Import page's ASIN catalog check. Owns the
 * check lifecycle — row bookkeeping, the shared-429-cooldown runner,
 * progress counts, and the result groups — without Svelte or DOM. The
 * page keeps the fetch side effect (it owns the API call and the
 * AbortController); this module owns the bookkeeping, mirroring
 * `lookupQueue.ts` (the pattern to copy: fixed concurrency, shared
 * cooldown, per-row attempt bound).
 *
 * A row is one listing entry's check outcome. Rows with no ASIN (the
 * ambiguous case) go straight to `skipped` and are never looked up.
 * Rows with an ASIN are admitted through a fixed-concurrency runner; a
 * 429 opens one shared cooldown window for the whole run and retries the
 * affected row after the delay, up to `ASIN_CHECK_MAX_ATTEMPTS` total
 * attempts. Any other failure settles the row as `failed`.
 */

/** The total lookup attempt bound per row: the first try plus four retries. */
export const ASIN_CHECK_MAX_ATTEMPTS = 5;

/** A row of the ASIN check: one listing entry's check outcome. */
export interface AsinCheckRow {
	/** Stable row id (the entry path; always present in practice). */
	id: string;
	/** Uppercase Audible ASIN for status 'present'; null for every other status. */
	asin: string | null;
	/** The stored US-region counterpart of `asin`, when known. The runner
	 *  queries it before `asin` and falls back to `asin` on a catalog miss
	 *  (404), mirroring Match's ASIN fast path. */
	usAsin?: string | null;
	/** The entry name shown in the dialog lists. */
	name: string;
	/** The entry's source path, carried so the import action can POST it. */
	srcPath: string;
	/** Every source path carrying this ASIN (deduped), so two folders with
	 *  the same ASIN both import. */
	srcPaths: string[];
	state: 'pending' | 'checking' | 'exists' | 'missing' | 'failed' | 'skipped';
	/** Catalog book title when state is 'exists'. */
	catalogTitle?: string;
	/** Operator-visible error message when state is 'failed'. */
	error?: string;
}

export interface AsinCheckSummary {
	/** Rows the check covers (pending + checking + settled). */
	total: number;
	/** Settled rows (exists/missing/failed) — NOT skipped. */
	checked: number;
	/** Rows awaiting admission or admission (pending+checking). */
	pending: number;
	/** Found in the catalog. */
	exists: number;
	/** Not in the catalog (404). */
	missing: number;
	/** Unresolved (transport/5xx/rate-limit attempts exhausted). */
	failed: number;
	/** Ambiguous rows (counted, never checked). */
	skipped: number;
}

export interface AsinCheckResult {
	/** Input order, never reordered. */
	rows: AsinCheckRow[];
	summary: AsinCheckSummary;
}

export interface AsinCheckRunnerOptions {
	/** Fixed number of concurrent catalog lookups. */
	concurrency: number;
	/** The catalog fetch for one ASIN. Resolves {exists: boolean, title?: string};
	 *  REJECTS with a 429-classified error (status 429 + retryAfterMs) or any
	 *  other failure. The page supplies this; the module never fetches. */
	lookup: (asin: string) => Promise<{ exists: boolean; title?: string }>;
	/** Backoff schedule for 429 retries (0-based attempt index). */
	backoffMs: (attempt: number) => number;
	/** Sleep injected for tests; defaults to the real timer. */
	sleep?: (ms: number) => Promise<void>;
	/** Clock injected for tests; defaults to performance.now. */
	now?: () => number;
}

export interface AsinCheck {
	/** Rows to check, in the order given. Idempotent: re-calling with the
	 *  same ids clears their outcomes and restarts (a second run). Notifies
	 *  subscribers synchronously (including the skipped-only settle). */
	start(rows: AsinCheckRow[]): void;
	/** Cancel the run: stops further admission and stops committing state
	 *  (in-flight fetches are not aborted by this module — the page's
	 *  AbortController owns that). Returns the rows as-of-cancel. */
	cancel(): AsinCheckResult;
	/** The current result (rows + summary). */
	result(): AsinCheckResult;
	/** Subscribe to state changes (fires on every settle, pause, cancel, and
	 *  on `start`). Returns the unsubscribe function. */
	subscribe(fn: () => void): () => void;
	/** True once every row has settled (exists/missing/failed/skipped) — the
	 *  page reads this in its notification handler to flip to the done phase. */
	isDone(): boolean;
	/** The shared delay the last 429 produced, for the UI. */
	lastDelayMs(): number | null;
	/** Drop all state. */
	reset(): void;
}

/** The bounded exponential backoff: 500 ms doubled per attempt, capped. */
export function defaultBackoffMs(attempt: number): number {
	return Math.min(500 * 2 ** attempt, 8_000);
}

const MAX_RETRY_AFTER_MS = 60_000;

/** The shape a 429-classified lookup rejection carries. The page's lookup
 *  wrapper attaches `status` and `retryAfterMs` to the thrown error; this
 *  narrows the `unknown` rejection instead of inline-casting a fabricated
 *  shape. */
interface RateLimitError {
	status?: number;
	retryAfterMs?: number | null;
}

/** Narrow an unknown thrown value to a rate-limit-shaped error. */
function asRateLimitError(e: unknown): RateLimitError | null {
	if (e && typeof e === 'object' && 'status' in e) {
		const candidate = e as RateLimitError;
		if (candidate.status === 429) return candidate;
	}
	return null;
}

/** Read an operator-visible message from an unknown thrown value. */
function errorMessage(e: unknown): string {
	if (e instanceof Error) return e.message;
	if (e && typeof e === 'object' && 'message' in e && typeof (e as { message?: unknown }).message === 'string') {
		return (e as { message: string }).message;
	}
	return 'Lookup failed.';
}

/** The ASINs to query for one row, most preferred first: the stored US-region
 *  counterpart when known and different, then the source ASIN. Skipped rows
 *  (`asin` null) have no lookup order. */
function lookupOrder(row: AsinCheckRow): string[] {
	if (row.asin === null) return [];
	const order: string[] = [];
	if (row.usAsin && row.usAsin !== row.asin) order.push(row.usAsin);
	order.push(row.asin);
	return order;
}

/**
 * Creates the check runner. `concurrency` is fixed at construction; the
 * page passes 3 (matching Match's `LOOKUP_CONCURRENCY`). `sleep` runs the
 * cooldown window; tests inject a fake-timer-backed sleep. `now` provides
 * the cooldown clock.
 */
export function createAsinCheck(options: AsinCheckRunnerOptions): AsinCheck {
	const lookup = options.lookup;
	const backoffMs = options.backoffMs;
	const sleep = options.sleep ?? ((ms: number) => {
		const { promise, resolve } = Promise.withResolvers<void>();
		setTimeout(resolve, ms);
		return promise;
	});
	const now = options.now ?? (() => performance.now());
	const concurrency = Math.max(1, options.concurrency);

	/** The live row state by id, so a re-run can clear outcomes. */
	const states = new Map<string, AsinCheckRow>();
	/** Rows awaiting admission (pending), in admission order. */
	const waiting: string[] = [];
	/** Rows in flight (checking). */
	const inFlight = new Set<string>();
	/** Rows paused by a 429 or waiting out the shared cooldown between
	 *  fallback candidates. */
	const paused: string[] = [];
	/** The 429 attempt count per row. */
	const attempts = new Map<string, number>();
	/** The next candidate index per row. Persists across a rate-limit pause
	 *  so a retry resumes after an already-observed US miss instead of
	 *  repeating that lookup. */
	const candidateIndexes = new Map<string, number>();
	/** The shared cooldown deadline, or null while admission is open. */
	let cooldownUntil: number | null = null;
	/** The delay the last 429 produced, for the UI. */
	let lastDelay: number | null = null;
	/** Set when cancel() is called: no further state commits. */
	let cancelled = false;
	/** Per-run generation token: incremented on every start() and reset().
	 *  Old in-flight lookups from a previous run capture their token and
	 *  refuse to commit state once a new run has begun or the runner resets. */
	let runId = 0;
	/** Subscribers, notified synchronously on every state change. */
	const subscribers = new Set<() => void>();

	function notify(): void {
		for (const fn of subscribers) fn();
	}

	function delayFor(attempt: number): number {
		const base = backoffMs(attempt);
		const jittered = base * 0.25;
		return Math.round(base - jittered + Math.random() * jittered * 2);
	}

	/** Admit queued (and cooldown-expired) rows while a slot is free. */
	function drain(): void {
		if (cancelled) return;
		if (cooldownUntil !== null) {
			if (now() < cooldownUntil) {
				// A real timer can fire just before the clock reaches its
				// deadline. Reschedule for the remaining window instead of
				// returning with no wake-up, which would strand every
				// paused row.
				const remaining = Math.max(1, Math.ceil(cooldownUntil - now()));
				void sleep(remaining).then(() => drain());
				return;
			}
			cooldownUntil = null;
			while (paused.length > 0 && inFlight.size < concurrency) {
				const id = paused.shift()!;
				inFlight.add(id);
				void runLookup(id);
			}
		}
		while (waiting.length > 0 && inFlight.size < concurrency) {
			const id = waiting.shift()!;
			inFlight.add(id);
			void runLookup(id);
		}
	}

	/** Run the lookup for one admitted row and commit its outcome. */
	async function runLookup(id: string): Promise<void> {
		const row = states.get(id);
		if (!row) return;
		const candidates = lookupOrder(row);
		if (candidates.length === 0) return;
		// Capture the current run token: a lookup from a previous run must
		// not commit state once a new run has begun.
		const myRunId = runId;
		// The row is admitted: it is in flight.
		row.state = 'checking';
		notify();
		let outcome: { exists: boolean; title?: string } = { exists: false };
		try {
			for (let index = candidateIndexes.get(id) ?? 0; index < candidates.length; index++) {
				if (cooldownUntil !== null && now() < cooldownUntil) {
					// Another row opened the shared cooldown while this row was
					// between candidates: release the slot and wait instead of
					// sending the fallback request during the pause.
					candidateIndexes.set(id, index);
					if (!paused.includes(id)) paused.push(id);
					inFlight.delete(id);
					row.state = 'pending';
					notify();
					drain();
					return;
				}
				outcome = await lookup(candidates[index]);
				if (cancelled || myRunId !== runId) return;
				if (outcome.exists) break;
				candidateIndexes.set(id, index + 1);
			}
		} catch (e) {
			// A cancelled run or a superseded run must not commit any error
			// or retry state: the fetch rejection from an aborted run is not
			// a real failure.
			if (cancelled || myRunId !== runId) return;
			// A 429-classified error opens the shared cooldown and retries.
			const rateError = asRateLimitError(e);
			if (rateError) {
				const retryAfterMs = rateError.retryAfterMs;
				const attemptCount = attempts.get(id) ?? 0;
				if (attemptCount >= ASIN_CHECK_MAX_ATTEMPTS - 1) {
					// The attempt limit is reached: the row stays failed with
					// the rate-limit message and the operator retries by hand.
					const delay =
						retryAfterMs != null && retryAfterMs > 0
							? retryAfterMs
							: delayFor(attemptCount);
					lastDelay = delay;
					if (cooldownUntil === null || delay > cooldownUntil - now()) {
						cooldownUntil = now() + delay;
						const deadline = cooldownUntil;
						void sleep(delay).then(() => {
							if (cooldownUntil === deadline) drain();
						});
					}
					attempts.delete(id);
					candidateIndexes.delete(id);
					inFlight.delete(id);
					row.state = 'failed';
					row.error = 'Rate limited by the catalog; retry later.';
					notify();
					drain();
					return;
				}
				attempts.set(id, attemptCount + 1);
				const delay =
					retryAfterMs != null && retryAfterMs > 0
						? retryAfterMs
						: delayFor(attemptCount);
				lastDelay = delay;
				if (cooldownUntil === null || delay > cooldownUntil - now()) {
					cooldownUntil = now() + delay;
					const deadline = cooldownUntil;
					void sleep(delay).then(() => {
						if (cooldownUntil === deadline) drain();
					});
				}
				if (!paused.includes(id)) paused.push(id);
				inFlight.delete(id);
				// The row is paused waiting for the shared cooldown: it is
				// no longer in flight, so its state returns to pending.
				row.state = 'pending';
				notify();
				drain();
				return;
			}
			// Any other failure settles the row as failed.
			row.state = 'failed';
			row.error = errorMessage(e);
			candidateIndexes.delete(id);
			inFlight.delete(id);
			notify();
			drain();
			return;
		}
		// A cancelled run or a superseded run must not commit state.
		if (cancelled || myRunId !== runId) return;
		if (outcome.exists) {
			row.state = 'exists';
			row.catalogTitle = outcome.title;
		} else {
			row.state = 'missing';
		}
		attempts.delete(id);
		candidateIndexes.delete(id);
		inFlight.delete(id);
		notify();
		drain();
	}

	function deriveSummary(): AsinCheckSummary {
		let total = 0, checked = 0, pending = 0, exists = 0, missing = 0, failed = 0, skipped = 0;
		for (const row of states.values()) {
			total++;
			switch (row.state) {
				case 'exists':
					checked++;
					exists++;
					break;
				case 'missing':
					checked++;
					missing++;
					break;
				case 'failed':
					checked++;
					failed++;
					break;
				case 'skipped':
					skipped++;
					break;
				case 'pending':
				case 'checking':
					pending++;
					break;
			}
		}
		return { total, checked, pending, exists, missing, failed, skipped };
	}

	return {
		start(rowsToCheck: AsinCheckRow[]): void {
			// Idempotent: re-calling with the same ids clears their outcomes
			// and restarts (a second run). A new run supersedes any in-flight
			// run. Bump the generation token first so old in-flight lookups
			// from the previous run refuse to commit state.
			runId++;
			cancelled = false;
			states.clear();
			waiting.length = 0;
			inFlight.clear();
			paused.length = 0;
			attempts.clear();
			candidateIndexes.clear();
			cooldownUntil = null;
			lastDelay = null;
			for (const row of rowsToCheck) {
				const copy: AsinCheckRow = {
					...row,
					srcPaths: row.srcPaths ?? (row.srcPath ? [row.srcPath] : []),
					state: row.asin === null ? 'skipped' : 'pending',
					catalogTitle: undefined,
					error: undefined
				};
				states.set(copy.id, copy);
				if (lookupOrder(copy).length > 0) waiting.push(copy.id);
			}
			notify();
			drain();
		},
		cancel(): AsinCheckResult {
			cancelled = true;
			// Stop further admission; in-flight fetches are not aborted by
			// this module (the page's AbortController owns that).
			waiting.length = 0;
			paused.length = 0;
			inFlight.clear();
			candidateIndexes.clear();
			cooldownUntil = null;
			notify();
			return this.result();
		},
		result(): AsinCheckResult {
			return { rows: [...states.values()], summary: deriveSummary() };
		},
		subscribe(fn: () => void): () => void {
			subscribers.add(fn);
			return () => subscribers.delete(fn);
		},
		isDone(): boolean {
			if (states.size === 0) return false;
			for (const row of states.values()) {
				if (row.state !== 'exists' && row.state !== 'missing' && row.state !== 'failed' && row.state !== 'skipped') {
					return false;
				}
			}
			return true;
		},
		lastDelayMs(): number | null {
			return lastDelay;
		},
		reset(): void {
			// Invalidate any in-flight lookup from the previous run: clearing
			// `cancelled` must not let it resume or restore candidate progress.
			runId++;
			cancelled = false;
			states.clear();
			waiting.length = 0;
			inFlight.clear();
			paused.length = 0;
			attempts.clear();
			candidateIndexes.clear();
			cooldownUntil = null;
			lastDelay = null;
		}
	};
}