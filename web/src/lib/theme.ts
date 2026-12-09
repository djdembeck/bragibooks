/**
 * Appearance is a stored preference with a resolved theme: `system`
 * follows the device and the other two pin light or dark. The resolved
 * value is what the document carries, so CSS has one selector to read.
 */
export type ThemePreference = 'system' | 'light' | 'dark';
export type ResolvedTheme = 'light' | 'dark';

export const THEME_STORAGE_KEY = 'bragi.theme';

const PREFERENCES: readonly ThemePreference[] = ['system', 'light', 'dark'];

export function isThemePreference(value: unknown): value is ThemePreference {
	return typeof value === 'string' && (PREFERENCES as readonly string[]).includes(value);
}

/** Unknown or missing storage values fall back to the device setting. */
export function parseThemePreference(value: string | null | undefined): ThemePreference {
	return isThemePreference(value) ? value : 'system';
}

export function resolveTheme(preference: ThemePreference, systemDark: boolean): ResolvedTheme {
	if (preference === 'system') return systemDark ? 'dark' : 'light';
	return preference;
}
