import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BatchAggregate, BookWithPeople, ProcessingJob } from '#lib/types.js';
import { recordQueuedJobs } from '#lib/queueSession.js';

// The queue page hydrates the rows it renders: the render cap for
// non-batch history, and the latest batch's rows as a bounded paged fetch
// (the /jobs response carries the batch's aggregate, not its rows). The
// contracts under test live in the script (restoreJobs hydration,
// hydrateRenderedHistory, loadBatchRows, renderedHistory/
// hiddenHistoryCount), so the presentational components stub out.
const { getMock, postMock, putMock, delMock, streamEventsMock, sseHandlers } = vi.hoisted(() => ({
	getMock: vi.fn(),
	postMock: vi.fn(),
	putMock: vi.fn(),
	delMock: vi.fn(),
	// connectSSE stores the returned stop in cleanupMap (the unmount
	// teardown calls every entry) and drives the terminal transition via
	// the onMessage callback (a running job's pollJob returns early
	// without arming a timer), so the mock records onMessage per url and
	// hands back a stop function.
	sseHandlers: new Map<string, (raw: string) => void>(),
	streamEventsMock: vi.fn(
		(url: string, onMessage: (raw: string) => void) => {
			sseHandlers.set(url, onMessage);
			return vi.fn();
		}
	)
}));

vi.mock('#lib/api.js', () => ({
	get: getMock,
	post: postMock,
	put: putMock,
	del: delMock,
	streamEvents: streamEventsMock,
	ApiError: class ApiError extends Error {}
}));
vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('#lib/components/index.js', async () => {
	// Dynamic import is load-bearing: vi.mock hoists this factory above
	// the file's static imports, so a static ButtonStub import would hit
	// a not-yet-initialized binding.
	const { default: Button } = await import('./ButtonStub.svelte');
	const { default: Alert } = await import('./AlertStub.svelte');
	const { default: Modal } = await import('./ModalStub.svelte');
	const { default: RemoveBooksDialog } = await import('./RemoveBooksDialogStub.svelte');
	const Null = () => null;
	// Button, Alert, Modal, and RemoveBooksDialog are real stub components
	// (the page's controls, banner actions, and removal dialog are asserted
	// in tests); every other stub is inert.
	return {
		Button,
		Alert,
		Modal,
		RemoveBooksDialog,
		ErrorDetail: Null,
		Skeleton: Null,
		EmptyState: Null,
		StatusBadge: Null,
		CoverArt: Null,
		OutputProfileSelector: Null,
		JobActionLabel: Null
	};
});

import ProcessPage from './+page.svelte';

const HISTORY_RENDER_LIMIT = 20; // mirrors the page's bound
const BATCH_PAGE_SIZE = 16; // mirrors the page's batch page size

/** i seconds after 2026-01-01 00:00:00, formatted as the API's
 *  second-precision timestamp. Realistic (minutes/seconds stay in range),
 *  so lexicographic == chronological — the API orders by created_at DESC. */
function createdAt(i: number): string {
	const m = Math.floor(i / 60);
	const s = i % 60;
	return `2026-01-01 00:${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`;
}

function jobFixture(id: string, bookId: number, seq: number, batchId?: string): ProcessingJob {
	return {
		id,
		book_id: bookId,
		status: 'done',
		action: 'merge',
		detail: null,
		output: '',
		error: null,
		output_file: null,
		started_at: '2026-01-01 00:00:00',
		completed_at: '2026-01-01 00:01:00',
		created_at: createdAt(seq),
		queue_order: seq,
		batch_id: batchId
	};
}

// n terminal merge rows, one per book (books 1..n), queue_order 1..n, no
// batch id: pre-batch history that sits entirely past the render bound.
function jobList(n: number): ProcessingJob[] {
	return Array.from({ length: n }, (_, i) => jobFixture(`job-${String(i + 1).padStart(2, '0')}`, i + 1, i + 1));
}

function batchJobList(n: number, batchId: string): ProcessingJob[] {
	return Array.from({ length: n }, (_, i) => jobFixture(`job-${String(i + 1).padStart(2, '0')}`, i + 1, i + 1, batchId));
}

// n audit rows (imports) that sit NEWER than a batch (queue orders
// startSeq..startSeq+n-1, books after the batch's books). They are past
// jobs but not merge runs, so the banner's subject stays the batch while
// the render bound still hides some rows (hiddenHistoryCount > 0): the
// "Show all" toggle renders, and its click is what triggers the deferred
// paged batch fetch (F-30: the batch's rows are no longer fetched on
// initial load).
function auditJobList(n: number, startSeq: number): ProcessingJob[] {
	return Array.from({ length: n }, (_, i) => ({
		...jobFixture(`aud-${String(i + 1).padStart(2, '0')}`, 1000 + i + 1, startSeq + i),
		action: 'import'
	}));
}

function batchAggregate(batchId: string, n: number, lastSeq: number): BatchAggregate {
	return {
		batch_id: batchId,
		total: n,
		done: n,
		failed: 0,
		cancelled: 0,
		in_flight: 0,
		all_terminal: true,
		started_at: '2026-01-01 00:00:00',
		finished_at: '2026-01-01 00:01:00',
		last_seq: lastSeq,
		job_ids: Array.from({ length: n }, (_, i) => `job-${String(i + 1).padStart(2, '0')}`)
	};
}

function bookFixture(id: number): BookWithPeople {
	return {
		id,
		title: `Book ${id}`,
		asin: '',
		audiobookdb_book_id: '',
		audiobookdb_release_id: '',
		description: '',
		release_date: '',
		series: '',
		publisher: '',
		language: '',
		runtime_length_minutes: 60,
		format_type: '',
		src_path: `/in/${id}.m4b`,
		dest_path: '',
		status: 'done',
		status_message: '',
		cover_image_url: '',
		created_at: '',
		updated_at: '',
		authors: [],
		narrators: []
	};
}

function wireApi(jobs: ProcessingJob[], batch: BatchAggregate | null = null) {
	const batched = batch ? jobs.filter((job) => job.batch_id === batch.batch_id) : [];
	getMock.mockImplementation(async (path: string) => {
		if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
		if (path.startsWith('/output-profiles')) return { profiles: [] };
		if (path.startsWith('/jobs')) {
			// The paged batch fetch: ?batch_id=ID&limit=&offset= slices the
			// batch's rows in queue order (the page's on-demand fetch).
			if (path.includes('batch_id=')) {
				const params = new URLSearchParams(path.split('?')[1]);
				const offset = Number(params.get('offset') ?? 0);
				const limit = Number(params.get('limit') ?? 100);
				return { jobs: batched.slice(offset, offset + limit), batch: null };
			}
			// Newest-first, like the real API (ORDER BY created_at DESC),
			// sliced to the limit window (the page asks for limit=100).
			const params = new URLSearchParams(path.split('?')[1]);
			const limit = Number(params.get('limit') ?? 100);
			const offset = Number(params.get('offset') ?? 0);
			const sorted = [...jobs].sort((a, b) => b.created_at.localeCompare(a.created_at));
			return { jobs: sorted.slice(offset, offset + limit), batch };
		}
		if (path.startsWith('/books/')) {
			const id = Number(path.split('/').pop());
			return bookFixture(id);
		}
		return {};
	});
}

describe('queue page history hydration and render bound', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	// Holds every paged batch fetch (offset >= offsetFrom) in flight until
	// its gate resolves: the test drives the retry button while a batch
	// load is still in progress. Returns the gate's release function.
	function gateBatchFetch(offsetFrom: number) {
		const gate = Promise.withResolvers<void>();
		const original = getMock.getMockImplementation();
		getMock.mockImplementation(async (path: string) => {
			if (String(path).startsWith('/jobs?') && String(path).includes('batch_id=')) {
				const offset = Number(new URLSearchParams(String(path).split('?')[1]).get('offset') ?? 0);
				if (offset >= offsetFrom) await gate.promise;
			}
			return original ? original(path) : {};
		});
		return gate.resolve;
	}

	beforeEach(() => {
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		delMock.mockReset();
		streamEventsMock.mockClear();
		sseHandlers.clear();
		// The banner's visibility markers: the session's queued jobs and the
		// durable dismissal. Each test starts on a fresh session/visit.
		sessionStorage.clear();
		localStorage.clear();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	function bookFetches(): string[] {
		return getMock.mock.calls
			.map((call) => call[0] as string)
			.filter((path) => path.startsWith('/books/'));
	}

	async function mountWith(jobs: ProcessingJob[], batch: BatchAggregate | null = null) {
		wireApi(jobs, batch);
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(getMock).toHaveBeenCalledWith('/jobs?limit=100');
			},
			{ timeout: 4000 }
		);
		// The delayed load (200ms) gates the page body; wait for the
		// history disclosure to mount before asserting on it.
		await vi.waitFor(
			() => {
				expect(target.querySelector('.job-history')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		flushSync();
	}

	it('pre-batch history hydrates the render cap, not the whole past set', async () => {
		// 30 legacy rows, created seconds apart and spaced by gaps of 4 in
		// queue order: the adjacency walk breaks at every gap, so each row
		// is its own one-row run. The banner's run is the newest row alone
		// (already in the first-20 slice), so the bound is the render cap:
		// 20 rendered, 10 hidden. A whole-past-set hydrator would fetch 30
		// books at load; the bounded view fetches exactly the 20 it shows.
		const n = HISTORY_RENDER_LIMIT + 10;
		const jobs = jobList(n).map((job, i) => ({
			...job,
			created_at: createdAt((i + 1) * 4), // seconds apart: 4, 8, ..., 120
			queue_order: (i + 1) * 4
		}));
		await mountWith(jobs);

		const rendered = (target.querySelector('.job-history') as HTMLElement).querySelectorAll('.job-record').length;
		expect(rendered).toBe(HISTORY_RENDER_LIMIT);
		// Hydration follows the rendered set exactly: 20 fetches, none for
		// the 10 hidden rows.
		expect(bookFetches()).toHaveLength(HISTORY_RENDER_LIMIT);
		// No batch, so no paged batch fetch.
		expect(getMock.mock.calls.some((call) => String(call[0]).includes('batch_id='))).toBe(false);
	});

	it('a large batch pages in bounded and the banner reads the aggregate', async () => {
		// A 120-job batch: bigger than the 100-row recent window, so the
		// /jobs response carries the newest 100 rows (75 batch rows plus
		// 25 newer unbatched legacy, queue orders 121-145) PLUS the
		// aggregate (counts + all 120 row ids), not all 120 full rows.
		// The batch's 45 tail rows are past the API's row cap, but past
		// jobs render "Show all", so the tail is deferred until the user
		// asks for the full history (F-30): the initial load keeps the
		// aggregate for counts and defers the per-row log fetches.
		const jobs = [...batchJobList(120, 'req-1'), ...auditJobList(25, 121)];
		const batch = batchAggregate('req-1', 120, 120);
		// The run was queued from this session: its banner may announce it.
		recordQueuedJobs(batch.job_ids);
		await mountWith(jobs, batch);

		// No paged fetch on initial load: the tail is reachable through
		// "Show all", so the fetch stays deferred.
		expect(getMock.mock.calls.some((call) => String(call[0]).includes('batch_id=req-1'))).toBe(false);

		// "Show all" lifts the bound: the deferred paged fetch runs,
		// bounded to BATCH_PAGE_SIZE per page (ceil(120/16) = 8 pages, the
		// last a partial of 8).
		const more = Array.from(
			(target.querySelector('.job-history') as HTMLElement).querySelectorAll<HTMLButtonElement>('button.history-more')
		).find((b) => String(b.textContent).includes('older'));
		expect(more).not.toBeNull();
		more!.click();
		flushSync();
		await vi.waitFor(
			() => {
				const pages = getMock.mock.calls.filter((call) => String(call[0]).includes('batch_id=req-1'));
				expect(pages).toHaveLength(8);
			},
			{ timeout: 4000 }
		);
		const pageCalls = getMock.mock.calls
			.filter((call) => String(call[0]).includes('batch_id=req-1'))
			.map((call) => String(call[0]));
		expect(pageCalls).toContain('/jobs?batch_id=req-1&limit=16&offset=0');
		expect(pageCalls).toContain('/jobs?batch_id=req-1&limit=8&offset=112');
		// Every page is bounded to BATCH_PAGE_SIZE.
		for (const call of pageCalls) {
			expect(call).not.toMatch(/limit=(1[7-9]|[2-9]\d|1\d{2,})&/);
		}

		// The banner is visible: batchVisible (allTerminal + not dismissed)
		// and batchSummary are both driven by the aggregate. The Alert is
		// stubbed out (its text would be erased), so assert the banner
		// element the page renders when the aggregate's run is terminal.
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-banner-wrap')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
	});

	it('Show all hydrates the rows it reveals, and the toggle flips', async () => {
		// 25 legacy rows with SPACED queue orders (gap 4): each row is its
		// own run (the adjacency walk breaks at every gap), so the banner's
		// run is the newest row alone (order 100, in the first-20 slice).
		// The bound is the render cap: 20 rendered, 5 hidden.
		const n = HISTORY_RENDER_LIMIT + 5;
		const bounded = HISTORY_RENDER_LIMIT;
		const hidden = n - bounded;
		const jobs = jobList(n).map((job, i) => ({
			...job,
			created_at: createdAt((i + 1) * 4),
			queue_order: (i + 1) * 4
		}));
		await mountWith(jobs);

		const history = () => target.querySelector('.job-history') as HTMLElement;
		const records = () => history().querySelectorAll('.job-record').length;
		const moreButtons = () => Array.from(history().querySelectorAll<HTMLButtonElement>('button.history-more'));

		// Bounded view: exactly the render cap; the hidden rows' books are
		// NOT fetched at load.
		expect(records()).toBe(bounded);
		expect(bookFetches()).toHaveLength(bounded);
		expect(moreButtons()).toHaveLength(1);
		expect(moreButtons()[0].textContent).toContain(`Show ${hidden} older runs`);

		// Show all: every past row renders, and the newly revealed rows
		// hydrate (the hidden rows' books are fetched now, not at load).
		moreButtons()[0].click();
		flushSync();
		expect(records()).toBe(n);
		await vi.waitFor(
			() => {
				expect(bookFetches()).toHaveLength(n);
			},
			{ timeout: 4000 }
		);
		expect(moreButtons()[0].textContent).toContain('Show fewer');

		// Show fewer: back to the bound and the "Show N older" wording.
		moreButtons()[0].click();
		flushSync();
		expect(records()).toBe(bounded);
		expect(moreButtons()[0].textContent).toContain(`Show ${hidden} older runs`);
	});

	it('shows no toggle at all when the past set fits the render bound', async () => {
		const n = HISTORY_RENDER_LIMIT; // exactly at the bound: nothing hidden
		await mountWith(jobList(n));

		const history = () => target.querySelector('.job-history') as HTMLElement;
		expect(history().querySelectorAll('.job-record')).toHaveLength(n);
		expect(history().querySelectorAll('button.history-more')).toHaveLength(0);
	});

	it('does not announce a run queued in a previous session', async () => {
		// Nothing was queued from this tab session, so the finished batch
		// is history, not a result to announce: the banner stays down even
		// though the server's aggregate is terminal.
		await mountWith(batchJobList(2, 'req-1'), batchAggregate('req-1', 2, 2));

		expect(target.querySelector('.queue-banner-wrap')).toBeNull();
		expect(target.querySelector('.job-history')).not.toBeNull();
	});

	it('keeps a dismissed run dismissed on the next visit', async () => {
		// The run was queued from this session, so its banner is up. The
		// dismissal must outlive the page component: the fresh visit
		// refetches the same terminal aggregate, and an in-memory-only
		// marker would re-announce the run.
		const jobs = batchJobList(2, 'req-1');
		const batch = batchAggregate('req-1', 2, 2);
		recordQueuedJobs(batch.job_ids);
		await mountWith(jobs, batch);
		const banner = () => target.querySelector('.queue-banner-wrap');
		await vi.waitFor(
			() => {
				expect(banner()).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		const dismiss = target.querySelector<HTMLButtonElement>('button[aria-label="Dismiss batch result"]');
		expect(dismiss).not.toBeNull();
		dismiss!.click();
		flushSync();
		expect(banner()).toBeNull();

		// Leave the page and come back: the dismissal is durable.
		unmount(component);
		target.remove();
		target = document.createElement('div');
		document.body.appendChild(target);
		await mountWith(jobs, batch);
		expect(banner()).toBeNull();
	});

	it('keeps each run dismissal independent across tabs', async () => {
		// Two tabs share localStorage. Dismissing the OLDER run in one tab
		// must not overwrite the newer run's marker: revisiting the newer
		// run's tab would then re-announce an already dismissed result.
		const olderJobs = batchJobList(2, 'req-1');
		const olderBatch = batchAggregate('req-1', 2, 2);
		const newerJobs: ProcessingJob[] = [
			{ ...jobFixture('new-1', 3, 3, 'req-2'), status: 'done' },
			{ ...jobFixture('new-2', 4, 4, 'req-2'), status: 'done' }
		];
		const newerBatch = batchAggregate('req-2', 2, 4);
		// Both requests were queued from this tab session (two tabs in it).
		recordQueuedJobs([...olderBatch.job_ids, ...newerBatch.job_ids]);
		const banner = () => target.querySelector('.queue-banner-wrap');
		const dismiss = () =>
			target.querySelector<HTMLButtonElement>('button[aria-label="Dismiss batch result"]')!;

		// Newer tab: dismiss its run.
		await mountWith(newerJobs, newerBatch);
		await vi.waitFor(
			() => {
				expect(banner()).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		dismiss().click();
		flushSync();
		expect(banner()).toBeNull();

		// Older tab: dismiss the older run after the newer one was closed.
		unmount(component);
		target.remove();
		target = document.createElement('div');
		document.body.appendChild(target);
		await mountWith(olderJobs, olderBatch);
		await vi.waitFor(
			() => {
				expect(banner()).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		dismiss().click();
		flushSync();

		// Back in the newer tab: its dismissal survived the older write.
		unmount(component);
		target.remove();
		target = document.createElement('div');
		document.body.appendChild(target);
		await mountWith(newerJobs, newerBatch);
		expect(banner()).toBeNull();
	});

	it('announces a newer reprocess run instead of an older batch aggregate', async () => {
		// A reprocess has no batch id, so the server's aggregate still
		// describes the older request batch. Its queue order is newer, so
		// the reprocess row is the banner subject; the old batch stays in
		// Recent activity.
		const jobs = [...batchJobList(2, 'req-1'), jobFixture('repro-1', 3, 3)];
		recordQueuedJobs(['repro-1']);
		await mountWith(jobs, batchAggregate('req-1', 2, 2));

		const banner = target.querySelector('.queue-banner-wrap');
		expect(banner).not.toBeNull();
		expect(banner?.textContent).toContain('Book processed');
		expect(banner?.textContent).not.toContain('Batch complete');
	});

	it('announces only the reprocess row queued from this session, not an adjacent older run', async () => {
		// Two reprocesses queued back to back: the earlier one (another
		// session, failed) is adjacent in queue order, but the banner's
		// subject is this session's single row. The old failure stays in
		// Recent activity.
		const jobs: ProcessingJob[] = [
			{ ...jobFixture('old-repro', 1, 1), status: 'error' },
			{ ...jobFixture('new-repro', 2, 2), status: 'done' }
		];
		recordQueuedJobs(['new-repro']);
		await mountWith(jobs, null);

		const banner = target.querySelector('.queue-banner-wrap');
		expect(banner).not.toBeNull();
		expect(banner?.textContent).toContain('Book processed');
		expect(banner?.textContent).not.toContain('failure');
	});

	it('does not announce a reprocess older than the latest batch aggregate', async () => {
		// The aggregate is fetched independently of the row window, so it
		// can describe a batch newer than the loaded rows. A reprocess
		// between the loaded batch rows and that aggregate must not own the
		// banner and leave its stale result up.
		const repro = jobFixture('repro-1', 90, 21);
		const older = [
			jobFixture('old-19', 19, 19, 'req-1'),
			jobFixture('old-20', 20, 20, 'req-1')
		];
		const batch: BatchAggregate = {
			...batchAggregate('req-2', 2, 22),
			job_ids: ['new-21', 'new-22']
		};
		recordQueuedJobs(['repro-1']);
		await mountWith([...older, repro], batch);

		expect(target.querySelector('.queue-banner-wrap')).toBeNull();
		expect(target.querySelector('.job-history')).not.toBeNull();
	});

	it('keeps an older batch pageable when a reprocess owns the banner', async () => {
		// The recent window carries only the newer reprocess row; the older
		// batch's rows (outside the window) exist only behind the aggregate.
		// The history disclosure and its paged fetch follow the aggregate,
		// so those rows stay reachable even though the banner's subject is
		// the reprocess.
		const batch = batchAggregate('req-1', 32, 32);
		const repro = jobFixture('repro-1', 99, 33);
		recordQueuedJobs(['repro-1']);
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1]);
				if (params.get('batch_id') === 'req-1') {
					const offset = Number(params.get('offset') ?? 0);
					const limit = Number(params.get('limit') ?? 100);
					return { jobs: batchJobList(32, 'req-1').slice(offset, offset + limit), batch: null };
				}
				return { jobs: [repro], batch };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(target.querySelector('.queue-banner-wrap')).not.toBeNull();
		}, { timeout: 4000 });

		const more = Array.from(
			(target.querySelector('.job-history') as HTMLElement).querySelectorAll<HTMLButtonElement>(
				'button.history-more'
			)
		).find((button) => String(button.textContent).includes('older'));
		expect(more).not.toBeNull();
		expect(String(more!.textContent)).toContain('32');
		more!.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(getMock.mock.calls.some((call) => String(call[0]).includes('batch_id=req-1'))).toBe(true);
			},
			{ timeout: 4000 }
		);
	});

	it('clears a visible reprocess result when a newer batch starts', async () => {
		// start() adds the new batch's rows and clears the aggregate, so the
		// newest known run is a batch whose aggregate has not arrived. The
		// previous reprocess result must not stand in while that batch runs.
		const readyBooks = [{ ...bookFixture(5), status: 'matched' }];
		const existing = [...batchJobList(2, 'req-1'), jobFixture('repro-1', 3, 3)];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) return { books: readyBooks, total: 1, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs/')) {
				const id = path.split('/').pop();
				if (id === 'new-1') return { ...jobFixture('new-1', 5, 4, 'req-2'), status: 'queued' };
				return {};
			}
			if (path.startsWith('/jobs?')) {
				return { jobs: existing, batch: batchAggregate('req-1', 2, 2) };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		recordQueuedJobs(['repro-1']);
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(target.querySelector('.queue-banner-wrap')).not.toBeNull();
		}, { timeout: 4000 });

		const checkboxes = target.querySelectorAll('input[type="checkbox"]');
		(checkboxes[1] as HTMLInputElement).click();
		flushSync();
		postMock.mockResolvedValue({
			jobs: [{ id: 'new-1', book_id: 5 }],
			batch_id: 'req-2'
		});
		const startButton = Array.from(target.querySelectorAll('button')).find((button) =>
			String(button.textContent).includes('Start processing')
		);
		expect(startButton).not.toBeNull();
		(startButton as HTMLButtonElement).click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(postMock).toHaveBeenCalled();
			},
			{ timeout: 4000 }
		);
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-banner-wrap')).toBeNull();
			},
			{ timeout: 4000 }
		);
	});

	it('clears the finished batch banner on start and re-announces the new batch live', async () => {
		// A finished 2-job batch: its aggregate is the banner's source of
		// truth, so the completion banner is up. Queuing a NEW batch must
		// drop that stale terminal aggregate (the new batch owns the
		// banner), and when the new batch's last row goes terminal the
		// aggregate must be re-fetched WITHOUT a full-page reload — the
		// banner reappears for the new batch, not the old one.
		const readyBooks = [
			{ ...bookFixture(1), status: 'matched' },
			{ ...bookFixture(2), status: 'matched' }
		];
		// One mock for the whole flow: matched books, the finished
		// batch's rows+aggregate, the NEW batch's single-job rows (the
		// page polls each new job from the start — a list-shape response
		// here would leave req-2-1 with a stale non-terminal status), and
		// the limit=1 aggregate refetch.
		const newBatchJobs: ProcessingJob[] = [
			{ ...jobFixture('req-2-1', 1, 3, 'req-2'), status: 'done' },
			{ ...jobFixture('req-2-2', 2, 4, 'req-2'), status: 'running' }
		];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) {
					return { books: readyBooks, total: 2, page: 0, limit: 100 };
				}
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			// Single-job poll: the canonical state of a new-batch job.
			if (path.startsWith('/jobs/')) {
				const id = path.split('/').pop();
				return newBatchJobs.find((j) => j.id === id) ?? {};
			}
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1] ?? '');
				if (params.get('batch_id') === 'req-1') {
					return { jobs: batchJobList(2, 'req-1'), batch: null };
				}
				if (params.get('batch_id') === 'req-2') {
					return { jobs: newBatchJobs, batch: null };
				}
				// The limit=1 aggregate refetch: the new batch, fresh counts.
				if (params.get('limit') === '1') {
					const allDone = newBatchJobs.every((j) => j.status === 'done');
					return {
						jobs: newBatchJobs.slice(0, 1),
						batch: allDone
							? batchAggregate('req-2', 2, 4)
							: { ...batchAggregate('req-2', 2, 4), done: 1, in_flight: 1, all_terminal: false }
					};
				}
				// The full page load (limit=100): the finished batch's rows + aggregate.
				return { jobs: batchJobList(2, 'req-1'), batch: batchAggregate('req-1', 2, 2) };
			}
			if (path.startsWith('/books/')) {
				return bookFixture(Number(path.split('/').pop()));
			}
			return {};
		});
		// The finished run was queued earlier in this same tab session.
		recordQueuedJobs(batchAggregate('req-1', 2, 2).job_ids);
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.job-history')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-banner-wrap')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// Start a 2-book batch: post returns the new request id and its
		// jobs; the page then polls each job for its canonical state.
		// Select both ready books first — start() is a no-op with nothing
		// selected. The per-row checkboxes follow the select-all control
		// in DOM order, so click the last two.
		const checkboxes = target.querySelectorAll('input[type="checkbox"]');
		expect(checkboxes.length).toBe(3);
		(checkboxes[1] as HTMLInputElement).click();
		(checkboxes[2] as HTMLInputElement).click();
		flushSync();
		postMock.mockResolvedValue({
			jobs: [
				{ id: 'req-2-1', book_id: 1 },
				{ id: 'req-2-2', book_id: 2 }
			],
			batch_id: 'req-2'
		});
		const startButton = Array.from(target.querySelectorAll('button')).find((b) =>
			String(b.textContent).includes('Start processing')
		);
		expect(startButton).not.toBeNull();
		(startButton as HTMLButtonElement).click();
		flushSync();

		// The POST landed and the page refreshed the book lists around it.
		await vi.waitFor(
			() => {
				expect(postMock).toHaveBeenCalledWith('/process', expect.objectContaining({ book_ids: [1, 2] }));
			},
			{ timeout: 4000 }
		);
		// The old batch's terminal aggregate is gone: no banner (the new
		// batch is in flight, and the legacy fallback walk is empty — no
		// un-batched rows are in the list).
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-banner-wrap')).toBeNull();
			},
			{ timeout: 4000 }
		);

		// The page polls the new jobs (start() kicks a poll per job); wait
		// for the running job to have been polled at least once, then the
		// banner must still be down — the batch is in flight.
		await vi.waitFor(
			() => {
				expect(getMock.mock.calls.some((call) => String(call[0]) === '/jobs/req-2-2')).toBe(true);
			},
			{ timeout: 4000 }
		);
		expect(target.querySelector('.queue-banner-wrap')).toBeNull();

		// Last row goes terminal, exactly as the page observes it: the SSE
		// stream reports 'done', the page pulls the canonical row (the
		// poll now returns terminal), and refreshAfterTerminal re-fetches
		// the aggregate (limit=1 — not a full-page load). The banner
		// reappears for the NEW batch.
		newBatchJobs[1] = { ...newBatchJobs[1], status: 'done' };
		sseHandlers.get('/api/jobs/req-2-2/stream')?.('{"status":"done"}');
		flushSync();
		// The terminal refresh re-fetches the aggregate via the bounded
		// limit=1 call — wait for that specific call, not the banner (the
		// legacy walk can surface a banner before the fetch lands).
		await vi.waitFor(
			() => {
				expect(getMock.mock.calls.some((call) => String(call[0]) === '/jobs?limit=1')).toBe(true);
			},
			{ timeout: 4000 }
		);
		// The banner is up for the NEW batch (its terminal aggregate), and
		// the refetch was the bounded limit=1 call — not the full
		// /jobs?limit=100 page load (which would flash the queue).
		expect(target.querySelector('.queue-banner-wrap')).not.toBeNull();
		expect(getMock.mock.calls.filter((call) => String(call[0]) === '/jobs?limit=100').length).toBe(1);
	});

	it('a failed batch page load surfaces a retry, and the retry fetches the missing pages', async () => {
		// The banner counts the batch from the aggregate; the rows past
		// the failed page are only reachable through the retry (the bare
		// return used to abandon the rest of the batch for the load). F-30:
		// the paged fetch is deferred until "Show all", so 25 newer audit
		// rows (queue orders 33-57) make the toggle render; its click
		// starts the (failing) fetch.
		const jobs = [...batchJobList(32, 'req-1'), ...auditJobList(25, 33)];
		const batch = batchAggregate('req-1', 32, 32);
		let batchPageFails = 1; // the first paged fetch fails, the retry succeeds
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1]);
				if (params.get('batch_id') === 'req-1') {
					if (batchPageFails > 0) {
						batchPageFails--;
						throw new Error('batch page unavailable');
					}
					const offset = Number(params.get('offset') ?? 0);
					const limit = Number(params.get('limit') ?? 100);
					return { jobs: jobs.slice(offset, offset + limit), batch: null };
				}
				const limit = Number(params.get('limit') ?? 100);
				const sorted = [...jobs].sort((a, b) => b.created_at.localeCompare(a.created_at));
				return { jobs: sorted.slice(0, limit), batch };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(target.querySelector('.job-history')).not.toBeNull();
		}, { timeout: 4000 });

		// "Show all" lifts the bound and starts the deferred paged fetch.
		const more = Array.from(
			(target.querySelector('.job-history') as HTMLElement).querySelectorAll<HTMLButtonElement>('button.history-more')
		).find((b) => String(b.textContent).includes('older'));
		expect(more).not.toBeNull();
		more!.click();
		flushSync();

		// The failed page flags the load: a visible error with a retry.
		await vi.waitFor(() => {
			expect(target.querySelector('.history-load-error')).not.toBeNull();
		}, { timeout: 4000 });
		expect(target.querySelector('.history-retry')).not.toBeNull();
		const attemptsBefore = getMock.mock.calls.filter((call) => String(call[0]).includes('batch_id=req-1')).length;
		expect(attemptsBefore).toBe(1); // the failed offset-0 page only

		// The retry re-runs the paged fetch from offset 0 and clears the
		// flag once every page has landed.
		(target.querySelector('.history-retry') as HTMLButtonElement).click();
		flushSync();
		await vi.waitFor(() => {
			expect(target.querySelector('.history-load-error')).toBeNull();
		}, { timeout: 4000 });
		const attemptsAfter = getMock.mock.calls.filter((call) => String(call[0]).includes('batch_id=req-1')).length;
		expect(attemptsAfter).toBe(attemptsBefore + 2); // offset 0 and offset 16
	});

	it('withholds the Review-failures action until the failed row is loaded', async () => {
		// A 120-job batch with 2 failures on the OLDEST rows (queue
		// orders 1-2): the 100-row recent window holds no failed row, and
		// the paged batch fetch that would bring it in fails. The banner
		// (from the aggregate) reports 2 failures, but the action is
		// hidden while firstFailedJobId is null: clicking it would open
		// Recent activity and scroll to nothing.
		const all = batchJobList(120, 'req-1');
		all[0] = { ...all[0], status: 'error' };
		all[1] = { ...all[1], status: 'error' };
		// F-30: the paged fetch is deferred until "Show all", so 25 newer
		// audit rows make the toggle render. The recent window (newest 100)
		// is 25 audit + 75 batch rows, all done: no failed row, so the
		// Review action stays withheld until the paged fetch brings in the
		// oldest (failed) rows.
		const audit = auditJobList(25, 121);
		const recent = [...all, ...audit].sort((a, b) => b.created_at.localeCompare(a.created_at)).slice(0, 100);
		const batch = { ...batchAggregate('req-1', 120, 120), done: 118, failed: 2 };
		let batchPageFailing = true;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1]);
				if (params.get('batch_id') === 'req-1') {
					if (batchPageFailing) throw new Error('batch page unavailable');
					const offset = Number(params.get('offset') ?? 0);
					const limit = Number(params.get('limit') ?? 100);
					return { jobs: all.slice(offset, offset + limit), batch: null };
				}
				const limit = Number(params.get('limit') ?? 100);
				const sorted = [...recent].sort((a, b) => b.created_at.localeCompare(a.created_at));
				return { jobs: sorted.slice(0, limit), batch };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		recordQueuedJobs(batch.job_ids);
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(target.querySelector('.queue-banner-wrap')).not.toBeNull();
		}, { timeout: 4000 });

		// "Show all" lifts the bound and starts the (failing) deferred
		// paged fetch: the oldest (failed) rows stay out of the list.
		const more = Array.from(
			(target.querySelector('.job-history') as HTMLElement).querySelectorAll<HTMLButtonElement>('button.history-more')
		).find((b) => String(b.textContent).includes('older'));
		expect(more).not.toBeNull();
		more!.click();
		flushSync();
		// The failing fetch surfaces the retry control before the test
		// can recover it.
		await vi.waitFor(() => {
			expect(target.querySelector('.history-retry')).not.toBeNull();
		}, { timeout: 4000 });

		const reviewActions = () =>
			Array.from(target.querySelectorAll('button.batch-action')).filter((b) =>
				String(b.textContent).includes('Review')
			);
		// The banner is up (the aggregate is terminal) and the Dismiss
		// action renders, but with no failed row in the list the Review
		// action is withheld.
		expect(target.querySelector('.batch-action--icon')).not.toBeNull();
		expect(reviewActions()).toHaveLength(0);

		// The paged fetch recovers (via the F1 retry) and brings the
		// failed rows in: the action appears, aimed at the first failure.
		batchPageFailing = false;
		(target.querySelector('.history-retry') as HTMLButtonElement).click();
		flushSync();
		await vi.waitFor(() => {
			expect(reviewActions()).toHaveLength(1);
		}, { timeout: 4000 });
		expect(String(reviewActions()[0].textContent)).toContain('Review 2 failures');
	});

	it('disables the batch retry while a retry load is in flight, and re-enables it when the retry fails', async () => {
		// A 32-job batch whose offset-0 page fails: the retry control is
		// up and its button enabled (the load finished). A retry then
		// runs with every batch page gated in flight: while the load
		// runs the button is disabled, a second click starts nothing,
		// and when the retry fails the button is enabled again for the
		// next attempt. F-30: the paged fetch is deferred until "Show
		// all", so 25 newer audit rows make the toggle render; its click
		// starts the (failing) initial fetch.
		const jobs = [...batchJobList(32, 'req-1'), ...auditJobList(25, 33)];
		const batch = batchAggregate('req-1', 32, 32);
		let batchPageFails = true;
		const batchPageCalls = () =>
			getMock.mock.calls.filter((call) => String(call[0]).includes('batch_id=req-1')).length;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1]);
				if (params.get('batch_id') === 'req-1') {
					if (batchPageFails) throw new Error('batch page unavailable');
					const offset = Number(params.get('offset') ?? 0);
					const limit = Number(params.get('limit') ?? 100);
					return { jobs: jobs.slice(offset, offset + limit), batch: null };
				}
				const limit = Number(params.get('limit') ?? 100);
				const sorted = [...jobs].sort((a, b) => b.created_at.localeCompare(a.created_at));
				return { jobs: sorted.slice(0, limit), batch };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(target.querySelector('.job-history')).not.toBeNull();
		}, { timeout: 4000 });
		// "Show all" starts the (failing) deferred paged fetch.
		const more = Array.from(
			(target.querySelector('.job-history') as HTMLElement).querySelectorAll<HTMLButtonElement>('button.history-more')
		).find((b) => String(b.textContent).includes('older'));
		expect(more).not.toBeNull();
		more!.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.history-load-error')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		const retry = target.querySelector('.history-retry') as HTMLButtonElement;
		expect(retry).not.toBeNull();
		expect(retry.disabled).toBe(false); // the failed load has finished
		expect(batchPageCalls()).toBe(1); // only the failed offset-0 page

		// Retry with every batch page gated: the load is in flight, the
		// control stays up (the flag persists until the loop finishes),
		// and the button is disabled for its duration.
		const releasePages = gateBatchFetch(0);
		retry.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(batchPageCalls()).toBe(2); // the retry's offset-0 page
			},
			{ timeout: 4000 }
		);
		expect(retry.disabled).toBe(true);
		// A second click while the load is in flight is a no-op: no new
		// paged loop starts.
		retry.click();
		flushSync();
		expect(batchPageCalls()).toBe(2);

		// The retry fails: the load is over, the flag is set again, and
		// the button is enabled for the next attempt.
		releasePages();
		flushSync();
		await vi.waitFor(
			() => {
				expect(retry.disabled).toBe(false);
			},
			{ timeout: 4000 }
		);
		expect(target.querySelector('.history-load-error')).not.toBeNull();
		expect(batchPageCalls()).toBe(2); // the retry's single offset-0 attempt
	});

	it('disables the batch retry while a retry load is in flight, and a second click does not double-append rows', async () => {
		// A 32-job batch whose offset-16 page fails: the retry control is
		// up. Clicking retry starts a paged fetch that is held in flight
		// (gated) — while it runs the button is disabled, so a second
		// click is a no-op that starts no second paged loop; and once
		// the retry lands, every batch row is appended exactly once.
		// F-30: the paged fetch is deferred until "Show all", so 25 newer
		// audit rows make the toggle render; its click starts the
		// (failing) initial fetch.
		const jobs = [...batchJobList(32, 'req-1'), ...auditJobList(25, 33)];
		const batch = batchAggregate('req-1', 32, 32);
		let batchPageFails = true;
		const batchPageCalls = () =>
			getMock.mock.calls.filter((call) => String(call[0]).includes('batch_id=req-1')).length;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1]);
				if (params.get('batch_id') === 'req-1') {
					if (batchPageFails) throw new Error('batch page unavailable');
					const offset = Number(params.get('offset') ?? 0);
					const limit = Number(params.get('limit') ?? 100);
					return { jobs: jobs.slice(offset, offset + limit), batch: null };
				}
				const limit = Number(params.get('limit') ?? 100);
				const sorted = [...jobs].sort((a, b) => b.created_at.localeCompare(a.created_at));
				return { jobs: sorted.slice(0, limit), batch };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(target.querySelector('.job-history')).not.toBeNull();
		}, { timeout: 4000 });
		// "Show all" starts the (failing) deferred paged fetch.
		const more = Array.from(
			(target.querySelector('.job-history') as HTMLElement).querySelectorAll<HTMLButtonElement>('button.history-more')
		).find((b) => String(b.textContent).includes('older'));
		expect(more).not.toBeNull();
		more!.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.history-load-error')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		const retry = target.querySelector('.history-retry') as HTMLButtonElement;
		expect(retry).not.toBeNull();
		expect(retry.disabled).toBe(false); // the initial load finished (failed)

		// Gate every batch page, then retry: the load is in flight.
		batchPageFails = false;
		const releasePages = gateBatchFetch(0);
		retry.click();
		flushSync();
		await vi.waitFor(
			() => {
				// The retry's offset-0 page is the gated in-flight call.
				expect(batchPageCalls()).toBe(2); // failed initial 0 + retry 0
			},
			{ timeout: 4000 }
		);
		// In flight: the control stays up (the error flag persists until
		// the loop finishes) with its button disabled, so a second
		// click starts no second paged loop.
		expect(retry.disabled).toBe(true);
		retry.click();
		flushSync();
		expect(batchPageCalls()).toBe(2);

		// Release the gate: the retry lands both pages, the flag clears,
		// and the history renders every batch row exactly once.
		releasePages();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.history-load-error')).toBeNull();
			},
			{ timeout: 4000 }
		);
		await vi.waitFor(
			() => {
				expect(batchPageCalls()).toBe(3); // the retry's offset-16 page
			},
			{ timeout: 4000 }
		);
		const recordIds = () =>
			Array.from(target.querySelectorAll<HTMLElement>('.job-record[data-job-id]')).map(
				(el) => el.dataset.jobId
			);
		// All 57 rows (25 legacy + 32 batch) fit in the initial 100-row
		// window, so they are in the list from the start; "Show all"
		// reveals them all, and the paged fetch appends nothing new (the
		// known-ids filter drops what the list already holds). The count
		// and the no-duplicates check confirm the two paged attempts
		// never double-append a row.
		await vi.waitFor(
			() => {
				const rendered = recordIds();
				expect(rendered).toHaveLength(57);
				expect(new Set(rendered).size).toBe(57); // no duplicate ids
			},
			{ timeout: 4000 }
		);
	});

	it('renders the batch retry when the batch is all active and no past jobs exist', async () => {
		// A 120-job batch that is entirely queued: /jobs?limit=100 holds
		// the newest 100 active rows, so pastJobs is empty and the Recent
		// activity disclosure never renders, while the batch's 20 tail rows
		// are past the window — the initial load must page them in (there
		// is no "Show all" to defer to). If that paged fetch fails, the
		// missing rows must still be retriable: the error control renders
		// in the activity region, independent of the disclosure.
		const jobs = batchJobList(120, 'req-1').map((job) => ({ ...job, status: 'queued' as const }));
		const batch = {
			...batchAggregate('req-1', 120, 120),
			done: 0,
			in_flight: 0,
			all_terminal: false,
			started_at: '2026-01-01 00:00:00',
			finished_at: null
		};
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1]);
				if (params.get('batch_id') === 'req-1') throw new Error('batch page unavailable');
				const limit = Number(params.get('limit') ?? 100);
				const sorted = [...jobs].sort((a, b) => b.created_at.localeCompare(a.created_at));
				return { jobs: sorted.slice(0, limit), batch };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(getMock.mock.calls.some((call) => String(call[0]).includes('batch_id=req-1'))).toBe(true);
			},
			{ timeout: 4000 }
		);
		// The disclosure is absent (no past jobs), yet the failed batch
		// load surfaces its retry in the activity region.
		expect(target.querySelector('.job-history')).toBeNull();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.history-load-error')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		const alert = target.querySelector('.history-load-error');
		expect(alert?.getAttribute('role')).toBe('alert');
		const retry = target.querySelector('.history-retry') as HTMLButtonElement;
		expect(retry).not.toBeNull();
		// The retry re-runs the paged fetch (the mock now succeeds).
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs?')) {
				const params = new URLSearchParams(path.split('?')[1]);
				if (params.get('batch_id') === 'req-1') {
					const offset = Number(params.get('offset') ?? 0);
					const limit = Number(params.get('limit') ?? 100);
					return { jobs: jobs.slice(offset, offset + limit), batch: null };
				}
				const limit = Number(params.get('limit') ?? 100);
				const sorted = [...jobs].sort((a, b) => b.created_at.localeCompare(a.created_at));
				return { jobs: sorted.slice(0, limit), batch };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		retry.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.history-load-error')).toBeNull();
			},
			{ timeout: 4000 }
		);
		expect(getMock.mock.calls.filter((call) => String(call[0]).includes('offset=16'))).toHaveLength(1);
	});
});

describe('queue page ready-row actions', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		delMock.mockReset();
		streamEventsMock.mockClear();
		sseHandlers.clear();
		sessionStorage.clear();
		localStorage.clear();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	// Mount the page with one matched (ready) book and no jobs, so the
	// ready list renders its row actions.
	function mountReady() {
		const readyBooks = [{ ...bookFixture(1), status: 'matched' }];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) return { books: readyBooks, total: 1, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs')) return { jobs: [], batch: null };
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
	}

	// Mount the page with TWO matched (ready) books and no jobs, so a
	// per-row action can be checked against the whole ready list.
	function mountTwoReadyForScope() {
		const readyBooks = [
			{ ...bookFixture(1), status: 'matched' },
			{ ...bookFixture(2), status: 'matched' }
		];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) return { books: readyBooks, total: 2, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs')) return { jobs: [], batch: null };
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
	}

	function findButton(text: string): HTMLButtonElement {
		const button = Array.from(target.querySelectorAll('button')).find((b) =>
			String(b.textContent).includes(text)
		);
		expect(button).not.toBeUndefined();
		return button as HTMLButtonElement;
	}

	it('unqueues a ready book back to pending and refreshes the list', async () => {
		mountReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		const unqueue = findButton('Unqueue');
		unqueue.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(putMock).toHaveBeenCalledWith('/books/1', { status: 'pending' });
			},
			{ timeout: 4000 }
		);
		// The book list reloads after the PUT.
		await vi.waitFor(
			() => {
				expect(getMock.mock.calls.filter((call) => String(call[0]).includes('status=matched')).length).toBeGreaterThan(1);
			},
			{ timeout: 4000 }
		);
	});

	it('skips the unqueue PUT for a book a queued job owns', async () => {
		// Regression for the client-side Unqueue guard: a book whose id is
		// in the active set (a queued/running job owns it) must NOT receive
		// a PUT /books/{id} when Unqueue is triggered for it — the server's
		// active-job guard refuses it (409), so it would surface as a
		// spurious error. The guard lives in the shared runUnqueue path, so
		// the per-row, bulk, and error-Retry entry points all honor it.
		//
		// The reachable race: the book's unqueue fails while it is Ready (the
		// error alert's Retry is armed with it as the target), and a job for
		// it becomes active before the Retry lands. The armed Retry must skip
		// the PUT instead of racing the server's 409.
		const readyBooks = [{ ...bookFixture(1), status: 'matched' }];
		// The job's canonical status, read by the single-job poll. The test
		// flips it through the job's live stream to drive the race.
		let jobStatus: string = 'queued';
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) return { books: readyBooks, total: 1, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			// Single-job poll: the canonical state the page reads for the job.
			if (path.startsWith('/jobs/')) {
				return { ...jobFixture('job-active', 1, 1), status: jobStatus };
			}
			if (path.startsWith('/jobs')) {
				return { jobs: [{ ...jobFixture('job-active', 1, 1), status: jobStatus }], batch: null };
			}
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
		// The delayed load (200ms) gates the page body: wait for the
		// initial jobs response AND the settled body (the queued job's
		// active card renders) before driving the race.
		await vi.waitFor(
			() => {
				expect(getMock.mock.calls.some((call) => String(call[0]) === '/jobs?limit=100')).toBe(true);
				expect(target.querySelector('.queue-columns')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		flushSync();

		// The job is queued (active): the book's Ready row is excluded.
		expect(target.querySelector('.queue-row')).toBeNull();

		// Flip the job terminal through its live stream: the book re-enters
		// the Ready list and its row renders.
		jobStatus = 'done';
		sseHandlers.get('/api/jobs/job-active/stream')?.('{"status":"done"}');
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// Fail the unqueue for the book: the error alert's Retry is armed
		// with the book as its target.
		putMock.mockRejectedValueOnce(new Error('server refused'));
		findButton('Unqueue').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.alert-retry')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// Flip the job back to queued (active) through the stream: the book
		// leaves the Ready list again, but the armed Retry still targets it.
		jobStatus = 'queued';
		sseHandlers.get('/api/jobs/job-active/stream')?.('{"status":"queued"}');
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).toBeNull();
			},
			{ timeout: 4000 }
		);

		// The Retry must skip the PUT for the now-active book (the guard):
		// no PUT /books/{id} is dispatched for the active-book's book.
		putMock.mockClear();
		(target.querySelector('.alert-retry') as HTMLButtonElement).click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(putMock).not.toHaveBeenCalledWith('/books/1', { status: 'pending' });
			},
			{ timeout: 2000 }
		);
	});

	it('keeps the local view truthful when the post-unqueue refresh GET fails', async () => {
		// runUnqueue applies the PUT's change to the local books array
		// BEFORE calling loadBooks(); loadBooks swallows its errors and
		// keeps the old list. If the refresh GET fails after the unqueue
		// succeeded, the local view must still reflect the successful
		// mutation: Book 1 leaves the ready list and shows as pending.
		mountReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// The PUT succeeds; the matched/pending list refresh is unavailable.
		putMock.mockResolvedValue(undefined);
		const original = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) throw new Error('book list unavailable');
			return original(path);
		});

		findButton('Unqueue').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(putMock).toHaveBeenCalledWith('/books/1', { status: 'pending' });
			},
			{ timeout: 4000 }
		);
		await vi.waitFor(
			() => {
				// The local view reflects the successful unqueue even though
				// the refresh GET failed: no ready row, and the book shows as
				// pending in "Needs a metadata match".
				expect(target.querySelector('.queue-row')).toBeNull();
				expect(target.querySelector('.pending-row')!.textContent).toContain('Book 1');
				expect(target.querySelector('.pending-row')!.textContent).toContain('Needs match');
			},
			{ timeout: 4000 }
		);
		// The refresh GET really did fail: the list calls went out, the
		// mock threw, and the page kept its local list (no reconciliation).
		expect(
			getMock.mock.calls.filter((call) => String(call[0]).startsWith('/books?')).length
		).toBeGreaterThan(0);
	});

	it('keeps the local view truthful when the post-removal refresh GET fails', async () => {
		// confirmRemove removes each successfully deleted book from the
		// local books array BEFORE calling loadBooks(), and loadBooks
		// swallows its errors. When the refresh GET fails after the delete
		// succeeded, the local view must still reflect the successful
		// removal: the deleted book no longer shows as Ready.
		mountReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// The DELETE succeeds; the matched/pending list refresh is unavailable.
		delMock.mockResolvedValue(undefined);
		const original = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) throw new Error('book list unavailable');
			return original(path);
		});

		findButton('Remove…').click();
		flushSync();
		findButton('Remove 1 book').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledWith('/books/1');
			},
			{ timeout: 4000 }
		);
		await vi.waitFor(
			() => {
				// The local view reflects the successful removal even though
				// the refresh GET failed: the book is gone from the ready
				// list (the empty state renders instead of a Ready row).
				expect(target.querySelector('.queue-row')).toBeNull();
				expect(target.querySelector('.queue-empty')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		expect(
			getMock.mock.calls.filter((call) => String(call[0]).startsWith('/books?')).length
		).toBeGreaterThan(0);
	});

	it('discards a stale book-list response that a local mutation outlived', async () => {
		// Regression for the stale-snapshot hazard: a refresh whose GET was
		// dispatched BEFORE a local delete/unqueue mutation can settle AFTER
		// that mutation's local update, overwriting `books` with its
		// pre-mutation snapshot and putting the removed/unqueued book back.
		// loadBooks() must discard a response whose generation is older than
		// the latest local mutation.
		//
		// The mutation's OWN refresh is never the race: it runs after the
		// generation bump, so its response captures the NEW generation and is
		// applied. The race is a refresh dispatched BEFORE the mutation whose
		// response lands AFTER it — e.g. a refresh in flight while a queued
		// job's row goes terminal, outliving a removal started at the same
		// instant.
		//
		// Drive the race through the job-terminal path: the book is matched
		// while its job runs, so its Ready row is held out of the list by the
		// active-job guard. Flipping the job terminal dispatches
		// loadBooks() — the PRE-mutation refresh — held on a gate and
		// resolving to the PRE-delete snapshot (the server still serves the
		// book as matched). Once the book re-enters the Ready list, the
		// removal runs: the local list drops the book and bumps the
		// generation while the stale refresh is still held. Releasing the
		// gate makes the stale (older-generation) response land; the
		// generation guard must discard it — the removed book must NOT
		// reappear.
		const readyBooks = [{ ...bookFixture(1), status: 'matched' }];
		// The running job's book: while it runs, the book's Ready row is
		// held out of the list (the active set owns it).
		const jobRunning = { ...jobFixture('job-running', 1, 1), status: 'running' };
		// The job's canonical status, read by the single-job poll. The test
		// flips it to terminal through the job's live stream.
		let jobStatus: string = 'running';
		// The server's book state: it still serves the book as matched until
		// the DELETE lands.
		let serverHasBook = true;
		const gate = Promise.withResolvers<void>();
		let gateArmed = false;
		// The PRE-mutation refresh's settle: the page's loadBooks() awaits
		// its GET, so capturing the armed matched GET's response promise is
		// the deterministic signal that the (stale) refresh landed — no
		// real-time guess.
		let staleRefresh: Promise<unknown> | null = null;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) {
					// The armed matched GET is the PRE-mutation refresh: the
					// page's own loadBooks(), dispatched by the job-terminal
					// path. It resolves to its PRE-delete snapshot (the
					// server still serves the book as matched when it was
					// dispatched — the delete has not propagated yet).
					if (gateArmed) {
						gateArmed = false;
						const response = (async () => {
							await gate.promise;
							return { books: readyBooks, total: 1, page: 0, limit: 100 };
						})();
						staleRefresh = response;
						return response;
					}
					return {
						books: serverHasBook ? readyBooks : [],
						total: serverHasBook ? 1 : 0,
						page: 0,
						limit: 100
					};
				}
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs/')) return { ...jobRunning, status: jobStatus };
			if (path.startsWith('/jobs')) return { jobs: [jobRunning], batch: null };
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		// The DELETE propagates: after it lands the server no longer serves
		// the book, so a post-delete refresh serves the empty list.
		delMock.mockImplementation(async () => {
			serverHasBook = false;
		});

		component = mount(ProcessPage, { target });
		flushSync();
		// Wait for the initial load to settle: the body renders (the active
		// job card and its live stream) and the book's Ready row is held out
		// by the active-job guard while the job runs.
		await vi.waitFor(
			() => {
				expect(target.querySelector('.active-jobs')).not.toBeNull();
				expect(sseHandlers.size).toBeGreaterThan(0);
				expect(target.querySelector('.queue-row')).toBeNull();
			},
			{ timeout: 4000 }
		);

		// Arm the gate and flip the job terminal through its live stream: the
		// page marks the row terminal, polls the canonical row, and once that
		// lands refreshAfterTerminal dispatches loadBooks() — the
		// PRE-mutation refresh, held on the gate (the armed matched GET).
		gateArmed = true;
		jobStatus = 'done';
		sseHandlers.get('/api/jobs/job-running/stream')?.('{"status":"done"}');
		flushSync();
		// The armed refresh is in flight (dispatched, held on the gate). The
		// job is now terminal, so the book re-enters the Ready list and its
		// row renders (the held refresh has not overwritten the list).
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// The pre-mutation refresh is held on the gate. Now run the removal:
		// the local list drops the book and bumps the generation BEFORE the
		// stale response lands.
		findButton('Remove…').click();
		flushSync();
		findButton('Remove 1 book').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledWith('/books/1');
			},
			{ timeout: 4000 }
		);
		// The removal landed its local update: the book is gone from the
		// list even though the stale refresh has not settled yet.
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).toBeNull();
			},
			{ timeout: 4000 }
		);

		// Release the held PRE-mutation refresh: its response is the
		// PRE-delete snapshot (the book still matched), dispatched BEFORE
		// the mutation's generation bump. The generation guard must discard
		// it — the removed book must NOT reappear.
		gate.resolve();
		// Await the stale refresh's own settle: the page's loadBooks()
		// awaited this GET, so once it resolves the stale response has
		// landed. Drain the microtask queue so the page's continuation
		// (the guard's discard, or the apply) runs and flushSync sees the
		// settled list — deterministic, no real-time guess.
		await staleRefresh!;
		await Promise.resolve();
		await Promise.resolve();
		await Promise.resolve();
		flushSync();
		// The book did NOT reappear: no ready row for it.
		expect(target.querySelector('.queue-row')).toBeNull();
	});

	it('opens the removal dialog listing the ready books', async () => {
		mountReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		findButton('Remove…').click();
		flushSync();
		const dialog = target.querySelector('.modal-stub');
		expect(dialog).not.toBeNull();
		// The dialog lists the ready book by title.
		expect(dialog!.textContent).toContain('Book 1');
		// Nothing is deleted before the operator confirms.
		expect(delMock).not.toHaveBeenCalled();
	});

	it('scopes a per-row Remove to that row, not the whole ready list', async () => {
		// Regression for the P0: a row's Remove… must delete only that
		// row's book, never every ready book.
		mountTwoReadyForScope();
		await vi.waitFor(
			() => {
				expect(target.querySelectorAll('.queue-row').length).toBe(2);
			},
			{ timeout: 4000 }
		);

		// Click the SECOND row's Remove… (Book 2), leaving Book 1 alone.
		const removeButtons = Array.from(target.querySelectorAll('button')).filter((b) =>
			String(b.textContent).includes('Remove…')
		);
		expect(removeButtons.length).toBe(2);
		(removeButtons[1] as HTMLButtonElement).click();
		flushSync();
		const dialog = target.querySelector('.modal-stub');
		expect(dialog).not.toBeNull();
		// The dialog lists only Book 2 — not Book 1.
		expect(dialog!.textContent).toContain('Book 2');
		expect(dialog!.textContent).not.toContain('Book 1');
		// The counted action names one book.
		expect(findButton('Remove 1 book')).not.toBeUndefined();

		findButton('Remove 1 book').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledWith('/books/2');
			},
			{ timeout: 4000 }
		);
		// Only the one book is deleted.
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/2']);
	});

	it('removes a book after confirming the dialog', async () => {
		mountReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		findButton('Remove…').click();
		flushSync();
		const confirm = findButton('Remove 1 book');
		confirm.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledWith('/books/1');
			},
			{ timeout: 4000 }
		);
	});

	it('keeps the dialog open and the book selected when a delete fails', async () => {
		mountReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		delMock.mockRejectedValueOnce(new Error('server refused'));
		findButton('Remove…').click();
		flushSync();
		findButton('Remove 1 book').click();
		flushSync();
		// The delete is asynchronous: the dialog opens synchronously, but the
		// failure only surfaces (and the alert renders) once the rejected
		// delete settles. Wait for that state, not merely the open dialog.
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledTimes(1);
				expect(target.querySelector('.modal-stub')!.querySelector('[role="alert"]')!.textContent).toContain(
					'server refused'
				);
			},
			{ timeout: 4000 }
		);
		// The failed delete surfaces the error and the dialog stays open
		// with the survivor still listed for a Retry.
		expect(target.querySelector('.modal-stub')!.textContent).toContain('Book 1');
	});

	it('keeps only the survivors in the dialog and re-deletes exactly the survivor on Retry', async () => {
		// The findIndex+slice survivor branch is an identity for a one-book
		// list: the first (and only) delete fails, so the "survivors" are
		// the whole list. This drives a two-book list where the FIRST
		// delete succeeds and the LATER one fails, so the dialog must list
		// only the failed book (the survivor) and the Retry must re-delete
		// exactly it — never the book that was already deleted.
		const readyBooks = [
			{ ...bookFixture(1), status: 'matched' },
			{ ...bookFixture(2), status: 'matched' }
		];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched'))
					return { books: readyBooks, total: 2, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs')) return { jobs: [], batch: null };
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		// Book 1 deletes fine; book 2 is refused (the loop breaks there).
		delMock.mockResolvedValueOnce(undefined);
		delMock.mockRejectedValueOnce(new Error('server refused'));
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelectorAll('.queue-row').length).toBe(2);
			},
			{ timeout: 4000 }
		);

		// Select both ready books and open the bulk removal dialog.
		const boxes = target.querySelectorAll<HTMLInputElement>('.queue-check input');
		for (const box of Array.from(boxes)) {
			box.click();
		}
		flushSync();
		findButton('Remove selected…').click();
		flushSync();
		expect(findButton('Remove 2 books')).not.toBeUndefined();

		findButton('Remove 2 books').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledTimes(2);
				expect(target.querySelector('.modal-stub')!.querySelector('[role="alert"]')!.textContent).toContain(
					'server refused'
				);
			},
			{ timeout: 4000 }
		);

		// The dialog stays open listing ONLY the survivor (Book 2, the
		// failed book): Book 1 was deleted and must not be re-offered.
		const dialog = target.querySelector('.modal-stub')!;
		const listed = Array.from(dialog.querySelectorAll('li')).map((li) => li.textContent);
		expect(listed).toEqual(['Book 2']);
		expect(dialog.textContent).not.toContain('Book 1');

		// The page alert's Retry re-opens the dialog for the survivors;
		// confirming re-runs the real delete against exactly the survivor.
		const retry = target.querySelector('.alert-retry') as HTMLButtonElement;
		retry.click();
		flushSync();
		expect(findButton('Remove 1 book')).not.toBeUndefined();
		findButton('Remove 1 book').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledTimes(3);
			},
			{ timeout: 4000 }
		);
		// Exactly one more DELETE, for the survivor: no re-delete of Book 1
		// (already deleted).
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/2', '/books/2']);
	});

	it('re-runs the real removal on the alert Retry, not merely dismisses it', async () => {
		mountReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// The first delete fails; the survivor stays listed.
		delMock.mockRejectedValueOnce(new Error('server refused'));
		findButton('Remove…').click();
		flushSync();
		findButton('Remove 1 book').click();
		flushSync();
		// The delete is asynchronous: wait for the rejected delete to settle
		// and the page alert (with its Retry) to render before acting on it.
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledTimes(1);
				expect(target.querySelector('.alert-retry')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// The page alert's Retry re-opens the dialog for the survivors so
		// the operator confirms the retry; confirming then re-runs the real
		// delete against them.
		const retry = target.querySelector('.alert-retry') as HTMLButtonElement;
		retry.click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.modal-stub')!.textContent).toContain('Book 1');
			},
			{ timeout: 4000 }
		);
		findButton('Remove 1 book').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(delMock).toHaveBeenCalledTimes(2);
			},
			{ timeout: 4000 }
		);
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/1']);
	});

	it('blocks the row-action Retry while a queue mutation is in flight', async () => {
		// The queueBusy guard serializes every queue mutation. After a
		// failed Unqueue the error alert's Retry is the one entry point that
		// could fire a PUT /books/{id} while a POST /process is in flight —
		// the exact overlap the guard forbids. This test drives that overlap:
		// fail an Unqueue (the alert appears), select the book, start a batch
		// (POST /process in flight), and assert the Retry is blocked while
		// the mutation runs.
		const readyBooks = [{ ...bookFixture(1), status: 'matched' }];
		const { promise: postGate, resolve: resolvePost } = Promise.withResolvers<{
			jobs: ProcessingJob[];
			batch_id: string;
		}>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) return { books: readyBooks, total: 1, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs')) return { jobs: [], batch: null };
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		postMock.mockImplementation((_path: string, _body: unknown) => postGate);
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// Fail the row Unqueue so the error alert (with its Retry) appears.
		putMock.mockRejectedValueOnce(new Error('server refused'));
		findButton('Unqueue').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.alert-retry')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		// The alert is live while the queue is idle.
		expect((target.querySelector('.alert-retry') as HTMLButtonElement).disabled).toBe(false);

		// Select the book and start a batch: POST /process is now in flight.
		const checkbox = target.querySelector('.queue-check input') as HTMLInputElement;
		checkbox.click();
		flushSync();
		findButton('Start processing').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(postMock).toHaveBeenCalled();
			},
			{ timeout: 4000 }
		);

		// While the POST is in flight the Retry is blocked, so a click can
		// never issue the PUT /books/{id} that would race the batch.
		expect((target.querySelector('.alert-retry') as HTMLButtonElement).disabled).toBe(true);
		// Let the POST settle so the test tears down cleanly.
		resolvePost({ jobs: [], batch_id: 'req-guard' });
		await postGate;
	});

	it('clears the row-action error when a batch starts, so its Retry never replays stale targets', async () => {
		// Regression for the stale-PUT hazard: a failed Unqueue leaves the
		// book selected and the alert's Retry armed. Starting a batch that
		// includes the book queues it, and a surviving stale error would
		// re-arm a PUT /books/{id} against a book with a queued job. The
		// successful start clears the row-action error state, so no Retry
		// exists after the batch is queued.
		const readyBooks = [{ ...bookFixture(1), status: 'matched' }];
		const { promise: postGate, resolve: resolvePost } = Promise.withResolvers<{
			jobs: ProcessingJob[];
			batch_id: string;
		}>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) return { books: readyBooks, total: 1, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs')) return { jobs: [], batch: null };
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		postMock.mockImplementation((_path: string, _body: unknown) => postGate);
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// Fail the row Unqueue so the error alert (with its Retry) appears.
		putMock.mockRejectedValueOnce(new Error('server refused'));
		findButton('Unqueue').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.alert-retry')).not.toBeNull();
			},
			{ timeout: 4000 }
		);

		// Select the book and start a batch that includes it.
		const checkbox = target.querySelector('.queue-check input') as HTMLInputElement;
		checkbox.click();
		flushSync();
		findButton('Start processing').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(postMock).toHaveBeenCalled();
			},
			{ timeout: 4000 }
		);

		// The batch is queued: the stale row-action error is cleared, so the
		// alert is gone and no Retry can re-arm a PUT against the queued book.
		resolvePost({ jobs: [], batch_id: 'req-stale-clear' });
		await postGate;
		await vi.waitFor(
			() => {
				expect(target.querySelector('.alert-retry')).toBeNull();
			},
			{ timeout: 4000 }
		);
		// No stale PUT was dispatched after the batch: the only PUT in this
		// test is the failed Unqueue itself.
		expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']);
	});
});

describe('queue page bulk bar', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		delMock.mockReset();
		streamEventsMock.mockClear();
		sseHandlers.clear();
		sessionStorage.clear();
		localStorage.clear();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	// Mount the page with two matched (ready) books and no jobs.
	function mountTwoReady() {
		const readyBooks = [
			{ ...bookFixture(1), status: 'matched' },
			{ ...bookFixture(2), status: 'matched' }
		];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (path.includes('status=matched')) return { books: readyBooks, total: 2, page: 0, limit: 100 };
				return { books: [], total: 0, page: 0, limit: 100 };
			}
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/jobs')) return { jobs: [], batch: null };
			if (path.startsWith('/books/')) return bookFixture(Number(path.split('/').pop()));
			return {};
		});
		component = mount(ProcessPage, { target });
		flushSync();
	}

	function findButton(text: string): HTMLButtonElement {
		const button = Array.from(target.querySelectorAll('button')).find((b) =>
			String(b.textContent).includes(text)
		);
		expect(button).not.toBeUndefined();
		return button as HTMLButtonElement;
	}

	// The row checkboxes follow the select-all control in DOM order.
	function selectAll() {
		const boxes = target.querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
		(boxes[0] as HTMLInputElement).click();
		flushSync();
	}

	it('shows the bulk bar only when books are selected', async () => {
		mountTwoReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		expect(target.querySelector('.bulk-bar')).toBeNull();

		selectAll();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.bulk-bar')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		// The selection count lives in the bar's accessible label (the
		// toolbar already shows the visible "N selected of M"), not a
		// duplicated on-screen count.
		expect(target.querySelector('.bulk-bar')!.getAttribute('aria-label')).toContain('2 selected');
	});

	it('unqueues every selected book from the bulk bar', async () => {
		mountTwoReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		selectAll();
		findButton('Unqueue selected').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(putMock).toHaveBeenCalledWith('/books/1', { status: 'pending' });
				expect(putMock).toHaveBeenCalledWith('/books/2', { status: 'pending' });
			},
			{ timeout: 4000 }
		);
	});

	it('opens the removal dialog for the selected books', async () => {
		mountTwoReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		selectAll();
		findButton('Remove selected…').click();
		flushSync();
		const dialog = target.querySelector('.modal-stub');
		expect(dialog).not.toBeNull();
		expect(dialog!.textContent).toContain('Book 1');
		expect(dialog!.textContent).toContain('Book 2');
		expect(delMock).not.toHaveBeenCalled();
	});

	it('clears the selection from the bulk bar', async () => {
		mountTwoReady();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.queue-row')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
		selectAll();
		findButton('Clear').click();
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('.bulk-bar')).toBeNull();
			},
			{ timeout: 4000 }
		);
	});
});

describe('queue upgrade review', () => {
	let target: HTMLElement;
	let component: Record<string, any> | null;

	function configureApi(
		review: unknown,
		selectedBookCount = 1,
		queuedJobs: { id: string; book_id: number }[] = [{ id: 'job-upgrade', book_id: 1 }]
	) {
		const books = Array.from({ length: selectedBookCount }, (_, index) => ({
			...bookFixture(index + 1),
			title: index === 0 ? 'The Hunger Games' : `Book ${index + 1}`,
			status: 'matched'
		}));
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?status=matched')) return { books, total: books.length, page: 0, limit: 100 };
			if (path.startsWith('/books?status=pending')) return { books: [], total: 0, page: 0, limit: 100 };
			if (path.startsWith('/output-profiles')) return { profiles: [] };
			if (path.startsWith('/directories?')) {
				const folder = new URLSearchParams(path.split('?')[1]).get('path');
				return { path: folder, entries: folder === '/output' ? [{ name: 'New editions', path: '/output/New editions', type: 'dir' }] : [] };
			}
			if (path.startsWith('/jobs/')) {
				const id = path.split('/').pop() || 'job-upgrade';
				const bookId = id.endsWith('-2') ? 2 : 1;
				return { ...jobFixture(id, bookId, bookId, 'batch-upgrade'), status: 'queued', started_at: null, completed_at: null };
			}
			if (path.startsWith('/jobs')) return { jobs: [], batch: null };
			if (path.startsWith('/books/')) return books[0];
			return {};
		});
		postMock.mockResolvedValueOnce({ jobs: [], upgrade_review: review });
		postMock.mockResolvedValueOnce({
			jobs: queuedJobs,
			batch_id: 'batch-upgrade',
			output_dir: '/output',
			output_scheme: '{title}'
		});
	}

	async function beginReview(
		review: unknown,
		selectedBookCount = 1,
		queuedJobs?: { id: string; book_id: number }[]
	): Promise<HTMLDialogElement> {
		configureApi(review, selectedBookCount, queuedJobs);
		component = mount(ProcessPage, { target });
		flushSync();
		await vi.waitFor(() => expect(target.querySelector('.queue-check input')).not.toBeNull(), { timeout: 4000 });
		for (const input of Array.from(target.querySelectorAll('.queue-check input')).slice(0, selectedBookCount)) {
			(input as HTMLInputElement).click();
		}
		flushSync();
		const start = Array.from(target.querySelectorAll('button')).find((button) => button.textContent?.includes('Start processing'));
		expect(start).toBeDefined();
		start!.click();
		flushSync();
		await vi.waitFor(() => expect(target.querySelector('dialog')?.open).toBe(true), { timeout: 4000 });
		return target.querySelector('dialog') as HTMLDialogElement;
	}

	beforeEach(() => {
		getMock.mockReset();
		postMock.mockReset();
		streamEventsMock.mockClear();
		sseHandlers.clear();
		sessionStorage.clear();
		localStorage.clear();
		component = null;
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		if (component) unmount(component);
		target.remove();
	});

	it('confirms exact replacement and optional retirement before queueing', async () => {
		const review = {
			token: 'review-token',
			queueable_book_ids: [1],
			coverage: { complete: true, state: 'complete' },
			books: [{
				book_id: 1,
				title: 'The Hunger Games',
				source: { title: 'The Hunger Games', authors: ['Suzanne Collins'], narrators: ['Tatiana Maslany'], codec: 'AAC', audio_bitrate_bps: 64000, duration_seconds: 38100, size_bytes: 180000000, quality_partial: true },
				destination_path: '/output/The Hunger Games.m4b',
				candidates: [
					{ id: 'exact-output', path: '/output/The Hunger Games.m4b', exact_destination: true, evidence: ['ASIN match'], title: 'The Hunger Games: Special Edition', authors: ['Suzanne Collins'], narrators: ['Tatiana Maslany'], codec: 'AAC', audio_bitrate_bps: 256000, duration_seconds: 38100, size_bytes: 720000000 },
					{ id: 'separate-copy', path: '/output/legacy-copy.m4b', exact_destination: false, evidence: ['Title-only suggestion'], title: 'The Hunger Games', authors: ['Suzanne Collins'], codec: 'AAC', audio_bitrate_bps: 128000, duration_seconds: 38100, size_bytes: 360000000 }
				]
			}]
		};
		const dialog = await beginReview(review);
		expect(dialog.textContent).toContain('Review possible audiobook upgrades');
		const changes = dialog.querySelector('[aria-label="Audio changes"]');
		const bitrateChart = changes?.querySelector('[aria-label="Bitrate"]');
		const sizeChart = changes?.querySelector('[aria-label="File size"]');
		expect(Array.from(bitrateChart!.querySelectorAll('dd'), (row) => row.textContent?.trim())).toEqual(['256.0 kb/s', '64.0 kb/s']);
		expect(Array.from(sizeChart!.querySelectorAll('dd'), (row) => row.textContent?.trim())).toEqual(['720.0 MB', '180.0 MB']);
		expect(sizeChart?.textContent).toContain('−540.0 MB');
		expect(changes?.textContent).toContain('No change');
		const fileDetails = Array.from(dialog.querySelectorAll('details')).find((details) => details.textContent?.includes('256.0 kb/s'))!;
		expect(fileDetails.textContent).toContain('The Hunger Games: Special Edition');
		expect(fileDetails.open).toBe(false);
		fileDetails.open = true;
		expect(fileDetails.textContent).toContain('Some audio details are incomplete');
		const radios = dialog.querySelectorAll<HTMLInputElement>('input[type="radio"]');
		const retire = dialog.querySelector<HTMLInputElement>('input[type="checkbox"]');
		const skip = Array.from(radios).find((radio) => radio.labels?.[0].textContent?.trim() === 'Skip processing')!;
		expect(skip.checked).toBe(true);
		expect(retire?.getAttribute('aria-label')).toContain('legacy-copy.m4b');
		expect(retire?.disabled).toBe(true);
		radios[0].click();
		flushSync();
		expect(radios[0].checked).toBe(true);
		expect(retire?.disabled).toBe(false);
		retire?.click();
		flushSync();
		expect(retire?.closest('label')?.textContent).toContain('Will remove after processing');
		skip.click();
		flushSync();
		expect(retire?.checked).toBe(false);
		expect(retire?.disabled).toBe(true);
		radios[0].click();
		flushSync();
		retire?.click();
		flushSync();
		const queue = Array.from(dialog.querySelectorAll('button')).find((button) => button.textContent?.includes('Queue 1 book'));
		expect(queue).toBeDefined();
		queue!.click();
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalledTimes(2), { timeout: 4000 });
		const submitted = postMock.mock.calls[1][1] as Record<string, any>;
		expect(submitted.upgrade_review_token).toBe('review-token');
		expect(submitted.upgrade_decisions).toEqual([{
			book_id: 1,
			queue: true,
			replace_candidate_id: 'exact-output',
			retire_candidate_ids: ['separate-copy']
		}]);
	});

	it('keeps both files at an exact collision without replacing or retiring media', async () => {
		const alternatePath = '/output/The Hunger Games (new).m4b';
		const dialog = await beginReview({
			token: 'keep-both-token',
			queueable_book_ids: [1],
			coverage: { complete: true, state: 'complete' },
			books: [{
				book_id: 1,
				title: 'The Hunger Games',
				source: { title: 'The Hunger Games' },
				destination_path: '/output/The Hunger Games.m4b',
				keep_both_destination_path: alternatePath,
				candidates: [
					{ id: 'exact', path: '/output/The Hunger Games.m4b', exact_destination: true, evidence: ['ASIN match'] },
					{ id: 'other', path: '/output/legacy.m4b', exact_destination: false, evidence: ['ASIN match'] }
				]
			}]
		});
		const options = Array.from(dialog.querySelectorAll<HTMLInputElement>('input[type="radio"]'));
		const option = (name: string) => options.find((radio) => radio.labels?.[0].textContent?.trim() === name)!;
		const removal = dialog.querySelector<HTMLInputElement>('input[type="checkbox"]')!;
		option('Replace file').click();
		flushSync();
		removal.click();
		flushSync();
		expect(removal.checked).toBe(true);
		option('Keep both').click();
		flushSync();
		const nameDialog = Array.from(target.querySelectorAll('dialog')).find((item) => item !== dialog)!;
		expect(nameDialog.open).toBe(true);
		Array.from(nameDialog.querySelectorAll('button')).find((button) => button.textContent?.trim() === 'Cancel')!.click();
		flushSync();
		expect(option('Replace file').checked).toBe(true);
		expect(removal.checked).toBe(true);

		option('Keep both').click();
		flushSync();
		const nameInput = nameDialog.querySelector('input')!;
		expect(nameInput.value).toBe('The Hunger Games (new).m4b');
		const changeName = (name: string) => {
			nameInput.value = name;
			nameInput.dispatchEvent(new Event('input', { bubbles: true }));
			flushSync();
		};
		const save = nameDialog.querySelector<HTMLButtonElement>('button[type="submit"]')!;
		changeName('  ');
		expect(save.disabled).toBe(true);
		changeName('The Hunger Games.m4b');
		expect(save.disabled).toBe(true);
		changeName('../Elsewhere.m4b');
		expect(save.disabled).toBe(true);
		changeName('The Hunger Games.m4b');
		Array.from(nameDialog.querySelectorAll('button')).find((button) => button.textContent?.trim() === 'Browse')!.click();
		flushSync();
		const picker = Array.from(target.querySelectorAll('dialog')).find((item) => item.textContent?.includes('Choose output folder'))!;
		const pick = (label: string) => Array.from(picker.querySelectorAll('button')).find((button) => button.textContent?.trim().includes(label));
		await vi.waitFor(() => expect(pick('New editions')).toBeDefined());
		pick('New editions')!.click();
		flushSync();
		await vi.waitFor(() => expect(getMock).toHaveBeenCalledWith('/directories?path=%2Foutput%2FNew%20editions'));
		pick('Select this folder')!.click();
		flushSync();
		expect(nameInput.value).toBe('The Hunger Games.m4b');
		expect(save.disabled).toBe(false);
		save.click();
		flushSync();
		expect(nameDialog.open).toBe(false);
		expect(removal.checked).toBe(false);
		expect(removal.disabled).toBe(true);
		const comparison = dialog.querySelector('details')!;
		comparison.open = true;
		expect(comparison.textContent).toContain('/output/New editions/The Hunger Games.m4b');
		Array.from(dialog.querySelectorAll('button')).find((button) => button.textContent?.trim() === 'Queue 1 book')!.click();
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalledTimes(2), { timeout: 4000 });
		expect(postMock.mock.calls[1][1].upgrade_decisions).toEqual([
			{ book_id: 1, queue: true, keep_both: true, keep_both_name: 'The Hunger Games.m4b', keep_both_directory: '/output/New editions', retire_candidate_ids: [] }
		]);
	});

	it('does not allow retiring suggestions when the output scan is incomplete', async () => {
		const review = {
			token: 'incomplete-token',
			queueable_book_ids: [1],
			coverage: { complete: false, state: 'partial', message: 'One output folder could not be scanned.' },
			books: [{
				book_id: 1,
				title: 'The Hunger Games',
				source: { title: 'The Hunger Games', authors: ['Suzanne Collins'] },
				destination_path: '/output/The Hunger Games.m4b',
				candidates: [{ id: 'suggestion', path: '/output/possible-copy.m4b', exact_destination: false, evidence: ['Title-only suggestion'], title: 'The Hunger Games', authors: ['Suzanne Collins'] }]
			}]
		};
		const dialog = await beginReview(review);
		expect(dialog.textContent).toContain('The output scan is incomplete.');
		expect(dialog.querySelector('[aria-label="Audio changes"]')?.textContent).toContain('Not recorded');
		expect(dialog.textContent).toContain('Optional file removal (1)');
		expect(dialog.textContent).toContain('possible-copy.m4b');
		const choiceNames = Array.from(dialog.querySelectorAll<HTMLInputElement>('input[type="radio"]'), (radio) => radio.labels?.[0].textContent?.trim());
		expect(choiceNames).toEqual(['Process new file', 'Skip processing']);
		const bitrate = Array.from(dialog.querySelectorAll('.metric-table tbody tr')).find((row) => row.querySelector('th')?.textContent === 'Bitrate');
		expect(bitrate?.querySelector('td')?.textContent).toBe('Not recorded');
		expect(bitrate?.querySelector('td:nth-of-type(2)')?.textContent).toContain('Not comparable');
		const retire = dialog.querySelector<HTMLInputElement>('input[type="checkbox"]');
		expect(retire?.disabled).toBe(true);
		const queue = Array.from(dialog.querySelectorAll('button')).find((button) => button.textContent?.includes('Queue 1 book'));
		expect(queue).toBeDefined();
		queue!.click();
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalledTimes(2), { timeout: 4000 });
		const submitted = postMock.mock.calls[1][1] as Record<string, any>;
		expect(submitted.upgrade_decisions).toEqual([{ book_id: 1, queue: true, retire_candidate_ids: [] }]);
	});

	it('can skip a separate-path match without skipping the rest of the batch', async () => {
		const dialog = await beginReview({
			token: 'separate-match-token',
			queueable_book_ids: [1, 2],
			coverage: { complete: true, state: 'complete' },
			books: [{
				book_id: 1,
				title: 'Catching Fire',
				source: { title: 'Catching Fire' },
				destination_path: '/output/Catching Fire.m4b',
				candidates: [{ id: 'separate', path: '/output/Catching Fire: Collector Edition.m4b', exact_destination: false, evidence: ['Title/narrator suggestion'] }]
			}]
		}, 2, [{ id: 'job-upgrade-2', book_id: 2 }]);
		const choices = Array.from(dialog.querySelectorAll<HTMLInputElement>('input[type="radio"]'));
		expect(choices.find((radio) => radio.checked)?.labels?.[0].textContent?.trim()).toBe('Process new file');
		choices.find((radio) => radio.labels?.[0].textContent?.trim() === 'Skip processing')!.click();
		flushSync();
		expect(dialog.querySelector<HTMLInputElement>('input[type="checkbox"]')?.disabled).toBe(true);
		Array.from(dialog.querySelectorAll('button')).find((button) => button.textContent?.trim() === 'Queue 1 book')!.click();
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalledTimes(2), { timeout: 4000 });
		expect(postMock.mock.calls[1][1].upgrade_decisions).toEqual([{ book_id: 1, queue: false, retire_candidate_ids: [] }]);
	});

	it('counts only queueable books when source-less selections are in the batch', async () => {
		const review = {
			token: 'source-less-token',
			queueable_book_ids: [1, 2],
			coverage: { complete: true, state: 'complete' },
			books: [1, 2].map((bookId) => ({
				book_id: bookId,
				title: `Book ${bookId}`,
				source: { title: `Book ${bookId}` },
				destination_path: `/output/Book ${bookId}.m4b`,
				candidates: [{ id: `exact-${bookId}`, path: `/output/Book ${bookId}.m4b`, exact_destination: true, evidence: ['ASIN match'], title: `Book ${bookId}` }]
			}))
		};
		const dialog = await beginReview(review, 3, [{ id: 'job-upgrade-2', book_id: 2 }]);
		const replaceSecond = Array.from(dialog.querySelectorAll<HTMLInputElement>('fieldset[aria-label="Processing choice for Book 2"] input')).find(
			(radio) => radio.labels?.[0].textContent?.trim() === 'Replace file'
		)!;
		replaceSecond.click();
		flushSync();
		const queue = Array.from(dialog.querySelectorAll('button')).find((button) => button.textContent?.includes('Queue 1 book'));
		expect(queue).toBeDefined();
		expect(Array.from(dialog.querySelectorAll('button')).some((button) => button.textContent?.includes('Queue 2 books'))).toBe(false);
		queue!.click();
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalledTimes(2), { timeout: 4000 });
		const submitted = postMock.mock.calls[1][1] as Record<string, any>;
		expect(submitted.upgrade_decisions).toHaveLength(2);
		expect(submitted.upgrade_decisions).toEqual(expect.arrayContaining([
			expect.objectContaining({ book_id: 1, queue: false, retire_candidate_ids: [] }),
			expect.objectContaining({ book_id: 2, queue: true, replace_candidate_id: 'exact-2', retire_candidate_ids: [] })
		]));
	});

	it('shows codec, bitrate, precise runtime, and file size for both editions', async () => {
		const review = {
			token: 'metrics-token',
			queueable_book_ids: [1],
			coverage: { complete: true, state: 'complete' },
			books: [{
				book_id: 1,
				title: 'The Hunger Games',
				source: { title: 'The Hunger Games', authors: ['Suzanne Collins'], narrators: ['Tatiana Maslany'], codec: 'aac', audio_bitrate_bps: 125600, duration_seconds: 38134.060, size_bytes: 605496400 },
				destination_path: '/output/The Hunger Games.m4b',
				candidates: [{ id: 'special-edition', path: '/output/special-edition.m4b', exact_destination: false, evidence: ['Title/author suggestion'], title: 'The Hunger Games: Special Edition', authors: ['Suzanne Collins'], narrators: ['Tatiana Maslany'], codec: 'aac', audio_bitrate_bps: 62800, duration_seconds: 38133.714, size_bytes: 305982915 }]
			}]
		};
		const dialog = await beginReview(review);
		const changes = dialog.querySelector('[aria-label="Audio changes"]');
		expect(changes?.querySelector('[aria-label="File size"]')?.textContent).toContain('+299.5 MB');
		expect(changes?.textContent).toContain('+0.3s');
		const table = dialog.querySelector<HTMLTableElement>('.metric-table')!;
		const pairedTitle = table.querySelector('.comparison-identity tr');
		expect(Array.from(pairedTitle!.querySelectorAll('td'), (cell) => cell.textContent)).toEqual([
			'The Hunger Games: Special Edition', 'The Hunger Games'
		]);
		expect(Array.from(table.querySelectorAll('tbody:last-child code'), (path) => path.textContent)).toEqual([
			'/output/special-edition.m4b', '/output/The Hunger Games.m4b'
		]);
		const rows = Array.from(table.querySelectorAll('.comparison-audio tr'), (row) => [
			row.querySelector('th')?.textContent,
			row.querySelector('td')?.textContent,
			row.querySelector('td:nth-of-type(2) > span:first-child')?.textContent,
			row.querySelector('td:nth-of-type(2) > span:last-child')?.textContent?.replace(/^Change:\s*/, '')
		]);
		expect(rows).toEqual([
			['Codec', 'aac', 'aac', 'Same codec'],
			['Bitrate', '62.8 kb/s', '125.6 kb/s', '+62.8 kb/s'],
			['Runtime', '10h 35m 33.7s', '10h 35m 34.1s', '+0.3s'],
			['File size', '306.0 MB', '605.5 MB', '+299.5 MB']
		]);
	});

	it('compares recorded processing history without guessing for unstamped files', async () => {
		const dialog = await beginReview({
			token: 'processing-history',
			queueable_book_ids: [1, 2],
			coverage: { complete: true, state: 'complete' },
			books: [{
				book_id: 1, title: 'Stamped book', destination_path: '/output/stamped.m4b', source: {},
				candidates: [{ id: 'stamped', path: '/output/stamped.m4b', exact_destination: true, evidence: [],
					processing_evidence: { bragibooks: true, audio_action: 'transcode' } }]
			}, {
				book_id: 2, title: 'Copied book', destination_path: '/output/copied.m4b',
				source: { processing_evidence: { audio_action: 'stream_copy' } },
				candidates: [{ id: 'copy', path: '/output/copied.m4b', exact_destination: true, evidence: [] }]
			}]
		});
		for (const summary of dialog.querySelectorAll('summary')) {
			if (summary.textContent === 'Full comparison') summary.click();
		}
		const rows = [...dialog.querySelectorAll('tr')].filter((row) => row.querySelector('th')?.getAttribute('aria-label') === 'Processing history');
		const first = rows[0].querySelectorAll('td');
		expect(first[0].textContent).toContain('Audio re-encoded');
		expect(first[0].textContent).toContain('Processed by BragiBooks');
		expect(first[1].textContent?.trim()).toBe('Not recorded');
		const second = rows[1].querySelectorAll('td');
		expect(second[0].textContent?.trim()).toBe('Not recorded');
		expect(second[1].textContent?.trim()).toBe('Audio copied');
	});

	it('confirms a skip when every reviewed book is skipped', async () => {
		const review = {
			token: 'skip-token',
			queueable_book_ids: [1],
			coverage: { complete: true, state: 'complete' },
			books: [{
				book_id: 1,
				title: 'The Hunger Games',
				source: { title: 'The Hunger Games' },
				destination_path: '/output/The Hunger Games.m4b',
				candidates: [{ id: 'exact-output', path: '/output/The Hunger Games.m4b', exact_destination: true, evidence: ['ASIN match'], title: 'The Hunger Games', authors: ['Suzanne Collins'] }]
			}]
		};
		const dialog = await beginReview(review, 1, []);
		const confirm = Array.from(dialog.querySelectorAll('button')).find((button) => button.textContent?.includes('Confirm skips'));
		expect(confirm).toBeDefined();
		expect((confirm as HTMLButtonElement).disabled).toBe(false);
		confirm!.click();
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalledTimes(2), { timeout: 4000 });
		const submitted = postMock.mock.calls[1][1] as Record<string, any>;
		expect(submitted.upgrade_decisions).toEqual([{ book_id: 1, queue: false, retire_candidate_ids: [] }]);
		await vi.waitFor(() => expect(target.querySelector('dialog')).toBeNull(), { timeout: 4000 });
	});

	it('queues candidate-free books when every reviewed book is skipped', async () => {
		const review = {
			token: 'mixed-skip-token',
			queueable_book_ids: [1, 2],
			coverage: { complete: true, state: 'complete' },
			books: [{
				book_id: 1,
				title: 'The Hunger Games',
				source: { title: 'The Hunger Games' },
				destination_path: '/output/The Hunger Games.m4b',
				candidates: [{ id: 'exact-output', path: '/output/The Hunger Games.m4b', exact_destination: true, evidence: ['ASIN match'], title: 'The Hunger Games', authors: ['Suzanne Collins'] }]
			}]
		};
		const dialog = await beginReview(review, 2, [{ id: 'job-upgrade-2', book_id: 2 }]);
		const queue = Array.from(dialog.querySelectorAll('button')).find((button) => button.textContent?.includes('Queue 1 book'));
		expect(queue).toBeDefined();
		expect((queue as HTMLButtonElement).disabled).toBe(false);
		queue!.click();
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalledTimes(2), { timeout: 4000 });
		const submitted = postMock.mock.calls[1][1] as Record<string, any>;
		expect(submitted.upgrade_decisions).toEqual([{ book_id: 1, queue: false, retire_candidate_ids: [] }]);
	});
});
