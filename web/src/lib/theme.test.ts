import { describe, expect, it } from 'vitest';
import { parseThemePreference, resolveTheme } from '#lib/theme.js';

describe('theme preference', () => {
	it.each(['system', 'light', 'dark'] as const)('accepts %s', (value) => {
		expect(parseThemePreference(value)).toBe(value);
	});

	it.each([null, '', 'Dark', 'sepia'])('falls back to system for %j', (value) => {
		expect(parseThemePreference(value)).toBe('system');
	});

	it('resolves system from the device setting', () => {
		expect(resolveTheme('system', true)).toBe('dark');
		expect(resolveTheme('system', false)).toBe('light');
	});

	it('keeps a pinned choice independent of the device setting', () => {
		expect(resolveTheme('light', true)).toBe('light');
		expect(resolveTheme('dark', false)).toBe('dark');
	});
});
