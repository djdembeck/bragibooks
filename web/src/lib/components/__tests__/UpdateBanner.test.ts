import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const { getMock, postMock } = vi.hoisted(() => ({ getMock: vi.fn(), postMock: vi.fn() }));

vi.mock('#lib/api.js', () => ({
	get: getMock,
	put: vi.fn(),
	post: postMock,
	del: vi.fn(),
	ApiError: class ApiError extends Error {}
}));

import UpdateBanner from '../UpdateBanner.svelte';
import type { UpdateStatus } from '../../types.js';

const DISMISS_KEY = 'bragibooks_update_dismissed';

function updateFixture(overrides: Partial<UpdateStatus> = {}): UpdateStatus {
	return {
		enabled: true,
		env_managed: false,
		check_status: 'ok',
		comparable: true,
		update_available: true,
		current: '1.3.2',
		latest: '1.4.0',
		published_at: '2026-12-01T00:00:00Z',
		release_url: 'https://github.com/djdembeck/bragibooks/releases/tag/v1.4.0',
		checked_at: '2026-12-10T00:00:00Z',
		...overrides
	};
}

describe('update banner', () => {
	let target: HTMLElement;
	let component: Record<string, any>;

	beforeEach(() => {
		vi.useFakeTimers();
		getMock.mockReset();
		localStorage.clear();
		target = document.createElement('div');
		document.body.appendChild(target);
	});

	afterEach(() => {
		try {
			unmount(component);
		} catch {
			// not mounted (the test already unmounted it)
		}
		target.remove();
		localStorage.clear();
		vi.useRealTimers();
	});

	function banner() {
		return target.querySelector('.update-banner');
	}

	it('shows the notice when an update is available', async () => {
		getMock.mockResolvedValue(updateFixture());
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		const el = banner();
		expect(el).not.toBeNull();
		expect(el!.textContent).toContain('1.4.0');
		expect(el!.textContent).toContain('1.3.2');
		const link = el!.querySelector<HTMLAnchorElement>('a');
		expect(link?.getAttribute('href')).toBe(
			'https://github.com/djdembeck/bragibooks/releases/tag/v1.4.0'
		);
		expect(link?.getAttribute('target')).toBe('_blank');
		expect(link?.getAttribute('rel')).toBe('noopener noreferrer');
		// The operator's real next step: a path to the upgrade guide.
		const guide = el!.querySelectorAll<HTMLAnchorElement>('a')[1];
		expect(guide?.textContent).toContain('How to update');
		expect(guide?.getAttribute('href')).toBe(
			'https://github.com/djdembeck/bragibooks/blob/develop/docs/upgrading.md'
		);
	});

	it('stays hidden when up to date', async () => {
		getMock.mockResolvedValue(updateFixture({ update_available: false }));
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()).toBeNull();
	});

	it('stays hidden when the check is pending', async () => {
		getMock.mockResolvedValue(updateFixture({ check_status: 'pending', update_available: false, latest: undefined }));
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()).toBeNull();
	});

	it('stays hidden when checks are disabled', async () => {
		getMock.mockResolvedValue(updateFixture({ enabled: false }));
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()).toBeNull();
	});

	it('shows an unavailable state with Retry when the read fails', async () => {
		getMock.mockRejectedValue(new Error('network'));
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		const el = banner();
		expect(el).not.toBeNull();
		expect(el!.textContent).toContain('Update check unavailable');
		const retry = el!.querySelector<HTMLButtonElement>('.update-banner__link');
		expect(retry?.textContent).toContain('Retry');

		// Retry runs a FRESH check through the manual endpoint and clears
		// the unavailable state on success.
		postMock.mockResolvedValue(updateFixture({ update_available: false, check_status: 'ok' }));
		retry!.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(postMock).toHaveBeenCalledWith('/updates/check', {});
		expect(banner()).toBeNull();
	});

	it('refreshes update status while the banner remains mounted', async () => {
		getMock
			.mockResolvedValueOnce(updateFixture({ update_available: false }))
			.mockResolvedValueOnce(updateFixture());
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()).toBeNull();

		await vi.advanceTimersByTimeAsync(5 * 60 * 1000);
		flushSync();
		expect(getMock).toHaveBeenCalledTimes(2);
		expect(banner()?.textContent).toContain('Update available');
	});

	it('does not offer dismissal for an unavailable check', async () => {
		getMock.mockResolvedValue(updateFixture({ check_status: 'failed', update_available: false }));
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()?.textContent).toContain('Update check unavailable');
		expect(banner()?.querySelector('.update-banner__dismiss')).toBeNull();
	});

	it('dismisses per release and re-arms on a newer tag', async () => {
		getMock.mockResolvedValue(updateFixture());
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()).not.toBeNull();

		const dismiss = banner()!.querySelector<HTMLButtonElement>('.update-banner__dismiss');
		expect(dismiss).not.toBeNull();
		dismiss!.click();
		await vi.advanceTimersByTimeAsync(0);
		flushSync();

		expect(banner()).toBeNull();
		expect(localStorage.getItem(DISMISS_KEY)).toBe('1.4.0');

		// A newer release re-arms the banner: the marker no longer matches.
		getMock.mockResolvedValue(updateFixture({ latest: '1.5.0' }));
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()).not.toBeNull();
	});

	it('honors a dismissal marker from a previous visit', async () => {
		localStorage.setItem(DISMISS_KEY, '1.4.0');
		getMock.mockResolvedValue(updateFixture());
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		expect(banner()).toBeNull();
	});

	it('names the dismiss control for assistive tech', async () => {
		getMock.mockResolvedValue(updateFixture());
		component = mount(UpdateBanner, { target });
		await vi.advanceTimersByTimeAsync(0);
		flushSync();
		const dismiss = banner()!.querySelector<HTMLButtonElement>('.update-banner__dismiss');
		expect(dismiss?.getAttribute('aria-label')).toContain('Dismiss');
	});
});