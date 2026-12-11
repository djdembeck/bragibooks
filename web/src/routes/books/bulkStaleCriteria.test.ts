import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { BooksListResponse, BookWithPeople, ProcessingJob } from '#lib/types.js';
// vi.mock hoists above these, so the factories can name the stubs directly.
import AlertButtonStub from './AlertButtonStub.svelte';
import ButtonStub from './ButtonStub.svelte';
import ModalStub from './ModalStub.svelte';
import RemoveBooksDialogStub from './RemoveBooksDialogStub.svelte';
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
	// this test environment). The bulk reconfirm contract also renders the
	// alert's Retry control, so the stub keeps its real button.
	Alert: AlertButtonStub,
	ErrorDetail: () => null,
	CoverArt: () => null,
	OutputProfileSelector: () => null,
	Button: ButtonStub,
	Modal: ModalStub,
	RemoveBooksDialog: RemoveBooksDialogStub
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

	it('remove: a partial failure keeps the dialog open with only the survivors and shows the failure inline', async () => {
		await mountPage();
		await selectAllRows();
		// The first delete succeeds; the second one is refused. The
		// survivors (Book 2 and everything after it) stay listed in the
		// dialog, which must stay open with the failure shown inside it.
		delMock.mockResolvedValueOnce(undefined);
		delMock.mockRejectedValueOnce(new Error('server refused'));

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
				expect(delMock).toHaveBeenCalledTimes(2);
			},
			{ timeout: 4000 }
		);

		// The dialog stayed open on the partial failure (a full success
		// would close it) and lists the survivors — the failed book and
		// everything after it — never the deleted Book 1.
		const dialog = target.querySelector('[role="dialog"]');
		expect(dialog).not.toBeNull();
		const listed = Array.from(dialog!.querySelectorAll('li')).map((li) => li.textContent);
		expect(listed).toEqual(['Book 2', 'Book 3']);
		expect(dialog!.textContent).not.toContain('Book 1');
		// The failure is shown inside the dialog, on the active surface.
		const inlineError = dialog!.querySelector('[role="alert"]');
		expect(inlineError).not.toBeNull();
		expect(inlineError!.textContent).toContain('server refused');
		// Book 3 was never deleted: the loop broke at the failed book.
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/2']);
	});

	it('remove: the page alert Retry reconfirms the survivors before any delete', async () => {
		await mountPage();
		await selectAllRows();
		// The first delete succeeds; the second is refused. Book 2 and
		// everything after it survive.
		delMock.mockResolvedValueOnce(undefined);
		delMock.mockRejectedValueOnce(new Error('server refused'));

		bulkButton('Remove').click();
		await vi.waitFor(() => expect(bulkButton('Remove 3 books')).toBeDefined(), { timeout: 4000 });
		bulkButton('Remove 3 books').click();
		await vi.waitFor(() => expect(delMock).toHaveBeenCalledTimes(2), { timeout: 4000 });

		// The dialog is open on the survivors with the failure inline.
		const dialog = target.querySelector('[role="dialog"]');
		expect(dialog).not.toBeNull();

		// The alert Retry re-runs the removal. It must reopen the
		// confirmation with the survivors, not delete them.
		const retry = [...target.querySelectorAll('button')].find((b) => b.getAttribute('aria-label') === 'Retry');
		expect(retry).not.toBeUndefined();
		retry!.click();

		// No extra delete fired: the survivors are NOT deleted on Retry.
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/2']);

		// The dialog reopened for the survivors (Book 2 and Book 3).
		const reopened = target.querySelector('[role="dialog"]');
		expect(reopened).not.toBeNull();
		expect(Array.from(reopened!.querySelectorAll('li')).map((li) => li.textContent)).toEqual([
			'Book 2',
			'Book 3'
		]);

		// Confirming the reopened dialog deletes exactly the survivors.
		const confirmBtn = [...reopened!.querySelectorAll('button')].find(
			(b) => b.textContent?.trim().startsWith('Remove') && !b.textContent?.trim().includes('books to')
		);
		expect(confirmBtn).not.toBeNull();
		confirmBtn!.click();
		await vi.waitFor(() => expect(delMock).toHaveBeenCalledTimes(4), { timeout: 4000 });
		expect(delMock.mock.calls.map((c) => c[0])).toEqual([
			'/books/1',
			'/books/2',
			'/books/2',
			'/books/3'
		]);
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
	it('remove: a fully successful removal closes the dialog and clears the list', async () => {
		await mountPage();
		await selectAllRows();
		// Every delete succeeds: the confirmation dialog must close, its
		// list must be cleared (no stale survivors left confirmable), and
		// the success path runs.
		delMock.mockResolvedValue(undefined);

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
				expect(delMock).toHaveBeenCalledTimes(3);
			},
			{ timeout: 4000 }
		);

		// The dialog closed after the full success.
		expect(target.querySelector('[role="dialog"]')).toBeNull();
		// The success path ran: the bulk success message renders and the
		// selection is cleared (the bulk bar is gone).
		const success = target.querySelector('[role="status"]');
		expect(success).not.toBeNull();
		expect(success!.textContent).toContain('3 books removed');
		expect(target.querySelector('[aria-label="Bulk actions"]')).toBeNull();
		// Every book was deleted, exactly once.
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/2', '/books/3']);
	});

	it('remove: a stale criteria change with a failed delete closes the dialog and discards the survivor list', async () => {
		await mountPage();
		await selectAllRows();
		// Park the first delete on a gate so the criteria change can land
		// while it is in flight, then make it FAIL after the change. The
		// survivor list (the failed book and everything after it) must NOT
		// stay confirmable: the criteria change already reloaded the
		// catalog, so the dialog closes and the list is discarded.
		const gate = Promise.withResolvers<void>();
		const fail = new Error('server refused');
		delMock.mockImplementation((path: string) =>
			path === '/books/1' ? gate.promise : Promise.resolve()
		);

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
		gate.reject(fail);
		await vi.waitFor(
			() => {
				expect(delMock.mock.calls.length).toBe(1);
			},
			{ timeout: 4000 }
		);
		await Promise.resolve();
		await Promise.resolve();

		// The stale-criteria path: the dialog is closed (no confirmable old
		// list) and the survivor list is discarded. Only the parked delete
		// fired; books 2 and 3 were never deleted.
		expect(target.querySelector('[role="dialog"]')).toBeNull();
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1']);
		expect(listGetCount()).toBe(2);
	});

	it('remove: a criteria change while the failed-delete dialog is open closes it and discards the stale survivor list', async () => {
		// Regression for the stale-confirmation hazard: a partial failure
		// keeps the dialog open with the survivors while loadBooks() is
		// pending. A criteria change during that window must close the
		// dialog and discard the stale survivor list — a later confirm must
		// NOT delete the old survivors against the NEW criteria generation.
		await mountPage();
		await selectAllRows();
		// Install the delete/reload mocks BEFORE opening the confirmation:
		// the confirmation captures the book list, so the default 3-book
		// response must not leak into the dialog under test.
		const reloadGate = Promise.withResolvers<BooksListResponse>();
		getMock.mockImplementation((path: string) => {
			if (path.startsWith('/books?')) return reloadGate.promise;
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/jobs?limit=1') return { jobs: [] };
			if (/^\/books\/\d+$/.test(path)) return bookFixture(Number(path.split('/')[2]));
			return {};
		});
		// The first delete succeeds; the second is refused. The survivors
		// (Book 2 and everything after it) stay listed in the dialog, which
		// must stay open while the catalog reload it kicks off is parked, so
		// the criteria change lands on the OPEN survivor dialog.
		delMock.mockResolvedValueOnce(undefined);
		delMock.mockRejectedValueOnce(new Error('server refused'));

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
				expect(delMock).toHaveBeenCalledTimes(2);
			},
			{ timeout: 4000 }
		);

		// The partial-failure survivor dialog is open with the survivors
		// listed (the failed book and everything after it), the reload it
		// triggered still pending.
		const dialog = target.querySelector('[role="dialog"]');
		expect(dialog).not.toBeNull();
		expect(Array.from(dialog!.querySelectorAll('li')).map((li) => li.textContent)).toEqual([
			'Book 2',
			'Book 3'
		]);
		expect(listGetCount()).toBe(2); // the survivor dialog's own catalog reload is parked on the gate

		// The criteria change lands while the dialog is open: the survivor
		// list belongs to the old criteria and must be discarded, not left
		// confirmable. Wait for the change itself to close the dialog
		// BEFORE resolving the reload, so no further click can land on the
		// survivor dialog's confirm button while the list is still stale.
		await changeFilter();
		await vi.waitFor(() => expect(target.querySelector('[role="dialog"]')).toBeNull(), { timeout: 4000 });
		reloadGate.resolve(listResponse());
		// The dialog stays closed after the reload resolves: the stale
		// survivor list is discarded, not re-armed for confirmation.
		await Promise.resolve();
		await Promise.resolve();
		expect(target.querySelector('[role="dialog"]')).toBeNull();
		// The reload's stale-results guard suppressed the survivor error
		// messaging (bulkError/bulkErrorAction were not armed), so the
		// discarded list leaves no Retry path — the survivors are not
		// deleted, and only the two deletes already fired ever ran.
		expect(delMock.mock.calls.map((c) => c[0])).toEqual(['/books/1', '/books/2']);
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

	it('remove: a superseded confirmation is a no-op when it resolves', async () => {
		// Regression for the stale-confirmation hazard: the Remove button
		// stays enabled while a confirmation list is resolving, so a second
		// click opens a NEW confirmation. When the FIRST (now stale) request
		// resolves — its criteria-mismatch close is gated on the request
		// identity — it must NOT touch the dialog, its list, its error, or
		// the loading state the NEW request owns. The first request is a
		// no-op on all three paths.
		await mountPage();
		await selectAllRows();
		// Each confirmation's active-jobs fetch is held on its own gate, so
		// resolving the FIRST gate never resumes the second request.
		const gate1 = Promise.withResolvers<{ jobs: [] }>();
		const gate2 = Promise.withResolvers<{ jobs: [] }>();
		let jobsCall = 0;
		getMock.mockImplementation((path: string) => {
			if (path === '/jobs?limit=1') return ++jobsCall === 1 ? gate1.promise : gate2.promise;
			if (path.startsWith('/books?')) return listResponse();
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});

		bulkButton('Remove').click(); // request 1 opens the dialog
		await Promise.resolve();
		await Promise.resolve();
		expect(target.querySelector('[role="dialog"]')).not.toBeNull();

		await changeFilter(); // criteria change: closes the dialog, bumps criteriaGen
		await selectAllRows();
		// The criteria change's own reload re-runs the catalog GET, so the
		// second confirmation sees the new list response (books 1–3).
		bulkButton('Remove').click(); // request 2 opens the dialog again
		await Promise.resolve();
		await Promise.resolve();
		expect(target.querySelector('[role="dialog"]')).not.toBeNull();
		expect(target.textContent).toContain('Loading the list…');

		// Request 1 resolves — its criteria mismatch must be a no-op: the
		// dialog stays open with the loading state intact (request 2 is
		// still pending on its own gate, so its loading state must survive).
		gate1.resolve({ jobs: [] });
		await Promise.resolve();
		await Promise.resolve();
		await Promise.resolve();
		await Promise.resolve();

		const dialog = target.querySelector('[role="dialog"]');
		expect(dialog).not.toBeNull();
		expect(dialog!.textContent).toContain('Loading the list…');
		expect(dialog!.querySelector('[role="alert"]')).toBeNull();
	});

	it('remove: a stale confirmation rejection does not overwrite a later bulk error', async () => {
		// Regression for the stale-confirmation hazard: the Cancel/beforeClose
		// path only gates on busy, so the confirmation can be dismissed while
		// its /jobs?limit=1 fetch is still resolving. A filter change in that
		// window bumps criteriaGen and clears the selection; a Mark as done on
		// the new selection can then fail and arm bulkError with
		// bulkErrorAction='done'. When the STALE confirmation rejects, the
		// criteria guard must make it a no-op: it must NOT close anything,
		// overwrite the current error, or flip Retry from re-running Mark as
		// done to rebuilding a confirmation list.
		await mountPage();
		await selectAllRows();
		// The confirmation's active-jobs fetch parks on its own gate; its
		// rejection is held until the Mark as done failure has armed the
		// surface. The put failure arms bulkError with action 'done'.
		const jobsGate = Promise.withResolvers<{ jobs: [] }>();
		const jobsFail = new Error('jobs fetch failed');
		let jobsCall = 0;
		const failPut = new Error('server refused');
		putMock.mockImplementation((path: string) => (path === '/books/1' ? Promise.reject(failPut) : Promise.resolve()));
		getMock.mockImplementation((path: string) => {
			if (path === '/jobs?limit=1') return ++jobsCall === 1 ? jobsGate.promise : Promise.resolve({ jobs: [] });
			if (path.startsWith('/books?')) return listResponse();
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});

		bulkButton('Remove').click(); // opens the confirmation, jobs fetch parked on gate
		await vi.waitFor(() => expect(target.querySelector('[role="dialog"]')).not.toBeNull(), { timeout: 4000 });
		expect(target.textContent).toContain('Loading the list…');

		// Dismiss the dialog (Cancel only gates on busy) and change the
		// criteria: the confirmation's list belongs to the old generation.
		const cancel = [...target.querySelectorAll<HTMLButtonElement>('button')].find((b) => b.textContent?.trim() === 'Cancel');
		expect(cancel).not.toBeUndefined();
		cancel!.click();
		flushSync();
		expect(target.querySelector('[role="dialog"]')).toBeNull();

		await changeFilter();
		await selectAllRows();

		// Mark as done on the new selection fails, arming the error surface.
		bulkButton('Mark as done').click();
		await vi.waitFor(
			() => {
				expect(putMock).toHaveBeenCalledWith('/books/1', { status: 'done' });
				expect(target.querySelector('[role="alert"]')?.textContent).toContain('server refused');
			},
			{ timeout: 4000 }
		);

		// The stale confirmation rejects: the criteria guard must make it a
		// no-op — the error stays the Mark as done failure, not the jobs
		// failure, and no new confirmation list is built.
		jobsGate.reject(jobsFail);
		await Promise.resolve();
		await Promise.resolve();
		await Promise.resolve();
		await Promise.resolve();

		expect(target.querySelector('[role="alert"]')?.textContent).toContain('server refused');
		expect(target.querySelector('[role="alert"]')?.textContent).not.toContain('jobs fetch failed');
		expect(target.querySelector('[role="dialog"]')).toBeNull();
		expect(getMock.mock.calls.filter((c) => c[0] === '/jobs?limit=1').length).toBe(1); // no second confirmation ran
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
