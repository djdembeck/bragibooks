<script lang="ts">
	import type { Snippet } from 'svelte';
	import { X } from '@lucide/svelte';

	let {
		open = $bindable(false),
		title,
		wide = false,
		children,
		footer,
		// Optional close gate: return false to keep the dialog open (the
		// caller is responsible for explaining why). Covers the close
		// button and Escape so a high-stakes dialog cannot be dismissed
		// by accident.
		beforeClose,
		// Visual counterpart to beforeClose: when the caller refuses every
		// dismissal for now (a deletion in flight), the X must not look
		// live. Escape stays gated by beforeClose.
		closeDisabled = false,
		closeHint,
		// Optional cleanup hook: called on EVERY dismissal path (Escape,
		// backdrop, X button) after the dialog closes, so a caller's review
		// state is cleared no matter how the dialog was dismissed (C20).
		onClose
	}: {
		open?: boolean;
		title?: string;
		wide?: boolean;
		children: Snippet;
		footer?: Snippet;
		beforeClose?: () => boolean;
		closeDisabled?: boolean;
		closeHint?: string;
		onClose?: () => void;
	} = $props();

	// One id per dialog instance: two dialogs can be mounted on one page,
	// and a shared id would give both the same accessible name.
	const titleId = $props.id();

	let dialog: HTMLDialogElement | undefined = $state();
	let content: HTMLDivElement | undefined = $state();
	let pressTarget: EventTarget | null = null;
	let releaseTarget: EventTarget | null = null;
	let pressX = 0;
	let pressY = 0;
	let releaseX = 0;
	let releaseY = 0;
	let hasRelease = false;

	$effect(() => {
		if (!dialog) return;
		if (open) {
			dialog.showModal();
		} else {
			dialog.close();
		}
	});

	function closeDialog() {
		// Native close events are queued: an earlier close can arrive after
		// the caller has reopened this dialog (for example, a deletion retry).
		if (dialog?.open) return;
		open = false;
		if (onClose) onClose();
	}

	function onPointerDown(e: PointerEvent) {
		pressTarget = e.target;
		pressX = e.clientX;
		pressY = e.clientY;
		hasRelease = false;
	}

	function onPointerUp(e: PointerEvent) {
		// Classify the release by its COORDINATES, not its (possibly
		// retargeted) event target: a touch press implicitly captures the
		// pointer to the dialog, so a release over the content can still
		// dispatch pointerup/click on the dialog element. The release
		// target is recorded too, for the non-captured (mouse) drag case.
		releaseTarget = e.target;
		releaseX = e.clientX;
		releaseY = e.clientY;
		hasRelease = true;
	}

	function onBackdropClick(e: MouseEvent) {
		// A press on one side of the dialog boundary and a release on the
		// other clicks the <dialog> element (the Pointer Events common-
		// ancestor rule): press content + release backdrop, or press
		// backdrop + release content, both produce click.target === dialog.
		// A touch press implicitly captures the pointer to the dialog, so a
		// release over the content can ALSO retarget pointerup/click to the
		// dialog — the retargeted target is then useless. Classify the
		// release by its COORDINATES against the content box instead: only
		// close when the press AND the click landed on the dialog element
		// itself AND the release point stayed outside the content (a true
		// backdrop release). A release over the content keeps it open.
		if (e.target !== dialog) return;
		if (e.target !== pressTarget) return;
		if (!hasRelease) return;
		if (e.target !== releaseTarget) return;
		const rect = content?.getBoundingClientRect();
		// No measurable content box (e.g. a non-laid-out test environment):
		// the target checks above already decided this press.
		if (rect && rect.width > 0 && rect.height > 0) {
			if (
				releaseX >= rect.left &&
				releaseX <= rect.right &&
				releaseY >= rect.top &&
				releaseY <= rect.bottom
			)
				return;
		}
		requestClose();
	}

	function requestClose() {
		if (closeDisabled) return;
		if (beforeClose && !beforeClose()) return;
		dialog?.close();
	}

	// Native <dialog> normally closes on Escape, but some environments
	// (headless browsers, embedded webviews) suppress the cancel event.
	// Close explicitly so Escape is deterministic everywhere.
	function onKeydown(e: KeyboardEvent) {
		if (e.key === 'Escape') {
			e.preventDefault();
			requestClose();
		}
	}

	function onCancel(e: Event) {
		e.preventDefault();
		requestClose();
	}
</script>

<dialog
	bind:this={dialog}
	aria-labelledby={title ? titleId : undefined}
	class={`w-[calc(100%-2rem)] ${wide ? 'max-w-5xl' : 'max-w-lg'} rounded-[var(--radius-md)] border border-[var(--border-strong)] bg-[var(--bg-panel)] p-0 text-[var(--text)] shadow-2xl backdrop:bg-[var(--enamel)]/50`}
	onclose={closeDialog}
	onkeydown={onKeydown}
	oncancel={onCancel}
	onpointerdown={onPointerDown}
	onpointerup={onPointerUp}
	onclick={onBackdropClick}
>
	<div bind:this={content} class="flex flex-col max-h-[80vh]">
		{#if title}
			<div class="flex items-center justify-between border-b border-[var(--border-subtle)] px-4 py-3">
				<h2 id={titleId} class="text-base font-bold text-[var(--enamel)]">{title}</h2>
				<button
					type="button"
					class="inline-flex min-h-11 min-w-11 items-center justify-center rounded-sm p-1.5 text-[var(--text-muted)] hover:bg-[var(--surface-hover)] hover:text-[var(--text)] disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:bg-transparent disabled:hover:text-[var(--text-muted)]"
					onclick={requestClose}
					disabled={closeDisabled}
					aria-label="Close dialog"
					title={closeHint}
				>
					<X class="h-4 w-4" />
				</button>
			</div>
		{/if}
		<div class="overflow-y-auto px-4 py-3">
			{@render children()}
		</div>
		{#if footer}
			<div class="border-t border-[var(--border-subtle)] px-4 py-3">
				{@render footer()}
			</div>
		{/if}
	</div>
</dialog>
