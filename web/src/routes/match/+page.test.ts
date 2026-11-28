import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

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

vi.mock('#lib/api.js', () => ({
	get: getMock,
	post: postMock,
	put: putMock,
	del: vi.fn(),
	ApiError: class ApiError extends Error {}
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
		[key: string]: unknown;
	}) => {
		const el = document.createElement('button');
		el.className = props.class ?? '';
		// A Svelte function component runs once; `disabled`/`loading` change
		// later, so expose them as live getters reading the props proxy.
		Object.defineProperty(el, 'disabled', {
			get: () => props.disabled || props.loading,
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
		Modal: Null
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

// Test-controlled resolution for a single canonical detail fetch: when the
// active wireApi uses delayedDetail, /search/books/ resolves through this
// gate so a test can park a pick mid-flight (the selection-change race).
let detailGate: (() => Promise<unknown>) | null = null;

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
	delayedDetail = false,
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
			// With a delayed detail the test controls the resolution, so a
			// pick issued before a save can still land during the save's
			// preflight await (the selection-change race under test).
			if (delayedDetail && detailGate) return detailGate();
			return book;
		}
		if (path.startsWith('/search/releases/')) {
			return release;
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
});

describe('match ASIN fast path', () => {
	let target: HTMLElement;
	let mountTarget: HTMLElement | null = null;
	let component: Record<string, any>;

	beforeEach(() => {
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		gotoMock.mockReset();
		detailGate = null;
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

	// Lets the fire-and-forget save's catch + re-throw run, then yields one
	// MACROtask turn (setTimeout 0, as in mountAndSettle) so Node's
	// unhandledRejection-detection tick (a nextTick) fires while the test's
	// handler is still registered — removing the handler before that tick
	// would surface the abort's rejection as an unhandled error.
	async function drain() {
		await new Promise<void>((r) => setTimeout(r, 0));
	}

	it('resolves a present source ASIN via the by-asin endpoint (no title search)', async () => {
		wireApi({}, {}, { source_asin: { status: 'present', value: 'B00B5HZGUG' } });
		await mountAndSettle();
		expect(callsWith('/search/by-asin/')).toEqual(['/search/by-asin/B00B5HZGUG']);
		expect(callsWith('/search?')).toEqual([]);
		// The auto-selection must explain itself as ASIN-based, not
		// title-based: the operator sees which evidence produced the pick.
		// The VISIBLE badge button carries the attribution (the hidden
		// popover does too); the neutral fallback must not win here.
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
				throw new Error('API 404: no catalog record for this ASIN');
			}
		);
		await mountAndSettle();
		expect(callsWith('/search/by-asin/')).toHaveLength(1);
		expect(callsWith('/search?')).toHaveLength(1);
	});

	it('falls back to title search when the ASIN lookup 502s', async () => {
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => {
				throw new Error('API 502: audiobookdb ASIN lookup: boom');
			}
		);
		await mountAndSettle();
		expect(callsWith('/search/by-asin/')).toHaveLength(1);
		expect(callsWith('/search?')).toHaveLength(1);
	});

	it('skips the ASIN fast path when source_asin is not present', async () => {
		// 'ambiguous' carries no value; 'missing'/'unknown' likewise.
		wireApi({}, {}, { source_asin: { status: 'ambiguous', count: 2 } });
		await mountAndSettle();
		expect(callsWith('/search/by-asin/')).toEqual([]);
		expect(callsWith('/search?')).toHaveLength(1);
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
		// The detail fetch (with `external` include) must have run for the
		// resolved book, so the save payload is repaired, not the raw hit.
		expect(callsWith('/search/books/')).toEqual(['/search/books/b1?include=releases,people,series,images,external,genres']);
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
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
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		save!.click();
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.publisher).toBe('');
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
		// is still rendered with the ASIN attribution on the badge.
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

	it('retries the canonical detail on save and sends the verified ASIN (not a clear)', async () => {
		// The by-asin hit lacks `external`; the initial detail fetch 500s,
		// so the candidate keeps the hit with detailLoaded=false. Saving
		// must RE-fetch the canonical detail before any PUT: the save then
		// carries the verified ASIN, never a clearing '' derived from the
		// unverified hit.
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
		// The detail fetch ran once (and failed) during autoMatch: the
		// candidate is still savable on the by-asin hit (which carries the
		// SAME `external` ASIN as the canonical detail, so the resolved
		// path is stable across the preflight refetch).
		expect(callsWith('/search/books/')).toHaveLength(1);
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		save!.click();
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		// The preflight re-fetch succeeded (second detail call), so the
		// canonical detail — not the hit — supplied the ASIN.
		expect(callsWith('/search/books/')).toHaveLength(2);
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
	});

	it('aborts the whole save when the canonical detail cannot be verified', async () => {
		// The by-asin hit lacks `external` and the canonical detail 500s
		// every time. Saving must retry the detail, find it still failing,
		// and abort BEFORE any PUT — a partial save would clear the
		// ASIN from an unverified book. The page names the failure.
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
		// saveMatches re-throws after setting pageError (its pre-existing
		// contract); the fire-and-forget onclick leaves that rejection
		// unhandled, so scope a process handler to absorb it for this test.
		const onUnhandled = () => {};
		process.on('unhandledRejection', onUnhandled);
		try {
			const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
			expect(save).not.toBeNull();
			save!.click();
			// The pageError surfaces as the alert container (the Alert slot
			// is mocked to null, so the message text itself does not render).
			await vi.waitUntil(
				() => mountTarget?.querySelector('.match__alert') != null,
				{ timeout: 4000, interval: 5 }
			);
			// Nothing was saved: the preflight aborted before the PUT batch.
			expect(putMock.mock.calls).toHaveLength(0);
			expect(gotoMock).not.toHaveBeenCalled();
		} finally {
			process.off('unhandledRejection', onUnhandled);
		}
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

	it('ignores a search-result pick during the save preflight (no mixed book/release)', async () => {
		// While saveMatches preflights (saving=true), a search-result pick
		// must be ignored: the guard on pickSearchResult blocks it, so the
		// save proceeds with the ORIGINAL, consistent selection — never a
		// payload that pairs the old book with the new pick's release.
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
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] }, // same ASIN as canonical detail (stable resolved path)
			{},
			b2 // the title-search hit the operator would pick
		);
		// The canonical b1 detail 500s on the FIRST fetch (during autoMatch,
		// leaving the candidate unverified) and is gated afterwards (so the
		// save's preflight refetch parks).
		const base = getMock.getMockImplementation()!;
		let b1Calls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/b1')) {
				b1Calls += 1;
				if (b1Calls === 1) throw new Error('API 500: internal server error');
				if (detailGate) return detailGate();
				return base(path);
			}
			if (path.startsWith('/search/books/b2')) return b2;
			return base(path);
		});
		await mountAndSettle();
		// autoMatch's detail fetch 500ed: the candidate keeps the by-asin
		// hit with detailLoaded=false, so the save must preflight (refetch).
		expect(callsWith('/search/books/')).toContain('/search/books/b1?include=releases,people,series,images,external,genres');
		// The catalog search is a focused-mode control.
		await enterFocused();
		// Park the preflight refetch, then surface the b2 search hit.
		const { promise, resolve } = Promise.withResolvers<unknown>();
		detailGate = () =>
			promise.then(() => base('/search/books/b1?include=releases,people,series,images,external,genres'));
		const input = mountTarget?.querySelector<HTMLInputElement>('#catalog-search');
		expect(input).not.toBeNull();
		input!.value = 'Other';
		input!.dispatchEvent(new Event('input', { bubbles: true }));
		input!.dispatchEvent(new Event('blur', { bubbles: true }));
		input!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
		await vi.waitUntil(
			() => (mountTarget?.querySelectorAll('button.match__hit')?.length ?? 0) > 0,
			{ timeout: 4000, interval: 5 }
		);
		// Start the save: the preflight refetch of b1 parks on the gate.
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		save!.click();
		await vi.waitUntil(
			() => b1Calls >= 2, // the preflight's second b1 fetch has started
			{ timeout: 4000, interval: 5 }
		);
		// A pick issued while the save is in flight is guarded away: it must
		// NOT change the selection (pickSearchResult's saving guard).
		const hit = mountTarget?.querySelectorAll<HTMLButtonElement>('button.match__hit')[0];
		expect(hit).not.toBeNull();
		hit!.click();
		// Resolve the preflight: the save proceeds with the ORIGINAL (b1)
		// selection, consistent book + release.
		resolve(undefined);
		await vi.waitUntil(() => putMock.mock.calls.length > 0, { timeout: 4000, interval: 5 });
		// The pick was ignored: the saved ASIN is b1's, not b2's.
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
		expect(gotoMock).toHaveBeenCalled();
	});

	it('keeps detailLoaded=false for a by-ASIN fallback hit re-picked from the cache', async () => {
		// The by-asin hit (lacking `external`) is served from `hydration`
		// when the SAME book is re-picked (selectResult's sameLoaded branch).
		// That re-pick must NOT mark the book canonical: the cache write
		// carries the candidate's own detailLoaded (false), so a later save
		// still runs the ASIN preflight instead of clearing the ASIN.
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
		// Now save. If the re-pick had (wrongly) marked the book canonical
		// (detailLoaded=true), the preflight would skip the refetch and the
		// save would PUT a clearing asin. With detailLoaded=false the
		// preflight re-fetches, 500s, and aborts BEFORE any PUT.
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		const onUnhandled = () => {};
		process.on('unhandledRejection', onUnhandled);
		try {
			save!.click();
			await vi.waitUntil(
				() => mountTarget?.querySelector('.match__alert') != null,
				{ timeout: 4000, interval: 5 }
			);
			// Nothing saved: the preflight aborted before the PUT batch.
			expect(putMock.mock.calls).toHaveLength(0);
			// The preflight refetch RAN (detailCalls > 1) -> the re-picked
			// book was NOT treated as canonical.
			expect(detailCalls).toBeGreaterThan(1);
		} finally {
			// The fire-and-forget save re-throws after setting pageError; let
			// that rejection be handled (by the handler above) before it is
			// removed, so it does not surface as an unhandled rejection.
			await drain();
			process.off('unhandledRejection', onUnhandled);
		}
	});

	it('retries the save (not a reload), scoped to the approved sources', async () => {
		// The ASIN-verification failure (book 7's detail 500s) sets pageRetry
		// to a re-save. The retry must be SCOPED to the sources approved for
		// that save: book 8 is un-included when the save fails, then included
		// before the retry. An unscoped retry would recompute isSavable and
		// queue book 8 (now savable); a scoped retry saves book 7 only.
		// Book 7's detail 500s on the autoMatch + first-save fetches, then
		// SUCCEEDS on the retry — so the scoped retry actually PUTs book 7,
		// and the scoping difference (book 8's PUT) is observable.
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
			false,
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
		let b1Calls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/b1')) {
				b1Calls += 1;
				// Book 7's detail 500s on the first two fetches (autoMatch
				// + first save's preflight), then succeeds on the retry.
				if (b1Calls <= 2) throw new Error('API 500: internal server error');
				return base(path);
			}
			if (path.startsWith('/search/books/b8')) return b8;
			return base(path);
		});
		await mountAndSettle();
		// Book 7's detail 500ed (unverified); book 8 resolved (savable).
		// Stay in batch mode: every row's include checkbox renders there, so
		// book 8 can be un-included/re-included (the focused editor shows
		// only the active candidate).
		expect(b1Calls).toBe(1);
		const include8 = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include second.mp3 in this save"]'
		);
		expect(include8).not.toBeNull();
		// Un-include book 8 so the failed save's approved set is book 7 only.
		include8!.click();
		flushSync();
		const onUnhandled = () => {};
		process.on('unhandledRejection', onUnhandled);
		try {
			const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
			expect(save).not.toBeNull();
			save!.click();
			// The first save's preflight re-fetches book 7 (500s): the page
			// error surfaces with a Retry button.
			let retryBtn: HTMLButtonElement | null = null;
			await vi.waitUntil(
				() => {
					retryBtn = mountTarget?.querySelector<HTMLButtonElement>('.match__alert-retry') ?? null;
					return retryBtn != null;
				},
				{ timeout: 4000, interval: 5 }
			);
			expect(retryBtn).not.toBeNull();
			expect(putMock.mock.calls).toHaveLength(0);
			// Now include book 8: it is savable, but NOT in the failed
			// save's approved set.
			include8!.click();
			flushSync();
			// Clicking Retry re-runs the save SCOPED to book 7: book 7's
			// detail fetch succeeds this time, so book 7 is PUT — and book 8
			// is NOT (an unscoped retry would PUT it too).
			retryBtn!.click();
			await vi.waitUntil(
				() => putMock.mock.calls.length > 0,
				{ timeout: 4000, interval: 5 }
			);
			// The retry re-ran the save, not a reload: the pending-list GET
			// ran exactly once (the initial load).
			const pendingGets = getMock.mock.calls.filter(
				(c) => (c[0] as string).startsWith('/books?')
			).length;
			expect(pendingGets).toBe(1);
			// Exactly one PUT, for book 7 — the scoped, approved source.
			expect(putMock.mock.calls).toHaveLength(1);
			expect(putMock.mock.calls[0][0]).toBe('/books/7');
			// Book 8 (now savable) was NOT queued by the scoped retry.
			expect(putMock.mock.calls.some((c) => (c[0] as string).includes('/books/8'))).toBe(false);
		} finally {
			// Let any in-flight fire-and-forget work settle before the handler
			// is removed, so a rejection does not surface as an unhandled error.
			await drain();
			process.off('unhandledRejection', onUnhandled);
		}
	});

	it('hides Retry when the scoped retry finds the batch changed', async () => {
		// The ASIN-verification failure (book 7's detail 500s) sets pageRetry
		// to a scoped re-save. If the operator then un-includes the approved
		// source, the scope is STALE: the re-save must reject it with a
		// "batch changed" error and HIDE the Retry button — a reload (the
		// alert's fallback) would discard the operator's unsaved selections,
		// and a re-save is meaningless until they re-review.
		wireApi(
			{},
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			() => ({ ...BOOK, external: [] }), // by-asin hit (book + release set)
			{},
			{},
			undefined,
			false
		);
		const base = getMock.getMockImplementation()!;
		let b1Calls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/b1')) {
				b1Calls += 1;
				// The detail 500s on every fetch (autoMatch + save preflight).
				if (b1Calls <= 2) throw new Error('API 500: internal server error');
				return base(path);
			}
			return base(path);
		});
		await mountAndSettle();
		// Book 7 is savable (by-asin hit: book + release set) but unverified
		// (detail 500s). Its include checkbox renders in batch mode.
		expect(b1Calls).toBe(1);
		const include7 = mountTarget?.querySelector<HTMLInputElement>(
			'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
		);
		expect(include7).not.toBeNull();
		const onUnhandled = () => {};
		process.on('unhandledRejection', onUnhandled);
		try {
			const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
			expect(save).not.toBeNull();
			save!.click();
			// The first save's preflight re-fetches book 7 (500s): the page
			// error surfaces WITH a Retry button (the scoped re-save).
			let retryBtn: HTMLButtonElement | null = null;
			await vi.waitUntil(
				() => {
					retryBtn = mountTarget?.querySelector<HTMLButtonElement>('.match__alert-retry') ?? null;
					return retryBtn != null;
				},
				{ timeout: 4000, interval: 5 }
			);
			expect(retryBtn).not.toBeNull();
			expect(putMock.mock.calls).toHaveLength(0);
			// Now un-include the approved source: the failed save's scope
			// (book 7) is no longer savable. Re-query the checkbox in case
			// the DOM re-rendered after the save failed.
			const include7Now = mountTarget?.querySelector<HTMLInputElement>(
				'input[aria-label="Include Winter’s Lament.mp3 in this save"]'
			);
			expect(include7Now).not.toBeNull();
			include7Now!.click();
			flushSync();
			// Clicking Retry re-runs the save SCOPED to book 7, which is no
			// longer savable — the scope check rejects it with the "batch
			// changed" error and hides the Retry button.
			retryBtn!.click();
			flushSync();
			// The "batch changed" error renders its alert container, and the
			// Retry button is HIDDEN (onretry is undefined; the stub exposes
			// a live `hidden` getter, the real Alert removes the button).
			expect(mountTarget?.querySelector('.match__alert')).not.toBeNull();
			const retryAfter = mountTarget?.querySelector<HTMLButtonElement>('.match__alert-retry');
			expect(retryAfter).not.toBeNull();
			expect(retryAfter!.hidden).toBe(true);
			// No save ran, and no reload was triggered by the rejection.
			expect(putMock.mock.calls).toHaveLength(0);
			const pendingGets = getMock.mock.calls.filter(
				(c) => (c[0] as string).startsWith('/books?')
			).length;
			expect(pendingGets).toBe(1);
		} finally {
			// Let any in-flight fire-and-forget work settle before the handler
			// is removed, so a rejection does not surface as an unhandled error.
			await drain();
			process.off('unhandledRejection', onUnhandled);
		}
	});

	it('aborts the save when the canonical detail changes the resolved output path', async () => {
		// A by-ASIN fallback hit lacks `external` (no ASIN); with a
		// {title}/{asin} scheme the preview the operator sees has no ASIN.
		// The save's preflight fetches the canonical detail, which
		// DISCOVERS the ASIN — the resolved path changes. The save must
		// abort BEFORE any PUT (the operator never approved the new name),
		// set the "verified catalog details changed the output name" page
		// error, hide the Retry action, and keep Save DISABLED until the
		// preview resolves to the new path. Once it does, a second save
		// PUTs the verified ASIN.
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			// The by-asin hit is {...BOOK} — no `external` (unverified).
			undefined,
			{}
		);
		const base = getMock.getMockImplementation()!;
		// The scheme uses {asin}, so the discovered ASIN changes the path.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				return { output_scheme: '{title}/{asin}', output_dir: '/out' };
			}
			return base(path);
		});
		let detailCalls = 0;
		const base2 = getMock.getMockImplementation()!;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				// The detail 500s on the autoMatch fetch (call 1), leaving
				// the candidate unverified (detailLoaded=false). The
				// preflight refetch (call 2) SUCCEEDS with the canonical
				// detail, which carries `external` — the path change.
				if (detailCalls === 1) throw new Error('API 500: internal server error');
				return base2(path);
			}
			return base2(path);
		});
		await mountAndSettle();
		// The detail 500ed on autoMatch: the candidate is unverified.
		expect(callsWith('/search/books/')).toHaveLength(1);
		// The unverified note is visible.
		expect(mountTarget?.querySelector('.match__output-unverified')).not.toBeNull();
		const onUnhandled = () => {};
		process.on('unhandledRejection', onUnhandled);
		try {
			// The preview is dispatched on a timer; the operator cannot
			// save until it settles (Save is disabled until the scheme is
			// resolved). Wait for the approved (no-ASIN) path to render.
			await vi.waitUntil(
				() => (mountTarget?.querySelector('.match__output')?.textContent ?? '').includes('Winter’s Lament'),
				{ timeout: 4000, interval: 5 }
			);
			const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
			expect(save).not.toBeNull();
			expect(save!.disabled).toBe(false);
			save!.click();
			// The preflight refetch SUCCEEDS (call 2) but the resolved
			// path changed (the by-asin hit had no ASIN, the canonical
			// detail does): the save aborts BEFORE any PUT.
			await vi.waitUntil(
				() => mountTarget?.querySelector('.match__alert') != null,
				{ timeout: 4000, interval: 5 }
			);
			expect(putMock.mock.calls).toHaveLength(0);
			// The Retry button is HIDDEN (the operator must review the
			// updated preview and press Save again).
			const retryBtn = mountTarget?.querySelector<HTMLButtonElement>('.match__alert-retry');
			expect(retryBtn).not.toBeNull();
			expect(retryBtn!.hidden).toBe(true);
			// The candidate is now loaded (detailLoaded=true) with the
			// canonical detail: the unverified note is gone.
			expect(mountTarget?.querySelector('.match__output-unverified')).toBeNull();
			// The re-approval gate: Save is DISABLED while the preview
			// has not resolved to the new (ASIN) path yet.
			const saveDisabled = () => {
				const s = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
				return s?.disabled ?? true;
			};
			// The preview effect re-runs from the updated details and
			// resolves the ASIN path; once it does, the expected path
			// matches and Save re-enables.
			await vi.waitUntil(() => !saveDisabled(), { timeout: 4000, interval: 5 });
			// The preview now shows the ASIN path.
			const previewName = mountTarget?.querySelector('.match__output');
			expect(previewName?.textContent).toContain('B00B5HZGUG');
			// A SECOND save (re-approval satisfied) PUTs the verified ASIN.
			const save2 = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
			expect(save2).not.toBeNull();
			save2!.click();
			await vi.waitUntil(
				() => putMock.mock.calls.length > 0,
				{ timeout: 4000, interval: 5 }
			);
			const body = putMock.mock.calls[0][1] as Record<string, unknown>;
			expect(body.asin).toBe('B00B5HZGUG');
		} finally {
			await drain();
			process.off('unhandledRejection', onUnhandled);
		}
	});

	it('saves when the resolved path is unchanged across the preflight (no-change case)', async () => {
		// Scheme {title}: the canonical detail DISCOVERS an ASIN the by-asin
		// hit lacked, but the configured scheme does not use {asin}, so the
		// resolved path is identical. The save must NOT abort and PUTs on
		// the first attempt (no re-approval gate).
		wireApi(
			{ external: [{ type: 'amazon', id: 'B00B5HZGUG' }] },
			{},
			{ source_asin: { status: 'present', value: 'B00B5HZGUG' } },
			// The by-asin hit is {...BOOK} — no `external` (unverified).
			undefined,
			{}
		);
		const base = getMock.getMockImplementation()!;
		let detailCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/search/books/')) {
				detailCalls += 1;
				// The detail 500s on the autoMatch fetch (call 1), leaving
				// the candidate unverified. The preflight refetch (call 2)
				// SUCCEEDS with the canonical detail (which has the ASIN),
				// but the {title} path is unchanged — no abort.
				if (detailCalls === 1) throw new Error('API 500: internal server error');
				return base(path);
			}
			return base(path);
		});
		await mountAndSettle();
		expect(callsWith('/search/books/')).toHaveLength(1);
		const save = mountTarget?.querySelector<HTMLButtonElement>('button.match__save');
		expect(save).not.toBeNull();
		save!.click();
		// The preflight refetch succeeds with an UNCHANGED resolved path:
		// the save proceeds and PUTs on the first attempt.
		await vi.waitUntil(
			() => putMock.mock.calls.length > 0,
			{ timeout: 4000, interval: 5 }
		);
		const body = putMock.mock.calls[0][1] as Record<string, unknown>;
		expect(body.asin).toBe('B00B5HZGUG');
		// No page error (the resolved path did not change).
		expect(mountTarget?.querySelector('.match__alert')).toBeNull();
		// No re-approval gate was set: Save stays enabled.
		expect(save!.disabled).toBe(false);
	});
});
