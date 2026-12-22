import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { AudiobookDBQuotaResult, IndexState, IndexStatus, InvalidOutputProfile, OutputIndexStatus, OutputProfile, Settings } from '#lib/types.js';
// vi.mock hoists above these, so the factory can name them directly.
import RefreshButtonStub from './RefreshButtonStub.svelte';

const { getMock, postMock, putMock, delMock } = vi.hoisted(() => ({
	getMock: vi.fn(),
	postMock: vi.fn(),
	putMock: vi.fn(),
	delMock: vi.fn()
}));

vi.mock('#lib/api.js', () => ({
	get: getMock,
	post: postMock,
	put: putMock,
	del: delMock,
	// The settings page branches on ApiError.status (a 400 is a confirmed
	// pre-write rejection), so the stub must carry it.
	ApiError: class ApiError extends Error {
		status: number;
		constructor(status: number, message: string) {
			super(message);
			this.status = status;
		}
	}
}));

// The settings page composes many presentational components; the poll and
// refresh contracts under test live in the script, so the components stub
// out. Button renders just enough (the children snippet, a clickable
// button that respects `disabled`/`loading`) to drive the Refresh flow.
vi.mock('#lib/components/index.js', () => ({
	PageHeader: () => null,
	Button: RefreshButtonStub,
	Alert: () => null,
	ErrorDetail: () => null,
	Skeleton: () => null,
	Spinner: () => null,
	DirPicker: () => null,
	Modal: () => null,
	PathFormatBuilder: () => null
}));

// The real scheme module's token store is app-wide state the page tests
// never seed (the app's capabilities loader does). Without a token, every
// placeholder in a scheme reads as an unsupported token and the form
// validation gates the save — so stub the validator with permissive,
// test-controlled functions and keep the parse/serialize contract real.
vi.mock('#lib/scheme.js', () => ({
	parseParts: (t: string) => [{ kind: 'text', value: t }],
	serializeParts: (parts: { kind: string; key?: string; value?: string }[]) =>
		parts.map((p) => (p.kind === 'sep' ? '/' : p.kind === 'token' ? `{${p.key}}` : p.value)).join(''),
	validateScheme: () => ({ errors: [], warnings: [] }),
	trimSegment: (s: string) => s.trim()
}));

// The real capabilities module caches app-wide (one load per app). The
// tests need a KNOWN, resettable state — including the failure shape the
// real module produces when the fetch fails (null) — so stub it with a
// settable holder.
const engineCaps = vi.hoisted(() => {
	const holder: { value: unknown } = { value: null };
	return {
		holder,
		set: (c: unknown) => {
			holder.value = c;
		},
		reset: () => {
			holder.value = null;
		}
	};
});
vi.mock('#lib/engineCapabilities.svelte.js', () => ({
	getEngineCapabilities: () => engineCaps.holder.value,
	loadEngineCapabilities: async () => {}
}));

import SettingsPage from './+page.svelte';
import { ApiError } from '#lib/api.js';

function settingsFixture(): Settings {
	return {
		m4b_merge_binary: 'm4b-merge',
		input_dir: '/in',
		output_dir: '/out',
		completed_dir: '',
		num_cpus: 1,
		output_scheme: '{author}/{title}',
		region: 'us',
		indexing_enabled: true,
		output_indexing_enabled: false,
		file_mode: 'copy',
		audiobookdb_api_key_set: false,
		audiobookdb_api_key_env_managed: false,
		audiobookdb_api_key_status: null
	};
}

function indexState(status: IndexState['status'], generation: number): IndexStatus {
	return {
		enabled: true,
		state: {
			root: '/in',
			entries: 1,
			last_run_at: '',
			status,
			detail: '',
			generation
		}
	};
}

function outputIndexStatus(status: OutputIndexStatus['status'], generation: number): OutputIndexStatus {
	return {
		enabled: true,
		status,
		generation,
		roots: [
			{
				root: '/out',
				status,
				entries: 7,
				last_run_at: '2026-11-30T00:00:00Z',
				generation
			}
		]
	};
}

describe('settings index in-flight poll', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		postMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/index') return indexState('queued', 1);
			return {};
		});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage() {
		component = mount(SettingsPage, { target });
		flushSync();
		// Settle the mount-time load chain: settings -> index status.
		await vi.advanceTimersByTimeAsync(0);
	}

	function indexCallCount(): number {
		return getMock.mock.calls.filter((c) => c[0] === '/index').length;
	}

	it('polls while the scan is in flight and stops at its own terminal', async () => {
		await mountPage();
		// The initial /index read (queued, generation 1) started the
		// poller; each 1 s tick issues one more read.
		expect(indexCallCount()).toBe(1);
		await vi.advanceTimersByTimeAsync(3000);
		expect(indexCallCount()).toBe(4);

		// The scan's own generation reaches a terminal: the next tick
		// observes it and the poller stops.
		getMock.mockImplementation(async (path: string) =>
			path === '/index' ? indexState('done', 1) : (getMock.mock.calls.length ? {} : settingsFixture())
		);
		await vi.advanceTimersByTimeAsync(1000);
		const stoppedAt = indexCallCount();
		expect(stoppedAt).toBeGreaterThanOrEqual(5);
		// No further ticks: the loop ended.
		await vi.advanceTimersByTimeAsync(5000);
		expect(indexCallCount()).toBe(stoppedAt);
	});

	it('follows a NEW in-flight generation to its terminal, then stops', async () => {
		await mountPage();
		// The captured scan (gen 1) never lands: a newer scan (gen 2) is
		// in flight. The poller keeps going — it must not stop on the
		// assumption that only gen 1 will ever complete.
		getMock.mockImplementation(async (path: string) =>
			path === '/index' ? indexState('running', 2) : {}
		);
		await vi.advanceTimersByTimeAsync(2000);
		expect(indexCallCount()).toBe(3);

		// The new scan reaches its terminal: the page state mirrors it
		// and the poll stops (the effect re-runs on the terminal state).
		getMock.mockImplementation(async (path: string) =>
			path === '/index' ? indexState('done', 2) : {}
		);
		await vi.advanceTimersByTimeAsync(1000);
		const stoppedAt = indexCallCount();
		expect(stoppedAt).toBe(4);
		await vi.advanceTimersByTimeAsync(5000);
		expect(indexCallCount()).toBe(stoppedAt);
	});

	it('does not poll when the initial status is already terminal', async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/index') return indexState('done', 1);
			return {};
		});
		await mountPage();
		expect(indexCallCount()).toBe(1);
		await vi.advanceTimersByTimeAsync(5000);
		expect(indexCallCount()).toBe(1);
	});

	it('ignores the initial /index response that resolves after a manual refresh started', async () => {
		// The initial /index read is deferred: it resolves AFTER the manual
		// refresh starts, carrying the PRE-refresh terminal state. Applying
		// it would overwrite the queued running state with the stale
		// terminal and strand Refresh disabled forever.
		const { promise: initialRead, resolve: resolveInitial } =
			Promise.withResolvers<IndexStatus>();
		let indexCalls = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/index') {
				indexCalls++;
				if (indexCalls === 1) return initialRead; // initial effect's read
				return indexState('queued', 2); // the poller sees the in-flight scan
			}
			return {};
		});
		postMock.mockResolvedValue({ state: indexState('queued', 2).state });
		await mountPage();
		expect(indexCallCount()).toBe(1);

		const refresh = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);
		// The queued running state is visible and Refresh is in flight.
		expect(target.textContent).toContain('Index queued — starting…');
		expect((refresh as HTMLButtonElement).disabled).toBe(true);

		// One poll tick observes the in-flight scan and keeps polling.
		await vi.advanceTimersByTimeAsync(1000);
		expect(indexCallCount()).toBe(2);

		// NOW the initial read resolves with the stale pre-refresh
		// terminal (done, generation 1). It must be ignored.
		resolveInitial(indexState('done', 1));
		await vi.advanceTimersByTimeAsync(0);
		// The queued running state is still displayed (the stale response
		// did not overwrite it), the poller is still alive, and Refresh is
		// still busy (not stranded in a terminal state of its own scan).
		expect(target.textContent).toContain('Index queued — starting…');
		expect(indexCallCount()).toBe(2);
		expect((refresh as HTMLButtonElement).disabled).toBe(true);

		// The refresh's OWN generation reaches its terminal: the next tick
		// observes it, the poller stops, and Refresh comes back.
		getMock.mockImplementation(async (path: string) =>
			path === '/index' ? indexState('done', 2) : {}
		);
		await vi.advanceTimersByTimeAsync(1000);
		const stoppedAt = indexCallCount();
		expect(stoppedAt).toBe(3);
		expect((refresh as HTMLButtonElement).disabled).toBe(false);
		await vi.advanceTimersByTimeAsync(5000);
		expect(indexCallCount()).toBe(stoppedAt);
	});

	it('shows the interruption (with Refresh guidance) for an interrupted terminal with an empty last_run_at', async () => {
		// A first scan interrupted during shutdown is terminal with an
		// empty last_run_at: the line must say the index was interrupted
		// and point at Refresh, not fall through to "Not indexed yet".
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/index') return indexState('interrupted', 1); // last_run_at ''
			return {};
		});
		await mountPage();
		expect(target.textContent).toContain('Last index was interrupted');
		expect(target.textContent).toContain('Use Refresh to finish');
		expect(target.textContent).not.toContain('Not indexed yet');
	});
});

describe('settings output media index', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		postMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') return outputIndexStatus('complete', 3);
			return {};
		});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage() {
		component = mount(SettingsPage, { target });
		flushSync();
		await vi.advanceTimersByTimeAsync(250);
	}

	it('shows complete output-index coverage and queues a manual refresh', async () => {
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		expect(section.textContent).toContain('7 audio files indexed');
		expect(section.textContent).toContain('Refresh now');

		postMock.mockResolvedValue(outputIndexStatus('queued', 4));
		const refresh = section.querySelector<HTMLButtonElement>('button');
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		expect(postMock).toHaveBeenCalledWith('/output-index/refresh', {});
		expect(section.textContent).toContain('Index queued. Starting soon.');
		expect(refresh.disabled).toBe(true);
	});

	it('does not read output index status when the preference is off', async () => {
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		await mountPage();
		expect(getMock.mock.calls.some((call) => call[0] === '/output-index')).toBe(false);
	});

	it('keeps the refresh POST result when a competing status GET fails', async () => {
		// A save-triggered status GET bumps the generation even if its GET
		// fails. When a manual refresh POST is already in flight, the failed
		// GET must NOT discard the POST's `queued` result: discarding it
		// leaves the last applied status terminal, no poller starts, and
		// Refresh stays disabled until reload. The POST's response applies.
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		// The last applied status is terminal (complete): without the fix, a
		// discarded POST response would leave it terminal and Refresh stuck.
		expect(section.textContent).toContain('7 audio files indexed');
		// A manual refresh POST is dispatched (deferred), then a competing
		// status GET is dispatched and FAILS.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);
		// The competing status GET fails (the save-triggered read bumps the
		// generation and its GET rejects).
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') throw new Error('status read failed');
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		// Trigger the save-triggered status read (a settings save).
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		// The refresh POST lands with `queued`: its response must apply even
		// though a newer generation's status GET failed.
		resolvePost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		// The queued state is shown (the POST's response applied; the failed
		// GET did not strand it). Refresh stays disabled WHILE the queued
		// scan runs — that is the correct busy state, not a strand: the
		// poller is now armed and will re-enable Refresh at the terminal.
		expect(section.textContent).toContain('Index queued. Starting soon.');
		expect(refresh.disabled).toBe(true);
	});

	it('keeps a current root failure read after a newer scan generation applied', async () => {
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		expect(section.textContent).toContain('7 audio files indexed');

		// A manual refresh captures the applied generation (3) as its dispatch
		// baseline, then queues generation 4. The poller follows that scan to
		// its own complete terminal, so the applied generation is now 4.
		postMock.mockResolvedValue(outputIndexStatus('queued', 4));
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return outputIndexStatus('complete', 4);
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		await vi.advanceTimersByTimeAsync(1000);
		expect(section.textContent).toContain('7 audio files indexed');

		// The output root is now broken: the status endpoint reports a
		// CURRENT root failure (failed/gen 0, which bypasses a stored scan
		// generation). A settings save dispatches its own status read. Its
		// response is compared against the refresh POST's baseline (3), so
		// the applied generation (4) makes this present failure look stale
		// and the read discards it.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return outputIndexStatus('failed', 0);
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		// The current failure must stay visible; the poller already stopped
		// at the complete terminal, so no other read will surface it.
		expect(section.textContent).toContain('Last scan failed');
	});

	it('does not let a delayed save read replace a newer root failure', async () => {
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		postMock.mockResolvedValue(outputIndexStatus('queued', 4));
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('refresh missing');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		const { promise: saveRead, resolve: resolveSaveRead } =
			Promise.withResolvers<OutputIndexStatus>();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return saveRead;
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('save missing');
		save.click();
		await vi.advanceTimersByTimeAsync(0);

		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return outputIndexStatus('failed', 0);
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		await vi.advanceTimersByTimeAsync(1000);
		flushSync();
		expect(section.textContent).toContain('Last scan failed');

		resolveSaveRead(outputIndexStatus('running', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('Last scan failed');
	});

	it('reconfirms a delayed same-generation failure instead of overwriting a newer completion', async () => {
		putMock.mockReset();
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		expect(section.textContent).toContain('7 audio files indexed');

		// Manual refresh queues generation 4; the poller is armed.
		postMock.mockResolvedValue(outputIndexStatus('queued', 4));
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// The save read samples a brief root outage (failed/0) at generation
		// 4, but its response is deferred.
		const { promise: saveRead, resolve: resolveSaveRead } =
			Promise.withResolvers<OutputIndexStatus>();
		let deferredSaveRead = true;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') {
				if (deferredSaveRead) {
					deferredSaveRead = false;
					return saveRead;
				}
				return outputIndexStatus('complete', 4);
			}
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);

		// The root recovers and the poller applies complete/4 for the SAME
		// generation the save read dispatched under.
		await vi.advanceTimersByTimeAsync(1000);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');

		// The delayed failed/0 lands after the completion. Dispatch and
		// applied generations are both 4, so the generation baseline cannot
		// order them; the read must reconfirm (complete/4) instead of
		// replacing the completion with the stale failure.
		resolveSaveRead(outputIndexStatus('failed', 0));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');
		expect(section.textContent).not.toContain('Last scan failed');
	});

	it('reconfirms a pre-failure read that sampled a recovered root instead of keeping the failure', async () => {
		putMock.mockReset();
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');

		postMock.mockResolvedValue(outputIndexStatus('queued', 4));
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// The save read is dispatched before the root fails; its response is
		// deferred.
		const { promise: saveRead, resolve: resolveSaveRead } =
			Promise.withResolvers<OutputIndexStatus>();
		let deferredSaveRead = true;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') {
				if (deferredSaveRead) {
					deferredSaveRead = false;
					return saveRead;
				}
				return outputIndexStatus('failed', 0);
			}
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);

		// The poller applies the present root failure; it stops.
		await vi.advanceTimersByTimeAsync(1000);
		flushSync();
		expect(section.textContent).toContain('Last scan failed');

		// The save GET reached the server after the root recovered. Its
		// complete/4 is newer than the failure, so the page must reconfirm
		// with a fresh GET instead of silently dropping the response and
		// leaving the failure displayed with no poller.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return outputIndexStatus('complete', 4);
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		resolveSaveRead(outputIndexStatus('complete', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');
		expect(section.textContent).not.toContain('Last scan failed');
	});

	it('reconfirms a delayed refresh POST instead of hiding a newer root failure', async () => {
		putMock.mockReset();
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');

		// The refresh POST samples queued/4 but its response is deferred.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// The save read samples and applies the present root failure while
		// the refresh POST is still in flight.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return outputIndexStatus('failed', 0);
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('Last scan failed');

		// The POST's queued/4 snapshot predates the failure. Applying it
		// would hide the failure and re-enable Refresh; the page reconfirms
		// and the fresh GET still reports the failure.
		resolvePost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('Last scan failed');
		expect(section.textContent).not.toContain('Index queued');
	});

	it('reconfirms a root failure that a newer completion made look stale', async () => {
		putMock.mockReset();
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');

		// The refresh POST is deferred, so the save read dispatches at the
		// applied generation 3.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		const { promise: saveRead, resolve: resolveSaveRead } =
			Promise.withResolvers<OutputIndexStatus>();
		let deferredSaveRead = true;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') {
				if (deferredSaveRead) {
					deferredSaveRead = false;
					return saveRead;
				}
				return outputIndexStatus('complete', 4);
			}
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);

		// The POST queues generation 4 and the poller applies complete/4.
		resolvePost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(1000);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');

		// The save read was dispatched at generation 3 but the server
		// sampled the NEWER root failure (failed/0). The generation baseline
		// alone would reject it as stale; it must be reconfirmed instead.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return outputIndexStatus('failed', 0);
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		resolveSaveRead(outputIndexStatus('failed', 0));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('Last scan failed');
	});

	it('reconciles a queued refresh POST when its confirmation GET fails', async () => {
		putMock.mockReset();
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');

		// The refresh POST is deferred.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// A save read applies the same complete/3 while the POST is in
		// flight, clearing the busy flag and leaving no poller. The POST's
		// later confirmation GET fails.
		let statusReads = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') {
				statusReads++;
				if (statusReads === 1) return outputIndexStatus('complete', 3);
				throw new Error('status read failed');
			}
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');

		// The POST's queued/4 is newer than the displayed complete/3. With
		// no confirmation it must still reconcile so generation 4 starts its
		// poller instead of being discarded.
		resolvePost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('Index queued. Starting soon.');
	});

	it('does not restore an unconfirmed failed POST snapshot over a completion', async () => {
		putMock.mockReset();
		// Start from a running scan so the poller is armed.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') return outputIndexStatus('running', 3);
			return {};
		});
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		expect(section.textContent).toContain('Scanning output folders.');

		// The refresh POST samples failed/0 during a transient root error but
		// its response is deferred.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// The root recovers and the poller applies complete/3.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') return outputIndexStatus('complete', 3);
			return {};
		});
		await vi.advanceTimersByTimeAsync(1000);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');

		// The POST's failed/0 lands after the completion and the confirmation
		// GET fails. The unconfirmed failure must not replace the completion.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') throw new Error('status read failed');
			return {};
		});
		resolvePost(outputIndexStatus('failed', 0));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');
		expect(section.textContent).not.toContain('Last scan failed');
	});

	it('ignores a superseded refresh POST while a newer refresh is pending', async () => {
		putMock.mockReset();
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');

		// Both refresh POSTs are deferred.
		const { promise: firstPost, resolve: resolveFirstPost } =
			Promise.withResolvers<OutputIndexStatus>();
		const { promise: secondPost } = Promise.withResolvers<OutputIndexStatus>();
		let refreshCalls = 0;
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') {
				refreshCalls++;
				return refreshCalls === 1 ? firstPost : secondPost;
			}
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// A save read applies complete/3 while the first POST is in flight.
		const { promise: confirmation, resolve: resolveConfirmation } =
			Promise.withResolvers<OutputIndexStatus>();
		let statusReads = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') {
				statusReads++;
				if (statusReads === 1) return outputIndexStatus('complete', 3);
				return confirmation;
			}
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');

		// The first POST resolves queued/4 and waits on the confirmation GET.
		resolveFirstPost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);

		// A second refresh is dispatched while the confirmation is pending;
		// it invalidates the confirmation and owns the state.
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		resolveConfirmation(outputIndexStatus('complete', 3));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		// The first POST's old queued snapshot must not publish over the
		// pending second refresh.
		expect(section.textContent).not.toContain('Index queued');
	});

	it('does not let a superseded POST clear a newer refresh ownership', async () => {
		putMock.mockReset();
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');

		// Refresh A is deferred; Refresh B will start while A is pending.
		const { promise: firstPost, resolve: resolveFirstPost } =
			Promise.withResolvers<OutputIndexStatus>();
		const { promise: secondPost } = Promise.withResolvers<OutputIndexStatus>();
		let refreshCalls = 0;
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') {
				refreshCalls++;
				return refreshCalls === 1 ? firstPost : secondPost;
			}
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// A save read applies complete/3 while A is pending, re-enabling
		// Refresh.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/output-index') return outputIndexStatus('complete', 3);
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');
		expect((refresh as HTMLButtonElement).disabled).toBe(false);

		// Refresh B starts while A's POST is still pending.
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);
		expect((refresh as HTMLButtonElement).disabled).toBe(true);

		// A resolves queued/4 after B started: it must not clear B's
		// ownership or busy flag, nor launch a confirmation under B.
		resolveFirstPost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect((refresh as HTMLButtonElement).disabled).toBe(true);
		expect(section.textContent).not.toContain('Index queued');
	});

	it('clears the busy flag when a failed confirmation preserves a terminal status', async () => {
		putMock.mockReset();
		// Start from a running scan so the poller is armed.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') return outputIndexStatus('running', 3);
			return {};
		});
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		expect(section.textContent).toContain('Scanning output folders.');

		// The refresh POST is deferred.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// The root recovers and the poll applies complete/3.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') return outputIndexStatus('complete', 3);
			return {};
		});
		await vi.advanceTimersByTimeAsync(1000);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');

		// A save status read fails while the POST is pending, recovering the
		// busy flag.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') throw new Error('status read failed');
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		expect((refresh as HTMLButtonElement).disabled).toBe(true);

		// The POST's failed/0 lands and its confirmation fails. The retained
		// completion is terminal and no poller runs, so the fallback must
		// clear the busy flag instead of leaving Refresh disabled.
		resolvePost(outputIndexStatus('failed', 0));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');
		expect((refresh as HTMLButtonElement).disabled).toBe(false);
	});

	it('clears the busy flag when a delayed queued POST is rejected after a completion', async () => {
		putMock.mockReset();
		// Start from a running scan so the poller is armed at generation 4.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') return outputIndexStatus('running', 4);
			return {};
		});
		await mountPage();
		const section = target.querySelector<HTMLElement>('[aria-labelledby="settings-output-index"]');
		if (!section) throw new Error('output media index section not rendered');
		expect(section.textContent).toContain('Scanning output folders.');

		// The refresh POST is deferred.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		const refresh = [...section.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// The poller observes complete/4 and stops; the later POST snapshot
		// is a queued/4 that predates this terminal.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') return outputIndexStatus('complete', 4);
			return {};
		});
		await vi.advanceTimersByTimeAsync(1000);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');

		// A save status read fails while the POST is pending, re-arming the
		// busy flag. The POST's confirmation GET fails too.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') throw new Error('status read failed');
			return {};
		});
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		expect((refresh as HTMLButtonElement).disabled).toBe(true);

		// The generation check rejects queued/4 in favor of the observed
		// complete/4. The retained terminal must clear the busy flag: no
		// poller remains to do it.
		resolvePost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(section.textContent).toContain('7 audio files indexed');
		expect((refresh as HTMLButtonElement).disabled).toBe(false);
	});

	it('clears the busy flag when a rejected POST leaves no published status', async () => {
		putMock.mockReset();
		let statusReads = 0;
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), indexing_enabled: false, output_indexing_enabled: true };
			if (path === '/output-profiles') return { profiles: [] };
			if (path === '/output-index') {
				statusReads++;
				if (statusReads === 1) throw new Error('initial status read failed');
				if (statusReads === 2) return outputIndexStatus('running', 5);
				throw new Error('status read failed');
			}
			return {};
		});
		await mountPage();
		expect(target.textContent).toContain('Status is not available');

		// The refresh POST is deferred.
		const { promise: postPromise, resolve: resolvePost } =
			Promise.withResolvers<OutputIndexStatus>();
		postMock.mockImplementation(async (path: string) => {
			if (path === '/output-index/refresh') return postPromise;
			throw new Error(`Unexpected POST: ${path}`);
		});
		let refresh = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		refresh.click();
		await vi.advanceTimersByTimeAsync(0);

		// Toggling the draft off and back on restarts the effect read, which
		// records generation 5 without publishing because the refresh owns the
		// busy state.
		const toggle = target.querySelector<HTMLInputElement>('#output_indexing_enabled');
		if (!toggle) throw new Error('output indexing checkbox not rendered');
		toggle.checked = false;
		toggle.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		toggle.checked = true;
		toggle.dispatchEvent(new Event('change', { bubbles: true }));
		await vi.advanceTimersByTimeAsync(0);

		// The delayed queued/4 is rejected by the applied generation and its
		// confirmation GET fails. Nothing is published, so the retained state
		// is "not available" and no poller can clear the busy flag.
		resolvePost(outputIndexStatus('queued', 4));
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		refresh = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.trim() === 'Refresh now'
		);
		if (!refresh) throw new Error('output index Refresh now button not rendered');
		expect(target.textContent).toContain('Status is not available');
		expect((refresh as HTMLButtonElement).disabled).toBe(false);
	});
});

// The metadata write selection (#518) must distinguish the three states the
// server round-trips: null (never saved = default, every supported field
// written), a present list (write exactly those), and [] (write nothing).
// The checkboxes are the only visible representation of that distinction.
describe('settings metadata write selection rendering', () => {
	let target: HTMLElement;
	let component: Record<string, any>;
	const ALL_FIELDS = [
		'title', 'subtitle', 'authors', 'narrators',
		'series', 'description', 'genres', 'year', 'publisher', 'cover'
	];

	beforeEach(async () => {
		vi.useFakeTimers();
		getMock.mockReset();
		target = document.createElement('div');
		document.body.appendChild(target);
		// The capabilities stub is reset per test: a stock install
		// reports every scalar field the app knows about (cover is
		// policy-only, not a scalar field).
		engineCaps.set({
			field_policies: { scalar_fields: ALL_FIELDS.filter((f) => f !== 'cover') },
			path_tokens: [{ name: 'title', value: 'title', example: 'The Book' }]
		});
		getMock.mockImplementation(async (path: string) => {
			if (path === '/index')
				return indexState('never', 0);
			if (path === '/output-profiles')
				return { profiles: [] };
			return settingsFixture();
		});
	});

	afterEach(() => {
		unmount(component);
		target.remove();
		vi.useRealTimers();
	});

	async function mountWith(fields: unknown, overrides: Record<string, unknown> = {}) {
		// Re-aim the /settings response at the selection under test
		// (the capabilities stub from beforeEach stays in effect).
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return { ...settingsFixture(), metadata_fields: fields, metadata_chapters: 'write', ...overrides };
			if (path === '/index')
				return indexState('never', 0);
			if (path === '/output-profiles')
				return { profiles: [] };
			return settingsFixture();
		});
		component = mount(SettingsPage, { target });
		flushSync();
		await vi.advanceTimersByTimeAsync(250); // delayedLoad
	}

	function checkedIds(): Set<string> {
		return new Set(
			[...target.querySelectorAll<HTMLInputElement>('.metadata-field-grid input[type=checkbox]')]
				.filter((c) => c.checked)
				.map((c) => c.id.replace('meta_field_', ''))
		);
	}

	it('renders every field checked for the null (default) selection', async () => {
		await mountWith(null);
		expect(checkedIds().size).toBe(ALL_FIELDS.length);
		expect(checkedIds().has('title')).toBe(true);
		expect(checkedIds().has('cover')).toBe(true);
		// The "nothing is selected" banner must NOT appear for the default.
		expect(target.textContent).not.toContain('Nothing is selected');
	});

	it('renders exactly the selected fields for an explicit list', async () => {
		await mountWith(['title']);
		const ids = checkedIds();
		expect(ids.size).toBe(1);
		expect(ids.has('title')).toBe(true);
		expect(ids.has('subtitle')).toBe(false);
	});

	it('reflects cover in the saved list (not filtered out of the checkbox state)', async () => {
		await mountWith(['title', 'cover']);
		const ids = checkedIds();
		expect(ids.size).toBe(2);
		expect(ids.has('title')).toBe(true);
		expect(ids.has('cover')).toBe(true);
	});

	it('renders no fields checked and the banner for an empty selection', async () => {
		await mountWith([]);
		expect(checkedIds().size).toBe(0);
		expect(target.textContent).toContain('Nothing is selected');
	});

	it('materializes the full default on the first checkbox edit from null', async () => {
		await mountWith(null);
		// Unchecking ONE field from the default must leave every OTHER
		// field checked — not the empty selection (which would disable
		// all metadata writes on save).
		const title = target.querySelector<HTMLInputElement>('#meta_field_title');
		expect(title).not.toBeNull();
		title!.checked = false;
		title!.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		const ids = checkedIds();
		expect(ids.size).toBe(ALL_FIELDS.length - 1);
		expect(ids.has('title')).toBe(false);
		for (const f of ALL_FIELDS)
			if (f !== 'title')
				expect(ids.has(f), `${f} must stay checked`).toBe(true);
	});

	it('unchecking every field from the default yields the empty (none-selected) selection', async () => {
		await mountWith(null);
		for (const f of ALL_FIELDS) {
			const input = target.querySelector<HTMLInputElement>(`#meta_field_${f}`);
			expect(input, f).not.toBeNull();
			input!.checked = false;
			input!.dispatchEvent(new Event('change', { bubbles: true }));
		}
		flushSync();
		expect(checkedIds().size).toBe(0);
		expect(target.textContent).toContain('Nothing is selected');
	});

	it('shows the capability-missing notice (not a Cover-only grid) when the engine reports no scalar fields', async () => {
		// The failure shape the real module produces when the fetch
		// fails: getEngineCapabilities() is null for the session.
		engineCaps.reset();
		await mountWith(null);
		expect(target.textContent).toContain('does not report per-field write support');
		expect(target.querySelectorAll('.metadata-field-grid input[type=checkbox]').length).toBe(0);
	});

	it('renders upstream-only checked by default and enables the field grid when turned off', async () => {
		await mountWith(null);
		const upstream = target.querySelector<HTMLInputElement>('#metadata_upstream_only')!;
		expect(upstream.checked).toBe(true);
		expect(checkedIds().size).toBe(ALL_FIELDS.length);
		expect([...target.querySelectorAll<HTMLInputElement>('.metadata-field-grid input')].every((input) => input.disabled)).toBe(true);
		upstream.checked = false;
		upstream.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		expect([...target.querySelectorAll<HTMLInputElement>('.metadata-field-grid input')].every((input) => !input.disabled)).toBe(true);
		expect(target.textContent).not.toContain('Upstream metadata only is on, so the field selection below is not applied.');
	});

	it('saves the clear extra-tags choice', async () => {
		putMock.mockResolvedValue(settingsFixture());
		await mountWith(null);
		const extra = target.querySelector<HTMLInputElement>('#metadata_extra_atoms')!;
		extra.checked = true;
		extra.dispatchEvent(new Event('change', { bubbles: true }));
		flushSync();
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find((b) => b.textContent?.includes('Save settings'))!;
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		expect((putMock.mock.calls[0][1] as Settings).metadata_extra_atoms).toBe('clear');
	});

	it('pins upstream controls read-only with deployment hints', async () => {
		await mountWith(null, { metadata_upstream_only_pinned: true, metadata_extra_atoms_pinned: true });
		expect(target.querySelector<HTMLInputElement>('#metadata_upstream_only')?.disabled).toBe(true);
		expect(target.querySelector<HTMLInputElement>('#metadata_extra_atoms')?.disabled).toBe(true);
		expect(target.textContent).toContain('PROCESSING_METADATA_UPSTREAM_ONLY');
		expect(target.textContent).toContain('PROCESSING_METADATA_EXTRA_ATOMS');
	});

	it('renders the pinned controls read-only with a deployment hint', async () => {
		await mountWith(['title'], {
			metadata_fields_pinned: true,
			metadata_chapters_pinned: true
		});
		// The pinned value is still shown (checked), but the controls are
		// disabled so a save cannot be made to look like an edit.
		expect(checkedIds().size).toBe(1);
		expect(checkedIds().has('title')).toBe(true);
		const checkboxes = [...target.querySelectorAll<HTMLInputElement>('.metadata-field-grid input[type=checkbox]')];
		expect(checkboxes.length).toBe(ALL_FIELDS.length);
		for (const c of checkboxes)
			expect(c.disabled).toBe(true);
		const radios = [...target.querySelectorAll<HTMLInputElement>('input[name=chapters_policy]')];
		expect(radios.length).toBe(2);
		for (const r of radios)
			expect(r.disabled).toBe(true);
		expect(target.textContent).toContain('PROCESSING_METADATA_FIELDS');
		expect(target.textContent).toContain('PROCESSING_METADATA_CHAPTERS');
	});

	it('keeps the chapter policy editable while upstream-only is on and explains the override', async () => {
		await mountWith(null);
		const upstream = target.querySelector<HTMLInputElement>('#metadata_upstream_only')!;
		expect(upstream.checked).toBe(true);
		const radios = [...target.querySelectorAll<HTMLInputElement>('input[name=chapters_policy]')];
		expect(radios.length).toBe(2);
		// Books that opt out of upstream-only still use the saved chapter
		// policy, so the radios stay editable; the help text explains that
		// the upstream-only jobs override the choice.
		for (const r of radios)
			expect(r.disabled).toBe(false);
		expect(target.textContent).toContain('Upstream metadata only is on, so jobs write the matched');
	});

	it('disables the chapter policy when the chapter key is deployment-pinned', async () => {
		await mountWith(null, { metadata_chapters_pinned: true });
		const radios = [...target.querySelectorAll<HTMLInputElement>('input[name=chapters_policy]')];
		expect(radios.length).toBe(2);
		for (const r of radios)
			expect(r.disabled).toBe(true);
	});
});

// The repair list (profiles the current engine rejects) is server-derived:
// the page must mirror it from the wire, not track it client-side. The PUT
// save copies the list from the response (an engine swap re-derives it
// server-side in the same save), and a profile mutation re-fetches GET
// /settings on the same reload path.
describe('settings invalid output profiles repair list', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	const invalidProfile: InvalidOutputProfile = {
		id: 7,
		name: 'Wide',
		format: '{series_position}/{title}',
		error: 'unsupported token'
	};
	const validProfile: OutputProfile = {
		id: 8,
		name: 'Shelf',
		output_dir: '/shelf',
		output_scheme: '{author}/{title}',
		created_at: '2026-01-01T00:00:00Z',
		updated_at: '2026-01-01T00:00:00Z'
	};

	function invalidListRows(): number {
		return target.querySelectorAll('.profile-list--invalid .profile-row').length;
	}

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		postMock.mockReset();
		putMock.mockReset();
		delMock.mockReset();
		// {author} is in the engine token vocabulary, so the default
		// {author}/{title} scheme passes the form validation that gates
		// the save; the PUT/DEL mocks answer the profile mutations.
		engineCaps.set({
			field_policies: { scalar_fields: ['title'] },
			path_tokens: [
				{ name: 'title', value: 'title', example: 'The Book' },
				{ name: 'author', value: 'author', example: 'The Author' }
			]
		});
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		putMock.mockResolvedValue({});
		delMock.mockResolvedValue({});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage() {
		component = mount(SettingsPage, { target });
		flushSync();
		await vi.advanceTimersByTimeAsync(250); // delayedLoad
	}

	it('copies invalid_output_profiles from the PUT response into the repair list', async () => {
		await mountPage();
		// Clean start: the repair list is not rendered.
		expect(invalidListRows()).toBe(0);

		// The save (e.g. an engine-binary swap) re-derives the list
		// server-side and returns it in the PUT response; the page must
		// copy it into the visible repair list from that response, not
		// wait for a follow-up GET.
		putMock.mockResolvedValue({ ...settingsFixture(), invalid_output_profiles: [invalidProfile] });
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find(
			(b) => b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		expect(putMock).toHaveBeenCalledWith('/settings', expect.anything());
		expect(invalidListRows()).toBe(1);
		expect(target.textContent).toContain('Wide');
		expect(target.textContent).toContain('{series_position}/{title}');
	});

	it('refreshes the repair list from GET /settings after a profile mutation', async () => {
		// The server's verdict tracks the delete: one rejected profile
		// until the profile is gone, then clean.
		getMock.mockImplementation(async (path: string) => {
			const deleted = delMock.mock.calls.length > 0;
			if (path === '/settings')
				return { ...settingsFixture(), invalid_output_profiles: deleted ? [] : [invalidProfile] };
			if (path === '/output-profiles')
				return { profiles: deleted ? [] : [validProfile] };
			return {};
		});
		await mountPage();
		expect(invalidListRows()).toBe(1);

		// Delete the only profile: the mutation path must re-fetch
		// /output-profiles AND /settings, and the repair list must drop to
		// the server's new (empty) verdict.
		const deleteBtn = target.querySelector<HTMLButtonElement>(
			'button[aria-label="Delete profile Shelf"]'
		);
		if (!deleteBtn) throw new Error('Delete profile button not rendered');
		deleteBtn.click();
		await vi.advanceTimersByTimeAsync(0);
		const confirm = target.querySelector<HTMLButtonElement>('#profile-delete-confirm');
		if (!confirm) throw new Error('delete confirmation not rendered');
		confirm.click();
		await vi.advanceTimersByTimeAsync(0);
		expect(delMock).toHaveBeenCalledWith('/output-profiles/8');
		expect(invalidListRows()).toBe(0);
		expect(target.textContent).not.toContain('Wide');
	});
});

// The Save button closes a long form. Its result must land in the always-
// mounted status region beside it (a top-of-page banner is out of view when
// the user is at the save bar), and a new save must restart the success
// message's countdown rather than let the previous timer cut it short.
describe('settings save result at the save bar', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		putMock.mockReset();
		// Indexing off: no in-flight poller to advance past the save.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return { ...settingsFixture(), indexing_enabled: false };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		unmount(component);
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage() {
		component = mount(SettingsPage, { target });
		flushSync();
		await vi.advanceTimersByTimeAsync(250); // delayedLoad
	}

	function status() {
		const el = target.querySelector('.settings-save__status');
		if (!el) throw new Error('save status region not rendered');
		return el;
	}

	async function clickSave() {
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
			b.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
	}

	it('shows a confirmed save beside the button', async () => {
		putMock.mockResolvedValue(settingsFixture());
		await mountPage();
		await clickSave();
		expect(status().textContent).toContain('Settings saved.');
		expect(status().querySelector('.settings-save__result--ok')).not.toBeNull();
	});

	it('shows a server failure beside the button, with its detail below the bar', async () => {
		putMock.mockRejectedValue(new Error('completed directory "/out" is not writable: permission denied'));
		await mountPage();
		await clickSave();
		// The bar carries the verdict; the long server sentence must not
		// stretch it.
		expect(status().textContent).toContain('Settings not saved.');
		expect(status().textContent).not.toContain('not writable');
		const link = status().querySelector<HTMLAnchorElement>('.settings-save__error-link');
		expect(link?.textContent).toBe('View error details');
		if (!link) throw new Error('failure detail link not rendered');
		const detail = target.querySelector('.settings-save__error');
		if (!detail) throw new Error('failure detail not rendered');
		expect(link.hash).toBe(`#${detail.id}`);
		expect(detail.id).toBe('settings-save-error');
		// Detail comes AFTER the bar, so the button cannot be pushed.
		const bar = target.querySelector('.settings-save')!;
		expect(bar.compareDocumentPosition(detail) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
	});

	it('shows a validation block beside the button and never sends the save', async () => {
		await mountPage();
		const input = target.querySelector<HTMLInputElement>('#input_dir');
		if (!input) throw new Error('input_dir not rendered');
		input.value = '';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		await clickSave();
		expect(putMock).not.toHaveBeenCalled();
		expect(status().textContent).toContain(
			'Settings not saved. Fix the highlighted fields above.'
		);
	});

	it('restarts the success countdown on a second save', async () => {
		putMock.mockResolvedValue(settingsFixture());
		await mountPage();
		await clickSave();
		expect(status().textContent).toContain('Settings saved.');

		// Second save inside the first message's 3 s window.
		await vi.advanceTimersByTimeAsync(2000);
		await clickSave();

		// Past the FIRST timer's deadline (t=3000): the restarted timer
		// keeps the new confirmation visible.
		await vi.advanceTimersByTimeAsync(1500); // t=3500
		expect(status().textContent).toContain('Settings saved.');

		await vi.advanceTimersByTimeAsync(1600); // t=5100
		expect(status().textContent).not.toContain('Settings saved.');
	});
});

describe('settings AudiobookDB API key status', () => {
	let target: HTMLElement;
	let component: Record<string, any> | undefined;
	const quotaPath = '/settings/audiobookdb/quota';
	const quotaMock = vi.fn<() => Promise<AudiobookDBQuotaResult>>();

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		putMock.mockReset();
		// Reset here, not in mountPage: a test that installs a deferred
		// implementation before mounting keeps it, while a test that does not
		// starts from a clean mock instead of the previous test's.
		quotaMock.mockReset();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsFixture();
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		if (component) unmount(component);
		target.remove();
		vi.useRealTimers();
	});

	async function mountPage(overrides: Partial<Settings> = {}) {
		// The quota mock is reset in beforeEach, not here: a test that
		// installs a deferred implementation before mounting keeps it (the
		// background check fires during the load and must stay in flight
		// until the save aborts it). Only the call log is cleared.
		quotaMock.mockClear();
		postMock.mockReset();
		postMock.mockImplementation(async (path: string) => {
			if (path === quotaPath) return quotaMock();
			throw new Error(`Unexpected POST: ${path}`);
		});
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return { ...settingsFixture(), ...overrides };
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		component = mount(SettingsPage, { target });
		flushSync();
		await vi.advanceTimersByTimeAsync(250);
	}

	it('shows anonymous-rate-limit guidance when no key is saved', async () => {
		await mountPage();
		expect(target.textContent).toContain('No key saved. Requests use anonymous rate limits.');
		expect(target.querySelector('#audiobookdb-key-presence')).toBeNull();
		expect(target.querySelector('[data-testid="audiobookdb-key-health"]')).toBeNull();
	});

	it('does not start the background check when the page unmounts mid-load', async () => {
		// The settings GET resolves after the component is gone: the
		// background check must not fire for a page that is already unmounted.
		const { promise: settingsRead, resolve: resolveSettings } = Promise.withResolvers<Settings>();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') return settingsRead;
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		postMock.mockReset();
		postMock.mockImplementation(async (path: string) => {
			if (path === quotaPath) return quotaMock();
			throw new Error(`Unexpected POST: ${path}`);
		});
		quotaMock.mockResolvedValue({ state: 'available', limit: 10, remaining: 9, reset_at: '2026-12-03T00:00:00Z' });
		component = mount(SettingsPage, { target });
		flushSync();
		unmount(component);
		component = undefined;
		resolveSettings({ ...settingsFixture(), audiobookdb_api_key_set: true });
		await vi.advanceTimersByTimeAsync(250);
		flushSync();
		expect(postMock.mock.calls.some(([path]) => path === quotaPath)).toBe(false);
	});

	it('marks a saved key next to the label and checks the key in the background', async () => {
		await mountPage({ audiobookdb_api_key_set: true });
		const input = target.querySelector<HTMLInputElement>('#audiobookdb_api_key');
		const label = target.querySelector('label[for="audiobookdb_api_key"]');
		expect(label?.parentElement?.textContent).toContain('Key saved');
		expect(input?.disabled).toBe(false);
		expect(input?.value).toBe('');
		// The background check runs on load: the quota POST was sent.
		expect(postMock.mock.calls.some(([path]) => path === quotaPath)).toBe(true);
	});

	it.each([undefined, 'https://audiobookdb.org/api', 'https://api.audiobookdb.org/api/'])(
		'hides the endpoint readout for a standard URL (%s)', async (url) => {
			await mountPage({ audiobookdb_base_url: url });
			expect(target.textContent).not.toContain('API base URL');
		}
	);

	it('shows a configured nonstandard endpoint as read-only', async () => {
		const url = 'https://staging.audiobookdb.org/api';
		await mountPage({ audiobookdb_base_url: url });
		expect(target.textContent).toContain('Custom API base URL');
		expect(target.textContent).toContain(url);
		expect([...target.querySelectorAll('input')].some((input) => input.value === url)).toBe(false);
	});

	it('locks an environment-managed key and names both supported variables', async () => {
		await mountPage({ audiobookdb_api_key_set: true, audiobookdb_api_key_env_managed: true });
		const input = target.querySelector<HTMLInputElement>('#audiobookdb_api_key');
		expect(input?.disabled).toBe(true);
		expect(target.querySelector('#audiobookdb-key-presence')?.textContent).toContain('Environment key');
		const help = target.querySelector('#audiobookdb-key-help')?.textContent;
		expect(help).toContain('AUDIOBOOKDB_API_KEY');
		expect(help).toContain('API_KEY_API_KEY');
		expect(quotaStatus()?.textContent).toContain('Not checked yet');
	});

	it.each([
		['accepted', 'Key valid', 'Last lookup'],
		['rejected', 'Key rejected', 'account email is verified'],
		['rate_limited', 'Rate limited', 'Try again later'],
		['connection_error', 'Connection failed', 'connection to AudiobookDB'],
		['service_error', 'AudiobookDB service error', 'Try the lookup again later'],
		['unexpected_response', 'Unreadable response', 'Try again later'],
		['request_rejected', 'Lookup rejected', 'Try a different lookup'],
		['missing_scope', 'Missing catalog permissions', 'Catalog read and search']
	] as const)('explains a %s lookup without HTTP codes', async (outcome, label, hint) => {
		const timestamp = '2026-11-30T15:42:07.123Z';
		await mountPage({ audiobookdb_api_key_set: true, audiobookdb_api_key_status: { outcome, timestamp } });
		const status = target.querySelector('[data-testid="audiobookdb-key-health"]');
		expect(status?.textContent).toContain(label);
		expect(status?.textContent).toContain(hint);
		expect(status?.querySelector('time')?.getAttribute('datetime')).toBe(timestamp);
		expect(status?.textContent).not.toMatch(/2xx|401|403|429/);
	});

	it.each([
		[undefined, 0, true],
		['https://api.audiobookdb.org/api/', 7192, true],
		['https://staging.audiobookdb.org/api', 7192, false]
	] as const)('shows the observed quota for %s without assuming a maximum', async (url, remaining, showReset) => {
		await mountPage({
			audiobookdb_base_url: url,
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: {
				outcome: 'accepted',
				timestamp: '2026-11-30T15:42:07.123Z',
				daily_units_remaining: remaining
			}
		});
		const status = target.querySelector('[data-testid="audiobookdb-key-health"]')?.textContent ?? '';
		expect(status).toContain(`${remaining.toLocaleString()} cost units left at last lookup`);
		expect(status.includes('resets at midnight UTC')).toBe(showReset);
	});

	function button(text: string) {
		const found = [...target.querySelectorAll<HTMLButtonElement>('button')].find((b) => b.textContent?.trim() === text);
		if (!found) throw new Error(`Button not rendered: ${text}`);
		return found;
	}

	function quotaStatus() {
		return target.querySelector('[data-testid="audiobookdb-key-health"]');
	}

	async function settle() {
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
	}

	it('recommends a dedicated Catalog read and search key and never checks a keyless instance on load', async () => {
		await mountPage();
		expect(target.textContent).toContain('Catalog read and search');
		expect(target.querySelector('a[href="https://audiobookdb.org/settings/api-key"]')).not.toBeNull();
		expect(quotaStatus()).toBeNull();
		expect(postMock.mock.calls.some(([path]) => path === quotaPath)).toBe(false);
	});

	it('shows the actual limit and reset time even at zero, without hiding a catalog failure', async () => {
		const reset = '2026-12-03T00:00:00Z';
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_env_managed: true,
			audiobookdb_api_key_status: { outcome: 'missing_scope', timestamp: '2026-12-02T13:30:00Z' }
		});
		quotaMock.mockResolvedValue({ state: 'available', limit: 13861, remaining: 0, reset_at: reset });
		button('Re-check key and quota').click();
		await settle();
		expect(quotaStatus()?.textContent).toContain('Key valid');
		expect(quotaStatus()?.textContent).toContain(`0 of ${(13861).toLocaleString()} cost units left`);
		expect(quotaStatus()?.querySelector('time[datetime="' + reset + '"]')).not.toBeNull();
		expect(quotaStatus()?.textContent).toContain('Missing catalog permissions');
	});

	it.each([
		['unsupported', 'does not offer a quota check yet', 'Key valid'],
		['rejected', 'did not accept this quota check', 'Quota check rejected'],
		['rate_limited', 'limited quota checks', 'Key valid'],
		['unavailable', 'Could not check the key and quota', 'Key valid'],
		['no_key', 'No active key', 'No active key']
	] as const)('keeps passive quota on %s without guessing a total', async (state, message, verdict) => {
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
		});
		quotaMock.mockResolvedValue({ state });
		button('Re-check key and quota').click();
		await settle();
		expect(quotaStatus()?.textContent).toContain(message);
		expect(quotaStatus()?.textContent).toContain(verdict);
		expect(target.textContent).toContain('12 cost units left');
	});

	it.each([
		{ scopes: ['catalog:read', 'catalog:search'], label: 'Catalog read, Catalog search', extra: false, missing: false },
		{ scopes: ['catalog:read', 'catalog:search', 'shelves:read'], label: 'Read own shelves', extra: true, missing: false },
		{ scopes: ['catalog:read', 'catalog:search', 'future:export'], label: 'future:export', extra: true, missing: false },
		{ scopes: ['catalog:read'], label: 'Catalog read', extra: false, missing: true },
		{ scopes: [], label: 'None', extra: false, missing: true },
		{ scopes: undefined, label: "AudiobookDB did not report this key's permissions.", extra: false, missing: false }
	])('shows grants $scopes and warns only about reported permission gaps or extras', async ({ scopes, label, extra, missing }) => {
		await mountPage({ audiobookdb_api_key_set: true });
		quotaMock.mockResolvedValue({ state: 'available', limit: 12, remaining: 8, reset_at: '2026-12-03T00:00:00Z', granted_scopes: scopes });
		button('Re-check key and quota').click();
		await settle();
		const status = quotaStatus();
		expect(status?.textContent).toContain(label);
		expect(status?.textContent).toContain('8 of 12 cost units left');
		expect(status?.textContent?.includes('Extra permissions.')).toBe(extra);
		expect(status?.textContent?.includes('Missing catalog permissions.')).toBe(missing);
		expect(!!status?.querySelector('a[href="https://audiobookdb.org/settings/api-key"]')).toBe(extra);
	});

	it('discards a late quota check when Settings saves a replacement key', async () => {
		let finish!: (value: AudiobookDBQuotaResult) => void;
		// The deferred promise must exist before mount: the background check
		// fires during the load and stays in flight until the save aborts it.
		quotaMock.mockImplementation(() => new Promise((resolve) => { finish = resolve; }));
		await mountPage({ audiobookdb_api_key_set: true });
		// The background check is in flight, so the re-check button reads
		// "Checking…" and is busy.
		expect(button('Checking…').disabled).toBe(true);
		const input = target.querySelector<HTMLInputElement>('#audiobookdb_api_key')!;
		input.value = 'different-key';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		putMock.mockResolvedValue({ ...settingsFixture(), audiobookdb_api_key_set: true });
		button('Save settings').click();
		await settle();
		finish({ state: 'available', limit: 313, remaining: 312, reset_at: '2026-12-03T00:00:00Z' });
		await settle();
		expect(quotaStatus()?.textContent).toContain('Not checked yet');
		expect(button('Re-check key and quota').disabled).toBe(false);
	});

	it('invalidates the old lookup status when a failed save replaces the key', async () => {
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: {
				outcome: 'accepted',
				timestamp: '2026-12-02T13:30:00Z',
				daily_units_remaining: 12
			}
		});
		const input = target.querySelector<HTMLInputElement>('#audiobookdb_api_key')!;
		input.value = 'different-key';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		// The server stores the replacement but the response is lost: the
		// old key's daily balance and "Key valid" label must not survive.
		putMock.mockRejectedValue(new Error('response lost'));
		button('Save settings').click();
		await settle();
		const status = target.querySelector('[data-testid="audiobookdb-key-health"]');
		expect(status?.textContent).toContain('Not checked yet');
		expect(status?.textContent).not.toContain('12 cost units left');
	});

	it('recovers the live lookup snapshot when the server rejects the save before writing', async () => {
		// The draft's snapshot is stale; the server holds a different key.
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: {
				outcome: 'accepted',
				timestamp: '2026-12-02T13:30:00Z',
				daily_units_remaining: 12
			}
		});
		const input = target.querySelector<HTMLInputElement>('#audiobookdb_api_key')!;
		input.value = 'different-key';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		// A 400 is a confirmed pre-write rejection, but the response does not
		// say which key the server holds, so the page re-reads the credential
		// indicators. The fresh snapshot (a different, rejected key) replaces
		// the stale draft one.
		putMock.mockRejectedValue(new ApiError(400, 'output directory must not be empty'));
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return {
					...settingsFixture(),
					audiobookdb_api_key_set: true,
					audiobookdb_api_key_status: { outcome: 'rejected', timestamp: '2026-12-03T00:00:00Z' }
				};
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		button('Save settings').click();
		await settle();
		const status = target.querySelector('[data-testid="audiobookdb-key-health"]');
		expect(status?.textContent).toContain('Key rejected');
		expect(status?.textContent).not.toContain('12 cost units left');
	});

	it('clears a stale verdict when the server reports a cross-tab credential change', async () => {
		// Another tab replaced the key between this tab's load and its
		// save: the server's presence flags and endpoint cannot tell this
		// save from a no-op, but the identity signal can. The verdict and
		// quota result must clear even though the flags match the draft.
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: {
				outcome: 'accepted',
				timestamp: '2026-12-02T13:30:00Z',
				daily_units_remaining: 12
			}
		});
		putMock.mockResolvedValue({
			...settingsFixture(),
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_env_managed: false,
			audiobookdb_api_key_status: { outcome: 'rejected', timestamp: '2026-12-03T00:00:00Z' },
			audiobookdb_api_key_id_changed: true
		});
		button('Save settings').click();
		await settle();
		const status = quotaStatus();
		expect(status?.textContent).toContain('Key rejected');
		expect(status?.textContent).not.toContain('12 cost units left');
		expect(button('Re-check key and quota').disabled).toBe(false);
	});

	it('applies null status from PUT immediately without reloading', async () => {
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-11-30T15:42:07.123Z' }
		});
		putMock.mockResolvedValue({
			...settingsFixture(),
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_env_managed: false,
			audiobookdb_api_key_status: null
		});
		// Mount already issues the /settings reads (the settings load plus the
		// profile-load invalid-profile refresh); the save must add NONE.
		const settingsCallsBefore = getMock.mock.calls.filter((call) => call[0] === '/settings').length;
		const save = [...target.querySelectorAll<HTMLButtonElement>('button')].find((button) =>
			button.textContent?.includes('Save settings')
		);
		if (!save) throw new Error('Save settings button not rendered');
		save.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		// The PUT applied a null status: the panel no longer shows the old
		// key's verdict. The load's background check has already landed (its
		// default mock resolves to no result, which the page reads as
		// unavailable), so the panel shows the not-checked state with that
		// message rather than the stale "Key valid".
		expect(target.querySelector('[data-testid="audiobookdb-key-health"]')?.textContent).toContain(
			'Not checked yet'
		);
		expect(getMock.mock.calls.filter((call) => call[0] === '/settings')).toHaveLength(settingsCallsBefore);
	});

	// The quota endpoint is not offered by every deployment. When a check
	// falls back to the passive lookup snapshot, the snapshot must be
	// refreshed from GET /settings so a newer observation recorded in
	// another tab is shown — without another upstream catalog request.
	it.each([
		['unsupported', 'does not offer a quota check yet'],
		['rejected', 'did not accept this quota check'],
		['rate_limited', 'limited quota checks'],
		['unavailable', 'Could not check the key and quota'],
		['no_key', 'No active key']
	] as const)('refreshes the passive snapshot when the quota check falls back to %s', async (state, message) => {
		// The mount's background check lands with the fixture's null status;
		// the manual re-check below is the one whose fallback refresh is
		// observed.
		quotaMock.mockResolvedValue({ state });
		await mountPage({ audiobookdb_api_key_set: true });
		const settingsCallsBefore = getMock.mock.calls.filter((call) => call[0] === '/settings').length;
		const quotaCallsBefore = postMock.mock.calls.filter(([path]) => path === quotaPath).length;
		// A manual re-check falls back to the passive snapshot.
		button('Re-check key and quota').click();
		await settle();
		expect(quotaStatus()?.textContent).toContain(message);
		// The fallback refreshed the passive snapshot from GET /settings.
		expect(getMock.mock.calls.filter((call) => call[0] === '/settings')).toHaveLength(settingsCallsBefore + 1);
		// No additional upstream quota request was made.
		expect(postMock.mock.calls.filter(([path]) => path === quotaPath)).toHaveLength(quotaCallsBefore + 1);
	});

	// The fallback refresh is an in-flight request like the quota check:
	// resetQuotaCheck must abort it, so a key-changing save can never be
	// followed by the old refresh GET restoring the previous verdict.
	it('aborts the fallback refresh when Settings saves a replacement key', async () => {
		// The deferred GET rejects when its signal aborts, the way a real
		// fetch does. The refresh's continuation is queued ahead of the
		// abort (the deferred resolves before the save below), so the
		// gate must observe the abort AFTER a queued continuation. The
		// old gate (the one-shot _changed flag) would pass here: the
		// other tab's PUT consumed the flag, so this refresh would not
		// clear the verdict. Arming starts after the mount settles: the
		// background check runs on load and must be finished before the
		// manual re-check can fire.
		const { promise: refreshRead, resolve: resolveRefresh, reject: rejectRefresh } =
			Promise.withResolvers<Settings>();
		quotaMock.mockResolvedValue({ state: 'unsupported' });
		await mountPage({ audiobookdb_api_key_set: true });
		// The mount's background check has landed. Install the deferred
		// AFTER mountPage: mountPage replaces the get mock, so a
		// pre-mount deferred would be overwritten.
		getMock.mockImplementation(async (path: string, init?: RequestInit) => {
			if (path === '/settings' && init?.signal) {
				if (init.signal.aborted) throw new Error('aborted');
				init.signal.addEventListener('abort', () => rejectRefresh(new Error('aborted')));
				return refreshRead;
			}
			if (path === '/settings')
				return {
					...settingsFixture(),
					audiobookdb_api_key_set: true,
					audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
				};
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		button('Re-check key and quota').click();
		await settle();
		// The manual re-check fell back and its refresh GET is in flight.
		expect(getMock.mock.calls.some((call) => call[0] === '/settings' && call[1]?.signal != null)).toBe(true);
		// Resolve before the save: the refresh's continuation queues ahead
		// of the abort below, so the gate is exercised on a queued
		// continuation instead of an already-rejected promise.
		resolveRefresh({
			...settingsFixture(),
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
		});
		const input = target.querySelector<HTMLInputElement>('#audiobookdb_api_key')!;
		input.value = 'different-key';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		putMock.mockResolvedValue({
			...settingsFixture(),
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'rejected', timestamp: '2026-12-03T00:00:00Z' }
		});
		button('Save settings').click();
		await settle();
		expect(quotaStatus()?.textContent).toContain('Key rejected');
		expect(quotaStatus()?.textContent).not.toContain('12 cost units left');
	});

	// The fallback refresh is a GET consumer like the others: when the
	// server reports the credential changed in another tab, the stale
	// verdict must clear even though the flags match the draft.
	it('clears a stale verdict when the fallback refresh reports a credential change', async () => {
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
		});
		expect(quotaStatus()?.textContent).toContain('12 cost units left');
		// Another tab replaced the key: the refreshed snapshot carries the
		// change flag. The old key's verdict must not survive beside the
		// new key's snapshot.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return {
					...settingsFixture(),
					audiobookdb_api_key_set: true,
					audiobookdb_api_key_status: { outcome: 'rejected', timestamp: '2026-12-03T00:00:00Z', daily_units_remaining: 3 },
					audiobookdb_api_key_id_changed: true
				};
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		button('Re-check key and quota').click();
		await settle();
		const status = quotaStatus();
		// The refreshed snapshot is shown; the old key's verdict is gone.
		expect(status?.textContent).toContain('Key rejected');
		expect(status?.textContent).toContain('3 cost units left');
		expect(status?.textContent).not.toContain('Key valid');
		expect(status?.textContent).not.toContain('12 cost units left');
		expect(button('Re-check key and quota').disabled).toBe(false);
	});

	// The refreshed presence flags decide the panel: a refresh that reports
	// the key was removed elsewhere must take the panel off the page.
	it('removes the panel when the fallback refresh reports no key', async () => {
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
		});
		expect(quotaStatus()).not.toBeNull();
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return {
					...settingsFixture(),
					audiobookdb_api_key_set: false,
					audiobookdb_api_key_status: null
				};
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		button('Re-check key and quota').click();
		await settle();
		expect(quotaStatus()).toBeNull();
	});

	// A rejected refresh GET is not an error state: the panel keeps the
	// prior snapshot text and shows no error.
	it('keeps the prior status when the fallback refresh GET rejects', async () => {
		// The mount's background check lands with the stale accepted snapshot.
		quotaMock.mockResolvedValue({ state: 'unavailable' });
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
		});
		expect(quotaStatus()?.textContent).toContain('Key valid');
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings') throw new ApiError(500, 'refresh failed');
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		button('Re-check key and quota').click();
		await settle();
		const status = quotaStatus();
		expect(status?.textContent).toContain('Key valid');
		expect(status?.textContent).toContain('12 cost units left');
		expect(target.textContent).not.toContain('refresh failed');
		expect(target.querySelector('#settings-save-error')).toBeNull();
	});

	// The refreshed snapshot is the one the panel shows: a newer observation
	// recorded in another tab must replace the stale one.
	it('shows the refreshed snapshot after a fallback re-check', async () => {
		// The mount's background check lands with a stale accepted snapshot.
		quotaMock.mockResolvedValue({ state: 'unsupported' });
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
		});
		expect(quotaStatus()?.textContent).toContain('12 cost units left');
		// A newer observation recorded in another tab: the manual re-check
		// falls back to the passive snapshot, which refreshes from GET
		// /settings and shows the newer balance.
		getMock.mockImplementation(async (path: string) => {
			if (path === '/settings')
				return {
					...settingsFixture(),
					audiobookdb_api_key_set: true,
					audiobookdb_api_key_status: {
						outcome: 'rejected',
						timestamp: '2026-12-03T00:00:00Z',
						daily_units_remaining: 5
					}
				};
			if (path === '/output-profiles') return { profiles: [] };
			return {};
		});
		button('Re-check key and quota').click();
		await settle();
		expect(quotaStatus()?.textContent).toContain('5 cost units left');
		expect(quotaStatus()?.textContent).not.toContain('12 cost units left');
	});

	it('clears the quota verdict on a raw identity move even when the one-shot flag is false', async () => {
		// Another tab consumed the one-shot _changed flag, so this tab's
		// unrelated save reports it false — but the raw identity token moved.
		// The comparison must detect the move (not the flag) and clear the
		// old key's quota verdict, so the stale quota is never shown beside
		// the new key's lookup status.
		await mountPage({
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_id: 'old-key-id',
			audiobookdb_api_key_status: { outcome: 'accepted', timestamp: '2026-12-02T13:30:00Z', daily_units_remaining: 12 }
		});
		putMock.mockResolvedValue({
			...settingsFixture(),
			audiobookdb_api_key_set: true,
			audiobookdb_api_key_id: 'new-key-id',
			// The one-shot flag was consumed by another tab: this save sees
			// it false. The raw identity move is the only signal.
			audiobookdb_api_key_id_changed: false
		});
		button('Save settings').click();
		await settle();
		// The old key's quota verdict is cleared (not shown beside the new
		// key): the panel falls back to "Not checked yet".
		expect(quotaStatus()?.textContent).toContain('Not checked yet');
		expect(quotaStatus()?.textContent).not.toContain('12 cost units left');
	});

	it('clears the submitted key draft after a successful save', async () => {
		// The entered password must not survive the save: the next unrelated
		// save would otherwise resend it (invalidating the quota panel as if
		// it were a key change) and could overwrite a key another tab
		// replaced in the meantime.
		await mountPage({ audiobookdb_api_key_set: true });
		const input = target.querySelector<HTMLInputElement>('#audiobookdb_api_key')!;
		input.value = 'secret-key';
		input.dispatchEvent(new Event('input', { bubbles: true }));
		putMock.mockResolvedValue({ ...settingsFixture(), audiobookdb_api_key_set: true });
		button('Save settings').click();
		await settle();
		// The draft is cleared: the input no longer holds the submitted key.
		expect(input.value).toBe('');
	});
});

