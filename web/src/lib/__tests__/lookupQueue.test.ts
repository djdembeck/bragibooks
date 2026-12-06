import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
	createLookupQueue,
	orderRows,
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
		expect(q.track(1)).toBe(true);
		expect(q.track(2)).toBe(true);
		expect(q.track(3)).toBe(true);
		// The fourth waits: track still records the row, but the queue
		// reports it queued, not in flight.
		q.track(4);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(1);
	});

	it('never enqueues a row already in flight twice', () => {
		const q = makeQueue(3);
		expect(q.track(7)).toBe(true);
		expect(q.track(7)).toBe(false); // already counted
		expect(q.inFlight()).toBe(1);
		q.settle(7);
		expect(q.inFlight()).toBe(0);
	});

	it('a fourth lookup waits until a slot frees', () => {
		const q = makeQueue(3);
		q.track(1);
		q.track(2);
		q.track(3);
		q.track(4);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(1);
		q.settle(2); // slot frees; the queued row is admitted
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
	});

	it('a 429 pauses admission, honors Retry-After, and resumes', async () => {
		const q = makeQueue(3);
		q.track(1);
		q.track(2);
		q.track(3);
		q.track(4); // queued behind the cap
		// One of the in-flight rows completes first (its slot frees).
		q.settle(3);
		// Row 1 hits a 429 with Retry-After: 5 seconds. The freed slot
		// admits the queued row 4, then the 429 pauses admission: the
		// paused row 1 waits for the shared cooldown.
		expect(q.pauseFor(1, 5000)).toBe(true);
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
		q.track(9);
		expect(q.pauseFor(9)).toBe(true);
		const delay = q.lastDelayMs()!;
		expect(delay).toBeGreaterThanOrEqual(500 * 0.75);
		expect(delay).toBeLessThanOrEqual(500 * 1.25);
	});

	it('a row stops retrying after the attempt limit and remains retryable', () => {
		const q = makeQueue(3);
		q.track(5);
		// The initial try plus four retries: five total attempts.
		for (let i = 1; i < LOOKUP_MAX_ATTEMPTS; i++) {
			expect(q.pauseFor(5, 1000)).toBe(true);
			expect(q.attemptsOf(5)).toBe(i);
		}
		// The next 429 is refused: the row stays failed with the rate-limit
		// message and the operator retries by hand.
		expect(q.pauseFor(5, 1000)).toBe(false);
		expect(q.attemptsOf(5)).toBe(LOOKUP_MAX_ATTEMPTS - 1);
		// A manual retry resets the count and re-admits the row.
		q.settle(5);
		expect(q.requeue(5)).toBe(true);
		expect(q.attemptsOf(5)).toBe(0);
		q.settle(5);
		expect(q.pauseFor(5, 1000)).toBe(true);
		expect(q.attemptsOf(5)).toBe(1);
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
		q.track(1);
		q.onAdmit(1, () => {
			started += 1;
		});
		expect(q.pauseFor(1, 5000)).toBe(true);
		expect(q.queued()).toBe(1); // the row waits in paused
		q.cancel(1);
		expect(q.queued()).toBe(0);
		expect(q.inFlight()).toBe(0);
		expect(q.attemptsOf(1)).toBe(0);
		// The cooldown expires: the drain admits nothing for the cancelled
		// row, so its start callback never runs.
		await vi.advanceTimersByTimeAsync(5000);
		expect(started).toBe(0);
		// A later settle is a no-op: the row is gone from every collection.
		q.settle(1);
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
		q.track(1);
		q.track(2);
		q.track(3);
		expect(q.pauseFor(1, 5000)).toBe(true); // pauses admission, frees slot 1
		q.track(4); // mid-cooldown: capacity exists, admission is closed
		expect(q.queued()).toBe(2); // 4 waits; 1 is paused
		expect(q.inFlight()).toBe(2); // 4 did NOT take a slot
		// After the cooldown, the queued row is admitted and runs.
		await vi.advanceTimersByTimeAsync(5000);
		q.onAdmit(4, () => {
			started += 1;
		});
		q.settle(2);
		expect(started).toBe(1);
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
	});

	it('a terminal attempt still opens the shared cooldown', async () => {
		// The attempt limit ends the failed row's retries, not the queue's
		// admission pause: a 5th 429 releases the slot but a waiting row
		// must not start before the response's Retry-After deadline.
		const q = makeQueue(3);
		q.track(1);
		q.track(2);
		q.track(3);
		q.track(4); // queued behind the cap
		// Exhaust row 1's attempt budget: four 429s, the fifth is terminal.
		// Each pauseFor pushes the row into paused and frees its slot; the
		// drain during the window admits nothing (cooldown open).
		for (let i = 1; i < LOOKUP_MAX_ATTEMPTS; i++) {
			expect(q.pauseFor(1, 5000)).toBe(true);
		}
		// Row 4 still waits: admission stayed closed through the window.
		expect(q.queued()).toBe(2); // row 1 paused + row 4 waiting
		expect(q.inFlight()).toBe(2);
		// The terminal 429: the attempt limit refuses the retry, but the
		// response's Retry-After still opens the shared cooldown — the
		// released slot does NOT admit the waiting row immediately.
		expect(q.pauseFor(1, 5000)).toBe(false);
		expect(q.queued()).toBe(2);
		expect(q.inFlight()).toBe(2);
		// After the terminal cooldown expires, the waiting row runs.
		await vi.advanceTimersByTimeAsync(5000);
		expect(q.queued()).toBe(1); // row 1 stays paused (terminal, retry refused)
		expect(q.inFlight()).toBe(3);
	});
});

describe('orderRows', () => {
	it('renders ready rows above loading and pending, failed last', () => {
		const rows = [
			{ id: 1, state: 'failed' },
			{ id: 2, state: 'pending' },
			{ id: 3, state: 'loading' },
			{ id: 4, state: 'ready' },
			{ id: 5, state: 'loading' },
			{ id: 6, state: 'ready' }
		];
		const ordered = orderRows(rows, (r) => r.state);
		expect(ordered.map((r) => r.id)).toEqual([4, 6, 3, 5, 2, 1]);
		// The underlying list is never reordered.
		expect(rows.map((r) => r.id)).toEqual([1, 2, 3, 4, 5, 6]);
	});

	it('keeps within-group order stable', () => {
		const rows = [
			{ id: 1, state: 'pending' },
			{ id: 2, state: 'ready' },
			{ id: 3, state: 'pending' },
			{ id: 4, state: 'ready' }
		];
		const ordered = orderRows(rows, (r) => r.state);
		expect(ordered.map((r) => r.id)).toEqual([2, 4, 1, 3]);
	});
});