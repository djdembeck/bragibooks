import { flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it } from 'vitest';
import SourceFormatLabel from '../SourceFormatLabel.svelte';
import type { SourceFormat } from '#lib/types.js';

describe('SourceFormatLabel', () => {
	let target: HTMLElement | undefined;
	let component: Record<string, unknown> | undefined;

	afterEach(() => {
		if (component) unmount(component);
		target?.remove();
		component = undefined;
		target = undefined;
	});

	function render(format: SourceFormat | null | undefined) {
		target = document.createElement('div');
		document.body.appendChild(target);
		component = mount(SourceFormatLabel, { target, props: { format } });
		flushSync();
	}

	it('renders USAC separately from its container', () => {
		render({ codec: 'USAC', container: 'm4b' });
		expect(target?.querySelector('.source-format__codec')?.textContent).toBe('USAC');
		expect(target?.querySelector('.source-format__container')?.textContent).toBe('m4b');
	});

	it('keeps ordinary AAC distinct and renders nothing without evidence', () => {
		render({ codec: 'aac', container: 'mp4' });
		expect(target?.querySelector('.source-format__codec')?.textContent).toBe('aac');
		expect(target?.textContent).not.toContain('USAC');

		if (component) unmount(component);
		component = undefined;
		target?.remove();
		render(null);
		expect(target?.querySelector('[data-source-format]')).toBeNull();
	});
});
