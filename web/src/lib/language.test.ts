import { describe, expect, it } from 'vitest';
import { languageLabel } from './language';

describe('languageLabel', () => {
	it('labels the undetermined identifier', () => {
		expect(languageLabel('und')).toBe('Undetermined');
		expect(languageLabel('UND')).toBe('Undetermined');
		expect(languageLabel('und-US')).toBe('Undetermined');
	});

	it('labels ISO 639 codes with their English name', () => {
		expect(languageLabel('eng')).toBe('English');
		expect(languageLabel('fre')).toBe('French');
		expect(languageLabel('EN')).toBe('English');
	});

	it('leaves expanded catalog names unchanged', () => {
		expect(languageLabel('English')).toBe('English');
		expect(languageLabel('Unknown')).toBe('Unknown');
	});

	it('returns unknown and malformed codes and empty values unchanged', () => {
		expect(languageLabel('qqq')).toBe('qqq');
		// Intl rejects this structurally invalid variant; it must not throw.
		expect(languageLabel('en-12')).toBe('en-12');
		expect(languageLabel('')).toBe('');
		expect(languageLabel(null)).toBe('');
		expect(languageLabel(undefined)).toBe('');
	});
});
