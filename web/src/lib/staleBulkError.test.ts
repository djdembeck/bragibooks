import { describe, expect, it } from 'vitest';
import { bulkErrorRetryDispatch, staleBulkErrorRematchIds, type BulkErrorAction } from '#lib/staleBulkError.js';

describe('bulkErrorRetryDispatch', () => {
	it.each([
		['select', 0, 'select'],
		// A failed confirm is stale once the selection is empty: the row that
		// failed is deselected, so there is nothing to confirm — a re-dispatch
		// would be a no-op and leave the alert stuck.
		['confirm', 0, 'clear'],
		['requeue', 0, 'clear'],
		['done', 0, 'clear'],
		['remove', 0, 'clear'],
		['requeue', 3, 'requeue'],
		['done', 1, 'done'],
		['remove', 2, 'remove'],
		['confirm-rematch', 0, 'clear'],
		['rematch', 0, 'clear'],
		['rematch', 3, 'rematch'],
		['confirm-rematch', 3, 'confirm-rematch']
	] as const)('%s with %d selected → %s', (action, count, want) => {
		expect(bulkErrorRetryDispatch(action, count)).toBe(want);
	});

	// Regression: a requeue failure sets the bulk error's action to 'requeue';
	// a subsequent failed select-all must take over the error so Retry re-runs
	// the select-all (requests the matching IDs only) — not re-dispatch the
	// requeue, which would post processing jobs.
	it('a failed select-all takes over a prior requeue error; Retry re-runs the select-all only', () => {
		// 1. Requeue of the matching set fails → the error is owned by requeue.
		let action: BulkErrorAction = 'requeue';
		let selected = 2;
		expect(bulkErrorRetryDispatch(action, selected)).toBe('requeue');

		// 2. A fresh select-all then fails: it re-arms the error as 'select'
		//    and drops the baseline, so the effective selection is empty.
		action = 'select';
		selected = 0;

		// 3. Retry dispatches the select-all — which requests the matching
		// IDs only and never posts processing jobs.
		expect(bulkErrorRetryDispatch(action, selected)).toBe('select');
	});
});

describe('staleBulkErrorRematchIds', () => {
	it('keeps only the confirmed books that are still selected', () => {
		expect(staleBulkErrorRematchIds([1, 2, 3], [2, 3])).toEqual([2, 3]);
	});

	it('never adds a book that was not confirmed', () => {
		expect(staleBulkErrorRematchIds([1, 2], [1, 2, 3])).toEqual([1, 2]);
	});

	it('drops every confirmed book that was unchecked', () => {
		expect(staleBulkErrorRematchIds([1, 2], [3])).toEqual([]);
	});

	it('returns the confirmed list unchanged when all are still selected', () => {
		expect(staleBulkErrorRematchIds([1, 2], [1, 2])).toEqual([1, 2]);
	});
});
