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

/** The token one admission holds. An admission is identified by its token,
 *  never by the row id alone: a superseded run releases ONLY the admission
 *  it was admitted under, so a re-admitted row's new admission survives. */
export type LookupAdmission = symbol;

export interface LookupQueue {
	/** The row's current 429 attempt count (0 = first attempt). */
	attemptsOf(id: number): number;
	/** A row is in flight: the queue holds its slot. Returns false when
	 *  the id is unknown or already counted. The admission's ownership
	 *  token comes back with it: the caller holds it and passes it to the
	 *  release paths, so a superseded run can release only its own
	 *  admission. */
	track(id: number): LookupAdmission | null;
	/** Registers the callback the queue runs when a QUEUED row is finally
	 *  admitted (the page's lookup for that row). The callback is stored
	 *  per id and runs at admission, not at track time. The callback is
	 *  handed the admission's ownership token, so the run it starts can
	 *  release exactly that admission. */
	onAdmit(id: number, start: (admission: LookupAdmission) => void): void;
	/** A 429 landed: pause admission and retry the row after the delay.
	 *  The row's own admission token (the run that recorded the 429) is
	 *  released; the paused wait keeps the row's attempt count. Returns
	 *  false once the row's attempt limit is reached (the row stays failed
	 *  and retryable by hand), and ALSO when the admission token no longer
	 *  holds the row's admission (a removed or superseded run): a 429 from
	 *  a run the queue no longer owns changes nothing. */
	pauseFor(id: number, admission: LookupAdmission, retryAfterMs?: number): boolean;
	/** The row completed (success or a non-429 failure): release the slot
	 *  the given admission holds and admit the next queued row. A token
	 *  that no longer holds its admission (a superseded run, a re-admitted
	 *  row) releases nothing: the newer admission's slot survives. */
	settle(admission: LookupAdmission): void;
	/** A retry (manual or the page's requeue) re-admits the row. Returns
	 *  the new admission's ownership token, or null when the row is already
	 *  in flight (its existing admission keeps the slot). */
	requeue(id: number): LookupAdmission | null;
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
	/** The row no longer exists (removed, or a reload pruned it). Its
	 *  slot, paused wait, waiting entry, and start callback are dropped
	 *  and the freed slot admits the next queued row (like `cancel`, the
	 *  row is simply gone: a later `settle` or `requeue` is a no-op). */
	forget(id: number): void;
	/** How many lookups may run right now. */
	inFlight(): number;
	/** How many rows are queued for admission. */
	queued(): number;
	/** The shared delay the last 429 produced, for the UI and tests. */
	lastDelayMs(): number | null;
	/** The shared cooldown deadline in `now()` clock units, or null while
	 *  admission is open. A row's countdown must use this, not its own
	 *  response delay: a later 429 can extend the shared window past the
	 *  deadline this row's own delay computed, and the row must not promise
	 *  an imminent retry the queue cannot yet admit. */
	cooldownDeadlineMs(): number | null;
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
	/** Rows in flight, keyed by the admitted run's ownership token: one
	 *  entry per admitted run, so a superseded run releases only its own
	 *  admission (a re-admitted row's new token holds its own slot). */
	const inFlight = new Map<LookupAdmission, number>();
	/** Rows waiting for a free slot, in admission order. */
	const waiting: number[] = [];
	/** The page's lookup callback per queued row, run at admission. */
	const starts = new Map<number, (admission: LookupAdmission) => void>();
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

	/** Release the slot one admission holds. A token that no longer holds
	 *  its admission releases nothing. */
	function releaseAdmission(admission: LookupAdmission) {
		inFlight.delete(admission);
	}

	/** The admission a row holds right now, or undefined when it holds none. */
	function admittedFor(id: number): LookupAdmission | undefined {
		for (const [admission, rowId] of inFlight) {
			if (rowId === id) return admission;
		}
		return undefined;
	}

	/** Admit queued (and cooldown-expired) rows while a slot is free. An
	 *  admitted row's registered start callback runs (the page's lookup
	 *  for that row); the entry is consumed so a later settle or requeue
	 *  never fires it twice. PAUSED 429 retries are served BEFORE waiting
	 *  rows on every open drain: a fresh direct admission must not jump
	 *  ahead of a row already waiting for its retry, and a drain that runs
	 *  after the deadline passes (track() took the last free slot before
	 *  the timer callback) must still admit the paused row. */
	function drain() {
		if (cooldownUntil !== null && now() < cooldownUntil) {
			// A 429 pauses ALL admission until the shared cooldown
			// expires. Admitting a waiting row here would keep the
			// upstream burst going through the window the 429 opened.
			// A real timer can fire just before the clock reaches its
			// deadline. Reschedule for the remaining window instead of
			// returning with no wake-up, which would strand every
			// paused row.
			const remaining = Math.max(1, Math.ceil(cooldownUntil - now()));
			void sleep(remaining).then(() => drain());
			return;
		}
		// The deadline passed (or never ran): admission is open. Clear the
		// marker first — the paused loop below must not re-enter the
		// cooldown branch — then serve the paused retries, then the rows
		// that are only waiting for a slot.
		cooldownUntil = null;
		while (paused.length > 0 && inFlight.size < concurrency) {
			const id = paused.shift()!;
			const admission = Symbol(id);
			inFlight.set(admission, id);
			const start = starts.get(id);
			starts.delete(id);
			start?.(admission);
		}
		while (waiting.length > 0 && inFlight.size < concurrency) {
			const id = waiting.shift()!;
			const admission = Symbol(id);
			inFlight.set(admission, id);
			const start = starts.get(id);
			starts.delete(id);
			start?.(admission);
		}
	}

	return {
		attemptsOf(id: number): number {
			return attempts.get(id) ?? 0;
		},
		track(id: number): LookupAdmission | null {
			// A row already in flight (or waiting) is never counted twice.
			// A row PAUSED by a 429 keeps its paused slot: the retry
			// re-entry must not take a second slot while the row waits.
			if (admittedFor(id) !== undefined || waiting.includes(id) || paused.includes(id)) {
				return null;
			}
			// Admission is open only when no cooldown runs: a 429 pauses
			// ALL admission until the shared window expires, so a row
			// tracked mid-cooldown waits with the rest instead of
			// starting immediately and keeping the upstream burst going.
			if (cooldownUntil !== null && now() < cooldownUntil) {
				waiting.push(id);
				return null;
			}
			// A direct admission must not jump ahead of the paused 429
			// retries: while any row waits in the paused queue, the new
			// row waits too, and the next open drain serves the retries
			// first. (Without this, a track() landing after the deadline
			// passed but before the timer callback would take the free
			// slot and the paused retry would never be admitted.)
			if (paused.length > 0 || inFlight.size >= concurrency) {
				waiting.push(id);
				return null;
			}
			const admission = Symbol(id);
			inFlight.set(admission, id);
			return admission;
		},
		onAdmit(id: number, start: (admission: LookupAdmission) => void): void {
			// The callback belongs to the CURRENT queued entry only: a
			// row that left the queue (settled, forgotten, or re-queued)
			// must not fire a stale start.
			starts.set(id, start);
		},
		pauseFor(id: number, admission: LookupAdmission, retryAfterMs?: number): boolean {
			// OWNERSHIP first: the 429 must come from the run the admission
			// token holds. A removed row's forget() releases its admission
			// without changing the row object's seq, so a 429 from its
			// outstanding request can still pass the page's generation
			// check; without this guard that removed row reopens the shared
			// cooldown, enters the paused queue, and (when a newer
			// admission holds the same id) alters the newer run's retry
			// count. A token that no longer holds its admission changes no
			// retry state. It still releases whatever it holds, though: if
			// a newer admission for the same id is still in flight, that
			// token is the one this row's slot is keyed by — a settle of
			// the stale run's token would release nothing and the slot
			// would leak (the row would never be admitted again).
			if (!inFlight.has(admission) || inFlight.get(admission) !== id) {
				releaseAdmission(admission);
				drain();
				return false;
			}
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
				releaseAdmission(admission);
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
			releaseAdmission(admission);
			drain();
			return true;
		},
		settle(admission: LookupAdmission): void {
			// Release ONLY the admission the token holds. A superseded run
			// (its token no longer in the map) releases nothing, so a
			// re-admitted row's newer admission keeps its slot; a settled
			// row's token is gone too, so a later settle is a no-op. The
			// row's attempt count resets when its own admission settles —
			// a stale settle never touches it.
			const id = inFlight.get(admission);
			if (id === undefined) return;
			inFlight.delete(admission);
			attempts.set(id, 0);
			drain();
		},
		requeue(id: number): LookupAdmission | null {
			if (admittedFor(id) !== undefined) return null;
			// A manual retry replaces the row's paused auto-retry: leave
			// the paused queue first, or the cooldown drain would admit
			// the same row twice. A manual retry clears the row's 429
			// attempt count (the page contract: "A manual retry clears the
			// row's 429 attempt count"), so the operator's click always
			// restarts the attempt cycle — whether the row is admitted
			// now (spare capacity) or QUEUES behind a full cap / an open
			// cooldown. Gating the reset on admission would leave a
			// queued manual retry at the limit, making its first 429
			// terminal and contradicting the page's manual-retry contract.
			const pi = paused.indexOf(id);
			if (pi >= 0) paused.splice(pi, 1);
			if (!waiting.includes(id)) waiting.push(id);
			attempts.set(id, 0);
			drain();
			// The row was admitted inside this call's drain (spare
			// capacity): hand the caller the admission's token so the
			// re-fetch releases exactly that admission. When it queued
			// (cap full or cooldown open), the token arrives with the
			// admission callback instead.
			return admittedFor(id) ?? null;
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
			for (const [admission, rowId] of inFlight) {
				if (rowId === id) inFlight.delete(admission);
			}
			const wi = waiting.indexOf(id);
			if (wi >= 0) waiting.splice(wi, 1);
			const pi = paused.indexOf(id);
			if (pi >= 0) paused.splice(pi, 1);
			drain();
		},
		forget(id: number): void {
			attempts.delete(id);
			starts.delete(id);
			for (const [admission, rowId] of inFlight) {
				if (rowId === id) inFlight.delete(admission);
			}
			const wi = waiting.indexOf(id);
			if (wi >= 0) waiting.splice(wi, 1);
			const pi = paused.indexOf(id);
			if (pi >= 0) paused.splice(pi, 1);
			// The removed row held no slot: release it and DRAIN, so a
			// waiting row is admitted. A settle of the removed row's old
			// admission is a no-op (its token is gone), so without this
			// drain a row that forgot the last running admission would
			// leave the waiting row queued indefinitely.
			drain();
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
		cooldownDeadlineMs(): number | null {
			return cooldownUntil;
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