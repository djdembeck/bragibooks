import { describe, expect, it } from 'vitest';
import { languageLabel } from './language';

describe('languageLabel', () => {
	it('names the undetermined identifier', () => {
		expect(languageLabel('und')).toBe('Undetermined');
		expect(languageLabel('UND')).toBe('Undetermined');
		expect(languageLabel(' und ')).toBe('Undetermined');
	});

	it('shows stored language names and codes as stored', () => {
		// "Ga" names the Ga language; it is not the Irish tag "ga".
		expect(languageLabel('Ga')).toBe('Ga');
		expect(languageLabel('English')).toBe('English');
		// Legacy codes are ambiguous with short names; keep the stored spelling.
		expect(languageLabel('eng')).toBe('eng');
		expect(languageLabel('und-US')).toBe('und-US');
		expect(languageLabel('und-12')).toBe('und-12');
	});

	it('returns empty values unchanged', () => {
		expect(languageLabel('')).toBe('');
		expect(languageLabel(null)).toBe('');
		expect(languageLabel(undefined)).toBe('');
	});
});
