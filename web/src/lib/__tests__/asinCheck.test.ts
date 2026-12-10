import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createAsinCheck, defaultBackoffMs, ASIN_CHECK_MAX_ATTEMPTS, type AsinCheckRow } from '../asinCheck';

describe('asinCheck', () => {
	beforeEach(() => {
		vi.useFakeTimers();
	});

	afterEach(() => {
		vi.useRealTimers();
	});

	/** A runner with a controlled clock and a controllable lookup. */
	function makeRunner(
		lookup: (asin: string) => Promise<{ exists: boolean; title?: string }>,
		concurrency = 3
	) {
		return createAsinCheck({
			concurrency,
			lookup,
			backoffMs: defaultBackoffMs,
			sleep: (ms) => {
				const { promise, resolve } = Promise.withResolvers<void>();
				setTimeout(resolve, ms);
				return promise;
			},
			now: () => Date.now()
		});
	}

	function makeRow(id: string, asin: string | null): AsinCheckRow {
		return {
			id,
			asin,
			name: `entry-${id}`,
			srcPath: `/in/${id}`,
			srcPaths: [`/in/${id}`],
			state: asin === null ? 'skipped' : 'pending'
		};
	}

	it('start settles present rows: exists when lookup resolves true', async () => {
		const lookup = vi.fn().mockResolvedValue({ exists: true, title: 'Book Title' });
		const runner = makeRunner(lookup);
		const rows = [makeRow('1', 'B0AAAA0001'), makeRow('2', 'B0AAAA0002'), makeRow('3', 'B0AAAA0003')];

		runner.start(rows);
		// Let the lookups settle.
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);

		const result = runner.result();
		expect(result.summary.exists).toBe(3);
		expect(result.summary.checked).toBe(3);
		expect(result.summary.pending).toBe(0);
		expect(lookup).toHaveBeenCalledTimes(3);
		// Each row carries the catalog title.
		for (const row of result.rows) {
			expect(row.state).toBe('exists');
			expect(row.catalogTitle).toBe('Book Title');
		}
	});

	it('a 404-classified resolve {exists: false} marks the row missing', async () => {
		const lookup = vi.fn().mockResolvedValue({ exists: false });
		const runner = makeRunner(lookup);
		const rows = [makeRow('1', 'B0AAAA0001')];

		runner.start(rows);
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);

		const result = runner.result();
		expect(result.summary.missing).toBe(1);
		expect(result.rows[0].state).toBe('missing');
	});

	it('a reject marks the row failed with the error message', async () => {
		const lookup = vi.fn().mockRejectedValue(new Error('network down'));
		const runner = makeRunner(lookup);
		const rows = [makeRow('1', 'B0AAAA0001')];

		runner.start(rows);
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);

		const result = runner.result();
		expect(result.summary.failed).toBe(1);
		expect(result.rows[0].state).toBe('failed');
		expect(result.rows[0].error).toBe('network down');
	});

	it('a 429 reject pauses admission, retries after backoff, and extends the window', async () => {
		let callCount = 0;
		const lookup = vi.fn().mockImplementation(async (asin: string) => {
			callCount++;
			if (callCount <= 2) {
				// First two attempts: 429 with Retry-After.
				const err = new Error('rate limited') as Error & { status: number; retryAfterMs: number };
				err.status = 429;
				err.retryAfterMs = 1000;
				throw err;
			}
			return { exists: true, title: 'Recovered' };
		});
		const runner = makeRunner(lookup, 1); // concurrency 1 for deterministic ordering
		const rows = [makeRow('1', 'B0AAAA0001')];

		runner.start(rows);
		await vi.advanceTimersByTimeAsync(0);

		// First attempt: 429 → paused, retry scheduled after backoff.
		expect(runner.result().rows[0].state).toBe('pending');
		expect(runner.lastDelayMs()).toBe(1000);

		// Advance past the first retry delay.
		await vi.advanceTimersByTimeAsync(1000);
		await vi.advanceTimersByTimeAsync(0);

		// Second attempt: another 429 → paused again.
		expect(runner.lastDelayMs()).toBe(1000);

		// Advance past the second retry delay.
		await vi.advanceTimersByTimeAsync(1000);
		await vi.advanceTimersByTimeAsync(0);

		// Third attempt: success.
		expect(runner.result().rows[0].state).toBe('exists');
		expect(runner.result().summary.exists).toBe(1);
	});

	it('a row stays failed after ASIN_CHECK_MAX_ATTEMPTS attempts', async () => {
		const lookup = vi.fn().mockImplementation(async () => {
			const err = new Error('rate limited') as Error & { status: number; retryAfterMs: number };
			err.status = 429;
			err.retryAfterMs = 100;
			throw err;
		});
		const runner = makeRunner(lookup, 1);
		const rows = [makeRow('1', 'B0AAAA0001')];

		runner.start(rows);

		// Drain all attempts: first try + (MAX_ATTEMPTS - 1) retries.
		for (let i = 0; i < ASIN_CHECK_MAX_ATTEMPTS; i++) {
			await vi.advanceTimersByTimeAsync(100);
			await vi.advanceTimersByTimeAsync(0);
		}

		const result = runner.result();
		expect(result.rows[0].state).toBe('failed');
		expect(result.rows[0].error).toContain('Rate limited');
		expect(result.summary.failed).toBe(1);
	});

	it('concurrency cap: only N lookups in flight at once', async () => {
		let inFlight = 0;
		let maxInFlight = 0;
		const lookup = vi.fn().mockImplementation(async () => {
			inFlight++;
			maxInFlight = Math.max(maxInFlight, inFlight);
			await new Promise<void>((resolve) => setTimeout(resolve, 10));
			inFlight--;
			return { exists: true };
		});
		const runner = makeRunner(lookup, 2);
		const rows = [
			makeRow('1', 'B000000001'),
			makeRow('2', 'B000000002'),
			makeRow('3', 'B000000003')
		];

		runner.start(rows);
		await vi.advanceTimersByTimeAsync(100);

		expect(maxInFlight).toBe(2);
		expect(runner.result().summary.exists).toBe(3);
	});

	it('cancel stops admission; pending rows stay pending', async () => {
		const lookup = vi.fn().mockImplementation(async () => {
			await new Promise<void>((resolve) => setTimeout(resolve, 10));
			return { exists: true };
		});
		const runner = makeRunner(lookup, 1);
		const rows = [makeRow('1', 'B000000001'), makeRow('2', 'B000000002')];

		runner.start(rows);
		await vi.advanceTimersByTimeAsync(5); // let the first lookup start
		runner.cancel();

		const result = runner.result();
		// The first row may have settled or be mid-flight; the second
		// should still be pending (admission stopped).
		expect(result.rows[1].state).toBe('pending');
		// No further lookups should be admitted after cancel.
		const callCountBefore = lookup.mock.calls.length;
		await vi.advanceTimersByTimeAsync(100);
		expect(lookup.mock.calls.length).toBe(callCountBefore);
	});

	it('summary counts: skipped rows are never in checked or pending', async () => {
		const lookup = vi.fn().mockResolvedValue({ exists: true });
		const runner = makeRunner(lookup);
		const rows = [
			makeRow('1', 'B000000001'),
			makeRow('2', null), // skipped (ambiguous)
			makeRow('3', 'B000000003')
		];

		runner.start(rows);
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);

		const result = runner.result();
		expect(result.summary.skipped).toBe(1);
		expect(result.summary.checked).toBe(2); // only the two present rows
		expect(result.summary.pending).toBe(0);
		expect(result.summary.total).toBe(3);
		// The skipped row is in 'skipped' state, not 'pending'.
		const skippedRow = result.rows.find((r) => r.id === '2');
		expect(skippedRow?.state).toBe('skipped');
	});

	it('isDone is true only when every row is settled', async () => {
		const lookup = vi.fn().mockResolvedValue({ exists: true });
		const runner = makeRunner(lookup, 1);
		const rows = [makeRow('1', 'B000000001'), makeRow('2', 'B000000002')];

		runner.start(rows);
		expect(runner.isDone()).toBe(false);

		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);

		expect(runner.isDone()).toBe(true);
	});

	it('subscribe fires on start and every settle', async () => {
		const lookup = vi.fn().mockResolvedValue({ exists: true });
		const runner = makeRunner(lookup, 1);
		const rows = [makeRow('1', 'B0AAAA0001')];
		let notifyCount = 0;

		runner.subscribe(() => notifyCount++);
		runner.start(rows);
		// start notifies immediately.
		expect(notifyCount).toBeGreaterThanOrEqual(1);

		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);
		// The settle notifies.
		expect(notifyCount).toBeGreaterThanOrEqual(2);
	});

	it('reset drops all state', () => {
		const lookup = vi.fn().mockResolvedValue({ exists: true });
		const runner = makeRunner(lookup);
		runner.start([makeRow('1', 'B000000001')]);
		runner.reset();
		const result = runner.result();
		expect(result.rows.length).toBe(0);
		expect(result.summary.total).toBe(0);
	});

	it('caps a large Retry-After delay before scheduling the timer', async () => {
		// Both 429 branches bound the upstream delay like lookupQueue: a
		// value above the browser timer range would fire immediately and
		// reschedule against a deadline still far away, burning CPU.
		let callCount = 0;
		const lookup = vi.fn().mockImplementation(async () => {
			callCount++;
			const err = new Error('rate limited') as Error & { status: number; retryAfterMs: number };
			err.status = 429;
			// Above the 32-bit timer range (2^31-1 ms) and far above the
			// 60 s cap: the runner must schedule the CAPPED delay.
			err.retryAfterMs = 2 ** 31;
			throw err;
		});
		const runner = makeRunner(lookup, 1);
		runner.start([makeRow('1', 'B0AAAA0001')]);
		await vi.advanceTimersByTimeAsync(0);
		// The reported delay is capped, not the raw upstream value.
		expect(runner.lastDelayMs()).toBe(60_000);
		// The row is paused (not failed) and the cooldown runs; advancing
		// past the CAP (not the raw value) resumes admission.
		expect(runner.result().rows[0].state).toBe('pending');
		await vi.advanceTimersByTimeAsync(60_000);
		await vi.advanceTimersByTimeAsync(0);
		expect(callCount).toBe(2);
	});

	it('reset invalidates an in-flight lookup from the dismissed run', async () => {
		// The dismissal race: the import page dismisses the dialog with
		// reset() and then aborts the fetch. The old rejection must NOT
		// commit state or invoke the old subscription: reset bumps the run
		// token, so the old run's guard refuses.
		const { promise: lookupPromise, reject: rejectLookup } =
			Promise.withResolvers<{ exists: boolean; title?: string }>();
		const lookup = vi.fn().mockReturnValue(lookupPromise);
		let notifyCount = 0;
		const runner = makeRunner(lookup, 1);
		runner.subscribe(() => {
			notifyCount++;
		});
		runner.start([makeRow('1', 'B0AAAA0001')]);
		await vi.advanceTimersByTimeAsync(0);
		expect(notifyCount).toBeGreaterThan(0);
		// The dialog is dismissed: reset, then the page aborts the fetch.
		runner.reset();
		const afterReset = notifyCount;
		// The old run's rejection lands: it must not commit state.
		rejectLookup!(new Error('aborted'));
		await vi.advanceTimersByTimeAsync(0);
		expect(notifyCount).toBe(afterReset);
		expect(runner.result().rows.length).toBe(0);
	});
});