import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
// vi.mock hoists above these, so the factory can name them directly.
import ProbeAlert from './ProbeAlert.svelte';
import ProbeButton from './ProbeButton.svelte';

const { getMock, putMock } = vi.hoisted(() => ({
	getMock: vi.fn(),
	putMock: vi.fn()
}));

vi.mock('#lib/api.js', () => ({
	get: getMock,
	post: vi.fn(),
	put: putMock,
	del: vi.fn(),
	ApiError: class ApiError extends Error {}
}));

// The enable-retry contract under test lives in the script, so the
// page's presentational imports stub out. Alert and Button render just
// enough (the children + actions snippets, a clickable button that
// respects `loading`) to drive the flow.
vi.mock('#lib/components/index.js', () => ({
	PageHeader: () => null,
	Alert: ProbeAlert,
	ErrorDetail: () => null,
	Button: ProbeButton,
	Skeleton: () => null,
	EmptyState: () => null
}));
vi.mock('@lucide/svelte', () => ({
	ChevronUp: () => null,
	ChevronDown: () => null,
	Folder: () => null,
	FileAudio: () => null,
	File: () => null
}));

import ImportPage from './+page.svelte';

function settingsFixture(): Record<string, unknown> {
	return {
		m4b_merge_binary: 'm4b-merge',
		input_dir: '/in',
		output_dir: '/out',
		completed_dir: '',
		num_cpus: 1,
		output_scheme: '{author}/{title}',
		region: 'us',
		indexing_enabled: false
	};
}

describe('import index-enable failure recovery', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		putMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories')) return { path: '/in', entries: [] };
			return {};
		});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		try {
			unmount(component);
		} catch {
			// not mounted (an earlier step failed)
		}
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage() {
		component = mount(ImportPage, { target });
		flushSync();
		// Settle the mount-time load chain: settings -> directory listing.
		await vi.advanceTimersByTimeAsync(0);
	}

	function enableButton(): HTMLButtonElement {
		const button = [...target.querySelectorAll('button')].find(
			b => b.textContent?.trim() === 'Enable index'
		);
		if (!button) throw new Error('Enable index button not rendered');
		return button;
	}

	function putCount(): number {
		return putMock.mock.calls.filter(c => c[0] === '/settings').length;
	}

	it('keeps the Enable button usable after a failed PUT, so the retry path works', async () => {
		putMock.mockRejectedValue(new Error('network down'));
		await mountPage();

		const button = enableButton();
		expect(button.disabled).toBe(false);

		button.click();
		await vi.advanceTimersByTimeAsync(0);
		expect(putCount()).toBe(1);
		// The failure is reported with the original message...
		expect(target.textContent).toContain(
			"Couldn't enable source indexing. Check your connection and try again."
		);
		// ...and the busy flag must NOT survive the failure: the button is
		// clickable again (the loading guard at the top of enableIndex used
		// to block every retry once the first PUT failed).
		await vi.advanceTimersByTimeAsync(0);
		expect(button.disabled).toBe(false);

		button.click();
		await vi.advanceTimersByTimeAsync(0);
		expect(putCount()).toBe(2);
	});

	it('clears the busy flag on a successful PUT as well', async () => {
		putMock.mockResolvedValue({ ...settingsFixture(), indexing_enabled: true });
		await mountPage();

		enableButton().click();
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(0);
		expect(putCount()).toBe(1);
		// Success: the busy flag clears — the flow advanced past the PUT
		// instead of wedging the button in loading state. The re-init
		// may re-render the prompt, so re-query: no disabled Enable
		// button may remain.
		const after = [...target.querySelectorAll('button')].find(
			b => b.textContent?.trim() === 'Enable index'
		);
		if (after) expect(after.disabled).toBe(false);
	});
});

describe('import enabled-index listing', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		// The fixture's last_run_at is 12:00:00; "now" sits 10 s after it
		// so the state is fresh and the append-while-browse staleness
		// refresh (60 s) does not fire.
		vi.setSystemTime(new Date('2026-11-10T12:00:10Z'));
		getMock.mockReset();
		putMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return { ...settingsFixture(), indexing_enabled: true };
			if (path.startsWith('/directories')) {
				// The server's indexed response shape: entries carry
				// evidence, plus the scan state.
				return {
					path: '/in',
					entries: [
						{
							name: 'book-a',
							type: 'dir',
							path: '/in/book-a',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { asin: { status: 'present', value: 'B0AAAA0001' }, title: 'Book A' }
						},
						{
							name: 'loose.m4b',
							type: 'file',
							path: '/in/loose.m4b',
							size: 123,
							mod_time: '2026-01-03T03:04:05Z',
							evidence: { title: 'Loose' }
						}
					],
					index: {
						root: '/in',
						entries: 2,
						last_run_at: '2026-11-10T12:00:00Z',
						status: 'done',
						detail: '',
						generation: 7
					}
				};
			}
			return {};
		});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		try {
			unmount(component);
		} catch {
			// not mounted (an earlier step failed)
		}
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage() {
		component = mount(ImportPage, { target });
		flushSync();
		// Settle the mount-time load chain: settings -> directory listing.
		await vi.advanceTimersByTimeAsync(0);
	}

	it('requests the listing with ?index=1 and renders the indexed state and entries', async () => {
		await mountPage();

		// The index flag rides on the directory request.
		const directoryCalls = getMock.mock.calls.filter((c) =>
			typeof c[0] === 'string' && c[0].startsWith('/directories')
		);
		expect(directoryCalls.length).toBeGreaterThan(0);
		for (const call of directoryCalls) {
			expect(call[0]).toContain('index=1');
		}

		// Entries from the indexed response render (dirs first, name
		// ascending — the sort is deterministic for this fixture).
		expect(target.textContent).toContain('book-a');
		expect(target.textContent).toContain('loose.m4b');
		// Evidence columns render the stored projection: the ASIN badge
		// and the title.
		expect(target.textContent).toContain('B0AAAA0001');
		expect(target.textContent).toContain('Book A');

		// The indexed state's status line renders: the done terminal with
		// a last_run_at reads "N indexed · <date>", so "indexed" is
		// present and the no-state fallback is not.
		expect(target.textContent).toContain('2 indexed');
		expect(target.textContent).not.toContain('Not indexed yet');
	});
});

describe('import ASIN-detected filter', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		vi.setSystemTime(new Date('2026-11-10T12:00:10Z'));
		getMock.mockReset();
		putMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return { ...settingsFixture(), indexing_enabled: true };
			if (path.startsWith('/directories')) {
				return {
					path: '/in',
					entries: [
						{
							name: 'book-a',
							type: 'dir',
							path: '/in/book-a',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { asin: { status: 'present', value: 'B0AAAA0001' }, title: 'Book A' }
						},
						{
							name: 'book-b',
							type: 'dir',
							path: '/in/book-b',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { asin: { status: 'ambiguous', count: 3 }, title: 'Book B' }
						},
						{
							name: 'book-c',
							type: 'dir',
							path: '/in/book-c',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { asin: { status: 'missing' } }
						},
						{
							name: 'book-d',
							type: 'dir',
							path: '/in/book-d',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { title: 'Book D' }
						},
						{
							name: 'loose.m4b',
							type: 'file',
							path: '/in/loose.m4b',
							size: 123,
							mod_time: '2026-01-03T03:04:05Z',
							evidence: { title: 'Loose' }
						}
					],
					index: {
						root: '/in',
						entries: 5,
						last_run_at: '2026-11-10T12:00:00Z',
						status: 'done',
						detail: '',
						generation: 7
					}
				};
			}
			return {};
		});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		try {
			unmount(component);
		} catch {
			// not mounted (an earlier step failed)
		}
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage() {
		component = mount(ImportPage, { target });
		flushSync();
		await vi.advanceTimersByTimeAsync(0);
	}

	function asinCheckbox(): HTMLInputElement {
		// The accessible name flips with state ("ASIN only: filter to
		// entries with a detected ASIN" unchecked, "Show all entries"
		// checked), so match either and assert the label content separately
		// where it matters.
		const checkbox = target.querySelector(
			'input[type="checkbox"][aria-label="ASIN only: filter to entries with a detected ASIN"], input[type="checkbox"][aria-label="Show all entries"]'
		) as HTMLInputElement | null;
		if (!checkbox) throw new Error('ASIN checkbox not rendered');
		return checkbox;
	}

	function rowNames(): string[] {
		return [...target.querySelectorAll('.import-entry__name')].map((el) =>
			el.textContent?.trim() ?? ''
		);
	}

	it('shows only entries with a detected ASIN (present or ambiguous) when checked', async () => {
		await mountPage();
		// Baseline: every directory and file is visible, and the control
		// offers the filter action while unchecked.
		expect(rowNames().sort()).toEqual(['book-a', 'book-b', 'book-c', 'book-d', 'loose.m4b']);
		expect(asinCheckbox().closest('label')?.textContent?.trim()).toBe('ASIN only');

		const box = asinCheckbox();
		box.checked = true;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);

		// present and ambiguous survive; missing, evidence-less, and
		// the file without evidence drop out.
		expect(rowNames().sort()).toEqual(['book-a', 'book-b']);
		expect(asinCheckbox().checked).toBe(true);
		// Checked, the control offers the way back to the full listing.
		expect(asinCheckbox().closest('label')?.textContent?.trim()).toBe('Show all');
	});

	it('unchecking restores the full listing', async () => {
		await mountPage();
		const box = asinCheckbox();
		box.checked = true;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames()).toEqual(['book-a', 'book-b']);

		box.checked = false;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames().sort()).toEqual(['book-a', 'book-b', 'book-c', 'book-d', 'loose.m4b']);
		expect(asinCheckbox().checked).toBe(false);
	});

	it('combines with the search filter', async () => {
		await mountPage();
		const searchInput = target.querySelector('input[type="search"]') as HTMLInputElement;
		const box = asinCheckbox();
		box.checked = true;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		searchInput.value = 'book-a';
		searchInput.dispatchEvent(new Event('input', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames()).toEqual(['book-a']);

		// The name search alone still matches everything containing it,
		// even without an ASIN: uncheck the ASIN filter.
		box.checked = false;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames()).toEqual(['book-a']);

		// Now search for a no-ASIN name: the ASIN filter drops it. The
		// listing carries evidence-less rows (book-d, loose.m4b), so the
		// empty state must not claim a definitive ASIN absence; it shows
		// the plain "No entries match your filter." message. Clear resets
		// both filters.
		box.checked = true;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		searchInput.value = 'book-c';
		searchInput.dispatchEvent(new Event('input', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames()).toEqual([]);
		expect(target.textContent).toContain('No entries match your filter');
		expect(target.textContent).not.toContain('No entries with an ASIN');

		const clear = [...target.querySelectorAll('button')].find(
			(b) => b.textContent?.trim() === 'Clear filter'
		);
		expect(clear).toBeTruthy();
		clear!.click();
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames().sort()).toEqual(['book-a', 'book-b', 'book-c', 'book-d', 'loose.m4b']);
		expect(asinCheckbox().checked).toBe(false);
		expect(searchInput.value).toBe('');
	});

	it('hides the ASIN filter when indexing is off, so it cannot filter on absent evidence', async () => {
		// The default settingsFixture has indexing_enabled: false, so the
		// listing carries no ASIN evidence and the filter must not appear.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories')) {
				return {
					path: '/in',
					entries: [
						{ name: 'book-a', type: 'dir', path: '/in/book-a', size: 0, mod_time: '2026-01-02T03:04:05Z' }
					]
				};
			}
			return {};
		});
		await mountPage();
		expect(
			target.querySelector(
				'input[type="checkbox"][aria-label="ASIN only: filter to entries with a detected ASIN"], input[type="checkbox"][aria-label="Show all entries"]'
			)
		).toBeNull();
	});

	it('hides the ASIN filter for a filesystem-fallback listing even with indexing on', async () => {
		// Indexing is on, but the listing is a filesystem fallback (plain
		// rows, no evidence projection): the filter must not be offered,
		// or checking it would drop every row.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return { ...settingsFixture(), indexing_enabled: true };
			if (path.startsWith('/directories')) {
				return {
					path: '/in',
					entries: [
						{ name: 'book-a', type: 'dir', path: '/in/book-a', size: 0, mod_time: '2026-01-02T03:04:05Z' }
					]
				};
			}
			return {};
		});
		await mountPage();
		expect(
			target.querySelector(
				'input[type="checkbox"][aria-label="ASIN only: filter to entries with a detected ASIN"], input[type="checkbox"][aria-label="Show all entries"]'
			)
		).toBeNull();
	});

	it('resets a carried ASIN filter when settings are accepted with indexing off', async () => {
		// Mount with indexing on and evidence rows, check the ASIN filter,
		// then flip the setting to off and drive a re-init: the stale
		// asinOnly must reset so the plain listing is not filtered away
		// once the checkbox is hidden.
		let indexingEnabled = true;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') {
				return indexingEnabled
					? { ...settingsFixture(), indexing_enabled: true }
					: settingsFixture();
			}
			if (path.startsWith('/directories')) {
				return {
					path: '/in',
					entries: [
						{
							name: 'book-a',
							type: 'dir',
							path: '/in/book-a',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { asin: { status: 'present', value: 'B0AAAA0001' }, title: 'Book A' }
						},
						{
							name: 'book-b',
							type: 'dir',
							path: '/in/book-b',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { title: 'Book B' }
						}
					],
					index: {
						root: '/in',
						entries: 2,
						last_run_at: '2026-11-10T12:00:00Z',
						status: 'done',
						detail: '',
						generation: 7
					}
				};
			}
			return {};
		});
		await mountPage();
		const box = asinCheckbox();
		box.checked = true;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames()).toEqual(['book-a']);

		// Flip the setting to off, then force the directory listing to fail
		// once so the dl.error alert renders. Its Retry calls initPath,
		// which re-fetches settings (now indexing off), resets asinOnly,
		// and re-lists successfully.
		indexingEnabled = false;
		const prevImpl = getMock.getMockImplementation()!;
		let failDirs = true;
		getMock.mockImplementation(async (path: string) => {
			if (path.startsWith('/directories') && failDirs) {
				failDirs = false;
				throw new Error('directory listing failed');
			}
			return prevImpl(path);
		});
		// currentPath is '/in' (not '/'), so the Parent button is rendered;
		// clicking it re-lists through loadDirectory, which fails.
		const parentBtn = [...target.querySelectorAll('button')].find(
			(b) => b.textContent?.trim() === 'Parent'
		);
		expect(parentBtn).toBeTruthy();
		parentBtn!.click();
		await vi.advanceTimersByTimeAsync(0);
		// The directory listing failed, so the dl.error alert renders with
		// a Retry button. Click it to re-init with indexing off.
		const dlRetry = [...target.querySelectorAll('button')].find(
			(b) => b.textContent?.trim() === 'Retry'
		);
		expect(dlRetry).toBeTruthy();
		dlRetry!.click();
		await vi.advanceTimersByTimeAsync(0);
		expect(rowNames().sort()).toEqual(['book-a', 'book-b']);
	});

	it('does not claim a definitive absence when rows are unprobed', async () => {
		// An exhausted extraction budget publishes rows with an
		// 'unknown' ASIN inside a valid evidence projection, and a row
		// without an evidence projection. The ASIN filter still runs (the
		// listing carries a projection), but the empty state must not claim
		// every row was checked.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return { ...settingsFixture(), indexing_enabled: true };
			if (path.startsWith('/directories')) {
				return {
					path: '/in',
					entries: [
						{
							name: 'book-a',
							type: 'dir',
							path: '/in/book-a',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { asin: { status: 'unknown' }, title: 'Book A' }
						},
						{
							name: 'book-b',
							type: 'dir',
							path: '/in/book-b',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z',
							evidence: { title: 'Book B' }
						},
						{
							name: 'book-c',
							type: 'dir',
							path: '/in/book-c',
							size: 0,
							mod_time: '2026-01-02T03:04:05Z'
						}
					],
					index: {
						root: '/in',
						entries: 2,
						last_run_at: '2026-11-10T12:00:00Z',
						status: 'done',
						detail: '',
						generation: 7
					}
				};
			}
			return {};
		});
		await mountPage();
		const box = asinCheckbox();
		box.checked = true;
		box.dispatchEvent(new Event('change', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);

		expect(rowNames()).toEqual([]);
		expect(target.textContent).toContain('No entries match your filter.');
		expect(target.textContent).not.toContain('No entries with an ASIN');
	});
});
