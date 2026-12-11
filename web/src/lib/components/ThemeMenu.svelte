<script lang="ts">
	import { Check, Monitor, Moon, Sun } from '@lucide/svelte';
	import { setThemePreference, getResolvedTheme, getThemePreference } from '#lib/theme.svelte.js';
	import type { ThemePreference } from '#lib/theme.js';

	const options = [
		{ value: 'system' as const, label: 'System', icon: Monitor },
		{ value: 'light' as const, label: 'Light', icon: Sun },
		{ value: 'dark' as const, label: 'Dark', icon: Moon }
	];

	let trigger = $state<HTMLButtonElement>();
	let menu = $state<HTMLDivElement>();
	let menuOpen = $state(false);

	const preference = $derived(getThemePreference());
	const resolved = $derived(getResolvedTheme());
	const currentLabel = $derived(
		preference === 'system' ? 'System' : resolved === 'dark' ? 'Dark' : 'Light'
	);
	const CurrentIcon = $derived(
		preference === 'system' ? Monitor : resolved === 'dark' ? Moon : Sun
	);

	// Native popovers are top-layer and centered by default; seat this one
	// under its trigger and keep it inside the viewport.
	function positionMenu() {
		if (!menu || !trigger || !menu.matches(':popover-open')) return;
		const anchor = trigger.getBoundingClientRect();
		const bounds = menu.getBoundingClientRect();
		const gap = 6;
		const below = anchor.bottom + gap;
		const above = anchor.top - bounds.height - gap;
		const top = below + bounds.height <= window.innerHeight - 8 ? below : Math.max(8, above);
		const left = Math.max(
			8,
			Math.min(anchor.right - bounds.width, window.innerWidth - bounds.width - 8)
		);
		menu.style.left = `${left}px`;
		menu.style.top = `${top}px`;
	}

	function handleToggle(event: Event) {
		const popover = event.currentTarget as HTMLElement;
		menuOpen = popover.matches(':popover-open');
		if (menuOpen) requestAnimationFrame(positionMenu);
	}

	function choose(next: ThemePreference) {
		setThemePreference(next);
		menu?.hidePopover();
		trigger?.focus();
	}
</script>

<button
	bind:this={trigger}
	type="button"
	class="workspace-theme"
	popovertarget="theme-menu"
	aria-label={`Appearance: ${currentLabel}. Change appearance`}
	aria-expanded={menuOpen}
	aria-controls="theme-menu"
	title="Appearance"
>
	<CurrentIcon size={17} aria-hidden="true" />
	<span class="workspace-theme__label">{currentLabel}</span>
</button>

<div
	bind:this={menu}
	id="theme-menu"
	class="theme-menu"
	popover="auto"
	role="group"
	aria-label="Appearance"
	ontoggle={handleToggle}
>
	{#each options as { value, label, icon: Icon } (value)}
		<button
			type="button"
			class="theme-menu__item"
			aria-pressed={preference === value}
			onclick={() => choose(value)}
		>
			<Icon size={16} aria-hidden="true" />
			<span>{label}</span>
			{#if preference === value}
				<span class="theme-menu__check"><Check size={15} aria-hidden="true" /></span>
			{/if}
		</button>
	{/each}
</div>

<style>
	.workspace-theme {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		gap: 0.4rem;
		min-width: 2.75rem;
		min-height: 2.75rem;
		padding: 0 0.4375rem;
		border: 1px solid transparent;
		border-radius: var(--radius-sm);
		background: transparent;
		color: var(--header-link);
		font-size: 0.875rem;
		font-weight: 600;
		white-space: nowrap;
		transition:
			background-color var(--duration-fast) var(--ease-out),
			color var(--duration-fast) var(--ease-out);
	}

	.workspace-theme:hover {
		background: var(--header-link-hover-bg);
		color: var(--header-link-hover);
	}

	.workspace-theme:focus-visible {
		outline: 3px solid var(--header-focus);
		outline-offset: 3px;
	}

	.workspace-theme__label {
		display: none;
	}

	.theme-menu {
		position: fixed;
		inset: auto;
		margin: 0;
		min-width: min(12rem, calc(100vw - 1rem));
		max-width: calc(100vw - 1rem);
		padding: 0.3rem;
		border: 1px solid var(--border-strong);
		border-radius: var(--radius-md);
		background: var(--bg-panel);
		color: var(--text);
		box-shadow: var(--shadow-menu);
	}

	.theme-menu__item {
		display: grid;
		grid-template-columns: 1rem minmax(0, 1fr) 1rem;
		align-items: center;
		gap: 0.625rem;
		width: 100%;
		min-height: 2.75rem;
		padding: 0.5rem 0.625rem;
		border: 0;
		border-radius: var(--radius-sm);
		background: transparent;
		color: var(--text-secondary);
		font-size: 0.875rem;
		font-weight: 600;
		text-align: left;
		cursor: pointer;
	}

	.theme-menu__item:hover {
		background: var(--surface-hover);
		color: var(--text);
	}

	.theme-menu__item[aria-pressed='true'] {
		color: var(--text);
	}

	.theme-menu__check {
		display: flex;
		color: var(--workspace-action);
	}

	@media (min-width: 901px) {
		.workspace-theme__label {
			display: inline;
		}
	}

	@media (max-width: 900px) {
		.workspace-theme {
			font-size: 0.8125rem;
			padding: 0 0.375rem;
		}
	}
</style>
