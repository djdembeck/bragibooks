import { flushSync, mount, unmount, type Component } from 'svelte';
import { SAMPLE_BOOK_ID, setEngineTokens } from '#lib/scheme.js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import PFBProbe from './PFBProbe.svelte';

const { postMock } = vi.hoisted(() => ({ postMock: vi.fn() }));
vi.mock('#lib/api.js', () => ({ get: vi.fn(), post: postMock, put: vi.fn(), del: vi.fn(), ApiError: class ApiError extends Error {} }));

type SetOutputDir = (dir: string) => void;

afterEach(() => {
	vi.useRealTimers();
	postMock.mockReset();
});

describe('PathFormatBuilder example root', () => {
	it('re-renders the preview root when outputDir changes after the response lands', async () => {
		// The engine preview resolves a RELATIVE path; the displayed root
		// is derived from the CURRENT outputDir, so a directory change
		// after the preview resolved must repaint immediately (a
		// callback-only read of outputDir would keep the stale root).
		vi.useFakeTimers();
		setEngineTokens([
			{ name: 'title', value: 'title', example: 'T' },
			{ name: 'author', value: 'author', example: 'A' }
		]);
		postMock.mockResolvedValue({ relative_path: 'A/T.m4a' });
		let setOutputDir: SetOutputDir = () => {};
		const target = document.createElement('div');
		document.body.appendChild(target);
		const comp = mount(PFBProbe as Component, {
			target,
			props: {
				value: '{author}/{title}',
				initialOutputDir: '/old/shelf',
				onInit: (set: SetOutputDir) => (setOutputDir = set)
			}
		});
		flushSync();
		// Let the debounced preview resolve.
		await vi.advanceTimersByTimeAsync(300);
		flushSync();
		const code = target.querySelector<HTMLElement>('.pbf-preview');
		expect(code).not.toBeNull();
		expect(code!.textContent).toBe('/old/shelf/A/T.m4a');

		// Change the directory AFTER the response landed: the root must
		// follow with no new preview request.
		const postsBefore = postMock.mock.calls.length;
		setOutputDir('/new/shelf');
		flushSync();
		expect(code!.textContent).toBe('/new/shelf/A/T.m4a');
		expect(postMock.mock.calls.length).toBe(postsBefore); // no refetch

		unmount(comp);
		target.remove();
	});

	it('previews with a Bragi-shaped book id and explains the omitted metadata_id', async () => {
		// #555: the sample payload used to copy the engine's catalog-id
		// examples, so {book_id} rendered as a number and {metadata_id} was
		// dropped without explanation. The preview must send the ADB-shaped
		// sample and the builder must say why metadata_id is omitted.
		vi.useFakeTimers();
		setEngineTokens([
			{ name: 'title', value: 'title', example: 'T' },
			{ name: 'book_id', value: 'canonical ADB book id', example: '575' },
			{ name: 'metadata_id', value: 'catalog lookup id', example: 'B08XYZ1234' }
		]);
		postMock.mockResolvedValue({ relative_path: `${SAMPLE_BOOK_ID}/T.m4a` });
		const target = document.createElement('div');
		document.body.appendChild(target);
		const comp = mount(PFBProbe as Component, {
			target,
			props: {
				value: '{metadata_id}/{book_id}/{title}',
				initialOutputDir: '/out',
				onInit: () => {}
			}
		});
		flushSync();
		await vi.advanceTimersByTimeAsync(300);
		flushSync();

		const [, payload] = postMock.mock.calls[0];
		expect(payload.metadata.book_id).toBe(SAMPLE_BOOK_ID);
		expect('metadata_id' in payload.metadata).toBe(false);
		expect(target.querySelector('.pbf-preview')!.textContent).toBe(`/out/${SAMPLE_BOOK_ID}/T.m4a`);
		const warning = target.querySelector('.pbf-warning');
		expect(warning?.textContent).toContain('{metadata_id} is omitted from Bragi output paths');

		unmount(comp);
		target.remove();
	});

	it('recomputes the metadata_id warning when engine capabilities refresh', async () => {
		// The warning's example comes from the capability registry, and
		// validateScheme reads it via the store's get() (not a reactive
		// read). Settings refreshes capabilities after an engine swap while
		// this builder stays mounted, so the warning must repaint without a
		// format edit.
		vi.useFakeTimers();
		setEngineTokens([
			{ name: 'title', value: 'title', example: 'T' },
			{ name: 'metadata_id', value: 'catalog lookup id', example: 'B08XYZ1234' }
		]);
		postMock.mockResolvedValue({ relative_path: 'T.m4a' });
		const target = document.createElement('div');
		document.body.appendChild(target);
		const comp = mount(PFBProbe as Component, {
			target,
			props: {
				value: '{metadata_id}/{title}',
				initialOutputDir: '/out',
				onInit: () => {}
			}
		});
		flushSync();
		expect(target.querySelector('.pbf-warning')?.textContent).toContain('B08XYZ1234');

		setEngineTokens([
			{ name: 'title', value: 'title', example: 'T' },
			{ name: 'metadata_id', value: 'catalog lookup id', example: 'B09NEW0000' }
		]);
		flushSync();
		const warning = target.querySelector('.pbf-warning')?.textContent ?? '';
		expect(warning).toContain('B09NEW0000');
		expect(warning).not.toContain('B08XYZ1234');

		unmount(comp);
		target.remove();
	});
});
