import {
	parseThemePreference,
	resolveTheme,
	THEME_STORAGE_KEY,
	type ResolvedTheme,
	type ThemePreference
} from '#lib/theme.js';

// app.html runs the same resolution before first paint. Keep these meta
// colors in step with the header tokens in app.css.
const LIGHT_THEME_COLOR = '#ffe08a';
const DARK_THEME_COLOR = '#d9b85e';

let preference = $state<ThemePreference>('system');
let resolved = $state<ResolvedTheme>('light');
let media: MediaQueryList | null = null;
let started = false;
let transitionTimer: number | undefined;

function readStoredPreference(): ThemePreference {
	try {
		return parseThemePreference(window.localStorage.getItem(THEME_STORAGE_KEY));
	} catch {
		// Storage can be unavailable (privacy mode, embedded webview).
		return 'system';
	}
}

function writeStoredPreference(next: ThemePreference): void {
	try {
		window.localStorage.setItem(THEME_STORAGE_KEY, next);
	} catch {
		// The in-session choice still applies.
	}
}

function applyTheme(): void {
	if (typeof document === 'undefined') return;
	const root = document.documentElement;
	// Suppress color transitions for one frame so a light panel cannot
	// fade through a pale intermediate on its way to dark. The class is
	// applied before the token change; reading offsetWidth flushes the
	// style so the browser evaluates the new transition rules first.
	root.classList.add('theme-changing');
	void root.offsetWidth;
	root.dataset.theme = resolved;
	root.dataset.themePref = preference;
	root.style.colorScheme = resolved;
	document
		.querySelector('meta[name="theme-color"]')
		?.setAttribute('content', resolved === 'dark' ? DARK_THEME_COLOR : LIGHT_THEME_COLOR);
	window.clearTimeout(transitionTimer);
	transitionTimer = window.setTimeout(() => root.classList.remove('theme-changing'), 220);
}

function syncTheme(): void {
	resolved = resolveTheme(preference, media?.matches ?? false);
	applyTheme();
}

function onSystemThemeChange(): void {
	// A pinned choice ignores the device; only `system` follows it live.
	if (preference === 'system') syncTheme();
}

/** Hydrate the store once; app.html already put the resolved theme on <html>. */
export function initTheme(): void {
	if (started || typeof window === 'undefined') return;
	started = true;
	preference = readStoredPreference();
	media = window.matchMedia('(prefers-color-scheme: dark)');
	media.addEventListener('change', onSystemThemeChange);
	syncTheme();
}

export function setThemePreference(next: ThemePreference): void {
	preference = next;
	writeStoredPreference(next);
	syncTheme();
}

export function getThemePreference(): ThemePreference {
	return preference;
}

export function getResolvedTheme(): ResolvedTheme {
	return resolved;
}
