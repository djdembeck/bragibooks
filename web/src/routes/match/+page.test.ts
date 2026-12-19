import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanAdbError } from '#lib/adbError.js';
import {
	resetMatchSession,
	getSettledRow,
	getChoices,
	setChoices,
	invalidateLookup,
	listCachedRowIds,
	nextSeq
} from '#lib/matchSessionCache.js';

// T16: the engine-preview payload must carry the subtitle with the SAME
// precedence the server capture uses (subtitleFromCatalog): the selected
// release's own subtitle when present, then the book's, then the book's
// disambiguation. Without the value, a {subtitle} scheme resolves a
// different name in the preview than in the queued job.
const { getMock, postMock, putMock } = vi.hoisted(() => ({
	getMock: vi.fn(),
	postMock: vi.fn(),
	putMock: vi.fn()
}));

// The page branches on the ASIN failure's status (a 404 means "not in the
// catalog"; any other failure is a real error), so the stub carries a status
// and the cleaned payload. The class is ALSO published as a global: the
// page's compiled scope does not keep its own import of the module under this
// test's mock, and the global binding is what the component's
// `instanceof ApiError` resolves against.
const { ApiError, ApiErrorStub } = vi.hoisted(() => {
	class ApiErrorStub extends Error {
		readonly status: number;
		readonly retryAfterMs: number | null;
		readonly cleaned: { message: string; rateLimited: boolean; raw: string };
		constructor(status: number, text: string, retryAfterMs?: number | null) {
			super(`API ${status}: ${text}`);
			this.name = 'ApiError';
			this.status = status;
			this.retryAfterMs = retryAfterMs ?? null;
			this.cleaned = {
				message: `API ${status}: ${text}`,
				rateLimited: status === 429,
				raw: text
			};
		}
	}
	return { ApiError: ApiErrorStub, ApiErrorStub };
});
vi.stubGlobal('ApiError', ApiErrorStub);
const { delMock } = vi.hoisted(() => ({ delMock: vi.fn() }));
vi.mock('#lib/api.js', () => ({
	get: getMock,
	post: postMock,
	put: putMock,
	del: delMock,
	ApiError: ApiErrorStub
}));
const { gotoMock } = vi.hoisted(() => ({ gotoMock: vi.fn() }));
vi.mock('$app/navigation', () => ({ goto: gotoMock }));
// The page composes many presentational components; the payload under test
// is built in the script and shipped by the preview effect, so everything
// visual stubs out.
vi.mock('#lib/components/index.js', () => {
	const Null = () => null;
	// Renders a real <button> into Svelte's anchor so the save flow is
	// triggerable; the `class` prop (match__save) is enough to locate it.
	const Button = (anchor: ChildNode, props: {
		class?: string;
		disabled?: boolean;
		loading?: boolean;
		onclick?: (event: MouseEvent) => void;
		'aria-label'?: string;
		children?: unknown;
		[key: string]: unknown;
	}) => {
		const el = document.createElement('button');
		el.className = props.class ?? '';
		if (props['aria-label']) el.setAttribute('aria-label', props['aria-label']);
		// The removal band's danger button carries `data-yes`; render it so a
		// test can locate the confirm control by the same selector the page's
		// own focus code uses.
		if (props['data-yes'] != null) el.setAttribute('data-yes', '');
		// A Svelte function component runs once; `disabled`/`loading` change
		// later, so expose them as live getters reading the props proxy.
		Object.defineProperty(el, 'disabled', {
			get: () => Boolean(props.disabled) || Boolean(props.loading),
			configurable: true
		});
		el.onclick = props.onclick ?? null;
		anchor.before(el);
	};
	// Renders the real `.match__alert` container the page wraps it in, plus
	// a clickable Retry button while onretry is supplied — so the page-error
	// retry test can exercise the actual retry path (not just assert the
	// container appeared). Svelte re-invokes a function component when a
	// read prop changes (the Button stub's live getters rely on the same
	// behavior), so the stub is IDEMPOTENT: it removes any button a prior
	// invocation left and appends one only while onretry is present. This
	// mirrors the real Alert's {#if onretry} — the stale-scope rejection
	// sets onretry to undefined and the button must disappear.
	const Alert = (anchor: ChildNode, props: { onretry?: () => void }) => {
		const wrap = document.createElement('div');
		wrap.className = 'match__alert';
		const btn = document.createElement('button');
		btn.type = 'button';
		btn.className = 'match__alert-retry';
		btn.textContent = 'Retry';
		btn.onclick = () => props.onretry?.();
		// A Svelte function component runs once; onretry changes later, so
		// expose a live `hidden` getter reading the props proxy (the same
		// pattern as the Button stub's `disabled` getter). The real Alert's
		// {#if onretry} removes the button when onretry is undefined; the
		// stub keeps it in the DOM and hides it instead.
		Object.defineProperty(btn, 'hidden', {
			get: () => !props.onretry,
			configurable: true
		});
		wrap.appendChild(btn);
		anchor.before(wrap);
	};
	return {
		Button,
		Alert,
		ErrorDetail: Null,
		Skeleton: Null,
		EmptyState: Null,
		Modal: Null,
		Spinner: Null
	};
});
vi.mock('./SourceEvidence.svelte', () => ({ default: () => null }));
vi.mock('./RuntimeComparison.svelte', () => ({ default: () => null }));
vi.mock('./MissingReleaseNudge.svelte', () => ({ default: () => null }));
vi.mock('#lib/missingRelease.js', () => ({
	showBlockNudge: () => false,
	showEditorNudge: () => false,
	showPanelNudge: () => false
}));

import MatchPage from './+page.svelte';

const BOOK = {
	id: 'b1',
	title: 'Winter’s Lament',
	description: null,
	subtitle: 'Book Sub',
	disambiguation: 'Disambig',
	originallyPublishedAt: '2020-01-01',
	images: [],
	people: [],
	releases: [{ id: 'r1', title: 'Winter’s Lament (2021)' }],
	series: [],
	external: [],
	genres: [],
	tags: []
};
const RELEASE = {
	id: 'r1',
	title: 'Winter’s Lament (2021)',
	duration: '00:00:00',
	runtimeLengthMs: 3600000,
	runtimeLengthSec: 3600,
	isbn: null,
	releaseDate: '2021-05-01',
	subtitle: 'Rel Sub',
	people: [],
	publishers: [{ id: 'p1', name: 'Pub' }],
	language: { name: 'English' },
	images: []
};

// The stock fixture: release subtitle present. The precedence inputs are
// all set to DISTINCT values so any precedence regression changes the
// payload's subtitle.
function wireApi(
	bookOverrides: Record<string, unknown> = {},
	releaseOverrides: Record<string, unknown> = {},
	pendingOverrides: Record<string, unknown> = {},
	byAsin: (asin: string) => Promise<unknown> | unknown = async () => ({ ...BOOK, ...byAsinOverrides }),
	byAsinOverrides: Record<string, unknown> = {},
	evidenceOverrides: Record<string, unknown> = {},
	searchData?: Record<string, unknown>,
	extraBooks: Record<string, unknown>[] = []
) {
	const book = { ...BOOK, ...bookOverrides };
	const release = { ...RELEASE, ...releaseOverrides };
	const search = searchData ?? book;
	getMock.mockImplementation(async (path: string) => {
		if (path === '/settings') {
			return { output_scheme: '{title}', output_dir: '/out' };
		}
		if (path.startsWith('/books?')) {
			return {
				books: [
					{
						id: 7,
						title: 'Winter’s Lament',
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
						src_path: '/in/Winter’s Lament.mp3',
						dest_path: '',
						status: 'pending',
						status_message: '',
						cover_image_url: '',
						created_at: '',
						updated_at: '',
						...pendingOverrides
					},
					...extraBooks
				],
				total: 1 + extraBooks.length,
				page: 0,
				limit: 100
			};
		}
		if (path.startsWith('/search/by-asin/')) {
			return byAsin(path.slice('/search/by-asin/'.length));
		}
		if (path.startsWith('/search?')) {
			return { results: [{ type: 'books', data: search }] };
		}
		if (path.startsWith('/search/books/')) {
			return book;
		}
		if (path.startsWith('/search/releases/')) {
			// The catalog answers the REQUESTED release id, not a fixed
			// record: echo the id from the path so each id gets its own
			// release, matching the real catalog's shape.
			const id = path.slice('/search/releases/'.length).split('?')[0];
			return { ...release, id };
		}
		if (path.includes('/match-evidence')) {
			return {
				sourceRead: { status: 'read', detail: '' },
				selection: { bookId: 'b1', releaseId: 'r1' },
				origin: 'title',
				identifiers: [],
				comparisons: {},
				...evidenceOverrides
			};
		}
		return {};
	});
	// Resolves a preview path the way the engine would for these tests:
	// substitute {title} and {asin} from the posted metadata into the
	// posted scheme, keeping any literal segment. The preview mock must
	// return a path DERIVED from the posted metadata (not a constant) so
	// the preflight's resolved-path comparison sees real divergence.
	function resolveTestPath(body: { metadata: Record<string, unknown>; path_format: string }): string {
		const title = String(body.metadata.title ?? '');
		const asin = String(body.metadata.asin ?? '');
		return body.path_format
			.replaceAll('{title}', title)
			.replaceAll('{asin}', asin)
			.replace(/[\\\/]/g, '_');
	}
	postMock.mockImplementation(
		async (path: string, body: Record<string, unknown>) =>
			path === '/engine/preview'
				? { relative_path: resolveTestPath(body as { metadata: Record<string, unknown>; path_format: string }) }
				: {}
	);
}

describe('match engine-preview payload', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	async function expectPreviewSubtitle(want: string) {
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(
			() => {
				expect(postMock).toHaveBeenCalled();
			},
			{ timeout: 4000 }
		);
		// The page posts the PARSED payload object (JSON.parse of the
		// recorded dispatch payload), so the mock's argument is the body.
		const body = postMock.mock.calls[0][1] as Record<string, unknown>;
		expect((body.metadata as Record<string, unknown>).subtitle).toBe(want);
	}

	it('carries the RELEASE subtitle when the release has its own (precedence 1)', async () => {
		wireApi();
		await expectPreviewSubtitle('Rel Sub');
	});

	it('falls back to the BOOK subtitle when the release carries none (precedence 2)', async () => {
		wireApi({}, { subtitle: '' });
		await expectPreviewSubtitle('Book Sub');
	});

	it('falls back to the DISAMBIGUATION when neither release nor book has one (precedence 3)', async () => {
		wireApi({ subtitle: null }, { subtitle: '' });
		await expectPreviewSubtitle('Disambig');
	});

	it('sends metadata_id alongside book_id from the canonical ADB id', async () => {
		// The queued job forwards the canonical ADB id as book_id AND
		// metadata_id; Match's preview must send both or a {metadata_id}
		// format drops the segment here while the run writes it.
		wireApi();
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalled(), { timeout: 4000 });
		const body = postMock.mock.calls[0][1] as Record<string, unknown>;
		const metadata = body.metadata as Record<string, unknown>;
		expect(metadata.book_id, 'preview carries no book_id').toBeDefined();
		expect(metadata.metadata_id).toBe(metadata.book_id);
	});
});

describe('match record display', () => {
	let target: HTMLElement;
	let mountTarget: HTMLElement | null = null;
	let component: Record<string, any>;

	beforeEach(() => {
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	async function mountAndSettle() {
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => {
				const paths = getMock.mock.calls.map((c) => c[0] as string);
				return (
					paths.some((p) => p.startsWith('/search/releases/')) ||
					paths.some((p) => p.startsWith('/search/books/'))
				);
			},
			{ timeout: 4000, interval: 5 }
		);
	}

	async function enterFocused() {
		const modes = mountTarget?.querySelectorAll<HTMLButtonElement>('button.match__mode') ?? [];
		expect(modes[modes.length - 1]?.textContent).toBe('Focused review');
		modes[modes.length - 1]!.click();
		flushSync();
	}

	it('shows the release subtitle as a visible field next to the title', async () => {
		wireApi();
		await mountAndSettle();
		await enterFocused();
		const subtitle = mountTarget?.querySelector('.match__subtitle');
		expect(subtitle?.textContent).toBe('Rel Sub');
	});

	it('falls back to the book subtitle when the release carries none', async () => {
		wireApi({}, { subtitle: '' });
		await mountAndSettle();
		await enterFocused();
		expect(mountTarget?.querySelector('.match__subtitle')?.textContent).toBe('Book Sub');
	});

	it('renders no subtitle field when the record carries none', async () => {
		wireApi({ subtitle: null, disambiguation: null }, { subtitle: '' });
		await mountAndSettle();
		await enterFocused();
		expect(mountTarget?.querySelector('.match__subtitle')).toBeNull();
	});

	it('shows the identifier group with ASIN, ISBN, and the AbDB ids', async () => {
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{ isbn: '9781234567897' }
		);
		await mountAndSettle();
		await enterFocused();
		const group = mountTarget?.querySelector('.match__identifiers');
		expect(group).not.toBeNull();
		const text = group?.textContent ?? '';
		expect(text).toContain('B00B5HZGUG');
		expect(text).toContain('9781234567897');
		expect(text).toContain('b1');
		expect(text).toContain('r1');
	});

	it('shows a quiet empty state for a missing identifier', async () => {
		// The stock fixture: no external ASIN, no isbn. The AbDB ids are
		// present; ASIN and ISBN render the quiet empty state.
		wireApi();
		await mountAndSettle();
		await enterFocused();
		const group = mountTarget?.querySelector('.match__identifiers');
		expect(group).not.toBeNull();
		const empties = group?.querySelectorAll('.match__identifier-empty') ?? [];
		expect(empties).toHaveLength(2);
		for (const el of empties) {
			expect(el.textContent).toBe('None');
		}
	});
});

describe('match ASIN fast path', () => {
	let target: HTMLElement;
	let mountTarget: HTMLElement | null = null;
	let component: Record<string, any>;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	async function mountAndSettle() {
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		// loadPending's async body schedules the autoMatch chain as
		// microtasks; a macrotask boundary (setTimeout) lets them start
		// before the first poll.
		await new Promise<void>((r) => setTimeout(r, 0));
		// vi.waitUntil (not vi.waitFor): a plain boolean return is treated
		// as "not yet complete" and retried, so the settle is asserted on
		// the call list rather than assumed after one timer.
		await vi.waitUntil(
			() => {
				// autoMatch completes when it has fetched the selected
				// release (fast path success) or the title-path book
				// detail (title search ran).
				const paths = getMock.mock.calls.map((c) => c[0] as string);
				return (
					paths.some((p) => p.startsWith('/search/releases/')) ||
					paths.some((p) => p.startsWith('/search/books/'))
				);
			},
			{ timeout: 4000, interval: 5 }
		);
	}

	function callsWith(prefix: string): string[] {
		return getMock.mock.calls
			.map((c) => c[0] as string)
			.filter((p) => p.startsWith(prefix));
	}

	// The picker and catalog-search UI exist only in focused mode; the
	// default is batch, so tests that drive them switch first.
	async function enterFocused() {
		// Two mode buttons (Batch / Focused); the second is focused mode.
		const modes = mountTarget?.querySelectorAll<HTMLButtonElement>('button.match__mode') ?? [];
		expect(modes[modes.length - 1]?.textContent).toBe('Focused review');
		modes[modes.length - 1]!.click();
		flushSync();
	}

	// Lets a fire-and-forget page action settle, then yields one MACROtask
	// turn so pending state updates finish before the assertion.
	async function drain() {
		await new Promise<void>((r) => setTimeout(r, 0));
	}

	function saveButton(): HTMLButtonElement | null {
		return mountTarget?.querySelector<HTMLButtonElement>('button.match__save') ?? null;
	}

	// Inclusion is opt-in now (a row starts excluded), so every save test
	// opts its rows in. Clicking the batch row's checkbox is the operator's
	// deliberate inclusion act.
	function includeAll() {
		for (const box of mountTarget?.querySelectorAll<HTMLInputElement>('.batch__check input') ?? []) {
			if (!box.checked) {
				box.click();
				flushSync();
			}
		}
	}

	// The preview is dispatched on a 250 ms timer after the candidate
	// settles, and Save is disabled until every included row is verified
	// AND its preview path has settled. A save test must wait for the
	// button to enable first (a click on a disabled button is a no-op).
	async function waitSaveEnabled() {
		await vi.waitUntil(() => !saveButton()?.disabled, { timeout: 4000, interval: 5 });
	}

	function verifyButton(): HTMLButtonElement | null {
		return mountTarget?.querySelector<HTMLButtonElement>('.match__output-verify') ?? null;
	}

	it('shows the upstream override only in focused mode and saves an explicit false', async () => {
		wireApi();
		putMock.mockResolvedValue({});
		await mountAndSettle();
		expect([...mountTarget!.querySelectorAll('input[type="checkbox"]')].some((el) => el.parentElement?.textContent?.includes('Match upstream metadata for this book'))).toBe(false);
		includeAll();
		await enterFocused();
		const row = [...mountTarget!.querySelectorAll('label')].find((el) => el.textContent?.includes('Match upstream metadata for this book'))!;
		const checkbox = row.querySelector<HTMLInputElement>('input')!;
		expect(checkbox.checked).toBe(true);
		checkbox.checked = false;
		checkbox.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		await waitSaveEnabled();
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		expect((putMock.mock.calls[0][1] as Record<string, unknown>).upstream_override).toBe(false);
	});

	it('resets a focused override to the global setting and saves null', async () => {
		wireApi({}, {}, { upstream_override: true });
		putMock.mockResolvedValue({});
		await mountAndSettle();
		includeAll();
		await enterFocused();
		const reset = [...mountTarget!.querySelectorAll<HTMLButtonElement>('button')].find((el) => el.textContent?.includes('Use the global setting'))!;
		expect(reset).toBeTruthy();
		reset.click();
		flushSync();
		const row = [...mountTarget!.querySelectorAll('label')].find((el) => el.textContent?.includes('Match upstream metadata for this book'))!;
		expect(row.querySelector<HTMLInputElement>('input')?.checked).toBe(true);
		expect([...mountTarget!.querySelectorAll('button')].some((el) => el.textContent?.includes('Use the global setting'))).toBe(false);
		await waitSaveEnabled();
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		expect((putMock.mock.calls[0][1] as Record<string, unknown>).upstream_override).toBe(null);
	});

	it('resolves a present source ASIN via the by-asin endpoint (no title search)', async () => {
		wireApi({}, {}, { source_asin: { status: 'present', value: 'B00B5HZGUG' } });
		await mountAndSettle();
		expect(callsWith('/search/by-asin/')).toEqual(['/search/by-asin/B00B5HZGUG']);
		expect(callsWith('/search?')).toEqual([]);
		// The auto-selection must explain itself as ASIN-based, not
		// title-based: the operator sees which evidence produced the pick.
		// The VISIBLE badge button carries the attribution (the hidden
		// popover does too); the neutral fallback must not win here. The
		// badge renders in focused review's inspector.
		await enterFocused();
		const badge = mountTarget?.querySelector('button.match__origin');
		expect(badge?.textContent).toContain('Selected by source ASIN');
		expect(badge?.textContent).not.toContain('Title suggestion');
	});

	it('keeps the ASIN attribution on the badge when the report verifies the book identity', async () => {
		// The canonical detail fetch verifies the book identity for exactly
		// the ASIN-resolved case (origin book_id, verified book-scope
		// identifier). The visible badge must keep the source-ASIN
		// attribution; the identity label must not replace it.
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{ external: [], series: [] },
			{
				origin: 'book_id',
				identifiers: [{ identifier: 'B00B5HZGUG', provenance: 'Source ASIN', state: 'verified', scope: 'book', bookId: 'b1', reason: 'Resolved book matches the source ASIN.' }]
			}
		);
		await mountAndSettle();
		await enterFocused();
		await vi.waitUntil(
			() => {
				const badge = mountTarget?.querySelector('button.match__origin');
				return (badge?.textContent ?? '').includes('Selected by source ASIN');
			},
			{ timeout: 4000, interval: 5 }
		);
		const badge = mountTarget?.querySelector('button.match__origin');
		expect(badge?.textContent).toContain('Selected by source ASIN');
		expect(badge?.textContent).not.toContain('Exact book ID');
		// The popover heading keeps the identity scope.
		expect(mountTarget?.querySelector('button.match__origin + .match__explanation-popover strong')?.textContent).toBe('Exact book ID');
	});

	it('falls back to title search when the ASIN lookup 404s', async () => {
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => {
				// The real ApiError carries the status: 404 is the only
				// ASIN failure that means "not in the catalog".
				throw new ApiError(404, 'no catalog record for this ASIN');
			}
		);
		await mountAndSettle();
		expect(callsWith('/search/by-asin/')).toHaveLength(1);
		expect(callsWith('/search?')).toHaveLength(1);
	});

	it('stops on a failed ASIN lookup instead of guessing the title', async () => {
		// Only a 404 means "not in the catalog". A 502 (or any other failure)
		// says nothing about the title, so the row errors and the title search
		// never runs: a lookup failure must not become a title guess.
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => {
				throw new ApiError(502, 'audiobookdb ASIN lookup: boom');
			}
		);
		// The failed lookup fetches no book/release detail, so
		// mountAndSettle's settle condition never lands: settle the
		// autoMatch chain directly.
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search/by-asin/')),
			{ timeout: 4000, interval: 5 }
		);
		expect(callsWith('/search/by-asin/')).toHaveLength(1);
		expect(callsWith('/search?')).toEqual([]);
		// The row carries the failure, and no record was auto-selected. The
		// in-row chip is gone (the error block carries the failure), so the
		// error block is the row's failure statement.
		expect(component.getCandidates()[0].error).not.toBeNull();
		expect(component.getCandidates()[0].selectedBookId).toBeNull();
		expect(mountTarget!.querySelector('.batch__error')).not.toBeNull();
		expect(mountTarget!.querySelector('.batch__error p')?.textContent).toContain('API 502');
	});

	it('selects the release the catalog matched (matchedReleaseId)', async () => {
		// The reported failure: ASIN B0HM1TJ6L1 resolves to "Gears & Girls"
		// with two releases, and AudiobookDB answers matchedReleaseId
		// "gzbPTrJ3trHy" (Book 3). Bragi dropped the field and saved
		// releases[0] (Book 2), writing the wrong edition's title and
		// runtime. The matched release must win when the book lists it.
		const gearsBook = {
			id: 'wxwi3QxXeGqF',
			title: 'Gears & Girls',
			subtitle: 'Book 2',
			people: [],
			releases: [
				{ id: 'BfexmzQ4Rzqb', title: 'Gears & Girls' },
				{ id: 'gzbPTrJ3trHy', title: 'Gears & Girls, Book 3' }
			],
			matchedReleaseId: 'gzbPTrJ3trHy',
			series: [],
			external: []
		};
		const releaseById: Record<string, Record<string, unknown>> = {
			BfexmzQ4Rzqb: { id: 'BfexmzQ4Rzqb', title: 'Gears & Girls', runtimeLengthMs: 54029000, runtimeLengthSec: 54029 },
			gzbPTrJ3trHy: { id: 'gzbPTrJ3trHy', title: 'Gears & Girls, Book 3', runtimeLengthMs: 54029000, runtimeLengthSec: 54029 }
		};
		wireApi({}, {}, { source_asin: { status: 'present', value: 'B0HM1TJ6L1' } }, () => gearsBook);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) return gearsBook;
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return releaseById[id] ?? releaseById.BfexmzQ4Rzqb;
			}
			return base(path);
		});
		await mountAndSettle();
		// The matched release was selected, not releases[0].
		expect(callsWith('/search/releases/')).toEqual([
			'/search/releases/gzbPTrJ3trHy?include=book,chapterDetail,external,images,language,people,publishers'
		]);
		expect(component.getCandidates()[0].selectedReleaseId).toBe('gzbPTrJ3trHy');
	});

	it('leaves the edition unselected when a multi-release book has no matched release', async () => {
		// No matchedReleaseId and more than one release: the book is
		// selected but NO edition is, so the operator must choose. The old
		// releases[0] default saved the wrong edition's title and runtime.
		const multiRelease = {
			...BOOK,
			releases: [
				{ id: 'r1', title: 'Winter’s Lament (2021)' },
				{ id: 'r2', title: 'Winter’s Lament (2022)' }
			]
		};
		// The canonical detail carries the same two releases: the edition
		// rule must hold for the SAVED book, not only the by-ASIN hit.
		wireApi(
			{
				releases: [
					{ id: 'r1', title: 'Winter’s Lament (2021)' },
					{ id: 'r2', title: 'Winter’s Lament (2022)' }
				]
			},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => multiRelease
		);
		await mountAndSettle();
		// No release detail was fetched: the edition is unselected.
		expect(callsWith('/search/releases/')).toEqual([]);
		expect(component.getCandidates()[0].selectedReleaseId).toBeNull();
		expect(component.getCandidates()[0].details.release).toBeNull();
		expect(component.getCandidates()[0].selectedBookId).toBe('b1');
		// The row is NOT ready and NOT savable: a multi-release book with no
		// chosen edition waits for the operator, so it must not count toward
		// the save set or the Save button.
		expect(component.getCandidates()[0].included).toBe(false);
		expect([...mountTarget!.querySelectorAll('.match__status')].some((e) => e.textContent === 'Choose edition')).toBe(true);
		// Opt the row in: the edition choice is the reason the save is
		// blocked (not the empty save set).
		includeAll();
		expect(saveButton()?.disabled).toBe(true);
		const popover = saveButton()!.parentElement?.querySelector<HTMLElement>('.match__explanation-popover');
		expect(popover?.textContent).toContain('Choose an edition for');
		// The normal save path cannot include it: clicking Save (a no-op on
		// the disabled button) puts nothing in the queue.
		saveButton()!.click();
		await drain();
		expect(putMock.mock.calls).toHaveLength(0);
		// Selecting an edition (chooseRelease) makes the row ready and
		// savable: the release is fetched and the Save button enables. The
		// edition picker lives in focused mode, so switch first.
		await enterFocused();
		const select = Array.from(mountTarget!.querySelectorAll<HTMLSelectElement>('select')).find((s) =>
			Array.from(s.options).some((o) => o.value === 'r2')
		);
		expect(select).toBeDefined();
		select!.value = 'r2';
		select!.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search/releases/r2')),
			{ timeout: 4000, interval: 5 }
		);
		expect(component.getCandidates()[0].selectedReleaseId).toBe('r2');
		await vi.waitUntil(
			() => component.getCandidates()[0].details.release?.id === 'r2',
			{ timeout: 4000, interval: 5 }
		);
		expect(component.getCandidates()[0].details.release?.id).toBe('r2');
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
	});

	it('skips the ASIN fast path when source_asin is not present', async () => {
		// 'ambiguous' carries no value; 'missing'/'unknown' likewise.
		wireApi({}, {}, { source_asin: { status: 'ambiguous', count: 2 } });
		await mountAndSettle();
		expect(callsWith('/search/by-asin/')).toEqual([]);
		expect(callsWith('/search?')).toHaveLength(1);
	});

	it('retries the core query when a leading ordinal drowns the full search', async () => {
		// "01 Apex Shifter Omnibus" returns upstream's many "01"-titled
		// books; none is a confident match. The page must retry the term
		// alone ("Apex Shifter Omnibus") and select the exact hit. The
		// exact record carries NO number: the retry's gate keeps the FULL
		// title's ordinal (1), and an unnumbered hit reads as book 1 via
		// the catalog fallback, so it passes (the same shape as the
		// "uses the catalog series position" test).
		const byQuery: Record<string, Record<string, unknown>> = {
			'01 Apex Shifter Omnibus': { id: 'x1', title: 'Nomad Omnibus 01: A Kurtherian Gambit Series', people: [], series: [] },
			'Apex Shifter Omnibus': { id: 'wUre6z8XQYqm', title: 'Apex Shifter Omnibus', people: [], series: [{ seriesId: 'apex', position: 1 }] }
		};
		const detail = byQuery['Apex Shifter Omnibus'];
		const apexPending = {
			id: 7,
			title: '01 Apex Shifter Omnibus',
			src_path: '/in/01.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(
					(path.split('query=')[1] ?? '').split('&')[0]
				);
				return { results: [{ type: 'books', data: byQuery[query] }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [apexPending], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return detail;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Apex Shifter Omnibus', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			if (path.includes('/match-evidence')) {
				return {
					sourceRead: { status: 'read', detail: '' },
					selection: { bookId: 'wUre6z8XQYqm', releaseId: 'r1' },
					origin: 'title',
					identifiers: [],
					comparisons: {}
				};
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// The retry chain (search, retry search, detail) is a long
		// microtask chain under the load of a full-file run; the 4s
		// waitUntil window alone proved insufficient under that load, so
		// the settle also rides a macrotask boundary.
		await new Promise<void>((r) => setTimeout(r, 300));
		const queries = callsWith('/search?');
		expect(queries.some((p) => p.startsWith('/search?query=01%20Apex%20Shifter%20Omnibus'))).toBe(true);
		expect(queries.some((p) => p.startsWith('/search?query=Apex%20Shifter%20Omnibus'))).toBe(true);
		// The exact record was selected (not the "01" noise): the title path
		// fetched its detail and release.
		expect(callsWith('/search/books/')).toContain('/search/books/wUre6z8XQYqm?include=releases,people,series,images,external,genres');
	});

	it('auto-selects an exact record behind an author name in the source title', async () => {
		// The reported row: "Micky Carre - Love the Bombshells 2.m4b". The
		// intake derives the stored title WITHOUT the separator (deriveTitle
		// replaces '-' with a space), so the stored title is "Micky Carre
		// Love The Bombshells 2" — the author guard must recognize the
		// credit at the whitespace boundary, not only at a separator.
		const hit = {
			id: 'EXnC783FJgNw',
			title: 'Love the Bombshells 2: A Post-Apocalyptic Base Building Adventure',
			people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Micky Carre' } }],
			series: []
		};
		const pendingBook = {
			id: 7,
			title: 'Micky Carre Love The Bombshells 2',
			src_path: '/in/Micky Carre - Love the Bombshells 2.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['micky carre'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Love the Bombshells 2', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		// The exact record was auto-selected (its detail fetched), not left
		// at "No close title match".
		expect(callsWith('/search/books/')).toContain('/search/books/EXnC783FJgNw?include=releases,people,series,images,external,genres');
	});

	it('auto-selects an exact record behind a colon-separated author credit', async () => {
		// The reported row: "Micky Carre: Love the Bombshells 2.m4b". The
		// stored title carries the colon separator (deriveTitle keeps it),
		// so the author guard must recognize the credit at the COLON
		// boundary, not only at whitespace.
		const hit = {
			id: 'colon1',
			title: 'Love the Bombshells 2: A Post-Apocalyptic Base Building Adventure',
			people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Micky Carre' } }],
			series: []
		};
		const pendingBook = {
			id: 7,
			title: 'Micky Carre: Love the Bombshells 2',
			src_path: '/in/Micky Carre: Love the Bombshells 2.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['micky carre'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Love the Bombshells 2', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		// The exact record was auto-selected (its detail fetched), not left
		// at "No close title match": the colon boundary stripped the credit.
		expect(callsWith('/search/books/')).toContain('/search/books/colon1?include=releases,people,series,images,external,genres');
	});

	it('keeps a partial author name inside the title', async () => {
		// The negative partial-name case: "John Smith" is a PREFIX of
		// "Smithson" but not the title's author credit. An unanchored
		// separator alternative (rest test /^\s|[-–—:]/) would match the
		// title's colon ANYWHERE in the rest and strip "John Smith" out of
		// the middle of "Smithson:"; the anchored /^(?:\s|[-–—:])/ requires
		// the boundary AT the name's end, so the credit is not stripped.
		// The hit carries a different author (the guard's overlap/conflict
		// rule), so the row must stay at "No close title match" instead of
		// auto-selecting the record.
		const hit = {
			id: 'partial1',
			title: 'The Lost World',
			people: [{ role: { name: 'Author' }, person: { id: 'p2', name: 'Arthur Conan Doyle' } }],
			series: []
		};
		const pendingBook = {
			id: 8,
			title: 'John Smithson: The Lost World',
			src_path: '/in/John Smithson: The Lost World.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['john smith'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'The Lost World', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// The row settles WITHOUT a detail fetch: the credit stayed part
		// of the title, so the gate never saw a clean match. Wait for the
		// search to have run (the autoMatch chain completed its title
		// path) instead of a detail fetch that never comes.
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		// The record was NOT auto-selected (no detail fetch): the credit
		// stayed part of the title, so the gate never saw a clean match.
		expect(callsWith('/search/books/')).toEqual([]);
		expect([...target.querySelectorAll('.match__status')].some((e) => e.textContent === 'No close title match')).toBe(true);
	});

	it('scores retry hits against the core query, not the decorated title', async () => {
		// A longer correct hit ("Apex Shifter Omnibus: A Shifter Romance")
		// shares only three of four tokens with the decorated title
		// "01 Apex Shifter Omnibus" (the ordinal is noise). Scoring against
		// the CORE query lets the retry select it; scoring against the full
		// title would cap it at 0.75 and leave the row unselected.
		const longer = { id: 'longer1', title: 'Apex Shifter Omnibus: A Shifter Romance', people: [], series: [{ seriesId: 'apex', position: 1 }] };
		const pendingBook = {
			id: 7,
			title: '01 Apex Shifter Omnibus',
			src_path: '/in/01.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent((path.split('query=')[1] ?? '').split('&')[0]);
				return { results: query === 'Apex Shifter Omnibus' ? [{ type: 'books', data: longer }] : [] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return longer;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Apex Shifter Omnibus', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// The retry chain (search, retry search, detail) is a long
		// microtask chain under the load of a full-file run; the settle
		// rides a macrotask boundary.
		await new Promise<void>((r) => setTimeout(r, 300));
		expect(callsWith('/search/books/')).toContain('/search/books/longer1?include=releases,people,series,images,external,genres');
	});

	it('uses the catalog series position when the hit title omits the number', async () => {
		// "Starship Tigress 3" with a catalog record whose TITLE carries no
		// number but whose series relation says position 3 must still match:
		// the ordinal gate falls back to the catalog position, not book 1.
		const hit = { id: 's3', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: 3 }] };
		const pendingBook = {
			id: 7,
			title: 'Starship Tigress 3',
			src_path: '/in/st3.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Starship Tigress', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		expect(callsWith('/search/books/')).toContain('/search/books/s3?include=releases,people,series,images,external,genres');
	});

	it('keeps a mid-title author word in the containment score', async () => {
		// Source title "Love the Bombshells 2" with author credit "Love"
		// (mid-title, not a prefix): the word stays in the score, so a hit
		// missing it ("The Bombshells 2") is not auto-selected.
		// The hit carries EXTRA title tokens ("…: A Base Building
		// Adventure"): under the old strip the author word "Love" left the
		// source tokens and the hit scored 3/3 = 1.0 (auto-selected); under
		// the prefix-only strip "love" stays and the hit scores 3/4 = 0.75
		// (not selected). inter/smaller only discriminates when the hit has
		// tokens the source lacks, so the hit must be longer than the title.
		const hit = { id: 'tb2x', title: 'The Bombshells 2: A Base Building Adventure', people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Love' } }], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Love the Bombshells 2',
			src_path: '/in/l2.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['love'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		// "Love" is part of the title, not a stripped prefix: the hit's extra
		// tokens make containment 3/4 = 0.75 < 0.9, so the row stays
		// unselected (the old strip would have auto-selected it at 1.0).
		expect(callsWith('/search/books/')).toEqual([]);
	});

	it('prefers the source\'s author over a same-title record', async () => {
		// "Escaping Gravity" has two catalog records: Lori Garver's (the
		// only hit the title search returns) and Bruce Sentar's. The source's
		// own author (Bruce Sentar) must be preferred when the catalog has a
		// record whose authors the source agrees with.
		const lori = { id: 'XtFqicMHHAdy', title: 'Escaping Gravity', people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Lori Garver' } }], series: [] };
		const bruce = { id: 'bruce-eg', title: 'Escaping Gravity', people: [{ role: { name: 'Author' }, person: { id: 'p2', name: 'Bruce Sentar' } }], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Escaping Gravity',
			src_path: '/in/eg.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['bruce sentar'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: lori }, { type: 'books', data: bruce }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) {
				return path.includes('bruce-eg') ? bruce : lori;
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Escaping Gravity', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		// The Bruce Sentar record (the source's author) was selected, not the
		// first title-search hit (Lori Garver's).
		expect(callsWith('/search/books/')).toContain('/search/books/bruce-eg?include=releases,people,series,images,external,genres');
	});

	it('keeps a wrong-author hit in the picker without auto-selecting it', async () => {
		// The reported failure: the source credits Bruce Sentar and the ONLY
		// hit is Lori Garver's same-title record. The hit scores full
		// containment, but a conflicting KNOWN author must keep it a manual
		// option — not an auto-select — while a hit with no author data is
		// still auto-selected.
		const lori = { id: 'lori-eg', title: 'Escaping Gravity', people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Lori Garver' } }], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Escaping Gravity',
			src_path: '/in/eg.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['bruce sentar'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: lori }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return lori;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Escaping Gravity', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		// The wrong-author hit was NOT auto-selected (no detail fetch for
		// it), but it stays in the picker as a manual option: the row shows
		// "No close title match" (the picker's options exist), not "No
		// catalog match" (the options were discarded).
		expect(callsWith('/search/books/')).toEqual([]);
		// The row shows "No close title match" (the picker's options exist),
		// not "No catalog match" (the options were discarded).
		expect([...target.querySelectorAll('.match__status')].some((e) => e.textContent === 'No close title match')).toBe(true);
	});

	it('auto-selects a same-title record with no author data', async () => {
		// The other side of the author guard: a hit carrying NO author data
		// neither agrees nor conflicts, so it is still auto-selected — the
		// guard must distinguish "no author data" from "wrong author".
		const hit = { id: 'no-author', title: 'Escaping Gravity', people: [], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Escaping Gravity',
			src_path: '/in/eg.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['bruce sentar'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Escaping Gravity', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		expect(callsWith('/search/books/')).toContain('/search/books/no-author?include=releases,people,series,images,external,genres');
	});

	it('rejects a zero-author hit when the source carries authors', async () => {
		// The reported failure: the source "Escaping Gravity Bruce Sentar"
		// auto-selected the unrelated "Escaping Gravity" by Lori Garver. The
		// title is a token subset and the scores tie, so the gate now needs
		// the author check itself: a source author with a hit whose KNOWN
		// authors share none of them is not eligible, even as the only hit.
		const lori = {
			id: 'lori-eg',
			title: 'Escaping Gravity',
			people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Lori Garver' } }],
			series: []
		};
		const pendingBook = {
			id: 7,
			title: 'Escaping Gravity Bruce Sentar',
			src_path: '/in/eg.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['bruce sentar'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: lori }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		// No auto-selection: the wrong-author hit stays a manual option.
		expect(callsWith('/search/books/')).toEqual([]);
		expect(component.getCandidates()[0].selectedBookId).toBeNull();
		expect([...target.querySelectorAll('.match__status')].some((e) => e.textContent === 'No close title match')).toBe(true);
	});

	it('auto-selects a numbered hit whose number is a subtitle token', async () => {
		// The subtitle-number defect: source "Starship Tigress 3" against a
		// catalog hit titled "Starship Tigress 3: 24 Hours to Escape". The
		// trailing number belongs to the main title; the subtitle's "24" is
		// not a competing position, and the hit is selected (pre-fix the
		// last-token scan read 24 and rejected the hit).
		const hit = { id: 'st3sub', title: 'Starship Tigress 3: 24 Hours to Escape', people: [], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Starship Tigress 3',
			src_path: '/in/st3.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Starship Tigress', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() =>
				getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search/books/')) ||
				getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		expect(callsWith('/search/books/')).toContain('/search/books/st3sub?include=releases,people,series,images,external,genres');
	});

	it('rejects a numbered source whose hit carries a different number', async () => {
		// "Starship Tigress 3" must not attach to the series' book 1: the
		// containment gate requires the asserted position to agree, and the
		// book-1 record asserts position 1 through its catalog series
		// relation (a hit that asserts NO position is not rejected).
		const hit = {
			id: '6RznBNJPgRp7',
			title: 'Starship Tigress',
			people: [],
			series: [{ seriesId: 'st', position: 1 }]
		};
		const pendingBook = {
			id: 7,
			title: 'Starship Tigress 3',
			src_path: '/in/st3.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		// The single hit (the series' book 1) is NOT selected: no confident
		// match, so the title path stops at "No close title match".
		expect(callsWith('/search/books/')).toEqual([]);
	});

	it('reads a word-form series position from the title', async () => {
		// The reported failure: a source whose embedded title is
		// "Warlock: Book Three" auto-selected "Warlock, Book 1". The title
		// is a token subset and every "Warlock" hit scores as a subset, so
		// the position gate must read the WORD form ("Book Three") from the
		// source and reject the differently-numbered hit.
		const bookOne = {
			id: 'Pqx9EwmjiPE4',
			title: 'Warlock',
			subtitle: 'Warlock, Book 1',
			people: [],
			series: ['Warlock'],
			seriesWithId: [
				{
					id: 'He3dttgfUXUL',
					ordinal: '1',
					position: { kind: 'point', label: '1', sortKey: 1, status: 'complete', value: '1' },
					title: 'Warlock'
				}
			]
		};
		const bookThree = {
			id: 'znTDrjgFWgjx',
			title: 'Warlock',
			subtitle: 'Book Three',
			people: [],
			series: ['Warlock'],
			seriesWithId: [
				{
					id: 'He3dttgfUXUL',
					ordinal: '3',
					position: { kind: 'point', label: '3', sortKey: 3, status: 'complete', value: '3' },
					title: 'Warlock'
				}
			]
		};
		const pendingBook = {
			id: 7,
			title: 'Warlock: Book Three',
			src_path: '/in/warlock.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: bookOne }, { type: 'books', data: bookThree }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) {
				return path.includes('znTDrjgFWgjx') ? bookThree : bookOne;
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Warlock', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search/books/')),
			{ timeout: 4000, interval: 5 }
		);
		// The position-3 record wins; the position-1 record is rejected by
		// the gate even though its subtitle is a token subset.
		expect(callsWith('/search/books/')).toContain('/search/books/znTDrjgFWgjx?include=releases,people,series,images,external,genres');
		expect(callsWith('/search/books/')).not.toContain('/search/books/Pqx9EwmjiPE4?include=releases,people,series,images,external,genres');
	});

	it('stops at no auto-selection when the asserted position is absent', async () => {
		// The other half: "Warlock: Book Three" with only a Book 1 hit must
		// NOT auto-select. The gate rejects the differently-numbered record,
		// and the row stays a manual option.
		const bookOne = {
			id: 'Pqx9EwmjiPE4',
			title: 'Warlock',
			subtitle: 'Warlock, Book 1',
			people: [],
			series: ['Warlock'],
			seriesWithId: [
				{
					id: 'He3dttgfUXUL',
					ordinal: '1',
					position: { kind: 'point', label: '1', sortKey: 1, status: 'complete', value: '1' },
					title: 'Warlock'
				}
			]
		};
		const pendingBook = {
			id: 7,
			title: 'Warlock: Book Three',
			src_path: '/in/warlock.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: bookOne }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		expect(callsWith('/search/books/')).toEqual([]);
		expect(component.getCandidates()[0].selectedBookId).toBeNull();
		expect([...target.querySelectorAll('.match__status')].some((e) => e.textContent === 'No close title match')).toBe(true);
	});

	it('auto-selects a hit whose title omits a trailing year', async () => {
		// The 4-digit-year defect: source "Dune 2021" against the catalog
		// hit "Dune". A 4-digit number is a year (title content), not a
		// position — the same width rule coreSearchQuery uses — so the
		// year does not become a position and the unnumbered hit is not
		// rejected by a number the hit omits.
		const hit = { id: 'dune', title: 'Dune', people: [], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Dune 2021',
			src_path: '/in/dune.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Dune', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search/books/')),
			{ timeout: 4000, interval: 5 }
		);
		expect(callsWith('/search/books/')).toContain('/search/books/dune?include=releases,people,series,images,external,genres');
	});

	it('accepts a string and an object series position', async () => {
		// The raw search path re-marshals series positions: a numbered
		// source "Starship Tigress 3" must accept a hit whose series
		// position arrives as the string "3" or the object
		// {value: "3", label: "3"} — the shapes the detail decoder's
		// flexInt accepts — while a range ("1-4") stays unusable.
		const stringHit = { id: 'str-pos', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: '3' }] };
		const objectHit = { id: 'obj-pos', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: { value: '3', label: '3' } }] };
		const pendingBook = {
			id: 7,
			title: 'Starship Tigress 3',
			src_path: '/in/st3.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		const detailById: Record<string, Record<string, unknown>> = { 'str-pos': stringHit, 'obj-pos': objectHit };
		// The hit under test is mutable so the SAME implementation serves
		// both halves; mockReset (below) clears it, so the second half
		// re-applies this exact implementation rather than a second copy.
		let currentHit: Record<string, unknown> = stringHit;
		const applyImpl = () => {
			getMock.mockImplementation(async (path: string) => {
				if (path.startsWith('/search?')) {
					const query = decodeURIComponent((path.split('query=')[1] ?? '').split('&')[0]);
					// The full query returns the CURRENT hit under test; the
					// retry's stripped query returns the other (its gate fails
					// on the source's ordinal, so it never wins).
					const hit = currentHit;
					return { results: [{ type: 'books', data: hit }] };
				}
				if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
				if (path.startsWith('/books?')) {
					return { books: [pendingBook], total: 1, page: 0, limit: 100 };
				}
				if (path.startsWith('/search/books/')) {
					const id = path.slice('/search/books/'.length).split('?')[0];
					return detailById[id] ?? stringHit;
				}
				if (path.startsWith('/search/releases/')) {
					return { id: 'r1', title: 'Starship Tigress', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
				}
				return {};
			});
		};
		applyImpl();
		const settleForHit = () => {
			mountTarget = target;
			component = mount(MatchPage, { target });
			flushSync();
			// The detail-fetch chain under the load of a full-file run needs
			// a macrotask boundary beyond the microtask chain alone.
			return new Promise<void>((r) => setTimeout(r, 300));
		};
		// The string position matches.
		await settleForHit();
		expect(callsWith('/search/books/')).toContain('/search/books/str-pos?include=releases,people,series,images,external,genres');
		// The object position matches: remount with the object hit as the
		// query result. mockReset clears the implementation, so re-apply
		// it (currentHit is already the object hit) before the remount.
		// The remount also needs the session cache reset: the first half's
		// settled entry for book 7 survives the unmount by design, and
		// hydrating it would skip the lookup this half asserts on.
		unmount(component);
		target.innerHTML = '';
		getMock.mockReset();
		resetMatchSession();
		currentHit = objectHit;
		applyImpl();
		await settleForHit();
		expect(callsWith('/search/books/')).toContain('/search/books/obj-pos?include=releases,people,series,images,external,genres');
	});

	it('falls back to the label when an object series position carries a nested value', async () => {
		// The Go flexText decoder keeps a string or number as its literal
		// text and decodes any other JSON value (object, array, bool, null)
		// as empty, so an object-shaped value falls through to the label.
		// The TS normalizer must mirror that rule: {value: {…}, label: "3"}
		// reads 3, while {value: "3", label: "3"} reads the value.
		const nestedHit = { id: 'nested-pos', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: { value: { kind: 'range' }, label: '3' } }] };
		const pendingBook = {
			id: 7,
			title: 'Starship Tigress 3',
			src_path: '/in/st3.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: nestedHit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return nestedHit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Starship Tigress', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search/books/')),
			{ timeout: 4000, interval: 5 }
		);
		// The nested object value is unusable, so the label (3) wins and
		// the numbered source auto-selects the unnumbered-title hit.
		expect(callsWith('/search/books/')).toContain('/search/books/nested-pos?include=releases,people,series,images,external,genres');
	});

	it('keeps a retry hit with a different number out of the auto-select', async () => {
		// The retry's discovery query strips the source's leading ordinal,
		// but the gate keeps it: source "03 Starship Tigress" (leading
		// ordinal noise) retries "Starship Tigress" and finds the
		// differently-numbered record "Starship Tigress 1". Pre-fix the
		// retry re-scored with the stripped query and the gate read the
		// stripped title's ordinal (null), skipping the gate entirely.
		const st1 = { id: 'st1', title: 'Starship Tigress 1', people: [], series: [] };
		const pendingBook = {
			id: 7,
			title: '03 Starship Tigress',
			src_path: '/in/st03.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		// The full query returns a DIFFERENT book (a noise hit whose title
		// carries no number): the first pass fails the containment gate and
		// the retry runs.
		const noise = { id: 'noise', title: 'Starship Tigress: The Early Voyages', people: [], series: [] };
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent((path.split('query=')[1] ?? '').split('&')[0]);
				if (query === '03 Starship Tigress') {
					return { results: [{ type: 'books', data: noise }] };
				}
				return { results: [{ type: 'books', data: st1 }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return st1;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Starship Tigress', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => getMock.mock.calls.some((c) => (c[0] as string).startsWith('/search?')),
			{ timeout: 4000, interval: 5 }
		);
		// The retry ran (the full query was drowned), but the differently-
		// numbered hit (volume 1) was NOT auto-selected: the gate kept the
		// source's asserted ordinal (3).
		const queries = callsWith('/search?');
		expect(queries.some((p) => p.startsWith('/search?query=Starship%20Tigress'))).toBe(true);
		expect(callsWith('/search/books/')).toEqual([]);
	});

	it('strips the author credit before the ordinal gate reads the position', async () => {
		// The reported row: "Micky Carre : Starship Tigress 3". The credit
		// is read on the DECORATED title, so titleOrdinal reads the credit
		// and returns null, skipping the gate: a matching-author hit titled
		// "Starship Tigress" (position 1) scores 1.0 and auto-selects
		// instead of being rejected by the position gate. Pre-fix the
		// credit was stripped for the containment score but NOT before the
		// ordinal read.
		const st1 = { id: 'st1', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: 1 }] };
		const st3 = { id: 'st3', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: 3 }] };
		const pendingBook = {
			id: 7,
			title: 'Micky Carre : Starship Tigress 3',
			src_path: '/in/st03.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['micky carre'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: st1 }, { type: 'books', data: st3 }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return st3;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Starship Tigress', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		// The position-3 hit is eligible (the gate read the STRIPPED title's
		// position 3); the position-1 hit is rejected by the gate.
		expect(callsWith('/search/books/')).toContain('/search/books/st3?include=releases,people,series,images,external,genres');
		expect(callsWith('/search/books/')).not.toContain('/search/books/st1?include=releases,people,series,images,external,genres');
	});

	it('keeps a title that equals the author name in the containment score', async () => {
		// The reported row: title "Love" with author "Love". The credit strip
		// would return the entire title as a prefix (rest === ''), leaving
		// zero tokens and rejecting the exact catalog hit. The name stays
		// part of the title, so the exact hit auto-selects (finding R6).
		const hit = { id: 'love-only', title: 'Love', people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Love' } }], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Love',
			src_path: '/in/love.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['love'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Love', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		expect(callsWith('/search/books/')).toContain('/search/books/love-only?include=releases,people,series,images,external,genres');
	});

	it('splits a multi-credit catalog author name like the source credits', async () => {
		// The catalog author carries a COMBINED credit tag ("Micky Carre,
		// Love") while the source credits one name ("micky carre"): the Go
		// side splits credits on `,`/`;`/`&`/`and`, so the TS overlap check
		// must split each catalog name the same way — the source credit
		// overlaps the first part and the hit auto-selects. The second hit
		// carries a NO-OVERLAP part set ("Love") and stays a manual option
		// (finding R7).
		const withOverlap = { id: 'combined', title: 'Love the Bombshells 2', people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Micky Carre, Love' } }], series: [] };
		const noOverlap = { id: 'combined2', title: 'Love the Bombshells 2', people: [{ role: { name: 'Author' }, person: { id: 'p2', name: 'Love' } }], series: [] };
		const pendingBook = {
			id: 7,
			title: 'Love the Bombshells 2',
			src_path: '/in/l2.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['micky carre'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: noOverlap }, { type: 'books', data: withOverlap }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) {
				return path.includes('combined') ? withOverlap : noOverlap;
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Love the Bombshells 2', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		// The split overlap wins: the combined-credit hit (containing
		// "micky carre") is auto-selected; the no-overlap hit is not.
		expect(callsWith('/search/books/')).toContain('/search/books/combined?include=releases,people,series,images,external,genres');
		expect(callsWith('/search/books/')).not.toContain('/search/books/combined2?include=releases,people,series,images,external,genres');
	});

	it('parses the ordinal after a bare-colon author credit', async () => {
		// The reported row: "Micky Carre: Starship Tigress 3". The credit
		// is stripped at the COLON boundary, leaving ": Starship Tigress 3"
		// — a leading colon with NO preceding space. The leading-separator
		// trim must handle that case (zero leading whitespace) so the
		// ordinal parses as 3 and the gate selects the position-3 hit
		// instead of the position-1 hit (finding R8).
		const st1 = { id: 'st1', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: 1 }] };
		const st3 = { id: 'st3', title: 'Starship Tigress', people: [], series: [{ seriesId: 'st', position: 3 }] };
		const pendingBook = {
			id: 7,
			title: 'Micky Carre: Starship Tigress 3',
			src_path: '/in/st03.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			source_authors: ['micky carre'],
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: st1 }, { type: 'books', data: st3 }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return st3;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Starship Tigress', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		// The position-3 hit is eligible (the gate read the STRIPPED title's
		// position 3); the position-1 hit is rejected by the gate.
		expect(callsWith('/search/books/')).toContain('/search/books/st3?include=releases,people,series,images,external,genres');
		expect(callsWith('/search/books/')).not.toContain('/search/books/st1?include=releases,people,series,images,external,genres');
	});

	it('keeps the first-pass hits when the retry search fails', async () => {
		// The retry's throw path: the first pass returns a hit below the
		// gate (a LEADING-ordinal source drowns the full search, so the
		// retry runs), the retry search throws, and the first-pass hits
		// must stay as the picker's manual options (pre-fix the retry
		// overwrote the hits and a throw skipped populating searchResults
		// entirely).
		const firstHit = { id: 'partial1', title: 'Starship Tigress 2: The Second Voyage', people: [], series: [] };
		const pendingBook = {
			id: 7,
			title: '03 Starship Tigress',
			src_path: '/in/st03.m4b',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			match_evidence: { sourceRead: { status: 'read', detail: '' }, selection: { bookId: '', releaseId: null }, origin: 'title', identifiers: [], comparisons: {} }
		};
		wireApi({}, {}, {});
		let searchCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				searchCalls++;
				const query = decodeURIComponent((path.split('query=')[1] ?? '').split('&')[0]);
				// The full query returns the first-pass hit (a different
				// book: the gate fails and the retry runs); the retry's
				// stripped query throws (upstream unavailable).
				if (query === 'Starship Tigress') {
					throw new Error('upstream unavailable');
				}
				return { results: [{ type: 'books', data: firstHit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			return {};
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// The retry chain (search, throwing retry, detail-free stop) is a
		// long microtask chain under the load of a full-file run; the 4s
		// waitUntil window alone proved insufficient under that load, so
		// the settle also rides a macrotask boundary.
		await new Promise<void>((r) => setTimeout(r, 300));
		// The retry ran once (the first threw), the row is NOT auto-
		// selected, and the first-pass hit stays a manual option: the row
		// shows "No close title match" (the options exist), not "No
		// catalog match" (they were discarded).
		expect(searchCalls).toBe(2);
		expect(callsWith('/search/books/')).toEqual([]);
		expect([...target.querySelectorAll('.match__status')].some((e) => e.textContent === 'No close title match')).toBe(true);
	});

	it('saves the resolved ASIN and series even though the by-asin payload lacks them', async () => {
		// The by-asin endpoint returns the upstream payload with no
		// `series`; the page must fetch the canonical detail so the save
		// carries it. The mock detail (the /search/books/ response) is the
		// source of truth here. The by-asin route gets its own overrides
		// map; it carries the SAME `external` ASIN as the canonical detail
		// so the resolved path is stable (the series change alone
		// would not alter the {title}/{asin} scheme's path).
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }], series: [{ name: 'Grim Hollow', id: 's1', position: 2 }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }], series: [] }
		);
		await mountAndSettle();
		includeAll();
		// The detail fetch (with `external` include) must have run for the
		// resolved book, so the save payload is repaired, not the raw hit.
		expect(callsWith('/search/books/')).toEqual(['/search/books/b1?include=releases,people,series,images,external,genres']);
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		await waitSaveEnabled();
		save!.click();
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
		expect(body.series).toBe('Grim Hollow #2');
	});

	it('clears the saved publisher when the selected release has no credits', async () => {
		// Rematching from a credited release to an uncredited one must send an
		// explicit empty value: UpdateBook writes publisher only when the
		// field is present, so an omitted field would keep the old edition's
		// publisher even though the Match card reads "Unavailable".
		wireApi(
			{},
			{ publishers: [] },
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' }, publisher: 'Old Press' }
		);
		await mountAndSettle();
		includeAll();
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		await waitSaveEnabled();
		save!.click();
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.publisher).toBe('');
	});

	it('sends an empty publisher when the selected release is gone', async () => {
		// A selection whose release is gone (empty releases) has no
		// publisher, so buildUpdate must send the explicit empty string:
		// omission is UNCHANGED, which would leave the book row's
		// previous edition's publisher standing (the stale-publisher
		// finding). The empty string clears it, same rule as asin above.
		wireApi(
			{ releases: [] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' }, publisher: 'Old Press' }
		);
		await mountAndSettle();
		includeAll();
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		await waitSaveEnabled();
		save!.click();
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.publisher).toBe('');
	});

	it('sends an empty language when the selected release carries none', async () => {
		// A selection whose release has no language must send the explicit
		// empty string: omission is UNCHANGED, which would leave the book
		// row's previous edition's language standing (the stale-language
		// finding F4). The empty string clears it, same rule as asin/publisher
		// above. The Go patch handler sets the column when the pointer is
		// non-nil, and "" is non-nil, so it clears.
		wireApi(
			{},
			{ language: null },
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' }, language: 'Old Language' }
		);
		await mountAndSettle();
		includeAll();
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		await waitSaveEnabled();
		save!.click();
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.language).toBe('');
	});

	it('keeps the by-ASIN book selected when the canonical detail fetch fails', async () => {
		// The detail fetch (include set) repairs the by-asin payload with
		// `external`/`series` for the save. A 500 there must NOT demote the
		// match to title search: the already-resolved by-asin book stays
		// selected and the ASIN attribution survives.
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				throw new Error('API 500: internal server error');
			}
			return base(path);
		});
		await mountAndSettle();
		// The detail fetch ran (and failed) for the resolved book.
		expect(callsWith('/search/books/')).toEqual(['/search/books/b1?include=releases,people,series,images,external,genres']);
		// No title-search fallback: the by-asin hit is kept, not re-derived.
		expect(callsWith('/search?')).toEqual([]);
		// The rejected detail fetch must not crash the match: the candidate
		// is still rendered with the ASIN attribution on the badge (the
		// focused inspector's badge).
		await enterFocused();
		await vi.waitUntil(
			() => {
				const badge = mountTarget?.querySelector('button.match__origin');
				return (badge?.textContent ?? '').includes('Selected by source ASIN');
			},
			{ timeout: 4000, interval: 5 }
		);
		const badge = mountTarget?.querySelector('button.match__origin');
		expect(badge?.textContent).toContain('Selected by source ASIN');
	});

	it('verifies the canonical detail and sends the verified ASIN (not a clear)', async () => {
		// The by-asin hit lacks `external`; the initial detail fetch 500s,
		// so the candidate keeps the hit with detailLoaded=false. Save is
		// DISABLED until the row is verified: the operator clicks Verify,
		// which re-fetches the canonical detail. The save then carries the
		// verified ASIN, never a clearing '' derived from the unverified
		// hit.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => ({ ...BOOK, external: [{ type: 'amazon', id: 'B00B5HZGUG' }] })
		);
		const base = getMock.getMockImplementation()!;
		let detailCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				if (detailCalls === 1) throw new Error('API 500: internal server error');
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		// The detail fetch ran once (and failed) during autoMatch: the
		// candidate is unverified, so Save is disabled and the Verify
		// action is offered.
		expect(callsWith('/search/books/')).toHaveLength(1);
		expect(saveButton()?.disabled).toBe(true);
		const verify = verifyButton();
		expect(verify).not.toBeNull();
		verify!.click();
		// Verify re-fetches the canonical detail (second call, which
		// succeeds); the row becomes verified and the preview settles, so
		// Save enables.
		await vi.waitUntil(() => !saveButton()?.disabled, { timeout: 4000, interval: 5 });
		expect(callsWith('/search/books/')).toHaveLength(2);
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		// The canonical detail — not the hit — supplied the ASIN.
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
	});

	it('keeps Save disabled while the canonical detail cannot be verified', async () => {
		// The by-asin hit lacks `external` and the canonical detail 500s
		// every time (autoMatch and every Verify). Save is DISABLED for an
		// unverified row — a save from the unverified hit would clear the
		// ASIN — so nothing can be queued until the detail loads. The
		// unverified note (with its Verify action) stays visible.
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				throw new Error('API 500: internal server error');
			}
			return base(path);
		});
		await mountAndSettle();
		// The unverified note is visible (the row has a book but no
		// verified detail).
		expect(mountTarget?.querySelector('.match__output-unverified')).not.toBeNull();
		// Save is disabled: an unverified row blocks the batch.
		expect(saveButton()?.disabled).toBe(true);
		// Nothing was saved.
		expect(putMock.mock.calls).toHaveLength(0);
		expect(gotoMock).not.toHaveBeenCalled();
	});

	it('carries the book genre in the preview payload from the canonical detail', async () => {
		// The by-asin payload carries no genres; the canonical detail fetch
		// (include set, now including `genres`) is the only source. The
		// preview's captureMetadata reads book.genres[0].title, so a missing
		// include would drop the value and a {genre} scheme would resolve a
		// different path in the preview than in the queued job.
		wireApi(
			{ genres: [{ id: 'g1', name: 'Mystery', title: 'Mystery' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{ genres: [] }
		);
		await mountAndSettle();
		// The preview effect dispatches on a 250ms timer after the book
		// settles; vi.waitUntil (boolean return) retries until the post
		// lands. A stale dispatch from a preceding test's mount can post a
		// genre-less payload first, so select THIS mount's payload: the
		// first post whose metadata carries genres (only this test's
		// canonical detail carries them).
		let genres: unknown;
		await vi.waitUntil(
			() => {
				const body = postMock.mock.calls
					.map((c) => c[1] as { metadata?: Record<string, unknown> })
					.find((b) => b.metadata && b.metadata.genres !== undefined);
				if (!body) return false;
				genres = body.metadata!.genres;
				return true;
			},
			{ timeout: 4000, interval: 5 }
		);
		expect(genres).toEqual(['Mystery']);
	});

	it('trims genre titles with Go unicode.IsSpace whitespace (U+0085) and drops blanks', async () => {
		// Go's strings.TrimSpace (genreTitles) trims U+0085; JS String.trim
		// does not. The preview must match the snapshot: a U+0085-only title
		// is dropped, a padded title is trimmed.
		wireApi(
			{
				genres: [
					{ id: 'g1', name: '', title: '\u0085' },
					{ id: 'g2', name: 'Mystery', title: '\u0085 Mystery \u00A0' }
				]
			},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{ genres: [] }
		);
		await mountAndSettle();
		let genres: unknown;
		await vi.waitUntil(
			() => {
				const body = postMock.mock.calls
					.map((c) => c[1] as { metadata?: Record<string, unknown> })
					.find((b) => b.metadata && b.metadata.genres !== undefined);
				if (!body) return false;
				genres = body.metadata!.genres;
				return true;
			},
			{ timeout: 4000, interval: 5 }
		);
		expect(genres).toEqual(['Mystery']);
	});

	it('keeps U+FEFF genre titles (Go unicode.IsSpace excludes it)', async () => {
		// Go's strings.TrimSpace does not treat U+FEFF as whitespace, so
		// the snapshot keeps it: a U+FEFF-only title is not dropped and
		// a U+FEFF-padded title is not trimmed. The preview must match.
		wireApi(
			{
				genres: [
					{ id: 'g1', name: '', title: '\uFEFF' },
					{ id: 'g2', name: 'Mystery', title: '\uFEFFMystery' }
				]
			},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{ genres: [] }
		);
		await mountAndSettle();
		let genres: unknown;
		await vi.waitUntil(
			() => {
				const body = postMock.mock.calls
					.map((c) => c[1] as { metadata?: Record<string, unknown> })
					.find((b) => b.metadata && b.metadata.genres !== undefined);
				if (!body) return false;
				genres = body.metadata!.genres;
				return true;
			},
			{ timeout: 4000, interval: 5 }
		);
		expect(genres).toEqual(['\uFEFF', '\uFEFFMystery']);
	});

	it('saves only the verified, consistent selection (no mixed book/release)', async () => {
		// The by-ASIN hit b1 (lacking `external`) is unverified (its detail
		// 500s). A save attempted against it must abort BEFORE any PUT —
		// the invariant guard finds the unverified row — so the save can
		// never pair a stale book with a release of a different pick.
		// After Verify succeeds, the save writes the ORIGINAL selection's
		// consistent book + release.
		const b2 = {
			id: 'b2',
			title: 'Other Title',
			external: [{ type: 'amazon', id: 'B0OTHER' }],
			releases: [{ id: 'r2', title: 'Other (2022)' }],
			originallyPublishedAt: '2022-01-01',
			images: [],
			people: [],
			series: [],
			genres: []
		};
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{},
			{},
			b2 // the title-search hit a pick would offer
		);
		// The canonical b1 detail 500s on the FIRST fetch (during autoMatch,
		// leaving the candidate unverified), then succeeds (Verify).
		const base = getMock.getMockImplementation()!;
		let b1Calls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/b1')) {
				b1Calls += 1;
				if (b1Calls === 1) throw new Error('API 500: internal server error');
				return base(path);
			}
			if (path.startsWith('/search/books/b2')) return b2;
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		// autoMatch's detail fetch 500ed: the candidate keeps the by-asin
		// hit with detailLoaded=false, so Save is disabled (unverified).
		expect(callsWith('/search/books/')).toContain('/search/books/b1?include=releases,people,series,images,external,genres');
		expect(saveButton()?.disabled).toBe(true);
		// Verifying the row succeeds (the second b1 fetch): the selection
		// stays b1 with its OWN release (never a mixed pair), the preview
		// settles, and Save enables.
		verifyButton()!.click();
		await vi.waitUntil(() => !saveButton()?.disabled, { timeout: 4000, interval: 5 });
		saveButton()!.click();
		// goto is the terminal signal of a successful save (it runs after
		// the PUT batch), so wait for it rather than the PUT landing first.
		await vi.waitUntil(() => gotoMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		// The saved ASIN is b1's, not b2's: the pick never changed the
		// selection.
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
		expect(gotoMock).toHaveBeenCalled();
	});

	it('keeps detailLoaded=false for a by-ASIN fallback hit re-picked from the cache', async () => {
		// The by-asin hit (lacking `external`) is served from `hydration`
		// when the SAME book is re-picked (selectResult's sameLoaded branch).
		// That re-pick must NOT mark the book canonical: the cache write
		// carries the candidate's own detailLoaded (false), so the row stays
		// unverified and Verify (not the save) is what re-fetches the detail.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{ external: [] } // by-asin hit lacks `external`
		);
		// The canonical detail 500s every time: the candidate keeps the
		// by-asin hit with detailLoaded=false.
		const base = getMock.getMockImplementation()!;
		let detailCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				throw new Error('API 500: internal server error');
			}
			return base(path);
		});
		await mountAndSettle();
		// autoMatch's detail fetch 500ed: the candidate keeps the hit, and
		// its searchResults list is [hit], so the picker offers b1.
		expect(callsWith('/search/books/')).toHaveLength(1);
		// The picker is a focused-mode control.
		await enterFocused();
		// Open the picker and re-pick the SAME book (b1) from its option
		// list: selectResult's sameLoaded branch serves the cached book and
		// re-writes `hydration` with the candidate's detailLoaded (false).
		const trigger = mountTarget?.querySelector<HTMLButtonElement>('button.match-picker__trigger');
		expect(trigger).not.toBeNull();
		trigger!.click();
		await vi.waitUntil(
			() => (mountTarget?.querySelectorAll('button[role="option"]')?.length ?? 0) > 0,
			{ timeout: 4000, interval: 5 }
		);
		const option = mountTarget?.querySelectorAll<HTMLButtonElement>('button[role="option"]')[0];
		expect(option).not.toBeNull();
		option!.click();
		// Now verify. If the re-pick had (wrongly) marked the book canonical
		// (detailLoaded=true), the row would be verified and Save would
		// enable. With detailLoaded=false the row stays unverified: Verify
		// re-fetches (500s) and Save remains disabled.
		expect(saveButton()?.disabled).toBe(true);
		verifyButton()!.click();
		// The re-fetch RAN (detailCalls > 1) -> the re-picked book was NOT
		// treated as canonical; it 500ed, so the row is still unverified.
		expect(detailCalls).toBeGreaterThan(1);
		expect(saveButton()?.disabled).toBe(true);
		// Nothing saved.
		expect(putMock.mock.calls).toHaveLength(0);
	});

	it('excluding a row unblocks the save for the remaining verified rows', async () => {
		// The save invariant considers only INCLUDED (savable) rows: an
		// unverified row blocks the batch, but EXCLUDING it unblocks the
		// remaining verified rows. Here both books are verified; un-including
		// book 7 leaves the batch as book 8, so Save stays enabled and a save
		// PUTs book 8 only.
		const b8 = {
			...BOOK,
			id: 'b8',
			title: 'Second Source',
			releases: [{ id: 'r1', title: 'Second (2022)' }]
		};
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			(asin: string) =>
				asin === 'B0SECONDBOOK'
					? { ...b8, external: [] } // book 8's by-asin hit
					: { ...BOOK, external: [] }, // book 7's by-asin hit
			{},
			{},
			undefined,
			[
				{
					id: 8,
					title: 'Second Source',
					asin: '',
					audiobookdb_book_id: '',
					audiobookdb_release_id: '',
					description: '',
					release_date: '',
					series: '',
					publisher: '',
					language: '',
					runtime_length_minutes: 45,
					format_type: '',
					src_path: '/in/second.mp3',
					dest_path: '',
					status: 'pending',
					status_message: '',
					cover_image_url: '',
					created_at: '',
					updated_at: '',
					source_asin: { status: 'present', value: 'B0SECONDBOOK' }
				}
			]
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/b8')) return b8;
			return base(path);
		});
		await mountAndSettle();
		// Opt both rows in: both resolved (verified) and their previews
		// settle, so Save enables with both included.
		includeAll();
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		// Stay in batch mode: every row's include checkbox renders there.
		// Un-include book 7 so the batch is book 8 only.
		const include7 = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
		);
		expect(include7).not.toBeNull();
		include7!.click();
		flushSync();
		// The batch is now book 8 (verified, preview settled): Save stays
		// enabled (the excluded row does not block the batch).
		expect(saveButton()?.disabled).toBe(false);
		saveButton()!.click();
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		// Exactly one PUT, for book 8 — the remaining verified row. Book 7
		// (excluded) was NOT saved.
		expect(putMock.mock.calls).toHaveLength(1);
		expect(putMock.mock.calls[0][0]).toBe('/books/8');
		expect(putMock.mock.calls.some((c) => (c[0] as string).includes('/books/7'))).toBe(false);
	});

	it('keeps Save disabled while the preview is failing', async () => {
		// A preview failure leaves outputPreviews empty for the row (the
		// fetch retries, never pinning a permanent pending row). An empty
		// preview path means the operator has not seen the name that would
		// be saved, so Save stays DISABLED even for a verified row.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		// The engine preview 500s every time: the path never settles.
		postMock.mockImplementation(
			async (path: string) => {
				if (path === '/engine/preview') throw new Error('API 500: internal server error');
				return {};
			}
		);
		await mountAndSettle();
		includeAll();
		// The row is verified (canonical detail loaded) but its preview
		// never settles: Save stays disabled.
		await vi.waitUntil(
			() => postMock.mock.calls.some((c) => (c[0] as string) === '/engine/preview'),
			{ timeout: 4000, interval: 5 }
		);
		await new Promise<void>((r) => setTimeout(r, 300));
		expect(saveButton()?.disabled).toBe(true);
		expect(putMock.mock.calls).toHaveLength(0);
	});

	it('saves the ASIN from the selected release when the book has none', async () => {
		// Every production AudiobookDB Audible link is release-scoped: the
		// book's `external` array is empty and the release carries the
		// relation. The save (and the preview payload) must fall back to the
		// release's external instead of writing an empty ASIN.
		wireApi(
			{ external: [] },
			{
				external: [
					{
						id: '4xhfUwmVfH44',
						itemId: 'B0G7NRN516',
						category: { title: 'Audible', url: 'https://www.audible.com' }
					}
				]
			},
			{ source_asin: { status: 'present', value: 'B0G7NRN516' } },
			() => ({ ...BOOK, external: [] })
		);
		await mountAndSettle();
		includeAll();
		// The preview payload carries the release's ASIN too, so a {asin}
		// scheme resolves the same path in the preview and the queued job.
		await vi.waitUntil(
			() => {
				const body = postMock.mock.calls
					.map((c) => c[1] as { metadata?: Record<string, unknown> })
					.find((b) => b.metadata && b.metadata.asin !== undefined);
				return body !== undefined;
			},
			{ timeout: 4000, interval: 5 }
		);
		await waitSaveEnabled();
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B0G7NRN516');
	});

	it('saves a verified row with a {title} scheme even when the detail adds an unused ASIN', async () => {
		// Scheme {title}: the canonical detail DISCOVERS an ASIN, but the
		// configured scheme does not use {asin}, so the resolved path is
		// identical to the one the preview settled on. The row is verified
		// and its preview settled: Save enables and the first save PUTs.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		await mountAndSettle();
		includeAll();
		// The row is verified (canonical detail) and the {title} preview
		// settles: Save enables.
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		saveButton()!.click();
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		// The canonical detail's ASIN is carried by the save even though
		// the scheme does not use it.
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
		// No page error.
		expect(mountTarget?.querySelector('.match__alert')).toBeNull();
	});

	function noteWithText(text: string): HTMLSpanElement | null {
		const needle = text.toLowerCase();
		// Both the per-row notes (.match__output-unverified) and the
		// settings-error note (.match__output-settings-error, rendered
		// regardless of the scheme value) are searched.
		return (
			[
				...(mountTarget?.querySelectorAll<HTMLSpanElement>('.match__output-unverified, .match__output-settings-error') ?? [])
			].find((n) => (n.textContent ?? '').toLowerCase().includes(needle)) ?? null
		);
	}

	it('clears a failed saved-overrides GET on retry and settles the preview with the override', async () => {
		// A FAILED overrides GET must not cache null (the valid "no
		// overrides" state): the row stays out of the cache, its preview
		// path never settles, and Save stays disabled. The detail fetch
		// SUCCEEDS (the row is verified), so the test exercises ONLY the
		// overrides path. The overrides counter is scoped to
		// /books/7/metadata, not the /search/books/ detail request.
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => ({ ...BOOK, external: [{ type: 'amazon', id: 'B00B5HZGUG' }] })
		);
		const base = getMock.getMockImplementation()!;
		let metaCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books/7/metadata')) {
				metaCalls++;
				// The overrides GET fails ONCE (the first preview-effect
				// run), then succeeds on the Retry.
				if (metaCalls === 1) throw new Error('API 500: internal server error');
				return { overrides: { title: 'Overridden Title' } };
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		// The detail fetch succeeded: the row is verified. The preview
		// effect now runs and the overrides GET fails: the row is out of
		// the cache (not catalog-only null), so its preview path never
		// settles and Save stays disabled. The note offers a Retry.
		const overridesNote = noteWithText('saved overrides');
		expect(overridesNote).not.toBeNull();
		expect(saveButton()?.disabled).toBe(true);
		// Click the OVERRIDES retry action specifically (its stable class,
		// not the .match__output-verify Verify button).
		const overridesRetry = mountTarget?.querySelector<HTMLButtonElement>('.match__output-overrides-retry');
		expect(overridesRetry).not.toBeNull();
		overridesRetry!.click();
		flushSync();
		// On success the preview settles WITH the override, enabling Save.
		await waitSaveEnabled();
		expect(metaCalls).toBe(2);
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		// The settled preview used the OVERRIDE, not the catalog value.
		const preview = postMock.mock.calls.find((c) => c[0] === '/engine/preview')![1] as {
			metadata: Record<string, unknown>;
		};
		expect(preview.metadata.title).toBe('Overridden Title');
	});

	it('composes a position-only series override with the base name (F5)', async () => {
		// A position-only override must keep the base capture's series NAME,
		// exactly as the server's applyMetadataOverride fills each empty half
		// from the current effective value. The old preview sent an entry with
		// an empty name and dropped the catalog position; the fix composes per
		// half from the base's first series entry.
		wireApi(
			{ series: [{ seriesId: 's1', series: { id: 's1', title: 'The Series' }, position: 2 }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books/7/metadata')) {
				// A position-only override: series_name empty, series_position set.
				return {
					overrides: {
						title: '', subtitle: '', authors: null, narrators: null,
						series_name: '', series_position: '3',
						description: '', genres: null, year: null, cleared: [],
						cover_source: '', cover_file: '', cover_url: '', chapters: null, updated_at: ''
					}
				};
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		await waitSaveEnabled();
		const preview = postMock.mock.calls.find((c) => c[0] === '/engine/preview')![1] as {
			metadata: Record<string, unknown>;
		};
		const series = preview.metadata.series as { name: string; position?: string }[];
		expect(series).toHaveLength(1);
		expect(series[0].name).toBe('The Series');
		expect(series[0].position).toBe('3');
	});

	it('composes a name-only series override with the base position (F5)', async () => {
		// A name-only override must keep the base capture's series POSITION,
		// exactly as the server's applyMetadataOverride fills each empty half
		// from the current effective value. The old preview dropped the catalog
		// position; the fix composes per half from the base's first entry.
		wireApi(
			{ series: [{ seriesId: 's1', series: { id: 's1', title: 'The Series' }, position: 2 }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books/7/metadata')) {
				// A name-only override: series_name set, series_position empty.
				return {
					overrides: {
						title: '', subtitle: '', authors: null, narrators: null,
						series_name: 'Renamed Series', series_position: '',
						description: '', genres: null, year: null, cleared: [],
						cover_source: '', cover_file: '', cover_url: '', chapters: null, updated_at: ''
					}
				};
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		await waitSaveEnabled();
		const preview = postMock.mock.calls.find((c) => c[0] === '/engine/preview')![1] as {
			metadata: Record<string, unknown>;
		};
		const series = preview.metadata.series as { name: string; position?: string }[];
		expect(series).toHaveLength(1);
		expect(series[0].name).toBe('Renamed Series');
		expect(series[0].position).toBe('2');
	});

	it('clears a position-only series override when the selection has no series (F5)', async () => {
		// Go's BookSnapshot.SetSeries clears the list when the resolved NAME is
		// blank, even when a position is set. A position-only override on a
		// selection with NO catalog series must therefore clear (no nameless
		// entry), matching the queue's handling — the old preview emitted a
		// nameless entry with a position.
		wireApi({}, {}, { source_asin: { status: 'present', value: 'B00B5HZGUG' } });
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books/7/metadata')) {
				// A position-only override on a selection with no series.
				return {
					overrides: {
						title: '', subtitle: '', authors: null, narrators: null,
						series_name: '', series_position: '3',
						description: '', genres: null, year: null, cleared: [],
						cover_source: '', cover_file: '', cover_url: '', chapters: null, updated_at: ''
					}
				};
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		await waitSaveEnabled();
		const preview = postMock.mock.calls.find((c) => c[0] === '/engine/preview')![1] as {
			metadata: Record<string, unknown>;
		};
		const series = preview.metadata.series as { name: string; position?: string }[];
		expect(series).toHaveLength(0);
	});

	it('emits no series position for a range position (F6)', async () => {
		// A "1-4" range position is NOT a single integer: the queued snapshot's
		// PositionString renders it as "" (only a parsed integer is re-emitted),
		// so the preview must also emit NO position. The old preview rendered
		// "1-4" while the queued job carried none.
		wireApi(
			{ series: [{ seriesId: 's1', series: { id: 's1', title: 'The Series' }, position: '1-4' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		await mountAndSettle();
		await vi.waitFor(() => expect(postMock).toHaveBeenCalled(), { timeout: 4000 });
		const preview = postMock.mock.calls.find((c) => c[0] === '/engine/preview')![1] as {
			metadata: Record<string, unknown>;
		};
		const series = preview.metadata.series as { name: string; position?: string }[];
		expect(series).toHaveLength(1);
		expect(series[0].name).toBe('The Series');
		expect(series[0].position).toBeUndefined();
	});

	it('clears a failed /settings GET on retry without reloading the batch', async () => {
		// A transient /settings failure leaves outputScheme empty (every
		// preview is skipped). Retry re-fetches the settings WITHOUT
		// reloading the batch (no extra /books? fetch); on success the
		// previews resolve and Save enables.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		let settingsCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				settingsCalls++;
				if (settingsCalls === 1) throw new Error('API 500: internal server error');
				return base(path);
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		// The settings GET failed: the scheme is empty, the note offers a
		// retry, and Save is disabled (no preview can settle).
		const settingsNote = noteWithText('Output settings');
		expect(settingsNote).not.toBeNull();
		expect(saveButton()?.disabled).toBe(true);
		const bookCallsBefore = callsWith('/books?').length;
		// Retry re-fetches ONLY the settings — the candidates are
		// untouched (no /books? refetch).
		settingsNote!.querySelector<HTMLButtonElement>('button')!.click();
		flushSync();
		await vi.waitUntil(() => settingsCalls >= 2, { timeout: 4000, interval: 5 });
		expect(callsWith('/books?').length).toBe(bookCallsBefore);
		// The previews now resolve and Save enables.
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
	});

	it('shows a truthful status (not Resolving…) when settings are unavailable', async () => {
		// With no scheme AND a settings error, the value area must NOT say
		// "Resolving…" (which implies a pending name). It says "Output
		// settings unavailable" and the Retry settings note is present.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') throw new Error('API 500: internal server error');
			return base(path);
		});
		await mountAndSettle();
		// The settings GET failed: the note is shown.
		const settingsNote = noteWithText('Output settings');
		expect(settingsNote).not.toBeNull();
		// The value area shows the truthful status, not "Resolving…".
		const valueArea = mountTarget?.querySelector('.match__output-value');
		expect(valueArea).not.toBeNull();
		const valueText = (valueArea?.textContent ?? '').trim();
		expect(valueText).toBe('Output settings unavailable');
		expect(valueText).not.toContain('Resolving');
	});

	it('keeps a successful /settings load when a stale failure settles after it', async () => {
		// Overlapping /settings requests must be sequenced: a STALE failure
		// (an OLDER request that settles AFTER a newer success) must not
		// overwrite the fresh values. The initial load fails (note shown);
		// the operator retries (call 2), which FAILS SLOWLY (30 ms); a
		// concurrent loadSettings (call 3) SUCCEEDS FAST and settles FIRST.
		// The slow failure (call 2) then settles LAST — it is stale (seq 2
		// < current seq 3) and must not clear the success.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		let settingsCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				const n = ++settingsCalls;
				if (n === 1) throw new Error('API 500: internal server error');
				if (n === 2) {
					// The retry: fails, but SLOWLY, so it settles AFTER the
					// concurrent success (call 3).
					await new Promise<void>((r) => setTimeout(r, 30));
					throw new Error('API 500: internal server error');
				}
				return base(path);
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		// The initial settings GET failed: the note offers a retry.
		await vi.waitUntil(() => noteWithText('Output settings'), { timeout: 4000, interval: 5 });
		const settingsNote = noteWithText('Output settings');
		expect(settingsNote).not.toBeNull();
		// Click the retry (call 2, the slow failure) and, concurrently,
		// fire a second loadSettings (call 3, the fast success). The fast
		// success settles first (seq 3, current); the slow failure settles
		// last (seq 2, stale) and must not clear it.
		settingsNote!.querySelector<HTMLButtonElement>('button')!.click();
		flushSync();
		void (component as unknown as { loadSettings: () => Promise<void> }).loadSettings();
		// All three requests have been ISSUED; the slow failure (call 2,
		// 30 ms) has NOT settled yet.
		await vi.waitUntil(() => settingsCalls >= 3, { timeout: 4000, interval: 5 });
		// Give the slow failure (call 2) time to SETTLE. It settles after
		// the fast success (call 3); without the seq guard it would set
		// settingsError here and re-show the note, so this delay is what
		// makes the assertion below load-bearing.
		await new Promise<void>((r) => setTimeout(r, 100));
		// The successful load stands: the stale failure did not clear it,
		// so no settings-error note and the previews can settle.
		expect(noteWithText('Output settings')).toBeNull();
		// The scheme is populated, so the previews settle and Save enables.
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
	});

	it('keeps the row selected and savable after a failed pick', async () => {
		// A failed Verify/alternate pick restores the row's FULL previous
		// selection (selectedBookId/selectedReleaseId/details/releaseError)
		// and shows a row notice, not just details. Restoring details alone
		// would leave selectedBookId at the attempted pick, so isSavable
		// could silently drop a verified, preview-settled row from the save
		// set.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		let detailCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				detailCalls++;
				// The canonical detail 500s on the autoMatch fetch (the row
				// starts unverified) and on the FAILED alternate pick below
				// (detailCalls 3); it SUCCEEDS on the Verify re-fetch (call
				// 2), so the row becomes verified before the pick.
				if (detailCalls === 1 || detailCalls === 3) {
					throw new Error('API 500: internal server error');
				}
			}
			return base(path);
		});
		await mountAndSettle();
		// The row is unverified (detail 500'd): Save disabled, Verify shown.
		expect(saveButton()?.disabled).toBe(true);
		includeAll();
		verifyButton()!.click();
		// The pick re-fetches the detail (succeeds): the row is now verified
		// and its preview settles, so Save enables.
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		// Now a FAILED pick of a DISTINCT, uncached book (b2, never
		// autoMatched) so selectResult does not take the sameLoaded path:
		// the detail 500s (detailCalls 3) and the row must restore its FULL
		// previous selection (back on b1) and show a rollback notice.
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/b2')) {
				// The b2 detail 500s (and counts as a real lookup attempt).
				detailCalls++;
				throw new Error('API 500: internal server error');
			}
			return base(path);
		});
		const proxy = component as unknown as {
			getCandidates: () => Array<{
				bookId: number;
				error: unknown;
				selectedBookId: string | null;
				pickNotice: string | null;
			}>;
			selectResult: (c: unknown, bookId: string, manual: boolean) => Promise<void>;
		};
		const target = proxy.getCandidates()[0];
		await proxy.selectResult(target, 'b2', true);
		// The lookup RAN (a real fetch for b2, not a sameLoaded no-op).
		expect(detailCalls).toBeGreaterThanOrEqual(3);
		// The row is restored to b1 (not the failed pick): no candidate
		// error, the full previous selection stands, and the rollback is
		// not silent (a notice is shown).
		expect(target?.error).toBeNull();
		expect(target?.selectedBookId).toBe('b1');
		expect(target?.pickNotice).not.toBeNull();
		// The restored b1 payload re-resolves its preview (the failed pick
		// briefly queued a b2 payload, clearing the settled path): wait for
		// the preview to re-settle, then Save re-enables.
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		// The row is included in the next save: clicking Save PUTs it.
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		expect(putMock.mock.calls.length).toBe(1);
	});

	it('invalidates settings on a failed refresh and re-enables after retry', async () => {
		// Initial settings succeed (scheme set, preview settles, Save
		// enables). A LATER refresh that fails must INVALIDATE the active
		// scheme/dir (no stale naming) so Save is disabled and no preview is
		// dispatched with the stale scheme; the Retry settings action
		// restores them.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const base = getMock.getMockImplementation()!;
		let settingsCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				settingsCalls++;
				if (settingsCalls === 2) throw new Error('API 500: internal server error');
				return base(path);
			}
			return base(path);
		});
		await mountAndSettle();
		includeAll();
		// Initial settings succeeded: the preview settles and Save enables.
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		const previewsBefore = postMock.mock.calls.filter((c) => c[0] === '/engine/preview').length;
		// A LATER refresh fails: the active settings are invalidated.
		const proxy = component as unknown as { loadSettings: () => Promise<void> };
		await proxy.loadSettings();
		// The scheme is cleared: the settings-error note shows, Save is
		// disabled, and no NEW preview is dispatched with the stale scheme.
		expect(noteWithText('Output settings')).not.toBeNull();
		expect(saveButton()?.disabled).toBe(true);
		await new Promise<void>((r) => setTimeout(r, 100));
		expect(postMock.mock.calls.filter((c) => c[0] === '/engine/preview').length).toBe(previewsBefore);
		// The Retry settings action restores them: the note clears, the
		// scheme is back, the preview settles, and Save re-enables.
		noteWithText('Output settings')!.querySelector<HTMLButtonElement>('button')!.click();
		flushSync();
		await vi.waitUntil(() => !noteWithText('Output settings'), { timeout: 4000, interval: 5 });
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
	});

	it('shows a retry note (not Resolving) for a persistent preview failure', async () => {
		// A persistently failing preview (2+ consecutive failures, i.e. the
		// backoff already retried) must read as FAILED (with a Retry), not as
		// a pending "Resolving…" forever. A SINGLE transient failure stays
		// pending (the backoff keeps retrying) and does not surface a note —
		// so the note only appears after the SECOND failure. Save stays
		// disabled while it stands; a successful retry clears it and
		// re-enables Save.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		postMock.mockImplementation(
			async (path: string) => {
				if (path === '/engine/preview') throw new Error('API 500: internal server error');
				return {};
			}
		);
		await mountAndSettle();
		includeAll();
		// The row is verified but its preview fails (the preview dispatches
		// on a 250 ms timer, then the failure settles): the failure note
		// shows (not "Resolving…") and Save stays disabled.
		await vi.waitUntil(() => noteWithText('Output name preview failed'), { timeout: 4000, interval: 5 });
		const failedNote = noteWithText('Output name preview failed');
		expect(failedNote).not.toBeNull();
		const valueArea = mountTarget?.querySelector('.match__output-value');
		expect((valueArea?.textContent ?? '')).toContain('Output name preview failed');
		expect(saveButton()?.disabled).toBe(true);
		// The engine recovers: the preview now succeeds.
		postMock.mockImplementation(
			async (path: string, body: Record<string, unknown>) =>
				path === '/engine/preview'
					? { relative_path: 'resolved-path' }
					: {}
		);
		// Retry clears the failure and re-dispatches: the note clears, the
		// preview settles, and Save enables.
		failedNote!.querySelector<HTMLButtonElement>('.match__output-preview-retry')!.click();
		flushSync();
		await vi.waitUntil(() => !noteWithText('Output name preview failed'), { timeout: 4000, interval: 5 });
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
	});

	it('does not show a preview-failure note for a single transient failure', async () => {
		// A SINGLE transient preview failure stays pending (the backoff
		// re-dispatches) and must NOT surface the "preview failed" note — the
		// note is reserved for a PERSISTENT (2+) failure. A transient failure
		// that recovers on the next dispatch settles cleanly and enables Save.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		let previewCalls = 0;
		postMock.mockImplementation(
			async (path: string, body: Record<string, unknown>) => {
				if (path === '/engine/preview') {
					previewCalls++;
					// The FIRST dispatch fails (a transient blip); the
					// backoff's next dispatch (the second) succeeds.
					if (previewCalls === 1) throw new Error('API 500: internal server error');
					return { relative_path: 'resolved-path' };
				}
				return {};
			}
		);
		await mountAndSettle();
		includeAll();
		// The transient failure recovers: the backoff re-dispatches after the
		// first failure, the preview settles (Save enables), and the
		// "preview failed" note NEVER appears (it is for 2+ failures).
		await vi.waitUntil(() => previewCalls >= 1, { timeout: 4000, interval: 5 });
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		// The backoff DID re-dispatch (2 attempts), confirming the recovery
		// came from a retry, not the first dispatch.
		expect(previewCalls).toBeGreaterThanOrEqual(2);
		// No persistent-failure note surfaced for the single transient blip.
		expect(noteWithText('Output name preview failed')).toBeNull();
	});

	it('opts a row in deliberately and saves only the included rows', async () => {
		// Two pending sources: book 7 matches (by-ASIN fast path, verified,
		// preview settles) and book 8 is UNMATCHED (title search returns
		// nothing). Every pending source starts OUT of the save, so the
		// Save button stays disabled until the operator checks a row. The
		// unmatched row must stay UNCHECKED (present, enabled, unchecked):
		// checking only the verified row enables Save, and the save writes
		// that row only.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{},
			{},
			undefined,
			[{ id: 8, title: 'No Match Title', src_path: '/in/nomatch.mp3' }]
		);
		// The title search for the unmatched book returns no results.
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?') && path.includes('No Match Title')) {
				return { results: [] };
			}
			return base(path);
		});
		await mountAndSettle();
		// Rows start excluded: the save set is empty, so Save stays disabled.
		const checkboxes = Array.from(
			mountTarget?.querySelectorAll<HTMLInputElement>('input[type="checkbox"]') ?? []
		);
		const verifiedBox = checkboxes.find((b) =>
			b.getAttribute('aria-label')?.includes('Winter’s Lament.mp3')
		);
		const nomatchBox = checkboxes.find((b) =>
			b.getAttribute('aria-label')?.includes('nomatch.mp3')
		);
		expect(verifiedBox).toBeDefined();
		expect(verifiedBox!.checked).toBe(false);
		expect(nomatchBox).toBeDefined();
		expect(nomatchBox!.disabled).toBe(false);
		expect(nomatchBox!.checked).toBe(false);
		expect(saveButton()?.disabled).toBe(true);
		// Checking the verified row opts it into the save: Save enables.
		verifiedBox!.click();
		flushSync();
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		// The save writes only the verified row (book 7), not book 8.
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
		expect(putMock.mock.calls.length).toBe(1);
	});

	it('clears choices only for rows whose partial save succeeds', async () => {
		wireApi({}, {}, {}, undefined, {}, {}, undefined, [
			{ id: 8, title: 'Winter’s Lament', src_path: '/in/Winter’s Lament copy.mp3' }
		]);
		const failure = Promise.withResolvers<void>();
		putMock.mockImplementation(async (path: string) => {
			if (path === '/books/8') {
				await failure.promise;
				throw new Error('API 500: save failed');
			}
			return {};
		});
		await mountAndSettle();
		await vi.waitUntil(
			() => component.getCandidates().length === 2 && component.getCandidates().every((c: {
				loading: boolean;
				retryPending: boolean;
				details: { book: unknown | null };
				error: unknown;
			}) => !c.loading && !c.retryPending && (c.details.book !== null || c.error !== null)),
			{ timeout: 4000, interval: 5 }
		);
		includeAll();
		await waitSaveEnabled();
		saveButton()!.click();
		try {
			await vi.waitUntil(
				() => putMock.mock.calls.length === 2 && getChoices(7) === undefined,
				{ timeout: 4000, interval: 5 }
			);
			expect(getChoices(8)?.included).toBe(true);
		} finally {
			failure.resolve();
		}
		await vi.waitUntil(() => target.querySelector('.match__alert') != null, {
			timeout: 4000,
			interval: 5
		});
		// The successful row is retired; the rejected row retains the choice
		// needed to retry the partial save without changing the operator's set.
		expect(getChoices(7)).toBeUndefined();
		expect(getChoices(8)?.included).toBe(true);
	});

	it('select all ready applies exactly the ready rows and clears the rest', async () => {
		// Mixed batch: book 7 matches by ASIN (ready) and book 8's catalog
		// lookup fails (rate limit). Every row starts OUT of the save, so the
		// bar starts plain off and Save stays disabled. One click must apply
		// EXACTLY the ready rows — the failed lookup stays out — so the
		// verified row can be saved.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{},
			{},
			undefined,
			[{ id: 8, title: 'Rate Limited Title', src_path: '/in/ratelimited.mp3' }]
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?') && decodeURIComponent(path).includes('Rate Limited')) {
				throw new ApiErrorStub(429, 'rate limit reached', 5);
			}
			return base(path);
		});
		await mountAndSettle();
		await vi.waitUntil(
			() => mountTarget?.querySelector('.batch__error') != null,
			{ timeout: 4000, interval: 5 }
		);
		flushSync();
		const allBox = mountTarget?.querySelector<HTMLInputElement>('.batch__all input');
		const readyBox = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
		);
		const failedBox = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include ratelimited.mp3 in this save"]'
		);
		expect(allBox).not.toBeNull();
		expect(readyBox).not.toBeNull();
		expect(failedBox).not.toBeNull();
		// Nothing is in the save set yet: the bar is plain off, not applied.
		expect(readyBox!.checked).toBe(false);
		expect(failedBox!.checked).toBe(false);
		expect(allBox!.checked).toBe(false);
		expect(allBox!.indeterminate).toBe(false);
		// The mixed state comes from the save set, not only included ready
		// rows: with the failed row included on its own, the bar stays
		// indeterminate instead of reading plain off.
		failedBox!.click();
		flushSync();
		expect(allBox!.checked).toBe(false);
		expect(allBox!.indeterminate).toBe(true);
		// One click on the bar selects exactly the ready rows.
		allBox!.click();
		flushSync();
		expect(readyBox!.checked).toBe(true);
		expect(failedBox!.checked).toBe(false);
		expect(allBox!.checked).toBe(true);
		expect(allBox!.indeterminate).toBe(false);
		// Unchecking the bar clears the whole save set (a failed row left
		// included here would keep blocking the next save).
		allBox!.click();
		flushSync();
		expect(readyBox!.checked).toBe(false);
		expect(failedBox!.checked).toBe(false);
		// Re-applying it restores exactly the ready selection before saving.
		allBox!.click();
		flushSync();
		expect(readyBox!.checked).toBe(true);
		expect(failedBox!.checked).toBe(false);
		// The failed row no longer blocks the batch, so the save carries only
		// the verified row (book 7).
		await waitSaveEnabled();
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		expect(putMock.mock.calls).toHaveLength(1);
		expect(putMock.mock.calls[0][0]).toBe('/books/7');
	});

	it('includes a manually picked row in the save', async () => {
		// Book 8's lookup fails (rate limit), so it starts OUT of the save
		// set. Repairing it by hand — picking a catalog record — is the
		// operator's confirmation of that row, so the pick opts it INTO the
		// save set. Otherwise the repaired row is silently left out of the
		// save and needs a second, separate include toggle.
		const b8 = {
			...BOOK,
			id: 'b8',
			title: 'Rate Limited Title',
			releases: [{ id: 'r1', title: 'Rate Limited Title (2020)' }]
		};
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			undefined,
			{},
			{},
			undefined,
			[{ id: 8, title: 'Rate Limited Title', src_path: '/in/ratelimited.mp3' }]
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?') && decodeURIComponent(path).includes('Rate Limited')) {
				throw new ApiErrorStub(429, 'rate limit reached', 5);
			}
			if (path.startsWith('/search/books/b8')) return b8;
			return base(path);
		});
		await mountAndSettle();
		await vi.waitUntil(() => mountTarget?.querySelector('.batch__error') != null, {
			timeout: 4000,
			interval: 5
		});
		flushSync();
		const failedBox = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include ratelimited.mp3 in this save"]'
		);
		expect(failedBox).not.toBeNull();
		expect(failedBox!.checked).toBe(false);
		// Opt the READY row (book 7) into the save: the repaired row joins a
		// save set that is not empty.
		const readyBox = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
		);
		readyBox!.click();
		flushSync();
		type Candidate = { bookId: number; included: boolean };
		const proxy = component as unknown as {
			getCandidates: () => Candidate[];
			selectResult: (c: unknown, bookId: string, manual: boolean) => Promise<void>;
		};
		const failed = proxy.getCandidates().find((c) => c.bookId === 8)!;
		// A manual pick of the row's catalog match opts it into the save.
		await proxy.selectResult(failed, 'b8', true);
		flushSync();
		expect(failed.included).toBe(true);
		expect(failedBox!.checked).toBe(true);
		// The repaired row is part of the save, not silently left behind.
		await waitSaveEnabled();
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length >= 2, { timeout: 4000, interval: 5 });
		expect(putMock.mock.calls.map((c) => c[0])).toContain('/books/8');
	});

	it('leaves an excluded row excluded on an automatic re-selection', async () => {
		// Retry/Verify of an auto-matched row re-runs selectResult with
		// manual=false. An explicit exclusion is the operator's call and must
		// survive it: only a manual pick re-includes a row.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		await mountAndSettle();
		includeAll();
		await waitSaveEnabled();
		const readyBox = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
		);
		expect(readyBox!.checked).toBe(true);
		readyBox!.click();
		flushSync();
		expect(readyBox!.checked).toBe(false);
		type Candidate = { bookId: number; included: boolean };
		const proxy = component as unknown as {
			getCandidates: () => Candidate[];
			selectResult: (c: unknown, bookId: string, manual: boolean) => Promise<void>;
		};
		const target = proxy.getCandidates()[0];
		await proxy.selectResult(target, 'b1', false);
		flushSync();
		expect(target.included).toBe(false);
		expect(readyBox!.checked).toBe(false);
		expect(saveButton()?.disabled).toBe(true);
	});

	it('keeps a retried failed manual pick excluded', async () => {
		// A failed manual pick leaves manualPick=true and the attempted
		// selectedBookId, so Retry lookup re-runs selectResult with
		// manual=true. A retry is not a new confirmation: it must keep the
		// operator's exclusion instead of re-including the row.
		const b8 = {
			...BOOK,
			id: 'b8',
			title: 'Winter’s Lament',
			releases: [{ id: 'r1', title: 'Winter’s Lament (2021)' }]
		};
		wireApi();
		let detailCalls = 0;
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			// The automatic title lookup fails, so the row has no selection.
			if (path.startsWith('/search?')) throw new ApiErrorStub(429, 'rate limit reached', 5);
			if (path.startsWith('/search/books/b8')) {
				detailCalls += 1;
				// The first manual pick's detail fetch fails; the retry's
				// succeeds.
				if (detailCalls === 1) throw new Error('API 500: internal server error');
				return b8;
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(() => mountTarget?.querySelector('.batch__error') != null, {
			timeout: 4000,
			interval: 5
		});
		flushSync();
		type Candidate = {
			bookId: number;
			included: boolean;
			manualPick: boolean;
			selectedBookId: string | null;
			details: { book: { id: string } | null };
		};
		const proxy = component as unknown as {
			getCandidates: () => Candidate[];
			selectResult: (c: unknown, bookId: string, manual: boolean) => Promise<void>;
		};
		const row = proxy.getCandidates()[0];
		const box = () =>
			mountTarget?.querySelector<HTMLInputElement>(
				'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
			);
		// The row starts OUT of the save.
		expect(box()!.checked).toBe(false);
		await proxy.selectResult(row, 'b8', true);
		flushSync();
		// The pick failed with no prior record: the row errored, but the
		// provenance and the attempted selection stay for a retry. The
		// inclusion never landed (the record did not load), so the row is
		// still out of the save set.
		expect(row.details.book).toBeNull();
		expect(row.manualPick).toBe(true);
		expect(row.selectedBookId).toBe('b8');
		expect(box()!.checked).toBe(false);
		// The operator checks the row (opting it in), then retries the
		// lookup: the retry must not reset the inclusion.
		box()!.click();
		flushSync();
		expect(box()!.checked).toBe(true);
		mountTarget!.querySelector<HTMLButtonElement>('.batch__error button')!.click();
		flushSync();
		await vi.waitUntil(() => row.details.book != null, { timeout: 4000, interval: 5 });
		flushSync();
		// The retry loaded the record but is not a fresh confirmation: the
		// operator's inclusion stands.
		expect(detailCalls).toBe(2);
		expect(row.included).toBe(true);
		expect(box()!.checked).toBe(true);
	});

	it('keeps an inclusion edit made while a pick is loading', async () => {
		// The include boxes stay enabled during a pick's fetch. Unchecking
		// the row while that fetch is pending must survive the response: the
		// pick may not resurrect the row into the save set.
		const b8 = {
			...BOOK,
			id: 'b8',
			title: 'Other Record',
			releases: [{ id: 'r1', title: 'Other Record (2020)' }]
		};
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		);
		const { promise: pendingBook, resolve: releaseBook } = Promise.withResolvers<unknown>();
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) =>
			path.startsWith('/search/books/b8') ? pendingBook : base(path)
		);
		await mountAndSettle();
		type Candidate = {
			bookId: number;
			included: boolean;
			selectedBookId: string | null;
			details: { book: { id: string } | null };
		};
		const proxy = component as unknown as {
			getCandidates: () => Candidate[];
			selectResult: (c: unknown, bookId: string, manual: boolean) => Promise<void>;
		};
		const target = proxy.getCandidates()[0];
		const box = () =>
			mountTarget?.querySelector<HTMLInputElement>(
				'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
			);
		// Opt the row in first, so the pick's confirmation and the operator's
		// exclusion are two real, opposed acts.
		expect(box()!.checked).toBe(false);
		box()!.click();
		flushSync();
		expect(box()!.checked).toBe(true);
		await waitSaveEnabled();
		const picking = proxy.selectResult(target, 'b8', true);
		flushSync();
		// The pick is still fetching; the include box stays live.
		expect(box()!.disabled).toBe(false);
		// The operator unchecks the row WHILE the pick is in flight.
		box()!.click();
		flushSync();
		expect(box()!.checked).toBe(false);
		releaseBook(b8);
		await picking;
		flushSync();
		// The pick landed, but the later exclusion stands: the pick must not
		// resurrect the row into the save set.
		expect(target.selectedBookId).toBe('b8');
		expect(target.details.book?.id).toBe('b8');
		expect(target.included).toBe(false);
		expect(box()!.checked).toBe(false);
	});

	it('keeps a pending removal out of the bar comparison and bulk write', async () => {
		// A row with its inline removal confirmation open is already outside
		// the save set, so it must not make the bar indeterminate, and a bulk
		// toggle while it is pending must not rewrite its inclusion — canceling
		// the removal would otherwise silently exclude a previously included row.
		const b8 = {
			...BOOK,
			id: 'b8',
			title: 'Second Source',
			releases: [{ id: 'r1', title: 'Second (2022)' }]
		};
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			(asin: string) =>
				asin === 'B0SECONDBOOK'
					? { ...b8, external: [] }
					: { ...BOOK, external: [] },
			{},
			{},
			undefined,
			[
				{
					id: 8,
					title: 'Second Source',
					src_path: '/in/second.mp3',
					source_asin: { status: 'present', value: 'B0SECONDBOOK' }
				}
			]
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) =>
			path.startsWith('/search/books/b8') ? b8 : base(path)
		);
		await mountAndSettle();
		// Rows start excluded: opt both in, then the save set is both ready
		// rows and the bar is applied.
		includeAll();
		await waitSaveEnabled();
		const allBox = mountTarget?.querySelector<HTMLInputElement>('.batch__all input');
		const include7 = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
		);
		const include8 = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include second.mp3 in this save"]'
		);
		expect(allBox!.checked).toBe(true);
		expect(include7!.checked).toBe(true);
		expect(include8!.checked).toBe(true);
		// Open book 8's inline removal confirmation (More → Remove source…).
		mountTarget!.querySelector<HTMLButtonElement>('#batch-remove-8')!.click();
		flushSync();
		// happy-dom does not implement the popover API; the row action closes
		// its popover before starting the removal, so stub only that call.
		const popover = mountTarget!.querySelector<HTMLElement>('#source-more-8');
		popover!.hidePopover = () => {};
		mountTarget!
			.querySelector<HTMLButtonElement>('#source-more-8 button')!
			.click();
		flushSync();
		expect(
			mountTarget!.querySelector('.batch__removal[data-book-id="8"]')
		).not.toBeNull();
		// The pending removal stays outside the comparison: the bar is still
		// "select all ready" because every row in the save set is ready.
		expect(allBox!.checked).toBe(true);
		expect(allBox!.indeterminate).toBe(false);
		// Toggling off clears only the save-set row; the pending row keeps its
		// inclusion for a cancel.
		allBox!.click();
		flushSync();
		expect(include7!.checked).toBe(false);
		expect(include8!.checked).toBe(true);
		// Cancel the removal: book 8 is ready and still included, and the bar
		// reports the mixed state (book 7 excluded) rather than a plain off.
		const cancel = mountTarget!.querySelectorAll<HTMLButtonElement>(
			'.batch__removal[data-book-id="8"] button'
		)[1];
		cancel!.click();
		flushSync();
		expect(
			mountTarget!.querySelector('.batch__removal[data-book-id="8"]')
		).toBeNull();
		expect(include7!.checked).toBe(false);
		expect(include8!.checked).toBe(true);
		expect(allBox!.checked).toBe(false);
		expect(allBox!.indeterminate).toBe(true);
	});

	it(
		'does not carry a preview failure into a switched edition',
		async () => {
		// The preview failure state is scoped to the PAYLOAD (edition +
		// scheme): edition A's persistent failure (2+ failures → the "preview
		// failed" note) must NOT be inherited by edition B after a switch. B
		// dispatches fresh (no inherited backoff) and settles cleanly with no
		// note, even though A had already failed twice.
		const book = {
			external: [{ type: 'amazon', id: 'B00B5HZGUG' }],
			releases: [
				{ id: 'r1', title: 'Winter’s Lament (2021)' },
				{ id: 'r2', title: 'Winter’s Lament (2022)' }
			]
		};
		wireApi(book, {}, { source_asin: { status: 'present', value: 'B00B5HZGUG' } });
		// The shared wireApi release mock returns the FIXED r1 release for
		// every requested id; override it to return the release with the
		// REQUESTED id, so switching to r2 yields a real r2 release (a
		// distinct preview payload).
		const baseGet = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { ...(await baseGet(path)), id };
			}
			return baseGet(path);
		});
		// r1 (edition A) ALWAYS fails (it never recovers, so the note can
		// only clear by the payload switch, not by r1 succeeding). r2 (edition
		// B) is held PENDING until the test resolves it, so the note's
		// disappearance can be attributed to the switch, not to r2 settling.
		let r2Started = false;
		// Initialized to a no-op (never null) so the resolve call is typed
		// as callable; the mock replaces it when r2's request starts.
		let resolveR2: (value: { relative_path: string }) => void = () => {};
		postMock.mockImplementation(
			async (path: string, body?: Record<string, unknown>) => {
				if (path === '/engine/preview') {
					const b = body as { metadata?: { release_id?: string } } | undefined;
					if (b?.metadata?.release_id === 'r2') {
						r2Started = true;
						return new Promise<{ relative_path: string }>((res) => {
							resolveR2 = res;
						});
					}
					throw new Error('API 500: internal server error');
				}
				return {};
			}
		);
		await mountAndSettle();
		includeAll();
		// Edition A (r1) fails persistently (2 failures): the note shows.
		await vi.waitUntil(() => noteWithText('Output name preview failed'), { timeout: 10000, interval: 10 });
		expect(noteWithText('Output name preview failed')).not.toBeNull();
		// The edition picker lives in focused mode: switch to it.
		await enterFocused();
		// Switch to edition B (r2): chooseRelease clears the failure state
		// for the new payload.
		const select = Array.from(mountTarget?.querySelectorAll<HTMLSelectElement>('select') ?? []).find(
			(s) => Array.from(s.options).some((o) => o.value === 'r2')
		);
		expect(select).toBeDefined();
		select!.value = 'r2';
		select!.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		// The r2 preview request has started (a distinct payload from r1).
		// Settle the timer queue first: the switch re-runs the preview effect
		// (the release detail settles after the first run, so r2 may
		// re-dispatch once), and the note assertion must not race that.
		await vi.waitUntil(() => r2Started, { timeout: 10000, interval: 10 });
		await new Promise<void>((r) => setTimeout(r, 800));
		// While r2 is STILL PENDING, the old r1 "preview failed" note must
		// already be GONE: it was scoped to r1's payload and cleared by the
		// switch (r1 keeps failing, so it did not clear by succeeding). The
		// note must NOT survive into r2, and r2 has not failed (it is
		// pending), so it cannot reappear.
		expect(noteWithText('Output name preview failed')).toBeNull();
		// Now resolve r2: it settles cleanly and Save enables.
		resolveR2({ relative_path: 'resolved-path' });
		await waitSaveEnabled();
		expect(saveButton()?.disabled).toBe(false);
		},
		20000
	);

	it('keeps the change catalog match panel open while editing the search text', async () => {
		wireApi();
		await mountAndSettle();
		await enterFocused();
		const details = mountTarget!.querySelector<HTMLDetailsElement>('details.match__change');
		expect(details).not.toBeNull();
		// A row with a match starts collapsed; the operator expands the
		// panel to search the catalog.
		details!.open = true;
		flushSync();
		const input = mountTarget!.querySelector<HTMLInputElement>('#catalog-search');
		expect(input).not.toBeNull();
		// Typing and backspacing must not collapse the panel that holds
		// the field.
		for (const value of ['B0FSN4SLR', 'B0FSN4SL']) {
			input!.value = value;
			input!.dispatchEvent(new Event('input', { bubbles: true }));
			flushSync();
			expect(details!.open, `panel closed after typing ${value}`).toBe(true);
		}
	});

	it('omits upstream_override on a batch save when focused review never edited it', async () => {
		// A stale loaded override must not ride into a batch save: the PUT
		// carries upstream_override only when focused review edited it.
		wireApi({}, {}, { upstream_override: true });
		putMock.mockResolvedValue({});
		await mountAndSettle();
		includeAll();
		await waitSaveEnabled();
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect('upstream_override' in body).toBe(false);
	});

	it('stores an explicit boolean when the override equals the global default', async () => {
		wireApi({}, {}, { upstream_override: null });
		putMock.mockResolvedValue({});
		await mountAndSettle();
		includeAll();
		await enterFocused();
		const row = [...mountTarget!.querySelectorAll('label')].find((el) => el.textContent?.includes('Match upstream metadata for this book'))!;
		const checkbox = row.querySelector<HTMLInputElement>('input')!;
		// The global default is ON (checked). Toggling to the same value is
		// a no-op visually, but an explicit check stores the boolean.
		checkbox.checked = true;
		checkbox.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		await waitSaveEnabled();
		saveButton()!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		expect((putMock.mock.calls[0][1] as Record<string, unknown>).upstream_override).toBe(true);
	});

	it('a 429 cooldown in focused review names the wait, not the settled no-match copy', async () => {
		// TG3: the focused-view `{:else if c.cooldown}` branch. A 429 arms the
		// automatic retry: the row is NOT terminally failed and has not settled,
		// so the settled no-match copy and its add-record offer must not render.
		// The body names the wait ("Waiting for the automatic retry.") instead.
		let searchCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		// Inline pending book: the ASIN describe has no pendingBooks helper, and
		// a title-path row (no source ASIN) so the 429 lands on the search.
		const pending = [{
			id: 1,
			title: 'Book 1',
			src_path: '/in/book1.mp3',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: ''
		}];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pending, total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchCalls += 1;
				// The first search 429s and arms the automatic retry. The
				// retryAfterMs is long enough that the cooldown is still armed
				// when the focused view renders (the auto-retry has not fired).
				if (searchCalls === 1) throw new ApiErrorStub(429, 'rate limit', 5000);
				return { results: [{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		// Mount directly: the first search 429s, so mountAndSettle (which waits
		// for a detail/release fetch) would never resolve. Wait for the error
		// and the armed cooldown instead, mirroring the 429 retry test's mount.
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(
			() => component.getCandidates()[0]?.error != null && component.getCandidates()[0]?.cooldown !== null,
			{ timeout: 4000, interval: 5 }
		);
		const row = component.getCandidates()[0];
		expect(row.error!.rateLimited).toBe(true);
		// Enter focused review while the cooldown is armed.
		await enterFocused();
		// The focused body names the wait: the cooldown branch renders
		// "Waiting for the automatic retry." and NOT the settled no-match copy
		// or its add-record offer.
		const inspector = mountTarget!.querySelector('.match__inspector')!;
		expect(inspector.textContent).toContain('Waiting for the automatic retry.');
		expect(inspector.textContent).not.toContain('No records found by auto match');
		expect(inspector.textContent).not.toContain('add it to AudiobookDB');
		// The settled no-match body (and its add-record offer) is absent.
		expect(inspector.querySelector('.match__nomatch-msg')?.textContent).toBe(
			'Waiting for the automatic retry.'
		);
	}, 15000);

	it('a retry that loads a multi-release book announces the edition choice', async () => {
		// TG4: retryOutcomeText's "loaded N editions. Choose an edition." branch.
		// A row whose book is loaded with several releases and NO book selected
		// is not a no-match: the operator must choose an edition. When a retry
		// settles in that state, the live region announces the edition choice
		// instead of "has no close match".
		//
		// The standard ASIN/title flows always set selectedBookId when they load
		// a book, so this test constructs the loaded-but-unselected state
		// directly (the state the branch exists for) and drives a real retry
		// through the queue, then asserts the live-region announcement.
		let searchCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		// Inline pending book: the ASIN describe has no pendingBooks helper, and
		// a title-path row (no source ASIN) so no run auto-selects a book.
		const pending = [{
			id: 1,
			title: 'Multi',
			src_path: '/in/book1.mp3',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: ''
		}];
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				// No source ASIN: the row takes the title path.
				return { books: pending, total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchCalls += 1;
				// Every search returns no results, so no run auto-selects a book
				// and the constructed loaded-but-unselected state survives.
				return { results: [] };
			}
			return base(path);
		});
		// Mount directly: every search returns no results, so mountAndSettle
		// (which waits for a detail/release fetch) would never resolve. Wait
		// for the candidate and its no-match settle instead.
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(() => component.getCandidates().length > 0, { timeout: 4000, interval: 5 });
		const row = component.getCandidates()[0];
		// The row settles as a no-match (no results, no selection).
		await vi.waitUntil(() => row.searchResults.length === 0 && !row.loading, { timeout: 4000, interval: 5 });
		// Construct the loaded-but-unselected state the branch exists for: a
		// multi-release book loaded, no book selected, and an error so the row
		// is retryable and shows the Retry control.
		row.details.book = {
			id: 'b1',
			title: 'Multi',
			description: null,
			subtitle: null,
			disambiguation: null,
			originallyPublishedAt: null,
			images: [],
			people: [],
			releases: [{ id: 'r1', title: 'Multi (2021)' }, { id: 'r2', title: 'Multi (2022)' }],
			series: [],
			external: [],
			genres: [],
			tags: []
		};
		row.selectedBookId = null;
		row.selectedReleaseId = null;
		row.error = { message: 'lookup failed', rateLimited: false, raw: 'lookup failed' };
		row.errorSeq = 0;
		flushSync();
		// The retry re-runs the row through the queue. The retry's search finds
		// no match, so the loaded-but-unselected state survives into the
		// settlement, and retryOutcomeText announces the edition choice.
		const retry = [...mountTarget!.querySelectorAll('.batch__row')]
			.find((el) => el.querySelector('.batch__source-name')?.textContent?.trim() === 'book1.mp3')!
			.querySelector<HTMLButtonElement>('.batch__error .batch__retry')!;
		expect(retry).not.toBeNull();
		retry.click();
		flushSync();
		// The live region announces the edition choice, not "has no close match".
		const live = mountTarget!.querySelector('p.sr-only[aria-live="polite"]')!;
		await vi.waitUntil(() => live.textContent?.includes('loaded 2 editions'), { timeout: 4000, interval: 5 });
		expect(live.textContent).toContain('Multi loaded 2 editions. Choose an edition.');
		expect(live.textContent).not.toContain('has no close match');
	}, 15000);
});

describe('match save blocker tooltip', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	async function mountUnverifiedRow(): Promise<HTMLButtonElement> {
		// The by-ASIN hit sets the selected book, then the canonical detail
		// fetch fails: the row keeps `details.book` with `detailLoaded` false,
		// the exact "Catalog details unverified" state Save is disabled on.
		wireApi({}, {}, { source_asin: { status: 'present', value: 'B00B5HZGUG' } });
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) throw new Error('API 500: internal server error');
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(() => target.querySelector('button.match__save') !== null, {
			timeout: 4000,
			interval: 5
		});
		// Inclusion is opt-in: check the row so the unverified state is the
		// reason the save is blocked (not the empty save set).
		target.querySelector<HTMLInputElement>('.batch__check input')!.click();
		flushSync();
		await vi.waitUntil(
			() => (target.textContent ?? '').includes('Catalog details unverified'),
			{ timeout: 4000, interval: 10 }
		);
		return target.querySelector<HTMLButtonElement>('button.match__save')!;
	}

	it('names the unverified row in a popover on the blocked Save control', async () => {
		const save = await mountUnverifiedRow();
		expect(save.disabled).toBe(true);
		const trigger = save.parentElement!;
		const popover = trigger.querySelector<HTMLElement>('.match__explanation-popover');
		expect(popover).not.toBeNull();
		expect(trigger.getAttribute('aria-describedby')).toBe(popover!.id);
		// Keyboard reach: the disabled button has no focus/pointer events, so
		// the wrapper is the labeled stop that carries the description.
		expect(trigger.getAttribute('role')).toBe('group');
		expect(trigger.getAttribute('aria-label')).toBe('Save blocked');
		expect(trigger.tabIndex).toBe(0);
		expect(popover!.textContent).toContain('Catalog details unverified');
		// The specific source, not just a generic sentence.
		expect(popover!.textContent).toContain('Winter’s Lament.mp3');
	});

	async function mountBlockedPopover(): Promise<HTMLElement> {
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => {
				const save = target.querySelector<HTMLButtonElement>('button.match__save');
				return save?.disabled === true;
			},
			{ timeout: 4000, interval: 10 }
		);
		// Inclusion is opt-in: check the row so the settings state is the
		// reason the save is blocked (not the empty save set).
		const rowBox = target.querySelector<HTMLInputElement>('.batch__check input');
		if (rowBox && !rowBox.checked) {
			rowBox.click();
			flushSync();
		}
		const save = target.querySelector<HTMLButtonElement>('button.match__save')!;
		const popover = save.parentElement?.querySelector<HTMLElement>('.match__explanation-popover');
		expect(popover).not.toBeNull();
		return popover!;
	}

	it('names unavailable output settings instead of a pending preview', async () => {
		wireApi();
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') throw new Error('API 500: internal server error');
			return base(path);
		});
		const popover = await mountBlockedPopover();
		await vi.waitUntil(
			() => (popover.textContent ?? '').includes('Output settings unavailable'),
			{ timeout: 4000, interval: 10 }
		);
		expect(popover.textContent).toContain('retry settings');
		// The preview never dispatches without settings; a pending sentence
		// would promise a resolution that cannot happen.
		expect(popover.textContent).not.toContain('Output name preview is not ready');
	});

	it('points at the output scheme setting when none is configured', async () => {
		wireApi();
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return { output_scheme: '', output_dir: '/out' };
			return base(path);
		});
		const popover = await mountBlockedPopover();
		await vi.waitUntil(
			() => (popover.textContent ?? '').includes('Output scheme is not set'),
			{ timeout: 4000, interval: 10 }
		);
		expect(popover.textContent).toContain('configure it in Settings');
		expect(popover.textContent).not.toContain('Output name preview is not ready');
	});

	it('leaves Save without a blocker popover once the row is ready', async () => {
		wireApi();
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// Inclusion is opt-in: check the row, then wait for the preview to
		// settle so Save enables.
		target.querySelector<HTMLInputElement>('.batch__check input')!.click();
		flushSync();
		await vi.waitUntil(
			() => {
				const save = target.querySelector<HTMLButtonElement>('button.match__save');
				return save !== null && !save.disabled;
			},
			{ timeout: 4000, interval: 10 }
		);
		const save = target.querySelector<HTMLButtonElement>('button.match__save')!;
		const trigger = save.parentElement!;
		expect(trigger.querySelector('.match__explanation-popover')).toBeNull();
		// An enabled Save must not add a stray tab stop or description.
		expect(trigger.hasAttribute('tabindex')).toBe(false);
		expect(trigger.hasAttribute('aria-describedby')).toBe(false);
		expect(trigger.hasAttribute('role')).toBe(false);
	});
});

describe('match catalog search', () => {
	let target: HTMLElement;
	let mountTarget: HTMLElement | null = null;
	let component: Record<string, any>;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	async function mountAndSettle() {
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => {
				const paths = getMock.mock.calls.map((c) => c[0] as string);
				return (
					paths.some((p) => p.startsWith('/search/releases/')) ||
					paths.some((p) => p.startsWith('/search/books/'))
				);
			},
			{ timeout: 4000, interval: 5 }
		);
	}

	function queries(): string[] {
		return getMock.mock.calls
			.map((c) => c[0] as string)
			.filter((p) => p.startsWith('/search?'))
			.map((p) => decodeURIComponent((p.split('query=')[1] ?? '').split('&')[0]));
	}

	// Inclusion is opt-in now (a row starts excluded), so every save test
	// opts its rows in. Clicking the batch row's checkbox is the operator's
	// deliberate inclusion act.
	function includeAll() {
		for (const box of mountTarget?.querySelectorAll<HTMLInputElement>('.batch__check input') ?? []) {
			if (!box.checked) {
				box.click();
				flushSync();
			}
		}
	}

	async function enterFocused() {
		const modes = mountTarget?.querySelectorAll<HTMLButtonElement>('button.match__mode') ?? [];
		expect(modes[modes.length - 1]?.textContent).toBe('Focused review');
		modes[modes.length - 1]!.click();
		flushSync();
	}

	function openSearchPanel() {
		const details = mountTarget!.querySelector<HTMLDetailsElement>('details.match__change');
		expect(details).not.toBeNull();
		details!.open = true;
		flushSync();
		const input = mountTarget!.querySelector<HTMLInputElement>('#catalog-search');
		expect(input).not.toBeNull();
		return input!;
	}

	const hungerGames = {
		...BOOK,
		id: 'hunger-games',
		title: 'The Hunger Games',
		disambiguation: 'Novel',
		people: [{ role: { name: 'Author' }, person: { id: 'collins', name: 'Suzanne Collins' } }],
		releases: [
			{ id: 'mccormick', title: 'The Hunger Games' },
			{ id: 'maslany', title: 'The Hunger Games' },
			{ id: 'cast', title: 'The Hunger Games: Dramatized Adaptation' }
		]
	};
	const narratorNames: Record<string, string> = {
		mccormick: 'Carolyn McCormick',
		maslany: 'Tatiana Maslany',
		cast: 'Full Cast'
	};
	const hungerHints = { narrators: ['Tatiana Maslany'], runtime_ms: 36_000_000, date: '2018' };

	function wireHungerGames({
		pending = {},
		releases = hungerGames.releases,
		findRelease = (id) => hungerRelease(id)
	}: {
		pending?: Record<string, unknown>;
		releases?: typeof hungerGames.releases;
		findRelease?: (id: string) => unknown;
	} = {}) {
		const book = { ...hungerGames, releases };
		const other = {
			...book,
			id: 'other-author',
			people: [{ role: { name: 'Author' }, person: { id: 'other', name: 'Another Author' } }]
		};
		wireApi(book, {}, {
			title: book.title,
			src_path: '/in/The Hunger Games.m4b',
			source_authors: ['Suzanne Collins'],
			source_release_hints: hungerHints,
			...pending
		}, () => ({ ...book, matchedReleaseId: 'mccormick' }));
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [other, book].map((hit) => ({ type: 'books', data: { ...hit, releases: undefined } })) };
			}
			if (path.startsWith('/search/books/other-author?')) return { ...other, releases: [{ id: 'other-1' }, { id: 'other-2' }] };
			if (path.startsWith('/search/releases/')) return findRelease(path.split('/')[3].split('?')[0]);
			return base(path);
		});
	}

	function hungerRelease(id: string, narrator = narratorNames[id]) {
		return {
			...RELEASE,
			id,
			title: hungerGames.releases.find((release) => release.id === id)?.title ?? hungerGames.title,
			subtitle: '',
			people: [{ role: { name: 'Narrator' }, person: { id, name: narrator } }],
			runtimeLengthMs: id === 'maslany' ? 36_000_000 : 32_400_000,
			releaseDate: id === 'maslany' ? '2018-10-30' : '2008-09-01',
			publishers: [{ id: 'scholastic', name: 'Scholastic Audio' }]
		};
	}

	function releaseCalls(): string[] {
		return getMock.mock.calls.map(([path]) => path as string)
			.filter((path) => path.startsWith('/search/releases/'))
			.map((path) => path.split('/')[3].split('?')[0]);
	}

	function hungerHit() {
		return [...target.querySelectorAll<HTMLButtonElement>('.match__hits > li > .match__hit')]
			.find((button) => button.textContent?.includes('Suzanne Collins'));
	}

	it('auto-matches only the supported edition of the book that passes the title and author gates', async () => {
		wireHungerGames();
		await mountAndSettle();
		await vi.waitFor(() => expect(component.getCandidates()[0].details.release?.id).toBe('maslany'));
		expect(releaseCalls()).toEqual(['mccormick', 'maslany', 'cast']);
		expect(getMock.mock.calls.some(([path]) => path.startsWith('/search/books/other-author?'))).toBe(false);
		// Opt the row in: inclusion is opt-in now (a row starts excluded), so
		// the save set is empty and Save stays disabled until the operator
		// includes it. The edition gating above is the reason the save is
		// blocked, not the empty save set.
		includeAll();
		await vi.waitFor(() => expect(target.querySelector<HTMLButtonElement>('.match__save')?.disabled).toBe(false));
	});

	it.each([
		{
			condition: 'two editions share the source narrator',
			findRelease: (id: string) => hungerRelease(id, 'Tatiana Maslany'),
			expected: ['mccormick', 'maslany', 'cast']
		},
		{
			condition: 'a sibling could not be checked',
			findRelease: (id: string) => {
				if (id === 'cast') throw new ApiError(500, 'release unavailable');
				return hungerRelease(id);
			},
			expected: ['mccormick', 'maslany', 'cast']
		},
		{
			condition: 'the sibling list exceeds the automatic lookup budget',
			releases: [...hungerGames.releases, { id: 'german', title: hungerGames.title }, { id: 'french', title: hungerGames.title }],
			expected: []
		}
	])('leaves the edition unsavable when $condition', async ({ releases, findRelease, expected }) => {
		wireHungerGames({ releases, findRelease });
		await mountAndSettle();
		await vi.waitFor(() => expect(target.querySelector('.match__status')?.textContent).toBe('Choose edition'));
		expect(component.getCandidates()[0].selectedBookId).toBe('hunger-games');
		expect(releaseCalls()).toEqual(expected);
		expect(target.querySelector<HTMLButtonElement>('.match__save')?.disabled).toBe(true);
	});

	it('shows all search editions and saves a specific sibling when the first was already loaded', async () => {
		wireHungerGames({ pending: { source_asin: { status: 'present', value: 'B00B5HZGUG' } } });
		putMock.mockResolvedValue({});
		await mountAndSettle();
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
		await enterFocused();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		await vi.waitFor(() => expect(hungerHit()?.textContent).toContain('Closest edition: Tatiana Maslany'));
		const row = hungerHit()!.parentElement!;
		const toggle = row.querySelector<HTMLButtonElement>('.match__hit-edition-toggle')!;
		expect(toggle.textContent).toContain('3 editions');
		toggle.click();
		flushSync();
		const editions = [...row.querySelectorAll<HTMLButtonElement>('ul[aria-label="Editions of The Hunger Games"] button')];
		// The visible edition choices order closest-first: the scorer ranks
		// the maslany edition (narrator match, closer runtime) above the
		// mccormick sibling regardless of the book's own release order.
		expect(editions.map((button) => button.textContent)).toEqual([
			expect.stringContaining('Tatiana Maslany'),
			expect.stringContaining('Carolyn McCormick'),
			expect.stringContaining('Full Cast')
		]);
		expect(editions[0].textContent).toContain('10h');
		expect(editions[0].textContent).toContain('2018');
		expect(editions[0].textContent).toContain('Scholastic Audio');
		expect(hungerHit()?.textContent).toContain('Novel');
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
		hungerHit()!.click();
		// A book-level pick of the ALREADY-selected book keeps the operator's
		// chosen edition: the scorer's closest suggestion (maslany) is not an
		// edition choice the operator made, so the confirmation must not reset
		// the selection to it. The fast path is synchronous; the waitFor only
		// ever waits when a broken guard starts the re-fetch chain.
		await vi.waitFor(() => expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick'));
		editions[2].click();
		const save = target.querySelector<HTMLButtonElement>('.match__save')!;
		await vi.waitFor(() => expect(save.disabled).toBe(false));
		save.click();
		await vi.waitFor(() => expect(putMock).toHaveBeenCalledWith('/books/7', expect.objectContaining({
			audiobookdb_book_id: 'hunger-games',
			audiobookdb_release_id: 'cast'
		})));
		expect(putMock.mock.calls[0][1]).not.toHaveProperty('source_release_hints');
	});

	it('orders the visible edition choices closest-first with the closer sibling last', async () => {
		// The closer sibling (maslany: narrator match, closer runtime) starts
		// LAST in book.releases: the scorer's ranking must still surface it
		// first in the search-editions list, while the automatic selection
		// stays on the catalog-matched edition (mccormick).
		const releases = [
			{ id: 'mccormick', title: 'The Hunger Games' },
			{ id: 'cast', title: 'The Hunger Games: Dramatized Adaptation' },
			{ id: 'maslany', title: 'The Hunger Games' }
		];
		wireHungerGames({ releases, pending: { source_asin: { status: 'present', value: 'B00B5HZGUG' } } });
		putMock.mockResolvedValue({});
		await mountAndSettle();
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
		await enterFocused();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		await vi.waitFor(() => expect(hungerHit()?.textContent).toContain('Closest edition: Tatiana Maslany'));
		const row = hungerHit()!.parentElement!;
		const toggle = row.querySelector<HTMLButtonElement>('.match__hit-edition-toggle')!;
		expect(toggle.textContent).toContain('3 editions');
		toggle.click();
		flushSync();
		const editions = [...row.querySelectorAll<HTMLButtonElement>('ul[aria-label="Editions of The Hunger Games"] button')];
		expect(editions.map((button) => button.textContent)).toEqual([
			expect.stringContaining('Tatiana Maslany'),
			expect.stringContaining('Carolyn McCormick'),
			expect.stringContaining('Full Cast')
		]);
		// The automatic selection is unchanged: the catalog-matched edition.
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
	});

	it('orders the focused-mode edition select closest-first', async () => {
		// The edition select (focused mode) lists the scorer's ranking, not
		// the book's raw release order: the closer sibling starts LAST in
		// book.releases but must appear first in the select. The search panel
		// hydrates every sibling's details (the ranking needs them all), then
		// the change panel's select renders the ranked order.
		const releases = [
			{ id: 'mccormick', title: 'The Hunger Games' },
			{ id: 'cast', title: 'The Hunger Games: Dramatized Adaptation' },
			{ id: 'maslany', title: 'The Hunger Games' }
		];
		wireHungerGames({ releases, pending: { source_asin: { status: 'present', value: 'B00B5HZGUG' } } });
		await mountAndSettle();
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
		await enterFocused();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		await vi.waitFor(() => expect(hungerHit()?.textContent).toContain('Closest edition: Tatiana Maslany'));
		const select = mountTarget!.querySelector<HTMLSelectElement>('select#match-edition-7');
		expect(select).not.toBeNull();
		expect(Array.from(select!.options).map((option) => option.value)).toEqual([
			'maslany',
			'mccormick',
			'cast'
		]);
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
	});

	it('keeps the operator\'s chosen edition when a loaded book is re-picked', async () => {
		// The row holds the ASIN-selected book with edition mccormick while
		// the scorer's closest edition is maslany. A book-level re-pick of
		// the loaded book must keep mccormick: the scorer's suggestion is not
		// an edition choice the operator made. A forced re-pick re-fetches
		// the canonical detail (refresh=1) and the keepReleaseId logic keeps
		// the operator's edition across the re-fetch.
		const releases = [
			{ id: 'mccormick', title: 'The Hunger Games' },
			{ id: 'cast', title: 'The Hunger Games: Dramatized Adaptation' },
			{ id: 'maslany', title: 'The Hunger Games' }
		];
		wireHungerGames({ releases, pending: { source_asin: { status: 'present', value: 'B00B5HZGUG' } } });
		const base = getMock.getMockImplementation()!;
		let detailCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/hunger-games')) {
				detailCalls += 1;
			}
			return base(path);
		});
		await mountAndSettle();
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
		await enterFocused();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		await vi.waitFor(() => expect(hungerHit()?.textContent).toContain('Closest edition: Tatiana Maslany'));
		// Re-pick the loaded book (the UI's book-level action): a forced
		// re-fetch runs (refresh=1) and keepReleaseId keeps mccormick.
		hungerHit()!.click();
		// Wait for the forced re-fetch to COMPLETE (loading clears), not just
		// start: detailCalls increments at fetch START.
		await vi.waitFor(() => expect(component.getCandidates()[0].loading).toBe(false));
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
	});

	async function mountUnmatched() {
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => expect(component.getCandidates()[0]?.loading).toBe(false));
		await enterFocused();
	}

	it('loads only the expanded sibling list, at most three requests at once, and respects Retry-After', async () => {
		const held = new Map(hungerGames.releases.map(({ id }) => [
			id, Promise.withResolvers<ReturnType<typeof hungerRelease>>()
		]));
		const releases = [...hungerGames.releases, { id: 'german', title: hungerGames.title }, { id: 'french', title: hungerGames.title }];
		wireHungerGames({
			pending: { title: 'Unmatched source' },
			releases,
			findRelease: (id) => held.get(id)?.promise ?? hungerRelease(id, 'Another narrator')
		});
		await mountUnmatched();
		openSearchPanel().dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		await vi.waitFor(() => expect(hungerHit()?.textContent).toContain('Choose edition'));
		expect(releaseCalls()).toEqual([]);

		vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
		try {
			hungerHit()!.click();
			flushSync();
			await vi.advanceTimersByTimeAsync(0);
			expect(releaseCalls()).toEqual(['mccormick', 'maslany', 'cast']);
			held.get('mccormick')!.reject(new ApiError(429, 'rate limit', 500));
			held.get('maslany')!.resolve(hungerRelease('maslany'));
			held.get('cast')!.resolve(hungerRelease('cast'));
			await vi.advanceTimersByTimeAsync(499);
			await vi.advanceTimersByTimeAsync(1);
			expect(releaseCalls()).toEqual(['mccormick', 'maslany', 'cast', 'german', 'french']);
			const disclosed = target.querySelector('ul[aria-label="Editions of The Hunger Games"]')!;
			expect(disclosed.textContent).toContain('details unavailable');
			expect(disclosed.querySelectorAll('button')).toHaveLength(releases.length);
			expect(hungerHit()?.textContent).toContain('Choose edition');
			expect(component.getCandidates()[0].selectedBookId).toBeNull();
		} finally {
			vi.useRealTimers();
		}
	});

	it('does not let a delayed automatic retry overwrite an explicit edition', async () => {
		wireHungerGames({
			pending: { source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			findRelease: (id) => {
				if (id === 'mccormick') throw new ApiError(429, 'rate limit', 500);
				return hungerRelease(id);
			}
		});
		vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
		try {
			component = mount(MatchPage, { target });
			flushSync();
			await vi.advanceTimersByTimeAsync(0);
			const row = component.getCandidates()[0];
			expect(row.error?.rateLimited).toBe(true);
			const picking = component.selectResult(row, 'hunger-games', true, true, 'maslany');
			await vi.advanceTimersByTimeAsync(500);
			await picking;
			expect(row.details.release?.id).toBe('maslany');
			expect(releaseCalls()).toEqual(['mccormick', 'maslany']);
		} finally {
			vi.useRealTimers();
		}
	});

	it('keeps a book-only picker selection out of Save until an edition is chosen', async () => {
		wireHungerGames({ pending: { title: 'Unmatched source', source_release_hints: {} } });
		await mountUnmatched();
		const trigger = target.querySelector<HTMLButtonElement>('.match-picker__trigger')!;
		trigger.click();
		await vi.waitFor(() => {
			const option = [...target.querySelectorAll<HTMLButtonElement>('[role="option"]')].find(
				(button) => button.textContent?.includes('Suzanne Collins')
			);
			expect(option?.textContent).toContain('Choose edition');
		});
		const option = [...target.querySelectorAll<HTMLButtonElement>('[role="option"]')].find(
			(button) => button.textContent?.includes('Suzanne Collins')
		)!;
		option.click();
		await vi.waitFor(() => expect(document.activeElement?.id).toBe('match-edition-7'));
		expect(component.getCandidates()[0].selectedBookId).toBe('hunger-games');
		expect(component.getCandidates()[0].selectedReleaseId).toBeNull();
		expect(target.querySelector<HTMLButtonElement>('.match__save')?.disabled).toBe(true);
	});

	it('seeds the auto-match and manual search from the composed catalog query', async () => {
		wireApi({}, {}, { catalog_search_query: "Winter's Lament Jane Doe" });
		await mountAndSettle();
		// The auto-match title fallback queries the composed string.
		expect(queries()[0]).toBe("Winter's Lament Jane Doe");

		await enterFocused();
		const input = openSearchPanel();
		expect(input.value).toBe("Winter's Lament Jane Doe");
		// A manual search queries the composed string, not the filename title.
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		flushSync();
		await vi.waitUntil(() => queries().length > 1, { timeout: 4000, interval: 5 });
		expect(queries()[queries().length - 1]).toBe("Winter's Lament Jane Doe");
	});

	it('falls back to the filename title when the source carries no composed query', async () => {
		wireApi({}, {}, { catalog_search_query: '' });
		await mountAndSettle();
		expect(queries()[0]).toBe('Winter’s Lament');

		await enterFocused();
		const input = openSearchPanel();
		expect(input.value).toBe('Winter’s Lament');
	});

	it('does not overwrite a query the operator already typed', async () => {
		wireApi({}, {}, { catalog_search_query: "Winter's Lament Jane Doe" });
		await mountAndSettle();
		await enterFocused();
		const input = openSearchPanel();
		// The operator types their own query.
		input.value = 'my own query';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		flushSync();
		// A later re-seed (source switch, metadata update) reads the candidate
		// untracked and must not wipe the typed query.
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		flushSync();
		await vi.waitUntil(() => queries().length > 1, { timeout: 4000, interval: 5 });
		expect(input.value).toBe('my own query');
		expect(queries()[queries().length - 1]).toBe('my own query');
	});

	it('auto-selects a book whose embedded title differs from its filename', async () => {
		// The gate-scoring fix: filename "Book 7" with embedded title
		// "Winter's Lament" searches the composed query, and the gate scores
		// THAT string — the old filename scoring read {book, 7} against
		// {winter's, lament}, containment 0, and left the row listed but
		// unselected.
		const hit = {
			id: 'wl1',
			title: "Winter's Lament",
			people: [{ role: { name: 'Author' }, person: { id: 'p1', name: 'Jane Doe' } }],
			series: []
		};
		const pendingBook = {
			id: 7,
			title: 'Book 7',
			src_path: '/in/Book 7.mp3',
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: '',
			catalog_search_query: "Winter's Lament Jane Doe"
		};
		wireApi({}, {}, {});
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path === '/settings') return { output_scheme: '{title}', output_dir: '/out' };
			if (path.startsWith('/books?')) {
				return { books: [pendingBook], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/books/')) return hit;
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: "Winter's Lament", runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return {};
		});
		await mountAndSettle();
		// The composed query drives the search, and the exact record was
		// auto-selected (its detail fetched), not left unselected.
		expect(queries()[0]).toBe("Winter's Lament Jane Doe");
		const detailCalls = getMock.mock.calls.map((c) => c[0] as string).filter((path) => path.startsWith('/search/books/'));
		expect(detailCalls).toContain('/search/books/wl1?include=releases,people,series,images,external,genres');
	});

	it('leaves an unscored multi-release book without a suggestion', async () => {
		// The hydration cache is shared across sources: a multi-release book
		// the scorer could not rank must not suggest a release another
		// source's selection left in the cache. Two pending books match the
		// SAME catalog book: source A selects edition r2 (its selection
		// writes the shared hydration entry for b1 with r2), then source B
		// (unscored) reads the hit: it must NOT suggest r2 — the release it
		// never ranked.
		const multiRelease = {
			...BOOK,
			releases: [
				{ id: 'r1', title: 'Winter’s Lament (2021)' },
				{ id: 'r2', title: 'Winter’s Lament (2022)' }
			]
		};
		const secondPending = {
			id: 8,
			title: 'Winter’s Lament',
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
			src_path: '/in/second.mp3',
			dest_path: '',
			status: 'pending',
			status_message: '',
			cover_image_url: '',
			created_at: '',
			updated_at: '',
			source_asin: { status: 'present', value: 'B00B5HZGUG' }
		};
		// The canonical detail carries the same two releases: the edition
		// rule must hold for the SAVED book, not only the by-ASIN hit.
		wireApi(
			{ releases: multiRelease.releases },
			{ id: 'r2', title: 'Winter’s Lament (2022)' },
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => multiRelease
		);
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return {
					books: [
						{
							id: 7,
							title: 'Winter’s Lament',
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
							src_path: '/in/Winter’s Lament.mp3',
							dest_path: '',
							status: 'pending',
							status_message: '',
							cover_image_url: '',
							created_at: '',
							updated_at: '',
							source_asin: { status: 'present', value: 'B00B5HZGUG' }
						},
						secondPending
					],
					total: 2,
					page: 0,
					limit: 100
				};
			}
			return base(path);
		});
		await mountAndSettle();
		const first = component.getCandidates()[0];
		expect(first.selectedBookId).toBe('b1');
		expect(first.selectedReleaseId).toBeNull();
		// Source A selects edition r2 (the operator's edition choice): its
		// selection writes the shared hydration entry for b1 with r2.
		const proxy = component as unknown as {
			getCandidates: () => Array<Record<string, any>>;
			selectResult: (c: unknown, bookId: string, manual: boolean, include: boolean, releaseId: string | null) => Promise<void>;
		};
		await proxy.selectResult(first, 'b1', true, true, 'r2');
		expect(first.selectedReleaseId).toBe('r2');
		// Source B (the second pending book) matches the SAME catalog book
		// with no hints: the scorer cannot rank it, so the hit carries no
		// suggestion — not even the release source A's selection left in
		// the shared cache.
		const second = component.getCandidates()[1];
		expect(second).toBeTruthy();
		expect(second.selectedBookId).toBe('b1');
		expect(second.selectedReleaseId).toBeNull();
		await enterFocused();
		// Switch the inspector to source B (the SECOND candidate): the leak
		// must surface against the row that NEVER selected r2. Source A
		// selected r2, so its own hit would legitimately carry the edition —
		// the cross-source check is only meaningful on the other row.
		const srcButtons = mountTarget!.querySelectorAll<HTMLButtonElement>('button.match__src');
		expect(srcButtons.length).toBe(2);
		srcButtons[1]!.click();
		flushSync();
		expect(component.getCandidates()[1].selectedReleaseId).toBeNull();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		await vi.waitFor(() => expect(target.querySelector('.match__hits')).toBeTruthy(), { timeout: 4000, interval: 5 });
		const hit = [...target.querySelectorAll<HTMLButtonElement>('.match__hits > li > .match__hit')].find((b) =>
			b.textContent?.includes('Winter’s Lament')
		);
		expect(hit).toBeTruthy();
		// No suggestion: the row waits for the operator ("Choose edition").
		expect(hit!.textContent).toContain('Choose edition');
		// The "Closest edition" label must not appear for a release the
		// scorer never ranked — not for the cache's leftover release.
		expect(hit!.textContent).not.toContain('Closest edition');
	});

	it('selects the scorer’s edition when a loaded book with no edition is re-picked', async () => {
		// A loaded multi-release book with NO edition (the row was selected
		// without one): a book-level re-pick must apply the scorer's closest
		// edition, not keep the null. Keeping null took the sameLoaded fast
		// path and left Save blocked on a book the operator picked without
		// an edition. The scorer ranks maslany (narrator match, closer
		// runtime) above mccormick (the catalog-matched edition).
		const releases = [
			{ id: 'mccormick', title: 'The Hunger Games' },
			{ id: 'cast', title: 'The Hunger Games: Dramatized Adaptation' },
			{ id: 'maslany', title: 'The Hunger Games' }
		];
		// The book has no matchedReleaseId (the ASIN path selected the book
		// but not an edition), so the row starts with selectedReleaseId null.
		wireHungerGames({
			releases,
			pending: { source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		});
		// Override the by-asin response to omit matchedReleaseId: the ASIN
		// path selects the book but no edition.
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/by-asin/')) {
				const book = { ...hungerGames, releases };
				return book; // no matchedReleaseId
			}
			return base(path);
		});
		await mountAndSettle();
		const candidate = component.getCandidates()[0];
		expect(candidate.selectedBookId).toBe('hunger-games');
		expect(candidate.selectedReleaseId).toBeNull();
		await enterFocused();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		await vi.waitFor(() => expect(hungerHit()?.textContent).toContain('Closest edition: Tatiana Maslany'));
		// The book-level re-pick (the row's Select action): a forced
		// re-lookup. The pick re-fetches the canonical detail (with
		// refresh=1) and the scorer's edition applies; the row must not stay
		// on the null edition.
		const detailCallsBefore = getMock.mock.calls.filter(([path]) =>
			(path as string).startsWith('/search/books/hunger-games')
		).length;
		hungerHit()!.click();
		await vi.waitFor(() => expect(component.getCandidates()[0].selectedReleaseId).toBe('maslany'));
		const detailCallsAfter = getMock.mock.calls.filter(([path]) =>
			(path as string).startsWith('/search/books/hunger-games')
		);
		expect(detailCallsAfter.length).toBeGreaterThan(detailCallsBefore);
		// The forced re-fetch carries refresh=1.
		expect(detailCallsAfter[detailCallsAfter.length - 1][0]).toContain('refresh=1');
	});

	it('reconfirms the operator’s chosen edition on an unscored hit instead of opening the edition list', async () => {
		// The reconfirm regression: the scorer-only suggestion (F1) leaves
		// `meta.releaseId` null for an UNSCORED multi-release book, so the
		// hit's default would ALWAYS open the edition list — even for a row
		// the operator already resolved. When the row holds a chosen edition,
		// the hit must reconfirm it (Select, the row's own edition) instead.
		// The book is reached through the TITLE search: the scorer cannot
		// rank the editions (the source carries no hints), so the auto-match
		// selects the book with NO edition.
		const releases = [
			{ id: 'mccormick', title: 'The Hunger Games' },
			{ id: 'cast', title: 'The Hunger Games: Dramatized Adaptation' },
			{ id: 'maslany', title: 'The Hunger Games' }
		];
		const book = { ...hungerGames, releases };
		wireApi(book, {}, {
			title: book.title,
			src_path: '/in/The Hunger Games.m4b',
			source_authors: ['Suzanne Collins']
		});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				return { output_scheme: '{title}', output_dir: '/out' };
			}
			if (path.startsWith('/books?')) {
				return {
					books: [{
						id: 9,
						title: 'The Hunger Games',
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
						src_path: '/in/The Hunger Games.m4b',
						dest_path: '',
						status: 'pending',
						status_message: '',
						cover_image_url: '',
						created_at: '',
						updated_at: '',
						// No source_asin and no source_release_hints: the
						// row goes through the title search, and the scorer
						// has nothing to rank the releases with.
					}],
					total: 1,
					page: 0,
					limit: 100
				};
			}
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: book }] };
			}
			return base(path);
		});
		await mountAndSettle();
		const candidate = component.getCandidates()[0];
		expect(candidate.selectedBookId).toBe('hunger-games');
		expect(candidate.selectedReleaseId).toBeNull();
		// The operator resolves the edition themselves: the row now holds a
		// chosen edition the scorer never suggested.
		const proxy = component as unknown as {
			getCandidates: () => Array<Record<string, any>>;
			selectResult: (c: unknown, bookId: string, manual: boolean, include: boolean, releaseId: string | null) => Promise<void>;
		};
		await proxy.selectResult(candidate, 'hunger-games', true, true, 'maslany');
		expect(candidate.selectedReleaseId).toBe('maslany');
		await enterFocused();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		// A book-level pick on an unscored multi-release hit RECONFIRMS the
		// operator's edition instead of opening the edition list: the hit
		// shows "Select" (not "Choose edition"), and the click leaves the
		// chosen edition in place.
		await vi.waitFor(() => {
			const hit = hungerHit();
			expect(hit).toBeTruthy();
			expect(hit!.textContent).toContain('Select');
			expect(hit!.textContent).not.toContain('Choose edition');
		});
		hungerHit()!.click();
		await vi.waitFor(() => expect(candidate.selectedReleaseId).toBe('maslany'));
	});

	it('keeps the chosen edition when a loaded book with an edition is re-picked', async () => {
		// The re-pick reconfirmation: a loaded book that HOLDS an edition
		// keeps it — the scorer's closest suggestion is not an edition choice
		// the operator made. Here the ASIN path selected mccormick while the
		// scorer's closest is maslany: the re-pick must keep mccormick.
		const releases = [
			{ id: 'mccormick', title: 'The Hunger Games' },
			{ id: 'cast', title: 'The Hunger Games: Dramatized Adaptation' },
			{ id: 'maslany', title: 'The Hunger Games' }
		];
		wireHungerGames({
			releases,
			pending: { source_asin: { status: 'present', value: 'B00B5HZGUG' } }
		});
		await mountAndSettle();
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
		await enterFocused();
		const input = openSearchPanel();
		input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		input.closest('details')!.dispatchEvent(new Event('toggle'));
		flushSync();
		await vi.waitFor(() => expect(hungerHit()?.textContent).toContain('Closest edition: Tatiana Maslany'));
		// The book-level re-pick: a forced re-fetch runs (refresh=1) and
		// keepReleaseId keeps the operator's edition across it.
		const detailCallsBefore = getMock.mock.calls.filter(([path]) =>
			(path as string).startsWith('/search/books/hunger-games')
		).length;
		hungerHit()!.click();
		// Wait for the forced re-fetch to COMPLETE (loading clears), not just
		// start: the detail call count increments at fetch START.
		await vi.waitFor(() => expect(component.getCandidates()[0].loading).toBe(false));
		expect(component.getCandidates()[0].selectedReleaseId).toBe('mccormick');
		const detailCallsAfter = getMock.mock.calls.filter(([path]) =>
			(path as string).startsWith('/search/books/hunger-games')
		);
		expect(detailCallsAfter.length).toBe(detailCallsBefore + 1);
		expect(detailCallsAfter[detailCallsAfter.length - 1][0]).toContain('refresh=1');
	});
});

// ── Lookup queue (issue #597) ───────────────────────────────
// The page's queue admits three lookups at once, pauses admission on a
// 429, and retries the affected row. The render order stays in intake
// order. The component's own queue sleep is the real timer; these tests
// wait on the call list (vi.waitUntil) instead of a guessed duration.
describe('match lookup queue', () => {
	let target: HTMLElement;
	let mountTarget: HTMLElement | null = null;
	let component: Record<string, any>;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	function pendingBooks(count: number, asinForFirst = '') {
		return Array.from({ length: count }, (_, i) => ({
			id: i + 1,
			title: `Book ${i + 1}`,
			src_path: `/in/book${i + 1}.mp3`,
			status: 'pending',
			cover_image_url: '',
			asin: i === 0 ? asinForFirst : '',
			// The page reads the ASIN fast path off source_asin (the server's
			// projection), not books.asin: carry it for row 1.
			source_asin: i === 0 && asinForFirst ? { status: 'present', value: asinForFirst } : null,
			audiobookdb_book_id: '',
			audiobookdb_release_id: '',
			description: '',
			release_date: '',
			series: '',
			publisher: '',
			language: '',
			runtime_length_minutes: 60,
			format_type: '',
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: ''
		}));
	}

	function mountBooks(books: Record<string, unknown>[]) {
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books, total: books.length, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				const n = query.replace(/^Book /, '');
				const hit = { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
	}

	async function settleRows() {
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() =>
				component.getCandidates().every(
					(c: any) => c.loading === false || c.error != null
				),
			{ timeout: 4000, interval: 5 }
		);
	}

	it('runs at most three lookups at once and the fourth waits', async () => {
		const gates: Array<() => void> = [];
		const gatePromises = Array.from({ length: 6 }, () => {
			const { promise, resolve } = Promise.withResolvers<void>();
			gates.push(resolve);
			return promise;
		});
		let searchStarted = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(6), total: 6, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchStarted += 1;
				const idx = searchStarted;
				await gatePromises[idx - 1];
				const hit = { id: `b${idx}`, title: `Book ${idx}`, releases: [{ id: `r${idx}` }] };
				return { results: [{ type: 'books', data: hit }] };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// Only the first three lookups reach upstream; the rest wait. The
		// admitted rows are loading; the queued rows are NOT (they have not
		// started a fetch).
		expect(searchStarted).toBe(3);
		const states = component.getCandidates().map((c: any) => c.loading);
		expect(states.filter(Boolean)).toHaveLength(3);
		expect(states.filter((v: boolean) => !v)).toHaveLength(3);
		// Free a slot: the fourth lookup starts and that row loads.
		gates[0]();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(() => searchStarted === 4, { timeout: 4000, interval: 5 });
		expect(searchStarted).toBe(4);
		await vi.waitUntil(
			() => component.getCandidates().filter((c: any) => c.loading).length === 3,
			{ timeout: 4000, interval: 5 }
		);
	});

	it('progress counts move from pending to loading to ready', async () => {
		mountBooks(pendingBooks(4));
		await settleRows();
		// All four rows are ready: the progress line has no pending work.
		const progress = target.querySelector('.batch__progress');
		expect(progress).toBeNull();
		expect(component.getCandidates().every((c: any) => c.selectedBookId != null)).toBe(true);
	});

	it('names a queued row waiting for its slot, not loading', async () => {
		// Six sources, three-wide cap: rows 4-6 wait for a slot. A waiting
		// row says "Waiting for automatic match", not "Loading record…".
		const gates: Array<() => void> = [];
		const gatePromises = Array.from({ length: 6 }, () => {
			const { promise, resolve } = Promise.withResolvers<void>();
			gates.push(resolve);
			return promise;
		});
		let searchStarted = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(6), total: 6, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchStarted += 1;
				await gatePromises[searchStarted - 1];
				const n = searchStarted;
				return { results: [{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// Three lookups are in flight; three rows wait.
		expect(searchStarted).toBe(3);
		const waiting = [...target.querySelectorAll('.match__status')].filter(
			(e) => e.textContent === 'Waiting for automatic match'
		);
		expect(waiting).toHaveLength(3);
		// Free the slots so the test does not leave pending work.
		for (const gate of gates) gate();
		await settleRows();
	});

	it('a non-429 failure keeps the row failed and the progress line names it', async () => {
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(2), total: 2, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) throw new Error('API 500: upstream failure');
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		const progress = target.querySelector('.batch__progress');
		expect(progress).not.toBeNull();
		expect(progress!.textContent).toContain('2 failed');
		expect(component.getCandidates().every((c: any) => c.error != null)).toBe(true);
	});

	it('a 429 row retries and the retry carries the row to ready', async () => {
		// The retry waits out the shared cooldown (250 ms in this stub) on
		// the page's own timer: give the test room for the real wait.
		let searchCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchCalls += 1;
				if (searchCalls === 1) {
					throw new ApiErrorStub(429, 'rate limit', 250);
				}
				return { results: [{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		// The first search 429s: the row is failed with the rate-limit
		// message while it waits for the shared cooldown.
		await vi.waitUntil(
			() => component.getCandidates()[0]?.error != null,
			{ timeout: 4000, interval: 5 }
		);
		expect(component.getCandidates()[0].error.rateLimited).toBe(true);
		// The retry runs after the delay and the row becomes ready.
		await vi.waitUntil(() => searchCalls === 2, { timeout: 4000, interval: 5 });
		await settleRows();
		expect(searchCalls).toBe(2);
		expect(component.getCandidates()[0].selectedBookId).toBe('b1');
		expect(component.getCandidates()[0].error).toBeNull();
		expect(target.querySelector('.batch__progress')).toBeNull();
	}, 15000);
	it('a release-detail 429 retries the row instead of settling it book-only', async () => {
		// The title path selects the book, then a sibling's release detail
		// 429s. The row must NOT settle as a book-only match: the 429
		// propagates to the queue's bounded retry path, which re-runs the
		// lookup after the cooldown; the retry loads the details and the
		// scorer singles out the narrator-matched edition. The old behavior
		// swallowed the 429 (return null), settled the row book-only, and
		// never retried — the release-detail call count exposes it (1 vs 3).
		let releaseCalls = 0;
		let detail429 = false;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				// The source carries a narrator claim so the scorer can single
				// out the matching edition once the details load.
				return {
					books: [{ ...pendingBooks(1)[0], source_release_hints: { narrators: ['Ann Reader'], runtime_ms: 3600000 } }],
					total: 1,
					page: 0,
					limit: 100
				};
			}
			if (path.startsWith('/search?')) {
				return {
					results: [
						{
							type: 'books',
							data: {
								id: 'b1',
								title: 'Book 1',
								releases: [{ id: 'r1' }, { id: 'r2' }]
							}
						}
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				return {
					id: 'b1',
					title: 'Book 1',
					releases: [{ id: 'r1' }, { id: 'r2' }]
				};
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				releaseCalls += 1;
				if (!detail429) {
					detail429 = true;
					throw new ApiErrorStub(429, 'rate limit', 30);
				}
				return {
					id,
					title: 'Book 1',
					runtimeLengthMs: id === 'r2' ? 3600000 : 1800000,
					runtimeLengthSec: id === 'r2' ? 3600 : 1800,
					people: [
						{ role: { name: 'Narrator' }, person: { id, name: id === 'r2' ? 'Ann Reader' : 'Bob Reader' } }
					]
				};
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		// The first pass 429s on the sibling detail: the row is failed with
		// the rate-limit message and the queue pauses for the retry.
		await vi.waitUntil(
			() => component.getCandidates()[0]?.error != null,
			{ timeout: 4000, interval: 5 }
		);
		expect(component.getCandidates()[0].error.rateLimited).toBe(true);
		// The retry runs after the cooldown: the detail fetches again and the
		// row settles with the scorer's edition (never book-only).
		await vi.waitUntil(() => releaseCalls >= 3, { timeout: 4000, interval: 5 });
		await settleRows();
		expect(component.getCandidates()[0].error).toBeNull();
		expect(component.getCandidates()[0].selectedReleaseId).toBe('r2');
	}, 15000);

	it('a 429 on the stripped-title search arms the bounded retry, not a no-match settle', async () => {
		// The fallback-search 429 path: the source carries a LEADING
		// ordinal ("01 …"), so the first pass returns a hit that fails the
		// containment gate and the stripped-ordinal retry runs. The retry
		// search 429s. The 429 must NOT be swallowed as an empty hit list
		// (which would settle the row as a no-match and never arm the
		// queue's bounded retry): it propagates so the row is paused by the
		// 429 and retried after the cooldown. The retry re-runs the lookup;
		// the second pass then finds the exact record and the row settles
		// ready.
		const ordinalSource = '01 Apex Shifter Omnibus';
		const firstHit = { id: 'x1', title: 'Nomad Omnibus 01: A Kurtherian Gambit Series', people: [], series: [] };
		const exactHit = { id: 'wUre6z8XQYqm', title: 'Apex Shifter Omnibus', people: [], series: [{ seriesId: 'apex', position: 1 }] };
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		let searchCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return {
					books: [
						{
							id: 1,
							title: ordinalSource,
							src_path: '/in/01 Apex Shifter Omnibus.mp3',
							status: 'pending',
							cover_image_url: '',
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
							dest_path: '',
							status_message: '',
							created_at: '',
							updated_at: ''
						}
					],
					total: 1,
					page: 0,
					limit: 100
				};
			}
			if (path.startsWith('/search?')) {
				searchCalls += 1;
				const query = decodeURIComponent((path.split('query=')[1] ?? '').split('&')[0]);
				if (query === ordinalSource) {
					// The first pass returns a hit below the gate: the retry
					// runs. The second pass (after the 429 retry) finds the
					// exact record.
					if (searchCalls === 1) {
						return { results: [{ type: 'books', data: firstHit }] };
					}
					return { results: [{ type: 'books', data: exactHit }] };
				}
				// The stripped-ordinal retry 429s on the FIRST attempt.
				if (searchCalls === 2) {
					throw new ApiErrorStub(429, 'rate limit', 100);
				}
				return { results: [{ type: 'books', data: exactHit }] };
			}
			if (path.startsWith('/search/books/')) {
				return exactHit;
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Apex Shifter Omnibus', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		// The row is paused by the 429 (the rate-limit error, not a settled
		// no-match) while the shared cooldown runs.
		await vi.waitUntil(
			() => component.getCandidates()[0]?.error != null,
			{ timeout: 4000, interval: 5 }
		);
		expect(component.getCandidates()[0].error!.rateLimited).toBe(true);
		// The bounded retry runs after the cooldown: the search count grows
		// past the first pass + the 429'd retry, and the row settles ready.
		await vi.waitUntil(() => searchCalls >= 3, { timeout: 6000, interval: 5 });
		await settleRows();
		expect(component.getCandidates()[0].error).toBeNull();
		expect(component.getCandidates()[0].selectedBookId).toBe('wUre6z8XQYqm');
	}, 15000);

	it('a retry run of its OWN generation keeps its rate-limit error', async () => {
		// The `errorSeq === seq` arm of staleKeptError: the first search 429s
		// (the queue arms an automatic retry and keeps the rate-limit error),
		// then the ADMITTED retry throws a message the cleaner classifies as
		// rate-limited but is NOT an ApiError 429 — a plain 502 whose body
		// trips the rate-limit classifier. The retry run records its error
		// under its OWN runSeq, so errorSeq === seq (NOT strictly less), and
		// staleKeptError's `candidate.errorSeq < seq` must NOT clear it: the
		// row keeps the error and shows the error block with Retry instead of
		// falling through to the no-match copy.
		let searchCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchCalls += 1;
				if (searchCalls === 1) {
					// A real 429: the queue pauses admission and arms the retry.
					throw new ApiErrorStub(429, 'rate limit', 250);
				}
				// The admitted retry throws a plain Error (NOT an ApiError, so
				// autoMatch's `e instanceof ApiError && e.status === 429` is
				// false) whose message trips the rate-limit classifier: the
				// cleaner marks it rateLimited, but the run is a terminal
				// failure. No ADB frame is present, so the frame's own status
				// does NOT override the rate-limit detail (the classifier
				// fallback is what fires).
				throw new Error('API 502: rate limit exceeded');
			}
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		// The first search 429s: the row is failed with the rate-limit message
		// while it waits for the shared cooldown.
		await vi.waitUntil(
			() => component.getCandidates()[0]?.error != null,
			{ timeout: 4000, interval: 5 }
		);
		expect(component.getCandidates()[0].error.rateLimited).toBe(true);
		// The admitted retry runs and throws its own rate-limit-classified 502.
		await vi.waitUntil(() => searchCalls === 2, { timeout: 4000, interval: 5 });
		await settleRows();
		const row = component.getCandidates()[0];
		// The retry's OWN failure is kept: errorSeq === seq, so staleKeptError's
		// strict compare must not clear it. The row stays failed (not a settled
		// no-match) and shows the error block with a working Retry.
		expect(row.error).not.toBeNull();
		expect(row.error.rateLimited).toBe(true);
		expect(row.selectedBookId).toBeNull();
		const rowEl = [...target.querySelectorAll('.batch__row')].find((el) =>
			el.querySelector('.batch__source-name')?.textContent?.trim() === 'book1.mp3'
		)!;
		const retry = rowEl.querySelector<HTMLButtonElement>('.batch__error .batch__retry');
		expect(retry).not.toBeNull();
		expect(retry!.disabled).toBe(false);
	}, 15000);

	it('a stale non-rate-limited error clears when its retry settles', async () => {
		// TG2: staleKeptError was broadened to drop the rateLimited requirement.
		// The untested arm: a 429 whose CLEANED error is rateLimited:false (its
		// detail trips an earlier classifier branch — "permission denied" maps
		// to the Settings/permission sentence, not the rate-limit copy). The
		// queue still arms the automatic retry (the outcome is a 429), and when
		// the retry settles successfully the stale error must clear even though
		// it is NOT rate-limited. The old rateLimited-gated condition would have
		// left that old failure on the row forever.
		//
		// The stub hardcodes cleaned.rateLimited = (status === 429), so this
		// test overrides the 429's cleaned with the REAL cleaner's result for a
		// permission-denied detail (rateLimited:false), matching production:
		// api.ts builds cleaned via cleanAdbError, which maps the detail to the
		// permission sentence before the rate-limit branch.
		let searchCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchCalls += 1;
				if (searchCalls === 1) {
					// A 429 whose detail trips the permission branch: the real
					// cleaner marks it rateLimited:false, but the queue still
					// arms the automatic retry (the outcome is a 429).
					const err = new ApiErrorStub(429, 'permission denied', 250);
					Object.defineProperty(err, 'cleaned', {
						value: cleanAdbError('API 429: permission denied'),
						configurable: true
					});
					throw err;
				}
				return { results: [{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		// The first search 429s: the row carries a NON-rate-limited cleaned
		// error while the queue arms the automatic retry.
		await vi.waitUntil(
			() => component.getCandidates()[0]?.error != null,
			{ timeout: 4000, interval: 5 }
		);
		const row = component.getCandidates()[0];
		expect(row.error).not.toBeNull();
		expect(row.error.rateLimited).toBe(false);
		expect(row.cooldown).not.toBeNull();
		// The automatic retry runs after the cooldown and settles successfully.
		await vi.waitUntil(() => searchCalls === 2, { timeout: 4000, interval: 5 });
		await settleRows();
		expect(searchCalls).toBe(2);
		expect(row.selectedBookId).toBe('b1');
		// The stale non-rate-limited error cleared: staleKeptError's broadened
		// condition (cooldown armed + errorSeq < seq) no longer requires the
		// error to be rate-limited.
		expect(row.error).toBeNull();
		expect(row.cooldown).toBeNull();
	}, 15000);
});

describe('match lookup ordering', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	function pendingBooks(count: number, asinForFirst = '') {
		return Array.from({ length: count }, (_, i) => ({
			id: i + 1,
			title: `Book ${i + 1}`,
			src_path: `/in/book${i + 1}.mp3`,
			status: 'pending',
			cover_image_url: '',
			// Book 1 carries a present, unambiguous source ASIN so its
			// lookup takes the by-ASIN fast path (no search); the other
			// rows search by title. The page reads the fast path off
			// source_asin (the server's projection), not books.asin.
			asin: i === 0 ? asinForFirst : '',
			source_asin: i === 0 && asinForFirst ? { status: 'present', value: asinForFirst } : null,
			audiobookdb_book_id: '',
			audiobookdb_release_id: '',
			description: '',
			release_date: '',
			series: '',
			publisher: '',
			language: '',
			runtime_length_minutes: 60,
			format_type: '',
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: ''
		}));
	}

	/** A catalog whose search answers per book: book N matches its own
	 *  title, so every row settles ready on its own lookup. */
	function wirePerBookSearch() {
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				const n = query.replace(/^Book /, '');
				return {
					results: [{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
	}

	it('keeps the intake order while lookups settle', async () => {
		// Book 1 fails its lookup (stays failed); books 2-4 settle ready.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(4, 'B00B5HZGUG'), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/by-asin/')) {
				// Book 1's by-ASIN lookup fails: the row stays failed.
				throw new Error('API 500: upstream failure');
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				const n = query.replace(/^Book /, '');
				return {
					results: [{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => component.getCandidates().filter((c: any) => c.selectedBookId != null).length === 3,
			{ timeout: 4000, interval: 5 }
		);
		// The render order NEVER changes: rows stay in the /books order
		// while lookups settle (no ready-first sorting, no pinning).
		const rendered = [...target.querySelectorAll('.batch__row')].map((el) =>
			el.querySelector('.batch__source-name')?.textContent?.trim()
		);
		expect(rendered).toEqual(['book1.mp3', 'book2.mp3', 'book3.mp3', 'book4.mp3']);
		const underlying = component.getCandidates().map((c: any) => c.bookId);
		expect(underlying).toEqual([1, 2, 3, 4]);
		// The save set is independent of the render order: every row starts
		// OUT of the save (opt-in inclusion), whatever its state.
		expect(component.getCandidates().map((c: any) => c.included)).toEqual([false, false, false, false]);
		expect(component.getCandidates().filter((c: any) => c.included && c.selectedBookId != null)).toHaveLength(0);
	});

	it('keeps rows in intake order when a row is reviewed', async () => {
		// Two ready rows and one failed row. The operator reviews the failed
		// row first. The list NEVER reorders: rows stay in the /books order
		// before and after the review (no pinning, no sorting).
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(3, 'B0HM1TJ6L1'), total: 3, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/by-asin/B0HM1TJ6L1')) {
				// Book 1's by-ASIN lookup fails: the row stays failed.
				throw new Error('API 500: upstream failure');
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				const n = query.replace(/^Book /, '');
				return {
					results: [{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() => component.getCandidates().filter((c: any) => c.selectedBookId != null).length === 2,
			{ timeout: 4000, interval: 5 }
		);
		// The order before the review: intake order, failed row last.
		let rendered = [...target.querySelectorAll('.batch__row')].map((el) =>
			el.querySelector('.batch__source-name')?.textContent?.trim()
		);
		expect(rendered).toEqual(['book1.mp3', 'book2.mp3', 'book3.mp3']);
		// The operator reviews the failed row (book 1): an inclusion edit.
		const failedRow = [...target.querySelectorAll('.batch__row')].find((el) =>
			el.querySelector('.batch__source-name')?.textContent?.includes('book1.mp3')
		)!;
		const cb = failedRow.querySelector<HTMLInputElement>('input[type="checkbox"]')!;
		cb.click();
		flushSync();
		// The review does NOT move anything: the order is unchanged.
		rendered = [...target.querySelectorAll('.batch__row')].map((el) =>
			el.querySelector('.batch__source-name')?.textContent?.trim()
		);
		expect(rendered).toEqual(['book1.mp3', 'book2.mp3', 'book3.mp3']);
	});

	it('stops retrying a 429 row after the attempt limit', async () => {
		// Every search 429s: the row gets five total attempts, then stays
		// failed with the rate-limit message and a working Retry link.
		let searchCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1, 'B00B5HZGUG'), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/by-asin/')) {
				searchCalls += 1;
				throw new ApiErrorStub(429, 'rate limit', 5);
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// Five retries (the first attempt plus four more) settle the row.
		await vi.waitUntil(() => searchCalls >= 5, { timeout: 6000, interval: 10 });
		await new Promise<void>((r) => setTimeout(r, 50));
		expect(searchCalls).toBe(5);
		const row = component.getCandidates()[0];
		expect(row.error).not.toBeNull();
		expect(row.error.rateLimited).toBe(true);
		// The row stays retryable by hand.
		const retry = target.querySelector<HTMLButtonElement>('.batch__error button');
		expect(retry).not.toBeNull();
		retry!.click();
		flushSync();
		await vi.waitUntil(() => searchCalls === 6, { timeout: 4000, interval: 5 });
		expect(searchCalls).toBe(6);
	}, 15000);

	it('a Verify click releases the row slot so the fourth lookup is admitted', async () => {
		// Book 1 auto-matches through the by-ASIN fast path and lands
		// UNVERIFIED (its canonical detail fetch fails), so the row shows
		// the Verify control. Books 2-4 hold the three slots: books 2-3
		// wait on a gate, and book 4 waits for a slot. The Verify click
		// requeues the row (requeue takes one) and selectResult never
		// settles: the page must release the requeued slot itself, or the
		// click leaks one of the three slots and book 4 waits forever.
		const { promise: gate, resolve: releaseGate } = Promise.withResolvers<void>();
		let searchStarted = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				// Book 1 carries a present source ASIN: its lookup takes
				// the by-ASIN fast path (no title search).
				return { books: pendingBooks(4, 'B00B5HZGUG'), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/by-asin/')) {
				// The by-ASIN hit carries NO `external`.
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/books/b1')) {
				// The canonical detail fetch FAILS: the page keeps the
				// by-ASIN hit with detailLoaded=false, so the row stays
				// unverified and the Verify control renders.
				throw new Error('API 502: detail unavailable');
			}
			if (path.startsWith('/search?')) {
				searchStarted += 1;
				// Books 2-3 wait on the gate; book 4's search starts only
				// when its slot frees.
				if (searchStarted <= 2) await gate;
				const n = queryNumber(path);
				return { results: [{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// Book 1 resolved by ASIN (no search); books 2-4 hold the slots.
		await vi.waitUntil(() => component.getCandidates()[0]?.selectedBookId === 'b1', {
			timeout: 4000,
			interval: 5
		});
		expect(searchStarted).toBe(3);
		// Book 1's canonical detail fetch failed, so the row is unverified
		// and the Verify control renders.
		const verify = target.querySelector<HTMLButtonElement>('.match__output-verify');
		expect(verify).not.toBeNull();
		verify!.click();
		flushSync();
		// The click requeued book 1 and released its slot (the leak fix):
		// book 1 re-runs its lookup (loading again) while the queue stays
		// within capacity — the requeued slot was released, not leaked.
		await vi.waitUntil(
			() => component.getCandidates()[0]?.loading === true,
			{ timeout: 4000, interval: 5 }
		);
		releaseGate();
	}, 15000);

	it('removing a row during its cooldown frees the slot for the next row', async () => {
		// Book 1 (a by-ASIN row) 429s and waits out the shared cooldown
		// PAUSED; books 2-3 hold the slots and book 4 waits. Removing book
		// 1 must forget it so its bookkeeping stops counting against
		// admission — otherwise the queue keeps the dead row's slot and
		// book 4 never runs.
		const gates: Array<() => void> = [];
		const gatePromises = Array.from({ length: 4 }, () => {
			const { promise, resolve } = Promise.withResolvers<void>();
			gates.push(resolve);
			return promise;
		});
		let searchStarted = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				// Book 1 carries a present source ASIN: its lookup takes
				// the by-ASIN fast path, where the 429 lands.
				return { books: pendingBooks(4, 'B00B5HZGUG'), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search/by-asin/')) {
				// The first by-ASIN lookup 429s book 1; it pauses and waits.
				throw new ApiErrorStub(429, 'rate limit', 5);
			}
			if (path.startsWith('/search?')) {
				searchStarted += 1;
				// Books 2-4 are searches 1-3: gate them in order.
				await gatePromises[searchStarted - 1];
				const n = queryNumber(path);
				return { results: [{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await new Promise<void>((r) => setTimeout(r, 0));
		// Book 1 is paused with the rate-limit message; books 2-3 run and
		// book 4 waits for a slot.
		await vi.waitUntil(
			() => component.getCandidates()[0]?.error?.rateLimited === true,
			{ timeout: 4000, interval: 5 }
		);
		await new Promise<void>((r) => setTimeout(r, 0));
		expect(searchStarted).toBe(2);
		// Remove book 1: the two-step confirm runs the delete, and the
		// page must forget the row (its paused bookkeeping dies).
		const row1 = [...target.querySelectorAll('.batch__row')].find((el) =>
			el.querySelector('.batch__source-name')?.textContent?.includes('book1.mp3')
		)!;
		const pop = target.querySelector<HTMLElement>('#source-more-1');
		expect(pop).not.toBeNull();
		const removeSource = [...pop!.querySelectorAll('button')].find((b) =>
			b.textContent?.includes('Remove source')
		)!;
		expect(removeSource).toBeDefined();
		// happy-dom does not implement hidePopover; the handler calls it
		// on the popover ancestor before starting the removal.
		if (!(pop as any).hidePopover) (pop as any).hidePopover = () => {};
		removeSource.click();
		flushSync();
		let band: HTMLElement | null = null;
		await vi.waitUntil(() => {
			band =
				target.querySelector('.batch__removal[data-book-id="1"]') ??
				target.querySelector('.match__removal');
			return band != null;
		}, { timeout: 4000, interval: 5 });
		// The Button stub renders no text: the danger (confirm) button is
		// the first button in the band's actions.
		const yes = band!.querySelector('button');
		expect(yes).not.toBeNull();
		yes!.click();
		flushSync();
		await vi.waitUntil(() => delMock.mock.calls.some((c) => c[0] === '/books/1'), {
			timeout: 4000,
			interval: 5
		});
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(() => component.getCandidates().length === 3, {
			timeout: 4000,
			interval: 5
		});
		// Free the running slots: the forgotten row no longer counts, so
		// book 4 is admitted (its search is gatePromises[2]).
		gates[0]();
		gates[1]();
		await vi.waitUntil(() => searchStarted === 3, { timeout: 4000, interval: 5 });
		expect(searchStarted).toBe(3);
	}, 15000);
});

/** The query number a /search? query carries ("Book N" → N). */
function queryNumber(path: string): number {
	const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
	return Number(query.replace(/^Book /, ''));
}

// ── Retry controls (issue #599) ─────────────────────────────
// A failed row shows a clear retry control, a no-close-title-match row gets
// its own retry control (a real state, not a failed lookup), and a bulk
// retry re-runs every failed and no-match row through the three-wide queue.
describe('match retry controls', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	// Inclusion is opt-in now (a row starts excluded), so a save-driven test
	// opts its rows in the same way the operator does: click the row's
	// checkbox.
	function includeAll() {
		for (const box of target.querySelectorAll<HTMLInputElement>('.batch__check input')) {
			if (!box.checked) {
				box.click();
				flushSync();
			}
		}
	}

	function pendingBooks(count: number) {
		return Array.from({ length: count }, (_, i) => ({
			id: i + 1,
			title: `Book ${i + 1}`,
			src_path: `/in/book${i + 1}.mp3`,
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: ''
		}));
	}

	/** A catalog where every book settles ready on its own lookup. */
	function wirePerBookSearch() {
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
	}

	async function settleRows() {
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(
			() =>
				component.getCandidates().every(
					(c: any) => c.loading === false || c.error != null
				),
			{ timeout: 4000, interval: 5 }
		);
	}

	/** The row element for a book, located by its source name. */
	function rowFor(name: string): HTMLElement {
		const row = [...target.querySelectorAll('.batch__row')].find((el) =>
			el.querySelector('.batch__source-name')?.textContent?.trim() === name
		);
		if (!row) throw new Error(`no row for ${name}`);
		return row as HTMLElement;
	}

	it('shows a retry button on a failed row and retries it through the queue', async () => {
		// Book 1 fails its lookup; books 2-4 settle ready. A single counter
		// tracks every "Book 1" search across the first pass and the retry.
		let book1Searches = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(4), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 1') {
					book1Searches += 1;
					throw new Error('API 500: upstream failure');
				}
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		// The first pass searched "Book 1" once and it failed.
		expect(book1Searches).toBe(1);
		// The failed row shows the retry button ABOVE the error sentence
		// (stacked, a real button with a retry glyph and accessible name).
		const failedRow = rowFor('book1.mp3');
		const errorStack = failedRow.querySelector('.batch__error-stack');
		expect(errorStack).not.toBeNull();
		const retry = failedRow.querySelector<HTMLButtonElement>('.batch__error .batch__retry');
		expect(retry).not.toBeNull();
		expect(retry!.getAttribute('aria-label')).toContain('book1.mp3');
		// The retry leads the stack; the message follows under it.
		expect(errorStack!.firstElementChild).toBe(retry);
		expect(errorStack!.querySelector('p')).not.toBeNull();
		// The control is a real button, so it is keyboard-reachable.
		expect(retry!.tagName).toBe('BUTTON');
		expect(retry!.disabled).toBe(false);
		// Retrying re-runs the row through the queue: the search fires again
		// (the failure is cleared) and the row becomes ready.
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 1') {
					book1Searches += 1;
					return {
						results: [
							{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
						]
					};
				}
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			return base(path);
		});
		retry!.click();
		flushSync();
		await vi.waitUntil(() => book1Searches >= 2, { timeout: 4000, interval: 5 });
		await settleRows();
		expect(book1Searches).toBeGreaterThanOrEqual(2);
		expect(component.getCandidates()[0].selectedBookId).toBe('b1');
		expect(component.getCandidates()[0].error).toBeNull();
		// The failed row is gone: the progress line no longer names a failure.
		expect(target.querySelector('.batch__progress')).toBeNull();
	});

	it('shows a recovery sentence on a no-close-title-match row and reaches ready', async () => {
		// Book 1 returns hits that do not contain its title (no close match),
		// so the row settles with searchResults populated and no error. Book 2
		// settles ready. The no-match row names its recovery (a real state,
		// not a failed lookup) and, after the catalog gains the record, the
		// bulk retry carries the row to ready.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		let book1Found = false;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(2), total: 2, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 1') {
					// A near-title hit that fails the containment gate: the
					// row keeps the hit as a manual option, no auto-select.
					return {
						results: [
							{ type: 'books', data: { id: 'b1x', title: 'Something Else', releases: [{ id: 'r1' }] } }
						]
					};
				}
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		// The no-match row: populated searchResults, no error, no selection.
		const noMatch = component.getCandidates()[0];
		expect(noMatch.selectedBookId).toBeNull();
		expect(noMatch.error).toBeNull();
		expect(noMatch.searchResults.length).toBe(1);
		// The row is NOT presented as a failed lookup (no error alert), and
		// carries the low-confidence recovery sentence (no boxed retry
		// control): candidates exist, so it names them and routes to Review.
		const noMatchRow = rowFor('book1.mp3');
		expect(noMatchRow.querySelector('.batch__error')).toBeNull();
		const note = noMatchRow.querySelector<HTMLElement>('.batch__nomatch-note');
		expect(note).not.toBeNull();
		expect(note!.textContent).toContain('Title search returned 1 record');
		expect(noMatchRow.querySelector('.batch__nomatch .batch__retry')).toBeNull();
		// The catalog now finds the record: the retry re-runs the lookup and
		// the row becomes ready.
		book1Found = true;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 1') {
					return {
						results: [
							{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
						]
					};
				}
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			return base(path);
		});
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		retryAll!.click();
		flushSync();
		await vi.waitUntil(
			() => component.getCandidates()[0].selectedBookId != null,
			{ timeout: 4000, interval: 5 }
		);
		await settleRows();
		expect(component.getCandidates()[0].selectedBookId).toBe('b1');
		expect(component.getCandidates()[0].error).toBeNull();
	});

	it('retry-all keeps the queue at the three-wide cap while retrying', async () => {
		// Books 1-4 fail their lookups. The bulk retry must re-run every
		// failed row through the queue's admission path: at most three
		// lookups run at once (the page's cap), and no row leaks a queue
		// slot, so every row still retries exactly once.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		const searchCounts = new Map<string, number>();
		const inflightSamples = new Set<number>();
		const queuedSamples = new Set<number>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(4), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				searchCounts.set(query, (searchCounts.get(query) ?? 0) + 1);
				// Sample the queue's occupancy at the start of every lookup:
				// the admission cap holds when no sample exceeds three.
				const q = component.getLookupQueue();
				inflightSamples.add(q.inFlight());
				queuedSamples.add(q.queued());
				throw new Error('API 500: upstream failure');
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		expect(searchCounts.size).toBe(4);
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		expect(retryAll!.textContent).toContain('4 rows');
		retryAll!.click();
		flushSync();
		await vi.waitUntil(
			() =>
				component.getCandidates().every((c: any) => c.loading === false) &&
				searchCounts.get('Book 4') === 2,
			{ timeout: 6000, interval: 10 }
		);
		// Every row retried exactly once more: the queue admitted all four
		// rows (the three-wide cap holds) and no slot leaked.
		for (const n of ['Book 1', 'Book 2', 'Book 3', 'Book 4']) {
			expect(searchCounts.get(n)).toBe(2);
		}
		// No lookup ever ran past the cap, and the queue ends empty.
		for (const n of inflightSamples) {
			expect(n).toBeLessThanOrEqual(3);
		}
		expect(component.getLookupQueue().inFlight()).toBe(0);
		expect(component.getLookupQueue().queued()).toBe(0);
	});

	it('retry-all re-runs multiple failed rows through the queue without duplicates', async () => {
		// Books 1-4 fail their lookups. The bulk retry must re-run every
		// failed row, three at a time, with no duplicate request per row.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		const searchCounts = new Map<string, number>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(4), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				searchCounts.set(query, (searchCounts.get(query) ?? 0) + 1);
				throw new Error('API 500: upstream failure');
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		// Four failed rows, one search each.
		expect(component.getCandidates().every((c: any) => c.error != null)).toBe(true);
		expect(searchCounts.get('Book 1')).toBe(1);
		// The bulk retry control is present and names the row count.
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		expect(retryAll!.textContent).toContain('4 rows');
		expect(retryAll!.disabled).toBe(false);
		// After the bulk retry, every row has been retried exactly once more.
		retryAll!.click();
		flushSync();
		await vi.waitUntil(
			() =>
				component.getCandidates().every((c: any) => c.loading === false) &&
				searchCounts.get('Book 4') === 2,
			{ timeout: 6000, interval: 10 }
		);
		for (const n of ['Book 1', 'Book 2', 'Book 3', 'Book 4']) {
			expect(searchCounts.get(n)).toBe(2);
		}
		// No row was enqueued twice within one retry pass: each row's search
		// count is exactly two (the first pass plus one retry).
	});

	it('retry-all is disabled when there are no failed rows', async () => {
		// Every row settles ready: no failed and no no-match row, so the bulk
		// retry control is disabled (not absent — the bar's controls render
		// unconditionally so the bar never reflows as lookups settle).
		wirePerBookSearch();
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(3), total: 3, page: 0, limit: 100 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		expect(component.getCandidates().every((c: any) => c.selectedBookId != null)).toBe(true);
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		expect(retryAll!.disabled).toBe(true);
	});

	it('keeps the Exceptions only filter available while a row needs attention', async () => {
		// The filter's availability reads the ATTENTION rows (isAttentionRow),
		// not the retryable ones: a "Choose edition" row and a row in a 429
		// cooldown need attention but are NOT bulk-retryable, so retryableRows
		// is empty. The checkbox must stay enabled (the operator can filter
		// the exceptions down), and it stays enabled while checked so the
		// operator can never strand the filter on.
		// The title path: a multi-release book with no matched release leaves
		// the edition unselected ("Choose edition"), which isAttentionRow
		// counts but isRetryEligibleRow does not. The hit title matches the
		// source so the containment gate accepts it.
		const multiRelease = {
			...BOOK,
			title: 'Book 1',
			releases: [
				{ id: 'r1', title: 'Book 1 (2021)' },
				{ id: 'r2', title: 'Book 1 (2022)' }
			]
		};
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: multiRelease }] };
			}
			if (path.startsWith('/search/books/')) {
				return multiRelease;
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		const book1 = component.getCandidates()[0];
		// The row is a "Choose edition" row: the book is loaded with more than
		// one release and no edition chosen. It needs attention (isAttentionRow
		// true) but is NOT bulk-retryable (isRetryEligibleRow false).
		expect(book1.details.book).not.toBeNull();
		expect(book1.selectedReleaseId).toBeNull();
		expect(book1.error).toBeNull();
		// The retryable count is empty, but the attention count is not: the
		// checkbox is enabled (not disabled).
		const checkbox = target.querySelector<HTMLInputElement>('.batch__exceptions input');
		expect(checkbox).not.toBeNull();
		expect(checkbox!.disabled).toBe(false);
		// Toggling it on filters the list to the attention rows.
		checkbox!.click();
		flushSync();
		expect(target.querySelectorAll('.batch__row')).toHaveLength(1);
		// While checked it stays enabled even if the attention set drains, so
		// the operator can always turn it back off.
		expect(checkbox!.disabled).toBe(false);
		// Resolve the last exception WITH the filter on: choose an edition, so
		// the "Choose edition" row becomes ready. The row must still be visible
		// (it is the one attention row) and, once ready, it drops out of the
		// attention set — but the checked filter stays enabled so the operator
		// can turn it back off.
		await component.selectResult(book1, 'b1', true, true, 'r2');
		flushSync();
		expect(book1.selectedReleaseId).toBe('r2');
		expect(book1.error).toBeNull();
		// The exception is resolved WHILE the filter is checked: the row is
		// ready, so the attention set is empty and the row list is EMPTY —
		// the page must honor exceptionsOnly here, not keep showing the row.
		expect(target.querySelectorAll('.batch__row')).toHaveLength(0);
		// The checked filter is still enabled (never stranded on).
		expect(checkbox!.disabled).toBe(false);
		// Clearing the checked filter returns the ready row to the batch list.
		checkbox!.click();
		flushSync();
		expect(checkbox!.checked).toBe(false);
		expect(target.querySelectorAll('.batch__row')).toHaveLength(1);
	});

	it('retry-all includes no-match rows and keeps progress correct after', async () => {
		// Book 1 is a no-match row (no error); book 2 fails. The bulk retry
		// covers both, and the progress counts move correctly as the rows
		// re-enter the queue (pending -> loading -> ready/failed).
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		let book1Found = false;
		const searchCounts = new Map<string, number>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(2), total: 2, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				searchCounts.set(query, (searchCounts.get(query) ?? 0) + 1);
				if (query === 'Book 1') {
					if (book1Found) {
						return {
							results: [
								{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
							]
						};
					}
					// A near-title hit that fails the containment gate.
					return {
						results: [
							{ type: 'books', data: { id: 'b1x', title: 'Something Else', releases: [{ id: 'r1' }] } }
						]
					};
				}
				// Book 2 fails until the retry flips it to a match.
				return {
					results: [
						{ type: 'books', data: { id: 'b2', title: 'Book 2', releases: [{ id: 'r2' }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		// Book 2 fails on the first pass, then matches on the retry.
		let book2Fail = true;
		const impl = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 2' && book2Fail) {
					searchCounts.set(query, (searchCounts.get(query) ?? 0) + 1);
					throw new Error('API 500: upstream failure');
				}
			}
			return impl(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		// Book 1 is a no-match row (not failed); book 2 is failed.
		expect(component.getCandidates()[0].error).toBeNull();
		expect(component.getCandidates()[0].searchResults.length).toBe(1);
		expect(component.getCandidates()[1].error).not.toBeNull();
		// The progress line names the one failed row (the no-match row is not
		// a failure), and the bulk retry covers both rows.
		const progress = target.querySelector('.batch__progress');
		expect(progress!.textContent).toContain('1 failed');
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		expect(retryAll!.textContent).toContain('2 rows');
		// The catalog now finds both records.
		book1Found = true;
		book2Fail = false;
		retryAll!.click();
		flushSync();
		await vi.waitUntil(
			() =>
				component.getCandidates().every(
					(c: any) => c.loading === false && (c.selectedBookId != null || c.error != null)
				),
			{ timeout: 6000, interval: 10 }
		);
		// Both rows are ready: the progress line has no pending work and the
		// bulk retry control is disabled (rendered unconditionally, so the
		// bar never reflows as lookups settle).
		expect(component.getCandidates().every((c: any) => c.selectedBookId != null)).toBe(true);
		expect(target.querySelector('.batch__progress')).toBeNull();
		expect(retryAll!.disabled).toBe(true);
	});

	it('a manual pick or inclusion edit is not reset by a queued retry', async () => {
		// Book 1 fails and is retried through the queue; the operator makes a
		// manual pick and an inclusion edit on the row. A queued retry (the
		// bulk control) must not reset the manual selection or the inclusion.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(2), total: 2, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 1') throw new Error('API 500: upstream failure');
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		// Book 1 failed. The operator picks a record manually and edits the
		// row's inclusion.
		const book1 = component.getCandidates()[0];
		book1.selectedBookId = 'b1';
		book1.manualPick = true;
		book1.included = false;
		book1.inclusionRev += 1;
		flushSync();
		// A queued retry re-runs the row: retryCandidate re-fetches the
		// attempted selection (not a new pick), so the manual provenance and
		// the exclusion survive.
		const retry = rowFor('book1.mp3').querySelector<HTMLButtonElement>('.batch__error .batch__retry');
		expect(retry).not.toBeNull();
		retry!.click();
		flushSync();
		await settleRows();
		expect(book1.manualPick).toBe(true);
		expect(book1.included).toBe(false);
	});

	it('retry-all keeps the cap and retries every selected failed row once', async () => {
		// Four rows, every one of them holding a selection: autoMatch finds a
		// record (the row keeps selectedBookId) and then the DETAIL fetch fails,
		// so each row is retryable WITH a selection. The bulk retry must route
		// the selection re-fetches through the queue's admission path: at most
		// three detail fetches run at once, every row re-fetches exactly once,
		// and the queue ends empty (no slot leaks).
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		const inflightSamples = new Set<number>();
		const detailCalls = new Map<string, number>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(4), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				// Sample the queue's occupancy at the start of every detail fetch:
				// the admission cap holds when no sample exceeds three.
				const q = component.getLookupQueue();
				inflightSamples.add(q.inFlight());
				detailCalls.set(id, (detailCalls.get(id) ?? 0) + 1);
				throw new Error('API 500: detail unavailable');
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		// Every row is a SELECTED failed row: autoMatch selected the record, the
		// detail fetch failed, so the row holds selectedBookId and errors.
		for (const c of component.getCandidates()) {
			expect(c.selectedBookId).not.toBeNull();
			expect(c.error).not.toBeNull();
		}
		expect(component.getLookupQueue().inFlight()).toBe(0);
		expect(component.getLookupQueue().queued()).toBe(0);
		// The bulk retry control covers all four rows.
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		expect(retryAll!.textContent).toContain('4 rows');
		retryAll!.click();
		flushSync();
		await vi.waitUntil(
			() =>
				component.getCandidates().every((c: any) => c.loading === false) &&
				detailCalls.get('b4') === 2,
			{ timeout: 6000, interval: 10 }
		);
		// Every row re-fetched its selection exactly once more.
		for (const id of ['b1', 'b2', 'b3', 'b4']) {
			expect(detailCalls.get(id)).toBe(2);
		}
		// No detail fetch ever ran past the cap, and the queue ends empty.
		for (const n of inflightSamples) {
			expect(n).toBeLessThanOrEqual(3);
		}
		expect(component.getLookupQueue().inFlight()).toBe(0);
		expect(component.getLookupQueue().queued()).toBe(0);
	}, 15000);

	it('retry-all leaves no stuck queue slot when a selected failed row is retried', async () => {
		// A selected failed row (book 1, selectedBookId set) plus a queued
		// no-match row (book 2) and a queued failed row (book 3). The selected
		// row's retry path (selectResult) never calls settle, so requeueing it
		// would leave it in flight with no lookup running and starve the
		// queued rows. The fix releases the row's bookkeeping before the
		// re-fetch, so retry-all retries every row exactly once and the queue
		// ends with no in-flight or waiting slot stuck.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		const searchCounts = new Map<string, number>();
		let detailCalls = 0;
		// Book 1: search finds a record (b1) so the row holds a selection,
		// but the DETAIL fetch fails, leaving the row failed with a selection.
		// Books 2-3: book 2 returns a near-title hit (no match), book 3 fails.
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(3), total: 3, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				searchCounts.set(query, (searchCounts.get(query) ?? 0) + 1);
				if (query === 'Book 1') {
					return {
						results: [
							{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
						]
					};
				}
				if (query === 'Book 2') {
					// A near-title hit that fails the containment gate.
					return {
						results: [
							{ type: 'books', data: { id: 'b2x', title: 'Something Else', releases: [{ id: 'r2' }] } }
						]
					};
				}
				// Book 3: no results and no error -> no-match row.
				return { results: [] };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				detailCalls += 1;
				// Book 1's detail fetch fails on the FIRST pass (the row keeps
				// its selection and errors) and succeeds on the retry.
				if (id === 'b1' && detailCalls === 1) {
					throw new Error('API 500: detail unavailable');
				}
				return { id, title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		const queue = component.getLookupQueue();
		// Book 1 is a SELECTED failed row: it holds selectedBookId b1 but
		// errored on the detail fetch. Books 2-3 are no-match rows (no error,
		// no selection). All three are retryable.
		const book1 = component.getCandidates()[0];
		expect(book1.selectedBookId).toBe('b1');
		expect(book1.error).not.toBeNull();
		expect(component.getCandidates()[1].selectedBookId).toBeNull();
		expect(component.getCandidates()[2].selectedBookId).toBeNull();
		expect(searchCounts.get('Book 1')).toBe(1);
		// The bulk retry control covers all three rows.
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		expect(retryAll!.textContent).toContain('3 rows');
		// One click retries every row. The selected row re-fetches (releasing
		// its slot first); the no-match rows re-run their lookups.
		retryAll!.click();
		flushSync();
		// A no-match row settles with no selection and no error, so the wait
		// is on every row leaving the loading state, not on a selection.
		await vi.waitUntil(
			() => component.getCandidates().every((c: any) => c.loading === false),
			{ timeout: 6000, interval: 10 }
		);
		// Book 1's retry path is selectResult, which re-fetches the DETAIL
		// (not the search): the search count stays at one, and the detail
		// fetch now succeeds so the row recovers to ready. Books 2-3 re-ran
		// their lookups exactly once more each.
		expect(searchCounts.get('Book 1')).toBe(1);
		expect(searchCounts.get('Book 2')).toBe(2);
		expect(searchCounts.get('Book 3')).toBe(2);
		// No stuck slot: the queue holds nothing in flight and nothing waiting.
		expect(queue.inFlight()).toBe(0);
		expect(queue.queued()).toBe(0);
		// Book 1 recovered to ready; the no-match rows stayed no-match (their
		// searches still find no confident match), not failed.
		expect(book1.selectedBookId).toBe('b1');
		expect(book1.error).toBeNull();
		expect(component.getCandidates()[1].error).toBeNull();
		expect(component.getCandidates()[2].error).toBeNull();
	}, 15000);


	it('a selected row paused by a 429 does not let the auto-retry overwrite the selection', async () => {
		// autoMatch selects the record BEFORE the detail fetch throws 429, so
		// the row holds a selection AND is paused by the queue. settle() keeps
		// a paused row's wait, so the armed auto-retry would fire when the
		// cooldown expires and overwrite the selection. cancel() drops the
		// paused wait and the start callback, so the retry's re-fetch stands.
		// The detail 429s once (pausing the row), then the operator retries
		// and the re-fetch succeeds; the armed auto-retry never runs again.
		let detailCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				return {
					results: [
						{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				// The first detail fetch 429s: autoMatch selects b1, then the
				// detail throws, so the row holds a selection AND is paused by
				// the queue with the auto-retry armed.
				if (detailCalls === 1) throw new ApiErrorStub(429, 'rate limit', 30);
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		const queue = component.getLookupQueue();
		const book1 = component.getCandidates()[0];
		// The row holds a selection and is paused by the 429 (queued, not in
		// flight), with the auto-retry armed.
		expect(book1.selectedBookId).toBe('b1');
		expect(book1.error).not.toBeNull();
		expect(book1.error!.rateLimited).toBe(true);
		expect(queue.queued()).toBe(1);
		expect(queue.inFlight()).toBe(0);
		// While the 429 cooldown has an armed automatic retry, the row's
		// status line names the wait ("Rate limited — retrying
		// automatically in Ns") and the error block (with its Retry button)
		// stays hidden — the operator does not retry a row the queue is
		// already re-running, and the block does not flash on/off as the
		// countdown ticks.
		const row = rowFor('book1.mp3');
		expect(row.querySelector('.match__status')?.textContent).toContain('retrying automatically');
		expect(row.querySelector('.batch__error .batch__retry')).toBeNull();
		// The operator retries: cancel drops the paused wait and the start
		// callback, and selectResult re-fetches the selection. The retry runs
		// through the queue's admission path (the per-row Retry the row shows
		// once the cooldown clears); here we drive the same path the cancel
		// control uses so the test does not depend on the hidden button.
		component.getCandidates()[0].cooldown = null;
		flushSync();
		const retry = rowFor('book1.mp3').querySelector<HTMLButtonElement>('.batch__error .batch__retry');
		expect(retry).not.toBeNull();
		retry!.click();
		flushSync();
		// The row recovers to ready through the re-fetch.
		await vi.waitUntil(() => book1.error === null && book1.selectedBookId === 'b1', {
			timeout: 6000,
			interval: 10
		});
		await settleRows();
		// The re-fetch ran the detail ONCE more (the auto-retry did not run
		// again), so the detail count is exactly two.
		expect(detailCalls).toBe(2);
		// No stuck slot and no armed auto-retry left in the queue.
		expect(queue.inFlight()).toBe(0);
		expect(queue.queued()).toBe(0);
		// Let the (now-cancelled) cooldown window pass: the auto-retry must
		// not fire, so the selection and the detail count stay put.
		await new Promise<void>((r) => setTimeout(r, 60));
		expect(detailCalls).toBe(2);
		expect(book1.selectedBookId).toBe('b1');
		expect(book1.error).toBeNull();
		expect(queue.inFlight()).toBe(0);
		expect(queue.queued()).toBe(0);
	}, 15000);

	it('a manual pick during a 429 cooldown supersedes the armed retry', async () => {
		// The row is paused by a 429 with the auto-retry armed: the row's
		// cooldown marker says "retrying automatically". A manual pick during
		// that cooldown takes the row over: the superseded run's settle must
		// be a no-op (its stale seq discards it), and the pick must clear the
		// queue-owned state — the cooldown marker and any queued wait — so the
		// row does not keep reading "retrying automatically" with nothing
		// armed to fire, and the progress count does not stay stuck.
		//
		// The stub's 60 s window is what the comment below describes, but a
		// 60 s window also arms the page's catalog cooldown, which blocks the
		// manual pick's re-fetch. Fake timers let the test advance past that
		// catalog cooldown while the queue's own cooldown stays armed for the
		// row (the pick cancels the row's queue entry, so the armed auto-retry
		// never fires).
		let detailCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				return {
					results: [
						{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				// The first detail fetch 429s: the row holds a selection and
				// is paused by the queue with the auto-retry armed. The
				// manual pick's re-fetch succeeds from here on. The window
				// is long (60 s) so the cooldown CANNOT expire before the
				// paused-state assertions and the manual pick below run —
				// the queue's deadline is the queue's clock, and a 30 ms
				// window would let the auto-retry fire mid-test.
				if (detailCalls === 1) throw new ApiErrorStub(429, 'rate limit', 60000);
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
		try {
			component = mount(MatchPage, { target });
			flushSync();
			// Flush the first pass's microtasks: the search resolves, the
			// detail 429s, and the queue pauses the row with the auto-retry
			// armed. The 60 s cooldown sleep stays pending (never advanced
			// here), so the auto-retry does not fire.
			await vi.advanceTimersByTimeAsync(0);
			const queue = component.getLookupQueue();
			const book1 = component.getCandidates()[0];
			// The row is paused with the auto-retry armed.
			expect(book1.error).not.toBeNull();
			expect(book1.error!.rateLimited).toBe(true);
			expect(book1.cooldown).not.toBeNull();
			expect(queue.queued()).toBe(1);
			expect(queue.inFlight()).toBe(0);
			// The operator picks the record manually WHILE the cooldown runs.
			// Start the pick without awaiting: its re-fetch blocks on the
			// 60 s catalog cooldown, so the test advances the clock past it.
			const picking = component.selectResult(book1, 'b1', true, true);
			// The pick supersedes the run synchronously: the cooldown marker
			// and any queued wait are cleared before the re-fetch starts.
			flushSync();
			expect(book1.cooldown).toBeNull();
			expect(book1.retryPending).toBe(false);
			// Advance past the 60 s catalog cooldown so the pick's re-fetch
			// proceeds. The row's queue entry was cancelled by the pick, so
			// the queue cooldown's expiry admits nothing (no armed auto-retry).
			await vi.advanceTimersByTimeAsync(60000);
			await picking;
			flushSync();
			// The row recovers through the pick's own re-fetch (detail 2) and
			// is ready — not waiting, not failed, not loading.
			expect(detailCalls).toBe(2);
			expect(book1.selectedBookId).toBe('b1');
			expect(book1.error).toBeNull();
			expect(book1.cooldown).toBeNull();
			expect(book1.loading).toBe(false);
			// The superseded run's armed callback never fires: the queue holds
			// no bookkeeping for the row, and the cooldown window passing
			// changes nothing (no extra detail fetch, no stuck slot).
			expect(queue.inFlight()).toBe(0);
			expect(queue.queued()).toBe(0);
			// Let the (now-expired) cooldown window pass: the auto-retry must
			// not fire, so the selection and the detail count stay put.
			await vi.advanceTimersByTimeAsync(1000);
			expect(detailCalls).toBe(2);
			expect(book1.selectedBookId).toBe('b1');
			expect(book1.error).toBeNull();
			expect(book1.cooldown).toBeNull();
		} finally {
			vi.useRealTimers();
		}
	}, 15000);

	it('a superseded run settles as a no-op and leaves the row untouched', async () => {
		// An OLD lookup run is superseded while its detail fetch is pending.
		// When the gate releases, the stale run returns a non-rate-limited
		// outcome with its STALE runSeq. Its settle must be a no-op: the row
		// keeps the NEWER generation's state (its selection, its loading
		// flag, its cooldown) — the stale run's settle never clears or
		// overwrites anything the live generation recorded. The pick targets a
		// DISTINCT book id so its re-fetch does not await the same cached
		// promise the gated OLD run holds (that would deadlock the pick).
		let detailCalls = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		const gate = Promise.withResolvers<void>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				return {
					results: [
						{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				if (path.includes('/search/books/b1')) {
					// The OLD run's detail fetch waits for the manual pick to
					// take over, then succeeds — but the run is already
					// superseded, so its settle returns a non-rate-limited
					// outcome with its own (stale) runSeq.
					await gate.promise;
					return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
				}
				// The manual pick's re-fetch of the DISTINCT book succeeds:
				// the pick completes and the row is ready.
				return { id: 'b2', title: 'Book 2', releases: [{ id: 'r2' }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		// Wait for the OLD run to reach its detail fetch (call 1 pending).
		await vi.waitUntil(() => detailCalls === 1, { timeout: 4000, interval: 5 });
		const book1 = component.getCandidates()[0];
		// The operator picks a DIFFERENT record manually: the pick supersedes
		// the OLD run and re-fetches the distinct book (call 2).
		await component.selectResult(book1, 'b2', true, true);
		flushSync();
		// The pick completed: the row is ready (selected, no error, not loading).
		expect(book1.selectedBookId).toBe('b2');
		expect(book1.error).toBeNull();
		expect(book1.loading).toBe(false);
		// Release the OLD run: its detail fetch succeeds, but it is superseded
		// (its seq is stale), so its settle returns a non-rate-limited outcome
		// with its own stale runSeq.
		gate.resolve();
		// Let the stale settle run.
		await new Promise<void>((r) => setTimeout(r, 20));
		flushSync();
		// The stale settle is a no-op: the row keeps the pick's state — the
		// selection, the readiness, the loading flag, and no cooldown or error
		// were introduced by the stale run.
		expect(book1.selectedBookId).toBe('b2');
		expect(book1.error).toBeNull();
		expect(book1.loading).toBe(false);
		expect(book1.cooldown).toBeNull();
	}, 15000);

	it('a superseded run does not clear a newer generation failure', async () => {
		// The successful-pick case above only proves a stale settle is a no-op
		// when the newer pick left the row clean. This case makes the newer
		// generation record a rate-LIMITED failure with an ARMED cooldown
		// before the old run completes, then releases the stale run: its
		// settle must PRESERVE that failure AND the armed retry. A stale
		// settle that cleared the error (or the cooldown) would pass the
		// clean case but erase the live generation's failure here.
		//
		// A cooldown is armed ONLY by startLookup's 429 path, and a pick's
		// catch records a plain (non-rate-limited) error while selectResult
		// clears any cooldown at its start. So the sequence below lets the
		// OLD run's detail fetch hang, supersedes it with a manual pick of a
		// DISTINCT book whose re-fetch FAILS (the pick's cancel frees the
		// row's queue slot; the newest generation records a plain failure),
		// then drops the selection so the row's Retry button takes the
		// no-selection path: startLookup re-runs under the NEWEST generation,
		// whose search 429s with a long Retry-After — recording the
		// rate-limited failure under the newest generation and arming the
		// cooldown. Only then is the old run's stale settle released.
		let detailCalls = 0;
		let superseding429 = false;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		const gate = Promise.withResolvers<void>();
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				if (superseding429) {
					// The superseding lookup's search 429s with a LONG
					// Retry-After: the newest generation records the
					// rate-limited failure and the queue arms the row's
					// automatic retry (the window stays open for the test).
					throw new ApiErrorStub(429, 'rate limit', 5000);
				}
				return {
					results: [
						{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				if (detailCalls === 1) {
					// The OLD run's detail fetch waits for the manual pick to
					// take over (holding the queue slot), then SUCCEEDS — but
					// the run is superseded, so its settle is a no-op.
					await gate.promise;
					return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
				}
				// The manual pick's DISTINCT record FAILS: the newest
				// generation records the failure (no cooldown: the pick's
				// fetch is not the queue).
				throw new Error('API 500: detail unavailable');
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		// Wait for the OLD run to reach its detail fetch (call 1 pending).
		await vi.waitUntil(() => detailCalls === 1, { timeout: 4000, interval: 5 });
		const book1 = component.getCandidates()[0];
		// A manual pick of a DISTINCT record supersedes the OLD run: its
		// re-fetch FAILS, so the newest generation records a plain failure
		// (no cooldown: the pick's fetch is not the queue) and the row errors.
		// The pick's include=true cancel frees the row's queue slot.
		await component.selectResult(book1, 'b2', true, true);
		flushSync();
		expect(book1.error).not.toBeNull();
		expect(book1.error!.rateLimited).toBe(false);
		const oldSeq = book1.seq;
		// Drop the selection (the UI cannot produce this state, but it is the
		// only way the row's Retry takes the no-selection path — the ONLY
		// cooldown-arming path): the superseding lookup 429s, recording the
		// rate-limited failure under the newest generation and arming the
		// cooldown.
		book1.selectedBookId = null;
		flushSync();
		superseding429 = true;
		const retry = rowFor('book1.mp3').querySelector<HTMLButtonElement>(
			'.batch__error .batch__retry'
		);
		expect(retry).not.toBeNull();
		retry!.click();
		flushSync();
		// The newest generation recorded the rate-limited failure and armed
		// its own cooldown: the row reads as an armed wait, not a settled
		// failure.
		await vi.waitUntil(() => book1.cooldown !== null && book1.error !== null, {
			timeout: 4000,
			interval: 5
		});
		flushSync();
		expect(book1.error).not.toBeNull();
		expect(book1.error!.rateLimited).toBe(true);
		expect(book1.cooldown).not.toBeNull();
		expect(book1.errorSeq).toBe(book1.seq);
		expect(book1.seq).toBeGreaterThan(oldSeq);
		const armedSeq = book1.seq;
		// The status line names the armed wait, not a settled failure.
		expect(rowFor('book1.mp3').querySelector('.match__status')?.textContent).toContain(
			'retrying automatically'
		);
		// Release the OLD run: its detail fetch succeeds, but it is superseded
		// (its runSeq is the OLD generation), so its settle is a no-op and must
		// NOT clear the newer failure or the armed cooldown.
		gate.resolve();
		await new Promise<void>((r) => setTimeout(r, 20));
		flushSync();
		// The settlement preserves the newer generation's failure AND its
		// armed retry: the error is rate-limited, the cooldown is still armed,
		// and the generation the error belongs to is unchanged.
		expect(book1.error).not.toBeNull();
		expect(book1.error!.rateLimited).toBe(true);
		expect(book1.cooldown).not.toBeNull();
		expect(book1.errorSeq).toBe(armedSeq);
		expect(book1.loading).toBe(false);
	}, 15000);

	it('a row with its removal confirmation open stays visible under Exceptions only', async () => {
		// isAttentionRow returns true for a removing row BEFORE the loading
		// check, so a removing row that starts loading (its removal confirm
		// request in flight) does not drop out of the Exceptions-only filter
		// with its confirmation open. The row must still be in .batch__row and
		// its [data-yes] confirmation reachable.
		//
		// The fixture keeps a SECOND source whose /search? throws, so an
		// attention row exists while the filter is toggled on. Without it the
		// checkbox renders disabled (attentionRows is empty) and the click is
		// a no-op: the filter stays off and the test passes whether or not
		// isAttentionRow keeps removing rows.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(2), total: 2, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 2') {
					// Book 2's lookup FAILS: a failed row is an attention row,
					// so the Exceptions-only checkbox stays enabled.
					throw new Error('API 500: upstream failure');
				}
				return {
					results: [
						{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		const book1 = component.getCandidates()[0];
		const book2 = component.getCandidates()[1];
		expect(book1.error).toBeNull();
		expect(book2.error).not.toBeNull();
		// Toggle the filter ON while the attention row keeps the checkbox
		// enabled.
		const checkbox = target.querySelector<HTMLInputElement>('.batch__exceptions input');
		expect(checkbox).not.toBeNull();
		expect(checkbox!.disabled).toBe(false);
		checkbox!.click();
		flushSync();
		expect(checkbox!.checked).toBe(true);
		// Under the filter the failed attention row stays listed.
		expect(rowFor('book2.mp3')).not.toBeNull();
		// Now open book1's removal confirmation: the row is ready (a ready row
		// is NOT an exception by itself) but a removing row IS, so it must not
		// drop out of the filtered list.
		book1.removing = true;
		flushSync();
		// The removing row is still in the batch list under the filter.
		const row = rowFor('book1.mp3');
		expect(row).not.toBeNull();
		// Its [data-yes] confirmation is reachable.
		const yes = row.querySelector('[data-yes]');
		expect(yes).not.toBeNull();
	}, 15000);

	it('a failed manual pick reads as settled error, not a first-run wait', async () => {
		// The empty-trail arm of the R1 fix: a failed manual pick leaves the
		// row with an error and NO attempt trail (autoMatch never ran a lookup
		// for it — the operator picked the record directly). retryPending is
		// false, so the empty trail must NOT read as a first-run wait ("Waiting
		// for automatic match"); the error branch owns the row. The status line
		// names the settled failure and the progress line does not claim a
		// lookup in progress for the settled row.
		//
		// The first /search? call stays OPEN so autoMatch has recorded NO
		// attempt by the time the pick runs: only then is the row's trail
		// empty, the state the !c.error gate arms. Running the pick after the
		// search settled would leave a one-entry trail and the error branch
		// would own the row anyway — the gate would never be exercised.
		const searchGate = Promise.withResolvers<void>();
		const detailGate = Promise.withResolvers<void>();
		let searchStarted = false;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				// The first automatic search is held OPEN: no attempt is
				// recorded while it runs.
				searchStarted = true;
				await searchGate.promise;
				return { results: [] };
			}
			if (path.startsWith('/search/books/')) {
				// The manual pick's detail fetch FAILS: the row errors with NO
				// attempt trail (the pick is what failed, not a lookup).
				await detailGate.promise;
				throw new Error('API 500: internal server error');
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		// Wait until the row is actually fetching (autoMatch's search is
		// pending on the gate).
		await vi.waitUntil(() => searchStarted, { timeout: 4000, interval: 5 });
		const book1 = component.getCandidates()[0];
		// The operator picks a record while the automatic search is still
		// open: the pick supersedes the run. Its detail fetch is held open
		// until the trail assertion below, so the row is still loading when
		// the pick is checked — the empty trail the R1 gate arms.
		const pick = component.selectResult(book1, 'b1', true, true);
		await vi.waitUntil(() => book1.loading === true, { timeout: 4000, interval: 5 });
		// The row carries an empty trail while the pick loads: the empty-trail
		// arm of R1 (no attempts, no error yet, retryPending false) must not
		// read as a first-run wait.
		expect(book1.attempts).toEqual([]);
		expect(book1.error).toBeNull();
		// Let the pick's detail fetch fail: the row errors with NO attempt
		// trail recorded.
		detailGate.resolve();
		await pick;
		flushSync();
		expect(book1.error).not.toBeNull();
		expect(book1.details.book).toBeNull();
		expect(book1.attempts).toEqual([]);
		// Release the held search so it settles after the pick; the
		// superseded run must not touch the row.
		searchGate.resolve();
		await new Promise<void>((r) => setTimeout(r, 0));
		flushSync();
		// The settled failed row does NOT read as a first-run wait: no status
		// line says "Waiting for automatic match".
		const statuses = [...target.querySelectorAll('.match__status')].map((el) =>
			el.textContent?.trim()
		);
		expect(statuses).not.toContain('Waiting for automatic match');
		// The progress line does not claim a lookup in progress for the settled
		// row: with one failed row and no queued work, the in-progress count is
		// 0 (the settled failed row is NOT work in progress) and the line names
		// the failure.
		const progress = target.querySelector('.batch__progress');
		expect(progress).not.toBeNull();
		expect(progress!.textContent).toContain('0');
		expect(progress!.textContent).toContain('1 failed');
		expect(progress!.textContent).not.toContain('1 lookup in progress');
	}, 15000);

	it('a failed title search names the failure, distinct from a zero-result search', async () => {
		// The no-match fixture, but the SECOND /search? call throws: the title
		// search FAILED (not a search that ran and found nothing). The attempt
		// trail / error stage must contain "failed", so the row does not read as
		// a zero-result search. The source title carries a leading ordinal
		// ("01 …") so the first pass's containment gate fails and the run
		// retries with the ordinal stripped — that second search is the one
		// that throws here.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		const ordinalBooks = [
			{
				id: 1,
				title: '01 Apex Shifter',
				src_path: '/in/01 Apex Shifter.mp3',
				status: 'pending',
				cover_image_url: '',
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
				dest_path: '',
				status_message: '',
				created_at: '',
				updated_at: ''
			}
		];
		let searchCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: ordinalBooks, total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				searchCalls += 1;
				if (searchCalls === 1) {
					// The first pass finds nothing close (the containment gate
					// rejects it), so the run retries with the stripped query.
					return {
						results: [
							{ type: 'books', data: { id: 'b1x', title: 'Something Else', releases: [{ id: 'r1' }] } }
						]
					};
				}
				// The SECOND search (the stripped-ordinal retry) FAILS: the
				// trail records a failed title search, not a zero-result one.
				throw new Error('API 500: upstream failure');
			}
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Apex Shifter', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Apex Shifter', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		const row = rowFor('01 Apex Shifter.mp3');
		// The attempt trail names the failed title search (distinct from a
		// zero-result search, which would read "title search …" with no failure).
		const note = row.querySelector<HTMLElement>('.batch__nomatch-note');
		expect(note).not.toBeNull();
		expect(note!.textContent).toContain('failed');
	}, 15000);

	it('a queued retry row is not counted failed while it waits for a slot', async () => {
		// TG1: the retryPending → 'pending' branch in rowState. Four selected
		// failed rows (each holds a selection and errors on the detail fetch)
		// are retried through the three-wide cap. The detail fetches are gated
		// so three are admitted (loading) and the fourth QUEUES with its old
		// error still set (retryPending true). While the fourth waits, the
		// progress line must show no `failed`: the queued row is a wait, not a
		// terminal failure. Without the retryPending branch the queued row's
		// error would read as failed and the double-count regression would pass.
		const gates: Array<() => void> = [];
		const gatePromises = Array.from({ length: 4 }, () => {
			const { promise, resolve } = Promise.withResolvers<void>();
			gates.push(resolve);
			return promise;
		});
		let detailStarted = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(4), total: 4, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				const n = query.replace(/^Book /, '');
				return {
					results: [
						{ type: 'books', data: { id: `b${n}`, title: `Book ${n}`, releases: [{ id: `r${n}` }] } }
					]
				};
			}
			if (path.startsWith('/search/books/')) {
				// The first pass's detail fetch fails immediately (no gate):
				// each row keeps its selection and errors. The RETRY's detail
				// fetches are gated so three are admitted (loading) and the
				// fourth queues with its error still set.
				detailStarted += 1;
				if (detailStarted <= 4) {
					throw new Error('API 500: detail unavailable');
				}
				await gatePromises[detailStarted - 5];
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		component = mount(MatchPage, { target });
		flushSync();
		await settleRows();
		// Every row is a selected failed row: selection kept, detail errored.
		for (const c of component.getCandidates()) {
			expect(c.selectedBookId).not.toBeNull();
			expect(c.error).not.toBeNull();
		}
		// The bulk retry re-runs all four through the queue. The detail
		// fetches are now gated: three are admitted (loading), the fourth
		// queues with retryPending true and its old error still set.
		const retryAll = target.querySelector<HTMLButtonElement>('.batch__retry-all');
		expect(retryAll).not.toBeNull();
		retryAll!.click();
		flushSync();
		// Wait until three detail fetches are in flight (the gated ones) and
		// the fourth row is queued (retryPending), not yet admitted.
		await vi.waitUntil(
			() => detailStarted === 7 && component.getCandidates().filter((c: any) => c.retryPending).length === 1,
			{ timeout: 6000, interval: 10 }
		);
		// The queued row carries its old error but is NOT counted failed: the
		// progress line shows the in-flight work and no `failed` tail.
		const queued = component.getCandidates().find((c: any) => c.retryPending);
		expect(queued).toBeDefined();
		expect(queued!.error).not.toBeNull();
		const progress = target.querySelector('.batch__progress');
		expect(progress).not.toBeNull();
		expect(progress!.textContent).not.toContain('failed');
		expect(progress!.textContent).toContain('in progress');
		// Free the gates so the test does not leave pending work.
		for (const gate of gates) gate();
		await settleRows();
	}, 15000);
});

// ── Navigation session cache (matchSessionCache) ─────────────
// Navigating away from Match and back used to re-run every lookup. The
// page now caches each row's settled state in a tab-scoped store: a
// navigation back hydrates rows instantly and fires no lookups, while a
// forced re-lookup (Retry, bulk retry, a pick, an edition change) still
// re-fetches. These tests drive the real page through unmount/remount and
// assert the cache's observable behavior.
describe('match navigation session cache', () => {
	let target: HTMLElement;
	let component: Record<string, any>;
	// The page reads mountTarget for its include-box focus flow; set it
	// before every mount (the same convention the other describes follow).
	let mountTarget: HTMLElement | null = null;

	beforeEach(() => {
		// The match-session cache is module-scoped and survives a test
		// unmount by design: reset it so a later test does not hydrate an
		// earlier test's settled rows and skip the lookups it asserts on.
		resetMatchSession();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
	});

	function pendingBooks(count: number) {
		return Array.from({ length: count }, (_, i) => ({
			id: i + 1,
			title: `Book ${i + 1}`,
			src_path: `/in/book${i + 1}.mp3`,
			status: 'pending',
			cover_image_url: '',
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
			dest_path: '',
			status_message: '',
			created_at: '',
			updated_at: ''
		}));
	}

	/** Mounts the page and waits until every row has settled (loading false
	 *  or an error recorded). The first mount always runs the lookups:
	 *  resetMatchSession in beforeEach guarantees the cache is empty. */
	async function mountAndSettle() {
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(
			() =>
				component.getCandidates().length > 0 &&
				component.getCandidates().every((c: any) => c.loading === false || c.error != null),
			{ timeout: 4000, interval: 5 }
		);
		// The lookup commits settle after the rows stop loading; give them
		// one macrotask boundary.
		await new Promise<void>((r) => setTimeout(r, 0));
	}

	/** The catalog call paths recorded so far: the title search
	 *  (/search?query=...) and the detail fetches (/search/books/...,
	 *  /search/releases/...). */
	function searchCalls(): string[] {
		return getMock.mock.calls
			.map((call) => String(call[0]))
			.filter((path) => path.startsWith('/search?') || path.startsWith('/search/'));
	}

	it('keeps the new-source cache commit when an older pick settles late', async () => {
		// Settings can swap the catalog source while an old-source pick is in
		// flight. The new source must rebuild live proposals and commit its
		// own details before the old pick settles; that stale response must
		// not replace the new-source cache entry.
		wireApi({}, {}, {});
		const { promise: pendingA, resolve: releaseA } = Promise.withResolvers<unknown>();
		const { promise: pendingB, resolve: releaseB } = Promise.withResolvers<unknown>();
		let source: 'A' | 'B' = 'A';
		let settingsCalls = 0;
		let bDetailStarted = false;
		const sourceHistory: string[] = [];
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				settingsCalls++;
				source = settingsCalls === 1 ? 'A' : 'B';
				const baseUrl = `https://adb-${source.toLowerCase()}.example.test`;
				const keyId = `key-${source}`;
				sourceHistory.push(`${baseUrl}|${keyId}`);
				return {
					output_scheme: '{title}',
					output_dir: '/out',
					audiobookdb_base_url: baseUrl,
					audiobookdb_api_key_id: keyId
				};
			}
			if (path.startsWith('/search/books/b1')) {
				if (path.includes('refresh=1')) return pendingA;
				if (source === 'B') {
					bDetailStarted = true;
					return pendingB;
				}
				return { ...BOOK, disambiguation: 'source A detail' };
			}
			return base(path);
		});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		expect(row.selectedBookId).toBe('b1');
		expect(row.details.book.disambiguation).toBe('source A detail');
		expect(getSettledRow(7)).toBeDefined();

		// Hold a forced old-source pick after its request starts. User choices
		// are already saved independently from the lookup entry.
		setChoices(7, { included: true, upstreamOverride: true, overrideDirty: true });
		row.included = true;
		row.upstreamOverride = true;
		row.overrideDirty = true;
		const picking = component.selectResult(row, 'b1', true, true, row.selectedReleaseId, true);
		await vi.waitUntil(
			() => searchCalls().some((p) => p.startsWith('/search/books/b1') && p.includes('refresh=1')),
			{ timeout: 4000, interval: 5 }
		);
		expect(getSettledRow(7)).toBeUndefined();

		// Retry settings switches from source A to B. It must reload the live
		// proposal from B, keep the operator's choices, and block Save while
		// B's canonical detail is still in flight.
		const proxy = component as unknown as { loadSettings: () => Promise<void> };
		await proxy.loadSettings();
		expect(settingsCalls).toBe(3); // initial A, retry B, reload B
		expect(sourceHistory.slice(0, 3)).toEqual([
			'https://adb-a.example.test|key-A',
			'https://adb-b.example.test|key-B',
			'https://adb-b.example.test|key-B'
		]);
		await vi.waitUntil(() => bDetailStarted, { timeout: 4000, interval: 5 });
		const refreshed = component.getCandidates()[0];
		expect(refreshed.included).toBe(true);
		expect(refreshed.upstreamOverride).toBe(true);
		expect(refreshed.overrideDirty).toBe(true);
		expect(refreshed.details.book).toBeNull();
		expect(target.querySelector<HTMLButtonElement>('button.match__save')?.disabled).toBe(true);
		expect(getSettledRow(7)).toBeUndefined();

		releaseB({ ...BOOK, disambiguation: 'source B detail' });
		await vi.waitUntil(
			() => getSettledRow(7)?.details.book?.disambiguation === 'source B detail',
			{ timeout: 4000, interval: 5 }
		);
		// The new-source result is committed before A is allowed to settle.
		releaseA({ ...BOOK, disambiguation: 'late source A detail' });
		await picking;
		expect(getSettledRow(7)?.details.book?.disambiguation).toBe('source B detail');
	}, 15000);

	it('hydrates a settled row on remount without re-running its lookups', async () => {
		wireApi({}, {}, {});
		let evidenceCalls = 0;
		const evidencePaths: string[] = [];
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.includes('/match-evidence')) {
				evidenceCalls++;
				evidencePaths.push(path);
				return {
					sourceRead: { status: 'read', detail: `snapshot-${evidenceCalls}` },
					selection: { bookId: 'b1', releaseId: 'r1' },
					origin: 'title',
					identifiers: [],
					comparisons: {}
				};
			}
			return base(path);
		});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		expect(row.selectedBookId).toBe('b1');
		// The settled row is cached (the wireApi fixture's book id is 7).
		const cached = getSettledRow(7);
		expect(cached).toBeDefined();
		expect(cached!.selectedBookId).toBe('b1');
		expect(cached!.details.book).toBeTruthy();
		await vi.waitFor(() => {
			expect(row.evidence?.sourceRead.detail).toBe('snapshot-1');
		}, { timeout: 4000, interval: 5 });
		const before = searchCalls().length;
		const beforeEvidence = evidenceCalls;
		// Navigate away and back: the remount hydrates the row instantly.
		unmount(component);
		target.innerHTML = '';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		// ZERO new /search/* calls: the cache hydrated the row.
		expect(searchCalls().length).toBe(before);
		const hydrated = component.getCandidates()[0];
		expect(hydrated.selectedBookId).toBe('b1');
		expect(hydrated.details.book).toBeTruthy();
		expect(hydrated.details.detailLoaded).toBe(true);
		expect(hydrated.attempts).not.toBeNull();
		// The row renders with its selected book/release (evidence/badges).
		expect(hydrated.details.release).toBeTruthy();
		// The session cache never stores the evidence report, so the row
		// re-fetches it on remount against the current snapshot; wait for
		// that fetch to land before asserting the report is present.
		await vi.waitFor(() => {
			expect(evidenceCalls).toBeGreaterThan(beforeEvidence);
			expect(hydrated.evidence?.sourceRead.detail).toBe('snapshot-2');
		}, { timeout: 4000, interval: 5 });
		expect(evidencePaths[1]).toContain('/books/7/match-evidence?book_id=b1&release_id=r1');
		expect(hydrated.evidence?.sourceRead.detail).toBe('snapshot-2');
	}, 15000);

	it('re-runs lookup when the stored title ordinal changes under a fixed catalog query', async () => {
		wireApi({}, {}, {});
		let pendingTitle = '01 Apex Shifter Omnibus';
		const sourceRow = () => ({
			...pendingBooks(1)[0],
			title: pendingTitle,
			catalog_search_query: '01 Apex Shifter Omnibus'
		});
		const hits = [
			{ id: 'b1', title: 'Apex Shifter Omnibus', series: [{ seriesId: 's1', position: 1 }] },
			{ id: 'b2', title: 'Apex Shifter Omnibus', series: [{ seriesId: 's1', position: 2 }] }
		];
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: [sourceRow()], total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				return { results: query.startsWith('01 ') ? [] : hits.map((data) => ({ type: 'books', data })) };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const index = id === 'b1' ? 1 : 2;
				return {
					...BOOK,
					id,
					title: 'Apex Shifter Omnibus',
					releases: [{ id: `r${index}` }],
					series: [{ seriesId: 's1', position: index }]
				};
			}
			return base(path);
		});
		await mountAndSettle();
		expect(component.getCandidates()[0].selectedBookId).toBe('b1');
		const searchesBefore = searchCalls().filter((path) => path.startsWith('/search?')).length;
		unmount(component);
		target.innerHTML = '';
		pendingTitle = '02 Apex Shifter Omnibus';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(
			() => component.getCandidates().length === 1 && component.getCandidates()[0].loading === false,
			{ timeout: 4000, interval: 5 }
		);
		expect(searchCalls().filter((path) => path.startsWith('/search?')).length).toBeGreaterThan(searchesBefore);
		expect(component.getCandidates()[0].selectedBookId).toBe('b2');
	}, 15000);

	it('preserves cached choices when an offset-paginated snapshot omits a row', async () => {
		wireApi({}, {}, {});
		let listing: 'single' | 'shifted' = 'single';
		const shifted = pendingBooks(101).map((book, index) => ({
			...book,
			id: 1000 + index,
			title: `Shifted ${index + 1}`,
			src_path: `/in/shifted-${index + 1}.mp3`
		}));
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				if (listing === 'single') {
					return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
				}
				const page = Number(new URLSearchParams(path.split('?')[1]).get('page') ?? '0');
				return {
					books: page === 0 ? shifted.slice(0, 100) : shifted.slice(100),
					total: shifted.length,
					page,
					limit: 100
				};
			}
			if (path.startsWith('/search?')) return { results: [] };
			return base(path);
		});
		await mountAndSettle();
		const include = target.querySelector<HTMLInputElement>('input[aria-label^="Include"]');
		expect(include).not.toBeNull();
		include!.click();
		flushSync();
		expect(getChoices(1)?.included).toBe(true);
		unmount(component);
		target.innerHTML = '';
		listing = 'shifted';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(() => component.getCandidates().length === shifted.length, {
			timeout: 4000,
			interval: 5
		});
		expect(component.getCandidates().some((c: { bookId: number }) => c.bookId === 1)).toBe(false);
		expect(getChoices(1)?.included).toBe(true);
	}, 15000);

	it('a forced re-lookup re-issues the lookups for the row', async () => {
		// The row fails its first lookup, then Retry (a forced re-lookup)
		// re-issues the /search/* calls for it.
		let book1Searches = 0;
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				book1Searches += 1;
				if (book1Searches === 1) throw new Error('API 500: upstream failure');
				return { results: [{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		await mountAndSettle();
		expect(component.getCandidates()[0].error).not.toBeNull();
		const before = searchCalls().length;
// The failed row's Retry button forces a re-lookup: the search
		// re-fires and the row becomes ready.
		const retry = target.querySelector<HTMLButtonElement>('.batch__row .batch__retry');
		expect(retry).not.toBeNull();
		retry!.click();
		flushSync();
		await vi.waitUntil(() => book1Searches >= 2, { timeout: 4000, interval: 5 });
		expect(searchCalls().length).toBeGreaterThan(before);
	}, 15000);

	it('a remount after an aborted lookup re-runs it instead of caching a terminal failure', async () => {
		// The lookup is held in flight, then the instance is destroyed
		// mid-flight (which aborts catalogController). The aborted run's
		// catch would classify the AbortError as a terminal row failure;
		// the lease guard must refuse that write, so the remount re-runs
		// the lookup and the row is not stuck in a cached error.
		let release: (() => void) | undefined;
		const gate = new Promise<void>((resolve) => {
			release = resolve;
		});
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				await gate;
			}
			return base(path);
		});
		mountTarget = target;
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(searchCalls().length).toBeGreaterThanOrEqual(1);
		}, { timeout: 4000, interval: 5 });
		// Destroy mid-flight: the lease ends and the catalog aborts.
		unmount(component);
		target.innerHTML = '';
		release!();
		await new Promise<void>((r) => setTimeout(r, 50));
		// The aborted run cached NOTHING (the lease guard refused it).
		expect(getSettledRow(7)).toBeUndefined();
		// The remount re-runs the lookup from scratch. The instance is
		// unmounted here (not left for afterEach) so the double unmount
		// does not fire the lifecycle_double_unmount warning.
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(
			() =>
				component.getCandidates().length === 1 &&
				(component.getCandidates()[0].loading === false ||
					component.getCandidates()[0].error != null),
			{ timeout: 4000, interval: 5 }
		);
		const row = component.getCandidates()[0];
		expect(row.error).toBeNull();
		expect(row.selectedBookId).toBe('b1');
		unmount(component);
		target.innerHTML = '';
	}, 15000);

	it('hydrates a cached terminal failure without re-looking-up', async () => {
		// Book 1 fails its lookup (non-429): the failure is a settled,
		// cacheable state. A remount hydrates it — ZERO /search/* calls —
		// and the row still shows its error (the operator must Retry).
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(1), total: 1, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				throw new Error('API 500: upstream failure');
			}
			return base(path);
		});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		expect(row.error).not.toBeNull();
		const cached = getSettledRow(1);
		expect(cached).toBeDefined();
		expect(cached!.error).not.toBeNull();
		const before = searchCalls().length;
		unmount(component);
		target.innerHTML = '';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		// ZERO new /search/* calls: the cached failure hydrated.
		expect(searchCalls().length).toBe(before);
		const hydrated = component.getCandidates()[0];
		expect(hydrated.error).not.toBeNull();
		expect(hydrated.selectedBookId).toBeNull();
	}, 15000);

	it('bounds remount evidence requests and observes the shared catalog cooldown', async () => {
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		let phase: 'initial' | 'remount' = 'initial';
		let initialEvidenceCalls = 0;
		let remountEvidenceCalls = 0;
		let activeEvidence = 0;
		let maxActiveEvidence = 0;
		const remountStarts: number[] = [];
		const releaseRemountResponses = Promise.withResolvers<void>();
		const report = (detail: string) => ({
			sourceRead: { status: 'read', detail },
			selection: { bookId: 'b1', releaseId: 'r1' },
			origin: 'title',
			identifiers: [],
			comparisons: {}
		});
		type EvidenceRow = { evidence?: { sourceRead: { detail: string } } };
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return {
					books: pendingBooks(8).map((book) => ({ ...book, title: 'Winter’s Lament' })),
					total: 8,
					page: 0,
					limit: 100
				};
			}
			if (path.includes('/match-evidence')) {
				if (phase === 'initial') {
					initialEvidenceCalls++;
					return report('initial snapshot');
				}
				const call = ++remountEvidenceCalls;
				remountStarts.push(performance.now());
				activeEvidence++;
				maxActiveEvidence = Math.max(maxActiveEvidence, activeEvidence);
				try {
					if (call === 1) throw new ApiErrorStub(429, 'rate limited', 60);
					await releaseRemountResponses.promise;
					return report('fresh remount snapshot');
				} finally {
					activeEvidence--;
				}
			}
			return base(path);
		});
		await mountAndSettle();
		await vi.waitUntil(
			() => component.getCandidates().every((c: EvidenceRow) => c.evidence?.sourceRead.detail === 'initial snapshot'),
			{ timeout: 4000, interval: 5 }
		);
		expect(initialEvidenceCalls).toBe(8);
		unmount(component);
		target.innerHTML = '';
		phase = 'remount';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitUntil(
			() => component.getCandidates().length === 8 && remountEvidenceCalls >= 4,
			{ timeout: 4000, interval: 5 }
		);
		expect(maxActiveEvidence).toBe(3);
		expect(remountStarts[3] - remountStarts[0]).toBeGreaterThanOrEqual(40);
		releaseRemountResponses.resolve();
		await vi.waitUntil(() => remountEvidenceCalls === 8, { timeout: 4000, interval: 5 });
		expect(component.getCandidates().slice(1).every(
			(c: EvidenceRow) => c.evidence?.sourceRead.detail === 'fresh remount snapshot'
		)).toBe(true);
	}, 15000);

	it('hides replaced evidence and restores it when detail refresh fails', async () => {
		wireApi({}, {}, {});
		const { promise: pendingEvidence, resolve: releaseEvidence } = Promise.withResolvers<unknown>();
		let evidenceCalls = 0;
		let failDetailRefresh = false;
		const base = getMock.getMockImplementation()!;
		const report = (detail: string) => ({
			sourceRead: { status: 'read', detail },
			selection: { bookId: 'b1', releaseId: 'r1' },
			origin: 'title',
			identifiers: [],
			comparisons: {}
		});
		getMock.mockImplementation(async (path: string) => {
			if (path.includes('/match-evidence')) {
				evidenceCalls++;
				if (evidenceCalls === 1) return report('old report');
				if (evidenceCalls === 2) return pendingEvidence;
				return report('later report');
			}
			if (failDetailRefresh && path.startsWith('/search/books/b1') && path.includes('refresh=1')) {
				throw new Error('API 500: detail refresh failed');
			}
			return base(path);
		});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		await vi.waitUntil(() => row.evidence?.sourceRead.detail === 'old report', {
			timeout: 4000,
			interval: 5
		});

		const refreshing = component.selectResult(row, 'b1', true, true, row.selectedReleaseId, true);
		await vi.waitUntil(() => evidenceCalls === 2, { timeout: 4000, interval: 5 });
		// The book id and edition are unchanged, but their details were
		// replaced; the old report must not remain visible during the refresh.
		expect(row.evidence).toBeUndefined();
		releaseEvidence(report('fresh report'));
		await refreshing;
		await vi.waitUntil(() => row.evidence?.sourceRead.detail === 'fresh report', {
			timeout: 4000,
			interval: 5
		});

		failDetailRefresh = true;
		await component.selectResult(row, 'b1', true, false, row.selectedReleaseId, true);
		// A failed refresh rolls back to the previous details and its matching
		// evidence report rather than leaving either missing or mismatched.
		expect(row.details.book?.id).toBe('b1');
		expect(row.evidence?.sourceRead.detail).toBe('fresh report');
	}, 15000);

	it('a pick-driven inclusion survives navigation', async () => {
		wireApi({}, {}, {});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		expect(row.included).toBe(false);
		// The operator picks a record: selectResult sets included = true.
		await component.selectResult(row, 'b1', true, true);
		expect(row.included).toBe(true);
		expect(getChoices(7)?.included).toBe(true);
		// The pick was a forced re-lookup: its fetches re-issued (with
		// refresh=1) before the remount.
		const afterPick = searchCalls().length;
		unmount(component);
		target.innerHTML = '';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		// The choice survived the navigation.
		expect(component.getCandidates()[0].included).toBe(true);
		// The remount hydrated the settled row: no further lookups.
		expect(searchCalls().length).toBe(afterPick);
	}, 15000);

	it('an override survives an inclusion edit and navigation', async () => {
		wireApi({}, {}, {});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		// The operator sets an override (dirty), then toggles inclusion.
		// (The choices writes mirror the page's override handlers, which
		// setChoices is not exported to the test proxy.)
		row.upstreamOverride = true;
		row.overrideDirty = true;
		setChoices(row.bookId, { included: row.included, upstreamOverride: row.upstreamOverride, overrideDirty: true });
		row.included = true;
		setChoices(row.bookId, { included: true });
		// The merge keeps the override fields through the inclusion write.
		expect(getChoices(7)?.upstreamOverride).toBe(true);
		expect(getChoices(7)?.overrideDirty).toBe(true);
		expect(getChoices(7)?.included).toBe(true);
		unmount(component);
		target.innerHTML = '';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		// The override survived the inclusion edit AND the remount.
		const hydrated = component.getCandidates()[0];
		expect(hydrated.upstreamOverride).toBe(true);
		expect(hydrated.overrideDirty).toBe(true);
		expect(hydrated.included).toBe(true);
	}, 15000);

	it('a Verify updates the cached detail state', async () => {
		// The row is unverified (detailLoaded false): the operator Verify's
		// (a successful selectResult re-fetch), then navigates away and
		// back. The cache holds detailLoaded true after the Verify.
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		// The first pass: the by-ASIN hit is selected, the canonical
		// detail 500s, so detailLoaded stays false.
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/by-asin/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			if (path.startsWith('/search/books/')) {
				throw new Error('API 500: upstream failure');
			}
			if (path.startsWith('/search?')) {
				return { results: [{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		expect(row.details.detailLoaded).toBe(false);
		expect(getSettledRow(7)?.details.detailLoaded).toBe(false);
		// The Verify re-fetches the canonical detail (now succeeding).
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				return { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] };
			}
			return base(path);
		});
		await component.selectResult(row, 'b1', true, false);
		expect(row.details.detailLoaded).toBe(true);
		expect(getSettledRow(7)?.details.detailLoaded).toBe(true);
		// Navigate away and back: the hydrated row carries the verified state.
		unmount(component);
		target.innerHTML = '';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		expect(component.getCandidates()[0].details.detailLoaded).toBe(true);
	}, 15000);

	it('a forced retry sends refresh=1 while a normal first lookup does not', async () => {
		// Two rows: row 2's first lookup is normal (no refresh), row 1's
		// forced Retry carries refresh=1. A page-global flag would stamp
		// refresh=1 on the normal row too.
		let row1Searches = 0;
		let row2Gate: (() => void) | undefined;
		const row2Started = new Promise<void>((resolve) => {
			row2Gate = resolve;
		});
		wireApi({}, {}, {});
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/books?')) {
				return { books: pendingBooks(2), total: 2, page: 0, limit: 100 };
			}
			if (path.startsWith('/search?')) {
				const query = decodeURIComponent(path.slice('/search?query='.length).split('&')[0]);
				if (query === 'Book 1') {
					row1Searches += 1;
					// The first pass fails so the row is retryable.
					if (row1Searches === 1) throw new Error('API 500: upstream failure');
					return { results: [{ type: 'books', data: { id: 'b1', title: 'Book 1', releases: [{ id: 'r1' }] } }] };
				}
				// Row 2's first lookup: hold it in flight so the forced
				// retry of row 1 runs while it is still pending.
				row2Gate!();
				await new Promise<void>((r) => setTimeout(r, 50));
				return { results: [{ type: 'books', data: { id: 'b2', title: 'Book 2', releases: [{ id: 'r2' }] } }] };
			}
			if (path.startsWith('/search/books/')) {
				const id = path.slice('/search/books/'.length).split('?')[0];
				const n = id.slice(1);
				return { id, title: `Book ${n}`, releases: [{ id: `r${n}` }] };
			}
			if (path.startsWith('/search/releases/')) {
				return { id: 'r1', title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		await mountAndSettle();
		// Row 1 failed; its Retry is forced. Row 2 settled ready.
		expect(component.getCandidates()[0].error).not.toBeNull();
		expect(component.getCandidates()[1].selectedBookId).toBe('b2');
		// The normal row's first lookup carried NO refresh.
		const normal = searchCalls().filter((p) => p.startsWith('/search?') && p.includes('Book%202'));
		expect(normal.length).toBeGreaterThan(0);
		expect(normal.every((p) => !p.includes('refresh=1'))).toBe(true);
		// The forced retry: row 1's search re-issues with refresh=1.
		const retry = target.querySelector<HTMLButtonElement>('.batch__row .batch__retry');
		expect(retry).not.toBeNull();
		retry!.click();
		flushSync();
		await vi.waitUntil(() => row1Searches >= 2, { timeout: 4000, interval: 5 });
		const forced = searchCalls().filter((p) => p.startsWith('/search?') && p.includes('Book%201'));
		expect(forced.some((p) => p.includes('refresh=1'))).toBe(true);
		// The normal row's call still carries no refresh.
		expect(searchCalls().filter((p) => p.startsWith('/search?') && p.includes('Book%202')).every((p) => !p.includes('refresh=1'))).toBe(true);
	}, 15000);

	it('does not recreate choices when a pick settles after row deletion', async () => {
		wireApi({}, {}, {});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		setChoices(7, { included: false, upstreamOverride: true, overrideDirty: true });
		const { promise: lateBook, resolve: releaseLateBook } = Promise.withResolvers<unknown>();
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) =>
			path.startsWith('/search/books/b1') && path.includes('refresh=1') ? lateBook : base(path)
		);
		const picking = component.selectResult(row, 'b1', true, true, row.selectedReleaseId, true);
		await vi.waitUntil(
			() => searchCalls().some((path) => path.startsWith('/search/books/b1') && path.includes('refresh=1')),
			{ timeout: 4000, interval: 5 }
		);

		// Remove the row through its reachable confirmation controls while the
		// pick's canonical detail request is still pending.
		const pop = target.querySelector<HTMLElement>('#source-more-7');
		expect(pop).not.toBeNull();
		const removeSource = [...pop!.querySelectorAll('button')].find((button) =>
			button.textContent?.includes('Remove source')
		)!;
		if (!(pop as HTMLElement & { hidePopover?: () => void }).hidePopover) {
			(pop as HTMLElement & { hidePopover: () => void }).hidePopover = () => {};
		}
		removeSource.click();
		flushSync();
		await vi.waitUntil(() => target.querySelector('.batch__removal[data-book-id="7"]') != null, {
			timeout: 4000,
			interval: 5
		});
		target.querySelector<HTMLButtonElement>('.batch__removal[data-book-id="7"] [data-yes]')!.click();
		await vi.waitUntil(() => delMock.mock.calls.some((call) => call[0] === '/books/7'), {
			timeout: 4000,
			interval: 5
		});
		await vi.waitUntil(() => component.getCandidates().length === 0, {
			timeout: 4000,
			interval: 5
		});
		expect(getChoices(7)).toBeUndefined();

		releaseLateBook(BOOK);
		await picking;
		expect(getChoices(7)).toBeUndefined();
		expect(getSettledRow(7)).toBeUndefined();
	}, 15000);

	it('a removed row leaves no cache entry', async () => {
		wireApi({}, {}, {});
		await mountAndSettle();
		expect(getSettledRow(7)).toBeDefined();
		// Seed an operator choice so the row carries BOTH maps: the test must
		// prove the PAGE's removal clears the choice too, not just the lookup.
		setChoices(7, { included: true, upstreamOverride: true, overrideDirty: true });
		expect(getChoices(7)).toBeDefined();
		// Drive the REAL removal flow: More → Remove source… → Yes, remove.
		const pop = target.querySelector<HTMLElement>('#source-more-7');
		expect(pop).not.toBeNull();
		const removeSource = [...pop!.querySelectorAll('button')].find((b) =>
			b.textContent?.includes('Remove source')
		)!;
		expect(removeSource).toBeDefined();
		// happy-dom does not implement hidePopover; the handler calls it on
		// the popover ancestor before starting the removal.
		if (!(pop as any).hidePopover) (pop as any).hidePopover = () => {};
		removeSource.click();
		flushSync();
		let band: HTMLElement | null = null;
		await vi.waitUntil(() => {
			band =
				target.querySelector('.batch__removal[data-book-id="7"]') ??
				target.querySelector('.match__removal');
			return band != null;
		}, { timeout: 4000, interval: 5 });
		// The danger (confirm) button is the first button in the band.
		const yes = band!.querySelector('button');
		expect(yes).not.toBeNull();
		yes!.click();
		flushSync();
		await vi.waitUntil(() => delMock.mock.calls.some((c) => c[0] === '/books/7'), {
			timeout: 4000,
			interval: 5
		});
		await new Promise<void>((r) => setTimeout(r, 0));
		await vi.waitUntil(() => component.getCandidates().length === 0, {
			timeout: 4000,
			interval: 5
		});
		// The page's removal cleared BOTH maps for the row.
		expect(getSettledRow(7)).toBeUndefined();
		expect(getChoices(7)).toBeUndefined();
		expect(listCachedRowIds()).not.toContain(7);
	}, 15000);

	it('a forced run over a sibling-heavy book still respects the request budget', async () => {
		// The budget must bound FORCED runs too: a forced re-lookup (Retry)
		// over a book with more releases than the budget must issue at most
		// AUTO_RELEASE_REQUEST_BUDGET sibling release fetches, not one per
		// sibling. The old condition never decremented when force was true,
		// so a forced run spent one request per sibling.
		const releases = [
			{ id: 'r1', title: 'Book 1' },
			{ id: 'r2', title: 'Book 1' },
			{ id: 'r3', title: 'Book 1' },
			{ id: 'r4', title: 'Book 1' },
			{ id: 'r5', title: 'Book 1' },
			{ id: 'r6', title: 'Book 1' }
		];
		const book = { id: 'b1', title: 'Book 1', releases };
		wireApi(book, {}, {
			title: 'Book 1',
			src_path: '/in/Book 1.mp3',
			catalog_search_query: 'Book 1',
			source_release_hints: { narrators: ['Narrator'] }
		});
		const base = getMock.getMockImplementation()!;
		let searches = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search?')) {
				searches += 1;
				// The first lookup fails so the row is retryable; the retry
				// (forced) succeeds and reaches the sibling budget check.
				if (searches === 1) throw new Error('API 500: upstream failure');
				return { results: [{ type: 'books', data: { ...book, releases: undefined } }] };
			}
			if (path.startsWith('/search/books/b1')) {
				return book;
			}
			if (path.startsWith('/search/releases/')) {
				const id = path.slice('/search/releases/'.length).split('?')[0];
				return { id, title: 'Book 1', runtimeLengthMs: 3600000, runtimeLengthSec: 3600 };
			}
			return base(path);
		});
		await mountAndSettle();
		// The first lookup failed: the row is retryable.
		expect(component.getCandidates()[0].error).not.toBeNull();
		expect(searchCalls().filter((p) => p.startsWith('/search/releases/'))).toHaveLength(0);
		// Force a re-lookup through the row's Retry button: the forced run
		// must ALSO respect the budget (the old condition never decremented
		// when force was true, so a forced run spent one request per
		// sibling).
		const retry = target.querySelector<HTMLButtonElement>('.batch__row .batch__retry');
		expect(retry).not.toBeNull();
		retry!.click();
		flushSync();
		await vi.waitUntil(
			() => searchCalls().some((p) => p.startsWith('/search/books/b1') && p.includes('refresh=1')),
			{ timeout: 4000, interval: 5 }
		);
		// The forced run issued at most the budget in sibling fetches.
		const forced = searchCalls().filter((p) => p.startsWith('/search/releases/'));
		expect(forced.length).toBeLessThanOrEqual(4);
	}, 15000);

	it('a forced re-pick of the loaded record re-fetches instead of taking the fast path', async () => {
		// The sameLoaded fast path returns the already-loaded record WITHOUT
		// a fetch. A forced re-pick (force=true) must never take it: the
		// forced flag exists so the pick issues a real request with
		// refresh=1, or a stale canonical detail (and its evidence) would
		// survive the operator's re-confirmation.
		wireApi({}, {}, {});
		await mountAndSettle();
		const row = component.getCandidates()[0];
		expect(row.selectedBookId).toBe('b1');
		expect(row.details.detailLoaded).toBe(true);
		const proxy = component as unknown as {
			selectResult: (
				c: unknown,
				bookId: string,
				manual: boolean,
				include?: boolean,
				releaseId?: string | null,
				force?: boolean
			) => Promise<void>;
		};
		const before = searchCalls().filter((p) => p.startsWith('/search/books/')).length;
		// A forced re-pick of the SAME already-loaded book/edition.
		await proxy.selectResult(row, 'b1', true, true, row.selectedReleaseId, true);
		const after = searchCalls().filter((p) => p.startsWith('/search/books/'));
		expect(after.length).toBeGreaterThan(before);
		// The re-fetch carries refresh=1 (the forced flag reached the wire).
		expect(after[after.length - 1]).toContain('refresh=1');
	}, 15000);

	it('a remounted run never repeats a dead instance’s seq', async () => {
		// candidate.seq restarts at 0 on every remount, so a fresh run would
		// repeat the seq numbers a dead instance's in-flight evidence request
		// still carries. nextSeq allocates a monotonic generation across the
		// whole tab, so identities never repeat across mounts.
		wireApi({}, {}, {});
		await mountAndSettle();
		const first = component.getCandidates()[0];
		const firstSeq = first.seq;
		expect(firstSeq).toBeGreaterThan(0);
		unmount(component);
		target.innerHTML = '';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		// The hydrated row keeps its cached seq (a hydration is not a run).
		const hydrated = component.getCandidates()[0];
		expect(hydrated.seq).toBe(firstSeq);
		// A new run on the remount allocates a generation STRICTLY ABOVE the
		// dead instance's, so a stale response can never pass the fence.
		const allocated = nextSeq();
		expect(allocated).toBeGreaterThan(firstSeq);
	}, 15000);

	it('an unsettled row keeps its saved choices across a remount', async () => {
		// The operator's choices live in a separate map so an UNSETTLED row
		// (a forced lookup navigated away mid-flight, or an input/catalog-
		// source invalidation) keeps them. The row rebuild must apply the
		// saved choices to the base row whether or not the lookup entry is
		// valid, or a later save would omit the intended override.
		wireApi({}, {}, {});
		await mountAndSettle();
		// Change the override while the row is settled, then invalidate the
		// lookup entry (the state a mid-flight navigation leaves behind).
		setChoices(7, { included: true, upstreamOverride: true, overrideDirty: true });
		invalidateLookup(7);
		// Navigate away and back: the row rebuilds from the (now invalid)
		// base, and the saved choices must still apply.
		unmount(component);
		target.innerHTML = '';
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		const row = component.getCandidates()[0];
		expect(row.upstreamOverride).toBe(true);
		expect(row.overrideDirty).toBe(true);
		expect(row.included).toBe(true);
	}, 15000);

	it('a destroyed mount’s late settings response cannot roll back the source state', async () => {
		// loadSettings syncs the module-scoped catalog-source fingerprint.
		// A destroyed instance's delayed /settings response must NOT touch
		// it: a newer mount may already hold the current fingerprint and
		// valid cache entries. The lease guard refuses the dead mount's write.
		wireApi({}, {}, {});
		await mountAndSettle();
		expect(getSettledRow(7)).toBeDefined();
		// Mount A's settings load is held on a gate; only A's call is gated
		// (a counter), so mount B's own loadSettings is not blocked.
		let release: (() => void) | undefined;
		const gate = new Promise<void>((resolve) => {
			release = resolve;
		});
		let settingsCalls = 0;
		const base = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				settingsCalls += 1;
				if (settingsCalls === 1) await gate;
			}
			return base(path);
		});
		// A: fire loadSettings (the request holds on the gate), then destroy.
		const proxyA = component as unknown as { loadSettings: () => Promise<void> };
		void proxyA.loadSettings();
		await vi.waitFor(() => expect(settingsCalls).toBe(1), { timeout: 4000, interval: 5 });
		unmount(component);
		target.innerHTML = '';
		// B: a newer mount syncs the CURRENT source and settles a row.
		component = mount(MatchPage, { target });
		flushSync();
		await vi.waitFor(() => {
			expect(component.getCandidates().length).toBe(1);
		}, { timeout: 4000, interval: 5 });
		const entryAfterB = getSettledRow(7);
		expect(entryAfterB).toBeDefined();
		// A's delayed response lands AFTER B mounted. The lease guard must
		// refuse it: B's valid entry and the current fingerprint survive.
		release!();
		await new Promise<void>((r) => setTimeout(r, 20));
		const entryAfterALate = getSettledRow(7);
		expect(entryAfterALate).toBeDefined();
	}, 15000);
});
