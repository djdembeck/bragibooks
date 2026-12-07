import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BooksListResponse, BookWithPeople, ProcessingJob } from '#lib/types.js';
// vi.mock hoists above these, so the factories can name the stubs directly.
import AlertButtonStub from './AlertButtonStub.svelte';
import ButtonStub from './ButtonStub.svelte';
import ModalStub from './ModalStub.svelte';
// Static import: the vi.mock('#lib/api.js') factory above resolves to this
// same mocked module, so ApiError is the stubbed class (with .status).
import { ApiError } from '#lib/api.js';

// T18: a filter/search change mid-batch is a stale-criteria signal for
// every bulk operation. The done and remove loops must break on the first
// stale tick (no further PUTs/DELETEs) and must NOT re-fetch the catalog
// (the URL effect already reloaded it); the requeue dispatch must be
// discarded after its per-book fetch when the criteria changed in flight.
const { getMock, postMock, putMock, delMock, gotoMock } = vi.hoisted(() => ({
	getMock: vi.fn(),
	postMock: vi.fn(),
	putMock: vi.fn(),
	delMock: vi.fn(),
	gotoMock: vi.fn()
}));

// The page syncs filter/page/q from the URL $app/state. The real router
// rewrites the page URL when goto() is called, and the page's URL $effect
// re-runs on the filter churn BEFORE any URL change — so the mock goto
// must apply the URL synchronously (exactly as SvelteKit does), or the
// effect sees the pre-navigation URL and reverts the filter.
const pageFixture = vi.hoisted(() => ({
	url: new URL('http://localhost/books/1'),
	params: {}
}));

vi.mock('#lib/api.js', () => ({
	get: getMock,
	post: postMock,
	put: putMock,
	del: delMock,
	// Mirrors the real ApiError shape the page's 409 branch needs
	// (instanceof + .status) and that toCleanedError reads (.cleaned).
	ApiError: class ApiError extends Error {
		status: number;
		cleaned: { message: string; raw: string; rateLimited: boolean; needsSettings?: boolean };
		constructor(status: number, text: string) {
			super(`API ${status}: ${text}`);
			this.name = 'ApiError';
			this.status = status;
			this.cleaned = { message: `API ${status}: ${text}`, raw: `API ${status}: ${text}`, rateLimited: false };
		}
	}
}));
vi.mock('$app/navigation', () => ({
	goto: (path: string) => {
		pageFixture.url = new URL('http://localhost' + path);
		return gotoMock(path);
	}
}));
vi.mock('$app/state', () => ({ page: pageFixture }));
// The bulk contracts under test live in the script; the page composes many
// presentational components, so they stub out (the row checkboxes and the
// plain filter/bulk buttons render from the page's own markup).
vi.mock('#lib/components/index.js', () => ({
	PageHeader: () => null,
	StatusBadge: () => null,
	Skeleton: () => null,
	EmptyState: () => null,
	// The retry-wiring test needs a Retry button (Alert's onretry is
	// onBulkErrorRetry). This inline component mirrors the real Alert's
	// contract — renders its Retry button and calls onretry — so the stub
	// factory keeps its own snippet children (a real component imported
	// through the factory does not receive the page's snippet context under
	// this test environment).
	Alert: AlertButtonStub,
	ErrorDetail: () => null,
	CoverArt: () => null,
	OutputProfileSelector: () => null,
	Button: ButtonStub,
	Modal: ModalStub
}));

import BooksPage from './+page.svelte';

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
		src_path: `/in/book${id}.mp3`,
		dest_path: '',
		status: 'pending',
		status_message: '',
		cover_image_url: '',
		created_at: '',
		updated_at: '',
		authors: [{ id: 1, book_id: id, name: 'Author', role: 'author', audiobookdb_person_id: null, created_at: '' }],
		narrators: []
	};
}

function listResponse(): BooksListResponse {
	return { books: [bookFixture(1), bookFixture(2), bookFixture(3)], total: 3, page: 0, limit: 20 };
}

function jobFixture(bookId: number, status: ProcessingJob['status']): ProcessingJob {
	return { id: `job-${bookId}-${status}`, book_id: bookId, status, action: 'import' } as ProcessingJob;
}

function wireApi() {
	getMock.mockImplementation(async (path: string) => {
		if (path.startsWith('/books?')) return listResponse();
		if (path === '/output-profiles') return { profiles: [] };
		if (path === '/jobs?limit=1') return { jobs: [] };
		if (/^\/books\/\d+$/.test(path)) return bookFixture(Number(path.split('/')[2]));
		return {};
	});
}

describe('books bulk operations under a mid-batch criteria change', () => {
	let target: HTMLElement;
	let component: Record<string, unknown>;

	beforeEach(() => {
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		delMock.mockReset();
		gotoMock.mockReset();
		pageFixture.url = new URL('http://localhost/books/1');
		wireApi();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	async function mountPage() {
		component = mount(BooksPage, { target });
		flushSync();
		// The catalog load chain (list response + profiles) settles over
		// several microtask/macrotask turns.
		await vi.waitFor(
			() => {
				expect(target.querySelector('input[aria-label="Select Book 1"]')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
	}

	function listGetCount(): number {
		return getMock.mock.calls.filter((c) => typeof c[0] === 'string' && c[0].startsWith('/books?')).length;
	}

	async function selectAllRows() {
		for (const id of [1, 2, 3]) {
			const box = target.querySelector<HTMLInputElement>(`input[aria-label="Select Book ${id}"]`);
			if (!box) throw new Error(`row checkbox for book ${id} not rendered`);
			box.checked = true;
			box.dispatchEvent(new Event('change', { bubbles: true }));
		}
		flushSync();
	}

	async function changeFilter() {
		// The filter click runs setFilter (criteria change + selection
		// clear + goto); the mocked router applies the URL synchronously,
		// which the page's URL effect observes as a no-op (URL agrees with
		// the new criteria — no second clear).
		const btn = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Matched'
		);
		if (!btn) throw new Error('Matched filter button not rendered');
		btn.click();
		flushSync();
	}

	function bulkButton(label: string): HTMLButtonElement {
		const btn = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === label
		);
		if (!btn) throw new Error(`bulk button "${label}" not rendered`);
		return btn;
	}

	it('mark-done: a mid-batch criteria change stops the loop and skips the re-fetch', async () => {
		await mountPage();
		await selectAllRows();
		const gate = Promise.withResolvers<void>();
		putMock.mockImplementation((path: string) =>
			path === '/books/1' ? gate.promise : Promise.resolve()
		);

		bulkButton('Mark as done').click();
		await Promise.resolve();
		await Promise.resolve();
		expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']); // loop parked on book 1

		await changeFilter();

		gate.resolve();
		await Promise.resolve();
		await Promise.resolve();
		await Promise.resolve();

		// The stale break: books 2 and 3 were never PUT.
		expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']);
		// The stale guard: the filter change's own URL-effect re-fetch is
		// the ONLY post-batch catalog read (a regression re-fetches again).
		expect(listGetCount()).toBe(2);
		expect(target.textContent).not.toContain('marked as done');
	});

	it('remove: a mid-batch criteria change stops the delete loop and skips the re-fetch', async () => {
		await mountPage();
		await selectAllRows();
		const gate = Promise.withResolvers<void>();
		delMock.mockImplementation((path: string) =>
			path === '/books/1' ? gate.promise : Promise.resolve()
		);
		// Open the confirmation (all books are on-page: no per-book fetch).
		bulkButton('Remove').click();
		await vi.waitFor(
			() => {
				expect(bulkButton('Remove 3 books')).toBeDefined();
			},
			{ timeout: 4000 }
		);
		bulkButton('Remove 3 books').click();
		await vi.waitFor(
			() => {
				expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']);
			},
			{ timeout: 4000 }
		); // loop parked on book 1

		await changeFilter();

		gate.resolve();
		await vi.waitFor(() => expect(delMock.mock.calls.length).toBe(1), { timeout: 4000 });
		await Promise.resolve();
		await Promise.resolve();

		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']);
		expect(listGetCount()).toBe(2);
		expect(target.textContent).not.toContain('removed');
	});

	it('rematch: a mid-batch criteria change stops the PUT loop and skips the re-fetch', async () => {
		await mountPage();
		await selectAllRows();
		const gate = Promise.withResolvers<void>();
		putMock.mockImplementation((path: string) =>
			path === '/books/1' ? gate.promise : Promise.resolve()
		);
		// Open the confirmation (all books are on-page: no per-book fetch);
		// the footer button renders once the dialog's fetches settle.
		bulkButton('Re-match').click();
		await vi.waitFor(
			() => {
				expect(bulkButton('Re-match 3 books')).toBeDefined();
			},
			{ timeout: 4000 }
		);
		bulkButton('Re-match 3 books').click();
		await vi.waitFor(
			() => {
				expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']);
			},
			{ timeout: 4000 }
		); // loop parked on book 1

		await changeFilter();

		gate.resolve();
		await vi.waitFor(() => expect(putMock.mock.calls.length).toBe(1), { timeout: 4000 });
		await Promise.resolve();
		await Promise.resolve();

		// The stale break: books 2 and 3 were never PUT.
		expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']);
		// The stale guard: the filter change's own URL-effect re-fetch is
		// the ONLY post-batch catalog read (a regression re-fetches again).
		expect(listGetCount()).toBe(2);
		expect(target.textContent).not.toContain('sent back to Match');
	});

	it('requeue: a criteria change during the per-book fetch discards the dispatch', async () => {
		await mountPage();
		await selectAllRows();
		const gates = new Map<number, PromiseWithResolvers<BookWithPeople>>();
		getMock.mockImplementation((path: string) => {
			if (/^\/books\/\d+$/.test(path)) {
				const id = Number(path.split('/')[2]);
				const gate = Promise.withResolvers<BookWithPeople>();
				gates.set(id, gate);
				return gate.promise;
			}
			if (path.startsWith('/books?')) return listResponse();
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});

		bulkButton('Requeue & view progress').click();
		await Promise.resolve();
		await Promise.resolve();
		expect([...gates.keys()].sort()).toEqual([1, 2, 3]); // fetches in flight

		await changeFilter();

		gates.forEach((gate, id) => gate.resolve(bookFixture(id)));
		await Promise.resolve();
		await Promise.resolve();
		await Promise.resolve();

		// The stale guard: the captured ids no longer represent what the
		// user sees, so the batch is never dispatched.
		expect(postMock).not.toHaveBeenCalled();
		// goto fires for the filter URL itself (expected); it must NOT fire
		// for the /process target (the stale post-fetch guard).
		expect(gotoMock.mock.calls.map((c) => c[0])).not.toContain('/process');
	});
});

// The two reviewer findings: both the mid-loop 409 skip and the hard-PUT
// failure Retry wiring live in bulkRematch, which the components stub
// cannot reach (Alert renders null in the stale-criteria tests, so
// onBulkErrorRetry never fires there). These page-level tests drive both
// through the mocked api — and the Retry button through the real Alert.
describe('books re-match: mid-loop 409 skip and hard-failure retry wiring', () => {
	let target: HTMLElement;
	let component: Record<string, unknown>;

	beforeEach(() => {
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		delMock.mockReset();
		gotoMock.mockReset();
		pageFixture.url = new URL('http://localhost/books/1');
		wireApi();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	async function mountPage() {
		component = mount(BooksPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(target.querySelector('input[aria-label="Select Book 1"]')).not.toBeNull();
			},
			{ timeout: 4000 }
		);
	}

	async function selectAllRows() {
		for (const id of [1, 2, 3]) {
			const box = target.querySelector<HTMLInputElement>(`input[aria-label="Select Book ${id}"]`);
			if (!box) throw new Error(`row checkbox for book ${id} not rendered`);
			box.checked = true;
			box.dispatchEvent(new Event('change', { bubbles: true }));
		}
		flushSync();
	}

	function bulkButton(label: string): HTMLButtonElement {
		const btn = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === label
		);
		if (!btn) throw new Error(`bulk button "${label}" not rendered`);
		return btn;
	}

	function rowCheckbox(id: number): HTMLInputElement {
		const box = target.querySelector<HTMLInputElement>(`input[aria-label="Select Book ${id}"]`);
		if (!box) throw new Error(`row checkbox for book ${id} not rendered`);
		return box;
	}

	// Open the re-match confirmation for the current selection and wait until
	// the footer button is enabled (its list + active-job fetches settled).
	async function confirmRematch(label: string) {
		bulkButton('Re-match').click();
		await vi.waitFor(
			() => {
				const btn = bulkButton(label);
				expect(btn.disabled).toBe(false);
			},
			{ timeout: 4000 }
		);
		bulkButton(label).click();
	}

	it('rematch: a mid-loop 409 counts as a skip, keeps the book selected, and stays on the catalog', async () => {
		await mountPage();
		await selectAllRows();
		// The pre-loop /jobs recheck sees NO active job (the default wiring),
		// but the PUT for book 2 is refused with a 409 — the exact race the
		// page comment describes: a job was enqueued between the recheck and
		// this PUT.
		putMock.mockImplementation(async (path: string) => {
			if (path === '/books/2') throw new ApiError(409, 'a processing job owns this book');
			return Promise.resolve();
		});

		await confirmRematch('Re-match 3 books');
		await vi.waitFor(
			() => {
				expect(target.textContent).toContain('2 books sent back to Match');
			},
			{ timeout: 4000 }
		);

		// Survivor set: books 1 and 3 were PUT; the 409 book was not retried.
		expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/2', '/books/3']);
		// Counted as a skip, not a hard failure: the success message carries
		// the 1 skip and no error alert was produced (no Retry button).
		expect(target.textContent).toContain('1 skipped');
		expect(target.textContent).not.toContain('409');
		expect(
			[...target.querySelectorAll<HTMLButtonElement>('button')].find(
				(b) => b.textContent?.trim() === 'Retry'
			)
		).toBeUndefined();
		// The 409 book stays selected (no prune); the PUT survivors pruned.
		expect(rowCheckbox(2).checked).toBe(true);
		expect(rowCheckbox(1).checked).toBe(false);
		expect(rowCheckbox(3).checked).toBe(false);
		// A skip means the catalog keeps the selection: no navigation to /match.
		expect(gotoMock.mock.calls.map((c) => c[0])).not.toContain('/match');
	});

	it('rematch: a hard PUT failure surfaces a rematch-action error and Retry re-runs only confirmed∩selected', async () => {
		await mountPage();
		await selectAllRows();
		// Book 1 fails hard on the first run only; books 2-3 succeed. On
		// the retry (below), book 1 succeeds — proving the re-dispatch reached
		// the PUT loop and the intersection logic excluded book 3.
		let book1Attempts = 0;
		putMock.mockImplementation(async (path: string) => {
			if (path === '/books/1') {
				book1Attempts++;
				if (book1Attempts === 1) throw new ApiError(502, 'upstream exploded');
				return Promise.resolve();
			}
			return Promise.resolve();
		});

		await confirmRematch('Re-match 3 books');
		await vi.waitFor(
			() => {
				expect(target.textContent).toContain('API 502: upstream exploded');
			},
			{ timeout: 4000 }
		);
		const retryButton = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Retry'
		);
		if (!retryButton) throw new Error('Alert Retry button not rendered');

		// Uncheck book 3 since the confirmation: the hard failure carries
		// bulkErrorAction === 'rematch', and Retry must re-run only the
		// confirmed∩selected set. Book 1 (the failed PUT, still selected) must
		// re-run; book 3 (unchecked) must not. Book 2 is NOT a clean witness:
		// its successful first-run PUT pruned it from the selection, so the
		// intersection excludes it whether or not the wiring ran.
		rowCheckbox(3).checked = false;
		rowCheckbox(3).dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();

		// Clear the first run's calls so the retry's own PUTs are unambiguous.
		putMock.mockClear();

		// Retry re-dispatches the confirmed∩selected set: book 1 (the hard
		// failure, still selected) and book 2 (never processed because the
		// loop broke at book 1) both succeed. Book 3 was unchecked and must
		// NOT appear. The exact PUT list proves the intersection logic
		// excluded the unchecked book.
		retryButton.click();
		await vi.waitFor(
			() => {
				expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/2']);
			},
			{ timeout: 4000 }
		);
		// The retry succeeded: no error alert, and the catalog navigated.
		expect(target.textContent).not.toContain('API 502: upstream exploded');
	});

	it('rematch: an in-loop skip survives a hard failure and keeps the catalog on a successful retry', async () => {
		await mountPage();
		await selectAllRows();
		// Book 1 is refused with 409 mid-loop (an in-loop skip: it stays
		// selected); book 2 then fails hard, so the loop breaks with the
		// survivors [2, 3] — the earlier skip is NOT among them.
		let book2Failed = true;
		putMock.mockImplementation(async (path: string) => {
			if (path === '/books/1') throw new ApiError(409, 'a processing job owns this book');
			if (path === '/books/2' && book2Failed) {
				book2Failed = false;
				throw new ApiError(502, 'upstream exploded');
			}
			return Promise.resolve();
		});

		await confirmRematch('Re-match 3 books');
		await vi.waitFor(
			() => {
				expect(target.textContent).toContain('API 502: upstream exploded');
			},
			{ timeout: 4000 }
		);
		// The hard failure keeps the in-loop skip: book 1 stays selected.
		expect(rowCheckbox(1).checked).toBe(true);

		const retryButton = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Retry'
		);
		if (!retryButton) throw new Error('Alert Retry button not rendered');

		// Clear the first run's calls so the retry's own PUTs are unambiguous.
		putMock.mockClear();

		// Retry re-runs the survivors [2, 3] — book 1 is NOT re-PUT (it was
		// skipped before the failed book) — and book 2 now succeeds. The
		// saved skip keeps the page on the catalog instead of /match.
		retryButton.click();
		await vi.waitFor(
			() => {
				expect(putMock.mock.calls.map((c) => c[0])).toEqual(['/books/2', '/books/3']);
			},
			{ timeout: 4000 }
		);
		// The successful retry stayed on the catalog: the saved skip (book 1)
		// is still selected, so the skip count suppresses the /match nav.
		expect(gotoMock.mock.calls.map((c) => c[0])).not.toContain('/match');
		expect(target.textContent).toContain('1 skipped');
	});

	it('rematch: unchecking a skipped book lets a successful retry navigate to /match', async () => {
		await mountPage();
		await selectAllRows();
		// The confirmation's job list shows an active job for book 1: it is
		// skipped at confirmation (dialog-time skip, stays selected). Books
		// 2-3 are confirmed; book 2 then fails hard mid-loop.
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) return listResponse();
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/jobs?limit=1') return { jobs: [jobFixture(1, 'running')] };
			if (/^\/books\/\d+$/.test(path)) return bookFixture(Number(path.split('/')[2]));
			return {};
		});
		let book2Failed = true;
		putMock.mockImplementation(async (path: string) => {
			if (path === '/books/2' && book2Failed) {
				book2Failed = false;
				throw new ApiError(502, 'upstream exploded');
			}
			return Promise.resolve();
		});

		await confirmRematch('Re-match 2 books');
		await vi.waitFor(
			() => {
				expect(target.textContent).toContain('API 502: upstream exploded');
			},
			{ timeout: 4000 }
		);
		// The skipped book stays selected after the hard failure.
		expect(rowCheckbox(1).checked).toBe(true);

		// The user unchecks the skipped book before retrying: it is no
		// longer selected, so it must not count as a skip.
		rowCheckbox(1).checked = false;
		rowCheckbox(1).dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();

		const retryButton = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Retry'
		);
		if (!retryButton) throw new Error('Alert Retry button not rendered');
		putMock.mockClear();

		// Retry re-runs the confirmed survivors [2, 3]; both succeed. With
		// the skipped book deselected, nothing remains skipped, so the page
		// navigates to /match.
		retryButton.click();
		await vi.waitFor(
			() => {
				expect(gotoMock.mock.calls.map((c) => c[0])).toContain('/match');
			},
			{ timeout: 4000 }
		);
		expect(target.textContent).not.toContain('API 502: upstream exploded');
	});

	it('rematch: a current-run skip deselected during the refresh does not block /match', async () => {
		await mountPage();
		await selectAllRows();
		// Book 2 is refused with 409 mid-loop (a current-run skip, stays
		// selected); books 1 and 3 succeed and are pruned. Gate the post-run
		// catalog refresh: the mocked catalog GET signals when it starts and
		// blocks on `gate`, so the deselection lands WHILE the refresh is
		// genuinely pending (bulkRematch awaits the active-jobs GET and the
		// PUT loop before this GET — arming the gate without waiting for it
		// could resolve before the refresh ever begins).
		const gate = Promise.withResolvers<BooksListResponse>();
		const refreshStarted = Promise.withResolvers<void>();
		let refreshArmed = false;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (refreshArmed) {
					refreshStarted.resolve();
					return gate.promise;
				}
				return listResponse();
			}
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/jobs?limit=1') return { jobs: [] };
			if (/^\/books\/\d+$/.test(path)) return bookFixture(Number(path.split('/')[2]));
			return {};
		});
		putMock.mockImplementation(async (path: string) => {
			if (path === '/books/2') throw new ApiError(409, 'a processing job owns this book');
			return Promise.resolve();
		});

		await confirmRematch('Re-match 3 books');
		// Arm the refresh gate, then wait until the post-run catalog GET has
		// ACTUALLY started and is blocked on the gate.
		refreshArmed = true;
		await refreshStarted.promise;
		// The only remaining selected book is the 409 skip (books 1 and 3
		// were pruned). Verify that before deselecting it.
		expect(rowCheckbox(2).checked).toBe(true);
		expect(rowCheckbox(1).checked).toBe(false);
		expect(rowCheckbox(3).checked).toBe(false);
		// Deselect the skip while the refresh is pending: the selection
		// becomes empty.
		rowCheckbox(2).checked = false;
		rowCheckbox(2).dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();

		// Let the refresh settle: with the deselected skip no longer selected,
		// the live-selection check excludes it, so nothing remains skipped and
		// the page navigates to /match without a stale skip message.
		gate.resolve(listResponse());
		await vi.waitFor(
			() => {
				expect(gotoMock.mock.calls.map((c) => c[0])).toContain('/match');
			},
			{ timeout: 4000 }
		);
		expect(target.textContent).not.toContain('skipped');
	});
});
