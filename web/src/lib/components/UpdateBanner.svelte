<script lang="ts">
	import { get, post } from '#lib/api.js';
	import type { UpdateStatus } from '#lib/types.js';
	import { X, ArrowUpCircle } from '@lucide/svelte';

	// App-wide update notice: a slim amber strip under the gold nav, shown
	// only when the server observed a newer release AND the running build
	// is older. A pending, disabled, or up-to-date check renders nothing —
	// the banner never claims a state it did not observe. A FAILED check is
	// the one exception: it shows a restrained "update check unavailable"
	// state with Retry, so a failure is never mistaken for "nothing to
	// report" (and never claims the install is current).
	//
	// The status read runs on mount and every five minutes while this
	// banner is present. The server returns its cached observation, so
	// polling does not make a GitHub request.
	// Dismissal is per release: the marker is keyed on the latest tag, so a newer
	// release re-arms the banner. Storage can be unavailable (private
	// mode, blocked storage): a throwing read must not sink the notice —
	// the banner then stays for this page only.
	let status = $state<UpdateStatus | null>(null);
	let dismissedTag = $state<string | null>(null);
	let fetchFailed = $state(false);
	let retrying = $state(false);
	let retryInFlight = false;

	const DISMISS_KEY = 'bragibooks_update_dismissed';
	const POLL_INTERVAL = 5 * 60 * 1000;
	let statusRequestGen = 0;
	const UPGRADE_GUIDE_URL = 'https://github.com/djdembeck/bragibooks/blob/develop/docs/upgrading.md';

	const show = $derived.by(() => {
		// A failed read leaves status null: show the unavailable state so
		// the failure is never mistaken for "nothing to report".
		if (fetchFailed) return true;
		const st = status;
		if (!st || !st.enabled) return false;
		// The server's own check failure (a GitHub check failed with no
		// usable observation) shows the unavailable state + Retry too.
		if (st.check_status === 'failed') return true;
		if (st.update_available && st.latest) return dismissedTag !== st.latest;
		// No update observed: stay hidden for pending, disabled, or ok.
		return false;
	});

	function readDismissed(): string | null {
		try {
			return localStorage.getItem(DISMISS_KEY);
		} catch {
			return null;
		}
	}

	function persistDismissed(tag: string) {
		try {
			localStorage.setItem(DISMISS_KEY, tag);
		} catch {
			// storage unavailable — the banner stays for this page only
		}
	}

	function dismiss() {
		if (fetchFailed || !status?.update_available || !status.latest) return;
		dismissedTag = status.latest;
		persistDismissed(status.latest);
		// Return focus to a persistent destination: the page's main region
		// (the layout's #main-content is tabindex="-1"), so a keyboard user
		// is not dropped onto <body> when the strip disappears.
		const main = document.getElementById('main-content');
		if (main instanceof HTMLElement) {
			main.focus({ preventScroll: true });
		}
	}

	async function retry() {
		if (retrying) return;
		const gen = ++statusRequestGen;
		retrying = true;
		retryInFlight = true;
		fetchFailed = false;
		try {
			// Retry runs a fresh check through the manual endpoint.
			const next = await post<UpdateStatus>('/updates/check', {});
			if (gen === statusRequestGen) {
				status = next;
				fetchFailed = false;
			}
		} catch {
			if (gen === statusRequestGen) fetchFailed = true;
		} finally {
			retryInFlight = false;
			retrying = false;
		}
	}

	function load() {
		let cancelled = false;
		dismissedTag = readDismissed();
		fetchFailed = false;
		const refresh = async () => {
			if (cancelled || retryInFlight) return;
			const gen = ++statusRequestGen;
			try {
				const next = await get<UpdateStatus>('/updates');
				if (!cancelled && gen === statusRequestGen) {
					status = next;
					fetchFailed = false;
				}
			} catch {
				if (!cancelled && gen === statusRequestGen) fetchFailed = true;
			}
		};
		void refresh();
		const timer = setInterval(() => void refresh(), POLL_INTERVAL);
		return () => {
			cancelled = true;
			clearInterval(timer);
			statusRequestGen++;
		};
	}

	$effect(load);
</script>

{#if show}
	<div class="update-banner" role="status">
		<div class="update-banner__inner">
			<span class="update-banner__icon" aria-hidden="true">
				<ArrowUpCircle />
			</span>
			{#if !fetchFailed && status?.update_available && status.latest}
				<p class="update-banner__text">
					<strong>Update available:</strong> Bragi Books
					<span class="update-banner__version">{status.latest}</span> —
					you're on <span class="update-banner__version">{status.current}</span>.
				</p>
				<div class="update-banner__actions">
					<a
						class="update-banner__link"
						href={status.release_url}
						target="_blank"
						rel="noopener noreferrer"
					>
						Release notes
					</a>
					<a
						class="update-banner__link"
						href={UPGRADE_GUIDE_URL}
						target="_blank"
						rel="noopener noreferrer"
					>
						How to update
					</a>
				</div>
			{:else}
				<p class="update-banner__text">
					<strong>Update check unavailable.</strong> Bragi Books could not reach GitHub to
					check for a newer version.
				</p>
				<div class="update-banner__actions">
					<button type="button" class="update-banner__link" disabled={retrying} onclick={retry}>
						{retrying ? 'Checking…' : 'Retry'}
					</button>
				</div>
			{/if}
			{#if !fetchFailed && status?.update_available && status.latest}
				<button
					type="button"
					class="update-banner__dismiss"
					onclick={dismiss}
					aria-label="Dismiss the update notice until the next release"
				>
					<X aria-hidden="true" />
					<span class="sr-only">Dismiss update notice</span>
				</button>
			{/if}
		</div>
	</div>
{/if}

<style>
	/* Full-width amber strip under the gold nav: the app's "needs attention"
	   state language, so the notice reads as a notification at a glance.
	   Content aligns with .workspace-main (90rem cap, 2.5rem / 1rem side
	   padding), the same grammar as the source-index strip. */
	.update-banner {
		background: var(--state-amber-bg);
		border-bottom: 1px solid var(--state-amber-border);
	}

	.update-banner__inner {
		width: 100%;
		max-width: 90rem;
		margin-inline: auto;
		padding: 0.5rem 2.5rem;
		min-height: 2.75rem;
		display: flex;
		align-items: center;
		gap: 0.75rem;
		font-size: 0.875rem;
		line-height: 1.5;
		color: var(--text);
	}

	/* Parent-owned icon wrapper: the Lucide SVG inherits currentColor and
	   a fixed size, so the amber glyph renders reliably in both themes. */
	.update-banner__icon {
		display: inline-flex;
		flex-shrink: 0;
		width: 1.125rem;
		height: 1.125rem;
		color: var(--state-amber);
	}

	.update-banner__icon :global(svg) {
		width: 100%;
		height: 100%;
	}

	.update-banner__text {
		flex: 0 1 auto;
		min-width: 0;
		margin: 0;
		color: var(--text);
		overflow-wrap: anywhere;
	}

	.update-banner__text strong {
		color: var(--state-amber);
		font-weight: 700;
	}

	.update-banner__version {
		font-family: var(--font-mono);
		font-weight: 600;
		color: var(--text);
	}

	/* Message and actions stay in one proximity group; only the dismiss
	   control is pushed to the far edge. */
	.update-banner__actions {
		display: flex;
		align-items: center;
		gap: 1rem;
		flex-shrink: 0;
	}

	/* Dark-gold action ink with a persistent underline: readable on the
	   amber wash in both themes, and the underline keeps the link
	   identifiable without relying on color alone. */
	.update-banner__link {
		color: var(--workspace-action);
		font-weight: 600;
		text-decoration: underline;
		text-underline-offset: 2px;
		white-space: nowrap;
		background: none;
		border: none;
		padding: 0;
		font-size: inherit;
		cursor: pointer;
	}

	.update-banner__link:hover {
		text-decoration: underline;
		color: var(--workspace-action);
		opacity: 0.85;
	}

	.update-banner__link:focus-visible {
		outline: 2px solid var(--focus-ring);
		outline-offset: 2px;
		border-radius: 0.25rem;
	}

	.update-banner__link:disabled {
		opacity: 0.5;
		cursor: not-allowed;
	}

	/* Quiet dismiss: a 44px target on phones, compact on desktop. */
	.update-banner__dismiss {
		flex-shrink: 0;
		margin-inline-start: auto;
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 2rem;
		height: 2rem;
		padding: 0.25rem;
		border: none;
		border-radius: 0.375rem;
		background: transparent;
		color: var(--text-muted);
		cursor: pointer;
	}

	.update-banner__dismiss :global(svg) {
		width: 1rem;
		height: 1rem;
	}

	.update-banner__dismiss:hover {
		color: var(--text);
		background: var(--surface-hover);
	}

	.update-banner__dismiss:focus-visible {
		outline: 2px solid var(--focus-ring);
		outline-offset: 2px;
	}

	@media (max-width: 900px) {
		.update-banner__inner {
			padding: 0.5rem 1rem;
			flex-wrap: wrap;
		}

		.update-banner__text {
			flex: 1 1 100%;
		}

		.update-banner__actions {
			flex: 1 1 auto;
		}

		.update-banner__dismiss {
			width: 2.75rem;
			height: 2.75rem;
		}
	}
</style>