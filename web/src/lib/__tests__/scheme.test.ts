import { describe, expect, it } from 'vitest';
import { SAMPLE_BOOK_ID, SAMPLE_METADATA_ID, buildSuppliedMetadata, parseParts, serializeParts, setEngineTokens, trimSegment, validateScheme } from '../scheme';

const tokens = [
	{ name: 'author', value: 'author', example: 'A. Author' },
	{ name: 'title', value: 'title', example: 'The Book' },
	{ name: 'book_id', value: 'book_id', example: '12345' }
];

// The v2.2.0 capability vocabulary: plural people tokens, canonical book_id.
const pluralTokens = [
	{ name: 'title', value: 'title', example: 'The Great Gatsby' },
	{ name: 'authors', value: 'authors', example: 'F. Scott Fitzgerald' },
	{ name: 'narrators', value: 'narrators', example: 'N. Narrator' },
	{ name: 'series_name', value: 'series_name', example: 'A Series' },
	{ name: 'series_position', value: 'series_position', example: '2' },
	{ name: 'year', value: 'year', example: '1925' },
	{ name: 'genre', value: 'genre', example: 'Fiction' },
	{ name: 'book_id', value: 'book_id', example: '12345' },
	{ name: 'metadata_id', value: 'metadata_id', example: 'abc123def456' },
	{ name: 'asin', value: 'asin', example: 'B08XYZ1234' },
	{ name: 'release_id', value: 'release_id', example: 'rel123abc456' }
];

describe('validateScheme', () => {
	it('accepts a format built only from engine tokens', () => {
		setEngineTokens(tokens);
		const { errors } = validateScheme(parseParts('{author}/{title}'));
		expect(errors).toEqual([]);
	});

	it('rejects a closed brace expression the engine does not know (E0)', () => {
		setEngineTokens(tokens);
		const { errors } = validateScheme(parseParts('{author}/{isbn}/{title}'));
		expect(errors).toEqual([
			'Path format contains unsupported token {isbn}.'
		]);
	});

	it('accepts an unclosed brace as literal text (legacy pass-through)', () => {
		setEngineTokens(tokens);
		const { errors } = validateScheme(parseParts('{title}/vol {'));
		// No E0: an unclosed brace is literal text, not a token expression.
		expect(errors).not.toContain('Path format contains unsupported token {vol}.');
	});

	it('skips the token checks while the registry is empty (capability not loaded)', () => {
		setEngineTokens([]);
		// Same closed brace expression a loaded registry rejects; an empty
		// registry is a capability gap, not a user typo (the Go twin guards
		// on len(reg) > 0). Neither the unknown-token scan nor the
		// placeholder requirement may fire while the registry is still
		// loading: the format is clean, not a missing placeholder.
		const { errors } = validateScheme(parseParts('{author}/{isbn}/{title}'));
		expect(errors).not.toContain('Path format contains unsupported token {author}.');
		expect(errors).not.toContain('Path format contains unsupported token {isbn}.');
		expect(errors).toEqual([]);
	});

	it('recognizes a token split across adjacent parts ({tit + le})', () => {
		setEngineTokens(tokens);
		// A UI part boundary inside a token spelling: the two parts
		// serialize to the closed expression {title}, which the engine
		// accepts. The E0 scan must see the serialized string, so no
		// unsupported-token error.
		const parts = parseParts('{tit');
		parts.push({ kind: 'text', value: 'le}' });
		expect(serializeParts(parts)).toBe('{title}');
		const { errors } = validateScheme(parts);
		expect(errors).not.toContain('Path format contains unsupported token {tit.');
		expect(errors).toEqual([]);
	});

	it('rejects an unknown expression split across parts ({{title})', () => {
		setEngineTokens(tokens);
		// parseParts splits `{{title}` into a lone `{` text part + the {title}
		// token: on the wire it is the closed expression `{{title}`, which the
		// engine and the Go validator reject. The E0 scan must see the
		// serialized string, not per-part text.
		const parts = parseParts('{{title}');
		const { errors } = validateScheme(parts);
		// Same key the Go validator derives: the FIRST `}` closes the
		// expression, so the unknown token is `{title` (with the leading
		// brace) and the message prints `{{title}`.
		expect(errors).toEqual(['Path format contains unsupported token {{title}.']);
	});
});

describe('trimSegment', () => {
	it('trims U+0085 (NEL) where String.prototype.trim does not', () => {
		const s = 'A\u0085';
		expect(s.trim()).toBe(s); // JS keeps it
		expect(trimSegment(s)).toBe('A'); // Go strings.TrimSpace trims it
	});
});

describe('buildSuppliedMetadata', () => {
	it('sends the SuppliedMetadata shape: people/genres arrays, numeric year, Bragi-shaped metadata_id', () => {
		const meta = buildSuppliedMetadata(pluralTokens);
		expect(meta).toEqual({
			title: 'The Great Gatsby',
			authors: ['F. Scott Fitzgerald'],
			narrators: ['N. Narrator'],
			series: [{ name: 'A Series', position: '2' }],
			year: 1925,
			book_id: SAMPLE_BOOK_ID,
			metadata_id: SAMPLE_METADATA_ID,
			asin: 'B08XYZ1234',
			release_id: 'rel123abc456',
			genres: ['Fiction']
		});
	});

	it('omits the series list when no series_name token is advertised', () => {
		const meta = buildSuppliedMetadata(tokens); // no series_name token
		expect(meta.series).toBeUndefined();
	});

	it('samples metadata_id with the Bragi-shaped AudiobookDB id, not the engine example', () => {
		// m4b-merge >= 2.3.1 accepts a supplied metadata_id; a real Bragi job
		// supplies the canonical ADB id for it, so the preview must not copy
		// the engine's catalog-id example (a number) into the format preview.
		expect(pluralTokens.find((t) => t.name === 'metadata_id')?.example).toBe('abc123def456');
		expect(buildSuppliedMetadata(pluralTokens).metadata_id).toBe(SAMPLE_METADATA_ID);
	});

	it('samples a Bragi-shaped 12-character AudiobookDB book id, not the engine catalog-id example', () => {
		// #555: real jobs supply the canonical ADB id (12 alphanumeric
		// characters); the engine's own example here is '12345', so a sample
		// copied from it would render a number in the Settings preview.
		expect(pluralTokens.find((t) => t.name === 'book_id')?.example).toBe('12345');
		expect(SAMPLE_BOOK_ID).toMatch(/^[A-Za-z0-9]{12}$/);
		expect(buildSuppliedMetadata(pluralTokens).book_id).toBe(SAMPLE_BOOK_ID);
	});

	it('selects plural people tokens when the capability vocabulary has them', () => {
		const meta = buildSuppliedMetadata(pluralTokens);
		expect(meta.authors).toEqual(['F. Scott Fitzgerald']);
		expect(meta.narrators).toEqual(['N. Narrator']);
	});

	it('splits the joined plural people sample into ordered people (#585)', () => {
		// The plural capability example is the ordered names joined by ", ";
		// the engine's first-person tokens resolve to the first entry. Sending
		// the joined sample as one entry made {author} preview every author.
		const joinedPeople = [
			{ name: 'author', value: 'first ordered author name', example: 'The Author' },
			{ name: 'authors', value: 'all ordered authors joined by ", "', example: 'The Author, Second Author' },
			{ name: 'narrator', value: 'first ordered narrator name', example: 'The Narrator' },
			{ name: 'narrators', value: 'all ordered narrators joined by ", "', example: 'The Narrator, Second Narrator' }
		];
		const meta = buildSuppliedMetadata(joinedPeople);
		expect(meta.authors).toEqual(['The Author', 'Second Author']);
		expect(meta.narrators).toEqual(['The Narrator', 'Second Narrator']);
	});

	it('does not fall back to the singular sample when a plural token is advertised with a blank example', () => {
		const meta = buildSuppliedMetadata([
			{ name: 'author', value: 'first ordered author name', example: 'A. Author' },
			{ name: 'authors', value: 'all ordered authors joined by ", "', example: '' }
		]);
		// The plural token is advertised, so its blank sample is the sample.
		// Substituting the singular name would make {authors} preview a person
		// the capability's own example does not carry.
		expect(meta.authors).toEqual([]);
	});

	it('falls back to singular people tokens only when no plural token exists, and keeps arrays present even when empty', () => {
		const meta = buildSuppliedMetadata(tokens); // only `author`, no `authors`/`narrator`
		expect(meta.authors).toEqual(['A. Author']);
		expect(meta.narrators).toEqual([]); // key present, empty: the Go field is not omitempty
	});
});

describe('validateScheme metadata_id token', () => {
	// m4b-merge >= 2.3.1 accepts a supplied metadata_id, so the token
	// resolves in a Bragi job and validates like any other known token.
	it('accepts a metadata_id format', () => {
		setEngineTokens([...pluralTokens, { name: 'metadata_id', value: 'catalog lookup id', example: 'abc123def456' }]);
		const { errors } = validateScheme(parseParts('{authors}/{metadata_id}/{title}'));
		expect(errors).toEqual([]);
	});
});
