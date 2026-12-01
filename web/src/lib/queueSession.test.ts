import { beforeEach, describe, expect, it } from 'vitest';
import { queuedJobIds, recordQueuedJobs, runQueuedThisSession } from './queueSession';

describe('queue session job tracking', () => {
	beforeEach(() => {
		sessionStorage.clear();
	});

	it('reports only runs with a job queued from this session', () => {
		recordQueuedJobs(['job-1', 'job-2']);
		expect(runQueuedThisSession(['job-1', 'job-2'])).toBe(true);
		// A reprocess run is a single un-batched row: one recorded row is
		// the session's own run.
		expect(runQueuedThisSession(['job-1'])).toBe(true);
		expect(runQueuedThisSession(['job-3', 'job-4'])).toBe(false);
		expect(runQueuedThisSession([])).toBe(false);
	});

	it('keeps earlier runs across later queue actions and dedupes ids', () => {
		recordQueuedJobs(['job-1']);
		recordQueuedJobs(['job-1', 'job-2']);
		expect(queuedJobIds()).toEqual(['job-1', 'job-2']);
		expect(runQueuedThisSession(['job-1'])).toBe(true);
		expect(runQueuedThisSession(['job-2'])).toBe(true);
	});

	it('ignores blank and non-string ids without dropping valid ones', () => {
		recordQueuedJobs(['job-1', '', 'job-2']);
		expect(queuedJobIds()).toEqual(['job-1', 'job-2']);
		recordQueuedJobs([]);
		expect(queuedJobIds()).toEqual(['job-1', 'job-2']);
	});

	it('bounds the marker to the newest jobs', () => {
		const ids = Array.from({ length: 1200 }, (_, i) => `job-${i + 1}`);
		recordQueuedJobs(ids);
		const kept = queuedJobIds();
		expect(kept).toHaveLength(1000);
		expect(kept[0]).toBe('job-201');
		expect(kept[kept.length - 1]).toBe('job-1200');
		expect(runQueuedThisSession(['job-1200'])).toBe(true);
		expect(runQueuedThisSession(['job-1'])).toBe(false);
	});

	it('treats malformed marker values as no recorded jobs', () => {
		sessionStorage.setItem('bragibooks_queue_session_jobs', 'not-json');
		expect(queuedJobIds()).toEqual([]);
		expect(runQueuedThisSession(['job-1'])).toBe(false);
		sessionStorage.setItem('bragibooks_queue_session_jobs', JSON.stringify({ job: 'job-1' }));
		expect(queuedJobIds()).toEqual([]);
	});
});
