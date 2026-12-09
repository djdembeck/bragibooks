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
	File: () => null,
	CheckCircle: () => null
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

describe('import show-completed filter', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		putMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [
						{ name: 'old', type: 'dir', path: '/in/old', completed: true, size: 0, mod_time: '' },
						{ name: 'new', type: 'dir', path: '/in/new', completed: false, size: 0, mod_time: '' }
					]
				};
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

	function showCompletedCheckbox(): HTMLInputElement {
		const cb = target.querySelector<HTMLInputElement>('input[aria-label="Show completed"]');
		if (!cb) throw new Error('Show completed checkbox not rendered');
		return cb;
	}

	it('hides completed entries by default and the checkbox brings them back', async () => {
		await mountPage();

		expect(target.textContent).toContain('new');
		// The toolbar checkbox label also reads "Show completed", so
		// assert on the entry row's select control, not the page text.
		expect(target.querySelector('input[aria-label="Select directory old"]')).toBeNull();

		showCompletedCheckbox().click();
		flushSync();
		expect(target.querySelector('input[aria-label="Select directory old"]')).not.toBeNull();
	});

	it('excludes hidden completed entries from the import selection', async () => {
		await mountPage();

		// Select the completed directory while it is visible...
		showCompletedCheckbox().click();
		flushSync();
		const selectOld = target.querySelector<HTMLInputElement>('input[aria-label="Select directory old"]');
		if (!selectOld) throw new Error('completed entry not selectable while shown');
		selectOld.click();
		flushSync();

		// The selection counts while the row is visible: the footer reads
		// 1 before hiding. The count span sits in the <p> that also carries
		// the "for match" label, which pins it to the selection footer
		// (not the path bar).
		const footer = [...target.querySelectorAll('p')].find((p) =>
			/for match/.test(p.textContent || '')
		);
		if (!footer) throw new Error('selection footer not rendered');
		expect(footer.querySelector('span')?.textContent).toBe('1');

		// ...then hide completed entries again. The hidden selection must
		// not ride into the import payload: the footer count reads 0.
		showCompletedCheckbox().click();
		flushSync();
		expect(footer.querySelector('span')?.textContent).toBe('0');
	});

	it('keeps a completed selection excluded after navigating away', async () => {
		// Two directories: /in (with the completed entry) and /in/sub.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories?path=%2Fin%2Fsub'))
				return {
					path: '/in/sub',
					entries: [
						{ name: 'a.mp3', type: 'file', path: '/in/sub/a.mp3', size: 1, mod_time: '' },
						{ name: 'c.mp3', type: 'file', path: '/in/sub/c.mp3', completed: true, size: 1, mod_time: '' }
					]
				};
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [
						{ name: 'old', type: 'dir', path: '/in/old', completed: true, size: 0, mod_time: '' },
						{ name: 'sub', type: 'dir', path: '/in/sub', size: 0, mod_time: '' }
					]
				};
			return {};
		});
		await mountPage();

		// Select the completed directory while it is visible.
		showCompletedCheckbox().click();
		flushSync();
		const selectOld = target.querySelector<HTMLInputElement>('input[aria-label="Select directory old"]');
		if (!selectOld) throw new Error('completed entry not selectable while shown');
		selectOld.click();
		flushSync();

		// Navigate into a subdirectory (the name button drives the
		// navigation); the selection persists by design.
		const navSub = [...target.querySelectorAll<HTMLButtonElement>('button.import-entry__name')].find(
			b => b.textContent?.trim() === 'sub'
		);
		if (!navSub) throw new Error('sub directory navigation button not rendered');
		navSub.click();
		flushSync();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		// In the new directory, before hiding: c.mp3 is rendered (hidden
		// only once the completed filter applies), and the footer still
		// counts the selected row from /in.
		expect(target.textContent).toContain('c.mp3');
		const footer = [...target.querySelectorAll('p')].find((p) => /for match/.test(p.textContent || ''));
		if (!footer) throw new Error('selection footer not rendered');
		expect(footer.querySelector('span')?.textContent).toBe('1');

		// Hide completed entries from the new directory: the off-directory
		// completed selection must stay excluded from the payload count.
		showCompletedCheckbox().click();
		flushSync();
		expect(footer.querySelector('span')?.textContent).toBe('0');
	});

	it('offers the all-completed empty state and its show-completed action', async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [{ name: 'old', type: 'dir', path: '/in/old', completed: true, size: 0, mod_time: '' }]
				};
			return {};
		});
		await mountPage();

		expect(target.textContent).toContain('All entries here are completed.');

		const button = [...target.querySelectorAll('button')].find(
			b => b.textContent?.trim() === 'Show completed'
		);
		if (!button) throw new Error('empty-state Show completed button not rendered');
		button.click();
		flushSync();
		expect(target.querySelector('input[aria-label="Select directory old"]')).not.toBeNull();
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

describe('import in-queue exclusion', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		putMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [
						{ name: 'queued', type: 'dir', path: '/in/queued', in_queue: true, size: 0, mod_time: '' },
						{ name: 'fresh', type: 'dir', path: '/in/fresh', size: 0, mod_time: '' }
					]
				};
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

	function rowCheckbox(name: string): HTMLInputElement {
		const cb = target.querySelector<HTMLInputElement>(
			`input[type="checkbox"][aria-label*="${name}"]`
		);
		if (!cb) throw new Error(`checkbox for ${name} not rendered`);
		return cb;
	}

	function footerCount(): string | undefined {
		const footer = [...target.querySelectorAll('p')].find((p) =>
			/for match/.test(p.textContent || '')
		);
		return footer?.querySelector('span')?.textContent;
	}

	it('grays out an in-queue entry and disables its checkbox', async () => {
		await mountPage();

		const queued = rowCheckbox('queued');
		const fresh = rowCheckbox('fresh');
		expect(queued.disabled).toBe(true);
		expect(fresh.disabled).toBe(false);
		// The state is stated in words, not color alone.
		expect(target.textContent).toContain('Already in queue');
	});

	it('excludes an in-queue entry from selection and the import payload', async () => {
		await mountPage();

		// Clicking the disabled checkbox is a no-op; the footer count
		// stays zero.
		rowCheckbox('queued').click();
		flushSync();
		expect(footerCount()).toBe('0');

		// A fresh entry selects normally.
		rowCheckbox('fresh').click();
		flushSync();
		expect(footerCount()).toBe('1');
	});

	it('keeps an in-queue selection out of the payload across navigation', async () => {
		// Two directories: /in (queued entry) and /in/sub (fresh entry).
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories?path=%2Fin%2Fsub'))
				return {
					path: '/in/sub',
					entries: [
						{ name: 'a.mp3', type: 'file', path: '/in/sub/a.mp3', size: 1, mod_time: '' }
					]
				};
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [
						{ name: 'queued', type: 'dir', path: '/in/queued', in_queue: true, size: 0, mod_time: '' },
						{ name: 'sub', type: 'dir', path: '/in/sub', size: 0, mod_time: '' }
					]
				};
			return {};
		});
		await mountPage();

		// Select the queued entry while it is visible...
		rowCheckbox('queued').click();
		flushSync();
		// ...then navigate into a subdirectory: the selection persists by
		// design, but the payload filter must keep dropping the in-queue
		// path (the retention set is cross-directory).
		const navSub = [...target.querySelectorAll<HTMLButtonElement>('button.import-entry__name')].find(
			(b) => b.textContent?.trim() === 'sub'
		);
		if (!navSub) throw new Error('sub directory navigation button not rendered');
		navSub.click();
		flushSync();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(footerCount()).toBe('0');
	});

	it('select-all skips in-queue entries', async () => {
		await mountPage();

		const selectAll = target.querySelector<HTMLInputElement>(
			'input[aria-label="Select all visible"]'
		);
		if (!selectAll) throw new Error('select-all checkbox not rendered');
		selectAll.click();
		flushSync();

		// Only the fresh entry is selected: the footer reads 1.
		expect(footerCount()).toBe('1');
		expect(rowCheckbox('queued').disabled).toBe(true);
	});

	it('hides the select-all state when every entry is in queue', async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [
						{ name: 'queued', type: 'dir', path: '/in/queued', in_queue: true, size: 0, mod_time: '' }
					]
				};
			return {};
		});
		await mountPage();

		const selectAll = target.querySelector<HTMLInputElement>(
			'input[aria-label="Select all visible"]'
		);
		if (!selectAll) throw new Error('select-all checkbox not rendered');
		// An empty selectable set must not read as "everything is
		// selected": the checkbox stays unchecked and disabled.
		expect(selectAll.checked).toBe(false);
		expect(selectAll.disabled).toBe(true);
	});

	it('renders the in-queue word on file rows too', async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [
						{ name: 'loose.m4b', type: 'file', path: '/in/loose.m4b', in_queue: true, size: 123, mod_time: '' },
						{ name: 'plain.m4b', type: 'file', path: '/in/plain.m4b', size: 123, mod_time: '' }
					]
				};
			return {};
		});
		await mountPage();

		expect(rowCheckbox('loose.m4b').disabled).toBe(true);
		expect(rowCheckbox('plain.m4b').disabled).toBe(false);
		expect(target.textContent).toContain('Already in queue');
	});

	it('drops a stale selection when a re-list marks the path in queue', async () => {
		// The path starts importable (no book yet), the user selects it,
		// then a re-list reports a book at that path: the row must not
		// stay checked-while-disabled, and the footer must not count it.
		// The re-list is driven by navigating into the directory and back
		// (the page has no manual refresh control of its own).
		let inQueue = false;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path.startsWith('/directories?path=%2Fin%2Fsoon'))
				return {
					path: '/in/soon',
					entries: []
				};
			if (path.startsWith('/directories'))
				return {
					path: '/in',
					entries: [
						{ name: 'soon', type: 'dir', path: '/in/soon', in_queue: inQueue, size: 0, mod_time: '' }
					]
				};
			return {};
		});
		await mountPage();

		rowCheckbox('soon').click();
		flushSync();
		expect(footerCount()).toBe('1');

		// A re-list now reports the book: the selection is dropped.
		inQueue = true;
		const navSoon = [...target.querySelectorAll<HTMLButtonElement>('button.import-entry__name')].find(
			(b) => b.textContent?.trim() === 'soon'
		);
		if (!navSoon) throw new Error('soon directory navigation button not rendered');
		navSoon.click();
		flushSync();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		// The navigation actually reached the child directory.
		expect(target.textContent).toContain('/in/soon');
		const parentBtn = [...target.querySelectorAll('button')].find(
			(b) => b.textContent?.trim() === 'Parent'
		);
		expect(parentBtn).toBeTruthy();
		parentBtn!.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		expect(rowCheckbox('soon').checked).toBe(false);
		expect(footerCount()).toBe('0');
	});
});
