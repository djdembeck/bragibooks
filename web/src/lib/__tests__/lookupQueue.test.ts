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
		// Removing an in-flight row frees its slot AND admits the next
		// waiting row (drain), so the queue stays at capacity.
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
		q.forget(1);
		expect(q.inFlight()).toBe(2);
		expect(q.queued()).toBe(0);
	});

	it('forgetting a removed row admits the next waiting row', () => {
		// The removal path forgets the row it deletes; the freed slot must
		// start the next waiting lookup, or waiting work stalls until the
		// next natural completion (whose settle is a no-op for the
		// forgotten id). Register a start callback for the queued row and
		// assert it runs on forget.
		const q = makeQueue(3);
		let admitted4 = false;
		q.track(1);
		q.track(2);
		q.track(3);
		q.track(4); // queued behind the cap
		q.onAdmit(4, () => {
			admitted4 = true;
		});
		q.forget(1); // row 1 removed: frees a slot
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
		expect(admitted4).toBe(true);
	});

	it('forgetting a waiting row keeps the queue consistent', () => {
		// Removing a row that was still WAITING must not admit anything
		// (no slot freed) and must not corrupt the waiting order.
		const q = makeQueue(3);
		let admitted4 = false;
		q.track(1);
		q.track(2);
		q.track(3);
		q.track(4); // queued
		q.onAdmit(4, () => {
			admitted4 = true;
		});
		q.forget(4); // remove the waiting row itself
		expect(q.inFlight()).toBe(3);
		expect(q.queued()).toBe(0);
		expect(admitted4).toBe(false);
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