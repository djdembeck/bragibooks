import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
	createLookupQueue,

	defaultBackoffMs,
	LOOKUP_MAX_ATTEMPTS
} from '../lookupQueue';

describe('lookupQueue', () => {
	beforeEach(() => {
		vi.useFakeTimers();
	});

	afterEach(() => {
		vi.useRealTimers();
	});

	/** A queue with a controlled clock: now() reads the fake timer's
	 *  millis, and sleep() is a real setTimeout the fake timers drive. */
	function makeQueue(concurrency = 3) {
		return createLookupQueue(concurrency, {
			backoffMs: defaultBackoffMs,
			sleep: (ms) => {
				const { promise, resolve } = Promise.withResolvers<void>();
				setTimeout(resolve, ms);
				return promise;
			},
			now: () => Date.now()
		});
	}

	it('admits at most `concurrency` lookups at once', () => {
		const q = makeQueue(3);
		expect(q.track(1)).not.toBeNull();
		expect(q.track(2)).not.toBeNull();
		expect(q.track(3)).not.toBeNull();
		// The fourth waits: track still records the row, but the queue
		// reports it queued, not in flight.
		q.track(4);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(1);
	});

	it('never enqueues a row already in flight twice', () => {
		const q = makeQueue(3);
		const a7 = q.track(7);
		expect(a7).not.toBeNull();
		expect(q.track(7)).toBeNull(); // already counted
		expect(q.inFlight()).toBe(1);
		q.settle(a7!);
		expect(q.inFlight()).toBe(0);
	});

	it('a fourth lookup waits until a slot frees', () => {
		const q = makeQueue(3);
		q.track(1);
		const a2 = q.track(2);
		q.track(3);
		q.track(4);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(1);
		q.settle(a2!); // slot frees; the queued row is admitted
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
	});

	it('a 429 pauses admission, honors Retry-After, and resumes', async () => {
		const q = makeQueue(3);
		const a1 = q.track(1)!;
		q.track(2);
		const a3 = q.track(3);
		q.track(4); // queued behind the cap
		// One of the in-flight rows completes first (its slot frees).
		q.settle(a3!);
		// Row 1 hits a 429 with Retry-After: 5 seconds. The freed slot
		// admits the queued row 4, then the 429 pauses admission: the
		// paused row 1 waits for the shared cooldown.
		expect(q.pauseFor(1, a1, 5000)).toBe(true);
		expect(q.lastDelayMs()).toBe(5000);
		expect(q.inFlight()).toBe(2);
		expect(q.queued()).toBe(1);
		// After the delay, admission resumes and the paused row retries.
		await vi.advanceTimersByTimeAsync(5000);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
		expect(q.attemptsOf(1)).toBe(1);
	});

	it('exponential backoff and jitter are bounded', () => {
		// The default backoff doubles from 500 ms and caps at 8 s.
		expect(defaultBackoffMs(0)).toBe(500);
		expect(defaultBackoffMs(1)).toBe(1000);
		expect(defaultBackoffMs(2)).toBe(2000);
		expect(defaultBackoffMs(3)).toBe(4000);
		expect(defaultBackoffMs(4)).toBe(8000);
		expect(defaultBackoffMs(5)).toBe(8000); // capped
		expect(defaultBackoffMs(10)).toBe(8000);
		// A 429 without Retry-After uses the bounded backoff, and the
		// jitter keeps the delay within ±25% of the base.
		const q = makeQueue(3);
		const a9 = q.track(9);
		expect(q.pauseFor(9, a9!)).toBe(true);
		const delay = q.lastDelayMs()!;
		expect(delay).toBeGreaterThanOrEqual(500 * 0.75);
		expect(delay).toBeLessThanOrEqual(500 * 1.25);
	});

	it('a row stops retrying after the attempt limit and remains retryable', async () => {
		const q = makeQueue(3);
		// The initial try plus four retries: five total attempts. Each
		// pauseFor releases the run's own admission and pushes the row
		// into paused; the cooldown drain re-admits it with a fresh token
		// handed to the start callback. The AUTO-retry path (pauseFor +
		// cooldown drain) does NOT reset the count: only a manual requeue
		// does (G4). The loop therefore drives the auto-retry path, never
		// calling requeue, so the count accumulates to the limit.
		let a5: symbol = q.track(5)!;
		let next: symbol | null = null;
		for (let i = 1; i < LOOKUP_MAX_ATTEMPTS; i++) {
			expect(q.pauseFor(5, a5, 1000)).toBe(true);
			expect(q.attemptsOf(5)).toBe(i);
			// The drain consumes the start callback, so each re-admission
			// registers a fresh one to carry its token.
			next = null;
			q.onAdmit(5, (token) => {
				next = token;
			});
			// The row is PAUSED (not waiting): the cooldown drain admits
			// it when the window expires, WITHOUT requeue (requeue is the
			// manual path and resets the count). Advance past the cooldown
			// so the drain re-admits the paused row.
			await vi.advanceTimersByTimeAsync(1000);
			expect(next).not.toBeNull();
			a5 = next!;
		}
		// The next 429 is refused: the row stays failed with the rate-limit
		// message and the operator retries by hand.
		expect(q.pauseFor(5, a5, 1000)).toBe(false);
		expect(q.attemptsOf(5)).toBe(LOOKUP_MAX_ATTEMPTS - 1);
		// A manual retry re-admits the row once the terminal cooldown
		// expires: the requeue queues it, the drain admits it, and the
		// start callback carries the fresh token. The terminal pauseFor
		// consumed the previous callback, so register a fresh one.
		next = null;
		q.onAdmit(5, (token) => {
			next = token;
		});
		q.requeue(5);
		await vi.advanceTimersByTimeAsync(1000);
		expect(next).not.toBeNull();
		// A manual retry RESETS the attempt count (the page contract: "A
		// manual retry clears the row's 429 attempt count"), whether the
		// row is admitted now or queued behind the cooldown. The requeue
		// queued the row (the terminal cooldown was still open), so the
		// reset happens at requeue time, not at admission.
		expect(q.attemptsOf(5)).toBe(0);
		// The row is retryable again: a fresh 429 pauses it once more,
		// counting against the RESET budget (not the exhausted one).
		expect(q.pauseFor(5, next!, 1000)).toBe(true);
		expect(q.attemptsOf(5)).toBe(1);
	});

	it('a superseded run releases only its own admission, not a newer one', () => {
		// The slot-release race from the review: settle releases by the
		// admission's OWN ownership token. A stale run whose admission was
		// already released (a manual pick cancelled the row, then the
		// retry re-admitted it) must release NOTHING — the newer
		// admission's slot survives and the concurrency cap holds.
		const q = makeQueue(3);
		const aOld = q.track(5)!; // the OLD run's admission
		q.track(6);
		q.track(7);
		// The OLD run completes normally and releases its own slot.
		q.settle(aOld);
		expect(q.inFlight()).toBe(2);
		// The row is re-admitted (the retry's admission is aNew) and a
		// third row waits behind the cap.
		const aNew = q.track(5)!;
		expect(aNew).not.toBeNull();
		expect(q.inFlight()).toBe(3);
		q.track(8);
		expect(q.queued()).toBe(1);
		// A stale settle of the OLD token (already released) releases
		// NOTHING: aNew's slot survives and row 8 keeps waiting.
		q.settle(aOld);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(1);
		// Only aNew can release the row's slot: releasing it frees capacity
		// and the drain admits the waiting row 8.
		q.settle(aNew);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0); // row 8 is admitted now
	});

	it('forgetting a row releases its bookkeeping', () => {
		const q = makeQueue(3);
		q.track(1);
		q.track(2);
		q.track(3);
		q.track(4);
		q.forget(2);
		expect(q.inFlight()).toBe(2);
		expect(q.queued()).toBe(1);
		q.forget(4);
		expect(q.queued()).toBe(0);
	});

	it('cancel drops a paused row, its wait, and its start callback', async () => {
		// A paused row keeps its wait and attempt count through settle();
		// cancel must remove it from paused AND drop its registered start,
		// so the cooldown drain runs nothing when it expires.
		let started = 0;
		const q = makeQueue(3);
		const a1 = q.track(1);
		q.onAdmit(1, () => {
			started += 1;
		});
		expect(q.pauseFor(1, a1!, 5000)).toBe(true);
		expect(q.queued()).toBe(1); // the row waits in paused
		q.cancel(1);
		expect(q.queued()).toBe(0);
		expect(q.inFlight()).toBe(0);
		expect(q.attemptsOf(1)).toBe(0);
		// The cooldown expires: the drain admits nothing for the cancelled
		// row, so its start callback never runs.
		await vi.advanceTimersByTimeAsync(5000);
		expect(started).toBe(0);
		// A later settle of the row's old token is a no-op: the row is gone
		// from every collection.
		q.settle(a1!);
		expect(q.queued()).toBe(0);
		expect(q.inFlight()).toBe(0);
	});

	it('cancel releases the slot and admits the next queued row', () => {
		const q = makeQueue(3);
		q.track(1);
		q.track(2);
		q.track(3);
		q.track(4); // queued behind the cap
		expect(q.queued()).toBe(1);
		q.cancel(2);
		// The freed slot admits the queued row: the queue stays at the cap.
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
	});

	it('a row tracked during a cooldown waits instead of starting immediately', async () => {
		// A 429 pauses ALL admission until the shared window expires. A
		// row tracked mid-cooldown has free capacity (inFlight < cap) but
		// must wait with the rest — starting it immediately would keep the
		// upstream burst going through the window the 429 opened.
		let started = 0;
		const q = makeQueue(3);
		const a1 = q.track(1)!;
		const a2 = q.track(2)!;
		q.track(3);
		expect(q.pauseFor(1, a1, 5000)).toBe(true); // pauses admission, frees slot 1
		q.track(4); // mid-cooldown: capacity exists, admission is closed
		expect(q.queued()).toBe(2); // 4 waits; 1 is paused
		expect(q.inFlight()).toBe(2); // 4 did NOT take a slot
		// After the cooldown, the queued row is admitted and runs.
		await vi.advanceTimersByTimeAsync(5000);
		q.onAdmit(4, () => {
			started += 1;
		});
		q.settle(a2!);
		expect(started).toBe(1);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
	});

	it('a terminal attempt still opens the shared cooldown', async () => {
		// The attempt limit ends the failed row's retries, not the queue's
		// admission pause: a 5th 429 releases the slot but a waiting row
		// must not start before the response's Retry-After deadline.
		const q = makeQueue(3);
		const a1 = q.track(1)!;
		q.track(2);
		q.track(3);
		q.track(4); // queued behind the cap
		// Exhaust row 1's attempt budget: four 429s, the fifth is terminal.
		// Each pauseFor pushes the row into paused and frees its slot; the
		// drain during the window admits nothing (cooldown open), so the
		// row stays paused with its token untouched.
		for (let i = 1; i < LOOKUP_MAX_ATTEMPTS; i++) {
			expect(q.pauseFor(1, a1, 5000)).toBe(true);
			expect(q.attemptsOf(1)).toBe(i);
		}
		// Row 4 still waits: admission stayed closed through the window.
		expect(q.queued()).toBe(2); // row 1 paused + row 4 waiting
		expect(q.inFlight()).toBe(2);
		// The terminal 429: the attempt limit refuses the retry, but the
		// response's Retry-After still opens the shared cooldown — the
		// released slot does NOT admit the waiting row immediately.
		expect(q.pauseFor(1, a1, 5000)).toBe(false);
		expect(q.queued()).toBe(2);
		expect(q.inFlight()).toBe(2);
		// After the terminal cooldown expires, the waiting row runs.
		await vi.advanceTimersByTimeAsync(5000);
		expect(q.queued()).toBe(1); // row 1 stays paused (terminal, retry refused)
		expect(q.inFlight()).toBe(3);
	});
});