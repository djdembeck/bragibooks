import { flushSync, mount, tick, unmount, type Component } from 'svelte';
import { SAMPLE_BOOK_ID, SAMPLE_METADATA_ID, setEngineTokens } from '#lib/scheme.js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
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

	it('previews with Bragi-shaped book_id and metadata_id samples, no omission warning', async () => {
		// #555/#564: the sample payload used to copy the engine's catalog-id
		// examples, so {book_id} rendered as a number and {metadata_id} was
		// dropped (with an "omitted" warning). m4b-merge >= 2.3.1 accepts a
		// supplied metadata_id, so the preview now sends the ADB-shaped sample
		// for both id tokens and there is no omission warning.
		vi.useFakeTimers();
		setEngineTokens([
			{ name: 'title', value: 'title', example: 'T' },
			{ name: 'book_id', value: 'canonical ADB book id', example: '575' },
			{ name: 'metadata_id', value: 'catalog lookup id', example: 'B08XYZ1234' }
		]);
		postMock.mockResolvedValue({ relative_path: `${SAMPLE_METADATA_ID}/${SAMPLE_BOOK_ID}/T.m4a` });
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
		expect(payload.metadata.metadata_id).toBe(SAMPLE_METADATA_ID);
		expect(target.querySelector('.pbf-preview')!.textContent).toBe(`/out/${SAMPLE_METADATA_ID}/${SAMPLE_BOOK_ID}/T.m4a`);

		unmount(comp);
		target.remove();
	});

});

describe('PathFormatBuilder pointer reorder and removal', () => {
	beforeEach(() => {
		setEngineTokens([
			{ name: 'title', value: 'title', example: 'T' },
			{ name: 'author', value: 'author', example: 'A' }
		]);
		postMock.mockResolvedValue({ relative_path: 'x' });
	});

	function mountProbe(initial: string) {
		let seen = initial;
		const target = document.createElement('div');
		document.body.appendChild(target);
		const comp = mount(PFBProbe as Component, {
			target,
			props: {
				value: initial,
				initialOutputDir: '/out',
				onInit: () => {},
				onValue: (v: string) => (seen = v)
			}
		});
		flushSync();
		return { target, comp, value: () => seen };
	}

	/** The action row only exists once a part is selected. */
	it('reorders a selected part with the Move buttons, with boundary buttons disabled', () => {
		const { target, comp, value } = mountProbe('{author}/{title}');
		const chips = target.querySelectorAll<HTMLElement>('.pbf-strip .pbf-part');
		// author, separator, title — the separator is a movable part too.
		expect(chips.length).toBe(3);

		chips[0].click();
		flushSync();
		const actions = target.querySelectorAll<HTMLButtonElement>('.pbf-actions .pbf-action');
		expect([...actions].map((b) => b.textContent)).toEqual(['Move left', 'Move right', 'Remove']);
		expect(actions[0].disabled).toBe(true); // first part cannot move left
		expect(actions[1].disabled).toBe(false);

		// Two moves carry the selected token past the separator and past the
		// other token, i.e. a real reorder, not just a selection change.
		actions[1].click();
		flushSync();
		expect(value()).toBe('/{author}{title}');
		actions[1].click();
		flushSync();
		expect(value()).toBe('/{title}{author}');
		expect(actions[1].disabled).toBe(true); // now last part

		actions[0].click();
		flushSync();
		expect(value()).toBe('/{author}{title}'); // moving left reverses the swap
		unmount(comp);
		target.remove();
	});

	it('removes a literal text part, which has no inline ×', () => {
		const { target, comp, value } = mountProbe('PREFIX-{title}');
		const text = target.querySelector<HTMLInputElement>('.pbf-text');
		expect(text).not.toBeNull();
		text!.focus();
		flushSync();

		const remove = [...target.querySelectorAll<HTMLButtonElement>('.pbf-actions .pbf-action')].find(
			(b) => b.textContent === 'Remove'
		);
		expect(remove).toBeDefined();
		remove!.click();
		flushSync();
		expect(value()).toBe('{title}');

		unmount(comp);
		target.remove();
	});

	it('removes the tapped part through the inline × without selecting it', () => {
		const { target, comp, value } = mountProbe('{author}{title}');
		const chips = target.querySelectorAll<HTMLElement>('.pbf-strip .pbf-part');
		const x = chips[0].querySelector<HTMLElement>('.pbf-x');
		expect(x).not.toBeNull();
		x!.click();
		flushSync();
		expect(value()).toBe('{title}');

		unmount(comp);
		target.remove();
	});

	it('keeps the selected literal text marked after focus moves to the action row', () => {
		const { target, comp } = mountProbe('PREFIX-{title}');
		const text = target.querySelector<HTMLInputElement>('.pbf-text')!;
		text.focus();
		flushSync();
		expect(text.getAttribute('data-selected')).toBe('true');

		const remove = [...target.querySelectorAll<HTMLButtonElement>('.pbf-action')].find(
			(b) => b.textContent === 'Remove'
		)!;
		remove.focus();
		flushSync();
		expect(document.activeElement).toBe(remove);
		expect(text.getAttribute('data-selected')).toBe('true');

		// The marker follows `sel`, not focus: selecting another part clears it.
		target.querySelector<HTMLElement>('.pbf-strip .pbf-part')!.click();
		flushSync();
		expect(text.getAttribute('data-selected')).toBe('false');

		unmount(comp);
		target.remove();
	});

	it('moves keyboard focus to the live Move button when the activated one disables', async () => {
		const { target, comp, value } = mountProbe('{author}{title}');
		target.querySelector<HTMLElement>('.pbf-strip .pbf-part')!.click();
		flushSync();
		const [moveLeft, moveRight] = target.querySelectorAll<HTMLButtonElement>('.pbf-action');

		moveRight.focus();
		flushSync();
		expect(document.activeElement).toBe(moveRight);
		moveRight.click();
		await tick();
		flushSync();

		expect(value()).toBe('{title}{author}');
		expect(moveRight.disabled).toBe(true);
		expect(moveLeft.disabled).toBe(false);
		expect(document.activeElement).toBe(moveLeft);

		unmount(comp);
		target.remove();
	});

	it('parks keyboard focus on the palette when Remove deletes the final part', () => {
		const { target, comp, value } = mountProbe('{title}');
		target.querySelector<HTMLElement>('.pbf-strip .pbf-part')!.click();
		flushSync();
		const remove = [...target.querySelectorAll<HTMLButtonElement>('.pbf-action')].find(
			(b) => b.textContent === 'Remove'
		)!;
		remove.focus();
		flushSync();
		expect(document.activeElement).toBe(remove);

		remove.click();
		flushSync();
		expect(value()).toBe('');
		expect(target.querySelector('.pbf-actions')).toBeNull();
		const firstChip = target.querySelector<HTMLButtonElement>('.pbf-chip');
		expect(firstChip).not.toBeNull();
		expect(document.activeElement).toBe(firstChip);

		unmount(comp);
		target.remove();
	});
});
