import { flushSync, mount, unmount } from 'svelte';
import { describe, expect, it, vi } from 'vitest';
import type { BookWithPeople } from '#lib/types.js';
import RemoveBooksDialog from '../RemoveBooksDialog.svelte';

// The shared removal confirmation is used by both the Books catalog and
// the Queue page, and both page suites stub it — so the real component's
// contracts (close protection while busy, the disabled confirmation, the
// skipped-books line, and the inline error) are asserted here against the
// REAL component, not a stub.

function bookFixture(id: number): BookWithPeople {
	return {
		id,
		title: `Book ${id}`,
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
		src_path: `/in/${id}.m4b`,
		dest_path: '',
		status: 'matched',
		status_message: '',
		cover_image_url: '',
		created_at: '',
		updated_at: '',
		authors: [],
		narrators: []
	};
}

// Mount the real dialog open over the given books. The returned handle
// reads the DOM and clicks the dialog's real controls, so the busy close
// gate is exercised through the component's own close button, Cancel, and
// Escape handling — no probe component and no stubbed Modal.
function mountDialog(props: {
	books: BookWithPeople[];
	skipped?: BookWithPeople[];
	loading?: boolean;
	busy?: boolean;
	error?: string | null;
	onconfirm?: () => void;
	oncancel?: () => void;
}) {
	const target = document.createElement('div');
	document.body.appendChild(target);
	const component = mount(RemoveBooksDialog, {
		target,
		props: { open: true, onconfirm: vi.fn(), ...props, oncancel: props.oncancel }
	});
	flushSync();
	return {
		dialog: target.querySelector('dialog') as HTMLDialogElement,
		button(label: string): HTMLButtonElement {
			const button = Array.from(target.querySelectorAll('button')).find((b) =>
				String(b.textContent).includes(label)
			);
			expect(button).not.toBeUndefined();
			return button as HTMLButtonElement;
		},
		closeBtn: () => target.querySelector('[aria-label="Close dialog"]') as HTMLButtonElement,
		teardown() {
			unmount(component);
			target.remove();
		}
	};
}

describe('RemoveBooksDialog', () => {
	it('blocks the close control and Cancel while busy', () => {
		const dialog = mountDialog({ books: [bookFixture(1)], busy: true });
		try {
			expect(dialog.dialog.open).toBe(true);
			// The X close control is disabled and a click does nothing.
			const close = dialog.closeBtn();
			expect(close.disabled).toBe(true);
			close.click();
			flushSync();
			expect(dialog.dialog.open).toBe(true);
			// Cancel is disabled and a click does nothing.
			const cancel = dialog.button('Cancel');
			expect(cancel.disabled).toBe(true);
			cancel.click();
			flushSync();
			expect(dialog.dialog.open).toBe(true);
		} finally {
			dialog.teardown();
		}
	});

	it('blocks Escape while busy, but closes when idle', () => {
		const busy = mountDialog({ books: [bookFixture(1)], busy: true });
		try {
			busy.dialog.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
			flushSync();
			expect(busy.dialog.open).toBe(true);
		} finally {
			busy.teardown();
		}
		const idle = mountDialog({ books: [bookFixture(1)] });
		try {
			idle.dialog.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
			flushSync();
			expect(idle.dialog.open).toBe(false);
		} finally {
			idle.teardown();
		}
	});

	it('disables the confirmation while busy or loading, or with no books', () => {
		const busy = mountDialog({ books: [bookFixture(1)], busy: true });
		try {
			expect(busy.button('Remove 1 book').disabled).toBe(true);
		} finally {
			busy.teardown();
		}
		const loading = mountDialog({ books: [bookFixture(1)], loading: true });
		try {
			expect(loading.button('Remove 1 book').disabled).toBe(true);
		} finally {
			loading.teardown();
		}
		const empty = mountDialog({ books: [] });
		try {
			expect(empty.button('Remove 0 books').disabled).toBe(true);
		} finally {
			empty.teardown();
		}
	});

	it('runs the confirmation when the dialog is ready', () => {
		const onconfirm = vi.fn();
		const dialog = mountDialog({ books: [bookFixture(1)], onconfirm });
		try {
			dialog.button('Remove 1 book').click();
			flushSync();
			expect(onconfirm).toHaveBeenCalledTimes(1);
		} finally {
			dialog.teardown();
		}
	});

	it('renders skipped books as an explanatory line', () => {
		const dialog = mountDialog({ books: [bookFixture(1)], skipped: [bookFixture(2)] });
		try {
			expect(dialog.dialog.textContent).toContain('1 selected book is skipped');
			expect(dialog.dialog.textContent).toContain('queued or running');
		} finally {
			dialog.teardown();
		}
	});

	it('renders the inline error with role=alert', () => {
		const dialog = mountDialog({ books: [bookFixture(1)], error: 'server refused' });
		try {
			const alert = dialog.dialog.querySelector('[role="alert"]') as HTMLParagraphElement;
			expect(alert).not.toBeNull();
			expect(alert.textContent).toBe('server refused');
		} finally {
			dialog.teardown();
		}
	});

	it('renders no error alert when the error is empty', () => {
		const dialog = mountDialog({ books: [bookFixture(1)], error: null });
		try {
			expect(dialog.dialog.querySelector('[role="alert"]')).toBeNull();
		} finally {
			dialog.teardown();
		}
	});
});