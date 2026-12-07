import { flushSync, mount, unmount } from 'svelte';
import { describe, expect, it } from 'vitest';
import ModalProbe from './ModalProbe.svelte';

function mountProbe() {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const component = mount(ModalProbe, { target });
	flushSync();
	return {
		dialog: target.querySelector('dialog') as HTMLDialogElement,
		boundText: () => target.querySelector('#probe-bound')?.textContent?.trim(),
		setOpen(next: boolean) {
			component.setOpen(next);
			flushSync();
		},
		teardown() {
			unmount(component);
			target.remove();
		}
	};
}

describe('Modal native close lifecycle', () => {
	it('ignores an old queued close after reopening, but accepts a fresh close', () => {
		const probe = mountProbe();
		try {
			expect(probe.dialog.open).toBe(true);
			// Browsers queue native close events; happy-dom emits them synchronously.
			// Hold the real close event at capture, then deliver it after reopening
			// to deterministically exercise the browser ordering without replacing
			// Modal or the dialog's native showModal/close implementations.
			let queuedClose: Event | undefined;
			probe.dialog.addEventListener(
				'close',
				(event) => {
					queuedClose = event;
					event.stopImmediatePropagation();
				},
				{ capture: true, once: true }
			);
			probe.setOpen(false);
			expect(probe.dialog.open).toBe(false);
			expect(queuedClose).toBeDefined();

			probe.setOpen(true);
			expect(probe.dialog.open).toBe(true);
			probe.dialog.dispatchEvent(new Event(queuedClose!.type));
			flushSync();
			expect(probe.dialog.open).toBe(true);
			expect(probe.boundText()).toBe('open');

			probe.dialog.close();
			flushSync();
			expect(probe.dialog.open).toBe(false);
			expect(probe.boundText()).toBe('closed');
		} finally {
			probe.teardown();
		}
	});

	it('still closes through the visible close control', () => {
		const probe = mountProbe();
		try {
			const close = probe.dialog.querySelector('[aria-label="Close dialog"]') as HTMLButtonElement;
			close.click();
			flushSync();
			expect(probe.dialog.open).toBe(false);
			expect(probe.boundText()).toBe('closed');
		} finally {
			probe.teardown();
		}
	});

	it('closes on a backdrop click', () => {
		const probe = mountProbe();
		try {
			// The backdrop is the <dialog> element's own area: a press and
			// release on the dialog (not its content) close it.
			probe.dialog.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true }));
			probe.dialog.dispatchEvent(new PointerEvent('pointerup', { bubbles: true }));
			probe.dialog.dispatchEvent(new MouseEvent('click', { bubbles: true }));
			flushSync();
			expect(probe.dialog.open).toBe(false);
			expect(probe.boundText()).toBe('closed');
		} finally {
			probe.teardown();
		}
	});

	it('keeps the dialog open when a backdrop press ends inside the modal', () => {
		const probe = mountProbe();
		try {
			// Press the backdrop, release over the content: the click lands
			// on the <dialog> (the common ancestor), but the release was
			// inside — a drag across the boundary must not close.
			probe.dialog.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true }));
			(probe.dialog.firstElementChild as Element).dispatchEvent(
				new PointerEvent('pointerup', { bubbles: true })
			);
			probe.dialog.dispatchEvent(new MouseEvent('click', { bubbles: true }));
			flushSync();
			expect(probe.dialog.open).toBe(true);
			expect(probe.boundText()).toBe('open');
		} finally {
			probe.teardown();
		}
	});

	it('keeps the dialog open when touch capture retargets a content release to the dialog', () => {
		const probe = mountProbe();
		try {
			// Implicit pointer capture on touch: the press AND the release
			// both retarget to the <dialog>, but the release coordinates
			// land over the content — the coordinate check must keep it open.
			const contentEl = probe.dialog.firstElementChild as Element;
			contentEl.getBoundingClientRect = () => new DOMRect(0, 0, 100, 100) as DOMRect;
			probe.dialog.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, clientX: 0, clientY: 0 }));
			probe.dialog.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, clientX: 50, clientY: 50 }));
			probe.dialog.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 50, clientY: 50 }));
			flushSync();
			expect(probe.dialog.open).toBe(true);
			expect(probe.boundText()).toBe('open');
		} finally {
			probe.teardown();
		}
	});

	it('closes on a backdrop click whose release stays outside the content', () => {
		const probe = mountProbe();
		try {
			// A measurable content box: a release outside it closes, proving
			// the coordinate guard does not swallow a genuine backdrop
			// dismissal.
			const contentEl = probe.dialog.firstElementChild as Element;
			contentEl.getBoundingClientRect = () => new DOMRect(0, 0, 100, 100) as DOMRect;
			probe.dialog.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, clientX: 150, clientY: 150 }));
			probe.dialog.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, clientX: 150, clientY: 150 }));
			probe.dialog.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 150, clientY: 150 }));
			flushSync();
			expect(probe.dialog.open).toBe(false);
			expect(probe.boundText()).toBe('closed');
		} finally {
			probe.teardown();
		}
	});

	it('keeps the dialog open on a refused backdrop click', () => {
		const target = document.createElement('div');
		document.body.appendChild(target);
		const component = mount(ModalProbe, {
			target,
			props: { beforeClose: () => false }
		});
		flushSync();
		try {
			const dialog = target.querySelector('dialog') as HTMLDialogElement;
			dialog.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true }));
			dialog.dispatchEvent(new PointerEvent('pointerup', { bubbles: true }));
			dialog.dispatchEvent(new MouseEvent('click', { bubbles: true }));
			flushSync();
			expect(dialog.open).toBe(true);
			expect(target.querySelector('#probe-bound')?.textContent?.trim()).toBe('open');
		} finally {
			unmount(component);
			target.remove();
		}
	});
});
