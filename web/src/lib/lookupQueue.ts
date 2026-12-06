/**
 * Page-local queue for the Match page's AudiobookDB lookups. Pure state
 * machine, no Svelte, so the concurrency cap, the shared 429 cooldown, the
 * per-row retry bound, and the ordering view are unit-testable without
 * mounting the component. The page keeps the fetch side effects (it owns
 * `autoMatch` and the sleep); this module owns ONLY the bookkeeping that
 * decides what may run and what a result is allowed to change.
 *
 * Admission model: a fixed number of concurrent lookups (the page starts
 * three). A 429 stops admission for one shared cooldown window; every
 * affected row retries after the delay, honoring the response's
 * `Retry-After` when present and falling back to exponential backoff with
 * jitter otherwise. A row gets five total attempts (the first try plus four
 * 429 retries), then stays failed with the rate-limit message and remains
 * retryable by hand.
 */

/** The total lookup attempt bound per row: the first try plus four retries. */
export const LOOKUP_MAX_ATTEMPTS = 5;

/** The shared cooldown window a 429 opens, in milliseconds. */
export interface LookupQueueOptions {
	/** Milliseconds the queue waits between a 429 and its retry, computed
	 *  from the 0-based attempt index. The page reads this when it
	 *  schedules the retry so the delay is testable in isolation. */
	backoffMs: (attempt: number) => number;
	/** Milliseconds the queue sleeps before resuming admission. Injected
	 *  for tests; defaults to the real timer. */
	sleep: (ms: number) => Promise<void>;
	/** Jitter fraction (0..1) of the base delay, applied on 429 retries. */
	jitter?: number;
	/** The queue's clock. Injected for tests; defaults to performance.now. */
	now?: () => number;
}

export interface LookupQueue {
	/** The row's current 429 attempt count (0 = first attempt). */
	attemptsOf(id: number): number;
	/** A row is in flight: the queue holds its slot. Returns false when
	 *  the id is unknown or already counted. */
	track(id: number): boolean;
	/** Registers the callback the queue runs when a QUEUED row is finally
	 *  admitted (the page's lookup for that row). The callback is stored
	 *  per id and runs at admission, not at track time. */
	onAdmit(id: number, start: () => void): void;
	/** A 429 landed: pause admission and retry the row after the delay.
	 *  Returns false once the row's attempt limit is reached (the row
	 *  stays failed and retryable by hand). */
	pauseFor(id: number, retryAfterMs?: number): boolean;
	/** The row completed (success or a non-429 failure): release its slot
	 *  and admit the next queued row. */
	settle(id: number): void;
	/** A retry (manual or the page's requeue) re-admits the row. */
	requeue(id: number): boolean;
	/** The row left the queue entirely: its slot, its paused wait, its
	 *  waiting entry, and its registered start callback are all dropped,
	 *  and the freed slot admits the next queued row. Unlike `settle` (a
	 *  paused row keeps its wait and attempt count) or `requeue` (which
	 *  re-admits), a cancelled row is gone: a later `settle` or `requeue`
	 *  is a no-op. Use it when a manual action supersedes the row's queued
	 *  lookup so the paused auto-retry cannot fire later and overwrite what
	 *  the manual action set. The page's selected-record retry cancels the
	 *  row's old bookkeeping, then requeues it through the admission path
	 *  (onAdmit + requeue) so a burst of selected-row retries cannot bypass
	 *  the three-wide cap; the re-fetch's selectResult settles the slot when
	 *  it completes, so no slot leaks. */
	cancel(id: number): void;
	/** The row no longer exists (removed, or a reload pruned it). */
	forget(id: number): void;
	/** How many lookups may run right now. */
	inFlight(): number;
	/** How many rows are queued for admission. */
	queued(): number;
	/** The shared delay the last 429 produced, for the UI and tests. */
	lastDelayMs(): number | null;
	/** Drop all state (a page reload rebuilds the queue). */
	reset(): void;
}

const DEFAULT_JITTER = 0.25;
const MAX_RETRY_AFTER_MS = 60_000;
const BACKOFF_CAP_MS = 8_000;

/** The bounded exponential backoff: 500 ms doubled per attempt, capped. */
export function defaultBackoffMs(attempt: number): number {
	return Math.min(500 * 2 ** attempt, BACKOFF_CAP_MS);
}

/**
 * The render order for a list of rows: ready rows first, then loading,
 * then pending, then failed, each group keeping its input order. The
 * underlying list is never reordered; the caller renders a derived copy.
 * A row's state predicate decides its group (the page passes its row
 * state classifier), so the view and the progress counts stay in step.
 */
export function orderRows<T>(rows: readonly T[], stateOf: (row: T) => string): T[] {
	const rank: Record<string, number> = { ready: 0, loading: 1, pending: 2, failed: 3 };
	// Decorate-sort-undecorate: the comparator stays O(1) and the
	// within-group order is exactly the input order.
	return [...rows]
		.map((row, i) => ({ row, i }))
		.sort((a, b) => {
			const ra = rank[stateOf(a.row)] ?? 4;
			const rb = rank[stateOf(b.row)] ?? 4;
			if (ra !== rb) return ra - rb;
			return a.i - b.i;
		})
		.map((entry) => entry.row);
}

/**
 * Creates the queue. `concurrency` is fixed at construction; the page
 * passes LOOKUP_CONCURRENCY. `sleep` runs the cooldown window; tests
 * inject a fake-timer-backed sleep. `now` provides the cooldown clock.
 */
export function createLookupQueue(
	concurrency: number,
	options: LookupQueueOptions
): LookupQueue {
	const jitter = options.jitter ?? DEFAULT_JITTER;
	const now = options.now ?? (() => performance.now());
	const backoffMs = options.backoffMs;
	const sleep = options.sleep;
	/** Rows in flight (one entry per admitted run). */
	const inFlight = new Set<number>();
	/** Rows waiting for a free slot, in admission order. */
	const waiting: number[] = [];
	/** The page's lookup callback per queued row, run at admission. */
	const starts = new Map<number, () => void>();
	/** Rows paused by a 429, waiting for the shared cooldown. */
	const paused: number[] = [];
	/** The shared cooldown deadline, or null while admission is open. */
	let cooldownUntil: number | null = null;
	/** The delay the last 429 produced, for the UI and tests. */
	let lastDelay: number | null = null;
	/** The 429 attempt count per row. */
	const attempts = new Map<number, number>();

	/** The bounded backoff for an attempt, with jitter. */
	function delayFor(attempt: number): number {
		const base = backoffMs(attempt);
		const jittered = base * jitter;
		return Math.round(base - jittered + Math.random() * jittered * 2);
	}

	function releaseSlot(id: number) {
		inFlight.delete(id);
	}

	/** Admit queued (and cooldown-expired) rows while a slot is free. An
	 *  admitted row's registered start callback runs (the page's lookup
	 *  for that row); the entry is consumed so a later settle or requeue
	 *  never fires it twice. */
	function drain() {
		if (cooldownUntil !== null) {
			// A 429 pauses ALL admission until the shared cooldown
			// expires. Admitting a waiting row here would keep the
			// upstream burst going through the window the 429 opened.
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
				const start = starts.get(id);
				starts.delete(id);
				start?.();
			}
		}
		while (waiting.length > 0 && inFlight.size < concurrency) {
			const id = waiting.shift()!;
			inFlight.add(id);
			const start = starts.get(id);
			starts.delete(id);
			start?.();
		}
	}

	return {
		attemptsOf(id: number): number {
			return attempts.get(id) ?? 0;
		},
		track(id: number): boolean {
			// A row already in flight (or waiting) is never counted twice.
			// A row PAUSED by a 429 keeps its paused slot: the retry
			// re-entry must not take a second slot while the row waits.
			if (inFlight.has(id) || waiting.includes(id) || paused.includes(id)) return false;
			// Admission is open only when no cooldown runs: a 429 pauses
			// ALL admission until the shared window expires, so a row
			// tracked mid-cooldown waits with the rest instead of
			// starting immediately and keeping the upstream burst going.
			if (cooldownUntil !== null && now() < cooldownUntil) {
				waiting.push(id);
				return false;
			}
			if (inFlight.size < concurrency) {
				inFlight.add(id);
				return true;
			}
			waiting.push(id);
			return false;
		},
		onAdmit(id: number, start: () => void): void {
			// The callback belongs to the CURRENT queued entry only: a
			// row that left the queue (settled, forgotten, or re-queued)
			// must not fire a stale start.
			starts.set(id, start);
		},
		pauseFor(id: number, retryAfterMs?: number): boolean {
			const current = attempts.get(id) ?? 0;
			if (current >= LOOKUP_MAX_ATTEMPTS - 1) {
				// The attempt limit is reached: the row stays failed with
				// the rate-limit message and the operator retries by hand.
				// The terminal attempt still holds its slot; release it so
				// the row can be retried and a queued lookup can run.
				// The shared cooldown still opens: the limit ends THIS
				// row's retries, not the queue's admission pause, so a
				// waiting row must not start before the Retry-After
				// deadline the terminal 429 named.
				const delay =
					retryAfterMs != null && retryAfterMs > 0
						? Math.min(retryAfterMs, MAX_RETRY_AFTER_MS)
						: delayFor(current);
				lastDelay = delay;
				if (cooldownUntil === null || delay > cooldownUntil - now()) {
					cooldownUntil = now() + delay;
					const deadline = cooldownUntil;
					void sleep(delay).then(() => {
						if (cooldownUntil === deadline) drain();
					});
				}
				releaseSlot(id);
				drain();
				return false;
			}
			attempts.set(id, current + 1);
			const delay =
				retryAfterMs != null && retryAfterMs > 0
					? Math.min(retryAfterMs, MAX_RETRY_AFTER_MS)
					: delayFor(current);
			lastDelay = delay;
			// A shared cooldown: one 429 pauses admission for the whole
			// queue, and a later 429 extends the window when it is longer
			// than the time left. The row leaves flight for the wait; the
			// freed slot may admit a QUEUED row (not a paused one:
			// admission stays closed until the cooldown expires), so the
			// cooldown must be set BEFORE the drain.
			if (cooldownUntil === null || delay > cooldownUntil - now()) {
				cooldownUntil = now() + delay;
				const deadline = cooldownUntil;
				void sleep(delay).then(() => {
					if (cooldownUntil === deadline) drain();
				});
			}
			if (!paused.includes(id)) paused.push(id);
			releaseSlot(id);
			drain();
			return true;
		},
		settle(id: number): void {
			// A row paused by a 429 is NOT in flight: its slot is already
			// released and its attempt count must survive until the retry
			// (or the manual retry) resets it. A stale settle from a
			// superseded run must not clear the wait's count.
			if (paused.includes(id)) return;
			attempts.set(id, 0);
			if (!inFlight.has(id)) return;
			releaseSlot(id);
			drain();
		},
		requeue(id: number): boolean {
			attempts.set(id, 0);
			if (inFlight.has(id)) return false;
			// A manual retry replaces the row's paused auto-retry: leave
			// the paused queue first, or the cooldown drain would admit
			// the same row twice.
			const pi = paused.indexOf(id);
			if (pi >= 0) paused.splice(pi, 1);
			if (!waiting.includes(id)) waiting.push(id);
			drain();
			return true;
		},
		cancel(id: number): void {
			// A cancelled row leaves every collection AND its start
			// callback, so a cooldown drain that admits the row later runs
			// nothing. settle() keeps a paused row's wait and count; forget()
			// drops the bookkeeping without draining a freed slot. Cancel
			// releases the slot first, then drains, so the next queued row
			// is admitted.
			attempts.delete(id);
			starts.delete(id);
			inFlight.delete(id);
			const wi = waiting.indexOf(id);
			if (wi >= 0) waiting.splice(wi, 1);
			const pi = paused.indexOf(id);
			if (pi >= 0) paused.splice(pi, 1);
			drain();
		},
		forget(id: number): void {
			attempts.delete(id);
			starts.delete(id);
			inFlight.delete(id);
			const wi = waiting.indexOf(id);
			if (wi >= 0) waiting.splice(wi, 1);
			const pi = paused.indexOf(id);
			if (pi >= 0) paused.splice(pi, 1);
		},
		inFlight(): number {
			return inFlight.size;
		},
		queued(): number {
			return waiting.length + paused.length;
		},
		lastDelayMs(): number | null {
			return lastDelay;
		},
		reset(): void {
			inFlight.clear();
			waiting.length = 0;
			paused.length = 0;
			attempts.clear();
			starts.clear();
			cooldownUntil = null;
			lastDelay = null;
		}
	};
}